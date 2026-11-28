package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
	"farstar.sh/farstar/internal/agent"
	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

const (
	testSandbox       = "sbxtest001"
	testKey           = "fsk_test_key_123"
	testPreviewDomain = "preview.test"
)

// fakeControlPlane implements the generated handler interfaces in memory.
// Sandbox tokens are signed with the key the real relay verifies.
type fakeControlPlane struct {
	farstarv1connect.UnimplementedSandboxServiceHandler
	farstarv1connect.UnimplementedConnectionServiceHandler
	farstarv1connect.UnimplementedSecretServiceHandler
	farstarv1connect.UnimplementedPoolServiceHandler
	farstarv1connect.UnimplementedUsageServiceHandler

	priv     ed25519.PrivateKey
	relayURL string

	mu          sync.Mutex
	created     []*farstarv1.CreateSandboxRequest
	deleted     []string
	tokenScopes [][]string
	connections map[string]*farstarv1.CreateConnectionRequest
	secrets     map[string]*farstarv1.PutSecretRequest
	pools       map[string]*farstarv1.PutPoolRequest
	snapshots   []*farstarv1.Snapshot
	state       farstarv1.SandboxState
	// previewScheme is empty by default, as from a server older than the
	// field.
	previewScheme string
	allowedHosts  []string
	usageRequests []*farstarv1.GetUsageRequest
	// work is the fake SessionService and EnvironmentService.
	work *fakeWork
}

func (f *fakeControlPlane) sandbox() *farstarv1.Sandbox {
	return &farstarv1.Sandbox{
		Id:            testSandbox,
		State:         f.state,
		ConnectionId:  "con1",
		Provider:      "fake",
		Image:         "ubuntu:24.04",
		Labels:        map[string]string{"task": "build"},
		CreatedAt:     timestamppb.New(time.Unix(1_800_000_000, 0)),
		RelayUrl:      f.relayURL,
		PreviewDomain: testPreviewDomain,
		PreviewScheme: f.previewScheme,
		AllowedHosts:  f.allowedHosts,
	}
}

func (f *fakeControlPlane) sign(scopes []string, ttl time.Duration) (string, time.Time) {
	exp := time.Now().Add(ttl)
	tok, err := token.Sign(f.priv, token.Claims{Sandbox: testSandbox, Scopes: scopes, Expires: exp.Unix()})
	if err != nil {
		panic(err)
	}
	return tok, exp
}

func (f *fakeControlPlane) lookup(id string) error {
	if id != testSandbox {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("sandbox %q not found", id))
	}
	return nil
}

func (f *fakeControlPlane) CreateSandbox(_ context.Context, req *connect.Request[farstarv1.CreateSandboxRequest]) (*connect.Response[farstarv1.CreateSandboxResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, req.Msg)
	f.allowedHosts = req.Msg.GetAllowedHosts()
	tok, exp := f.sign([]string{token.ScopeExec, token.ScopeFiles, token.ScopePorts}, time.Hour)
	return connect.NewResponse(&farstarv1.CreateSandboxResponse{Sandbox: f.sandbox(), Token: tok, TokenExpiresAt: timestamppb.New(exp)}), nil
}

func (f *fakeControlPlane) GetSandbox(_ context.Context, req *connect.Request[farstarv1.GetSandboxRequest]) (*connect.Response[farstarv1.GetSandboxResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.lookup(req.Msg.GetId()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.GetSandboxResponse{Sandbox: f.sandbox()}), nil
}

// ListSandboxes pages one sandbox at a time so the client's paging is used.
func (f *fakeControlPlane) ListSandboxes(_ context.Context, req *connect.Request[farstarv1.ListSandboxesRequest]) (*connect.Response[farstarv1.ListSandboxesResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Msg.GetPageToken() == "" {
		return connect.NewResponse(&farstarv1.ListSandboxesResponse{Sandboxes: []*farstarv1.Sandbox{f.sandbox()}, NextPageToken: "page2"}), nil
	}
	second := f.sandbox()
	second.Id = "sbxsecond2"
	return connect.NewResponse(&farstarv1.ListSandboxesResponse{Sandboxes: []*farstarv1.Sandbox{second}}), nil
}

func (f *fakeControlPlane) DeleteSandbox(_ context.Context, req *connect.Request[farstarv1.DeleteSandboxRequest]) (*connect.Response[farstarv1.DeleteSandboxResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.lookup(req.Msg.GetId()); err != nil {
		return nil, err
	}
	f.deleted = append(f.deleted, req.Msg.GetId())
	return connect.NewResponse(&farstarv1.DeleteSandboxResponse{}), nil
}

func (f *fakeControlPlane) StopSandbox(_ context.Context, req *connect.Request[farstarv1.StopSandboxRequest]) (*connect.Response[farstarv1.StopSandboxResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.lookup(req.Msg.GetId()); err != nil {
		return nil, err
	}
	f.state = farstarv1.SandboxState_SANDBOX_STATE_STOPPED
	return connect.NewResponse(&farstarv1.StopSandboxResponse{Sandbox: f.sandbox()}), nil
}

func (f *fakeControlPlane) StartSandbox(_ context.Context, req *connect.Request[farstarv1.StartSandboxRequest]) (*connect.Response[farstarv1.StartSandboxResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.lookup(req.Msg.GetId()); err != nil {
		return nil, err
	}
	f.state = farstarv1.SandboxState_SANDBOX_STATE_RUNNING
	return connect.NewResponse(&farstarv1.StartSandboxResponse{Sandbox: f.sandbox()}), nil
}

func (f *fakeControlPlane) CreateSandboxToken(_ context.Context, req *connect.Request[farstarv1.CreateSandboxTokenRequest]) (*connect.Response[farstarv1.CreateSandboxTokenResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.lookup(req.Msg.GetSandboxId()); err != nil {
		return nil, err
	}
	f.tokenScopes = append(f.tokenScopes, req.Msg.GetScopes())
	tok, exp := f.sign(req.Msg.GetScopes(), req.Msg.GetTtl().AsDuration())
	return connect.NewResponse(&farstarv1.CreateSandboxTokenResponse{Token: tok, ExpiresAt: timestamppb.New(exp)}), nil
}

func (f *fakeControlPlane) CreateSnapshot(_ context.Context, req *connect.Request[farstarv1.CreateSnapshotRequest]) (*connect.Response[farstarv1.CreateSnapshotResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := &farstarv1.Snapshot{Id: "snp0000001", Name: req.Msg.GetName(), SandboxId: req.Msg.GetSandboxId(), Provider: "fake"}
	f.snapshots = append(f.snapshots, snap)
	return connect.NewResponse(&farstarv1.CreateSnapshotResponse{Snapshot: snap}), nil
}

func (f *fakeControlPlane) ListSnapshots(context.Context, *connect.Request[farstarv1.ListSnapshotsRequest]) (*connect.Response[farstarv1.ListSnapshotsResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&farstarv1.ListSnapshotsResponse{Snapshots: f.snapshots}), nil
}

func (f *fakeControlPlane) DeleteSnapshot(context.Context, *connect.Request[farstarv1.DeleteSnapshotRequest]) (*connect.Response[farstarv1.DeleteSnapshotResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshots = nil
	return connect.NewResponse(&farstarv1.DeleteSnapshotResponse{}), nil
}

func (f *fakeControlPlane) ListProviders(context.Context, *connect.Request[farstarv1.ListProvidersRequest]) (*connect.Response[farstarv1.ListProvidersResponse], error) {
	return connect.NewResponse(&farstarv1.ListProvidersResponse{Providers: []*farstarv1.Provider{
		{Name: "daytona", CredentialKeys: []string{"api_key", "api_url"}},
		{Name: "e2b", CredentialKeys: []string{"api_key"}},
		{Name: "docker"},
	}}), nil
}

func (f *fakeControlPlane) CreateConnection(_ context.Context, req *connect.Request[farstarv1.CreateConnectionRequest]) (*connect.Response[farstarv1.CreateConnectionResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connections[req.Msg.GetName()] = req.Msg
	return connect.NewResponse(&farstarv1.CreateConnectionResponse{Connection: &farstarv1.Connection{
		Id: "con1", Name: req.Msg.GetName(), Provider: req.Msg.GetProvider(), Priority: req.Msg.GetPriority(),
	}}), nil
}

func (f *fakeControlPlane) ListConnections(context.Context, *connect.Request[farstarv1.ListConnectionsRequest]) (*connect.Response[farstarv1.ListConnectionsResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &farstarv1.ListConnectionsResponse{}
	for name, c := range f.connections {
		out.Connections = append(out.Connections, &farstarv1.Connection{
			Id: "con-" + name, Name: name, Provider: c.GetProvider(), Priority: c.GetPriority(),
			Health:       farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY,
			Capabilities: &farstarv1.Capabilities{Stop: true, Snapshot: true},
		})
	}
	return connect.NewResponse(out), nil
}

func (f *fakeControlPlane) DeleteConnection(_ context.Context, req *connect.Request[farstarv1.DeleteConnectionRequest]) (*connect.Response[farstarv1.DeleteConnectionResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.connections[req.Msg.GetId()]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("connection %q not found", req.Msg.GetId()))
	}
	delete(f.connections, req.Msg.GetId())
	return connect.NewResponse(&farstarv1.DeleteConnectionResponse{}), nil
}

// TestConnection fails the probe for a connection named "broken".
func (f *fakeControlPlane) TestConnection(_ context.Context, req *connect.Request[farstarv1.TestConnectionRequest]) (*connect.Response[farstarv1.TestConnectionResponse], error) {
	ok := req.Msg.GetId() != "broken"
	steps := []*farstarv1.ProbeStep{
		{Name: "create", Ok: true, Duration: durationpb.New(1200 * time.Millisecond)},
		{Name: "exec", Ok: ok, Duration: durationpb.New(80 * time.Millisecond)},
	}
	if !ok {
		steps[1].Error = "exec returned 500"
	}
	return connect.NewResponse(&farstarv1.TestConnectionResponse{Ok: ok, Steps: steps}), nil
}

func (f *fakeControlPlane) PutSecret(_ context.Context, req *connect.Request[farstarv1.PutSecretRequest]) (*connect.Response[farstarv1.PutSecretResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets[req.Msg.GetName()] = req.Msg
	return connect.NewResponse(&farstarv1.PutSecretResponse{Secret: &farstarv1.Secret{
		Name: req.Msg.GetName(), Hosts: req.Msg.GetHosts(), Env: req.Msg.GetEnv(), Placeholder: "fsp_placeholder",
	}}), nil
}

func (f *fakeControlPlane) ListSecrets(context.Context, *connect.Request[farstarv1.ListSecretsRequest]) (*connect.Response[farstarv1.ListSecretsResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &farstarv1.ListSecretsResponse{}
	for name, s := range f.secrets {
		out.Secrets = append(out.Secrets, &farstarv1.Secret{Name: name, Hosts: s.GetHosts(), Env: s.GetEnv(), Placeholder: "fsp_placeholder"})
	}
	return connect.NewResponse(out), nil
}

func (f *fakeControlPlane) DeleteSecret(_ context.Context, req *connect.Request[farstarv1.DeleteSecretRequest]) (*connect.Response[farstarv1.DeleteSecretResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.secrets, req.Msg.GetName())
	return connect.NewResponse(&farstarv1.DeleteSecretResponse{}), nil
}

func (f *fakeControlPlane) PutPool(_ context.Context, req *connect.Request[farstarv1.PutPoolRequest]) (*connect.Response[farstarv1.PutPoolResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pools[req.Msg.GetName()] = req.Msg
	return connect.NewResponse(&farstarv1.PutPoolResponse{Pool: &farstarv1.Pool{
		Name: req.Msg.GetName(), ConnectionId: req.Msg.GetConnection(), Image: req.Msg.GetImage(), Size: req.Msg.GetSize(),
	}}), nil
}

func (f *fakeControlPlane) ListPools(context.Context, *connect.Request[farstarv1.ListPoolsRequest]) (*connect.Response[farstarv1.ListPoolsResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &farstarv1.ListPoolsResponse{}
	for name, p := range f.pools {
		out.Pools = append(out.Pools, &farstarv1.Pool{Name: name, ConnectionId: p.GetConnection(), Image: p.GetImage(), Size: p.GetSize(), Ready: 1})
	}
	return connect.NewResponse(out), nil
}

func (f *fakeControlPlane) DeletePool(_ context.Context, req *connect.Request[farstarv1.DeletePoolRequest]) (*connect.Response[farstarv1.DeletePoolResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pools, req.Msg.GetName())
	return connect.NewResponse(&farstarv1.DeletePoolResponse{}), nil
}

// GetUsage reports fixed usage for the period asked for, on one connection
// that exists and one that was removed.
func (f *fakeControlPlane) GetUsage(_ context.Context, req *connect.Request[farstarv1.GetUsageRequest]) (*connect.Response[farstarv1.GetUsageResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usageRequests = append(f.usageRequests, req.Msg)
	end := time.Unix(1_800_000_000, 0)
	if req.Msg.GetEnd() != nil {
		end = req.Msg.GetEnd().AsTime()
	}
	start := end.Add(-30 * 24 * time.Hour)
	if req.Msg.GetStart() != nil {
		start = req.Msg.GetStart().AsTime()
	}
	return connect.NewResponse(&farstarv1.GetUsageResponse{
		Start:          timestamppb.New(start),
		End:            timestamppb.New(end),
		SandboxSeconds: 45_090,
		Sandboxes:      7,
		Connections: []*farstarv1.ConnectionUsage{
			{ConnectionId: "con-main", Provider: "daytona", SandboxSeconds: 45_000, Sandboxes: 6},
			{ConnectionId: "con-gone", Provider: "e2b", SandboxSeconds: 90, Sandboxes: 1},
		},
	}), nil
}

func (f *fakeControlPlane) lastScopes(t *testing.T) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tokenScopes) == 0 {
		t.Fatal("no sandbox token was minted")
	}
	return f.tokenScopes[len(f.tokenScopes)-1]
}

// harness is a fake control plane plus a real relay with a real agent
// connected to it. The agent runs in this process, so "inside the sandbox"
// is this machine.
type harness struct {
	t      *testing.T
	cp     *fakeControlPlane
	pub    ed25519.PublicKey
	apiURL string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	relaySrv := httptest.NewServer(relay.New(relay.Config{PublicKey: pub, PreviewDomain: testPreviewDomain}))
	t.Cleanup(relaySrv.Close)

	cp := &fakeControlPlane{
		priv:        priv,
		relayURL:    relaySrv.URL,
		connections: map[string]*farstarv1.CreateConnectionRequest{},
		secrets:     map[string]*farstarv1.PutSecretRequest{},
		pools:       map[string]*farstarv1.PutPoolRequest{},
		state:       farstarv1.SandboxState_SANDBOX_STATE_RUNNING,
	}
	auth := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if req.Header().Get("Authorization") != "Bearer "+testKey {
				return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("invalid API key"))
			}
			return next(ctx, req)
		}
	}))
	mux := http.NewServeMux()
	mux.Handle(farstarv1connect.NewSandboxServiceHandler(cp, auth))
	mux.Handle(farstarv1connect.NewConnectionServiceHandler(cp, auth))
	mux.Handle(farstarv1connect.NewSecretServiceHandler(cp, auth))
	mux.Handle(farstarv1connect.NewPoolServiceHandler(cp, auth))
	mux.Handle(farstarv1connect.NewUsageServiceHandler(cp, auth))
	cp.work = newFakeWork(cp)
	mux.Handle(farstarv1connect.NewSessionServiceHandler(cp.work, auth))
	mux.Handle(farstarv1connect.NewEnvironmentServiceHandler(cp.work, auth))
	apiSrv := httptest.NewServer(mux)
	t.Cleanup(apiSrv.Close)

	agentTok, _ := cp.sign([]string{token.ScopeAgent}, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(ctx, agent.Config{RelayURL: relaySrv.URL, Token: agentTok, Version: "test"})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	statusTok, _ := cp.sign([]string{token.ScopeExec}, time.Hour)
	c := &agentapi.Client{RelayURL: relaySrv.URL, Sandbox: testSandbox, Token: statusTok}
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := c.Status(context.Background())
		if err == nil && len(st.Classes) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent did not connect: status=%+v err=%v", st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envAPIURL, apiSrv.URL)
	t.Setenv(envAPIKey, testKey)
	return &harness{t: t, cp: cp, pub: pub, apiURL: apiSrv.URL}
}

// run executes the CLI through Run with stdin as a pipe-like reader.
func (h *harness) run(stdin string, args ...string) (code int, stdout, stderr string) {
	h.t.Helper()
	var out, errBuf bytes.Buffer
	code = Run(context.Background(), args, strings.NewReader(stdin), &out, &errBuf)
	return code, out.String(), errBuf.String()
}

// ok runs a command that must succeed and returns its stdout.
func (h *harness) ok(stdin string, args ...string) string {
	h.t.Helper()
	code, stdout, stderr := h.run(stdin, args...)
	if code != 0 {
		h.t.Fatalf("farstar %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

func decode[T any](t *testing.T, raw string) T {
	t.Helper()
	var v T
	dec := json.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, raw)
	}
	if dec.More() {
		t.Fatalf("more than one JSON value on stdout:\n%s", raw)
	}
	return v
}

func assertNoSecrets(t *testing.T, what string, outputs ...string) {
	t.Helper()
	for _, o := range outputs {
		for _, secret := range []string{testKey, "fst1."} {
			if strings.Contains(o, secret) {
				t.Errorf("%s printed a secret (%q):\n%s", what, secret, o)
			}
		}
	}
}

func TestConfigPrecedence(t *testing.T) {
	h := newHarness(t)
	t.Setenv(envAPIURL, "")
	t.Setenv(envAPIKey, "")

	// Nothing configured, nothing to prompt on: a clear error.
	code, stdout, stderr := h.run("", "whoami")
	if code != 1 || stdout != "" || !strings.Contains(stderr, "farstar login") {
		t.Fatalf("unconfigured whoami: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, _, stderr = h.run("", "login", "--api-url", h.apiURL)
	if code != 2 || !strings.Contains(stderr, "API key is required") {
		t.Fatalf("login without a key must not prompt on a pipe: code=%d stderr=%q", code, stderr)
	}

	// A wrong key is rejected and nothing is saved.
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "farstar", "config.json")
	code, _, stderr = h.run("", "login", "--api-url", h.apiURL, "--api-key", "wrong")
	if code != 1 || !strings.Contains(stderr, "nothing was saved") {
		t.Fatalf("login with a wrong key: code=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("config was written after a failed login")
	}

	stdout = h.ok("", "login", "--api-url", h.apiURL+"/", "--api-key", testKey)
	assertNoSecrets(t, "login", stdout)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %v, want 0600", st.Mode().Perm())
	}
	var saved fileConfig
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &saved); err != nil || saved.APIKey != testKey || saved.APIURL != h.apiURL {
		t.Fatalf("saved config = %+v, err = %v", saved, err)
	}

	// Saved config alone.
	who := decode[whoamiResult](t, h.ok("", "status", "--json"))
	if !who.OK || who.APIKeySource != "config" || who.APIURLSource != "config" || len(who.Providers) != 3 {
		t.Errorf("whoami from config = %+v", who)
	}

	// The environment overrides the saved config.
	t.Setenv(envAPIKey, "wrong-from-env")
	code, stdout, stderr = h.run("", "whoami", "--json")
	if code != 1 || stdout != "" {
		t.Fatalf("env key should win over config: code=%d stdout=%q", code, stdout)
	}
	if e := decode[jsonError](t, stderr); e.Error.Code != "unauthenticated" || e.Error.Hint == "" {
		t.Errorf("error = %+v", e)
	}

	// A flag overrides the environment.
	who = decode[whoamiResult](t, h.ok("", "whoami", "--json", "--api-key", testKey))
	if who.APIKeySource != "flag" || who.APIURLSource != "config" {
		t.Errorf("whoami with flag = %+v", who)
	}
	t.Setenv(envAPIKey, "")
	t.Setenv(envAPIURL, "http://127.0.0.1:1")
	if code, _, _ := h.run("", "whoami"); code != 1 {
		t.Errorf("env URL should win over config: code=%d", code)
	}
	who = decode[whoamiResult](t, h.ok("", "--api-url", h.apiURL, "whoami", "--json"))
	if who.APIURLSource != "flag" || who.APIKeySource != "config" {
		t.Errorf("whoami with a leading flag = %+v", who)
	}

	t.Setenv(envAPIURL, "")
	h.ok("", "logout")
	if _, err := os.Stat(path); err == nil {
		t.Error("logout left the config in place")
	}
}

func TestConnections(t *testing.T) {
	h := newHarness(t)

	out := h.ok("", "providers")
	if !strings.Contains(out, "daytona") || !strings.Contains(out, "api_key, api_url") || !strings.Contains(out, "(none)") {
		t.Errorf("providers = %q", out)
	}
	provs := decode[struct {
		Providers []struct {
			Name           string   `json:"name"`
			CredentialKeys []string `json:"credential_keys"`
		} `json:"providers"`
	}](t, h.ok("", "providers", "--json"))
	if len(provs.Providers) != 3 || provs.Providers[1].CredentialKeys[0] != "api_key" {
		t.Errorf("providers --json = %+v", provs)
	}

	// Credentials: literal, from a file, and from stdin.
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := h.run("stdin-secret\n", "connections", "add", "main",
		"--provider", "daytona", "--priority", "5",
		"--credential", "api_url=https://daytona.example", "--credential", "api_key=@"+keyFile, "--credential", "org=-")
	if code != 0 {
		t.Fatalf("connections add: code=%d stderr=%s", code, stderr)
	}
	for _, s := range []string{"file-secret", "stdin-secret"} {
		if strings.Contains(stdout+stderr, s) {
			t.Errorf("connections add printed credential %q", s)
		}
	}
	h.cp.mu.Lock()
	got := h.cp.connections["main"]
	h.cp.mu.Unlock()
	want := map[string]string{"api_url": "https://daytona.example", "api_key": "file-secret", "org": "stdin-secret"}
	if got == nil || !reflect.DeepEqual(got.GetCredentials(), want) || got.GetProvider() != "daytona" || got.GetPriority() != 5 {
		t.Fatalf("CreateConnection request = %v", got)
	}

	// A provider that reads no credentials is connected without any.
	if out := h.ok("", "connections", "add", "local", "--provider", "docker"); !strings.Contains(out, "Added connection local (docker)") {
		t.Errorf("connections add without credentials = %q", out)
	}
	h.cp.mu.Lock()
	local := h.cp.connections["local"]
	delete(h.cp.connections, "local")
	h.cp.mu.Unlock()
	if local == nil || local.GetProvider() != "docker" || len(local.GetCredentials()) != 0 {
		t.Errorf("CreateConnection request without credentials = %v", local)
	}

	if code, _, stderr := h.run("", "connections", "add", "x", "--provider", "e2b", "--credential", "api_key=@/no/such/file"); code != 1 || !strings.Contains(stderr, "api_key") {
		t.Errorf("missing credential file: code=%d stderr=%q", code, stderr)
	}
	if code, _, _ := h.run("", "connections", "add", "x", "--provider", "e2b", "--credential", "api_key=-"); code != 2 {
		t.Errorf("empty stdin credential: code=%d, want 2", code)
	}
	if code, _, _ := h.run("", "connections", "add", "x", "--credential", "api_key=v"); code != 2 {
		t.Errorf("missing --provider: code=%d, want 2", code)
	}

	list := decode[struct {
		Connections []struct {
			Name         string          `json:"name"`
			Health       string          `json:"health"`
			Capabilities map[string]any  `json:"capabilities"`
			CreatedAt    json.RawMessage `json:"created_at"`
		} `json:"connections"`
	}](t, h.ok("", "connections", "list", "--json"))
	if len(list.Connections) != 1 || list.Connections[0].Name != "main" || list.Connections[0].Health != "CONNECTION_HEALTH_HEALTHY" || list.Connections[0].Capabilities["stop"] != true {
		t.Errorf("connections list --json = %+v", list)
	}
	if out := h.ok("", "connections", "ls"); !strings.Contains(out, "main") || !strings.Contains(out, "healthy") || !strings.Contains(out, "stop,snapshot") {
		t.Errorf("connections list = %q", out)
	}

	// The probe prints every step and fails the command when a step fails.
	out = h.ok("", "connections", "test", "main")
	if !strings.Contains(out, "create") || !strings.Contains(out, "exec") || !strings.Contains(out, "passed") {
		t.Errorf("connections test = %q", out)
	}
	code, stdout, _ = h.run("", "connections", "test", "broken")
	if code != 1 || !strings.Contains(stdout, "FAIL") || !strings.Contains(stdout, "exec returned 500") {
		t.Errorf("failing probe: code=%d stdout=%q", code, stdout)
	}
	code, stdout, _ = h.run("", "connections", "test", "broken", "--json")
	probe := decode[struct {
		OK    bool `json:"ok"`
		Steps []struct {
			Name  string `json:"name"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		} `json:"steps"`
	}](t, stdout)
	if code != 1 || probe.OK || len(probe.Steps) != 2 || probe.Steps[1].Error == "" {
		t.Errorf("failing probe --json: code=%d %+v", code, probe)
	}

	// Remove keeps going after a failure and reports both.
	code, stdout, _ = h.run("", "connections", "remove", "nope", "main", "--json")
	rm := decode[removeResult](t, stdout)
	if code != 1 || !reflect.DeepEqual(rm.Removed, []string{"main"}) || len(rm.Failed) != 1 || rm.Failed[0].Error.Code != "not_found" {
		t.Errorf("connections remove: code=%d %+v", code, rm)
	}
}

func TestSandboxLifecycle(t *testing.T) {
	h := newHarness(t)

	stdout := h.ok("", "create",
		"--image", "node:22", "--cpu", "1.5", "--memory", "2048", "--disk", "10",
		"--env", "A=1", "--env", "B=x=y", "--label", "task=build",
		"--connection", "main", "--connection", "backup", "--region", "eu",
		"--lifetime", "2h", "--secret", "github", "--secret", "npm",
		"--allow-host", "registry.npmjs.org", "--allow-host", "*.example.com",
		"--pool", "ci", "--idempotency-key", "idem-1")
	if stdout != testSandbox+"\n" {
		t.Errorf("create stdout = %q, want only the sandbox ID", stdout)
	}
	assertNoSecrets(t, "create", stdout)
	h.cp.mu.Lock()
	req := h.cp.created[0]
	h.cp.mu.Unlock()
	if req.GetImage() != "node:22" || req.GetResources().GetCpu() != 1.5 || req.GetResources().GetMemoryMb() != 2048 || req.GetResources().GetDiskGb() != 10 ||
		!reflect.DeepEqual(req.GetEnv(), map[string]string{"A": "1", "B": "x=y"}) ||
		!reflect.DeepEqual(req.GetLabels(), map[string]string{"task": "build"}) ||
		!reflect.DeepEqual(req.GetConnections(), []string{"main", "backup"}) ||
		!reflect.DeepEqual(req.GetSecrets(), []string{"github", "npm"}) ||
		!reflect.DeepEqual(req.GetAllowedHosts(), []string{"registry.npmjs.org", "*.example.com"}) ||
		req.GetRegion() != "eu" || req.GetLifetime().AsDuration() != 2*time.Hour ||
		req.GetPool() != "ci" || req.GetIdempotencyKey() != "idem-1" {
		t.Errorf("CreateSandbox request = %v", req)
	}

	type sandboxJSON struct {
		Sandbox struct {
			ID            string            `json:"id"`
			State         string            `json:"state"`
			RelayURL      string            `json:"relay_url"`
			PreviewDomain string            `json:"preview_domain"`
			Labels        map[string]string `json:"labels"`
			AllowedHosts  []string          `json:"allowed_hosts"`
			Attempts      []any             `json:"attempts"`
		} `json:"sandbox"`
	}
	// get shows the allowed hosts of the sandbox created above.
	if out := h.ok("", "get", testSandbox); !strings.Contains(out, "Allow hosts: registry.npmjs.org, *.example.com\n") {
		t.Errorf("get = %q", out)
	}
	if got := decode[sandboxJSON](t, h.ok("", "get", testSandbox, "--json")); !reflect.DeepEqual(got.Sandbox.AllowedHosts, []string{"registry.npmjs.org", "*.example.com"}) {
		t.Errorf("get --json allowed_hosts = %v", got.Sandbox.AllowedHosts)
	}

	stdout = h.ok("", "create", "--json")
	assertNoSecrets(t, "create --json", stdout)
	created := decode[sandboxJSON](t, stdout)
	if created.Sandbox.ID != testSandbox || created.Sandbox.State != "SANDBOX_STATE_RUNNING" || created.Sandbox.Attempts == nil {
		t.Errorf("create --json = %+v", created)
	}
	if strings.Contains(stdout, "token") {
		t.Errorf("create --json mentions a token:\n%s", stdout)
	}

	got := decode[sandboxJSON](t, h.ok("", "get", testSandbox, "--json"))
	if got.Sandbox.ID != testSandbox || got.Sandbox.PreviewDomain != testPreviewDomain || got.Sandbox.Labels["task"] != "build" {
		t.Errorf("get --json = %+v", got)
	}
	if out := h.ok("", "get", testSandbox); !strings.Contains(out, "State:       running") || strings.Contains(out, "Allow hosts") {
		t.Errorf("get = %q", out)
	}

	// list follows next_page_token.
	list := decode[struct {
		Sandboxes []struct {
			ID string `json:"id"`
		} `json:"sandboxes"`
	}](t, h.ok("", "--json", "list"))
	if len(list.Sandboxes) != 2 || list.Sandboxes[0].ID != testSandbox || list.Sandboxes[1].ID != "sbxsecond2" {
		t.Errorf("list --json = %+v", list)
	}
	if out := h.ok("", "ls"); !strings.Contains(out, "STATE") || !strings.Contains(out, "sbxsecond2") {
		t.Errorf("list = %q", out)
	}

	// stop, then a session command explains why it cannot run, then start.
	h.ok("", "stop", testSandbox)
	code, _, stderr := h.run("", "exec", testSandbox, "--", "true")
	if code != exitRemoteSetup || !strings.Contains(stderr, "is stopped") || !strings.Contains(stderr, "farstar start") {
		t.Errorf("exec on a stopped sandbox: code=%d stderr=%q", code, stderr)
	}
	h.ok("", "start", testSandbox)
	h.ok("", "exec", testSandbox, "--", "true")

	if out := h.ok("", "snapshot", testSandbox, "--name", "before"); out != "snp0000001\n" {
		t.Errorf("snapshot = %q", out)
	}
	if code, _, stderr := h.run("", "create", "--snapshot", ""); code != 2 || !strings.Contains(stderr, "--snapshot needs a value") {
		t.Errorf("create --snapshot \"\": code=%d stderr=%q, want a usage error", code, stderr)
	}
	snaps := decode[struct {
		Snapshots []struct {
			ID             string `json:"id"`
			Name           string `json:"name"`
			IncludesMemory bool   `json:"includes_memory"`
		} `json:"snapshots"`
	}](t, h.ok("", "snapshots", "--json"))
	if len(snaps.Snapshots) != 1 || snaps.Snapshots[0].Name != "before" {
		t.Errorf("snapshots --json = %+v", snaps)
	}
	// Without --name the server picks the name.
	if out := h.ok("", "snapshot", testSandbox); strings.TrimSpace(out) == "" {
		t.Errorf("snapshot without --name printed nothing")
	}
	h.ok("", "snapshots", "remove", "snp0000001")
	if out := h.ok("", "snapshots", "list"); strings.Contains(out, "before") {
		t.Errorf("snapshot still listed: %q", out)
	}

	code, stdout, _ = h.run("", "delete", testSandbox, "sbxunknown9", "--json")
	rm := decode[removeResult](t, stdout)
	if code != 1 || !reflect.DeepEqual(rm.Removed, []string{testSandbox}) || len(rm.Failed) != 1 {
		t.Errorf("delete: code=%d %+v", code, rm)
	}
	if out := h.ok("", "rm", testSandbox); out != "Deleted "+testSandbox+"\n" {
		t.Errorf("delete = %q", out)
	}
}

func TestExec(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()

	// Exit code, separate streams, stdin, cwd and env.
	code, stdout, stderr := h.run("from stdin\n", "exec", testSandbox, "--cwd", dir, "--env", "GREETING=hello", "--env", "B=2", "--",
		"sh", "-c", `echo "out $GREETING $B"; pwd; cat; echo err >&2; exit 3`)
	if code != 3 {
		t.Errorf("exit code = %d, want 3", code)
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	if stdout != "out hello 2\n"+dir+"\nfrom stdin\n" && stdout != "out hello 2\n"+realDir+"\nfrom stdin\n" {
		t.Errorf("stdout = %q", stdout)
	}
	if stderr != "err\n" {
		t.Errorf("stderr = %q", stderr)
	}
	if scopes := h.cp.lastScopes(t); !reflect.DeepEqual(scopes, []string{"exec"}) {
		t.Errorf("exec minted a token with scopes %v, want only exec", scopes)
	}

	// Without "--", flags after the sandbox ID belong to the command.
	if out := h.ok("", "exec", testSandbox, "echo", "-n", "--json"); out != "--json" {
		t.Errorf("exec without -- = %q", out)
	}
	// --no-stdin leaves stdin alone.
	if out := h.ok("ignored", "exec", "--no-stdin", testSandbox, "--", "cat"); out != "" {
		t.Errorf("exec --no-stdin = %q", out)
	}

	// --json collects instead of streaming, and still carries the exit code.
	code, stdout, stderr = h.run("", "exec", testSandbox, "--json", "--", "sh", "-c", "echo out; echo err >&2; exit 4")
	res := decode[execResult](t, stdout)
	if code != 4 || res.ExitCode != 4 || res.Stdout != "out\n" || res.Stderr != "err\n" || stderr != "" {
		t.Errorf("exec --json: code=%d res=%+v stderr=%q", code, res, stderr)
	}

	// Failures of Farstar itself are distinguishable from the command's.
	code, _, stderr = h.run("", "exec", testSandbox, "--timeout", "1s", "--", "sleep", "30")
	if code != exitTimeout || !strings.Contains(stderr, "timed out") {
		t.Errorf("timeout: code=%d stderr=%q", code, stderr)
	}
	code, stdout, stderr = h.run("", "exec", testSandbox, "--json", "--", "/no/such/binary")
	if code != exitRemoteSetup || stdout != "" {
		t.Errorf("missing binary: code=%d stdout=%q", code, stdout)
	}
	if e := decode[jsonError](t, stderr); e.Error.Message == "" {
		t.Errorf("missing binary error = %+v", e)
	}
	code, stdout, stderr = h.run("", "exec", "sbxunknown9", "--json", "--", "true")
	if e := decode[jsonError](t, stderr); code != exitRemoteSetup || stdout != "" || e.Error.Code != "not_found" {
		t.Errorf("unknown sandbox: code=%d stdout=%q err=%+v", code, stdout, e)
	}
	if code, _, _ := h.run("", "exec", testSandbox); code != 2 {
		t.Errorf("exec without a command: code=%d, want 2", code)
	}
}

// firstWrite records when the first byte arrived.
type firstWrite struct {
	mu   sync.Mutex
	at   time.Time
	data bytes.Buffer
}

func (w *firstWrite) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.at.IsZero() {
		w.at = time.Now()
	}
	return w.data.Write(p)
}

func TestExecStreamsLive(t *testing.T) {
	newHarness(t)
	var out firstWrite
	var errBuf bytes.Buffer
	began := time.Now()
	code := Run(context.Background(), []string{"exec", testSandbox, "--", "sh", "-c", "echo early; sleep 1; echo late"}, strings.NewReader(""), &out, &errBuf)
	total := time.Since(began)
	if code != 0 || out.data.String() != "early\nlate\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out.data.String(), errBuf.String())
	}
	if d := out.at.Sub(began); d > 700*time.Millisecond || total < time.Second {
		t.Errorf("first output after %v of %v; output is buffered until exit", d, total)
	}
}

func TestCp(t *testing.T) {
	h := newHarness(t)
	local := t.TempDir()
	remote := t.TempDir() // the agent runs in this process

	src := filepath.Join(local, "tool.bin")
	want := bytes.Repeat([]byte("farstar\x00"), 300_000) // 2.4 MB
	if err := os.WriteFile(src, want, 0o750); err != nil {
		t.Fatal(err)
	}

	// Upload into a directory that does not exist yet, keeping the mode.
	remoteFile := filepath.Join(remote, "nested", "dir", "tool.bin")
	up := decode[cpResult](t, h.ok("", "cp", src, testSandbox+":"+filepath.Dir(remoteFile)+"/", "--json"))
	if up.Bytes != int64(len(want)) || up.Destination != testSandbox+":"+remoteFile {
		t.Errorf("upload result = %+v", up)
	}
	if scopes := h.cp.lastScopes(t); !reflect.DeepEqual(scopes, []string{"files"}) {
		t.Errorf("cp minted a token with scopes %v, want only files", scopes)
	}
	st, err := os.Stat(remoteFile)
	if err != nil || st.Mode().Perm() != 0o750 {
		t.Fatalf("uploaded file: mode=%v err=%v", st, err)
	}

	// Download it again, into a directory.
	back := filepath.Join(local, "back")
	if err := os.Mkdir(back, 0o755); err != nil {
		t.Fatal(err)
	}
	out := h.ok("", "cp", testSandbox+":"+remoteFile, back)
	if !strings.Contains(out, fmt.Sprintf("(%d bytes)", len(want))) {
		t.Errorf("download output = %q", out)
	}
	got, err := os.ReadFile(filepath.Join(back, "tool.bin"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("round trip: %d bytes, want %d, err = %v", len(got), len(want), err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(back, ".farstar-download-*")); len(leftovers) != 0 {
		t.Errorf("temporary files left behind: %v", leftovers)
	}

	// stdin up, stdout down.
	piped := testSandbox + ":" + filepath.Join(remote, "piped.txt")
	h.ok("through a pipe", "cp", "-", piped)
	if out := h.ok("", "cp", piped, "-"); out != "through a pipe" {
		t.Errorf("cp to stdout = %q", out)
	}

	// Directories are copied recursively, both ways.
	tree := filepath.Join(local, "tree")
	for name, content := range map[string]string{"a.txt": "A", "sub/b.txt": "BB", "sub/deeper/c.txt": "CCC"} {
		writeFile(t, filepath.Join(tree, name), content)
	}
	if err := os.Symlink("a.txt", filepath.Join(tree, "link")); err != nil {
		t.Fatal(err)
	}
	upDir := decode[cpResult](t, h.ok("", "cp", tree, testSandbox+":"+filepath.Join(remote, "trees")+"/", "--json"))
	if upDir.Bytes != 6 || upDir.Destination != testSandbox+":"+filepath.Join(remote, "trees", "tree") {
		t.Errorf("directory upload result = %+v", upDir)
	}
	if got := readFile(t, filepath.Join(remote, "trees", "tree", "sub", "deeper", "c.txt")); got != "CCC" {
		t.Errorf("uploaded tree file = %q", got)
	}
	if target, err := os.Readlink(filepath.Join(remote, "trees", "tree", "link")); err != nil || target != "a.txt" {
		t.Errorf("uploaded symlink = %q, %v", target, err)
	}
	dirBack := filepath.Join(local, "dir-copy")
	h.ok("", "cp", testSandbox+":"+filepath.Join(remote, "trees", "tree"), dirBack)
	if got := readFile(t, filepath.Join(dirBack, "sub", "b.txt")); got != "BB" {
		t.Errorf("downloaded tree file = %q", got)
	}
	if leftovers, _ := filepath.Glob("/tmp/.farstar-cp-*"); len(leftovers) != 0 {
		t.Errorf("temporary archives left in the sandbox: %v", leftovers)
	}

	code, stdout, stderr := h.run("", "cp", testSandbox+":"+filepath.Join(remote, "missing"), filepath.Join(local, "missing"), "--json")
	if e := decode[jsonError](t, stderr); code != 1 || stdout != "" || e.Error.Code != "not_found" {
		t.Errorf("missing remote file: code=%d err=%+v", code, e)
	}
	if _, err := os.Stat(filepath.Join(local, "missing")); err == nil {
		t.Error("a failed download left a file behind")
	}
	for _, args := range [][]string{
		{"cp", src, filepath.Join(local, "copy")},
		{"cp", testSandbox + ":/a", testSandbox + ":/b"},
		{"cp", src, testSandbox + ":relative"},
	} {
		if code, _, _ := h.run("", args...); code != 2 {
			t.Errorf("%v: code=%d, want 2", args, code)
		}
	}
}

// lineWriter lets a test wait for output of a command that keeps running.
type lineWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *lineWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestForward(t *testing.T) {
	h := newHarness(t)

	// A server "inside the sandbox".
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "path=%s body=%s", r.URL.Path, body)
	}))
	defer backend.Close()
	_, remotePort, _ := net.SplitHostPort(backend.Listener.Addr().String())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr lineWriter
	exit := make(chan int, 1)
	go func() {
		exit <- Run(ctx, []string{"forward", testSandbox, remotePort + ":0", "--json"}, strings.NewReader(""), &stdout, &stderr)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(stdout.String(), "}\n") {
		select {
		case code := <-exit:
			t.Fatalf("forward exited early with %d: %s", code, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("forward did not print its address; stderr: %s", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	res := decode[forwardResult](t, stdout.String())
	if !strings.HasPrefix(res.LocalAddress, "127.0.0.1:") || res.LocalPort == 0 || res.SandboxID != testSandbox || fmt.Sprint(res.RemotePort) != remotePort {
		t.Fatalf("forward --json = %+v", res)
	}
	if scopes := h.cp.lastScopes(t); !reflect.DeepEqual(scopes, []string{"ports"}) {
		t.Errorf("forward minted a token with scopes %v, want only ports", scopes)
	}

	// Several requests, on fresh connections and on a reused one.
	client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	for i := range 3 {
		resp, err := client.Post(fmt.Sprintf("http://%s/hello/%d", res.LocalAddress, i), "text/plain", strings.NewReader("ping"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if want := fmt.Sprintf("path=/hello/%d body=ping", i); string(body) != want {
			t.Errorf("response = %q, want %q", body, want)
		}
		if i == 1 {
			client.CloseIdleConnections()
		}
	}

	// A client that shuts down its write side still gets the reply.
	conn, err := net.Dial("tcp", res.LocalAddress)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(conn, "GET /half HTTP/1.0\r\n\r\n")
	_ = conn.(*net.TCPConn).CloseWrite()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	reply, _ := io.ReadAll(conn)
	conn.Close()
	if !strings.Contains(string(reply), "path=/half") {
		t.Errorf("half-closed client got %q", reply)
	}

	// Interrupting stops it cleanly.
	client.CloseIdleConnections()
	cancel()
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("forward exit code = %d, want 0; stderr: %s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("forward did not stop when interrupted")
	}
	if _, err := net.DialTimeout("tcp", res.LocalAddress, time.Second); err == nil {
		t.Error("the local port is still open after forward stopped")
	}
}

func TestExpose(t *testing.T) {
	h := newHarness(t)

	// A service on the "developer machine".
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "from the laptop: "+r.URL.Path)
	}))
	defer local.Close()
	_, localPort, _ := net.SplitHostPort(local.Listener.Addr().String())

	// A free port for the sandbox side.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sandboxPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr lineWriter
	exit := make(chan int, 1)
	go func() {
		exit <- Run(ctx, []string{"expose", testSandbox, fmt.Sprintf("%s:%d", localPort, sandboxPort), "--json"}, strings.NewReader(""), &stdout, &stderr)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(stdout.String(), "}\n") {
		select {
		case code := <-exit:
			t.Fatalf("expose exited early with %d: %s", code, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("expose did not print what it exposed; stderr: %s", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	res := decode[exposeResult](t, stdout.String())
	if res.SandboxPort != sandboxPort || fmt.Sprint(res.LocalPort) != localPort || res.SandboxID != testSandbox ||
		res.SandboxAddress != fmt.Sprintf("127.0.0.1:%d", sandboxPort) || res.LocalAddress != "127.0.0.1:"+localPort {
		t.Fatalf("expose --json = %+v", res)
	}
	if scopes := h.cp.lastScopes(t); !reflect.DeepEqual(scopes, []string{"ports"}) {
		t.Errorf("expose minted a token with scopes %v, want only ports", scopes)
	}

	// A workload in the sandbox calls its own localhost.
	client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/hello", sandboxPort))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "from the laptop: /hello" {
		t.Errorf("body = %q", body)
	}
	client.CloseIdleConnections()

	// Exposing a port that is already taken fails instead of hanging.
	code, _, errOut := h.run("", "expose", testSandbox, fmt.Sprintf("%s:%d", localPort, sandboxPort))
	if code != 1 || !strings.Contains(errOut, "cannot expose") {
		t.Errorf("second expose: code=%d stderr=%q", code, errOut)
	}

	// Interrupting stops it cleanly and closes the sandbox port.
	cancel()
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("expose exit code = %d, want 0; stderr: %s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("expose did not stop when interrupted")
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", sandboxPort), time.Second)
		if err != nil {
			break
		}
		conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("the sandbox port stayed open after expose stopped")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if code, _, _ := h.run("", "expose", testSandbox, "0"); code != 2 {
		t.Errorf("expose with port 0: code=%d, want 2", code)
	}
}

func TestForwardErrors(t *testing.T) {
	h := newHarness(t)
	for _, spec := range []string{"0", "abc", "70000", "80:x", ""} {
		if code, _, _ := h.run("", "forward", testSandbox, spec); code != 2 {
			t.Errorf("forward %q: code=%d, want 2", spec, code)
		}
	}
	// The local port is already taken.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, taken, _ := net.SplitHostPort(ln.Addr().String())
	code, _, stderr := h.run("", "forward", testSandbox, "8080:"+taken)
	if code != 1 || !strings.Contains(stderr, "cannot listen") {
		t.Errorf("taken port: code=%d stderr=%q", code, stderr)
	}
}

func TestShellWithoutTTY(t *testing.T) {
	h := newHarness(t)

	// A script piped in: output comes back and the exit code is the shell's.
	code, stdout, stderr := h.run("echo marker-$((6*7))\nexit 7\n", "shell", testSandbox, "--", "sh")
	if code != 7 || !strings.Contains(stdout, "marker-42") {
		t.Errorf("piped script: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if scopes := h.cp.lastScopes(t); !reflect.DeepEqual(scopes, []string{"exec"}) {
		t.Errorf("shell minted a token with scopes %v, want only exec", scopes)
	}

	// A script that does not exit: end of input ends the shell.
	code, stdout, stderr = h.run("echo done-$((40+2))\n", "shell", testSandbox, "--", "sh")
	if code != 0 || !strings.Contains(stdout, "done-42") {
		t.Errorf("script without exit: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// A command instead of a shell, with cwd and env, collected as JSON.
	dir := t.TempDir()
	code, stdout, _ = h.run("", "shell", testSandbox, "--json", "--cwd", dir, "--env", "WHO=farstar", "--", "sh", "-c", "echo hi $WHO; basename \"$PWD\"; exit 5")
	res := decode[shellResult](t, stdout)
	if code != 5 || res.ExitCode != 5 || !strings.Contains(res.Output, "hi farstar") || !strings.Contains(res.Output, filepath.Base(dir)) {
		t.Errorf("shell --json: code=%d res=%+v", code, res)
	}

	// A command that cannot start is Farstar's failure, not exit code 0.
	code, _, stderr = h.run("", "shell", testSandbox, "--", "/no/such/shell")
	if code != exitRemoteSetup || stderr == "" {
		t.Errorf("missing shell: code=%d stderr=%q", code, stderr)
	}
}

func TestPreview(t *testing.T) {
	h := newHarness(t)
	var opened []string
	openBrowser = func(link string) error {
		opened = append(opened, link)
		return nil
	}
	t.Cleanup(func() { openBrowser = defaultOpenBrowser })

	stdout := h.ok("", "preview", testSandbox, "3000", "--ttl", "10m")
	link := strings.TrimSpace(stdout)
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "3000-"+testSandbox+"."+testPreviewDomain || u.Path != "/" {
		t.Errorf("preview link = %s", link)
	}
	claims, err := token.Verify(h.pub, u.Query().Get("farstar_token"), time.Now())
	if err != nil {
		t.Fatalf("preview token does not verify: %v", err)
	}
	if !reflect.DeepEqual(claims.Scopes, []string{token.ScopePorts}) || claims.Sandbox != testSandbox {
		t.Errorf("preview token claims = %+v, want ports only", claims)
	}
	if left := time.Until(time.Unix(claims.Expires, 0)); left > 11*time.Minute || left < 9*time.Minute {
		t.Errorf("preview token expires in %v, want about 10m", left)
	}
	if len(opened) != 0 {
		t.Error("the browser was opened without --open")
	}

	res := decode[previewResult](t, h.ok("", "preview", testSandbox, "8080", "--open", "--json"))
	if !strings.HasPrefix(res.URL, "https://8080-"+testSandbox+"."+testPreviewDomain+"/?farstar_token=") || res.Port != 8080 || res.ExpiresAt == "" {
		t.Errorf("preview --json = %+v", res)
	}
	if len(opened) != 1 || opened[0] != res.URL {
		t.Errorf("opened = %v", opened)
	}
	// The sandbox says which scheme its previews are served on.
	for _, scheme := range []string{"http", "https"} {
		h.cp.mu.Lock()
		h.cp.previewScheme = scheme
		h.cp.mu.Unlock()
		link := strings.TrimSpace(h.ok("", "preview", testSandbox, "3000"))
		if !strings.HasPrefix(link, scheme+"://3000-"+testSandbox+"."+testPreviewDomain+"/?farstar_token=") {
			t.Errorf("preview link with preview_scheme %q = %s", scheme, link)
		}
	}
	if code, _, _ := h.run("", "preview", testSandbox, "http"); code != 2 {
		t.Errorf("bad port: code=%d, want 2", code)
	}
}

func TestUsage(t *testing.T) {
	h := newHarness(t)
	h.ok("", "connections", "add", "main", "--provider", "daytona", "--credential", "api_key=k")
	lastRequest := func() *farstarv1.GetUsageRequest {
		h.cp.mu.Lock()
		defer h.cp.mu.Unlock()
		return h.cp.usageRequests[len(h.cp.usageRequests)-1]
	}

	// No flags: the server picks the period. Hours, not seconds, and the
	// connection's name where it still exists.
	out := h.ok("", "usage")
	if req := lastRequest(); req.GetStart() != nil || req.GetEnd() != nil {
		t.Errorf("usage without flags sent a period: %v", req)
	}
	for _, want := range []string{
		"Period:  2026-12-16 08:00Z to 2027-01-15 08:00Z",
		"Total:   12.53 sandbox-hours, 7 sandboxes",
		"CONNECTION  PROVIDER  HOURS  SANDBOXES",
		"main        daytona   12.50  6",
		"con-gone    e2b       0.03   1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage lacks %q:\n%s", want, out)
		}
	}

	// --since counts back from now and leaves the end to the server.
	h.ok("", "usage", "--since", "7d")
	req := lastRequest()
	if ago := time.Since(req.GetStart().AsTime()); req.GetEnd() != nil || ago < 7*24*time.Hour || ago > 7*24*time.Hour+time.Minute {
		t.Errorf("usage --since 7d request = %v", req)
	}
	h.ok("", "usage", "--since", "36h")
	if ago := time.Since(lastRequest().GetStart().AsTime()); ago < 36*time.Hour || ago > 36*time.Hour+time.Minute {
		t.Errorf("usage --since 36h started %v ago", ago)
	}

	// --start and --end, as JSON in the API's own shape.
	type usageJSON struct {
		Start          string `json:"start"`
		End            string `json:"end"`
		SandboxSeconds string `json:"sandbox_seconds"`
		Sandboxes      int    `json:"sandboxes"`
		Connections    []struct {
			ConnectionID   string `json:"connection_id"`
			Provider       string `json:"provider"`
			SandboxSeconds string `json:"sandbox_seconds"`
			Sandboxes      int    `json:"sandboxes"`
		} `json:"connections"`
	}
	got := decode[usageJSON](t, h.ok("", "usage", "--start", "2026-01-01T00:00:00Z", "--end", "2026-02-01T00:00:00+01:00", "--json"))
	if got.Start != "2026-01-01T00:00:00Z" || got.End != "2026-01-31T23:00:00Z" || got.SandboxSeconds != "45090" || got.Sandboxes != 7 ||
		len(got.Connections) != 2 || got.Connections[0].ConnectionID != "con-main" || got.Connections[1].SandboxSeconds != "90" {
		t.Errorf("usage --json = %+v", got)
	}

	for _, args := range [][]string{
		{"usage", "--since", "7d", "--start", "2026-01-01T00:00:00Z"},
		{"usage", "--since", "soon"},
		{"usage", "--since", "-3d"},
		{"usage", "--start", "yesterday"},
		{"usage", "--start", "2026-02-01T00:00:00Z", "--end", "2026-01-01T00:00:00Z"},
		{"usage", "extra"},
	} {
		if code, stdout, _ := h.run("", args...); code != 2 || stdout != "" {
			t.Errorf("%v: code=%d stdout=%q, want a usage error", args, code, stdout)
		}
	}
}

// TestExecErrorReason covers the two ways a timeout is recognised: by the
// reason current agents send, and by the message of agents older than it.
func TestExecErrorReason(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event agentapi.ExecEvent
		want  bool
	}{
		{"reason", agentapi.ExecEvent{Type: agentapi.EventError, Reason: agentapi.ReasonTimeout, Message: "killed after the limit"}, true},
		{"old agent", agentapi.ExecEvent{Type: agentapi.EventError, Message: "command timed out"}, true},
		{"start failed", agentapi.ExecEvent{Type: agentapi.EventError, Reason: agentapi.ReasonStartFailed, Message: "exec: \"x\": command timed out"}, false},
		{"other", agentapi.ExecEvent{Type: agentapi.EventError, Message: "no such file"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			// A relay stand-in that answers every exec with the event.
			relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/sandboxes/"+testSandbox+"/agent/v1/exec" {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(agentapi.ExecEvent{Type: agentapi.EventStdout, Data: []byte("partial\n")})
				_ = json.NewEncoder(w).Encode(tc.event)
			}))
			t.Cleanup(relaySrv.Close)
			h.cp.mu.Lock()
			h.cp.relayURL = relaySrv.URL
			h.cp.mu.Unlock()

			code, stdout, stderr := h.run("", "exec", testSandbox, "--timeout", "5s", "--", "sleep", "30")
			wantCode := exitRemoteSetup
			if tc.want {
				wantCode = exitTimeout
			}
			if code != wantCode || stdout != "partial\n" {
				t.Errorf("code=%d stdout=%q stderr=%q, want exit %d", code, stdout, stderr, wantCode)
			}
			if tc.want != strings.Contains(stderr, "command timed out after 5s") {
				t.Errorf("stderr = %q", stderr)
			}
		})
	}
}

func TestSecretsAndPools(t *testing.T) {
	h := newHarness(t)
	const value = "ghp_supersecretvalue"

	// Value from stdin.
	code, stdout, stderr := h.run(value+"\n", "secrets", "put", "github", "--host", "api.github.com", "--host", "*.github.com", "--env", "GITHUB_TOKEN")
	if code != 0 || strings.Contains(stdout+stderr, value) {
		t.Fatalf("secrets put: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	h.cp.mu.Lock()
	got := h.cp.secrets["github"]
	h.cp.mu.Unlock()
	if got.GetValue() != value || !reflect.DeepEqual(got.GetHosts(), []string{"api.github.com", "*.github.com"}) || got.GetEnv() != "GITHUB_TOKEN" {
		t.Errorf("PutSecret request = %v", got)
	}

	// Value from a file, with JSON output that never contains it.
	file := filepath.Join(t.TempDir(), "npm")
	if err := os.WriteFile(file, []byte("npm_filevalue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout = h.ok("", "secrets", "put", "npm", "--host", "registry.npmjs.org", "--value-file", file, "--json")
	put := decode[struct {
		Secret struct {
			Name        string   `json:"name"`
			Hosts       []string `json:"hosts"`
			Placeholder string   `json:"placeholder"`
		} `json:"secret"`
	}](t, stdout)
	if put.Secret.Name != "npm" || put.Secret.Placeholder == "" || strings.Contains(stdout, "npm_filevalue") {
		t.Errorf("secrets put --json = %s", stdout)
	}
	h.cp.mu.Lock()
	fileValue := h.cp.secrets["npm"].GetValue()
	h.cp.mu.Unlock()
	if fileValue != "npm_filevalue" {
		t.Errorf("value from file = %q", fileValue)
	}

	// No value and no terminal: an error, not a prompt.
	if code, _, stderr := h.run("", "secrets", "put", "empty", "--host", "x.test"); code != 2 || !strings.Contains(stderr, "empty") {
		t.Errorf("empty secret: code=%d stderr=%q", code, stderr)
	}
	if code, _, _ := h.run("v", "secrets", "put", "nohost"); code != 2 {
		t.Errorf("secret without --host: code=%d, want 2", code)
	}

	listed := decode[struct {
		Secrets []struct {
			Name string `json:"name"`
		} `json:"secrets"`
	}](t, h.ok("", "secrets", "list", "--json"))
	names := []string{}
	for _, s := range listed.Secrets {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"github", "npm"}) {
		t.Errorf("secrets list = %v", names)
	}
	if out := h.ok("", "secrets", "list"); !strings.Contains(out, "GITHUB_TOKEN") || strings.Contains(out, value) {
		t.Errorf("secrets list = %q", out)
	}
	h.ok("", "secrets", "remove", "github", "npm")
	if out := h.ok("", "secrets", "list"); strings.Contains(out, "github") {
		t.Errorf("secret still listed: %q", out)
	}

	h.ok("", "pools", "put", "ci", "--connection", "main", "--image", "ubuntu:24.04", "--size", "3", "--cpu", "2", "--max-age", "6h")
	h.cp.mu.Lock()
	pool := h.cp.pools["ci"]
	h.cp.mu.Unlock()
	if pool.GetConnection() != "main" || pool.GetSize() != 3 || pool.GetResources().GetCpu() != 2 || pool.GetMaxAge().AsDuration() != 6*time.Hour {
		t.Errorf("PutPool request = %v", pool)
	}
	pools := decode[struct {
		Pools []struct {
			Name  string `json:"name"`
			Size  int    `json:"size"`
			Ready int    `json:"ready"`
		} `json:"pools"`
	}](t, h.ok("", "pools", "list", "--json"))
	if len(pools.Pools) != 1 || pools.Pools[0].Size != 3 || pools.Pools[0].Ready != 1 {
		t.Errorf("pools list --json = %+v", pools)
	}
	if out := h.ok("", "pools", "list"); !strings.Contains(out, "1/3") {
		t.Errorf("pools list = %q", out)
	}
	if code, _, _ := h.run("", "pools", "put", "x"); code != 2 {
		t.Errorf("pool without --connection: code=%d, want 2", code)
	}
	rm := decode[removeResult](t, h.ok("", "pools", "remove", "ci", "--json"))
	if !reflect.DeepEqual(rm.Removed, []string{"ci"}) || len(rm.Failed) != 0 {
		t.Errorf("pools remove = %+v", rm)
	}
}

func TestErrors(t *testing.T) {
	h := newHarness(t)

	// Plain: one line on stderr, nothing on stdout.
	code, stdout, stderr := h.run("", "get", "sbxunknown9")
	if code != 1 || stdout != "" || !strings.HasPrefix(stderr, "farstar: ") || !strings.Contains(stderr, "not found") {
		t.Errorf("get unknown: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	// --json: a JSON error object on stderr, still nothing on stdout.
	code, stdout, stderr = h.run("", "get", "sbxunknown9", "--json")
	if e := decode[jsonError](t, stderr); code != 1 || stdout != "" || e.Error.Code != "not_found" || !strings.Contains(e.Error.Message, "not found") {
		t.Errorf("get unknown --json: code=%d stdout=%q err=%+v", code, stdout, e)
	}
	// Usage errors exit 2, also as JSON, wherever --json appears.
	for _, args := range [][]string{
		{"get", "--json"},
		{"--json", "nonsense"},
		{"get", "--bogus", "--json", testSandbox},
		{"connections", "frobnicate", "--json"},
		{"create", "--lifetime", "soon", "--json"},
		{"create", "--env", "=novalue", "--json"},
	} {
		code, stdout, stderr := h.run("", args...)
		if e := decode[jsonError](t, stderr); code != 2 || stdout != "" || e.Error.Code != "usage" {
			t.Errorf("%v: code=%d stdout=%q err=%+v", args, code, stdout, e)
		}
	}
	// Names owned by other parts of the binary are not defined here.
	for _, name := range []string{"server", "keygen", "token"} {
		if findCommand(name) != nil {
			t.Errorf("the client must not define %q", name)
		}
	}
}

func TestHelp(t *testing.T) {
	// Help needs no configuration and no network.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envAPIURL, "")
	t.Setenv(envAPIKey, "")
	run := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := Run(context.Background(), args, strings.NewReader(""), &out, &errBuf)
		return code, out.String(), errBuf.String()
	}
	seen := map[string]bool{}
	for _, c := range commands() {
		if c.example == "" || c.short == "" {
			t.Errorf("%s: missing short text or example", c.name)
		}
		seen[c.name] = true
		code, stdout, stderr := run(append(strings.Fields(c.name), "--help")...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage: farstar "+c.name) || !strings.Contains(stdout, "Example:") || !strings.Contains(stdout, "--json") {
			t.Errorf("%s --help: code=%d stderr=%q\n%s", c.name, code, stderr, stdout)
		}
	}
	for _, want := range []string{
		"login", "whoami", "providers", "connections add", "connections list", "connections remove", "connections test",
		"create", "list", "get", "delete", "stop", "start", "snapshot", "snapshots",
		"exec", "shell", "cp", "forward", "expose", "preview",
		"secrets put", "secrets list", "secrets remove", "pools put", "pools list", "pools remove",
		"usage",
	} {
		if !seen[want] {
			t.Errorf("command %q is missing", want)
		}
	}
	for alias, target := range aliases {
		if !seen[target] {
			t.Errorf("alias %q points at unknown command %q", alias, target)
		}
	}

	if code, stdout, _ := run("--help"); code != 0 || !strings.Contains(stdout, "Usage: farstar <command>") {
		t.Errorf("--help: code=%d\n%s", code, stdout)
	}
	if code, stdout, _ := run("help", "connections", "add"); code != 0 || !strings.Contains(stdout, "KEY=@FILE") {
		t.Errorf("help connections add: code=%d\n%s", code, stdout)
	}
	if code, stdout, _ := run("connections", "add", "--help"); code != 0 || !strings.Contains(stdout, "needs no\n--credential") {
		t.Errorf("connections add --help does not say credentials are optional: code=%d\n%s", code, stdout)
	}
	// exec says when stdin is read and who has to pass --no-stdin.
	if code, stdout, _ := run("exec", "--help"); code != 0 || !strings.Contains(stdout, "read to the end before the command\nstarts") || !strings.Contains(stdout, "must pass --no-stdin") {
		t.Errorf("exec --help does not explain stdin: code=%d\n%s", code, stdout)
	}
	if code, stdout, _ := run("secrets", "--help"); code != 0 || !strings.Contains(stdout, "put") {
		t.Errorf("secrets --help: code=%d\n%s", code, stdout)
	}
	// No command: usage on stderr, exit 2, stdout untouched.
	if code, stdout, stderr := run(); code != 2 || stdout != "" || !strings.Contains(stderr, "Usage:") {
		t.Errorf("no args: code=%d stdout=%q", code, stdout)
	}
	if code, stdout, stderr := run("pools"); code != 2 || stdout != "" || !strings.Contains(stderr, "Usage:") {
		t.Errorf("group without a command: code=%d stdout=%q", code, stdout)
	}
	// A key given before --help must not be echoed as the flag's default.
	if _, stdout, _ := run("whoami", "--api-key", "fsk_leak", "--help"); strings.Contains(stdout, "fsk_leak") {
		t.Errorf("help printed the API key:\n%s", stdout)
	}
}

func TestTokenCacheStaysInMemory(t *testing.T) {
	h := newHarness(t)
	a := &app{stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, http: http.DefaultClient, tokens: map[string][]sandboxToken{}}
	ctx := context.Background()

	// create seeds the cache, so a session in the same process mints nothing.
	c := findCommand("create")
	if err := c.run(ctx, a, c, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := a.token(ctx, testSandbox, scopeExec); err != nil {
		t.Fatal(err)
	}
	if _, err := a.token(ctx, testSandbox, scopeFiles, scopePorts); err != nil {
		t.Fatal(err)
	}
	h.cp.mu.Lock()
	minted := len(h.cp.tokenScopes)
	h.cp.mu.Unlock()
	if minted != 0 {
		t.Errorf("minted %d tokens although create returned one", minted)
	}

	// An expiring token is replaced, with only the scopes asked for.
	a.tokens[testSandbox] = []sandboxToken{{token: "stale", scopes: []string{scopeExec}, expires: time.Now().Add(5 * time.Second)}}
	tok, err := a.token(ctx, testSandbox, scopeExec)
	if err != nil || tok == "stale" {
		t.Fatalf("stale token was reused: %q, %v", tok, err)
	}
	if scopes := h.cp.lastScopes(t); !reflect.DeepEqual(scopes, []string{"exec"}) {
		t.Errorf("scopes = %v", scopes)
	}

	// Nothing but the config directory exists on disk, and it holds no token.
	err = filepath.WalkDir(os.Getenv("XDG_CONFIG_HOME"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, _ := os.ReadFile(path)
		if bytes.Contains(raw, []byte("fst1.")) {
			t.Errorf("%s contains a sandbox token", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
