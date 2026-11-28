package relay_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"farstar.sh/farstar/internal/agent"
	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/desktop/desktoptest"
	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

const (
	sandbox       = "sbxtest001"
	previewDomain = "preview.test"
)

// peerKey is the replicas' shared key in tests.
var peerKey = bytes.Repeat([]byte("k"), relay.MinPeerKeyBytes)

type env struct {
	t     *testing.T
	priv  ed25519.PrivateKey
	relay *httptest.Server
}

// start runs a relay and a connected agent, and waits for both tunnels.
func start(t *testing.T) *env {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(relay.New(relay.Config{PublicKey: pub, PreviewDomain: previewDomain}))
	t.Cleanup(srv.Close)
	e := &env{t: t, priv: priv, relay: srv}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(ctx, agent.Config{
			RelayURL: srv.URL,
			Token:    e.token(sandbox, time.Hour, token.ScopeAgent),
			Version:  "test",
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	c := e.client(token.ScopeExec)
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
	return e
}

func (e *env) token(sbx string, ttl time.Duration, scopes ...string) string {
	e.t.Helper()
	tok, err := token.Sign(e.priv, token.Claims{
		Sandbox: sbx,
		Scopes:  scopes,
		Expires: time.Now().Add(ttl).Unix(),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *env) client(scopes ...string) *agentapi.Client {
	return &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sandbox, Token: e.token(sandbox, time.Hour, scopes...)}
}

func statusCode(err error) int {
	var se *agentapi.StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

func TestExec(t *testing.T) {
	e := start(t)
	c := e.client(token.ScopeExec)
	ctx := context.Background()

	res, err := c.Exec(ctx, agentapi.ExecRequest{
		Cmd:   []string{"sh", "-c", `echo "out $GREETING"; cat; echo err >&2; exit 3`},
		Env:   map[string]string{"GREETING": "hello"},
		Stdin: []byte("from stdin\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.Stdout); got != "out hello\nfrom stdin\n" {
		t.Errorf("stdout = %q", got)
	}
	if got := string(res.Stderr); got != "err\n" {
		t.Errorf("stderr = %q", got)
	}
	if res.ExitCode != 3 {
		t.Errorf("exit code = %d, want 3", res.ExitCode)
	}

	info, err := c.Info(ctx)
	if err != nil || info.Version != "test" {
		t.Errorf("info = %+v, err = %v", info, err)
	}
}

func TestExecStreamsBeforeExit(t *testing.T) {
	e := start(t)
	c := e.client(token.ScopeExec)
	first := make(chan time.Time, 1)
	began := time.Now()
	_, err := c.ExecStream(context.Background(), agentapi.ExecRequest{
		Cmd: []string{"sh", "-c", "echo early; sleep 1; echo late"},
	}, func(agentapi.ExecEvent) error {
		select {
		case first <- time.Now():
		default:
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if d := (<-first).Sub(began); d > 700*time.Millisecond {
		t.Errorf("first output arrived after %v; output is being buffered until exit", d)
	}
}

func TestExecFailures(t *testing.T) {
	e := start(t)
	c := e.client(token.ScopeExec)
	ctx := context.Background()

	if _, err := c.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"/no/such/binary"}}); err == nil {
		t.Error("expected an error for a missing binary")
	}
	_, err := c.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"sleep", "30"}, TimeoutSeconds: 1})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("timeout error = %v", err)
	}
	if _, err := c.Exec(ctx, agentapi.ExecRequest{}); statusCode(err) != http.StatusBadRequest {
		t.Errorf("empty cmd: err = %v, want 400", err)
	}
}

func TestExecKilledWhenCallerDisconnects(t *testing.T) {
	e := start(t)
	c := e.client(token.ScopeExec)
	marker := filepath.Join(t.TempDir(), "survived")

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		_, _ = c.ExecStream(ctx, agentapi.ExecRequest{
			Cmd: []string{"sh", "-c", "echo started; sleep 2; touch " + marker},
		}, func(agentapi.ExecEvent) error {
			select {
			case <-started:
			default:
				close(started)
			}
			return nil
		})
	}()
	<-started
	cancel()
	time.Sleep(3 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Error("command kept running after the caller disconnected")
	}
}

func TestFiles(t *testing.T) {
	e := start(t)
	c := e.client(token.ScopeFiles)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deep", "file.bin")
	want := bytes.Repeat([]byte("farstar\x00"), 300_000) // 2.4 MB, crosses many frames

	if err := c.WriteFile(ctx, path, bytes.NewReader(want), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := c.ReadFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("read back %d bytes, want %d", len(got), len(want))
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, err = %v", st.Mode().Perm(), err)
	}

	entries, err := c.ListFiles(ctx, filepath.Dir(path))
	if err != nil || len(entries) != 1 || entries[0].Name != "file.bin" || entries[0].Size != int64(len(want)) {
		t.Errorf("list = %+v, err = %v", entries, err)
	}

	if err := c.DeleteFile(ctx, filepath.Join(dir, "nested")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadFile(ctx, path); statusCode(err) != http.StatusNotFound {
		t.Errorf("read after delete: err = %v, want 404", err)
	}
	if _, err := c.ReadFile(ctx, "relative/path"); statusCode(err) != http.StatusBadRequest {
		t.Errorf("relative path: err = %v, want 400", err)
	}
}

func TestAuthorization(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	exec := agentapi.ExecRequest{Cmd: []string{"true"}}

	cases := []struct {
		name string
		c    *agentapi.Client
		want int
	}{
		{"no token", &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sandbox}, http.StatusUnauthorized},
		{"garbage token", &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sandbox, Token: "fst1.e30.AAAA"}, http.StatusUnauthorized},
		{"expired token", &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sandbox, Token: e.token(sandbox, -time.Minute, token.ScopeExec)}, http.StatusUnauthorized},
		{"other sandbox", &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sandbox, Token: e.token("sbxother99", time.Hour, token.ScopeExec)}, http.StatusForbidden},
		{"missing scope", e.client(token.ScopeFiles), http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.c.Exec(ctx, exec); statusCode(err) != tc.want {
				t.Errorf("err = %v, want status %d", err, tc.want)
			}
		})
	}

	// A token signed by a different key must not be accepted.
	_, otherKey, _ := ed25519.GenerateKey(nil)
	forged, _ := token.Sign(otherKey, token.Claims{Sandbox: sandbox, Scopes: []string{token.ScopeExec}, Expires: time.Now().Add(time.Hour).Unix()})
	c := &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sandbox, Token: forged}
	if _, err := c.Exec(ctx, exec); statusCode(err) != http.StatusUnauthorized {
		t.Errorf("forged token: err = %v, want 401", err)
	}

	// A user token must not be able to register as the agent.
	req, _ := http.NewRequest(http.MethodGet, e.relay.URL+"/agent/connect?class=control", nil)
	req.Header.Set("Authorization", "Bearer "+e.token(sandbox, time.Hour, token.ScopeExec))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("agent connect with a user token: status = %d, want 401", resp.StatusCode)
	}
}

func TestSandboxNotConnected(t *testing.T) {
	e := start(t)
	const other = "sbxoffline1"
	c := &agentapi.Client{RelayURL: e.relay.URL, Sandbox: other, Token: e.token(other, time.Hour, token.ScopeExec)}
	if _, err := c.Exec(context.Background(), agentapi.ExecRequest{Cmd: []string{"true"}}); statusCode(err) != http.StatusServiceUnavailable {
		t.Errorf("err = %v, want 503", err)
	}
	st, err := c.Status(context.Background())
	if err != nil || st.Connected {
		t.Errorf("status = %+v, err = %v", st, err)
	}
}

func TestPreview(t *testing.T) {
	e := start(t)

	// A "dev server" inside the sandbox.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("farstar_preview"); err == nil {
			t.Error("the preview token cookie reached the application")
		}
		fmt.Fprintf(w, "host=%s path=%s q=%s auth=%s", r.Host, r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Custom"))
	}))
	defer backend.Close()
	port := backend.Listener.Addr().(interface{ String() string }).String()
	port = port[strings.LastIndex(port, ":")+1:]
	host := port + "-" + sandbox + "." + previewDomain
	tok := e.token(sandbox, time.Hour, token.ScopePorts)

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string, mutate func(*http.Request)) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, e.relay.URL+path, nil)
		req.Host = host
		if mutate != nil {
			mutate(req)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}

	// No token.
	if resp, _ := get("/", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no token: status = %d, want 401", resp.StatusCode)
	}

	// Bearer token.
	resp, body := get("/app/page?x=1", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Custom", "kept")
	})
	if want := "host=" + host + " path=/app/page q=x=1 auth=kept"; resp.StatusCode != 200 || body != want {
		t.Errorf("bearer: status = %d body = %q, want %q", resp.StatusCode, body, want)
	}

	// Token link: sets a cookie and redirects to the clean URL.
	resp, _ = get("/app?x=1&farstar_token="+url.QueryEscape(tok), nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/app?x=1" {
		t.Fatalf("token link: status = %d location = %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly {
		t.Fatalf("token link: cookies = %+v", cookies)
	}
	resp, body = get("/app?x=1", func(r *http.Request) { r.AddCookie(cookies[0]) })
	if resp.StatusCode != 200 || !strings.Contains(body, "path=/app q=x=1") {
		t.Errorf("cookie: status = %d body = %q", resp.StatusCode, body)
	}

	// A token for the right sandbox without the ports scope.
	resp, _ = get("/", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+e.token(sandbox, time.Hour, token.ScopeExec))
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("wrong scope: status = %d, want 403", resp.StatusCode)
	}

	// A port nothing listens on.
	req, _ := http.NewRequest(http.MethodGet, e.relay.URL+"/", nil)
	req.Host = "1-" + sandbox + "." + previewDomain
	req.Header.Set("Authorization", "Bearer "+tok)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusBadGateway {
		t.Errorf("closed port: status = %d, want 502", r2.StatusCode)
	}
}

func TestPTY(t *testing.T) {
	e := start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(e.relay.URL, "http") + "/v1/sandboxes/" + sandbox + "/agent/v1/pty?token=" + url.QueryEscape(e.token(sandbox, time.Hour, token.ScopeExec))
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()

	start, _ := json.Marshal(agentapi.PTYStart{Cmd: []string{"sh"}, Cols: 100, Rows: 30})
	if err := c.Write(ctx, websocket.MessageText, start); err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageBinary, []byte("stty size; exit 7\n")); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	exit := -1
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageBinary {
			out.Write(data)
			continue
		}
		var ctl agentapi.PTYControl
		if json.Unmarshal(data, &ctl) == nil && ctl.Exit != nil {
			exit = *ctl.Exit
		}
	}
	if !strings.Contains(out.String(), "30 100") {
		t.Errorf("terminal size not applied; output = %q", out.String())
	}
	if exit != 7 {
		t.Errorf("exit = %d, want 7", exit)
	}
}

func TestAgentReconnects(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	rl := relay.New(relay.Config{PublicKey: pub})
	var handler http.Handler = rl
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	defer srv.Close()

	sign := func(scope string) string {
		tok, _ := token.Sign(priv, token.Claims{Sandbox: sandbox, Scopes: []string{scope}, Expires: time.Now().Add(time.Hour).Unix()})
		return tok
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(ctx, agent.Config{RelayURL: srv.URL, Token: sign(token.ScopeAgent)})
	}()
	defer func() {
		cancel()
		<-done
	}()

	c := &agentapi.Client{RelayURL: srv.URL, Sandbox: sandbox, Token: sign(token.ScopeExec)}
	waitConnected := func() {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if st, err := c.Status(context.Background()); err == nil && len(st.Classes) == 2 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("agent did not connect")
	}
	waitConnected()

	// Drop every open connection, as a relay restart would.
	srv.CloseClientConnections()
	waitConnected()
	res, err := c.Exec(context.Background(), agentapi.ExecRequest{Cmd: []string{"echo", "back"}})
	if err != nil || string(res.Stdout) != "back\n" {
		t.Errorf("exec after reconnect: %q, %v", res.Stdout, err)
	}
}

func TestExposeLocalService(t *testing.T) {
	e := start(t)
	// A service on the "developer machine".
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "from the laptop: "+r.URL.Path)
	}))
	defer local.Close()

	// Pick a free port for the sandbox side.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	c := e.client(token.ScopePorts)
	exp, err := c.Expose(context.Background(), port)
	if err != nil {
		t.Fatal(err)
	}
	go exp.Serve(local.Listener.Addr().String())

	// A workload in the sandbox calls localhost:<port>.
	sandboxURL := fmt.Sprintf("http://127.0.0.1:%d/hello", port)
	resp, err := http.Get(sandboxURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "from the laptop: /hello" {
		t.Errorf("body = %q", body)
	}

	// The port is taken while exposed.
	if _, err := c.Expose(context.Background(), port); err == nil {
		t.Error("exposing a port twice should fail")
	}

	// Closing the exposure closes the sandbox port.
	exp.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			break
		}
		conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("sandbox port stayed open after the exposure closed")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Without the ports scope it is refused.
	if _, err := e.client(token.ScopeExec).Expose(context.Background(), port); err == nil {
		t.Error("expose without the ports scope should fail")
	}
}

func TestRequestsReachTheReplicaHoldingTheTunnel(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	sign := func(scopes ...string) string {
		tok, _ := token.Sign(priv, token.Claims{Sandbox: sandbox, Scopes: scopes, Expires: time.Now().Add(time.Hour).Unix()})
		return tok
	}

	// Replica A holds the agent's tunnel; replica B receives the client.
	a := httptest.NewServer(relay.New(relay.Config{PublicKey: pub, PreviewDomain: previewDomain, PeerKey: peerKey}))
	defer a.Close()
	var probes int
	b := httptest.NewServer(relay.New(relay.Config{
		PublicKey:     pub,
		PreviewDomain: previewDomain,
		PeerKey:       peerKey,
		Peers: func(context.Context) []string {
			probes++
			return []string{"http://127.0.0.1:1", a.URL} // one dead peer, one live
		},
	}))
	defer b.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(ctx, agent.Config{RelayURL: a.URL, Token: sign(token.ScopeAgent)})
	}()
	defer func() {
		cancel()
		<-done
	}()

	viaB := &agentapi.Client{RelayURL: b.URL, Sandbox: sandbox, Token: sign(token.ScopeExec, token.ScopeFiles, token.ScopePorts)}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if st, err := viaB.Status(context.Background()); err == nil && len(st.Classes) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replica B never saw the agent through replica A")
		}
		time.Sleep(20 * time.Millisecond)
	}

	res, err := viaB.Exec(context.Background(), agentapi.ExecRequest{Cmd: []string{"echo", "routed"}})
	if err != nil || string(res.Stdout) != "routed\n" {
		t.Fatalf("exec via B: %q, %v", res.Stdout, err)
	}

	// Previews keep their hostname across the hop.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.Host) }))
	defer backend.Close()
	host := fmt.Sprintf("%d-%s.%s", backend.Listener.Addr().(*net.TCPAddr).Port, sandbox, previewDomain)
	req, _ := http.NewRequest(http.MethodGet, b.URL+"/", nil)
	req.Host = host
	req.Header.Set("Authorization", "Bearer "+viaB.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != host {
		t.Errorf("preview via B: status %d body %q, want host %q", resp.StatusCode, body, host)
	}

	// The lookup is cached: many requests, few peer discoveries.
	before := probes
	for range 5 {
		if _, err := viaB.Exec(context.Background(), agentapi.ExecRequest{Cmd: []string{"true"}}); err != nil {
			t.Fatal(err)
		}
	}
	if probes != before {
		t.Errorf("peer discovery ran %d more times; expected the cached replica to be reused", probes-before)
	}

	// A sandbox connected nowhere still answers 503, not a loop.
	const other = "sbxnowhere1"
	tok, _ := token.Sign(priv, token.Claims{Sandbox: other, Scopes: []string{token.ScopeExec}, Expires: time.Now().Add(time.Hour).Unix()})
	nowhere := &agentapi.Client{RelayURL: b.URL, Sandbox: other, Token: tok}
	if _, err := nowhere.Exec(context.Background(), agentapi.ExecRequest{Cmd: []string{"true"}}); statusCode(err) != http.StatusServiceUnavailable {
		t.Errorf("unconnected sandbox via B: %v, want 503", err)
	}
}

func TestMain(m *testing.M) {
	// The desktop tests start this binary again as a stand-in for voxl.
	desktoptest.Main()
	os.Exit(m.Run())
}

// startDesktop runs a relay and an agent whose desktop uses stand-ins for
// voxl and Xvfb, and starts the desktop.
func startDesktop(t *testing.T) (*env, *desktoptest.Fakes) {
	t.Helper()
	f := desktoptest.Install(t)
	f.Setenv(t)
	e := start(t)
	c := e.client(token.ScopeDesktop)
	t.Cleanup(func() { _, _ = c.DesktopStop(context.Background()) })
	st, err := c.DesktopStart(context.Background(), agentapi.DesktopStartRequest{Width: 1024, Height: 768})
	if err != nil || st.State != agentapi.DesktopRunning || st.Width != 1024 {
		t.Fatalf("desktop start: %+v, %v", st, err)
	}
	return e, f
}

type response struct {
	*http.Response
	body string
}

// fetch sends one request without following redirects.
func fetch(t *testing.T, method, url string, mutate func(*http.Request)) response {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(req)
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return response{resp, string(body)}
}

func withBearer(tok string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

// desktopSocket opens the stream's socket and reads voxl's hello.
func desktopSocket(t *testing.T, ctx context.Context, wsURL string, header http.Header) (*websocket.Conn, map[string]any) {
	t.Helper()
	c, resp, err := desktoptest.Dial(ctx, t, wsURL, header)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("desktop socket: %v (status %d)", err, code)
	}
	_, data, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var hello map[string]any
	if err := json.Unmarshal(data, &hello); err != nil || hello["t"] != "hello" {
		t.Fatalf("first socket message = %q", data)
	}
	if typ, _, err := c.Read(ctx); err != nil || typ != websocket.MessageBinary {
		t.Fatalf("video message: %v, %v", typ, err)
	}
	return c, hello
}

func TestDesktopStream(t *testing.T) {
	e, f := startDesktop(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := e.client().DesktopStreamURL()
	wsStream := "ws" + strings.TrimPrefix(stream, "http")
	tok := e.token(sandbox, time.Hour, token.ScopeDesktop)
	password := f.Starts(t, "voxl")[0].Password

	// Refused without a token for this sandbox's desktop.
	refusals := []struct {
		name   string
		mutate func(*http.Request)
		want   int
	}{
		{"no token", nil, http.StatusUnauthorized},
		{"garbage", withBearer("fst1.e30.AAAA"), http.StatusUnauthorized},
		{"expired", withBearer(e.token(sandbox, -time.Minute, token.ScopeDesktop)), http.StatusUnauthorized},
		{"other sandbox", withBearer(e.token("sbxother99", time.Hour, token.ScopeDesktop)), http.StatusForbidden},
		{"other scopes", withBearer(e.token(sandbox, time.Hour, token.ScopeExec, token.ScopeFiles, token.ScopePorts)), http.StatusForbidden},
		{"voxl password as bearer", withBearer(password), http.StatusUnauthorized},
		{"cookie with the wrong name", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "farstar_preview", Value: tok}) }, http.StatusUnauthorized},
	}
	for _, tc := range refusals {
		for _, path := range []string{"", "screenshot", "ws"} {
			if resp := fetch(t, "GET", stream+path, tc.mutate); resp.StatusCode != tc.want {
				t.Errorf("%s: GET %q = %d, want %d", tc.name, path, resp.StatusCode, tc.want)
			}
		}
	}
	if n := len(f.Events(t)); n != 2 { // the two start events
		t.Fatalf("refused requests reached voxl: %+v", f.Events(t))
	}
	if _, err := e.client(token.ScopeExec).DesktopStatus(ctx); statusCode(err) != http.StatusForbidden {
		t.Errorf("status without the desktop scope: %v, want 403", err)
	}
	if _, err := e.client(token.ScopeExec).DesktopStop(ctx); statusCode(err) != http.StatusForbidden {
		t.Errorf("stop without the desktop scope: %v, want 403", err)
	}

	// Reachable with the desktop scope. The caller's own credentials and
	// cookies go no further than the relay.
	resp := fetch(t, "GET", stream+"?stats&token="+url.QueryEscape(tok), func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set(agentapi.HeaderDesktopAccess, "view")
		r.AddCookie(&http.Cookie{Name: "farstar_desktop", Value: tok})
		r.AddCookie(&http.Cookie{Name: "other", Value: "1"})
	})
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("a link with a token must redirect; status = %d", resp.StatusCode)
	}
	resp = fetch(t, "GET", stream+"?stats", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+tok)
		r.AddCookie(&http.Cookie{Name: "farstar_desktop", Value: tok})
		r.AddCookie(&http.Cookie{Name: "other", Value: "1"})
	})
	if resp.StatusCode != 200 || !strings.Contains(resp.body, `<script src="client.js">`) {
		t.Fatalf("page = %d %q", resp.StatusCode, resp.body)
	}
	if resp := fetch(t, "GET", stream+"client.js", withBearer(tok)); resp.StatusCode != 200 || !strings.Contains(resp.body, "new URL('ws', location.href)") {
		t.Errorf("client.js = %d %q", resp.StatusCode, resp.body)
	}
	if resp := fetch(t, "POST", stream+"record/start", withBearer(tok)); resp.StatusCode != 200 {
		t.Errorf("record/start with the desktop scope = %d", resp.StatusCode)
	}

	c, hello := desktopSocket(t, ctx, wsStream+"ws?token="+url.QueryEscape(tok), nil)
	if hello["readOnly"] != false {
		t.Errorf("hello = %v", hello)
	}
	if err := c.Write(ctx, websocket.MessageText, []byte("k,65,1")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := c.Read(ctx); err != nil || string(data) != "got:k,65,1" {
		t.Errorf("input reply = %q, %v", data, err)
	}

	// What voxl saw: the agent's credential on every request, and nothing
	// of the caller's.
	var seen int
	for _, ev := range f.Events(t) {
		if ev.Kind != "http" {
			continue
		}
		seen++
		if ev.Status != 200 {
			t.Errorf("voxl answered %s %s with %d", ev.Method, ev.Path, ev.Status)
		}
		if ev.Header.Get("Authorization") != "Bearer "+password {
			t.Errorf("%s %s reached voxl without the agent's credential", ev.Method, ev.Path)
		}
		if ev.Header.Get("Cookie") != "" || ev.Header.Get(agentapi.HeaderDesktopAccess) != "" || ev.Header.Get("Origin") != "" {
			t.Errorf("%s %s reached voxl with the caller's headers: %v", ev.Method, ev.Path, ev.Header)
		}
		if strings.Contains(ev.Query, "token") || strings.Contains(ev.Query, "fst1") {
			t.Errorf("%s %s reached voxl with the caller's token: %q", ev.Method, ev.Path, ev.Query)
		}
		for k, v := range ev.Header {
			if strings.Contains(strings.Join(v, " "), "fst1.") {
				t.Errorf("%s %s reached voxl with a Farstar token in %s", ev.Method, ev.Path, k)
			}
		}
	}
	if seen != 4 {
		t.Errorf("voxl saw %d requests, want the page, its script, the recording and the socket", seen)
	}

	// The credential is in nothing a caller can read.
	for _, path := range []string{"", "client.js", "stats", "screenshot", "no/such", "../status"} {
		resp := fetch(t, "GET", stream+path, withBearer(tok))
		dump := resp.body
		for k, v := range resp.Header {
			dump += k + strings.Join(v, " ")
		}
		if strings.Contains(dump, password) {
			t.Errorf("GET %q exposes the voxl credential", path)
		}
		if resp.Header.Get("WWW-Authenticate") != "" {
			t.Errorf("GET %q passes on voxl's password prompt", path)
		}
	}
	st, err := e.client(token.ScopeDesktop).DesktopStatus(ctx)
	if raw, _ := json.Marshal(st); err != nil || strings.Contains(string(raw), password) || st.State != agentapi.DesktopRunning {
		t.Errorf("status = %s, %v", raw, err)
	}
}

func TestDesktopViewerLink(t *testing.T) {
	e, f := startDesktop(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := e.client().DesktopStreamURL()
	base := "/v1/sandboxes/" + sandbox + "/agent/v1/desktop/"
	viewTok := e.token(sandbox, time.Hour, token.ScopeDesktopView)

	// Links that must not work.
	for name, tok := range map[string]string{
		"garbage":       "fst1.e30.AAAA",
		"other sandbox": e.token("sbxother99", time.Hour, token.ScopeDesktop),
		"ports scope":   e.token(sandbox, time.Hour, token.ScopePorts),
		"expired":       e.token(sandbox, -time.Minute, token.ScopeDesktopView),
	} {
		resp := fetch(t, "GET", agentapi.DesktopViewerLink(e.relay.URL, sandbox, tok), nil)
		if resp.StatusCode != http.StatusUnauthorized || len(resp.Cookies()) != 0 {
			t.Errorf("%s link: status = %d, cookies = %v", name, resp.StatusCode, resp.Cookies())
		}
	}

	// The link sets a cookie for this sandbox's desktop only and redirects
	// to the clean URL. Without its trailing slash it gains one, so the
	// page's relative URLs stay below the stream.
	link := strings.Replace(agentapi.DesktopViewerLink(e.relay.URL, sandbox, viewTok), "/stream/?", "/stream?stats&", 1)
	resp := fetch(t, "GET", link, nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != base+"stream/?stats" {
		t.Fatalf("viewer link: status = %d, location = %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Path != base+"stream/" || cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].Value != viewTok {
		t.Fatalf("viewer link: cookies = %+v", cookies)
	}
	withCookie := func(r *http.Request) { r.AddCookie(cookies[0]) }
	if resp := fetch(t, "GET", e.relay.URL+base+"stream", nil); resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != base+"stream/" {
		t.Errorf("stream without a slash: status = %d, location = %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// The page, its assets by relative URL, and the screen.
	if resp := fetch(t, "GET", stream, withCookie); resp.StatusCode != 200 || !strings.Contains(resp.body, `<script src="client.js">`) {
		t.Fatalf("page with the cookie = %d %q", resp.StatusCode, resp.body)
	}
	for _, path := range []string{"client.js", "screenshot", "stats"} {
		if resp := fetch(t, "GET", stream+path, withCookie); resp.StatusCode != 200 {
			t.Errorf("viewer GET %s = %d %s", path, resp.StatusCode, resp.body)
		}
	}

	// A viewer watches. It cannot reach files or recordings, stop or start
	// the desktop, or use the cookie anywhere else.
	for _, tc := range []struct{ method, url string }{
		{"GET", stream + "files/list"},
		{"POST", stream + "record/start"},
		{"POST", e.relay.URL + base + "stop"},
		{"POST", e.relay.URL + base + "start"},
	} {
		if resp := fetch(t, tc.method, tc.url, withBearer(viewTok)); resp.StatusCode != http.StatusForbidden {
			t.Errorf("viewer %s %s = %d, want 403", tc.method, tc.url, resp.StatusCode)
		}
	}
	if resp := fetch(t, "POST", e.relay.URL+base+"stop", withCookie); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("stop with the stream cookie = %d, want 401", resp.StatusCode)
	}
	if resp := fetch(t, "GET", e.relay.URL+"/v1/sandboxes/"+sandbox+"/agent/v1/info", withCookie); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("another route with the desktop cookie = %d, want 401", resp.StatusCode)
	}
	if st, err := e.client(token.ScopeDesktopView).DesktopStatus(ctx); err != nil || st.State != agentapi.DesktopRunning {
		t.Errorf("viewer status = %+v, %v", st, err)
	}
	if _, err := e.client(token.ScopeDesktopView).DesktopStart(ctx, agentapi.DesktopStartRequest{}); statusCode(err) != http.StatusForbidden {
		t.Errorf("viewer start: %v, want 403", err)
	}

	// A page on another origin, such as a sandbox preview on a sibling
	// host, cannot ride on the cookie.
	relayHost := strings.TrimPrefix(e.relay.URL, "http://")
	cookieHeader := http.Header{"Cookie": {cookies[0].Name + "=" + cookies[0].Value}}
	wsURL := "ws" + strings.TrimPrefix(stream, "http") + "ws"
	foreign := cookieHeader.Clone()
	foreign.Set("Origin", "http://3000-"+sandbox+"."+previewDomain)
	if _, resp, err := desktoptest.Dial(ctx, t, wsURL, foreign); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("socket from another origin: err = %v, want 403", err)
	}
	own := cookieHeader.Clone()
	own.Set("Origin", "http://"+relayHost)

	// The socket: video arrives, input does not get through.
	before := len(f.Events(t))
	c, hello := desktopSocket(t, ctx, wsURL, own)
	if hello["readOnly"] != true || hello["files"] != nil {
		t.Errorf("viewer hello = %v", hello)
	}
	for _, input := range []string{"m,100,100", "b,1,1", "b,1,0", "k,65,1", "sp,0,40", "c,clipboard", "r", "sz,640,480", "mi,1"} {
		if err := c.Write(ctx, websocket.MessageText, []byte(input)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Write(ctx, websocket.MessageBinary, []byte("\x11image")); err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageText, []byte("a,3")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := c.Read(ctx); err != nil || string(data) != "got:a,3" {
		t.Errorf("first reply to the viewer = %q, %v; want only the ack to get through", data, err)
	}
	var received []string
	for _, ev := range f.Events(t)[before:] {
		if ev.Kind == "ws" {
			received = append(received, ev.Data)
		}
	}
	if len(received) != 1 || received[0] != "a,3" {
		t.Errorf("voxl received %q from the viewer, want only the ack", received)
	}

	// A caller cannot promote itself with the relay's own header.
	promoted := own.Clone()
	promoted.Set(agentapi.HeaderDesktopAccess, agentapi.DesktopAccessControl)
	c2, hello := desktopSocket(t, ctx, wsURL, promoted)
	if hello["readOnly"] != true {
		t.Errorf("hello with a forged access header = %v", hello)
	}
	_ = c2.Write(ctx, websocket.MessageText, []byte("k,66,1"))
	_ = c2.Write(ctx, websocket.MessageText, []byte("kf"))
	if _, data, err := c2.Read(ctx); err != nil || string(data) != "got:kf" {
		t.Errorf("reply with a forged access header = %q, %v", data, err)
	}
	if resp := fetch(t, "GET", stream+"files/list", func(r *http.Request) {
		withBearer(viewTok)(r)
		r.Header.Set(agentapi.HeaderDesktopAccess, agentapi.DesktopAccessControl)
	}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("files with a forged access header = %d, want 403", resp.StatusCode)
	}

	// A control link works the same way and does drive the desktop.
	ctlLink := agentapi.DesktopViewerLink(e.relay.URL, sandbox, e.token(sandbox, time.Hour, token.ScopeDesktop))
	resp = fetch(t, "GET", ctlLink, nil)
	if resp.StatusCode != http.StatusFound || len(resp.Cookies()) != 1 {
		t.Fatalf("control link: status = %d", resp.StatusCode)
	}
	ctl := http.Header{"Cookie": {resp.Cookies()[0].Name + "=" + resp.Cookies()[0].Value}, "Origin": {"http://" + relayHost}}
	c3, hello := desktopSocket(t, ctx, wsURL, ctl)
	if hello["readOnly"] != false {
		t.Errorf("control hello = %v", hello)
	}
	_ = c3.Write(ctx, websocket.MessageText, []byte("m,1,1"))
	if _, data, err := c3.Read(ctx); err != nil || string(data) != "got:m,1,1" {
		t.Errorf("control input reply = %q, %v", data, err)
	}
}

func TestDesktopNotAvailable(t *testing.T) {
	f := desktoptest.Install(t)
	f.Setenv(t)
	t.Setenv("FARSTAR_VOXL_PATH", "/no/such/voxl")
	e := start(t)
	c := e.client(token.ScopeDesktop)
	ctx := context.Background()

	resp := fetch(t, "GET", c.DesktopStreamURL(), withBearer(c.Token))
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(resp.body, "start it") {
		t.Errorf("stream of a stopped desktop = %d %s, want 503", resp.StatusCode, resp.body)
	}
	_, err := c.DesktopStart(ctx, agentapi.DesktopStartRequest{})
	if statusCode(err) != http.StatusNotImplemented || !strings.Contains(err.Error(), "voxl was not found") {
		t.Errorf("start without voxl: %v, want 501 naming voxl", err)
	}
	if st, err := c.DesktopStatus(ctx); err != nil || st.State != agentapi.DesktopStopped || !strings.Contains(st.Error, "voxl") {
		t.Errorf("status = %+v, %v", st, err)
	}
	if _, err := c.DesktopStart(ctx, agentapi.DesktopStartRequest{Width: 1}); statusCode(err) != http.StatusBadRequest {
		t.Errorf("start with a bad size: %v, want 400", err)
	}
}

func TestDesktopAcrossReplicas(t *testing.T) {
	f := desktoptest.Install(t)
	f.Setenv(t)
	pub, priv, _ := ed25519.GenerateKey(nil)
	sign := func(scopes ...string) string {
		tok, _ := token.Sign(priv, token.Claims{Sandbox: sandbox, Scopes: scopes, Expires: time.Now().Add(time.Hour).Unix()})
		return tok
	}
	// Replica A holds the agent's tunnels; the browser reaches replica B.
	a := httptest.NewServer(relay.New(relay.Config{PublicKey: pub, PeerKey: peerKey}))
	defer a.Close()
	b := httptest.NewServer(relay.New(relay.Config{PublicKey: pub, PeerKey: peerKey, Peers: func(context.Context) []string { return []string{a.URL} }}))
	defer b.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	agentCtx, stopAgent := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(agentCtx, agent.Config{RelayURL: a.URL, Token: sign(token.ScopeAgent)})
	}()
	viaB := &agentapi.Client{RelayURL: b.URL, Sandbox: sandbox, Token: sign(token.ScopeDesktop)}
	defer func() {
		_, _ = viaB.DesktopStop(context.Background())
		stopAgent()
		<-done
	}()
	desktoptest.WaitFor(t, "replica B to see the agent through replica A", func() bool {
		st, err := viaB.Status(ctx)
		return err == nil && len(st.Classes) == 2
	})

	if st, err := viaB.DesktopStart(ctx, agentapi.DesktopStartRequest{}); err != nil || st.State != agentapi.DesktopRunning {
		t.Fatalf("start via B: %+v, %v", st, err)
	}
	password := f.Starts(t, "voxl")[0].Password

	// The viewer link, the page and the socket all go through B.
	viewTok := sign(token.ScopeDesktopView)
	resp := fetch(t, "GET", agentapi.DesktopViewerLink(b.URL, sandbox, viewTok), nil)
	if resp.StatusCode != http.StatusFound || len(resp.Cookies()) != 1 {
		t.Fatalf("viewer link via B: status = %d", resp.StatusCode)
	}
	cookie := resp.Cookies()[0]
	resp = fetch(t, "GET", b.URL+resp.Header.Get("Location"), func(r *http.Request) { r.AddCookie(cookie) })
	if resp.StatusCode != 200 || !strings.Contains(resp.body, "client.js") {
		t.Fatalf("page via B = %d %q", resp.StatusCode, resp.body)
	}
	header := http.Header{"Cookie": {cookie.Name + "=" + cookie.Value}, "Origin": {b.URL}}
	wsURL := "ws" + strings.TrimPrefix(viaB.DesktopStreamURL(), "http") + "ws"
	c, hello := desktopSocket(t, ctx, wsURL, header)
	if hello["readOnly"] != true {
		t.Errorf("viewer hello via B = %v", hello)
	}
	_ = c.Write(ctx, websocket.MessageText, []byte("k,65,1"))
	_ = c.Write(ctx, websocket.MessageText, []byte("a,1"))
	if _, data, err := c.Read(ctx); err != nil || string(data) != "got:a,1" {
		t.Errorf("viewer reply via B = %q, %v", data, err)
	}
	foreign := header.Clone()
	foreign.Set("Origin", "http://evil.example")
	if _, resp, err := desktoptest.Dial(ctx, t, wsURL, foreign); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("socket via B from another origin: err = %v, want 403", err)
	}

	// With the desktop scope the same route drives the desktop.
	c2, hello := desktopSocket(t, ctx, wsURL+"?token="+url.QueryEscape(viaB.Token), nil)
	if hello["readOnly"] != false {
		t.Errorf("control hello via B = %v", hello)
	}
	_ = c2.Write(ctx, websocket.MessageText, []byte("k,65,1"))
	if _, data, err := c2.Read(ctx); err != nil || string(data) != "got:k,65,1" {
		t.Errorf("control reply via B = %q, %v", data, err)
	}
	if resp := fetch(t, "GET", viaB.DesktopStreamURL()+"screenshot", withBearer(sign(token.ScopeExec))); resp.StatusCode != http.StatusForbidden {
		t.Errorf("screenshot via B without the desktop scope = %d, want 403", resp.StatusCode)
	}
	for _, ev := range f.Events(t) {
		if ev.Kind == "http" && (ev.Header.Get("Authorization") != "Bearer "+password || ev.Header.Get("Cookie") != "" || strings.Contains(ev.Query, "token")) {
			t.Errorf("via B, %s %s reached voxl with query %q and headers %v", ev.Method, ev.Path, ev.Query, ev.Header)
		}
	}
}
