package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"

	"farstar.sh/farstar/internal/control"
	"farstar.sh/farstar/internal/relay"
)

// limitEnv is the variable that sets a limit's server-wide default.
func limitEnv(l control.Limit) string { return "FARSTAR_LIMIT_" + strings.ToUpper(string(l)) }

// serverLimits reads the FARSTAR_LIMIT_* defaults. A limit without its
// variable keeps the built-in default.
func serverLimits() (control.Limits, error) {
	out := control.Limits{}
	for _, l := range control.LimitNames() {
		v := strings.TrimSpace(os.Getenv(limitEnv(l)))
		if v == "" {
			continue
		}
		n, err := control.ParseLimit(l, v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", limitEnv(l), err)
		}
		out[l] = n
	}
	return out, nil
}

// trustedProxy reads FARSTAR_TRUSTED_PROXY_HEADER and
// FARSTAR_TRUSTED_PROXY_HOPS.
func trustedProxy() (string, int, error) {
	header := strings.TrimSpace(os.Getenv("FARSTAR_TRUSTED_PROXY_HEADER"))
	hops := 0
	if v := strings.TrimSpace(os.Getenv("FARSTAR_TRUSTED_PROXY_HOPS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 16 {
			return "", 0, errors.New("FARSTAR_TRUSTED_PROXY_HOPS must be a number from 1 to 16")
		}
		if header == "" {
			return "", 0, errors.New("FARSTAR_TRUSTED_PROXY_HOPS needs FARSTAR_TRUSTED_PROXY_HEADER")
		}
		hops = n
	}
	return header, hops, nil
}

// tenantPolicy is the relay's tenant policy. Like publicPorts it is bound
// after the relay is built: to the control plane's gate in this process, or
// to a gate of its own on the database, or to nothing (no checks).
type tenantPolicy struct {
	mu sync.RWMutex
	p  relay.TenantPolicy
}

func (t *tenantPolicy) get() relay.TenantPolicy {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.p
}

func (t *tenantPolicy) CheckTenant(ctx context.Context, tenant string) error {
	if p := t.get(); p != nil {
		return p.CheckTenant(ctx, tenant)
	}
	return nil
}

func (t *tenantPolicy) CountTraffic(tenant string, n int64) {
	if p := t.get(); p != nil {
		p.CountTraffic(tenant, n)
	}
}

func (t *tenantPolicy) set(p relay.TenantPolicy) {
	t.mu.Lock()
	t.p = p
	t.mu.Unlock()
}

// gates hands out one TenantGate per process for a relay or egress proxy
// that runs without a control plane beside it.
type gates struct {
	mu    sync.Mutex
	gate  *control.TenantGate
	close func()
}

// standalone returns the process's own gate, opening it on first use.
func (g *gates) standalone(ctx context.Context, dbURL string, log *slog.Logger) (*control.TenantGate, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gate != nil {
		return g.gate, nil
	}
	limits, err := serverLimits()
	if err != nil {
		return nil, err
	}
	gate, closeFn, err := control.NewTenantGate(ctx, control.TenantGateConfig{DatabaseURL: dbURL, Limits: limits, Logger: log})
	if err != nil {
		return nil, err
	}
	g.gate, g.close = gate, closeFn
	return gate, nil
}

// run flushes the standalone gate's counts until ctx is done, if there is
// one.
func (g *gates) run(ctx context.Context) {
	g.mu.Lock()
	gate := g.gate
	g.mu.Unlock()
	if gate != nil {
		_ = gate.Run(ctx)
	}
}

func (g *gates) closeAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.close != nil {
		g.close()
		g.gate, g.close = nil, nil
	}
}
