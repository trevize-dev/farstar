package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/relay"
)

// Traffic kinds, as stored in tenant_traffic.kind.
const (
	TrafficRelay  = "relay"
	TrafficEgress = "egress"
)

// TenantGate is what the relay and the egress proxy ask about a tenant: is
// it suspended or being deleted, and has it used up its traffic allowance.
// It is also where they count the bytes a tenant's sandboxes move.
//
// Counting is in memory and flushed to tenant_traffic every flushEvery by
// adding to the day's row, so every replica contributes and a reconnect or
// a restart loses at most one flush interval. A tenant's status is cached
// for statusTTL, so the hot path is a map lookup. The allowance is
// therefore approximate: a tenant can go over by what all replicas carry in
// one flush interval plus one cache period. It cannot be reset by
// reconnecting, since the totals live in the database.
//
// When the database cannot be read, the last known status is used and a
// tenant never seen before is let through: the relay keeps working while
// the database is down, as it did before limits existed.
type TenantGate struct {
	db     *pgxpool.Pool
	limits Limits
	log    *slog.Logger
	now    func() time.Time
	ttl    time.Duration
	flushE time.Duration

	mu      sync.Mutex
	pending map[trafficKey]int64
	status  map[trafficKey]gateEntry
}

type trafficKey struct{ tenant, kind string }

type gateEntry struct {
	refusal *gateRefusal // nil: allowed
	expires time.Time
	// used is what the database held at the last read, for today and for
	// this month; pending bytes are added to it on top.
	day, month       int64
	dayMax, monthMax int64
	blocked          bool
}

// gateRefusal is why a tenant is refused.
type gateRefusal struct {
	// blocked: the account itself is refused (suspended or deleted), not
	// only its traffic.
	blocked bool
	code    string
	reason  string
}

const (
	gateStatusTTL  = 5 * time.Second
	gateFlushEvery = 5 * time.Second
)

func newTenantGate(db *pgxpool.Pool, limits Limits, log *slog.Logger) *TenantGate {
	if limits == nil {
		limits = defaultLimits
	}
	return &TenantGate{
		db: db, limits: limits, log: log, now: time.Now, ttl: gateStatusTTL, flushE: gateFlushEvery,
		pending: map[trafficKey]int64{}, status: map[trafficKey]gateEntry{},
	}
}

// TenantGateConfig configures NewTenantGate.
type TenantGateConfig struct {
	DatabaseURL string
	// Limits are the server-wide defaults; they must match the control
	// plane's. Nil means the built-in defaults.
	Limits Limits
	Logger *slog.Logger
}

// NewTenantGate returns the gate for a relay or egress proxy that runs
// without a control plane in its process. Call Run to flush counts and the
// returned function to flush a last time and close the database pool.
func NewTenantGate(ctx context.Context, cfg TenantGateConfig) (*TenantGate, func(), error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	db, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("control: database: %w", err)
	}
	g := newTenantGate(db, mergeLimits(defaultLimits, cfg.Limits), cfg.Logger)
	return g, func() {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := g.flush(fctx); err != nil {
			g.log.Warn("could not flush traffic counts", "error", err)
		}
		db.Close()
	}, nil
}

// Count adds bytes moved for a tenant.
func (g *TenantGate) Count(tenant, kind string, n int64) {
	if tenant == "" || n <= 0 {
		return
	}
	g.mu.Lock()
	g.pending[trafficKey{tenant, kind}] += n
	g.mu.Unlock()
}

// Run flushes the counts every few seconds until ctx is done.
func (g *TenantGate) Run(ctx context.Context) error {
	t := time.NewTicker(g.flushE)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		if err := g.flush(ctx); err != nil && ctx.Err() == nil {
			g.log.Warn("could not flush traffic counts; they are kept for the next try", "error", err)
		}
	}
}

// flush adds the pending counts to today's rows.
func (g *TenantGate) flush(ctx context.Context) error {
	g.mu.Lock()
	if len(g.pending) == 0 {
		g.mu.Unlock()
		return nil
	}
	batch := g.pending
	g.pending = map[trafficKey]int64{}
	g.mu.Unlock()
	var tenants, kinds []string
	var bytes []int64
	for k, n := range batch {
		tenants, kinds, bytes = append(tenants, k.tenant), append(kinds, k.kind), append(bytes, n)
	}
	day := g.now().UTC().Format(time.DateOnly)
	_, err := g.db.Exec(ctx, `
		INSERT INTO tenant_traffic (tenant_id, kind, day, bytes)
		SELECT t, k, $4::date, n FROM unnest($1::text[], $2::text[], $3::bigint[]) AS u(t, k, n)
		ON CONFLICT (tenant_id, kind, day) DO UPDATE SET bytes = tenant_traffic.bytes + EXCLUDED.bytes`,
		tenants, kinds, bytes, day)
	if err != nil {
		// Put them back for the next flush.
		g.mu.Lock()
		for k, n := range batch {
			g.pending[k] += n
		}
		g.mu.Unlock()
		return err
	}
	// The cached totals now lag what was flushed: read them again soon.
	g.mu.Lock()
	for k := range batch {
		if e, ok := g.status[k]; ok {
			e.day += batch[k]
			e.month += batch[k]
			g.status[k] = e
		}
	}
	g.mu.Unlock()
	return nil
}

// check returns why the tenant's traffic of kind is refused, or nil.
func (g *TenantGate) check(ctx context.Context, tenant, kind string) *gateRefusal {
	if tenant == "" {
		return nil
	}
	k := trafficKey{tenant, kind}
	now := g.now()
	g.mu.Lock()
	e, ok := g.status[k]
	pending := g.pending[k]
	g.mu.Unlock()
	if !ok || !now.Before(e.expires) {
		fresh, err := g.read(ctx, tenant, kind)
		if err != nil {
			if ctx.Err() == nil {
				g.log.Warn("could not read a tenant's status; using the last one known", "tenant", tenant, "error", err)
			}
			if !ok {
				return nil
			}
		} else {
			e = fresh
			e.expires = now.Add(g.ttl)
			g.mu.Lock()
			if len(g.status) > 100_000 {
				clear(g.status)
			}
			g.status[k] = e
			g.mu.Unlock()
		}
	}
	if e.refusal != nil {
		return e.refusal
	}
	if e.dayMax > 0 && e.day+pending >= e.dayMax {
		return trafficRefusal(kind, "day", dayLimit(kind), e.dayMax)
	}
	if e.monthMax > 0 && e.month+pending >= e.monthMax {
		return trafficRefusal(kind, "month", monthLimit(kind), e.monthMax)
	}
	return nil
}

func dayLimit(kind string) Limit {
	if kind == TrafficEgress {
		return LimitEgressBytesPerDay
	}
	return LimitRelayBytesPerDay
}

func monthLimit(kind string) Limit {
	if kind == TrafficEgress {
		return LimitEgressBytesPerMonth
	}
	return LimitRelayBytesPerMonth
}

func trafficRefusal(kind, period string, l Limit, v int64) *gateRefusal {
	return &gateRefusal{
		code: egress.CodeTrafficLimit,
		reason: fmt.Sprintf("the %s limit of this account (%s) is used up for this %s (UTC); it resets at the start of the next %s",
			l, FormatLimit(l, v), period, period),
	}
}

// read loads a tenant's status and this period's traffic.
func (g *TenantGate) read(ctx context.Context, tenant, kind string) (gateEntry, error) {
	now := g.now().UTC()
	day := now.Format(time.DateOnly)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	var (
		suspended, deleting bool
		reason              string
		raw                 []byte
		e                   gateEntry
	)
	err := g.db.QueryRow(ctx, `
		SELECT t.suspended_at IS NOT NULL, t.suspended_reason, t.deletion_requested_at IS NOT NULL, t.limits,
		       COALESCE((SELECT sum(bytes) FROM tenant_traffic WHERE tenant_id = t.id AND kind = $2 AND day = $3::date), 0)::bigint,
		       COALESCE((SELECT sum(bytes) FROM tenant_traffic WHERE tenant_id = t.id AND kind = $2 AND day >= $4::date), 0)::bigint
		FROM tenants t WHERE t.id = $1`, tenant, kind, day, month).
		Scan(&suspended, &reason, &deleting, &raw, &e.day, &e.month)
	if errors.Is(err, pgx.ErrNoRows) {
		e.refusal = &gateRefusal{blocked: true, code: egress.CodeAccountDeleted, reason: "this account no longer exists"}
		return e, nil
	}
	if err != nil {
		return e, err
	}
	switch {
	case deleting:
		e.refusal = &gateRefusal{blocked: true, code: egress.CodeAccountDeleted, reason: "this account is being deleted"}
	case suspended:
		e.refusal = &gateRefusal{blocked: true, code: egress.CodeAccountSuspended, reason: suspendedMessage(reason)}
	}
	lim := mergeLimits(g.limits, decodeOverrides(raw))
	e.dayMax, e.monthMax = lim[dayLimit(kind)], lim[monthLimit(kind)]
	return e, nil
}

// forget drops the cached status of a tenant, so a change made in this
// process (a suspension) applies at once.
func (g *TenantGate) forget(tenant string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k := range g.status {
		if k.tenant == tenant {
			delete(g.status, k)
		}
	}
}

// suspendedMessage is what a suspended tenant is told.
func suspendedMessage(reason string) string {
	msg := "this account is suspended"
	if reason != "" {
		msg += ": " + reason
	}
	return msg + "; contact the operator of this server"
}

// RelayPolicy returns the gate as the relay's tenant policy.
func (g *TenantGate) RelayPolicy() relay.TenantPolicy { return relayPolicy{g} }

type relayPolicy struct{ g *TenantGate }

func (p relayPolicy) CheckTenant(ctx context.Context, tenant string) error {
	r := p.g.check(ctx, tenant, TrafficRelay)
	if r == nil {
		return nil
	}
	status := http.StatusTooManyRequests
	if r.blocked {
		status = http.StatusForbidden
	}
	return &relay.Refusal{Status: status, Reason: r.reason, Blocked: r.blocked}
}

func (p relayPolicy) CountTraffic(tenant string, n int64) { p.g.Count(tenant, TrafficRelay, n) }

// EgressMeter returns the function the egress proxy counts tunnel bytes
// with.
func (g *TenantGate) EgressMeter() func(tenant string, n int64) {
	return func(tenant string, n int64) { g.Count(tenant, TrafficEgress, n) }
}

// egressRefusal turns a gate refusal into the proxy's.
func egressRefusal(r *gateRefusal) *egress.Refusal {
	status := http.StatusTooManyRequests
	if r.blocked {
		status = http.StatusForbidden
	}
	return &egress.Refusal{Code: r.code, Status: status, Reason: r.reason}
}
