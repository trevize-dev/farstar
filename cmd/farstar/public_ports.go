package main

import (
	"context"
	"log/slog"
	"os"
	"sync"

	"farstar.sh/farstar/internal/control"
	"farstar.sh/farstar/internal/relay"
)

// publicPorts is the relay's public port resolver. The relay is built before
// the control plane, so the resolver is bound afterwards: to the control
// plane in the same process (which then also tells the relay about
// revocations at once), else to the database when the relay has one.
type publicPorts struct {
	mu sync.RWMutex
	r  relay.PublicPortResolver
}

func (p *publicPorts) ResolvePublicPort(ctx context.Context, label string) (relay.PublicPort, error) {
	p.mu.RLock()
	r := p.r
	p.mu.RUnlock()
	if r == nil {
		return relay.PublicPort{}, relay.ErrNoPublicPort
	}
	return r.ResolvePublicPort(ctx, label)
}

func (p *publicPorts) set(r relay.PublicPortResolver) {
	p.mu.Lock()
	p.r = r
	p.mu.Unlock()
}

func (p *publicPorts) bound() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.r != nil
}

// controlReady is called with the control plane once it exists in this
// process.
var controlReady func(cp *control.Server)

// bindPublicPorts wires public ports and the tenant policy for a relay in
// this process.
func bindPublicPorts(pp *publicPorts, rl *relay.Relay, tp *tenantPolicy) {
	controlReady = func(cp *control.Server) {
		pp.set(cp.PublicPortResolver())
		cp.OnPublicPortRevoked(rl.ForgetPublicPort)
		tp.set(cp.TenantGate().RelayPolicy())
	}
}

// bindStandaloneTenants gives a relay without a control plane beside it a
// tenant gate on the database, when it has one; without it, the relay
// neither refuses suspended tenants nor counts traffic.
func bindStandaloneTenants(ctx context.Context, tp *tenantPolicy, gs *gates, log *slog.Logger) {
	if tp.get() != nil {
		return
	}
	dbURL := os.Getenv("FARSTAR_DATABASE_URL")
	if dbURL == "" {
		log.Info("tenant limits are off on this relay: it has no FARSTAR_DATABASE_URL")
		return
	}
	gate, err := gs.standalone(ctx, dbURL, log)
	if err != nil {
		log.Error("tenant limits are off on this relay", "error", err)
		return
	}
	tp.set(gate.RelayPolicy())
}

// bindStandalonePublicPorts gives a relay without a control plane beside it
// the database, when it has one; without it, public ports are off.
func bindStandalonePublicPorts(ctx context.Context, pp *publicPorts, log *slog.Logger) func() {
	if pp.bound() {
		return func() {}
	}
	dbURL := os.Getenv("FARSTAR_DATABASE_URL")
	if dbURL == "" {
		log.Info("public ports are off on this relay: it has no FARSTAR_DATABASE_URL")
		return func() {}
	}
	r, closeFn, err := control.NewPublicPortResolver(ctx, dbURL, log)
	if err != nil {
		log.Error("public ports are off on this relay", "error", err)
		return func() {}
	}
	pp.set(r)
	return closeFn
}
