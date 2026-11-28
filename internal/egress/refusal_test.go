package egress

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// refusingResolver refuses every sandbox while refuse holds a refusal.
type refusingResolver struct {
	inner  GrantResolver
	refuse atomic.Pointer[Refusal]
}

func (r *refusingResolver) Resolve(ctx context.Context, sb Sandbox) (*Grant, error) {
	if rf := r.refuse.Load(); rf != nil {
		return nil, rf
	}
	return r.inner.Resolve(ctx, sb)
}

func TestRefusalAndMeter(t *testing.T) {
	var (
		mu    sync.Mutex
		bytes = map[string]int64{}
	)
	rr := &refusingResolver{}
	h := newHarness(t, harnessOpts{
		resolver: func(m *MemoryResolver) GrantResolver { rr.inner = m; return rr },
		meter: func(tenant string, n int64) {
			mu.Lock()
			bytes[tenant] += n
			mu.Unlock()
		},
	})
	c := h.client(h.egressToken())

	// Allowed: the tunnel's bytes are counted for the token's tenant.
	if resp, body := h.get(c, "https://"+hostAPI+"/ok", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	mu.Lock()
	counted := bytes[tenantID]
	others := len(bytes)
	mu.Unlock()
	if counted < 1000 || others != 1 {
		t.Fatalf("metered %d bytes for %s (%d tenants); want the TLS tunnel's traffic", counted, tenantID, others)
	}

	// Refused inside the open tunnel: the next request gets the reason.
	rr.refuse.Store(&Refusal{Code: CodeTrafficLimit, Status: http.StatusTooManyRequests, Reason: "the egress_bytes_per_month limit is used up"})
	resp, body := h.get(c, "https://"+hostAPI+"/again", nil)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeTrafficLimit || !strings.Contains(body, "egress_bytes_per_month") {
		t.Fatalf("in tunnel: %d %q %q", resp.StatusCode, resp.Header.Get(ErrorHeader), body)
	}

	// Refused at CONNECT with the refusal's status and reason.
	tn := h.connect(hostAPI+":443", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusTooManyRequests || tn.resp.Header.Get(ErrorHeader) != CodeTrafficLimit || !strings.Contains(tn.body, "egress_bytes_per_month") {
		t.Fatalf("CONNECT: %d %q %q", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader), tn.body)
	}
	rr.refuse.Store(&Refusal{Code: CodeAccountSuspended, Status: http.StatusForbidden, Reason: "this account is suspended"})
	tn = h.connect(hostAPI+":443", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusForbidden || tn.resp.Header.Get(ErrorHeader) != CodeAccountSuspended {
		t.Fatalf("CONNECT suspended: %d %q", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader))
	}
	rec := h.audit.find(t, func(r Record) bool { return r.Error == CodeAccountSuspended })
	if rec.Status != http.StatusForbidden || rec.Tenant != tenantID {
		t.Fatalf("audit record %+v", rec)
	}
}
