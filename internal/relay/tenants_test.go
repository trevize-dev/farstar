package relay_test

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"farstar.sh/farstar/internal/agent"
	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

const tenantA = "tntalpha"

// fakePolicy refuses what it is told to and counts bytes per tenant.
type fakePolicy struct {
	mu      sync.Mutex
	refusal map[string]*relay.Refusal
	bytes   map[string]int64
}

func (p *fakePolicy) CheckTenant(_ context.Context, tenant string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rf := p.refusal[tenant]; rf != nil {
		return rf
	}
	return nil
}

func (p *fakePolicy) CountTraffic(tenant string, n int64) {
	p.mu.Lock()
	p.bytes[tenant] += n
	p.mu.Unlock()
}

func (p *fakePolicy) refuse(tenant string, rf *relay.Refusal) {
	p.mu.Lock()
	p.refusal[tenant] = rf
	p.mu.Unlock()
}

func (p *fakePolicy) counted(tenant string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bytes[tenant]
}

type tenantEnv struct {
	t      *testing.T
	priv   ed25519.PrivateKey
	relay  *httptest.Server
	policy *fakePolicy
	stop   func()
}

func (e *tenantEnv) token(scopes ...string) string {
	tok, err := token.Sign(e.priv, token.Claims{Sandbox: sandbox, Tenant: tenantA, Scopes: scopes, Expires: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *tenantEnv) client(scopes ...string) *agentapi.Client {
	return &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sandbox, Token: e.token(scopes...)}
}

// startAgent runs an agent whose token names tenantA.
func (e *tenantEnv) startAgent() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(ctx, agent.Config{RelayURL: e.relay.URL, Token: e.token(token.ScopeAgent), Version: "test"})
	}()
	e.stop = func() { cancel(); <-done }
	e.t.Cleanup(e.stop)
}

func (e *tenantEnv) connected() bool {
	st, err := e.client().Status(context.Background())
	return err == nil && len(st.Classes) == 2
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func startTenantEnv(t *testing.T) *tenantEnv {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakePolicy{refusal: map[string]*relay.Refusal{}, bytes: map[string]int64{}}
	srv := httptest.NewServer(relay.New(relay.Config{PublicKey: pub, PreviewDomain: previewDomain, Tenants: p, TenantCheckEvery: 50 * time.Millisecond}))
	t.Cleanup(srv.Close)
	e := &tenantEnv{t: t, priv: priv, relay: srv, policy: p}
	e.startAgent()
	waitFor(t, "the agent", e.connected)
	return e
}

func TestTenantTrafficCountedAndRefused(t *testing.T) {
	e := startTenantEnv(t)
	ctx := context.Background()
	c := e.client(token.ScopeExec)
	if _, err := c.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"sh", "-c", "head -c 20000 /dev/zero"}}); err != nil {
		t.Fatal(err)
	}
	if n := e.policy.counted(tenantA); n < 20000 {
		t.Fatalf("counted %d bytes for the tenant, want at least the 20000 of output", n)
	}

	over := &relay.Refusal{Status: http.StatusTooManyRequests, Reason: "the relay_bytes_per_month limit of this account (1 GiB) is used up"}
	e.policy.refuse(tenantA, over)
	_, err := c.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"true"}})
	if statusCode(err) != http.StatusTooManyRequests || !strings.Contains(err.Error(), "relay_bytes_per_month") {
		t.Fatalf("exec over the allowance: %v", err)
	}
	// What the control plane needs keeps working.
	if _, err := c.Info(ctx); err != nil {
		t.Fatalf("info over the allowance: %v", err)
	}
	if !e.connected() {
		t.Fatal("status refused over the allowance")
	}
	// A preview is refused with the reason.
	req, _ := http.NewRequest(http.MethodGet, e.relay.URL+"/", nil)
	req.Host = "8080-" + sandbox + "." + previewDomain
	req.Header.Set("Authorization", "Bearer "+e.token(token.ScopePorts))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body), "relay_bytes_per_month") {
		t.Fatalf("preview over the allowance: %d %s", resp.StatusCode, body)
	}
	e.policy.refuse(tenantA, nil)
	if _, err := c.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"true"}}); err != nil {
		t.Fatalf("exec after the allowance came back: %v", err)
	}
}

func TestTenantPortStreamCut(t *testing.T) {
	e := startTenantEnv(t)
	// A dev server in the sandbox that streams for as long as it is read.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for {
			if _, err := io.WriteString(w, "tick\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}))
	defer backend.Close()
	port := backend.Listener.Addr().(*net.TCPAddr).Port
	req, _ := http.NewRequest(http.MethodGet, e.relay.URL+"/", nil)
	req.Host = strconv.Itoa(port) + "-" + sandbox + "." + previewDomain
	req.Header.Set("Authorization", "Bearer "+e.token(token.ScopePorts))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 64)
	if _, err := io.ReadAtLeast(resp.Body, buf, 5); err != nil {
		t.Fatalf("stream: %v", err)
	}
	e.policy.refuse(tenantA, &relay.Refusal{Status: http.StatusTooManyRequests, Reason: "used up"})
	// The watcher marks the tenant; the stream ends on its next read.
	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := resp.Body.Read(buf); err != nil {
				ended <- err
				return
			}
		}
	}()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the port stream of a tenant over its allowance was not cut")
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func TestTenantSuspendedAgentRefused(t *testing.T) {
	e := startTenantEnv(t)
	e.policy.refuse(tenantA, &relay.Refusal{Status: http.StatusForbidden, Reason: "this account is suspended: abuse", Blocked: true})
	// The tunnels of a blocked tenant are closed by the watcher...
	waitFor(t, "the tunnels to close", func() bool { return !e.connected() })
	// ...every request is refused, also what is exempt from traffic limits...
	_, err := e.client().Info(context.Background())
	if statusCode(err) != http.StatusForbidden || !strings.Contains(err.Error(), "suspended") {
		t.Fatalf("info of a suspended tenant: %v", err)
	}
	// ...and the agent cannot connect again.
	req, _ := http.NewRequest(http.MethodGet, e.relay.URL+"/agent/connect?class=control", nil)
	req.Header.Set("Authorization", "Bearer "+e.token(token.ScopeAgent))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "suspended") {
		t.Fatalf("agent connect of a suspended tenant: %d %s", resp.StatusCode, body)
	}
	e.policy.refuse(tenantA, nil)
	waitFor(t, "the agent to come back", e.connected)
}
