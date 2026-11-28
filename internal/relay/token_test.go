package relay_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"farstar.sh/farstar/internal/agent"
	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

// tokenEnv is a relay with a connected agent whose token is about to expire.
type tokenEnv struct {
	t     *testing.T
	priv  ed25519.PrivateKey
	srv   *httptest.Server
	conns *trackingListener
	logs  *lockedBuffer

	mu sync.Mutex
	// connects holds the bearer token of every /agent/connect request.
	connects []string
}

// trackingListener remembers every accepted connection so a test can drop
// them all, including hijacked WebSocket connections, which
// httptest.Server.CloseClientConnections does not reach.
type trackingListener struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
	}
	return c, err
}

// dropAll closes every connection accepted so far, as a relay restart would.
func (l *trackingListener) dropAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (e *tokenEnv) sign(ttl time.Duration, key ed25519.PrivateKey, sbx string, scopes ...string) string {
	e.t.Helper()
	tok, err := token.Sign(key, token.Claims{Sandbox: sbx, Scopes: scopes, Expires: time.Now().Add(ttl).Unix()})
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *tokenEnv) client(tok string) *agentapi.Client {
	return &agentapi.Client{RelayURL: e.srv.URL, Sandbox: sandbox, Token: tok}
}

func (e *tokenEnv) connectTokens() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.connects...)
}

func (e *tokenEnv) waitConnected() {
	e.t.Helper()
	c := e.client(e.sign(time.Hour, e.priv, sandbox, token.ScopeExec))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := c.Status(context.Background()); err == nil && len(st.Classes) == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatal("the agent is not connected on both tunnels")
}

// waitReconnected waits until both tunnels were dialed again after before
// connects, and are up.
func (e *tokenEnv) waitReconnected(before int) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for len(e.connectTokens()) < before+2 {
		if time.Now().After(deadline) {
			e.t.Fatal("the agent did not reconnect")
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.waitConnected()
}

// startExpiring runs a relay and an agent whose token lives for agentTTL.
func startExpiring(t *testing.T, agentTTL time.Duration) (*tokenEnv, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &tokenEnv{t: t, priv: priv, logs: &lockedBuffer{}}
	rl := relay.New(relay.Config{PublicKey: pub, Logger: slog.New(slog.NewTextHandler(e.logs, nil))})
	e.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/connect" {
			e.mu.Lock()
			e.connects = append(e.connects, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			e.mu.Unlock()
		}
		rl.ServeHTTP(w, r)
	}))
	e.conns = &trackingListener{Listener: e.srv.Listener}
	e.srv.Listener = e.conns
	e.srv.Start()
	t.Cleanup(e.srv.Close)

	first := e.sign(agentTTL, priv, sandbox, token.ScopeAgent)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(ctx, agent.Config{RelayURL: e.srv.URL, Token: first, Logger: slog.New(slog.NewTextHandler(e.logs, nil))})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	e.waitConnected()
	return e, first
}

// A tunnel whose agent was handed a new token outlives the token it was
// opened with: nothing reconnects and a command in flight keeps running.
func TestTunnelSurvivesTokenExpiry(t *testing.T) {
	e, first := startExpiring(t, 3*time.Second)
	ctx := context.Background()
	began := time.Now()

	// A command that is still running when the first token expires.
	type execResult struct {
		res agentapi.ExecResult
		err error
	}
	running := make(chan execResult, 1)
	go func() {
		res, err := e.client(e.sign(time.Hour, e.priv, sandbox, token.ScopeExec)).Exec(ctx, agentapi.ExecRequest{
			Cmd: []string{"sh", "-c", "sleep 5; echo survived"},
		})
		running <- execResult{res, err}
	}()

	next := e.sign(time.Hour, e.priv, sandbox, token.ScopeAgent)
	res, err := e.client(next).ReplaceToken(ctx, next)
	if err != nil {
		t.Fatalf("replace token: %v", err)
	}
	if res.Tunnels != 2 || time.Until(res.ExpiresAt) < 59*time.Minute {
		t.Fatalf("replace = %+v, want both tunnels re-authenticated for an hour", res)
	}

	r := <-running
	if r.err != nil || string(r.res.Stdout) != "survived\n" {
		t.Fatalf("the command running across the expiry: %q, %v", r.res.Stdout, r.err)
	}
	if elapsed := time.Since(began); elapsed < 4*time.Second {
		t.Fatalf("the command finished after %s, before the first token expired", elapsed)
	}
	// Past the first token's expiry: still the same two connections.
	if got := e.connectTokens(); len(got) != 2 || got[0] != first || got[1] != first {
		t.Fatalf("the agent reconnected: %d connects", len(got))
	}
	if logs := e.logs.String(); strings.Contains(logs, "agent disconnected") || strings.Contains(logs, "relay connection lost") {
		t.Fatalf("a tunnel was dropped:\n%s", logs)
	}
	out, err := e.client(e.sign(time.Hour, e.priv, sandbox, token.ScopeExec)).Exec(ctx, agentapi.ExecRequest{Cmd: []string{"echo", "still here"}})
	if err != nil || string(out.Stdout) != "still here\n" {
		t.Fatalf("exec after the first token expired: %q, %v", out.Stdout, err)
	}
}

// Without a new token the relay still closes the tunnel at expiry.
func TestTunnelClosesAtTokenExpiry(t *testing.T) {
	e, _ := startExpiring(t, 2*time.Second)
	c := e.client(e.sign(time.Hour, e.priv, sandbox, token.ScopeExec))
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := c.Status(context.Background())
		if err == nil && !st.Connected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the tunnel is still open after its token expired")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTokenReplacementIsRestricted(t *testing.T) {
	e, first := startExpiring(t, time.Hour)
	ctx := context.Background()
	good := e.sign(2*time.Hour, e.priv, sandbox, token.ScopeAgent)
	_, otherKey, _ := ed25519.GenerateKey(nil)

	callers := map[string]struct {
		caller string
		code   int
	}{
		"exec scope":            {e.sign(time.Hour, e.priv, sandbox, token.ScopeExec), http.StatusForbidden},
		"every scope but agent": {e.sign(time.Hour, e.priv, sandbox, token.ScopeExec, token.ScopeFiles, token.ScopePorts, token.ScopeEgress), http.StatusForbidden},
		"expired agent token":   {e.sign(-time.Minute, e.priv, sandbox, token.ScopeAgent), http.StatusUnauthorized},
		"another sandbox":       {e.sign(time.Hour, e.priv, "sbxother001", token.ScopeAgent), http.StatusForbidden},
		"forged":                {e.sign(time.Hour, otherKey, sandbox, token.ScopeAgent), http.StatusUnauthorized},
	}
	for name, tc := range callers {
		_, err := e.client(tc.caller).ReplaceToken(ctx, good)
		if got := statusCode(err); got != tc.code {
			t.Errorf("caller with %s: status %d (%v), want %d", name, got, err, tc.code)
		}
	}

	// A legitimate caller cannot make the agent adopt a token the relay
	// would not accept.
	caller := e.sign(time.Hour, e.priv, sandbox, token.ScopeAgent)
	bad := map[string]string{
		"forged":          e.sign(time.Hour, otherKey, sandbox, token.ScopeAgent),
		"another sandbox": e.sign(time.Hour, e.priv, "sbxother001", token.ScopeAgent),
		"no agent scope":  e.sign(time.Hour, e.priv, sandbox, token.ScopeExec),
		"expired":         e.sign(-time.Minute, e.priv, sandbox, token.ScopeAgent),
		"garbage":         "not-a-token",
		"empty":           "",
	}
	for name, tok := range bad {
		_, err := e.client(caller).ReplaceToken(ctx, tok)
		if got := statusCode(err); got != http.StatusBadRequest && got != http.StatusForbidden {
			t.Errorf("new token %s: status %d (%v), want it refused", name, got, err)
		}
	}

	// None of that changed the token the agent uses.
	before := len(e.connectTokens())
	e.conns.dropAll()
	e.waitReconnected(before)
	for i, tok := range e.connectTokens() {
		if tok != first {
			t.Fatalf("connect %d used a token that should have been refused", i)
		}
	}
}

func TestReplacedTokenIsUsedOnReconnect(t *testing.T) {
	e, first := startExpiring(t, time.Hour)
	ctx := context.Background()
	next := e.sign(2*time.Hour, e.priv, sandbox, token.ScopeAgent)
	if _, err := e.client(next).ReplaceToken(ctx, next); err != nil {
		t.Fatal(err)
	}
	before := len(e.connectTokens())

	e.conns.dropAll()
	e.waitReconnected(before)
	for _, tok := range e.connectTokens()[before:] {
		if tok == first {
			t.Fatal("a reconnect used the old token")
		}
		if tok != next {
			t.Fatal("a reconnect used an unknown token")
		}
	}
	out, err := e.client(e.sign(time.Hour, e.priv, sandbox, token.ScopeExec)).Exec(ctx, agentapi.ExecRequest{Cmd: []string{"echo", "back"}})
	if err != nil || string(out.Stdout) != "back\n" {
		t.Fatalf("exec after reconnect: %q, %v", out.Stdout, err)
	}
}
