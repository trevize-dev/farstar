package relay_test

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"farstar.sh/farstar/internal/agent"
	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

// fakePorts is a PublicPortResolver over a map.
type fakePorts struct {
	mu    sync.Mutex
	ports map[string]relay.PublicPort
	err   error
	calls int
}

func (f *fakePorts) ResolvePublicPort(_ context.Context, label string) (relay.PublicPort, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return relay.PublicPort{}, f.err
	}
	p, ok := f.ports[label]
	if !ok {
		return relay.PublicPort{}, relay.ErrNoPublicPort
	}
	return p, nil
}

func (f *fakePorts) set(label string, p *relay.PublicPort) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p == nil {
		delete(f.ports, label)
	} else {
		f.ports[label] = *p
	}
}

const (
	labelA = "ppaaaaaaaaaaaaaaaaaaaaaaaaaa"
	labelB = "ppbbbbbbbbbbbbbbbbbbbbbbbbbb"
	labelC = "ppcccccccccccccccccccccccccc"
)

type publicEnv struct {
	relay *relay.Relay
	srv   *httptest.Server
	ports *fakePorts
	priv  ed25519.PrivateKey
}

// startPublic runs a relay with public ports and a connected agent.
func startPublic(t *testing.T, ttl time.Duration) *publicEnv {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(nil)
	fp := &fakePorts{ports: map[string]relay.PublicPort{}}
	rl := relay.New(relay.Config{PublicKey: pub, PreviewDomain: previewDomain, PublicPorts: fp, PublicPortTTL: ttl})
	srv := httptest.NewServer(rl)
	t.Cleanup(srv.Close)
	e := &publicEnv{relay: rl, srv: srv, ports: fp, priv: priv}
	runAgent(t, srv.URL, priv)
	return e
}

func signFor(priv ed25519.PrivateKey, sbx string, scopes ...string) string {
	tok, _ := token.Sign(priv, token.Claims{Sandbox: sbx, Scopes: scopes, Expires: time.Now().Add(time.Hour).Unix()})
	return tok
}

func runAgent(t *testing.T, relayURL string, priv ed25519.PrivateKey) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(ctx, agent.Config{RelayURL: relayURL, Token: signFor(priv, sandbox, token.ScopeAgent), Version: "test"})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodGet, relayURL+"/v1/sandboxes/"+sandbox+"/status", nil)
		req.Header.Set("Authorization", "Bearer "+signFor(priv, sandbox, token.ScopeExec))
		if resp, err := http.DefaultClient.Do(req); err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(body), `"data"`) && strings.Contains(string(body), `"control"`) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("agent did not connect")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func portOf(srv *httptest.Server) int { return srv.Listener.Addr().(*net.TCPAddr).Port }

// publicGet sends a request to a public hostname through the relay.
func publicGet(t *testing.T, relayURL, label string, mutate func(*http.Request)) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, relayURL+"/", nil)
	req.Host = label + "." + previewDomain
	if mutate != nil {
		mutate(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func TestPublicPortPassesEverythingThrough(t *testing.T) {
	e := startPublic(t, 0)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		http.SetCookie(w, &http.Cookie{Name: "app_session", Value: "s1"})
		w.Header().Set("WWW-Authenticate", "Bearer realm=app")
		fmt.Fprintf(w, "method=%s host=%s path=%s q=%s auth=%q cookie=%q x=%s xfh=%s body=%s",
			r.Method, r.Host, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Cookie"),
			r.Header.Get("X-Custom"), r.Header.Get("X-Forwarded-Host"), body)
	}))
	defer app.Close()
	e.ports.set(labelA, &relay.PublicPort{Sandbox: sandbox, Port: portOf(app)})
	host := labelA + "." + previewDomain

	// A Farstar token is not special on a public host: it is the
	// application's business, and so are its cookies. Only the relay's
	// own cookies never reach it.
	farstarTok := signFor(e.priv, sandbox, token.ScopePorts)
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/api/x?a=1&farstar_token=keep", strings.NewReader("payload"))
	req.Host = host
	req.Header.Set("Authorization", "Bearer "+farstarTok)
	req.Header.Set("Cookie", "farstar_preview=abc; app=1")
	req.Header.Set("X-Custom", "kept")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want := fmt.Sprintf(`method=POST host=%s path=/api/x q=a=1&farstar_token=keep auth="Bearer %s" cookie="app=1" x=kept xfh=%s body=payload`, host, farstarTok, host)
	if resp.StatusCode != 200 || string(body) != want {
		t.Errorf("status %d\n got %s\nwant %s", resp.StatusCode, body, want)
	}
	if got := resp.Header.Values("Set-Cookie"); len(got) != 1 || !strings.HasPrefix(got[0], "app_session=s1") {
		t.Errorf("Set-Cookie = %q, want only the application's", got)
	}
	if resp.Header.Get("WWW-Authenticate") != "Bearer realm=app" {
		t.Errorf("WWW-Authenticate = %q", resp.Header.Get("WWW-Authenticate"))
	}

	// An application's own 401 is passed back as it is.
	app401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "app says no", http.StatusUnauthorized)
	}))
	defer app401.Close()
	e.ports.set(labelB, &relay.PublicPort{Sandbox: sandbox, Port: portOf(app401)})
	if resp, body := publicGet(t, e.srv.URL, labelB, nil); resp.StatusCode != 401 || !strings.Contains(body, "app says no") {
		t.Errorf("app 401: %d %q", resp.StatusCode, body)
	}
}

func TestPublicPortWebSocket(t *testing.T) {
	e := startPublic(t, 0)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer app-token" || r.URL.Query().Get("ticket") != "t1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, msg, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, append([]byte("echo:"), msg...)); err != nil {
				return
			}
		}
	}))
	defer app.Close()
	e.ports.set(labelA, &relay.PublicPort{Sandbox: sandbox, Port: portOf(app)})

	dial := func() (*websocket.Conn, *http.Response, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+"/ws?ticket=t1", &websocket.DialOptions{
			Host:       labelA + "." + previewDomain,
			HTTPHeader: http.Header{"Authorization": {"Bearer app-token"}},
		})
	}
	c, _, err := dial()
	if err != nil {
		t.Fatalf("WebSocket through the public port: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := c.Read(ctx); err != nil || string(msg) != "echo:hi" {
		t.Fatalf("read = %q, %v", msg, err)
	}

	// Revoking the label closes the open socket, and new ones are refused.
	e.ports.set(labelA, nil)
	e.relay.ForgetPublicPort(labelA)
	rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer rcancel()
	if _, _, err := c.Read(rctx); err == nil || rctx.Err() != nil {
		t.Errorf("the socket stayed open after revocation: %v", err)
	}
	if _, resp, err := dial(); err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("dial after revocation: %v (%v)", err, resp)
	}
}

func TestPublicPortRefusals(t *testing.T) {
	e := startPublic(t, 0)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "app") }))
	defer app.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "other port") }))
	defer other.Close()
	e.ports.set(labelA, &relay.PublicPort{Sandbox: sandbox, Port: portOf(app)})
	// A label of a sandbox whose agent is not connected here.
	e.ports.set(labelC, &relay.PublicPort{Sandbox: "sbxelsewhere1", Port: portOf(other)})

	if resp, body := publicGet(t, e.srv.URL, labelA, nil); resp.StatusCode != 200 || body != "app" {
		t.Fatalf("published port: %d %q", resp.StatusCode, body)
	}
	for _, tc := range []struct {
		label string
		want  int
	}{
		{labelB, http.StatusNotFound},           // unknown
		{"ppshort", http.StatusNotFound},        // malformed
		{"PPAAAAAAAAAAAAAAAAAAAAAAAAAA", 200},   // hostnames are case-insensitive
		{labelC, http.StatusServiceUnavailable}, // another sandbox: never this one's ports
	} {
		resp, body := publicGet(t, e.srv.URL, tc.label, nil)
		if resp.StatusCode != tc.want {
			t.Errorf("%s: status %d (%q), want %d", tc.label, resp.StatusCode, body, tc.want)
		}
		if resp.StatusCode != 200 && (strings.Contains(body, "app") || strings.Contains(body, "other port")) {
			t.Errorf("%s reached an application: %q", tc.label, body)
		}
		if len(resp.Cookies()) != 0 {
			t.Errorf("%s: the relay set cookies on a public host: %v", tc.label, resp.Cookies())
		}
	}
	// Nothing in the request selects another port.
	resp, body := publicGet(t, e.srv.URL, labelA, func(r *http.Request) {
		r.URL.RawQuery = fmt.Sprintf("port=%d", portOf(other))
		r.Header.Set("X-Forwarded-Port", fmt.Sprint(portOf(other)))
	})
	if resp.StatusCode != 200 || body != "app" {
		t.Errorf("port selection through the request: %d %q", resp.StatusCode, body)
	}

	// Revoked: gone at once when the relay is told.
	e.ports.set(labelA, nil)
	e.relay.ForgetPublicPort(labelA)
	if resp, _ := publicGet(t, e.srv.URL, labelA, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("revoked label: %d, want 404", resp.StatusCode)
	}

	// A resolver that cannot answer: 503, not cached as missing.
	e.ports.set(labelA, &relay.PublicPort{Sandbox: sandbox, Port: portOf(app)})
	e.relay.ForgetPublicPort("")
	e.ports.mu.Lock()
	e.ports.err = errors.New("database down")
	e.ports.mu.Unlock()
	if resp, _ := publicGet(t, e.srv.URL, labelA, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("resolver error: %d, want 503", resp.StatusCode)
	}
	e.ports.mu.Lock()
	e.ports.err = nil
	e.ports.mu.Unlock()
	if resp, _ := publicGet(t, e.srv.URL, labelA, nil); resp.StatusCode != 200 {
		t.Errorf("after the resolver recovered: %d", resp.StatusCode)
	}

	// Token-protected previews are unchanged beside public ports.
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/", nil)
	req.Host = fmt.Sprintf("%d-%s.%s", portOf(app), sandbox, previewDomain)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Errorf("preview without a token: %d, want 401", r2.StatusCode)
	}
	req.Header.Set("Authorization", "Bearer "+signFor(e.priv, sandbox, token.ScopePorts))
	if r3, err := http.DefaultClient.Do(req); err != nil || r3.StatusCode != 200 {
		t.Errorf("preview with a token: %v %v", r3, err)
	} else {
		r3.Body.Close()
	}
}

func TestPublicPortRevocationWithoutNotice(t *testing.T) {
	// A replica that is not told learns of a revocation within the TTL,
	// and closes connections still open through the label.
	ttl := 200 * time.Millisecond
	e := startPublic(t, ttl)
	release := make(chan struct{})
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		fmt.Fprint(w, "ok")
	}))
	defer app.Close()
	defer close(release)
	e.ports.set(labelA, &relay.PublicPort{Sandbox: sandbox, Port: portOf(app)})

	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/stream", nil)
	req.Host = labelA + "." + previewDomain
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v %v", resp, err)
	}
	ended := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		close(ended)
	}()

	e.ports.set(labelA, nil) // revoked in the database only
	time.Sleep(ttl + 100*time.Millisecond)
	if resp, _ := publicGet(t, e.srv.URL, labelA, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("after the TTL: %d, want 404", resp.StatusCode)
	}
	select {
	case <-ended:
	case <-time.After(5 * ttl):
		t.Error("the open response survived the revocation")
	}
}

func TestPublicPortAcrossReplicas(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	fp := &fakePorts{ports: map[string]relay.PublicPort{}}
	a := httptest.NewServer(relay.New(relay.Config{PublicKey: pub, PreviewDomain: previewDomain, PublicPorts: fp, PeerKey: peerKey}))
	defer a.Close()
	b := httptest.NewServer(relay.New(relay.Config{
		PublicKey: pub, PreviewDomain: previewDomain, PublicPorts: fp, PeerKey: peerKey,
		Peers: func(context.Context) []string { return []string{"http://127.0.0.1:1", a.URL} },
	}))
	defer b.Close()
	runAgent(t, a.URL, priv)

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s", r.Host, r.Header.Get("Authorization"))
	}))
	defer app.Close()
	fp.set(labelA, &relay.PublicPort{Sandbox: sandbox, Port: portOf(app)})
	resp, body := publicGet(t, b.URL, labelA, func(r *http.Request) { r.Header.Set("Authorization", "Bearer app") })
	if want := labelA + "." + previewDomain + " Bearer app"; resp.StatusCode != 200 || body != want {
		t.Errorf("via replica B: %d %q, want %q", resp.StatusCode, body, want)
	}
	// Replicas ask each other with a signed probe; an unsigned one gets
	// nothing.
	r2, err := http.Get(a.URL + "/v1/relay-peers/sandboxes/" + sandbox)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusForbidden {
		t.Errorf("unsigned peer probe: %d, want 403", r2.StatusCode)
	}
}
