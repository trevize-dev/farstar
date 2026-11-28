package boat

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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
	drv, err := provider.New(Name, provider.Credentials{"api_key": fakeKey, "api_url": f.srv.URL + "/api/v1"})
	if err != nil {
		t.Fatalf("provider.New: %v", err)
	}
	if drv.Name() != Name {
		t.Fatalf("Name = %q", drv.Name())
	}
	if !provider.SupportsTokenSource(Name) {
		t.Fatal("boat does not register a token factory")
	}
	_, err = provider.New(Name, provider.Credentials{})
	wantKind(t, err, provider.KindAuth)
	_, err = provider.New(Name, provider.Credentials{"api_key": "k", "api_url": "ftp://x"})
	wantKind(t, err, provider.KindInvalid)
	_, err = provider.New(Name, provider.Credentials{"api_key": "k", "api_url": "https://u:p@boat.dev/api/v1"})
	wantKind(t, err, provider.KindInvalid)
	_, err = provider.NewWithTokenSource(Name, provider.Credentials{}, nil)
	wantKind(t, err, provider.KindInvalid)
	d, err := New(provider.Credentials{"api_key": "k"})
	if err != nil || d.apiURL != DefaultAPIURL {
		t.Fatalf("default api_url: %v %q", err, d.apiURL)
	}
}

func TestCapabilitiesMatchInterfaces(t *testing.T) {
	d := newFake(t).driver(nil)
	caps := d.Capabilities()
	var drv any = d
	if _, ok := drv.(provider.Stopper); ok != caps.Stop || !caps.Stop {
		t.Errorf("Stop capability %v, Stopper %v", caps.Stop, ok)
	}
	if _, ok := drv.(provider.Snapshotter); ok != caps.Snapshot || !caps.Snapshot {
		t.Errorf("Snapshot capability %v, Snapshotter %v", caps.Snapshot, ok)
	}
	if _, ok := drv.(provider.Forker); ok != caps.Fork {
		t.Errorf("Fork capability %v does not match the Forker interface", caps.Fork)
	}
	if caps.CustomImage || caps.Fork || caps.MemorySnapshot || caps.GPU || caps.NativeEgressPolicy || caps.MaxLifetime != 0 || len(caps.Regions) != 0 {
		t.Errorf("unexpected capabilities: %+v", caps)
	}
}

func TestRequiredScopes(t *testing.T) {
	for _, s := range opScopes {
		if !slices.Contains(RequiredScopes, s) {
			t.Errorf("operation scope %q is not in RequiredScopes", s)
		}
	}
	if slices.Contains(RequiredScopes, "account.read") || slices.Contains(RequiredScopes, "host") {
		t.Errorf("RequiredScopes asks for more than the driver uses: %v", RequiredScopes)
	}
}

func TestCreateMapsSpec(t *testing.T) {
	f := newFake(t)
	d := f.driver(provider.Credentials{"org": "team_abc"})
	sb, err := d.Create(context.Background(), provider.Spec{
		CPU:            3,
		MemoryMB:       6000,
		Env:            map[string]string{"HTTPS_PROXY": "http://proxy:1"},
		Labels:         map[string]string{labelSandboxID: "sb_123"},
		IdempotencyKey: "sb_123-0",
		Lifetime:       90 * time.Minute,
		AutoStopAfter:  time.Minute,
		Region:         "eu",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.ID == "" || sb.State != provider.StateRunning || sb.CreatedAt.IsZero() {
		t.Fatalf("sandbox = %+v", sb)
	}
	body := f.creates[0]
	if body["type"] != "default" || body["ttlSeconds"] != float64(5400) || body["noEnv"] != true || body["name"] != "farstar sb_123" {
		t.Errorf("create body = %v", body)
	}
	if _, ok := body["from"]; ok {
		t.Errorf("from set without image or snapshot: %v", body)
	}
	labels := body["labels"].(map[string]any)
	if labels[labelSandboxID] != "sb_123" || labels[labelManagedBy] != managedByValue {
		t.Errorf("labels = %v", labels)
	}
	if env := body["env"].(map[string]any); env["HTTPS_PROXY"] != "http://proxy:1" {
		t.Errorf("env = %v", env)
	}
	h := f.createHdrs[0]
	if h.Get("Idempotency-Key") != "farstar-sb_123-0" || h.Get("X-Boat-Org") != "team_abc" {
		t.Errorf("headers = %v", h)
	}
	if len(f.commands) == 0 || !strings.Contains(f.commands[0]["command"].(string), "'true'") {
		t.Errorf("Create returned without probing a command: %v", f.commands)
	}
}

func TestCreateDefaultsAndSnapshot(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	ctx := context.Background()
	if _, err := d.Create(ctx, provider.Spec{}); err != nil {
		t.Fatal(err)
	}
	body := f.creates[0]
	if _, ok := body["ttlSeconds"]; !ok || body["ttlSeconds"] != nil {
		t.Errorf("no lifetime must send ttlSeconds null (no auto-stop): %v", body)
	}
	if _, ok := body["type"]; ok {
		t.Errorf("type sent without resources: %v", body)
	}
	if f.createHdrs[0].Get("Idempotency-Key") != "" {
		t.Errorf("idempotency key sent without one in the spec")
	}

	// Longer than boat's 30 days: no auto-stop.
	if _, err := d.Create(ctx, provider.Spec{Lifetime: 40 * 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if f.creates[1]["ttlSeconds"] != nil {
		t.Errorf("ttl = %v", f.creates[1]["ttlSeconds"])
	}

	// A snapshot from this driver, and an image naming a saved snapshot.
	sb, _ := d.Create(ctx, provider.Spec{})
	ref, err := d.Snapshot(ctx, sb.ID, "My Env v2")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if !strings.HasPrefix(ref, "farstar-my-env-v2-") || !savedSnapshotName.MatchString(ref) {
		t.Errorf("snapshot ref = %q", ref)
	}
	if _, err := d.Create(ctx, provider.Spec{Snapshot: ref, Image: "ignored"}); err != nil {
		t.Fatalf("Create from snapshot: %v", err)
	}
	if got := f.creates[len(f.creates)-1]["from"]; got != ref {
		t.Errorf("from = %v", got)
	}
	if _, err := d.Create(ctx, provider.Spec{Image: ref}); err != nil {
		t.Fatalf("Create from image name: %v", err)
	}
}

func TestCreateRefusesWhatBoatCannotDo(t *testing.T) {
	d := newFake(t).driver(nil)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		spec provider.Spec
		kind provider.Kind
	}{
		{"oci image", provider.Spec{Image: "ubuntu:24.04"}, provider.KindInvalid},
		{"registry image", provider.Spec{Image: "ghcr.io/x/y"}, provider.KindInvalid},
		{"gpu", provider.Spec{GPU: "h100"}, provider.KindUnsupported},
		{"too big", provider.Spec{CPU: 32}, provider.KindInvalid},
		{"too much memory", provider.Spec{MemoryMB: 64 << 10}, provider.KindInvalid},
		{"bad label", provider.Spec{Labels: map[string]string{"-x": "y"}}, provider.KindInvalid},
		{"long label", provider.Spec{Labels: map[string]string{"x": strings.Repeat("v", 300)}}, provider.KindInvalid},
		{"reserved env", provider.Spec{Env: map[string]string{"BOAT_ID": "1"}}, provider.KindInvalid},
		{"bad env", provider.Spec{Env: map[string]string{"A-B": "1"}}, provider.KindInvalid},
		{"negative", provider.Spec{CPU: -1}, provider.KindInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := d.Create(ctx, tc.spec)
			wantKind(t, err, tc.kind)
		})
	}
}

func TestMachineFor(t *testing.T) {
	for _, tc := range []struct {
		cpu  float64
		mem  int
		disk int
		want string
	}{
		{0, 0, 0, ""},
		{1, 0, 0, "small"},
		{2, 4096, 50, "small"},
		{2, 4097, 0, "default"},
		{0, 0, 60, "large"},
		{9, 0, 0, "xlarge"},
		{16, 32768, 251, "xlarge"},
	} {
		got, err := machineFor(tc.cpu, tc.mem, tc.disk)
		if err != nil || got != tc.want {
			t.Errorf("machineFor(%g, %d, %d) = %q, %v; want %q", tc.cpu, tc.mem, tc.disk, got, err, tc.want)
		}
	}
}

func TestCreateIdempotentRetry(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	spec := provider.Spec{IdempotencyKey: "sb_9-1", Lifetime: time.Hour}
	a, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID || len(f.sandboxes) != 1 {
		t.Fatalf("retry made a second sandbox: %s %s (%d)", a.ID, b.ID, len(f.sandboxes))
	}

	// A lost answer (5xx) and a still-minting key are retried with the same key.
	f.fail("POST /sandboxes", 1, 500, errBody(500, "http_500", "boom", nil), nil)
	f.fail("POST /sandboxes", 1, 409, errBody(409, codeIdemInProgress, "in progress", nil), nil)
	c, err := d.Create(context.Background(), spec)
	if err != nil || c.ID != a.ID {
		t.Fatalf("Create after 5xx: %v %s", err, c.ID)
	}

	// A long key is hashed into boat's 255 byte limit.
	if k := idempotencyKey(strings.Repeat("k", 400)); len(k) > maxIdemKeyLen || !strings.HasPrefix(k, "farstar-") {
		t.Errorf("long key = %q", k)
	}
}

func TestCreateWithoutKeyIsNotRetriedOn5xx(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	f.fail("POST /sandboxes", 1, 500, errBody(500, "http_500", "boom", nil), nil)
	_, err := d.Create(context.Background(), provider.Spec{})
	wantKind(t, err, provider.KindUnavailable)
	if n := f.count("POST /sandboxes"); n != 1 {
		t.Fatalf("POST sent %d times", n)
	}
}

func TestCreateTrialFallsBackToTwoHours(t *testing.T) {
	f := newFake(t)
	f.trialAccount = true
	d := f.driver(nil)
	if _, err := d.Create(context.Background(), provider.Spec{IdempotencyKey: "k"}); err != nil {
		t.Fatalf("Create on a trial: %v", err)
	}
	last := f.creates[len(f.creates)-1]
	if last["ttlSeconds"] != float64(trialTTLSeconds) {
		t.Fatalf("trial ttl = %v", last["ttlSeconds"])
	}
	if a, b := f.createHdrs[0].Get("Idempotency-Key"), f.createHdrs[1].Get("Idempotency-Key"); a == b {
		t.Fatalf("the trial retry reused the key %q with another body", a)
	}
}

func TestCreateCleansUpOnFailure(t *testing.T) {
	f := newFake(t)
	f.finalState = stateError
	d := f.driver(nil)
	_, err := d.Create(context.Background(), provider.Spec{})
	wantKind(t, err, provider.KindUnavailable)
	if len(f.deleted) != 1 || len(f.sandboxes) != 0 {
		t.Fatalf("failed create left a sandbox: deleted %v, left %d", f.deleted, len(f.sandboxes))
	}

	f2 := newFake(t)
	f2.finalState = stateCancelled
	_, err = f2.driver(nil).Create(context.Background(), provider.Spec{})
	wantKind(t, err, provider.KindCapacity)
}

func TestErrorMapping(t *testing.T) {
	retryAfter := http.Header{"Retry-After": {"3600"}}
	for _, tc := range []struct {
		name   string
		status int
		code   string
		header http.Header
		kind   provider.Kind
	}{
		{"concurrency cap", 429, codeLimitReached, http.Header{"Retry-After": {"30"}}, provider.KindCapacity},
		{"member cap", 429, codeMemberLimit, nil, provider.KindCapacity},
		{"trial compute", 429, codeTrialCompute, retryAfter, provider.KindCapacity},
		{"start window (hour)", 429, codeRateLimited, retryAfter, provider.KindRateLimited},
		{"billing", 402, "billing_required", nil, provider.KindCapacity},
		{"trial size", 403, "trial_machine_class_not_allowed", nil, provider.KindCapacity},
		{"no machine", 503, codeNoReadyMachine, nil, provider.KindCapacity},
		{"service", 503, "service_unavailable", nil, provider.KindUnavailable},
		{"scope", 403, "api_key_action_forbidden", nil, provider.KindAuth},
		{"bad request", 400, "invalid_env", nil, provider.KindInvalid},
		{"reused key", 409, codeIdemReused, nil, provider.KindInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			d := f.driver(nil)
			f.fail("POST /sandboxes", -1, tc.status, errBody(tc.status, tc.code, tc.name, nil), tc.header)
			_, err := d.Create(context.Background(), provider.Spec{})
			wantKind(t, err, tc.kind)
			if !strings.Contains(err.Error(), tc.code) {
				t.Errorf("error %q does not carry boat's code", err)
			}
		})
	}
}

func TestScopeErrorNamesScope(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	f.fail("POST /sandboxes/{id}/stop", 1, 403, errBody(403, "api_key_action_forbidden", "The key lacks this action.", nil), nil)
	err = d.Stop(context.Background(), sb.ID)
	wantKind(t, err, provider.KindAuth)
	if !strings.Contains(err.Error(), `"sandbox.stop"`) {
		t.Errorf("error does not name the scope: %v", err)
	}
	f.fail("POST /sandboxes/{id}/commands", 1, 403, errBody(403, "api_key_action_forbidden", "nope", map[string]any{"scope": "exec"}), nil)
	_, err = d.Exec(context.Background(), sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindAuth)
	if !strings.Contains(err.Error(), `"exec"`) {
		t.Errorf("error does not name the scope from the details: %v", err)
	}
}

func TestRateLimitBackoff(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	f.fail("POST /sandboxes", 2, 429, errBody(429, codeRateLimited, "starts per minute", map[string]any{"window": "minute"}), http.Header{"Retry-After": {"0"}})
	start := time.Now()
	if _, err := d.Create(context.Background(), provider.Spec{}); err != nil {
		t.Fatalf("Create after throttling: %v", err)
	}
	if n := f.count("POST /sandboxes"); n != 3 {
		t.Fatalf("POST sent %d times, want 3", n)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("backoff took %s", time.Since(start))
	}
	// An IP limit with retryAfter in the body.
	f.fail("GET /sandboxes/{id}", 1, 429, `{"ok":false,"code":"IP_RATE_LIMIT_EXCEEDED","message":"slow","retryAfter":0}`, nil)
	if _, err := d.Get(context.Background(), f.lastID()); err != nil {
		t.Fatalf("Get after IP limit: %v", err)
	}
}

func (f *fakeBoat) lastID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeID(f.seq)
}

func TestTokenSourceRefreshAndRetry(t *testing.T) {
	f := newFake(t)
	f.tokens = map[string]bool{"boat_fresh": true}
	var mu sync.Mutex
	var calls []string
	src := func(_ context.Context, rejected string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, rejected)
		if rejected == "boat_stale" {
			return "boat_fresh", nil
		}
		if len(calls) == 1 {
			return "boat_stale", nil
		}
		return "boat_fresh", nil
	}
	drv, err := provider.NewWithTokenSource(Name, provider.Credentials{"api_url": f.srv.URL + "/api/v1"}, src)
	if err != nil {
		t.Fatal(err)
	}
	d := drv.(*Driver)
	fast(d)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatalf("Create with a stale token: %v", err)
	}
	if len(calls) < 2 || calls[0] != "" || calls[1] != "boat_stale" {
		t.Fatalf("token source calls = %q", calls)
	}
	if f.auths[0] != "Bearer boat_stale" || f.auths[1] != "Bearer boat_fresh" {
		t.Fatalf("auth headers = %q", f.auths[:2])
	}

	// A second 401 is an auth error, and the source is asked only once more.
	f.mu.Lock()
	f.tokens = map[string]bool{}
	f.mu.Unlock()
	mu.Lock()
	calls = nil
	mu.Unlock()
	_, err = d.Get(context.Background(), sb.ID)
	wantKind(t, err, provider.KindAuth)
	if len(calls) != 2 {
		t.Fatalf("token source asked %d times, want 2: %q", len(calls), calls)
	}

	// A source that says the grant is gone.
	gone := func(context.Context, string) (string, error) {
		return "", provider.Errorf(Name, "token", provider.KindAuth, "reconnect boat")
	}
	d2, _ := NewWithTokenSource(provider.Credentials{"api_url": f.srv.URL + "/api/v1"}, gone)
	_, err = d2.Get(context.Background(), sb.ID)
	wantKind(t, err, provider.KindAuth)
}

func TestAPIKey401IsAuth(t *testing.T) {
	f := newFake(t)
	d := f.driver(provider.Credentials{"api_key": "boat_wrong"})
	_, err := d.Get(context.Background(), "bx_22222222")
	wantKind(t, err, provider.KindAuth)
	if n := f.count("GET /sandboxes/{id}"); n != 1 {
		t.Fatalf("an API key 401 was retried: %d calls", n)
	}
}

func TestGetStates(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	for state, want := range map[string]provider.State{
		stateProvisioning: provider.StateCreating, stateCloning: provider.StateCreating,
		stateReady: provider.StateRunning, stateIdle: provider.StateRunning, stateRunning: provider.StateRunning,
		stateArchiving: provider.StateStopped, stateArchived: provider.StateStopped, stateError: provider.StateError,
	} {
		f.mu.Lock()
		f.sandboxes[sb.ID].State = state
		f.mu.Unlock()
		got, err := d.Get(context.Background(), sb.ID)
		if err != nil || got.State != want {
			t.Errorf("state %s -> %v, %v; want %s", state, got.State, err, want)
		}
	}
	f.mu.Lock()
	f.sandboxes[sb.ID].State = stateCancelled
	f.mu.Unlock()
	_, err = d.Get(context.Background(), sb.ID)
	wantKind(t, err, provider.KindNotFound)
	_, err = d.Get(context.Background(), "bx_zzzzzzzz")
	wantKind(t, err, provider.KindNotFound)
}

func TestDeleteIdempotent(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(context.Background(), sb.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != sb.ID {
		t.Fatalf("deleted = %v (the confirm header must hold the id)", f.deleted)
	}
	if err := d.Delete(context.Background(), sb.ID); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	// A conflict while the sandbox is going away is not an error.
	sb2, _ := d.Create(context.Background(), provider.Spec{})
	f.fail("DELETE /sandboxes/{id}", 1, 409, errBody(409, "sandbox_stopping", "busy", nil), nil)
	if err := d.Delete(context.Background(), sb2.ID); err != nil {
		t.Fatalf("Delete after 409: %v", err)
	}
	wantKind(t, d.Delete(context.Background(), ""), provider.KindInvalid)
}

func TestStopStart(t *testing.T) {
	f := newFake(t)
	f.stopPolls, f.startPolls = 3, 3
	d := f.driver(nil)
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Stop(ctx, sb.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got, _ := d.Get(ctx, sb.ID); got.State != provider.StateStopped {
		t.Fatalf("after Stop: %v", got.State)
	}
	if err := d.Stop(ctx, sb.ID); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	if n := f.count("POST /sandboxes/{id}/stop"); n != 1 {
		t.Errorf("stop sent %d times", n)
	}
	// A stop still holding the machine: resume waits as boat asks.
	f.fail("POST /sandboxes/{id}/resume", 1, 409, errBody(409, codeSandboxStopping, "stopping", nil), http.Header{"Retry-After": {"0"}})
	if err := d.Start(ctx, sb.ID); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got, _ := d.Get(ctx, sb.ID); got.State != provider.StateRunning {
		t.Fatalf("after Start: %v", got.State)
	}
	if err := d.Start(ctx, sb.ID); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	// Resume of an expired snapshot.
	_ = d.Stop(ctx, sb.ID)
	f.fail("POST /sandboxes/{id}/resume", 1, 409, errBody(409, codeSnapshotExpired, "gone", nil), nil)
	wantKind(t, d.Start(ctx, sb.ID), provider.KindNotFound)
	// Resume refused by the concurrency cap.
	f.fail("POST /sandboxes/{id}/resume", 1, 429, errBody(429, codeLimitReached, "cap", nil), nil)
	wantKind(t, d.Start(ctx, sb.ID), provider.KindCapacity)
}

func TestExec(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{Env: map[string]string{"FROM_SPEC": "spec"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.Exec(ctx, sb.ID, []string{"sh", "-c", `echo "$A $FROM_SPEC"; echo err >&2; exit 3`}, provider.ExecOptions{Env: map[string]string{"A": "it's"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 3 || string(res.Stdout) != "it's spec\n" || string(res.Stderr) != "err\n" {
		t.Fatalf("Exec = %d %q %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	last := f.commands[len(f.commands)-1]
	if ts := last["timeoutSeconds"].(float64); ts < 1 || ts > maxCommandSeconds {
		t.Errorf("timeoutSeconds = %v", ts)
	}
	// A builtin is a program, not the session shell's.
	res, err = d.Exec(ctx, sb.ID, []string{"exit", "0"}, provider.ExecOptions{})
	if err != nil || res.ExitCode != 127 {
		t.Errorf("exit as a program = %d, %v", res.ExitCode, err)
	}

	// Detached returns at once.
	if _, err := d.Exec(ctx, sb.ID, []string{"sleep", "100"}, provider.ExecOptions{Detach: true, Env: map[string]string{"X": "1"}}); err != nil {
		t.Fatalf("detached Exec: %v", err)
	}
	last = f.commands[len(f.commands)-1]
	if last["detached"] != true || !strings.HasPrefix(last["command"].(string), "X='1' sh -c") {
		t.Errorf("detached body = %v", last)
	}

	// The machine is still restoring: retried. A possibly-run command: not.
	f.fail("POST /sandboxes/{id}/commands", 2, 502, errBody(502, codeDirectFailed, "sandbox_restoring", map[string]any{"retryable": true, "message": "sandbox_restoring"}), nil)
	if _, err := d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{}); err != nil {
		t.Fatalf("Exec while restoring: %v", err)
	}
	f.fail("POST /sandboxes/{id}/commands", 1, 502, errBody(502, codeDirectFailed, "agent hung up", map[string]any{"retryable": true}), nil)
	before := f.count("POST /sandboxes/{id}/commands")
	_, err = d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindUnavailable)
	if f.count("POST /sandboxes/{id}/commands") != before+1 {
		t.Errorf("a command that may have run was sent again")
	}

	// A timed-out command.
	f.fail("POST /sandboxes/{id}/commands", 1, 200, `{"ok":true,"exitCode":null,"stdout":"","stderr":"","timedOut":true}`, nil)
	_, err = d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindUnavailable)

	// A stopped sandbox.
	_ = d.Stop(ctx, sb.ID)
	_, err = d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{})
	wantKind(t, err, provider.KindUnavailable)

	for _, bad := range [][]string{nil, {""}, {"-c"}, {"a\x00b"}} {
		_, err := d.Exec(ctx, sb.ID, bad, provider.ExecOptions{})
		wantKind(t, err, provider.KindInvalid)
	}
	_, err = d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{Env: map[string]string{"A B": "x"}})
	wantKind(t, err, provider.KindInvalid)
}

func TestWriteFile(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	files := func() map[string]fakeFile {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.files[sb.ID]
	}

	// A plain file under /tmp, with a mode.
	if err := d.WriteFile(ctx, sb.ID, "/tmp/.farstar/ca.pem", strings.NewReader("pem"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got := files()["/tmp/.farstar/ca.pem"]; string(got.data) != "pem" || got.mode != "0644" {
		t.Fatalf("file = %+v", got)
	}
	// nil data is an empty file.
	if err := d.WriteFile(ctx, sb.ID, "/home/user/empty", nil, 0); err != nil {
		t.Fatalf("WriteFile(nil): %v", err)
	}
	if got, ok := files()["/home/user/empty"]; !ok || len(got.data) != 0 {
		t.Fatalf("empty file = %+v %v", got, ok)
	}

	// A private file is staged and moved into place.
	if err := d.WriteFile(ctx, sb.ID, "/tmp/.farstar/run/agent.token", strings.NewReader("tok"), 0o600); err != nil {
		t.Fatalf("WriteFile private: %v", err)
	}
	if got := files()["/tmp/.farstar/run/agent.token"]; string(got.data) != "tok" || got.mode != "0600" {
		t.Fatalf("private file = %+v", got)
	}

	// /dev/shm is outside the files API: staged and moved with a command.
	if err := d.WriteFile(ctx, sb.ID, "/dev/shm/.farstar/agent-1.token", strings.NewReader("shm"), 0o600); err != nil {
		t.Fatalf("WriteFile to /dev/shm: %v", err)
	}
	if got := files()["/dev/shm/.farstar/agent-1.token"]; string(got.data) != "shm" || got.mode != "0600" {
		t.Fatalf("shm file = %+v", got)
	}
	for p := range files() {
		if strings.Contains(p, ".farstar-write-") {
			t.Fatalf("staging left behind: %s", p)
		}
	}
	// A place the sandbox user cannot write.
	wantKind(t, d.WriteFile(ctx, sb.ID, "/root/x", strings.NewReader("x"), 0o644), provider.KindInvalid)

	for _, bad := range []string{"relative", "/tmp/dir/", "/tmp/a\nb", "/"} {
		wantKind(t, d.WriteFile(ctx, sb.ID, bad, strings.NewReader("x"), 0), provider.KindInvalid)
	}
}

func TestWriteFileLarge(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	d.inlineMax = 1 << 10
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("farstar!"), 64<<10) // 512 KiB
	if err := d.WriteFile(ctx, sb.ID, "/tmp/.farstar/farstar-agent.gz", bytes.NewReader(big), 0o755); err != nil {
		t.Fatalf("WriteFile large: %v", err)
	}
	f.mu.Lock()
	got := f.files[sb.ID]["/tmp/.farstar/farstar-agent.gz"]
	auths := slices.Clone(f.uploadAuths)
	f.mu.Unlock()
	if !bytes.Equal(got.data, big) || got.mode != "0755" {
		t.Fatalf("large file: %d bytes, mode %s", len(got.data), got.mode)
	}
	if len(auths) != 1 || auths[0] != "" {
		t.Fatalf("upload URL got an Authorization header: %q", auths)
	}
	if n := f.count("PUT /sandboxes/{id}/files"); n != 0 {
		t.Errorf("large file was sent inline %d times", n)
	}

	// A large private file goes through the upload URL into the staging dir.
	if err := d.WriteFile(ctx, sb.ID, "/dev/shm/big", bytes.NewReader(big), 0o600); err != nil {
		t.Fatalf("WriteFile large private: %v", err)
	}
	f.mu.Lock()
	got = f.files[sb.ID]["/dev/shm/big"]
	f.mu.Unlock()
	if !bytes.Equal(got.data, big) || got.mode != "0600" {
		t.Fatalf("large private file: %d bytes, mode %s", len(got.data), got.mode)
	}

	// boat's inline limit lower than expected: falls back to the upload URL.
	d.inlineMax = 4 << 20
	f.inlineLimit = 100
	if err := d.WriteFile(ctx, sb.ID, "/tmp/medium", bytes.NewReader(big[:5000]), 0); err != nil {
		t.Fatalf("WriteFile after 413: %v", err)
	}
	f.mu.Lock()
	got = f.files[sb.ID]["/tmp/medium"]
	f.mu.Unlock()
	if len(got.data) != 5000 {
		t.Fatalf("medium file has %d bytes", len(got.data))
	}
}

func TestSignedURLChecked(t *testing.T) {
	d, _ := New(provider.Credentials{"api_key": "k"})
	for _, bad := range []string{"http://x.on.boat.dev/u", "https://u:p@x.on.boat.dev/u", "/relative", "ftp://x", "https://x#f"} {
		if _, err := d.checkSignedURL(bad); err == nil {
			t.Errorf("checkSignedURL(%q) accepted it", bad)
		}
	}
	if _, err := d.checkSignedURL("https://bx-1.on.boat.dev/upload?token=abc"); err != nil {
		t.Errorf("good URL refused: %v", err)
	}
}

func TestSnapshots(t *testing.T) {
	f := newFake(t)
	f.snapPolls = 3
	d := f.driver(nil)
	ctx := context.Background()
	sb, err := d.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := d.Snapshot(ctx, sb.ID, "")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if !savedSnapshotName.MatchString(ref) {
		t.Fatalf("ref %q", ref)
	}
	if err := d.DeleteSnapshot(ctx, ref); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if err := d.DeleteSnapshot(ctx, ref); err != nil {
		t.Fatalf("second DeleteSnapshot: %v", err)
	}
	wantKind(t, d.DeleteSnapshot(ctx, "Not/A/Name"), provider.KindInvalid)

	// A failed save is removed and reported.
	f.snapshotFails = true
	_, err = d.Snapshot(ctx, sb.ID, "x")
	wantKind(t, err, provider.KindUnavailable)
	if len(f.saved) != 0 {
		t.Fatalf("failed snapshot left behind: %v", f.saved)
	}
	// Over the saved snapshot allowance with an empty wallet.
	f.fail("POST /saved-snapshots", 1, 402, errBody(402, "credit_required", "wallet empty", nil), nil)
	_, err = d.Snapshot(ctx, sb.ID, "x")
	wantKind(t, err, provider.KindCapacity)
	_, err = d.Snapshot(ctx, "bx_zzzzzzzz", "x")
	wantKind(t, err, provider.KindNotFound)
}

func TestSnapshotName(t *testing.T) {
	long := snapshotName(strings.Repeat("Ab_", 50))
	if !savedSnapshotName.MatchString(long) {
		t.Errorf("snapshotName(long) = %q", long)
	}
	if a, b := snapshotName("same"), snapshotName("same"); a == b {
		t.Errorf("two snapshots of the same name collide: %q", a)
	}
	for _, n := range []string{"", "---", "ÄÖÜ", "latest"} {
		if got := snapshotName(n); !savedSnapshotName.MatchString(got) || got == "latest" {
			t.Errorf("snapshotName(%q) = %q", n, got)
		}
	}
}

func TestRedirectToOtherOriginRefused(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization")
	}))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	d, err := New(provider.Credentials{"api_key": "secret", "api_url": api.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Get(context.Background(), "bx_22222222"); err == nil {
		t.Fatal("Get followed a cross-origin redirect")
	}
	if leaked != "" {
		t.Fatalf("credentials reached the other origin: %q", leaked)
	}
}

func TestErrorsNeverCarryTheToken(t *testing.T) {
	d, err := New(provider.Credentials{"api_key": "boat_supersecret", "api_url": "http://127.0.0.1:1/api/v1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Get(context.Background(), "bx_22222222")
	wantKind(t, err, provider.KindUnavailable)
	if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("error carries the token: %v", err)
	}
}

func TestCommandLineQuoting(t *testing.T) {
	line, err := commandLine([]string{"printf", "%s", "a'b c"}, map[string]string{"B": "2", "A": "1"})
	if err != nil {
		t.Fatal(err)
	}
	want := `A='1' B='2' sh -c 'exec "$@"' farstar-exec 'printf' '%s' 'a'\''b c'`
	if line != want {
		t.Fatalf("line = %s\nwant   %s", line, want)
	}
}
