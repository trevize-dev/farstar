package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// These are integration tests against the local Docker daemon. Everything
// they create carries testLabel, and cleanup removes exactly the containers,
// images and networks with that label. Nothing else is ever removed; there is
// deliberately no prune of any kind in this file.
const (
	testLabelKey   = "farstar-test"
	testLabelValue = "docker-driver"
	testLabel      = testLabelKey + "=" + testLabelValue
	testImage      = "alpine:3"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if dockerAvailable() == nil {
		sweep()
	}
	os.Exit(code)
}

// dockerAvailable reports why the daemon cannot be used, or nil.
func dockerAvailable() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker info failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// rawDocker runs the docker CLI directly, outside the driver.
func rawDocker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// sweep removes every container, image and network labelled testLabel, and
// only those.
func sweep() {
	filter := "label=" + testLabel
	if out, err := rawDocker("ps", "--all", "--quiet", "--no-trunc", "--filter", filter); err == nil {
		for _, id := range strings.Fields(out) {
			rawDocker("rm", "--force", "--volumes", id)
		}
	}
	if out, err := rawDocker("images", "--quiet", "--no-trunc", "--filter", filter); err == nil {
		for _, id := range strings.Fields(out) {
			rawDocker("image", "rm", id)
		}
	}
	if out, err := rawDocker("network", "ls", "--quiet", "--no-trunc", "--filter", filter); err == nil {
		for _, id := range strings.Fields(out) {
			rawDocker("network", "rm", id)
		}
	}
}

func newTestDriver(t *testing.T, creds provider.Credentials) *Driver {
	t.Helper()
	if err := dockerAvailable(); err != nil {
		t.Skipf("skipping Docker integration test: the local Docker daemon is not usable: %v", err)
	}
	d, err := New(creds)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func testSpec() provider.Spec {
	return provider.Spec{
		Image:  testImage,
		Labels: map[string]string{testLabelKey: testLabelValue},
	}
}

// mustCreate creates a sandbox and registers its removal.
func mustCreate(t *testing.T, d *Driver, spec provider.Spec) provider.Sandbox {
	t.Helper()
	sb, err := d.Create(testCtx(t), spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := d.Delete(ctx, sb.ID); err != nil {
			t.Errorf("cleanup Delete(%s): %v", sb.ID, err)
		}
	})
	return sb
}

func mustExec(t *testing.T, d *Driver, id string, cmd ...string) provider.ExecResult {
	t.Helper()
	res, err := d.Exec(testCtx(t), id, cmd, provider.ExecOptions{})
	if err != nil {
		t.Fatalf("Exec %v: %v", cmd, err)
	}
	return res
}

func wantKind(t *testing.T, what string, err error, kind provider.Kind) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: got no error, want %s", what, kind)
		return
	}
	var pe *provider.Error
	if !errors.As(err, &pe) {
		t.Errorf("%s: error %v (%T) is not a *provider.Error", what, err, err)
		return
	}
	if pe.Kind != kind {
		t.Errorf("%s: got kind %s, want %s (%v)", what, pe.Kind, kind, err)
	}
	if pe.Provider != Name {
		t.Errorf("%s: got provider %q, want %q", what, pe.Provider, Name)
	}
}

func TestRegisteredAndCapabilities(t *testing.T) {
	drv, err := provider.New(Name, nil)
	if err != nil {
		t.Fatalf("provider.New: %v", err)
	}
	if drv.Name() != "docker" {
		t.Errorf("Name() = %q", drv.Name())
	}
	if _, ok := drv.(provider.Stopper); !ok {
		t.Error("driver does not implement provider.Stopper")
	}
	if _, ok := drv.(provider.Snapshotter); !ok {
		t.Error("driver does not implement provider.Snapshotter")
	}
	if _, ok := drv.(provider.Forker); ok {
		t.Error("driver implements provider.Forker but advertises Fork=false")
	}
	want := provider.Capabilities{CustomImage: true, Stop: true, Snapshot: true}
	got := drv.Capabilities()
	if got.CustomImage != want.CustomImage || got.Stop != want.Stop || got.Snapshot != want.Snapshot ||
		got.MemorySnapshot || got.Fork || got.NativeEgressPolicy || got.GPU || got.MaxLifetime != 0 || len(got.Regions) != 0 {
		t.Errorf("Capabilities() = %+v, want %+v", got, want)
	}
}

func TestClassify(t *testing.T) {
	cases := map[string]provider.Kind{
		"Error response from daemon: No such container: abc":                                                provider.KindNotFound,
		"Error response from daemon: No such image: farstar-snapshot/x:y":                                   provider.KindNotFound,
		"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?": provider.KindUnavailable,
		"failed to connect to the docker API at unix:///nope.sock":                                          provider.KindUnavailable,
		"Unable to find image 'x:latest' locally\ndocker: Error response from daemon: pull access denied for x, repository does not exist or may require 'docker login'": provider.KindInvalid,
		"docker: invalid reference format":                             provider.KindInvalid,
		"Error response from daemon: container abc is not running":     provider.KindInvalid,
		"Error response from daemon: network nope not found":           provider.KindInvalid,
		"toomanyrequests: You have reached your pull rate limit.":      provider.KindRateLimited,
		"Error response from daemon: something nobody has seen before": provider.KindUnavailable,
	}
	for msg, want := range cases {
		if got := classify(msg); got != want {
			t.Errorf("classify(%q) = %s, want %s", msg, got, want)
		}
	}
}

func TestLifecycle(t *testing.T) {
	d := newTestDriver(t, nil)
	ctx := testCtx(t)

	spec := testSpec()
	spec.CPU = 0.5
	spec.MemoryMB = 128
	spec.Env = map[string]string{"FARSTAR_SPEC_ENV": "from spec", "EMPTY": ""}
	spec.Labels["farstar.sandbox-id"] = "sbx_" + randomSuffix(t)
	sb := mustCreate(t, d, spec)

	if len(sb.ID) != 64 {
		t.Errorf("sandbox ID %q is not a full container ID", sb.ID)
	}
	if sb.State != provider.StateRunning {
		t.Errorf("state after Create = %s, want running", sb.State)
	}
	if time.Since(sb.CreatedAt) > 10*time.Minute || sb.CreatedAt.IsZero() {
		t.Errorf("CreatedAt = %v", sb.CreatedAt)
	}

	// Labels and limits as the daemon sees them.
	out, err := rawDocker("inspect", "--format",
		`{{index .Config.Labels "farstar.managed"}}|{{index .Config.Labels "farstar.sandbox-id"}}|{{index .Config.Labels "farstar-test"}}|{{.HostConfig.NanoCpus}}|{{.HostConfig.Memory}}|{{.HostConfig.Init}}`, sb.ID)
	if err != nil {
		t.Fatalf("docker inspect: %v: %s", err, out)
	}
	wantInspect := fmt.Sprintf("true|%s|docker-driver|500000000|%d|true", spec.Labels["farstar.sandbox-id"], 128<<20)
	if out != wantInspect {
		t.Errorf("inspect = %q, want %q", out, wantInspect)
	}

	// Exec: stdout, stderr, exit code.
	res := mustExec(t, d, sb.ID, "sh", "-c", "echo out; echo err >&2; exit 7")
	if string(res.Stdout) != "out\n" || string(res.Stderr) != "err\n" || res.ExitCode != 7 {
		t.Errorf("Exec = exit %d stdout %q stderr %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if res := mustExec(t, d, sb.ID, "true"); res.ExitCode != 0 {
		t.Errorf("true exited %d", res.ExitCode)
	}
	// A command that does not exist is an exit status, not a driver error.
	if res := mustExec(t, d, sb.ID, "farstar-no-such-command"); res.ExitCode == 0 {
		t.Errorf("missing command exited 0")
	}

	// Env from Spec and from ExecOptions, including awkward values.
	awkward := "a b=c \"quoted\" $HOME\nsecond line"
	res, err = d.Exec(ctx, sb.ID, []string{"sh", "-c", `printf '%s|%s|%s|%s' "$FARSTAR_SPEC_ENV" "$EXEC_ENV" "${EMPTY-unset}" "$AWKWARD"`},
		provider.ExecOptions{Env: map[string]string{"EXEC_ENV": "from exec", "AWKWARD": awkward}})
	if err != nil {
		t.Fatalf("Exec with env: %v", err)
	}
	if want := "from spec|from exec||" + awkward; string(res.Stdout) != want {
		t.Errorf("env output = %q, want %q", res.Stdout, want)
	}

	// The agent reaches a relay on the host through this name.
	if res := mustExec(t, d, sb.ID, "grep", "-c", "host.docker.internal", "/etc/hosts"); res.ExitCode != 0 {
		t.Errorf("host.docker.internal is not in /etc/hosts: %s%s", res.Stdout, res.Stderr)
	}

	// WriteFile: new parent directories, mode, binary content.
	payload := append([]byte("#!/bin/sh\necho agent\n"), 0, 1, 2, 0xff)
	target := "/opt/farstar/deep/nested dir/agent"
	if err := d.WriteFile(ctx, sb.ID, target, bytes.NewReader(payload), 0o750); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if res := mustExec(t, d, sb.ID, "cat", target); !bytes.Equal(res.Stdout, payload) {
		t.Errorf("read back %q, want %q", res.Stdout, payload)
	}
	if res := mustExec(t, d, sb.ID, "stat", "-c", "%a %U %s", target); strings.TrimSpace(string(res.Stdout)) != fmt.Sprintf("750 root %d", len(payload)) {
		t.Errorf("stat = %q", res.Stdout)
	}
	// Overwrite, and leave an existing directory's mode alone.
	if err := d.WriteFile(ctx, sb.ID, "/tmp/note", strings.NewReader("one"), 0o600); err != nil {
		t.Fatalf("WriteFile /tmp/note: %v", err)
	}
	if err := d.WriteFile(ctx, sb.ID, "/tmp/note", strings.NewReader("two"), 0); err != nil {
		t.Fatalf("WriteFile /tmp/note again: %v", err)
	}
	if res := mustExec(t, d, sb.ID, "sh", "-c", "cat /tmp/note; stat -c ' %a' /tmp/note; stat -c '%a' /tmp"); string(res.Stdout) != "two 644\n1777\n" {
		t.Errorf("after overwrite = %q", res.Stdout)
	}
	// A large file goes through the spool.
	big := bytes.Repeat([]byte("farstar!"), 1<<20) // 8 MiB
	if err := d.WriteFile(ctx, sb.ID, "/tmp/big", bytes.NewReader(big), 0o644); err != nil {
		t.Fatalf("WriteFile big: %v", err)
	}
	if res := mustExec(t, d, sb.ID, "sh", "-c", "wc -c < /tmp/big"); strings.TrimSpace(string(res.Stdout)) != fmt.Sprint(len(big)) {
		t.Errorf("big file size = %q", res.Stdout)
	}
	wantKind(t, "WriteFile relative path", d.WriteFile(ctx, sb.ID, "relative/path", strings.NewReader("x"), 0o644), provider.KindInvalid)
	wantKind(t, "WriteFile directory path", d.WriteFile(ctx, sb.ID, "/tmp/", strings.NewReader("x"), 0o644), provider.KindInvalid)

	// Detached exec returns at once and keeps running.
	start := time.Now()
	if _, err := d.Exec(ctx, sb.ID, []string{"sh", "-c", "sleep 1; echo $MARK > /tmp/detached"},
		provider.ExecOptions{Detach: true, Env: map[string]string{"MARK": "done"}}); err != nil {
		t.Fatalf("Exec detach: %v", err)
	}
	if took := time.Since(start); took > 900*time.Millisecond {
		t.Errorf("detached Exec took %v; it waited for the command", took)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if res := mustExec(t, d, sb.ID, "cat", "/tmp/detached"); string(res.Stdout) == "done\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("detached command never wrote its file")
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Stop keeps the disk; Exec on a stopped sandbox is an error.
	stopper := provider.Stopper(d)
	if err := stopper.Stop(ctx, sb.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got, err := d.Get(ctx, sb.ID); err != nil || got.State != provider.StateStopped {
		t.Fatalf("Get after Stop = %+v, %v; want stopped", got, err)
	}
	_, err = d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, "Exec on stopped sandbox", err, provider.KindInvalid)
	if err := stopper.Stop(ctx, sb.ID); err != nil {
		t.Errorf("second Stop: %v", err)
	}
	if err := stopper.Start(ctx, sb.ID); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got, err := d.Get(ctx, sb.ID); err != nil || got.State != provider.StateRunning {
		t.Fatalf("Get after Start = %+v, %v; want running", got, err)
	}
	if err := stopper.Start(ctx, sb.ID); err != nil {
		t.Errorf("second Start: %v", err)
	}
	if res := mustExec(t, d, sb.ID, "cat", "/tmp/note"); string(res.Stdout) != "two" {
		t.Errorf("file after stop/start = %q, want it preserved", res.Stdout)
	}

	// Snapshot, then create a second sandbox from it.
	snapshotter := provider.Snapshotter(d)
	ref, err := snapshotter.Snapshot(ctx, sb.ID, "Lifecycle Test/"+randomSuffix(t))
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	t.Cleanup(func() {
		if err := d.DeleteSnapshot(context.Background(), ref); err != nil {
			t.Errorf("cleanup DeleteSnapshot(%s): %v", ref, err)
		}
	})
	if !strings.HasPrefix(ref, SnapshotRepoPrefix+"lifecycle-test-") {
		t.Errorf("snapshot ref = %q", ref)
	}
	// The snapshot must carry the test label so sweep() can find it.
	if out, err := rawDocker("images", "--quiet", "--filter", "label="+testLabel, ref); err != nil || out == "" {
		t.Errorf("snapshot image %s does not carry %s (%v)", ref, testLabel, err)
	}

	restoredSpec := provider.Spec{
		Snapshot: ref,
		Env:      map[string]string{"FARSTAR_SPEC_ENV": "restored"},
		Labels:   map[string]string{testLabelKey: testLabelValue, "farstar.sandbox-id": "sbx_restored"},
	}
	restored := mustCreate(t, d, restoredSpec)
	if restored.ID == sb.ID {
		t.Fatal("create from snapshot returned the original sandbox")
	}
	if res := mustExec(t, d, restored.ID, "sh", "-c", `cat /tmp/note "/opt/farstar/deep/nested dir/agent" | wc -c; printf %s "$FARSTAR_SPEC_ENV"`); strings.TrimSpace(string(res.Stdout)) != fmt.Sprintf("%d\nrestored", 3+len(payload)) {
		t.Errorf("restored sandbox content = %q (stderr %q)", res.Stdout, res.Stderr)
	}
	out, err = rawDocker("inspect", "--format", `{{index .Config.Labels "farstar.sandbox-id"}}|{{index .Config.Labels "farstar.idempotency-key"}}`, restored.ID)
	if err != nil || out != "sbx_restored|" {
		t.Errorf("restored labels = %q, %v", out, err)
	}

	// A snapshot in use cannot be deleted; afterwards it can, twice.
	wantKind(t, "DeleteSnapshot in use", snapshotter.DeleteSnapshot(ctx, ref), provider.KindInvalid)
	if err := d.Delete(ctx, restored.ID); err != nil {
		t.Fatalf("Delete restored: %v", err)
	}
	if err := snapshotter.DeleteSnapshot(ctx, ref); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if err := snapshotter.DeleteSnapshot(ctx, ref); err != nil {
		t.Errorf("second DeleteSnapshot: %v", err)
	}
	_, err = d.Create(ctx, provider.Spec{Snapshot: ref, Labels: map[string]string{testLabelKey: testLabelValue}})
	wantKind(t, "Create from deleted snapshot", err, provider.KindNotFound)

	// Delete, twice.
	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, err = d.Get(ctx, sb.ID)
	wantKind(t, "Get after Delete", err, provider.KindNotFound)
	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Errorf("second Delete: %v", err)
	}
}

func TestCreateIdempotent(t *testing.T) {
	d := newTestDriver(t, nil)
	ctx := testCtx(t)

	spec := testSpec()
	spec.IdempotencyKey = "test key/" + randomSuffix(t)
	first := mustCreate(t, d, spec)
	second, err := d.Create(ctx, spec)
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if second.ID != first.ID {
		t.Errorf("second Create made a new sandbox %s, want %s", second.ID, first.ID)
	}

	// A stopped sandbox is returned as it is, not replaced.
	if err := d.Stop(ctx, first.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	third, err := d.Create(ctx, spec)
	if err != nil {
		t.Fatalf("Create for stopped sandbox: %v", err)
	}
	if third.ID != first.ID || third.State != provider.StateStopped {
		t.Errorf("Create for stopped sandbox = %+v, want %s stopped", third, first.ID)
	}

	// Concurrent creates with one new key yield exactly one container.
	raceSpec := testSpec()
	raceSpec.IdempotencyKey = "race-" + randomSuffix(t)
	const n = 6
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sb, err := d.Create(ctx, raceSpec)
			ids[i], errs[i] = sb.ID, err
		}()
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, id := range ids {
			if id != "" {
				d.Delete(context.Background(), id)
			}
		}
	})
	for i := range n {
		if errs[i] != nil {
			t.Errorf("concurrent Create %d: %v", i, errs[i])
		} else if ids[i] != ids[0] {
			t.Errorf("concurrent Create %d = %s, want %s", i, ids[i], ids[0])
		}
	}
	out, err := rawDocker("ps", "--all", "--quiet", "--filter", "label="+LabelIdempotencyKey+"="+raceSpec.IdempotencyKey)
	if err != nil || len(strings.Fields(out)) != 1 {
		t.Errorf("containers for the raced key = %q (%v), want exactly one", out, err)
	}
}

func TestNotFound(t *testing.T) {
	d := newTestDriver(t, nil)
	ctx := testCtx(t)
	missing := strings.Repeat("0123456789abcdef", 4)

	for _, id := range []string{missing, "", "--help", "has space"} {
		_, err := d.Get(ctx, id)
		wantKind(t, fmt.Sprintf("Get(%q)", id), err, provider.KindNotFound)
		_, err = d.Exec(ctx, id, []string{"true"}, provider.ExecOptions{})
		wantKind(t, fmt.Sprintf("Exec(%q)", id), err, provider.KindNotFound)
		_, err = d.Exec(ctx, id, []string{"true"}, provider.ExecOptions{Detach: true})
		wantKind(t, fmt.Sprintf("Exec detach(%q)", id), err, provider.KindNotFound)
		wantKind(t, fmt.Sprintf("WriteFile(%q)", id), d.WriteFile(ctx, id, "/tmp/x", strings.NewReader("x"), 0o644), provider.KindNotFound)
		wantKind(t, fmt.Sprintf("Stop(%q)", id), d.Stop(ctx, id), provider.KindNotFound)
		wantKind(t, fmt.Sprintf("Start(%q)", id), d.Start(ctx, id), provider.KindNotFound)
		_, err = d.Snapshot(ctx, id, "x")
		wantKind(t, fmt.Sprintf("Snapshot(%q)", id), err, provider.KindNotFound)
		// Delete is the exception: a missing sandbox is not an error.
		if err := d.Delete(ctx, id); err != nil {
			t.Errorf("Delete(%q): %v", id, err)
		}
	}

	_, err := d.Create(ctx, provider.Spec{Snapshot: SnapshotRepoPrefix + "never-existed:000000", Labels: map[string]string{testLabelKey: testLabelValue}})
	wantKind(t, "Create from missing snapshot", err, provider.KindNotFound)
	if err := d.DeleteSnapshot(ctx, SnapshotRepoPrefix+"never-existed:000000"); err != nil {
		t.Errorf("DeleteSnapshot of a missing snapshot: %v", err)
	}
}

func TestInvalidRequests(t *testing.T) {
	d := newTestDriver(t, nil)
	ctx := testCtx(t)
	labels := map[string]string{testLabelKey: testLabelValue}

	cases := map[string]provider.Spec{
		"no image":               {Labels: labels},
		"malformed image":        {Image: "NOT A VALID IMAGE", Labels: labels},
		"flag as image":          {Image: "--privileged", Labels: labels},
		"image that never exist": {Image: "farstar-test-no-such-repository-" + randomSuffix(t) + ":nope", Labels: labels},
		"bad env key":            {Image: testImage, Labels: labels, Env: map[string]string{"A=B": "x"}},
		"foreign snapshot":       {Snapshot: testImage, Labels: labels},
		"tiny memory":            {Image: testImage, Labels: labels, MemoryMB: 1},
	}
	for name, spec := range cases {
		sb, err := d.Create(ctx, spec)
		if err == nil {
			d.Delete(ctx, sb.ID)
		}
		wantKind(t, "Create with "+name, err, provider.KindInvalid)
	}

	_, err := d.Create(ctx, provider.Spec{Image: testImage, Labels: labels, GPU: "a100"})
	wantKind(t, "Create with GPU", err, provider.KindUnsupported)

	// Snapshot deletion never touches images that are not snapshots.
	wantKind(t, "DeleteSnapshot of a normal image", d.DeleteSnapshot(ctx, testImage), provider.KindInvalid)

	// No failed Create may leave a container behind.
	out, err := rawDocker("ps", "--all", "--quiet", "--filter", "label="+testLabel, "--filter", "status=created")
	if err != nil || out != "" {
		t.Errorf("failed creates left containers behind: %q (%v)", out, err)
	}
}

func TestUnavailable(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("skipping: docker CLI not installed: %v", err)
	}
	d, err := New(provider.Credentials{"host": "unix:///nonexistent/farstar-test-docker.sock"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := testCtx(t)
	id := strings.Repeat("ab", 32)
	_, err = d.Get(ctx, id)
	wantKind(t, "Get on unreachable daemon", err, provider.KindUnavailable)
	_, err = d.Create(ctx, provider.Spec{Image: testImage, IdempotencyKey: "k"})
	wantKind(t, "Create on unreachable daemon", err, provider.KindUnavailable)
	_, err = d.Exec(ctx, id, []string{"true"}, provider.ExecOptions{})
	wantKind(t, "Exec on unreachable daemon", err, provider.KindUnavailable)
	// Delete must not report success when it could not look.
	wantKind(t, "Delete on unreachable daemon", d.Delete(ctx, id), provider.KindUnavailable)

	missing := &Driver{bin: "farstar-test-no-such-docker-binary", env: os.Environ(), keepAlives: defaultKeepAlives}
	_, err = missing.Get(ctx, id)
	wantKind(t, "Get without docker CLI", err, provider.KindUnavailable)
}

func TestKeepAliveFallback(t *testing.T) {
	cases := map[string]keepAlive{
		// Starts, then exits at once: what an old busybox does with
		// "sleep infinity".
		"keep-alive exits":   {entrypoint: "sleep", args: []string{"not-a-duration"}},
		"keep-alive missing": {entrypoint: "/farstar-test-no-such-binary"},
	}
	for name, broken := range cases {
		t.Run(name, func(t *testing.T) {
			d := newTestDriver(t, nil)
			d.keepAlives = []keepAlive{broken, defaultKeepAlives[1]}
			spec := testSpec()
			spec.IdempotencyKey = "fallback-" + randomSuffix(t)
			sb := mustCreate(t, d, spec)
			if sb.State != provider.StateRunning {
				t.Errorf("state = %s, want running", sb.State)
			}
			if res := mustExec(t, d, sb.ID, "echo", "ok"); string(res.Stdout) != "ok\n" {
				t.Errorf("Exec after fallback = %q", res.Stdout)
			}
			// The shell loop must still stop promptly.
			start := time.Now()
			if err := d.Stop(testCtx(t), sb.ID); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if took := time.Since(start); took > stopGrace {
				t.Errorf("Stop took %v: the keep-alive ignored SIGTERM", took)
			}
			out, err := rawDocker("ps", "--all", "--quiet", "--filter", "label="+LabelIdempotencyKey+"="+spec.IdempotencyKey)
			if err != nil || len(strings.Fields(out)) != 1 {
				t.Errorf("containers after fallback = %q (%v), want exactly one", out, err)
			}
		})
	}

	t.Run("nothing works", func(t *testing.T) {
		d := newTestDriver(t, nil)
		d.keepAlives = []keepAlive{cases["keep-alive exits"], cases["keep-alive missing"]}
		spec := testSpec()
		spec.IdempotencyKey = "fallback-" + randomSuffix(t)
		sb, err := d.Create(testCtx(t), spec)
		if err == nil {
			d.Delete(context.Background(), sb.ID)
		}
		wantKind(t, "Create with no working keep-alive", err, provider.KindInvalid)
		out, err := rawDocker("ps", "--all", "--quiet", "--filter", "label="+LabelIdempotencyKey+"="+spec.IdempotencyKey)
		if err != nil || out != "" {
			t.Errorf("failed Create left a container behind: %q (%v)", out, err)
		}
	})
}

func TestContextDeadline(t *testing.T) {
	d := newTestDriver(t, nil)
	sb := mustCreate(t, d, testSpec())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, err := d.Exec(ctx, sb.ID, []string{"sleep", "60"}, provider.ExecOptions{})
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("Exec returned %v after a 1s deadline", took)
	}
	wantKind(t, "Exec past its deadline", err, provider.KindUnavailable)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v does not wrap context.DeadlineExceeded", err)
	}

	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, err = d.Get(cancelled, sb.ID)
	wantKind(t, "Get with cancelled ctx", err, provider.KindUnavailable)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v does not wrap context.Canceled", err)
	}
}

func TestNetworkCredential(t *testing.T) {
	d := newTestDriver(t, nil)
	network := "farstar-test-" + randomSuffix(t)
	if out, err := rawDocker("network", "create", "--label", testLabel, network); err != nil {
		t.Fatalf("docker network create: %v: %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := rawDocker("network", "rm", network); err != nil {
			t.Errorf("docker network rm %s: %v: %s", network, err, out)
		}
	})

	d, err := New(provider.Credentials{"network": network})
	if err != nil {
		t.Fatal(err)
	}
	sb := mustCreate(t, d, testSpec())
	out, err := rawDocker("inspect", "--format", "{{range $name, $_ := .NetworkSettings.Networks}}{{$name}}{{end}}", sb.ID)
	if err != nil || out != network {
		t.Errorf("container networks = %q (%v), want %q", out, err, network)
	}
	if res := mustExec(t, d, sb.ID, "grep", "-c", "host.docker.internal", "/etc/hosts"); res.ExitCode != 0 {
		t.Errorf("host.docker.internal missing on a custom network")
	}

	bad, err := New(provider.Credentials{"network": "farstar-test-no-such-network"})
	if err != nil {
		t.Fatal(err)
	}
	created, err := bad.Create(testCtx(t), testSpec())
	if err == nil {
		bad.Delete(context.Background(), created.ID)
	}
	wantKind(t, "Create on a missing network", err, provider.KindInvalid)
}

// TestRefusesUnmanaged checks that a container Farstar did not create is
// invisible to Get and cannot be stopped, snapshotted or deleted.
func TestRefusesUnmanaged(t *testing.T) {
	d := newTestDriver(t, nil)
	ctx := testCtx(t)
	// Make sure the image is local before using the CLI directly.
	mustCreate(t, d, testSpec())

	id, err := rawDocker("run", "--detach", "--label", testLabel, testImage, "sleep", "300")
	if err != nil {
		t.Fatalf("docker run: %v: %s", err, id)
	}
	t.Cleanup(func() { rawDocker("rm", "--force", id) })

	_, err = d.Get(ctx, id)
	wantKind(t, "Get unmanaged", err, provider.KindNotFound)
	wantKind(t, "Stop unmanaged", d.Stop(ctx, id), provider.KindNotFound)
	_, err = d.Snapshot(ctx, id, "x")
	wantKind(t, "Snapshot unmanaged", err, provider.KindNotFound)
	wantKind(t, "Delete unmanaged", d.Delete(ctx, id), provider.KindInvalid)

	if out, err := rawDocker("inspect", "--format", "{{.State.Status}}", id); err != nil || out != "running" {
		t.Errorf("unmanaged container is %q (%v), want it untouched and running", out, err)
	}
}

func TestIsDaemonError(t *testing.T) {
	cases := map[string]bool{
		"Error response from daemon: container abc is not running":                       true,
		"Cannot connect to the Docker daemon at unix:///var/run/docker.sock.":            true,
		"error during connect: Get http://x: dial unix: connect: connection refused":     true,
		"curl: (7) Failed to connect to localhost port 5432: Connection refused":         false,
		"psql: error: connection to server at \"db\" failed: Connection refused":         false,
		"nc: connect to 127.0.0.1 port 80 (tcp) failed: Connection refused\n":            false,
		"some output\nError response from daemon: printed by the command, not by docker": false,
	}
	for msg, want := range cases {
		if got := isDaemonError([]byte(msg)); got != want {
			t.Errorf("isDaemonError(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestStrippedEnv(t *testing.T) {
	env := []string{
		"PATH=/usr/bin",
		"HTTPS_PROXY=http://farstar:tok@egress:3128",
		"https_proxy=http://farstar:tok@egress:3128",
		"NO_PROXY=localhost",
		"NODE_USE_ENV_PROXY=1",
		"FARSTAR_TOKEN=abc",
		"OPENAI_API_KEY=fst_ph_0123456789",
		"SSL_CERT_FILE=/etc/farstar/bundle.pem",
		"USER_VAR=kept",
		"EMPTY_PROXY=",
		"HTTP_PROXY=",
		"BAD KEY=fst_ph_x",
	}
	got := strings.Join(strippedEnv(env), ",")
	want := "FARSTAR_TOKEN,HTTPS_PROXY,NODE_USE_ENV_PROXY,NO_PROXY,OPENAI_API_KEY,https_proxy"
	if got != want {
		t.Errorf("strippedEnv = %s, want %s", got, want)
	}
}

func TestNewPidsLimit(t *testing.T) {
	for v, want := range map[string]int{"": defaultPidsLimit, "0": 0, "100": 100} {
		d, err := New(provider.Credentials{"pids_limit": v})
		if err != nil {
			t.Fatalf("New(pids_limit=%q): %v", v, err)
		}
		if d.pidsLimit != want {
			t.Errorf("pids_limit %q: got %d, want %d", v, d.pidsLimit, want)
		}
	}
	for _, v := range []string{"-1", "x", "1.5"} {
		if _, err := New(provider.Credentials{"pids_limit": v}); err == nil {
			t.Errorf("New(pids_limit=%q) accepted it", v)
		}
	}
}

// TestSnapshotStripsSandboxEnv checks that a snapshot image carries no value
// of the per-sandbox variables, and that the new limits are applied.
func TestSnapshotStripsSandboxEnv(t *testing.T) {
	d := newTestDriver(t, nil)
	ctx := testCtx(t)
	spec := testSpec()
	spec.MemoryMB = 256
	spec.Env = map[string]string{
		"HTTPS_PROXY":    "http://farstar:egress-token-secret@egress:3128",
		"https_proxy":    "http://farstar:egress-token-secret@egress:3128",
		"NO_PROXY":       "localhost,relay",
		"FARSTAR_THING":  "agent-token-secret",
		"OPENAI_API_KEY": "fst_ph_placeholdervalue",
		"KEEP_ME":        "yes",
	}
	sb := mustCreate(t, d, spec)

	out, err := rawDocker("container", "inspect", "--format", "{{.HostConfig.PidsLimit}} {{.HostConfig.Memory}} {{.HostConfig.MemorySwap}}", sb.ID)
	if err != nil {
		t.Fatalf("inspect: %v: %s", err, out)
	}
	if want := fmt.Sprintf("%d %d %d", defaultPidsLimit, 256<<20, 256<<20); out != want {
		t.Errorf("limits = %q, want %q", out, want)
	}

	ref, err := d.Snapshot(ctx, sb.ID, "env-strip-"+randomSuffix(t))
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteSnapshot(context.Background(), ref) })

	out, err = rawDocker("image", "inspect", "--format", "{{json .Config.Env}}", ref)
	if err != nil {
		t.Fatalf("image inspect: %v: %s", err, out)
	}
	for _, leak := range []string{"egress-token-secret", "agent-token-secret", "fst_ph_", "relay"} {
		if strings.Contains(out, leak) {
			t.Errorf("snapshot env carries %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, `"KEEP_ME=yes"`) {
		t.Errorf("snapshot env lost KEEP_ME: %s", out)
	}

	// A sandbox from the snapshot sees the stripped variables as empty.
	sb2 := mustCreate(t, d, provider.Spec{Snapshot: ref, Labels: testSpec().Labels})
	res := mustExec(t, d, sb2.ID, "sh", "-c", `printf '%s|%s' "$HTTPS_PROXY" "$KEEP_ME"`)
	if got := string(res.Stdout); got != "|yes" {
		t.Errorf("env in restored sandbox = %q, want %q", got, "|yes")
	}
}

func TestWriteFileNilData(t *testing.T) {
	d := newTestDriver(t, nil)
	sb := mustCreate(t, d, testSpec())
	if err := d.WriteFile(testCtx(t), sb.ID, "/tmp/empty", nil, 0o644); err != nil {
		t.Fatalf("WriteFile(nil): %v", err)
	}
	res := mustExec(t, d, sb.ID, "sh", "-c", "wc -c < /tmp/empty")
	if got := strings.TrimSpace(string(res.Stdout)); got != "0" {
		t.Errorf("size = %q, want 0", got)
	}
}

func TestCreateRejectsNaNCPU(t *testing.T) {
	d, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, cpu := range []float64{math.NaN(), math.Inf(1)} {
		_, err := d.Create(context.Background(), provider.Spec{Image: testImage, CPU: cpu})
		wantKind(t, fmt.Sprintf("Create(CPU=%v)", cpu), err, provider.KindInvalid)
	}
}
