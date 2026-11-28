package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/token"
	"farstar.sh/farstar/internal/tunnel"
)

// --- startup token --------------------------------------------------------

func TestStartupTokenFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.token")
	if err := os.WriteFile(path, []byte("tok-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(TokenFileEnv, path)
	t.Setenv(TokenEnv, "tok-from-env")
	tok, err := StartupToken(nil)
	if err != nil || tok != "tok-from-file" {
		t.Fatalf("StartupToken(nil) = %q, %v", tok, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the token file was not deleted: %v", err)
	}
	for _, k := range []string{TokenFileEnv, TokenEnv} {
		if _, ok := os.LookupEnv(k); ok {
			t.Errorf("%s is still in the environment", k)
		}
	}
}

func TestStartupTokenFallsBackToEnv(t *testing.T) {
	t.Setenv(TokenFileEnv, "")
	t.Setenv(TokenEnv, "legacy")
	if tok, err := StartupToken(nil); err != nil || tok != "legacy" {
		t.Fatalf("StartupToken(nil) = %q, %v", tok, err)
	}
}

func TestStartupTokenRefusesBadFiles(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, empty, filepath.Join(dir, "missing")} {
		t.Setenv(TokenFileEnv, p)
		t.Setenv(TokenEnv, "legacy")
		if tok, err := StartupToken(nil); err == nil {
			t.Errorf("StartupToken(%s) = %q, want an error", filepath.Base(p), tok)
		}
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was not deleted", filepath.Base(p))
		}
	}
	if b, _ := os.ReadFile(target); string(b) != "secret" {
		t.Error("the symlink's target was touched")
	}
}

// --- files ------------------------------------------------------------------

func filesServer(t *testing.T, maxUpload int64) *httptest.Server {
	t.Helper()
	sup, err := newSupervisor("", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	h, closeH := newHandler("test", nil, newActivity(""), sup, maxUpload)
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); closeH(); sup.shutdown() })
	return srv
}

func put(t *testing.T, srv *httptest.Server, path string, body io.Reader, size int64) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/v1/files?path="+url.QueryEscape(path), body)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = size
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestUploadCap(t *testing.T) {
	srv := filesServer(t, 10)
	dir := t.TempDir()
	if code := put(t, srv, filepath.Join(dir, "ok"), strings.NewReader("0123456789"), 10); code != http.StatusNoContent {
		t.Errorf("upload at the cap = %d", code)
	}
	if code := put(t, srv, filepath.Join(dir, "big"), strings.NewReader("0123456789x"), 11); code != http.StatusRequestEntityTooLarge {
		t.Errorf("upload over the cap with a length = %d, want 413", code)
	}
	// Without a length the cap is found while copying.
	if code := put(t, srv, filepath.Join(dir, "chunked"), io.MultiReader(strings.NewReader("0123456789"), strings.NewReader("x")), -1); code != http.StatusRequestEntityTooLarge {
		t.Errorf("chunked upload over the cap = %d, want 413", code)
	}
	for _, name := range []string{"big", "chunked"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s was written", name)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
	if DefaultMaxUpload != 2<<30 {
		t.Errorf("DefaultMaxUpload = %d", DefaultMaxUpload)
	}
}

func TestDeleteRefusesSystemDirs(t *testing.T) {
	srv := filesServer(t, 0)
	for _, p := range []string{"/", "/etc", "/usr/", "/bin/../bin", "/tmp"} {
		req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/files?path="+url.QueryEscape(p), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("DELETE %s = %d, want 400", p, resp.StatusCode)
		}
	}
	victim := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(victim, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/files?path="+url.QueryEscape(victim), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE an ordinary file: %v %v", resp, err)
	}
}

func get(t *testing.T, srv *httptest.Server, path string) (*http.Response, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/files?path="+url.QueryEscape(path), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp, string(b)
}

func TestGetFileSpecialFiles(t *testing.T) {
	srv := filesServer(t, 0)
	dir := t.TempDir()

	// A FIFO without a writer is refused at once instead of hanging.
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if resp, _ := get(t, srv, fifo); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("GET a FIFO = %d, want 400", resp.StatusCode)
	}

	// An empty file is streamed, without a length.
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if resp, body := get(t, srv, empty); resp.StatusCode != 200 || body != "" {
		t.Errorf("GET an empty file = %d %q", resp.StatusCode, body)
	}

	// A generated file reports a size of 0 but has content.
	if _, err := os.Stat("/proc/self/status"); err == nil {
		resp, body := get(t, srv, "/proc/self/status")
		if resp.StatusCode != 200 || !strings.Contains(body, "Pid:") {
			t.Errorf("GET /proc/self/status = %d %q", resp.StatusCode, body)
		}
	}
	for _, p := range []string{"/proc/x", "/sys/kernel/x"} {
		if sizeIsReliable(p, 4096) {
			t.Errorf("sizeIsReliable(%s) = true", p)
		}
	}
	if !sizeIsReliable(empty, 1) || sizeIsReliable(empty, 0) {
		t.Error("sizeIsReliable is wrong for an ordinary file")
	}
}

// --- exec and pty -----------------------------------------------------------

func TestExecTimeoutClamp(t *testing.T) {
	for _, tc := range []struct {
		in   int
		want time.Duration
	}{
		{0, 0}, {-5, 0}, {30, 30 * time.Second}, {1 << 62, maxExecTimeout},
	} {
		if got := execTimeout(tc.in); got != tc.want {
			t.Errorf("execTimeout(%d) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// failingWriter is a ResponseWriter whose body writes fail, as when the
// caller has gone.
type failingWriter struct{ h http.Header }

func (w *failingWriter) Header() http.Header         { return w.h }
func (w *failingWriter) Write([]byte) (int, error)   { return 0, errors.New("broken pipe") }
func (w *failingWriter) WriteHeader(int)             {}
func (w *failingWriter) Flush()                      {}
func (w *failingWriter) FlushError() error           { return nil }
func (w *failingWriter) Unwrap() http.ResponseWriter { return nil }

func TestExecStopsWhenOutputCannotBeDelivered(t *testing.T) {
	h := &handler{}
	body := `{"cmd":["sh","-c","while :; do echo spam; done"]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/exec", strings.NewReader(body))
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.exec(&failingWriter{h: http.Header{}}, req)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the command kept running after its output could not be written")
	}
}

func TestEmitterReportsWriteErrors(t *testing.T) {
	var failed atomic.Int32
	w := &failingWriter{h: http.Header{}}
	em := &emitter{enc: json.NewEncoder(w), rc: http.NewResponseController(w), fail: func() { failed.Add(1) }}
	if _, err := (eventWriter{em, agentapi.EventStdout}).Write([]byte("x")); err == nil {
		t.Error("a failed write was reported as written")
	}
	_ = em.emit(agentapi.ExecEvent{Type: agentapi.EventStdout})
	if failed.Load() != 1 {
		t.Errorf("fail called %d times, want once", failed.Load())
	}
}

func TestPTYKeepsCallerTERM(t *testing.T) {
	env := mergeEnv(map[string]string{"TERM": "screen"}, "TERM=xterm-256color")
	if last := lastValue(env, "TERM"); last != "screen" {
		t.Errorf("TERM = %q, want the caller's", last)
	}
	env = mergeEnv(nil, "TERM=xterm-256color")
	if last := lastValue(env, "TERM"); last != "xterm-256color" {
		t.Errorf("default TERM = %q", last)
	}
}

func lastValue(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

// --- token replacement ------------------------------------------------------

// fakeRelay answers the agent's re-authentication streams on the relay side
// of a tunnel.
type fakeRelay struct {
	status atomic.Int32
	seen   chan string
}

func newTunnelPair(t *testing.T, relay *fakeRelay) *yamux.Session {
	t.Helper()
	a, b := net.Pipe()
	agentSide, err := tunnel.Client(a)
	if err != nil {
		t.Fatal(err)
	}
	relaySide, err := tunnel.Server(b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { agentSide.Close(); relaySide.Close() })
	go func() {
		for {
			st, err := relaySide.Accept()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				req, err := http.ReadRequest(bufio.NewReader(st))
				if err != nil {
					return
				}
				select {
				case relay.seen <- strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "):
				default:
				}
				resp := &http.Response{StatusCode: int(relay.status.Load()), ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}}
				_ = resp.Write(st)
			}()
		}
	}()
	return agentSide
}

func agentToken(t *testing.T, key ed25519.PrivateKey, exp time.Time) string {
	t.Helper()
	tok, err := token.Sign(key, token.Claims{Sandbox: "sb1", Tenant: "t", Scopes: []string{token.ScopeAgent}, Expires: exp.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestReplaceRequiresARelayToConfirm(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	old := agentToken(t, key, time.Now().Add(time.Hour))
	next := agentToken(t, key, time.Now().Add(2*time.Hour))
	relay := &fakeRelay{seen: make(chan string, 8)}
	st := newState(old, slog.New(slog.NewTextHandler(io.Discard, nil)))
	st.addTunnel(ClassControl, newTunnelPair(t, relay), old)

	// No relay gives a clear answer: the token is not adopted.
	relay.status.Store(http.StatusNotFound)
	if _, err := st.replace(next); !errors.Is(err, errTokenUnverified) {
		t.Fatalf("replace with no confirmation = %v, want errTokenUnverified", err)
	}
	if st.currentToken() != old {
		t.Fatal("an unconfirmed token was adopted")
	}
	// Refused: not adopted either.
	relay.status.Store(http.StatusUnauthorized)
	if _, err := st.replace(next); !errors.Is(err, errTokenRejected) || st.currentToken() != old {
		t.Fatalf("replace refused = %v", err)
	}
	// Accepted.
	relay.status.Store(http.StatusNoContent)
	res, err := st.replace(next)
	if err != nil || res.Tunnels != 1 || st.currentToken() != next {
		t.Fatalf("replace accepted = %+v, %v", res, err)
	}
}

func TestTunnelDialedWithOldTokenCatchesUp(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	old := agentToken(t, key, time.Now().Add(time.Hour))
	next := agentToken(t, key, time.Now().Add(2*time.Hour))
	relay := &fakeRelay{seen: make(chan string, 8)}
	relay.status.Store(http.StatusNoContent)
	st := newState(old, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// The token was replaced while this tunnel was being dialed with the
	// old one.
	st.mu.Lock()
	st.token = next
	st.mu.Unlock()
	st.addTunnel(ClassData, newTunnelPair(t, relay), old)
	select {
	case got := <-relay.seen:
		if got != next {
			t.Errorf("re-authenticated with %q, want the current token", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the tunnel dialed with the old token was not re-authenticated")
	}
	st.catchUp.Wait()

	// A tunnel dialed with the current token is left alone.
	st.addTunnel(ClassControl, newTunnelPair(t, relay), next)
	st.catchUp.Wait()
	select {
	case got := <-relay.seen:
		t.Errorf("an up-to-date tunnel was re-authenticated with %q", got)
	default:
	}
}

// --- desktop viewer -----------------------------------------------------------

func TestViewerCommandArguments(t *testing.T) {
	for msg, want := range map[string]bool{
		"a,7": true, "kf": true, "po,123.5": true, "v,1": true, "au,0": true,
		"a,1,2,3,4":                      true,
		"a,1,2,3,4,5":                    false,
		"a,x":                            false,
		"v,1;rm":                         false,
		"a,":                             false,
		"kf,":                            false,
		"m,1,2":                          false,
		"po," + strings.Repeat("1", 200): false,
	} {
		if got := viewerCommand([]byte(msg)); got != want {
			t.Errorf("viewerCommand(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestHeaderHasToken(t *testing.T) {
	h := http.Header{"Upgrade": {"h2c", "WebSocket"}, "Connection": {"keep-alive, Upgrade"}}
	if !headerHasToken(h, "Upgrade", "websocket") || !headerHasToken(h, "Connection", "upgrade") {
		t.Error("tokens in later values or lists were missed")
	}
	if headerHasToken(h, "Upgrade", "web") {
		t.Error("a partial token matched")
	}
}

// TestViewerSocketWithSeveralUpgradeHeaders opens the stream socket as a
// viewer with "Upgrade: websocket" in a second header line. It must still be
// the filtered viewer socket, never voxl's own.
func TestViewerSocketWithSeveralUpgradeHeaders(t *testing.T) {
	srv, _ := desktopServer(t, nil)
	if code, body := call(t, "POST", srv.URL+"/v1/desktop/start", agentapi.DesktopAccessControl, "{}", nil); code != 200 {
		t.Fatalf("start = %d %s", code, body)
	}
	// Any other viewer request that asks to switch protocols is refused.
	if code, _ := call(t, "GET", srv.URL+"/v1/desktop/stream/", agentapi.DesktopAccessView, "", http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}}); code != http.StatusForbidden {
		t.Errorf("viewer upgrade on / = %d, want 403", code)
	}

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	req := "GET /v1/desktop/stream/ws HTTP/1.1\r\nHost: x\r\n" +
		"Upgrade: h2c\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n" +
		agentapi.HeaderDesktopAccess + ": " + agentapi.DesktopAccessView + "\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d", resp.StatusCode)
	}
	hello := readTextFrame(t, br)
	if !bytes.Contains(hello, []byte(`"readOnly":true`)) {
		t.Errorf("the viewer reached voxl's own socket: hello %s", hello)
	}
}

// readTextFrame reads one unmasked server frame.
func readTextFrame(t *testing.T, r *bufio.Reader) []byte {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatal(err)
	}
	n := uint64(hdr[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			t.Fatal(err)
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			t.Fatal(err)
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	if n > 1<<20 {
		t.Fatalf("frame of %d bytes", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		t.Fatal(err)
	}
	return b
}
