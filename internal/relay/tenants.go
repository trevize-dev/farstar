package relay

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"farstar.sh/farstar/internal/tunnel"
)

// Tenants. A relay with a TenantPolicy (Config.Tenants) asks it whether a
// sandbox's tenant may use the relay, and tells it how many bytes the
// tenant's sandboxes move. The tenant of a sandbox is the one named in its
// agent's token; for a sandbox whose agent is connected elsewhere, the one
// in the caller's token.
//
// Bytes are counted on the streams of an agent's tunnel, on the replica
// that holds the tunnel, so a request forwarded between replicas is counted
// once. A refused tenant is refused on every new request, and the relay
// also checks the tenants of the tunnels it holds every tenantCheckEvery:
// tunnels of a suspended or deleted tenant are closed, and port streams of
// a tenant over its traffic allowance are cut (Config.TenantCheckEvery).

// TenantPolicy decides about a tenant's use of the relay. It must be fast
// and safe for concurrent use: it is asked on every request.
type TenantPolicy interface {
	// CheckTenant returns nil when the tenant may use the relay, or a
	// *Refusal. Any other error means "could not tell" and is ignored: the
	// relay keeps working when the policy cannot be read.
	CheckTenant(ctx context.Context, tenant string) error
	// CountTraffic adds bytes the tenant's sandboxes moved.
	CountTraffic(tenant string, bytes int64)
}

// Refusal is why a TenantPolicy refuses a tenant.
type Refusal struct {
	// Status is the HTTP status the relay answers with, such as 403 for a
	// suspended account or 429 for a used-up traffic allowance.
	Status int
	// Reason is shown to the caller.
	Reason string
	// Blocked means the account itself is refused: its agents are refused
	// and their tunnels closed, and every request is refused. Otherwise
	// only traffic is refused, and the relay still serves what the control
	// plane needs to manage the sandbox.
	Blocked bool
}

func (r *Refusal) Error() string { return r.Reason }

// defaultTenantCheckEvery is how often the tenants of held tunnels are
// checked when Config.TenantCheckEvery is zero.
const defaultTenantCheckEvery = 5 * time.Second

// tenantState is the relay's view of tenants: which tenant each connected
// sandbox belongs to and which tenants are over their traffic allowance.
type tenantState struct {
	mu      sync.Mutex
	of      map[string]string // sandbox -> tenant of its agent token
	meters  map[string]*tenantMeter
	watcher bool
}

type tenantMeter struct{ over atomic.Bool }

func (r *Relay) setTenant(sandbox, tenant string) {
	if r.cfg.Tenants == nil || tenant == "" {
		return
	}
	ts := &r.tenants
	ts.mu.Lock()
	ts.of[sandbox] = tenant
	start := !ts.watcher
	ts.watcher = true
	ts.mu.Unlock()
	if start {
		go r.watchTenants()
	}
}

func (r *Relay) dropTenant(sandbox string) {
	ts := &r.tenants
	ts.mu.Lock()
	delete(ts.of, sandbox)
	ts.mu.Unlock()
}

// tenantOf returns the tenant of a sandbox whose agent is connected here.
func (r *Relay) tenantOf(sandbox string) string {
	ts := &r.tenants
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.of[sandbox]
}

func (r *Relay) meter(tenant string) *tenantMeter {
	ts := &r.tenants
	ts.mu.Lock()
	defer ts.mu.Unlock()
	m := ts.meters[tenant]
	if m == nil {
		m = &tenantMeter{}
		ts.meters[tenant] = m
	}
	return m
}

// checkTenant returns the refusal of the tenant of a sandbox, or nil.
// claimed is the tenant named by the caller's token, used when the agent
// is not connected here.
func (r *Relay) checkTenant(ctx context.Context, sandbox, claimed string) *Refusal {
	if r.cfg.Tenants == nil {
		return nil
	}
	tenant := r.tenantOf(sandbox)
	if tenant == "" {
		tenant = claimed
	}
	if tenant == "" {
		return nil
	}
	var rf *Refusal
	if err := r.cfg.Tenants.CheckTenant(ctx, tenant); errors.As(err, &rf) {
		return rf
	} else if err != nil && ctx.Err() == nil {
		r.cfg.Logger.Warn("tenant check failed; allowing the request", "error", err)
	}
	return nil
}

// refuseTenant answers a request whose tenant is refused, and reports
// whether it did. exempt requests are only refused for a blocked account.
// plain answers in plain text, as public hosts do.
func (r *Relay) refuseTenant(w http.ResponseWriter, req *http.Request, sandbox, claimed string, exempt, plain bool) bool {
	rf := r.checkTenant(req.Context(), sandbox, claimed)
	if rf == nil || (exempt && !rf.Blocked) {
		return false
	}
	status := rf.Status
	if status < 400 || status > 599 {
		status = http.StatusForbidden
	}
	if status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "3600")
	}
	if plain {
		http.Error(w, rf.Reason, status)
	} else {
		writeError(w, status, rf.Reason)
	}
	return true
}

// watchTenants checks the tenants of the tunnels held here, closes the
// tunnels of blocked tenants and marks tenants over their allowance so
// their port streams are cut. It stops when no tunnel is held.
func (r *Relay) watchTenants() {
	every := r.cfg.TenantCheckEvery
	if every <= 0 {
		every = defaultTenantCheckEvery
	}
	for {
		time.Sleep(every)
		ts := &r.tenants
		ts.mu.Lock()
		if len(ts.of) == 0 {
			ts.watcher = false
			// Meters of tenants without tunnels are not needed any more.
			clear(ts.meters)
			ts.mu.Unlock()
			return
		}
		bySandbox := make(map[string]string, len(ts.of))
		for sb, t := range ts.of {
			bySandbox[sb] = t
		}
		ts.mu.Unlock()

		verdicts := map[string]*Refusal{}
		for _, t := range bySandbox {
			if _, done := verdicts[t]; done {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var rf *Refusal
			if err := r.cfg.Tenants.CheckTenant(ctx, t); !errors.As(err, &rf) {
				rf = nil
			}
			cancel()
			verdicts[t] = rf
			r.meter(t).over.Store(rf != nil)
		}
		var closing []*yamux.Session
		r.mu.RLock()
		for sb, t := range bySandbox {
			if rf := verdicts[t]; rf != nil && rf.Blocked {
				for _, s := range r.sessions[sb] {
					closing = append(closing, s)
				}
			}
		}
		r.mu.RUnlock()
		for _, s := range closing {
			_ = s.Close()
		}
		if len(closing) > 0 {
			r.cfg.Logger.Info("closed agent tunnels of refused tenants", "tunnels", len(closing))
		}
	}
}

// errTrafficRefused ends a port stream of a tenant over its allowance.
var errTrafficRefused = errors.New("relay: the traffic allowance of this account is used up")

// countedConn counts a stream's bytes for its tenant. A cut stream ends
// once the tenant is over its allowance.
type countedConn struct {
	net.Conn
	tenant string
	policy TenantPolicy
	meter  *tenantMeter
	cut    bool
}

// counted wraps a stream of a sandbox's tunnel.
func (r *Relay) counted(sandbox string, c net.Conn, cut bool) net.Conn {
	if r.cfg.Tenants == nil {
		return c
	}
	tenant := r.tenantOf(sandbox)
	if tenant == "" {
		return c
	}
	return &countedConn{Conn: c, tenant: tenant, policy: r.cfg.Tenants, meter: r.meter(tenant), cut: cut}
}

func (c *countedConn) Read(b []byte) (int, error) {
	if c.cut && c.meter.over.Load() {
		_ = c.Conn.Close()
		return 0, errTrafficRefused
	}
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.policy.CountTraffic(c.tenant, int64(n))
	}
	return n, err
}

func (c *countedConn) Write(b []byte) (int, error) {
	if c.cut && c.meter.over.Load() {
		_ = c.Conn.Close()
		return 0, errTrafficRefused
	}
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.policy.CountTraffic(c.tenant, int64(n))
	}
	return n, err
}

// CloseWrite half-closes the stream.
func (c *countedConn) CloseWrite() error {
	if tunnel.CloseWrite(c.Conn) {
		return nil
	}
	return errors.New("relay: the stream cannot be half-closed")
}
