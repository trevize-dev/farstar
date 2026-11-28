//go:build unix

package local

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	ossignal "os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
)

// shortDir returns a temp dir with a short path (macOS temp paths are long).
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "fsl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestEnsureState(t *testing.T) {
	l := Layout{Root: filepath.Join(t.TempDir(), "state")}
	st, created, err := EnsureState(l)
	if err != nil || !created {
		t.Fatalf("first: %v %v", created, err)
	}
	if !strings.HasPrefix(st.APIKey, "fsk_") || len(st.APIKey) < 30 || st.PostgresPassword == "" {
		t.Fatalf("state %+v", st)
	}
	ports := map[int]bool{st.ControlPort: true, st.RelayPort: true, st.EgressPort: true, st.PostgresPort: true}
	if len(ports) != 4 {
		t.Fatalf("ports collide: %+v", st)
	}
	fi, err := os.Stat(l.StatePath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state.json mode: %v %v", fi.Mode(), err)
	}
	if di, _ := os.Stat(l.Root); di.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode %v", di.Mode())
	}
	again, created, err := EnsureState(l)
	if err != nil || created || again.APIKey != st.APIKey || again.SigningKey != st.SigningKey {
		t.Fatalf("second EnsureState changed the state: %v %v", created, err)
	}
}

func TestPickPortAvoidsBusyDefault(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busy := ln.Addr().(*net.TCPAddr).Port
	got, err := pickPort(busy, map[int]bool{})
	if err != nil || got == busy {
		t.Fatalf("pickPort(%d) = %d, %v", busy, got, err)
	}
}

func TestPostgresPlatform(t *testing.T) {
	for _, c := range []struct {
		goos, arch string
		alpine     bool
		want       string
	}{
		{"darwin", "arm64", false, "darwin-arm64v8"},
		{"darwin", "amd64", false, "darwin-amd64"},
		{"linux", "amd64", false, "linux-amd64"},
		{"linux", "arm64", true, "linux-arm64v8-alpine"},
	} {
		got, err := postgresPlatform(c.goos, c.arch, c.alpine)
		if err != nil || got != c.want {
			t.Errorf("%+v: %q %v", c, got, err)
		}
	}
	if _, err := postgresPlatform("windows", "amd64", false); err == nil {
		t.Error("windows should be unsupported")
	}
}

func TestCheckDataDir(t *testing.T) {
	dir := t.TempDir()
	if err := checkDataDir(filepath.Join(dir, "missing")); err != nil {
		t.Errorf("missing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte("17\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkDataDir(dir); err == nil || !strings.Contains(err.Error(), "PostgreSQL 17") {
		t.Errorf("old major: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte("18\n"), 0o600)
	if err := checkDataDir(dir); err != nil {
		t.Errorf("same major: %v", err)
	}
	junk := t.TempDir()
	os.WriteFile(filepath.Join(junk, "x"), nil, 0o600)
	if err := checkDataDir(junk); err == nil {
		t.Error("a non-empty directory without PG_VERSION must not be wiped")
	}
}

func jar(t *testing.T, txz []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("postgres-test.txz")
	w.Write(txz)
	zw.Close()
	return buf.Bytes()
}

func TestFetchPostgresVerifiesChecksum(t *testing.T) {
	body := jar(t, []byte("fake archive"))
	sum := sha256.Sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer srv.Close()

	postgresSHA256["test-good"] = hex.EncodeToString(sum[:])
	postgresSHA256["test-bad"] = strings.Repeat("0", 64)
	t.Cleanup(func() { delete(postgresSHA256, "test-good"); delete(postgresSHA256, "test-bad") })

	dir := t.TempDir()
	dst := filepath.Join(dir, "pg.txz")
	if err := fetchPostgres(context.Background(), srv.URL, "test-bad", dst); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("bad checksum accepted: %v", err)
	}
	if fileExists(dst) {
		t.Fatal("a rejected download was kept")
	}
	if err := fetchPostgres(context.Background(), srv.URL, "test-good", dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "fake archive" {
		t.Fatalf("extracted %q", got)
	}
}

func TestPlanNetwork(t *testing.T) {
	st := State{ControlPort: 1, RelayPort: 2, EgressPort: 3}
	none := planNetwork("linux", st, Docker{})
	if none.relayPublic != "http://127.0.0.1:2" || len(none.relayListen) != 1 || none.rewriteHost != "" {
		t.Errorf("no docker: %+v", none)
	}
	native := planNetwork("linux", st, Docker{Available: true, BridgeGateway: "172.17.0.1"})
	if native.relayPublic != "http://172.17.0.1:2" || strings.Join(native.relayListen, ",") != "127.0.0.1:2,172.17.0.1:2" ||
		strings.Join(native.egressListen, ",") != "127.0.0.1:3,172.17.0.1:3" {
		t.Errorf("native docker: %+v", native)
	}
	desktop := planNetwork("darwin", st, Docker{Available: true})
	if desktop.relayPublic != "http://host.docker.internal:2" || desktop.rewriteHost != "host.docker.internal" || len(desktop.relayListen) != 1 {
		t.Errorf("docker desktop: %+v", desktop)
	}
	for _, p := range []netPlan{none, native, desktop} {
		if strings.Join(p.controlListen, ",") != "127.0.0.1:1" {
			t.Errorf("the control plane must only listen on loopback: %v", p.controlListen)
		}
	}
}

func TestRewriteDial(t *testing.T) {
	var got string
	dial := RewriteDial("host.docker.internal", func(_ context.Context, _, addr string) (net.Conn, error) {
		got = addr
		return nil, errors.New("stop")
	})
	dial(context.Background(), "tcp", "host.docker.internal:47081")
	if got != "127.0.0.1:47081" {
		t.Errorf("rewritten to %q", got)
	}
	dial(context.Background(), "tcp", "example.com:443")
	if got != "example.com:443" {
		t.Errorf("other host changed to %q", got)
	}
}

func TestFindAgents(t *testing.T) {
	ctx := context.Background()
	mk := func(dir string) {
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "farstar-agent-linux-amd64"), []byte("x"), 0o755)
	}
	state := filepath.Join(t.TempDir(), "agents")
	noBuild := func(context.Context, string, string) error { return errors.New("must not build") }

	envDir := t.TempDir()
	mk(envDir)
	if dir, _, err := FindAgents(ctx, AgentLookup{Env: envDir, StateDir: state, Build: noBuild}); err != nil || dir != envDir {
		t.Errorf("env: %q %v", dir, err)
	}
	if _, _, err := FindAgents(ctx, AgentLookup{Env: t.TempDir(), StateDir: state, Build: noBuild}); err == nil {
		t.Error("an empty FARSTAR_AGENT_DIR must fail")
	}

	// Release layout: bin/farstar and share/farstar/agents.
	prefix := t.TempDir()
	exe := filepath.Join(prefix, "bin", "farstar")
	mk(filepath.Join(prefix, "share", "farstar", "agents"))
	if dir, _, err := FindAgents(ctx, AgentLookup{Executable: exe, StateDir: state, Build: noBuild}); err != nil || dir != filepath.Join(prefix, "share", "farstar", "agents") {
		t.Errorf("release layout: %q %v", dir, err)
	}

	// A source checkout builds into the state dir.
	repo := t.TempDir()
	os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module farstar.sh/farstar\n\ngo 1.27\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, "cmd", "farstar-agent"), 0o755)
	sub := filepath.Join(repo, "internal", "x")
	os.MkdirAll(sub, 0o755)
	var built string
	build := func(_ context.Context, r, dir string) error { built = r; mk(dir); return nil }
	if dir, how, err := FindAgents(ctx, AgentLookup{Executable: filepath.Join(t.TempDir(), "farstar"), Cwd: sub, StateDir: state, Build: build}); err != nil || dir != state || built != repo {
		t.Errorf("source checkout: %q %q %v (built %q)", dir, how, err, built)
	}

	// Nothing anywhere: a clear error.
	_, _, err := FindAgents(ctx, AgentLookup{Executable: filepath.Join(t.TempDir(), "farstar"), StateDir: filepath.Join(t.TempDir(), "none"), Build: noBuild})
	if err == nil || !strings.Contains(err.Error(), "farstar.sh/install") {
		t.Errorf("missing agents: %v", err)
	}
}

// fakePostgres records its lifecycle.
type fakePostgres struct {
	mu      sync.Mutex
	started bool
	stopped bool
}

func (f *fakePostgres) Start(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = true
	return "postgres://fake", nil
}

func (f *fakePostgres) Stop() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	return nil
}

// fakeConnections is a ConnectionService that keeps connections in memory.
type fakeConnections struct {
	farstarv1connect.UnimplementedConnectionServiceHandler
	mu    sync.Mutex
	conns []*farstarv1.Connection
	key   string
}

func (f *fakeConnections) ListConnections(_ context.Context, req *connect.Request[farstarv1.ListConnectionsRequest]) (*connect.Response[farstarv1.ListConnectionsResponse], error) {
	if req.Header().Get("Authorization") != "Bearer "+f.key {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("bad key"))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&farstarv1.ListConnectionsResponse{Connections: f.conns}), nil
}

func (f *fakeConnections) CreateConnection(_ context.Context, req *connect.Request[farstarv1.CreateConnectionRequest]) (*connect.Response[farstarv1.CreateConnectionResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &farstarv1.Connection{Name: req.Msg.GetName(), Provider: req.Msg.GetProvider()}
	f.conns = append(f.conns, c)
	return connect.NewResponse(&farstarv1.CreateConnectionResponse{Connection: c}), nil
}

// fakeServer stands in for "farstar server": it serves /healthz and the
// connection service on the control address it is given.
func fakeServer(t *testing.T, conns *fakeConnections, seen chan<- map[string]string) func(ctx context.Context, env map[string]string) error {
	return func(ctx context.Context, env map[string]string) error {
		if seen != nil {
			seen <- env
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
		if conns != nil {
			mux.Handle(farstarv1connect.NewConnectionServiceHandler(conns))
		}
		ln, err := net.Listen("tcp", env["FARSTAR_CONTROL_ADDR"])
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: mux}
		go srv.Serve(ln)
		<-ctx.Done()
		srv.Close()
		return ctx.Err()
	}
}

func TestServe(t *testing.T) {
	l := Layout{Root: shortDir(t)}
	st, _, err := EnsureState(l)
	if err != nil {
		t.Fatal(err)
	}
	pg := &fakePostgres{}
	conns := &fakeConnections{key: st.APIKey}
	seen := make(chan map[string]string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeOptions{
			Layout:      l,
			Run:         fakeServer(t, conns, seen),
			NewPostgres: func(PostgresConfig) Postgres { return pg },
			Docker:      func(context.Context) Docker { return Docker{Available: true, BridgeGateway: "127.0.0.1"} },
			Agents:      func(context.Context) (string, string, error) { return "/agents", "test", nil },
			GOOS:        "darwin",
			Log:         slog.New(slog.DiscardHandler),
		})
	}()
	env := <-seen
	for k, want := range map[string]string{
		"FARSTAR_CONTROL_ADDR":      fmt.Sprintf("127.0.0.1:%d", st.ControlPort),
		"FARSTAR_RELAY_PUBLIC_URL":  fmt.Sprintf("http://host.docker.internal:%d", st.RelayPort),
		"FARSTAR_DATABASE_URL":      "postgres://fake",
		"FARSTAR_BOOTSTRAP_API_KEY": st.APIKey,
		"FARSTAR_SIGNING_KEY":       st.SigningKey,
		"FARSTAR_AGENT_DIR":         "/agents",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for !GetStatus(context.Background(), l).Ready {
		if time.Now().After(deadline) {
			t.Fatal("never ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s := GetStatus(context.Background(), l); s.PID != os.Getpid() || s.APIURL != st.APIURL() {
		t.Errorf("status %+v", s)
	}
	conns.mu.Lock()
	if len(conns.conns) != 1 || conns.conns[0].GetName() != "local" || conns.conns[0].GetProvider() != "docker" {
		t.Errorf("connections %+v", conns.conns)
	}
	conns.mu.Unlock()
	// A second server for the same state directory is refused.
	err = Serve(context.Background(), ServeOptions{Layout: l, Run: fakeServer(t, nil, nil)})
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("second serve: %v", err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !pg.started || !pg.stopped {
		t.Errorf("postgres lifecycle %+v", pg)
	}
	if s := GetStatus(context.Background(), l); s.Running || fileExists(l.PidPath()) || fileExists(l.ReadyPath()) {
		t.Errorf("after stop: %+v", s)
	}
	if st2, _ := LoadState(l); !st2.DockerConnectionAdded {
		t.Error("the docker connection was not recorded")
	}
}

// TestMain lets the test binary act as "farstar local serve" for
// TestStartStop: Start runs it as a separate, detached process.
func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == "local" && os.Args[2] == "serve" && os.Getenv("FARSTAR_LOCAL_TEST_SERVE") == "1" {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			ch := make(chan os.Signal, 1)
			ossignal.Notify(ch, syscall.SIGTERM, os.Interrupt)
			<-ch
			cancel()
		}()
		l := Layout{Root: os.Getenv("FARSTAR_LOCAL_DIR")}
		err := Serve(ctx, ServeOptions{
			Layout:      l,
			Run:         fakeServer(nil, nil, nil),
			NewPostgres: func(PostgresConfig) Postgres { return &fakePostgres{} },
			Docker:      func(context.Context) Docker { return Docker{Reason: "test"} },
			Agents:      func(context.Context) (string, string, error) { return "/agents", "test", nil },
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestStartStop(t *testing.T) {
	t.Setenv("FARSTAR_LOCAL_TEST_SERVE", "1")
	l := Layout{Root: shortDir(t)}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := Start(ctx, l, StartOptions{Executable: exe, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = Stop(ctx, l, 10*time.Second) })
	if !s.Ready || s.PID == os.Getpid() || s.PID == 0 {
		t.Fatalf("status %+v", s)
	}
	again, err := Start(ctx, l, StartOptions{Executable: exe})
	if err != nil || again.PID != s.PID {
		t.Fatalf("second start %+v %v", again, err)
	}
	stopped, err := Stop(ctx, l, 10*time.Second)
	if err != nil || !stopped {
		t.Fatalf("stop: %v %v", stopped, err)
	}
	if processAlive(s.PID) && syscall.Kill(s.PID, 0) == nil {
		// It may linger briefly as a zombie of nobody we can reap; the
		// lock is what counts.
		if GetStatus(ctx, l).Running {
			t.Fatal("still running after stop")
		}
	}
	if stopped, _ := Stop(ctx, l, time.Second); stopped {
		t.Error("stop of a stopped server reported stopping something")
	}
	var buf bytes.Buffer
	if err := TailLog(ctx, l, 5, false, &buf); err != nil || !strings.Contains(buf.String(), "local server is ready") {
		t.Errorf("log: %v %q", err, buf.String())
	}
}
