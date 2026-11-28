package e2b

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"slices"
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
	if pe.Provider != driverName || pe.Op == "" {
		t.Fatalf("error lacks provider or op: %+v", pe)
	}
}

func TestRegistered(t *testing.T) {
	if !slices.Contains(provider.Names(), "e2b") {
		t.Fatalf("e2b is not registered: %v", provider.Names())
	}
	drv, err := provider.New("e2b", provider.Credentials{"api_key": "k"})
	if err != nil {
		t.Fatalf("provider.New: %v", err)
	}
	if drv.Name() != "e2b" {
		t.Fatalf("Name() = %q", drv.Name())
	}
	if _, err := provider.New("e2b", provider.Credentials{}); err == nil {
		t.Fatal("provider.New without api_key succeeded")
	} else {
		wantKind(t, err, provider.KindAuth)
	}
}

func TestNewCredentials(t *testing.T) {
	d, err := New(provider.Credentials{"api_key": " k "})
	if err != nil {
		t.Fatal(err)
	}
	if d.apiKey != "k" || d.apiURL != "https://api.e2b.app" || d.domain != "e2b.app" || d.user != "root" || d.lifetime != time.Hour {
		t.Fatalf("unexpected defaults: %+v", d)
	}
	if got := d.envdURL("abc", d.domain); got != "https://49983-abc.e2b.app" {
		t.Fatalf("envd URL = %q", got)
	}

	d, err = New(provider.Credentials{"api_key": "k", "domain": "e2b.example.com", "timeout": "24h", "user": "user"})
	if err != nil {
		t.Fatal(err)
	}
	if d.apiURL != "https://api.e2b.example.com" || d.lifetime != 24*time.Hour || d.user != "user" {
		t.Fatalf("unexpected config: %+v", d)
	}
	if got := d.envdURL("abc", d.domain); got != "https://49983-abc.e2b.example.com" {
		t.Fatalf("envd URL = %q", got)
	}

	d, err = New(provider.Credentials{"api_key": "k", "domain": "x.test", "api_url": "http://localhost:3000/"})
	if err != nil {
		t.Fatal(err)
	}
	if d.apiURL != "http://localhost:3000" {
		t.Fatalf("api URL = %q", d.apiURL)
	}

	for name, creds := range map[string]provider.Credentials{
		"bad timeout":       {"api_key": "k", "timeout": "soon"},
		"timeout too long":  {"api_key": "k", "timeout": "25h"},
		"timeout too short": {"api_key": "k", "timeout": "5s"},
		"bad api_url":       {"api_key": "k", "api_url": "api.e2b.app"},
		"bad domain":        {"api_key": "k", "domain": "https://e2b.app"},
		"bad user":          {"api_key": "k", "user": "a:b"},
	} {
		if _, err := New(creds); err == nil {
			t.Errorf("%s: New succeeded", name)
		} else if provider.KindOf(err) != provider.KindInvalid {
			t.Errorf("%s: kind %s, want invalid", name, provider.KindOf(err))
		}
	}
}

func TestCapabilities(t *testing.T) {
	d, _ := New(provider.Credentials{"api_key": "k", "timeout": "2h"})
	got := d.Capabilities()
	if got.CustomImage || got.Fork || got.GPU || got.NativeEgressPolicy || len(got.Regions) != 0 {
		t.Fatalf("capabilities claim too much: %+v", got)
	}
	if !got.Stop || !got.Snapshot || !got.MemorySnapshot {
		t.Fatalf("capabilities claim too little: %+v", got)
	}
	if got.MaxLifetime != 2*time.Hour {
		t.Fatalf("MaxLifetime = %s", got.MaxLifetime)
	}
}

func TestCreate(t *testing.T) {
	f, d := newFake(t)
	f.envdNotReady = 2 // the proxy says "port is not open" twice before envd is up

	sb, err := d.Create(context.Background(), provider.Spec{
		Image:    "my-template",
		CPU:      2,
		MemoryMB: 1024,
		DiskGB:   50, // ignored: E2B sets disk on the template
		Env:      map[string]string{"FOO": "bar"},
		Labels:   map[string]string{"farstar-sandbox-id": "fs_123"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.ID == "" || sb.State != provider.StateRunning || sb.CreatedAt.IsZero() {
		t.Fatalf("unexpected sandbox: %+v", sb)
	}
	if len(f.creates) != 1 {
		t.Fatalf("got %d creates", len(f.creates))
	}
	body := f.creates[0]
	if body.TemplateID != "my-template" || body.Timeout != 3600 || body.CPUCount != 2 || body.MemoryMB != 1024 || body.AutoPause {
		t.Fatalf("unexpected create body: %+v", body)
	}
	if body.EnvVars["FOO"] != "bar" || body.Metadata["farstar-sandbox-id"] != "fs_123" {
		t.Fatalf("env or labels not sent: %+v", body)
	}
	if _, ok := body.Metadata[metaIdempotencyKey]; ok {
		t.Fatalf("idempotency metadata set without a key")
	}
	// Two failed probes and one that worked.
	if len(f.execs) != 1 || f.execs[0].req.Process.Cmd != "true" {
		t.Fatalf("readiness probe not run as expected: %+v", f.execs)
	}

	// Exec works straight away, with the token from the create response.
	res, err := d.Exec(context.Background(), sb.ID, []string{"true"}, provider.ExecOptions{})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec after Create: %+v, %v", res, err)
	}
	if f.count("GET /sandboxes/") != 0 {
		t.Fatalf("driver looked the sandbox up although Create returned its token")
	}
}

func TestCreateDefaultsAndSnapshot(t *testing.T) {
	f, d := newFake(t)
	if _, err := d.Create(context.Background(), provider.Spec{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(context.Background(), provider.Spec{Image: "ignored", Snapshot: "team/snap:default"}); err != nil {
		t.Fatal(err)
	}
	if f.creates[0].TemplateID != "base" || f.creates[0].CPUCount != 0 || f.creates[0].MemoryMB != 0 {
		t.Fatalf("unexpected default body: %+v", f.creates[0])
	}
	if f.creates[1].TemplateID != "team/snap:default" {
		t.Fatalf("snapshot not used as template: %+v", f.creates[1])
	}
}

func TestCreateSpecValidation(t *testing.T) {
	f, d := newFake(t)
	for name, tc := range map[string]struct {
		spec provider.Spec
		kind provider.Kind
	}{
		"gpu":            {provider.Spec{GPU: "a10"}, provider.KindUnsupported},
		"region":         {provider.Spec{Region: "eu"}, provider.KindUnsupported},
		"fractional cpu": {provider.Spec{CPU: 1.5}, provider.KindInvalid},
		"tiny cpu":       {provider.Spec{CPU: 0.5}, provider.KindInvalid},
		"tiny memory":    {provider.Spec{MemoryMB: 64}, provider.KindInvalid},
	} {
		_, err := d.Create(context.Background(), tc.spec)
		if provider.KindOf(err) != tc.kind || err == nil {
			t.Errorf("%s: got %v, want kind %s", name, err, tc.kind)
		}
	}
	if len(f.requests) != 0 {
		t.Fatalf("invalid specs reached the API: %v", f.requests)
	}
}

func TestCreateIdempotentRetry(t *testing.T) {
	f, d := newFake(t)
	spec := provider.Spec{Image: "base", IdempotencyKey: "fs_abc-1", Labels: map[string]string{"a": "b"}}

	first, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}
	if got := f.creates[0].Metadata[metaIdempotencyKey]; got != "fs_abc-1" {
		t.Fatalf("idempotency metadata = %q", got)
	}

	// A second driver has no cached session, like a control plane that
	// restarted between the attempts.
	d2, _ := New(provider.Credentials{"api_key": testAPIKey, "api_url": f.api.URL})
	d2.envdURL = d.envdURL
	d2.readyBackoff = time.Millisecond
	second, err := d2.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("retry created another sandbox: %s then %s", first.ID, second.ID)
	}
	if len(f.creates) != 1 {
		t.Fatalf("got %d create calls, want 1", len(f.creates))
	}
	if second.State != provider.StateRunning {
		t.Fatalf("state = %s", second.State)
	}

	// A different key still creates.
	spec.IdempotencyKey = "fs_abc-2"
	third, err := d.Create(context.Background(), spec)
	if err != nil || third.ID == first.ID {
		t.Fatalf("different key: %+v, %v", third, err)
	}
}

func TestCreateIdempotentUnsafeKeyIsHashed(t *testing.T) {
	f, d := newFake(t)
	spec := provider.Spec{IdempotencyKey: "tenant/42 sandbox=a&b"}
	first, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	stored := f.creates[0].Metadata[metaIdempotencyKey]
	if !strings.HasPrefix(stored, "sha256-") || len(stored) != len("sha256-")+64 {
		t.Fatalf("unsafe key stored as %q", stored)
	}
	second, err := d.Create(context.Background(), spec)
	if err != nil || second.ID != first.ID || len(f.creates) != 1 {
		t.Fatalf("retry with hashed key: %+v, %v, creates=%d", second, err, len(f.creates))
	}
}

func TestCreateIdempotentResumesPaused(t *testing.T) {
	f, d := newFake(t)
	started := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	paused := f.add(statePaused, map[string]string{metaIdempotencyKey: "key-1"}, started)

	sb, err := d.Create(context.Background(), provider.Spec{IdempotencyKey: "key-1"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.ID != paused.id || len(f.creates) != 0 {
		t.Fatalf("did not adopt the paused sandbox: %+v, creates=%d", sb, len(f.creates))
	}
	if f.stateOf(paused.id) != stateRunning {
		t.Fatalf("paused sandbox was not resumed")
	}
	if len(f.connects) != 1 || f.connects[0].Timeout != 3600 {
		t.Fatalf("unexpected connect: %+v", f.connects)
	}
	if !sb.CreatedAt.Equal(started) {
		t.Fatalf("CreatedAt = %s, want %s", sb.CreatedAt, started)
	}
}

func TestCreateIdempotentRaceLoserBacksOff(t *testing.T) {
	f, d := newFake(t)
	var rival *fakeSandbox
	// Another caller with the same key wins the race: its sandbox appears
	// between this caller's lookup and its own create, and is older.
	f.afterCreate = func(mine *fakeSandbox) {
		f.afterCreate = nil
		rival = f.addLocked(stateRunning, map[string]string{metaIdempotencyKey: "race"}, mine.startedAt.Add(-time.Second))
	}
	sb, err := d.Create(context.Background(), provider.Spec{IdempotencyKey: "race"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.ID != rival.id {
		t.Fatalf("got %s, want the older sandbox %s", sb.ID, rival.id)
	}
	if len(f.sandboxes) != 1 || !f.exists(rival.id) {
		t.Fatalf("loser was not deleted: %d sandboxes left", len(f.sandboxes))
	}
}

func TestCreateNotReadyDeletesSandbox(t *testing.T) {
	f, d := newFake(t)
	d.readyTimeout = 50 * time.Millisecond
	f.envdNotReady = -1

	_, err := d.Create(context.Background(), provider.Spec{})
	wantKind(t, err, provider.KindUnavailable)
	if !strings.Contains(err.Error(), "did not become ready") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.sandboxes) != 0 {
		t.Fatalf("sandbox that never became ready was left behind")
	}
}

func TestCreateCancelledStillCleansUp(t *testing.T) {
	f, d := newFake(t)
	f.envdNotReady = -1
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := d.Create(ctx, provider.Spec{})
	wantKind(t, err, provider.KindUnavailable)
	if len(f.sandboxes) != 0 {
		t.Fatalf("sandbox left behind after the context expired")
	}
}

func TestCreateProbeFailureIsNotRetried(t *testing.T) {
	f, d := newFake(t)
	f.envdOverride = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(envelope(flagEndStream, map[string]any{"error": map[string]any{"code": "unauthenticated", "message": "invalid username: 'root'"}}))
		return true
	}
	_, err := d.Create(context.Background(), provider.Spec{})
	wantKind(t, err, provider.KindAuth)
	if len(f.sandboxes) != 0 {
		t.Fatalf("sandbox left behind")
	}
}

func TestExec(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())
	f.run = func(req startRequest) fakeResult {
		return fakeResult{stdout: "hello\nworld\n", stderr: "warning\n", exitCode: 3}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := d.Exec(ctx, sb.id, []string{"sh", "-c", "echo hello; exit 3"}, provider.ExecOptions{Env: map[string]string{"K": "v"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(res.Stdout) != "hello\nworld\n" || string(res.Stderr) != "warning\n" || res.ExitCode != 3 {
		t.Fatalf("unexpected result: stdout=%q stderr=%q exit=%d", res.Stdout, res.Stderr, res.ExitCode)
	}

	got := f.execs[0]
	if got.req.Process.Cmd != "sh" || !slices.Equal(got.req.Process.Args, []string{"-c", "echo hello; exit 3"}) || got.req.Process.Envs["K"] != "v" || got.req.Stdin {
		t.Fatalf("unexpected start request: %+v", got.req)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("root:"))
	if got.header.Get("Authorization") != wantAuth {
		t.Fatalf("Authorization = %q", got.header.Get("Authorization"))
	}
	if got.header.Get("X-Access-Token") != sb.token || got.header.Get("Keepalive-Ping-Interval") != "50" {
		t.Fatalf("unexpected headers: %v", got.header)
	}
	if got.header.Get("Connect-Timeout-Ms") == "" {
		t.Fatalf("a foreground command must carry Connect-Timeout-Ms")
	}

	// The session is cached: one lookup for two commands.
	f.run = func(startRequest) fakeResult { return fakeResult{} }
	res, err = d.Exec(context.Background(), sb.id, []string{"ok"}, provider.ExecOptions{})
	if err != nil || res.ExitCode != 0 || len(res.Stdout) != 0 {
		t.Fatalf("second Exec: %+v, %v", res, err)
	}
	if n := f.count("GET /sandboxes/"); n != 1 {
		t.Fatalf("got %d sandbox lookups, want 1", n)
	}
	// Without a deadline the driver applies its own.
	if f.execs[1].header.Get("Connect-Timeout-Ms") != "600000" && !strings.HasPrefix(f.execs[1].header.Get("Connect-Timeout-Ms"), "599") {
		t.Fatalf("default Connect-Timeout-Ms = %q", f.execs[1].header.Get("Connect-Timeout-Ms"))
	}
}

func TestExecKilledBySignal(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())
	f.run = func(startRequest) fakeResult { return fakeResult{signaled: true} }
	res, err := d.Exec(context.Background(), sb.id, []string{"sleep", "100"}, provider.ExecOptions{})
	if err != nil || res.ExitCode != -1 {
		t.Fatalf("got exit %d, %v; want -1", res.ExitCode, err)
	}
}

func TestExecDetach(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())
	f.run = func(startRequest) fakeResult { return fakeResult{hang: true} }

	done := make(chan struct{})
	var res provider.ExecResult
	var err error
	go func() {
		defer close(done)
		res, err = d.Exec(context.Background(), sb.id, []string{"/usr/local/bin/farstar-agent", "serve"}, provider.ExecOptions{Detach: true})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("detached Exec did not return while the process kept running")
	}
	if err != nil || res.ExitCode != 0 || res.Stdout != nil {
		t.Fatalf("detached Exec: %+v, %v", res, err)
	}
	if got := f.execs[0].header.Get("Connect-Timeout-Ms"); got != "" {
		t.Fatalf("a detached command must not carry Connect-Timeout-Ms (envd would kill it), got %q", got)
	}
}

func TestExecErrors(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())
	for code, kind := range map[string]provider.Kind{
		"invalid_argument":   provider.KindInvalid,
		"unauthenticated":    provider.KindAuth,
		"permission_denied":  provider.KindAuth,
		"not_found":          provider.KindUnavailable, // sandbox still exists; see below
		"resource_exhausted": provider.KindRateLimited,
		"unimplemented":      provider.KindUnsupported,
		"unavailable":        provider.KindUnavailable,
		"deadline_exceeded":  provider.KindUnavailable,
		"internal":           provider.KindUnavailable,
	} {
		f.run = func(startRequest) fakeResult { return fakeResult{errCode: code, errMessage: "boom"} }
		_, err := d.Exec(context.Background(), sb.id, []string{"x"}, provider.ExecOptions{})
		if provider.KindOf(err) != kind || err == nil {
			t.Errorf("connect code %s: got %v, want kind %s", code, err, kind)
		}
	}

	t.Run("invalid arguments", func(t *testing.T) {
		_, err := d.Exec(context.Background(), sb.id, nil, provider.ExecOptions{})
		wantKind(t, err, provider.KindInvalid)
		_, err = d.Exec(context.Background(), "", []string{"true"}, provider.ExecOptions{})
		wantKind(t, err, provider.KindInvalid)
	})

	t.Run("stream cut", func(t *testing.T) {
		f.run = func(startRequest) fakeResult { return fakeResult{cut: true} }
		_, err := d.Exec(context.Background(), sb.id, []string{"x"}, provider.ExecOptions{})
		wantKind(t, err, provider.KindUnavailable)
	})

	t.Run("context deadline", func(t *testing.T) {
		f.run = func(startRequest) fakeResult { return fakeResult{hang: true} }
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := d.Exec(ctx, sb.id, []string{"sleep", "100"}, provider.ExecOptions{})
		wantKind(t, err, provider.KindUnavailable)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline is not reachable through errors.Is: %v", err)
		}
	})

	t.Run("unknown sandbox", func(t *testing.T) {
		_, err := d.Exec(context.Background(), "missing", []string{"true"}, provider.ExecOptions{})
		wantKind(t, err, provider.KindNotFound)
	})

	t.Run("sandbox killed behind the cache", func(t *testing.T) {
		gone := f.add(stateRunning, nil, time.Now())
		if _, err := d.Exec(context.Background(), gone.id, []string{"true"}, provider.ExecOptions{}); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		delete(f.sandboxes, gone.id)
		f.mu.Unlock()
		_, err := d.Exec(context.Background(), gone.id, []string{"true"}, provider.ExecOptions{})
		wantKind(t, err, provider.KindNotFound)
	})

	t.Run("sandbox paused behind the cache", func(t *testing.T) {
		p := f.add(stateRunning, nil, time.Now())
		if _, err := d.Exec(context.Background(), p.id, []string{"true"}, provider.ExecOptions{}); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		p.state = statePaused
		f.mu.Unlock()
		// The proxy says "not found" for a paused sandbox; the driver must
		// not report it as gone.
		_, err := d.Exec(context.Background(), p.id, []string{"true"}, provider.ExecOptions{})
		wantKind(t, err, provider.KindUnavailable)
		if !strings.Contains(err.Error(), "paused") {
			t.Fatalf("unexpected error: %v", err)
		}
		// Not cached any more: the control API says paused up front.
		_, err = d.Exec(context.Background(), p.id, []string{"true"}, provider.ExecOptions{})
		wantKind(t, err, provider.KindUnavailable)
	})

	t.Run("envd rejects the token", func(t *testing.T) {
		s := f.add(stateRunning, nil, time.Now())
		d.storeSession(s.id, "stale-token", "")
		_, err := d.Exec(context.Background(), s.id, []string{"true"}, provider.ExecOptions{})
		wantKind(t, err, provider.KindAuth)
		// The stale session was dropped, so the next call recovers.
		if _, err := d.Exec(context.Background(), s.id, []string{"true"}, provider.ExecOptions{}); err != nil {
			t.Fatalf("Exec after a stale token: %v", err)
		}
	})
}

func TestWriteFile(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())

	// Larger than any internal buffer, to exercise streaming.
	payload := bytes.Repeat([]byte("farstar-agent\x00\xff"), 200_000)
	if err := d.WriteFile(context.Background(), sb.id, "/opt/farstar/bin/agent", bytes.NewReader(payload), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, ok := f.files[sb.id+":/opt/farstar/bin/agent"]
	if !ok {
		t.Fatalf("file not written; have %d files", len(f.files))
	}
	if got.data != string(payload) {
		t.Fatalf("content differs: %d bytes written, %d wanted", len(got.data), len(payload))
	}
	if got.user != "root" || got.mode != "0755" {
		t.Fatalf("user=%q mode=%q", got.user, got.mode)
	}

	// Read it back the way the live test does.
	res, err := d.Exec(context.Background(), sb.id, []string{"cat", "/opt/farstar/bin/agent"}, provider.ExecOptions{})
	if err != nil || !bytes.Equal(res.Stdout, payload) {
		t.Fatalf("read back: %d bytes, %v", len(res.Stdout), err)
	}

	// A zero mode leaves envd's default and runs no chmod.
	before := len(f.execs)
	if err := d.WriteFile(context.Background(), sb.id, "/tmp/plain", strings.NewReader("x"), 0); err != nil {
		t.Fatal(err)
	}
	if len(f.execs) != before || f.files[sb.id+":/tmp/plain"].mode != "" {
		t.Fatalf("chmod ran for a zero mode")
	}

	// An empty file.
	if err := d.WriteFile(context.Background(), sb.id, "/tmp/empty", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if file := f.files[sb.id+":/tmp/empty"]; file.data != "" || file.mode != "0600" {
		t.Fatalf("empty file: %+v", file)
	}
}

func TestWriteFileErrors(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())

	wantKind(t, d.WriteFile(context.Background(), sb.id, "relative/path", strings.NewReader("x"), 0o644), provider.KindInvalid)
	wantKind(t, d.WriteFile(context.Background(), "", "/x", strings.NewReader("x"), 0o644), provider.KindInvalid)
	wantKind(t, d.WriteFile(context.Background(), "missing", "/x", strings.NewReader("x"), 0o644), provider.KindNotFound)

	for status, kind := range map[int]provider.Kind{
		http.StatusBadRequest:          provider.KindInvalid,
		http.StatusUnauthorized:        provider.KindAuth,
		http.StatusTooManyRequests:     provider.KindRateLimited,
		http.StatusInsufficientStorage: provider.KindInvalid,
		http.StatusInternalServerError: provider.KindUnavailable,
		http.StatusBadGateway:          provider.KindUnavailable,
	} {
		f.envdOverride = func(w http.ResponseWriter, r *http.Request) bool {
			_, _ = io.Copy(io.Discard, r.Body)
			writeJSON(w, status, map[string]any{"code": status, "message": "nope"})
			return true
		}
		err := d.WriteFile(context.Background(), sb.id, "/x", strings.NewReader("x"), 0o644)
		if provider.KindOf(err) != kind || err == nil {
			t.Errorf("envd status %d: got %v, want kind %s", status, err, kind)
		}
	}
	f.envdOverride = nil

	// A reader that fails mid-way fails the write.
	err := d.WriteFile(context.Background(), sb.id, "/x", io.MultiReader(strings.NewReader("abc"), failingReader{}), 0o644)
	wantKind(t, err, provider.KindUnavailable)
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("source failed") }

func TestGet(t *testing.T) {
	f, d := newFake(t)
	started := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	running := f.add(stateRunning, nil, started)
	paused := f.add(statePaused, nil, started)

	sb, err := d.Get(context.Background(), running.id)
	if err != nil || sb.ID != running.id || sb.State != provider.StateRunning || !sb.CreatedAt.Equal(started) {
		t.Fatalf("running: %+v, %v", sb, err)
	}
	sb, err = d.Get(context.Background(), paused.id)
	if err != nil || sb.State != provider.StateStopped {
		t.Fatalf("paused: %+v, %v", sb, err)
	}
	_, err = d.Get(context.Background(), "missing")
	wantKind(t, err, provider.KindNotFound)
	_, err = d.Get(context.Background(), "")
	wantKind(t, err, provider.KindInvalid)
}

func TestDelete(t *testing.T) {
	f, d := newFake(t)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(context.Background(), sb.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if f.exists(sb.ID) {
		t.Fatal("sandbox still exists")
	}
	// Already deleted, and never existed.
	if err := d.Delete(context.Background(), sb.ID); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if err := d.Delete(context.Background(), "never-existed"); err != nil {
		t.Fatalf("Delete of unknown sandbox: %v", err)
	}
	_, err = d.Exec(context.Background(), sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindNotFound)

	// A paused sandbox is deleted too.
	paused := f.add(statePaused, nil, time.Now())
	if err := d.Delete(context.Background(), paused.id); err != nil || f.exists(paused.id) {
		t.Fatalf("Delete of paused sandbox: %v", err)
	}

	// Other failures are reported.
	f.apiOverride = func(w http.ResponseWriter, r *http.Request) bool {
		apiError(w, http.StatusConflict, "Sandbox x is still resuming; retry the delete")
		return true
	}
	wantKind(t, d.Delete(context.Background(), "x"), provider.KindUnavailable)
	wantKind(t, d.Delete(context.Background(), ""), provider.KindInvalid)
}

func TestStopStart(t *testing.T) {
	f, d := newFake(t)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Stop(context.Background(), sb.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if f.stateOf(sb.ID) != statePaused {
		t.Fatal("sandbox is not paused")
	}
	got, _ := d.Get(context.Background(), sb.ID)
	if got.State != provider.StateStopped {
		t.Fatalf("state after Stop = %s", got.State)
	}
	// Stopping again is fine: E2B answers 409 for an already paused sandbox.
	if err := d.Stop(context.Background(), sb.ID); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	_, err = d.Exec(context.Background(), sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindUnavailable)

	f.envdNotReady = 1
	if err := d.Start(context.Background(), sb.ID); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if f.stateOf(sb.ID) != stateRunning {
		t.Fatal("sandbox is not running")
	}
	if res, err := d.Exec(context.Background(), sb.ID, []string{"true"}, provider.ExecOptions{}); err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec after Start: %+v, %v", res, err)
	}
	// Starting a running sandbox is fine.
	if err := d.Start(context.Background(), sb.ID); err != nil {
		t.Fatalf("second Start: %v", err)
	}

	wantKind(t, d.Stop(context.Background(), "missing"), provider.KindNotFound)
	wantKind(t, d.Start(context.Background(), "missing"), provider.KindNotFound)

	// A 409 on a sandbox that is not paused is a real failure.
	f.apiOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/pause") {
			apiError(w, http.StatusConflict, "sandbox lifecycle is held by another operation")
			return true
		}
		return false
	}
	wantKind(t, d.Stop(context.Background(), sb.ID), provider.KindUnavailable)
}

func TestSnapshot(t *testing.T) {
	f, d := newFake(t)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := d.Snapshot(context.Background(), sb.ID, "nightly")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if ref != "team/nightly:default" {
		t.Fatalf("ref = %q", ref)
	}
	if len(f.snapshots) != 1 || f.snapshots[0].Name != "nightly" || !f.snapshots[0].Memory {
		t.Fatalf("unexpected snapshot request: %+v", f.snapshots)
	}

	// The reference works as Spec.Snapshot.
	if _, err := d.Create(context.Background(), provider.Spec{Snapshot: ref}); err != nil {
		t.Fatal(err)
	}
	if f.creates[1].TemplateID != ref {
		t.Fatalf("templateID = %q", f.creates[1].TemplateID)
	}

	if err := d.DeleteSnapshot(context.Background(), ref); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	// The slash in the reference must stay one path segment.
	if f.count("DELETE /templates/team%2Fnightly:default") != 1 {
		t.Fatalf("snapshot reference not escaped: %v", f.requests)
	}
	if err := d.DeleteSnapshot(context.Background(), ref); err != nil {
		t.Fatalf("second DeleteSnapshot: %v", err)
	}

	_, err = d.Snapshot(context.Background(), "missing", "x")
	wantKind(t, err, provider.KindNotFound)
	wantKind(t, d.DeleteSnapshot(context.Background(), ""), provider.KindInvalid)
}

// TestCreateErrorKinds checks how every kind of control API failure is
// classified, and that the ones that should move a Create to another provider
// say so.
func TestCreateErrorKinds(t *testing.T) {
	for name, tc := range map[string]struct {
		status   int
		body     string
		kind     provider.Kind
		failover bool
	}{
		"bad request":           {400, `{"code":400,"message":"Timeout cannot be greater than 1 hours"}`, provider.KindInvalid, false},
		"resize refused":        {400, `{"code":400,"message":"cpuCount is not supported by this template"}`, provider.KindInvalid, false},
		"bad key":               {401, `{"code":401,"message":"Invalid API key"}`, provider.KindAuth, true},
		"forbidden":             {403, `{"code":403,"message":"team is blocked"}`, provider.KindAuth, true},
		"template missing":      {404, `{"code":404,"message":"template 'nope' not found"}`, provider.KindInvalid, false},
		"conflict":              {409, `{"code":409,"error_code":"idempotency_in_progress","message":"in progress"}`, provider.KindUnavailable, true},
		"unprocessable":         {422, `{"code":422,"message":"unprocessable"}`, provider.KindInvalid, false},
		"concurrency limit":     {429, `{"code":429,"message":"you have reached the maximum number of concurrent E2B sandboxes (20). If you need more, please visit 'https://e2b.dev/docs/billing'"}`, provider.KindCapacity, true},
		"throttled":             {429, `{"code":429,"message":"Too many requests"}`, provider.KindRateLimited, true},
		"throttled, plain text": {429, `rate limit exceeded`, provider.KindRateLimited, true},
		"throttled, no body":    {429, ``, provider.KindRateLimited, true},
		"no capacity":           {503, `{"code":503,"error_code":"sandbox_capacity_unavailable","message":"Failed to place sandbox"}`, provider.KindCapacity, true},
		"placement timeout":     {504, `{"code":504,"error_code":"sandbox_placement_timeout","message":"Failed to place sandbox"}`, provider.KindCapacity, true},
		"no compatible node":    {500, `{"code":500,"error_code":"sandbox_no_compatible_node","message":"Failed to place sandbox"}`, provider.KindCapacity, true},
		"create failed":         {500, `{"code":500,"error_code":"sandbox_create_failed","message":"retry"}`, provider.KindUnavailable, true},
		"server error":          {500, `{"code":500,"message":"internal"}`, provider.KindUnavailable, true},
		"bad gateway, html":     {502, `<html>bad gateway</html>`, provider.KindUnavailable, true},
		"busy":                  {503, `{"code":503,"message":"service unavailable"}`, provider.KindUnavailable, true},
		"gateway timeout":       {504, ``, provider.KindUnavailable, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, d := newFake(t)
			f.apiOverride = func(w http.ResponseWriter, r *http.Request) bool {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
				return true
			}
			_, err := d.Create(context.Background(), provider.Spec{Image: "nope"})
			wantKind(t, err, tc.kind)
			var pe *provider.Error
			errors.As(err, &pe)
			if pe.Failover() != tc.failover {
				t.Fatalf("Failover() = %v, want %v", pe.Failover(), tc.failover)
			}
			var se *statusError
			if !errors.As(err, &se) || se.Status != tc.status {
				t.Fatalf("status not reachable through errors.As: %v", err)
			}
		})
	}

	t.Run("missing snapshot is not found", func(t *testing.T) {
		f, d := newFake(t)
		f.apiOverride = func(w http.ResponseWriter, r *http.Request) bool {
			apiError(w, http.StatusNotFound, "template not found")
			return true
		}
		_, err := d.Create(context.Background(), provider.Spec{Snapshot: "gone"})
		wantKind(t, err, provider.KindNotFound)
	})

	t.Run("wrong api key", func(t *testing.T) {
		f, _ := newFake(t)
		d, _ := New(provider.Credentials{"api_key": "wrong", "api_url": f.api.URL})
		_, err := d.Create(context.Background(), provider.Spec{})
		wantKind(t, err, provider.KindAuth)
	})

	t.Run("provider down", func(t *testing.T) {
		f, d := newFake(t)
		f.api.Close()
		_, err := d.Create(context.Background(), provider.Spec{})
		wantKind(t, err, provider.KindUnavailable)
		_, err = d.Get(context.Background(), "x")
		wantKind(t, err, provider.KindUnavailable)
		wantKind(t, d.Delete(context.Background(), "x"), provider.KindUnavailable)
	})

	t.Run("context cancelled", func(t *testing.T) {
		_, d := newFake(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := d.Create(ctx, provider.Spec{})
		wantKind(t, err, provider.KindUnavailable)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation is not reachable through errors.Is: %v", err)
		}
	})

	t.Run("garbage success body", func(t *testing.T) {
		f, d := newFake(t)
		f.apiOverride = func(w http.ResponseWriter, r *http.Request) bool {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "not json")
			return true
		}
		_, err := d.Create(context.Background(), provider.Spec{})
		wantKind(t, err, provider.KindUnavailable)
	})
}

func TestIdempotencyLookupFailureStopsCreate(t *testing.T) {
	f, d := newFake(t)
	f.apiOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			apiError(w, http.StatusInternalServerError, "list failed")
			return true
		}
		return false
	}
	_, err := d.Create(context.Background(), provider.Spec{IdempotencyKey: "k"})
	wantKind(t, err, provider.KindUnavailable)
	if len(f.creates) != 0 {
		t.Fatal("Create went ahead without knowing whether the sandbox exists")
	}
}

func TestSpecLifetime(t *testing.T) {
	ctx := context.Background()

	// With no Spec.Lifetime the timeout credential applies, as before.
	f, d := newFake(t)
	d.lifetime, d.maxLifetime = 30*time.Minute, 6*time.Hour
	if got := d.Capabilities().MaxLifetime; got != 6*time.Hour {
		t.Fatalf("MaxLifetime = %s, want the plan limit", got)
	}
	if _, err := d.Create(ctx, provider.Spec{}); err != nil {
		t.Fatal(err)
	}
	if body := f.creates[0]; body.Timeout != 1800 || body.Metadata[metaLifetime] != "" {
		t.Fatalf("default create: timeout %d, metadata %v", body.Timeout, body.Metadata)
	}

	// Spec.Lifetime wins, rounded up to a whole second, and is remembered
	// on the sandbox.
	sb, err := d.Create(ctx, provider.Spec{Lifetime: 2*time.Hour + 300*time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if body := f.creates[1]; body.Timeout != 7201 || body.Metadata[metaLifetime] != "7201" {
		t.Fatalf("create with a lifetime: timeout %d, metadata %v", body.Timeout, body.Metadata)
	}
	// Exactly the limit is fine.
	if _, err := d.Create(ctx, provider.Spec{Lifetime: 6 * time.Hour}); err != nil {
		t.Fatalf("lifetime at the limit: %v", err)
	}
	if f.creates[2].Timeout != 6*3600 {
		t.Fatalf("timeout at the limit = %d", f.creates[2].Timeout)
	}

	// More than the plan allows is refused before E2B is called.
	_, err = d.Create(ctx, provider.Spec{Lifetime: 6*time.Hour + time.Second})
	wantKind(t, err, provider.KindInvalid)
	if !strings.Contains(err.Error(), "max_timeout") {
		t.Errorf("the error does not say how to raise the limit: %v", err)
	}
	_, err = d.Create(ctx, provider.Spec{Lifetime: -time.Second})
	wantKind(t, err, provider.KindInvalid)
	if len(f.creates) != 3 {
		t.Fatalf("E2B was called for a lifetime the driver knew was too long (%d creates)", len(f.creates))
	}

	// A stopped sandbox comes back with the timeout it was created with,
	// not the default.
	if err := d.Stop(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.connects) != 1 || f.connects[0].Timeout != 7201 {
		t.Fatalf("resume timeout = %+v, want 7201", f.connects)
	}

	// When the plan limit is not configured and E2B refuses the timeout, the
	// error is KindInvalid as well: another attempt cannot fix it.
	f.apiOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sandboxes") {
			apiError(w, http.StatusBadRequest, "Timeout cannot be greater than 1 hours")
			return true
		}
		return false
	}
	_, err = d.Create(ctx, provider.Spec{Lifetime: 3 * time.Hour})
	wantKind(t, err, provider.KindInvalid)
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.Failover() {
		t.Errorf("a refused lifetime must not fail over: %v", err)
	}
}

func TestMaxTimeoutCredential(t *testing.T) {
	d, err := New(provider.Credentials{"api_key": "k"})
	if err != nil {
		t.Fatal(err)
	}
	// Unconfigured, the driver only promises what every plan accepts.
	if d.lifetime != time.Hour || d.maxLifetime != time.Hour {
		t.Fatalf("defaults: timeout %s, max %s", d.lifetime, d.maxLifetime)
	}
	d, err = New(provider.Credentials{"api_key": "k", "timeout": "30m", "max_timeout": "24h"})
	if err != nil {
		t.Fatal(err)
	}
	if d.lifetime != 30*time.Minute || d.maxLifetime != 24*time.Hour || d.Capabilities().MaxLifetime != 24*time.Hour {
		t.Fatalf("timeout %s, max %s", d.lifetime, d.maxLifetime)
	}
	// The timeout alone still raises the limit, as it always did.
	d, _ = New(provider.Credentials{"api_key": "k", "timeout": "12h"})
	if d.maxLifetime != 12*time.Hour {
		t.Fatalf("max = %s", d.maxLifetime)
	}
	for name, creds := range map[string]provider.Credentials{
		"not a duration":    {"api_key": "k", "max_timeout": "long"},
		"beyond E2B":        {"api_key": "k", "max_timeout": "25h"},
		"below the timeout": {"api_key": "k", "timeout": "2h", "max_timeout": "1h"},
	} {
		if _, err := New(creds); provider.KindOf(err) != provider.KindInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
}
