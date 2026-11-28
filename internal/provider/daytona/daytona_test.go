package daytona

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

func wantKind(t *testing.T, err error, kind provider.Kind) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want kind %s", kind)
	}
	var pe *provider.Error
	if !errors.As(err, &pe) {
		t.Fatalf("error %v (%T) is not a *provider.Error", err, err)
	}
	if pe.Kind != kind {
		t.Fatalf("got kind %s, want %s (error: %v)", pe.Kind, kind, err)
	}
	if pe.Provider != Name {
		t.Fatalf("got provider %q, want %q", pe.Provider, Name)
	}
}

func TestRegistered(t *testing.T) {
	f := newFake(t)
	drv, err := provider.New("daytona", provider.Credentials{"api_key": fakeAPIKey, "api_url": f.srv.URL + "/api"})
	if err != nil {
		t.Fatalf("provider.New: %v", err)
	}
	if drv.Name() != "daytona" {
		t.Fatalf("Name = %q", drv.Name())
	}
	_, err = provider.New("daytona", provider.Credentials{})
	wantKind(t, err, provider.KindAuth)
	_, err = provider.New("daytona", provider.Credentials{"api_key": "k", "api_url": "ftp://x"})
	wantKind(t, err, provider.KindInvalid)
}

func TestCapabilitiesMatchInterfaces(t *testing.T) {
	d := newFake(t).driver(provider.Credentials{"target": "my-region"})
	caps := d.Capabilities()
	var drv any = d
	if _, ok := drv.(provider.Stopper); ok != caps.Stop {
		t.Errorf("Stop capability %v does not match the Stopper interface", caps.Stop)
	}
	if _, ok := drv.(provider.Snapshotter); ok != caps.Snapshot {
		t.Errorf("Snapshot capability %v does not match the Snapshotter interface", caps.Snapshot)
	}
	if _, ok := drv.(provider.Forker); ok != caps.Fork {
		t.Errorf("Fork capability %v does not match the Forker interface", caps.Fork)
	}
	if caps.Fork || caps.MemorySnapshot || caps.GPU || caps.NativeEgressPolicy {
		t.Errorf("unexpected capabilities: %+v", caps)
	}
	if got := strings.Join(caps.Regions, ","); got != "us,eu,my-region" {
		t.Errorf("Regions = %s", got)
	}
}

func TestCreateFromImage(t *testing.T) {
	f := newFake(t)
	d := f.driver(provider.Credentials{"organization_id": "org-1", "target": "eu"})
	sb, err := d.Create(context.Background(), provider.Spec{
		Image:         "debian:12",
		CPU:           1.5,
		MemoryMB:      1500,
		DiskGB:        5,
		Env:           map[string]string{"A": "b"},
		Labels:        map[string]string{"farstarSandboxId": "sb_123"},
		AutoStopAfter: 90 * time.Second,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.ID == "" || sb.State != provider.StateRunning || sb.Region != "eu" || sb.CreatedAt.IsZero() {
		t.Fatalf("unexpected sandbox: %+v", sb)
	}
	req := f.createBodies[0]
	if req.BuildInfo == nil || req.BuildInfo.DockerfileContent != "FROM debian:12\nENTRYPOINT [\"sleep\", \"infinity\"]\n" {
		t.Errorf("buildInfo = %+v", req.BuildInfo)
	}
	if req.Snapshot != "" {
		t.Errorf("snapshot = %q, want empty", req.Snapshot)
	}
	if req.CPU != 2 || req.Memory != 2 || req.Disk != 5 {
		t.Errorf("resources = cpu %d, memory %d, disk %d", req.CPU, req.Memory, req.Disk)
	}
	if req.AutoStopInterval == nil || *req.AutoStopInterval != 2 {
		t.Errorf("autoStopInterval = %v, want 2", req.AutoStopInterval)
	}
	if req.Target != "eu" || req.Env["A"] != "b" {
		t.Errorf("target %q env %v", req.Target, req.Env)
	}
	if req.Labels["farstarSandboxId"] != "sb_123" || req.Labels[labelManagedBy] != managedByValue {
		t.Errorf("labels = %v", req.Labels)
	}
	if _, ok := req.Labels[labelIdempotencyKey]; ok {
		t.Errorf("idempotency label set without a key: %v", req.Labels)
	}
	if !strings.HasPrefix(req.Name, namePrefix) {
		t.Errorf("name = %q", req.Name)
	}
	for _, h := range f.headers {
		if h.Get("X-Daytona-Organization-ID") != "org-1" {
			t.Fatalf("organization header missing on a request")
		}
	}
	// Create only returns after a command ran, and the probe session is gone.
	if len(f.execBodies) == 0 {
		t.Errorf("Create returned without probing Exec")
	}
	if n := f.sessionCount(); n != 0 {
		t.Errorf("%d exec sessions left behind", n)
	}
}

func TestCreateFromSnapshotAndDefault(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	if _, err := d.Create(context.Background(), provider.Spec{Snapshot: "my-snap", Image: "debian:12", CPU: 4, Region: "us"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := d.Create(context.Background(), provider.Spec{}); err != nil {
		t.Fatalf("Create default: %v", err)
	}
	snap, def := f.createBodies[0], f.createBodies[1]
	if snap.Snapshot != "my-snap" || snap.BuildInfo != nil || snap.CPU != 0 || snap.Target != "us" {
		t.Errorf("snapshot create = %+v", snap)
	}
	if def.Snapshot != "" || def.BuildInfo != nil || def.AutoStopInterval != nil || def.Target != "" {
		t.Errorf("default create = %+v", def)
	}
}

func TestCreateValidation(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	cases := []struct {
		name string
		spec provider.Spec
		kind provider.Kind
	}{
		{"gpu", provider.Spec{GPU: "a100"}, provider.KindUnsupported},
		{"untagged image", provider.Spec{Image: "debian"}, provider.KindInvalid},
		{"registry port without tag", provider.Spec{Image: "localhost:5000/debian"}, provider.KindInvalid},
		{"latest tag", provider.Spec{Image: "debian:latest"}, provider.KindInvalid},
		{"dockerfile injection", provider.Spec{Image: "debian:12\nRUN x"}, provider.KindInvalid},
		{"negative cpu", provider.Spec{CPU: -1}, provider.KindInvalid},
		{"NaN cpu", provider.Spec{Image: "debian:12", CPU: math.NaN()}, provider.KindInvalid},
		{"infinite cpu", provider.Spec{Image: "debian:12", CPU: math.Inf(1)}, provider.KindInvalid},
	}
	for _, tc := range cases {
		_, err := d.Create(context.Background(), tc.spec)
		wantKind(t, err, tc.kind)
	}
	if f.creates() != 0 {
		t.Errorf("invalid specs reached the API %d times", f.creates())
	}
	digest := "sha256:" + strings.Repeat("ab", 32)
	for _, ok := range []string{"ghcr.io/acme/img@" + digest, "debian:12", "localhost:5000/team/app:v1.2_3", "debian:12@" + digest} {
		if err := validateImage(ok); err != nil {
			t.Errorf("validateImage(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{
		"debian:12\\", "debian:12\\\nRUN x", "--platform=linux/amd64 debian:12", "-x:1",
		"x@y", "debian@sha256:abc", "debian:12 AS base", "Debian:12", "debian:-12",
	} {
		if err := validateImage(bad); err == nil {
			t.Errorf("validateImage(%q) accepted it", bad)
		}
	}
}

func TestCreateIdempotentRetry(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	spec := provider.Spec{IdempotencyKey: "sandbox-42/attempt-1"}
	first, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}
	second, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("retry returned %s, want %s", second.ID, first.ID)
	}
	if f.creates() != 1 || f.count() != 1 {
		t.Fatalf("got %d create calls and %d sandboxes, want 1 and 1", f.creates(), f.count())
	}
	if got := f.createBodies[0].Labels[labelIdempotencyKey]; got != keyHash(spec.IdempotencyKey) {
		t.Errorf("idempotency label = %q", got)
	}
	other, err := d.Create(context.Background(), provider.Spec{IdempotencyKey: "another"})
	if err != nil {
		t.Fatalf("Create with another key: %v", err)
	}
	if other.ID == first.ID {
		t.Fatalf("a different key returned the same sandbox")
	}
}

func TestCreateIdempotentWhenListingLags(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	spec := provider.Spec{IdempotencyKey: "k"}
	first, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}

	// The label listing is eventually consistent: the name lookup still
	// finds the sandbox.
	f.listLag = true
	second, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if second.ID != first.ID || f.creates() != 1 {
		t.Fatalf("retry made sandbox %s after %d creates, want %s after 1", second.ID, f.creates(), first.ID)
	}

	// Both lookups miss (a concurrent Create): the duplicate POST is refused
	// because the name is taken, and the existing sandbox is returned.
	f.fail("get", 1, http.StatusNotFound, "Sandbox not found")
	third, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("third Create: %v", err)
	}
	if third.ID != first.ID || f.count() != 1 {
		t.Fatalf("conflict path returned %s with %d sandboxes, want %s with 1", third.ID, f.count(), first.ID)
	}
}

func TestCreateRestartsStoppedSandboxOnRetry(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	spec := provider.Spec{IdempotencyKey: "k"}
	first, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := d.Stop(context.Background(), first.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	second, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("retry Create: %v", err)
	}
	if second.ID != first.ID || second.State != provider.StateRunning {
		t.Fatalf("retry = %+v, want running %s", second, first.ID)
	}
}

func TestCreateWaitsUntilExecWorks(t *testing.T) {
	f := newFake(t)
	f.startAfter = 3
	// The toolbox proxy is not routable for a moment after "started".
	f.fail("session", 2, http.StatusBadGateway, "no healthy upstream")
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.State != provider.StateRunning {
		t.Fatalf("state = %s", sb.State)
	}
}

func TestCreateFailuresCleanUp(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(f *fakeDaytona, d *Driver)
		kind     provider.Kind
		contains string
	}{
		{
			// The ENTRYPOINT-without-CMD hang: stuck in "creating".
			name: "stuck creating",
			setup: func(f *fakeDaytona, d *Driver) {
				f.initialState = stateCreating
				d.createTimeout = 80 * time.Millisecond
			},
			kind:     provider.KindUnavailable,
			contains: "ENTRYPOINT",
		},
		{
			name: "no runner picks it up",
			setup: func(f *fakeDaytona, d *Driver) {
				f.initialState = statePendingBuild
				f.noRunner = true
				d.createTimeout = 80 * time.Millisecond
			},
			kind:     provider.KindCapacity,
			contains: "no runner assigned",
		},
		{
			name: "build failed",
			setup: func(f *fakeDaytona, _ *Driver) {
				f.initialState, f.initialReason = stateBuildFailed, "pull access denied"
			},
			kind:     provider.KindInvalid,
			contains: "pull access denied",
		},
		{
			name:     "error state with a capacity reason",
			setup:    func(f *fakeDaytona, _ *Driver) { f.initialState, f.initialReason = stateError, "No available runners" },
			kind:     provider.KindCapacity,
			contains: "No available runners",
		},
		{
			name:  "error state",
			setup: func(f *fakeDaytona, _ *Driver) { f.initialState, f.initialReason = stateError, "runner crashed" },
			kind:  provider.KindUnavailable,
		},
		{
			name: "exec never works",
			setup: func(f *fakeDaytona, d *Driver) {
				f.fail("session", -1, http.StatusBadGateway, "no healthy upstream")
				d.probeTimeout = 80 * time.Millisecond
			},
			kind:     provider.KindUnavailable,
			contains: "never accepted a command",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			d := f.driver(nil)
			tc.setup(f, d)
			_, err := d.Create(context.Background(), provider.Spec{})
			wantKind(t, err, tc.kind)
			if tc.contains != "" && !strings.Contains(err.Error(), tc.contains) {
				t.Errorf("error %q does not mention %q", err, tc.contains)
			}
			if f.creates() != 1 {
				t.Fatalf("create calls = %d", f.creates())
			}
			if f.count() != 0 {
				t.Errorf("failed Create left %d sandboxes behind", f.count())
			}
		})
	}
}

func TestCreateKeepsFoundSandboxOnFailure(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	spec := provider.Spec{IdempotencyKey: "k"}
	if _, err := d.Create(context.Background(), spec); err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.fail("session", -1, http.StatusBadGateway, "no healthy upstream")
	d.probeTimeout = 50 * time.Millisecond
	_, err := d.Create(context.Background(), spec)
	wantKind(t, err, provider.KindUnavailable)
	if f.count() != 1 {
		t.Fatalf("a sandbox from an earlier Create was deleted by a failed retry")
	}
}

func TestExec(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ctx := context.Background()

	res, err := d.Exec(ctx, sb.ID, []string{"sh", "-c", `printf '%s' "$GREETING"; printf err >&2; exit 3`},
		provider.ExecOptions{Env: map[string]string{"GREETING": "it's $HOME; `x`"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 3 || string(res.Stdout) != "it's $HOME; `x`" || string(res.Stderr) != "err" {
		t.Fatalf("result = %d %q %q", res.ExitCode, res.Stdout, res.Stderr)
	}

	// Arguments are passed verbatim, never re-read by a shell.
	res, err = d.Exec(ctx, sb.ID, []string{"printf", "%s|", "a b", "$(id)", "*", "it's"}, provider.ExecOptions{})
	if err != nil || res.ExitCode != 0 || string(res.Stdout) != "a b|$(id)|*|it's|" {
		t.Fatalf("result = %d %q, err %v", res.ExitCode, res.Stdout, err)
	}

	// A script with top-level `set -e` and `exit` runs in its own shell.
	res, err = d.Exec(ctx, sb.ID, []string{"sh", "-c", "set -e\necho one\nfalse\necho two"}, provider.ExecOptions{})
	if err != nil || res.ExitCode != 1 || string(res.Stdout) != "one\n" {
		t.Fatalf("set -e script: %d %q, err %v", res.ExitCode, res.Stdout, err)
	}

	if n := f.sessionCount(); n != 0 {
		t.Errorf("%d exec sessions left behind", n)
	}

	_, err = d.Exec(ctx, sb.ID, nil, provider.ExecOptions{})
	wantKind(t, err, provider.KindInvalid)
	_, err = d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{Env: map[string]string{"A B": "x"}})
	wantKind(t, err, provider.KindInvalid)
	_, err = d.Exec(ctx, "missing", []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindNotFound)
}

// The session shell must never evaluate caller text: `set -e` or `exit` at
// its top level makes a real Daytona exec hang forever.
func TestSessionCommandNeverRunsInTheSessionShell(t *testing.T) {
	for _, argv := range [][]string{{"exit", "0"}, {"set", "-e"}, {"sh", "-c", "set -e; exit 1"}, {"a;b"}} {
		line, err := sessionCommand(argv, map[string]string{"B": "2", "A": "1"})
		if err != nil {
			t.Fatalf("sessionCommand(%q): %v", argv, err)
		}
		const prefix = `A='1' B='2' sh -c 'exec "$@"' farstar-exec '`
		if !strings.HasPrefix(line, prefix) {
			t.Errorf("command line %q does not start with %q", line, prefix)
		}
		if strings.ContainsAny(line, "\n") {
			t.Errorf("command line %q spans lines", line)
		}
	}

	// A builtin as argv[0] is looked up as a program and fails; it does not
	// act on the shell that evaluates the line.
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	res, err := d.Exec(context.Background(), sb.ID, []string{"exit", "0"}, provider.ExecOptions{})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 127 && res.ExitCode != 126 {
		t.Fatalf("`exit` as argv[0] returned %d, want command-not-found", res.ExitCode)
	}
}

func TestExecDetach(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	res, err := d.Exec(context.Background(), sb.ID, []string{"sleep", "600"}, provider.ExecOptions{Detach: true})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 || len(res.Stdout) != 0 {
		t.Fatalf("detached result = %+v", res)
	}
	last := f.execBodies[len(f.execBodies)-1]
	if last["runAsync"] != true {
		t.Errorf("runAsync = %v", last["runAsync"])
	}
	// Deleting the session would kill the detached command.
	if n := f.sessionCount(); n != 1 {
		t.Errorf("detached command has %d sessions, want 1", n)
	}
}

func TestExecTimeoutKillsTheSession(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.execDelay = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindUnavailable)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v does not wrap context.DeadlineExceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("Exec ignored the context deadline")
	}
	if n := f.sessionCount(); n != 0 {
		t.Errorf("hung command's session was not deleted")
	}

	// Without a caller deadline the driver's own bound applies.
	d.execTimeout = 60 * time.Millisecond
	_, err = d.Exec(context.Background(), sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindUnavailable)
}

func TestWriteFile(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ctx := context.Background()
	payload := bytes.Repeat([]byte("farstar\x00\n"), 50_000) // binary-safe, larger than one buffer
	if err := d.WriteFile(ctx, sb.ID, "/opt/farstar/bin/agent", bytes.NewReader(payload), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got := f.files[sb.ID]["/opt/farstar/bin/agent"]
	if !bytes.Equal(got.data, payload) {
		t.Fatalf("uploaded %d bytes, want %d", len(got.data), len(payload))
	}
	if got.mode != "0755" {
		t.Errorf("mode = %q, want 0755", got.mode)
	}

	// Mode 0 leaves the permissions alone.
	if err := d.WriteFile(ctx, sb.ID, "/tmp/plain", strings.NewReader("x"), 0); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got := f.files[sb.ID]["/tmp/plain"]; got.mode != "0644" || string(got.data) != "x" {
		t.Errorf("plain file = %+v", got)
	}

	wantKind(t, d.WriteFile(ctx, sb.ID, "relative/path", strings.NewReader("x"), 0o644), provider.KindInvalid)
	wantKind(t, d.WriteFile(ctx, sb.ID, "/dir/", strings.NewReader("x"), 0o644), provider.KindInvalid)
	wantKind(t, d.WriteFile(ctx, "missing", "/tmp/x", strings.NewReader("x"), 0o644), provider.KindNotFound)

	f.fail("upload", 1, http.StatusInternalServerError, "disk full")
	wantKind(t, d.WriteFile(ctx, sb.ID, "/tmp/y", strings.NewReader("x"), 0o644), provider.KindUnavailable)
}

func TestGetAndDelete(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := d.Get(ctx, sb.ID)
	if err != nil || got.ID != sb.ID || got.State != provider.StateRunning {
		t.Fatalf("Get = %+v, %v", got, err)
	}

	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if f.count() != 0 {
		t.Fatalf("sandbox still exists after Delete")
	}
	_, err = d.Get(ctx, sb.ID)
	wantKind(t, err, provider.KindNotFound)

	// Already deleted, and never existed: both are fine.
	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if err := d.Delete(ctx, "never-existed"); err != nil {
		t.Fatalf("Delete of unknown sandbox: %v", err)
	}
}

func TestDeleteRetriesDuringStateChange(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.fail("delete", 2, http.StatusConflict, "Sandbox state change in progress")
	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if f.count() != 0 {
		t.Fatalf("sandbox still exists")
	}

	// A sandbox Daytona still lists as destroyed reads as not found.
	f.mu.Lock()
	f.sandboxes["old"] = &fakeSandbox{sandbox: sandbox{ID: "old", State: stateDestroyed}}
	f.mu.Unlock()
	_, err = d.Get(ctx, "old")
	wantKind(t, err, provider.KindNotFound)

	f.fail("delete", -1, http.StatusInternalServerError, "boom")
	wantKind(t, d.Delete(ctx, "old"), provider.KindUnavailable)
}

func TestStopStart(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := d.Stop(ctx, sb.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	got, _ := d.Get(ctx, sb.ID)
	if got.State != provider.StateStopped {
		t.Fatalf("state after Stop = %s", got.State)
	}
	if err := d.Stop(ctx, sb.ID); err != nil {
		t.Fatalf("Stop of a stopped sandbox: %v", err)
	}
	// Exec on a stopped sandbox is a retryable condition, not a bad request.
	_, err = d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindUnavailable)

	if err := d.Start(ctx, sb.ID); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res, err := d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{}); err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec after Start: %+v, %v", res, err)
	}
	wantKind(t, d.Stop(ctx, "missing"), provider.KindNotFound)
	wantKind(t, d.Start(ctx, "missing"), provider.KindNotFound)
}

func TestSnapshot(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ref, err := d.Snapshot(ctx, sb.ID, "snap-1")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if ref != "snap-1" || f.snapshots[ref].State != "active" {
		t.Fatalf("ref %q, snapshots %v", ref, f.snapshots)
	}
	// The reference is valid as Spec.Snapshot.
	if _, err := d.Create(ctx, provider.Spec{Snapshot: ref}); err != nil {
		t.Fatalf("Create from snapshot: %v", err)
	}
	if got := f.createBodies[len(f.createBodies)-1].Snapshot; got != ref {
		t.Fatalf("create used snapshot %q", got)
	}
	if err := d.DeleteSnapshot(ctx, ref); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if len(f.snapshots) != 0 {
		t.Fatalf("snapshot still exists")
	}
	if err := d.DeleteSnapshot(ctx, ref); err != nil {
		t.Fatalf("DeleteSnapshot of a missing snapshot: %v", err)
	}
	_, err = d.Snapshot(ctx, "missing", "snap-2")
	wantKind(t, err, provider.KindNotFound)

	// A sandbox class that cannot be snapshotted answers 422.
	f.fail("snapshot", 1, http.StatusUnprocessableEntity, "snapshot is not supported for this sandbox")
	_, err = d.Snapshot(ctx, sb.ID, "snap-3")
	wantKind(t, err, provider.KindUnsupported)
}

func TestErrorKinds(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		message  string
		kind     provider.Kind
		failover bool
	}{
		{"bad key", 401, "Invalid API key", provider.KindAuth, true},
		{"forbidden", 403, "Forbidden resource", provider.KindAuth, true},
		{"cpu quota", 403, "Total CPU quota exceeded (12 > 10)", provider.KindCapacity, true},
		{"disk limit", 400, "Total disk limit exceeded. Maximum allowed: 30GiB", provider.KindCapacity, true},
		{"no runners", 503, "No available runners", provider.KindCapacity, true},
		{"placement", 409, "PLACEMENT_UNAVAILABLE", provider.KindCapacity, true},
		{"payment required", 402, "Organization is suspended", provider.KindCapacity, true},
		{"rate limited", 429, "Rate limit exceeded", provider.KindRateLimited, true},
		{"validation", 400, "cpu must be a positive number", provider.KindInvalid, false},
		{"unprocessable", 422, "snapshot my-snap is not active", provider.KindInvalid, false},
		{"unsupported class", 422, "fork is not supported for this sandbox", provider.KindUnsupported, false},
		{"snapshot missing", 404, "Snapshot my-snap not found", provider.KindNotFound, false},
		{"conflict", 409, "Sandbox state change in progress", provider.KindUnavailable, true},
		{"server error", 500, "Internal server error", provider.KindUnavailable, true},
		{"bad gateway", 502, "Bad Gateway", provider.KindUnavailable, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			d := f.driver(nil)
			f.fail("create", -1, tc.status, tc.message)
			_, err := d.Create(context.Background(), provider.Spec{})
			wantKind(t, err, tc.kind)
			var pe *provider.Error
			errors.As(err, &pe)
			if pe.Failover() != tc.failover {
				t.Errorf("Failover = %v, want %v", pe.Failover(), tc.failover)
			}
			if pe.Op != "create" {
				t.Errorf("Op = %q", pe.Op)
			}
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("error %q lost Daytona's message %q", err, tc.message)
			}
			if statusOf(err) != tc.status {
				t.Errorf("statusOf = %d, want %d", statusOf(err), tc.status)
			}
		})
	}
}

func TestErrorKindsOutsideHTTP(t *testing.T) {
	f := newFake(t)
	ctx := context.Background()

	// A rejected key.
	bad, err := New(provider.Credentials{"api_key": "wrong", "api_url": f.srv.URL + "/api"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = bad.Get(ctx, "x")
	wantKind(t, err, provider.KindAuth)

	// Validation errors arrive as a list of messages.
	d := f.driver(nil)
	f.mu.Lock()
	f.failures["create"] = &injected{times: 1, status: 400, body: `{"statusCode":400,"message":["cpu must be an integer","disk must be positive"],"error":"Bad Request"}`}
	f.mu.Unlock()
	_, err = d.Create(ctx, provider.Spec{})
	wantKind(t, err, provider.KindInvalid)
	if !strings.Contains(err.Error(), "cpu must be an integer; disk must be positive") {
		t.Errorf("error %q lost the validation messages", err)
	}

	// A non-JSON body from a proxy in front of the API.
	f.mu.Lock()
	f.failures["get"] = &injected{times: 1, status: 503, body: "<html>upstream connect error</html>"}
	f.mu.Unlock()
	_, err = d.Get(ctx, "x")
	wantKind(t, err, provider.KindUnavailable)

	// Caller deadline.
	short, cancel := context.WithTimeout(ctx, time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	_, err = d.Get(short, "x")
	wantKind(t, err, provider.KindUnavailable)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v does not wrap context.DeadlineExceeded", err)
	}

	// The service is unreachable, and the API key never leaks into errors.
	f.srv.Close()
	_, err = d.Get(ctx, "x")
	wantKind(t, err, provider.KindUnavailable)
	if strings.Contains(err.Error(), fakeAPIKey) {
		t.Errorf("error leaks the API key: %v", err)
	}
	_, err = d.Create(ctx, provider.Spec{})
	wantKind(t, err, provider.KindUnavailable)
}

func TestEveryCallHasATimeout(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// A control call that never answers ends at the per-call timeout even
	// when the caller's context has no deadline.
	block := make(chan struct{})
	defer close(block)
	hang := newFake(t)
	hang.srv.Config.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block })
	hd := hang.driver(nil)
	hd.callTimeout = 50 * time.Millisecond
	start := time.Now()
	_, err = hd.Get(context.Background(), sb.ID)
	wantKind(t, err, provider.KindUnavailable)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Get did not time out")
	}
}
