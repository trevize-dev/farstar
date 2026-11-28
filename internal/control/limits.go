package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
)

// Per-tenant limits. Every limit has a server-wide default (Config.Limits,
// set from FARSTAR_LIMIT_* variables) that a tenant's overrides in
// tenants.limits replace. A value of 0 means unlimited, for a default and for
// an override alike. The defaults are generous enough that a self-hosted
// server with one tenant never meets them; an operator who opens sign-in to
// the public lowers them (see docs/operating.md).

// Limit names one per-tenant limit.
type Limit string

// The limits.
const (
	// LimitRunningSandboxes bounds the tenant's sandboxes that are pending,
	// provisioning or running at once, warm-pool sandboxes included. A
	// claim from a pool never fails on it (it does not add a sandbox) and
	// a pool is not refilled past it.
	LimitRunningSandboxes Limit = "running_sandboxes"
	// LimitSandboxesPerHour bounds the sandboxes created or claimed from a
	// pool in the last hour. Pool refills do not count.
	LimitSandboxesPerHour Limit = "sandboxes_per_hour"
	// LimitSessions bounds the sessions that have not ended.
	LimitSessions Limit = "sessions"
	// LimitEnvironments, LimitSecrets, LimitSecretStores, LimitConnections,
	// LimitAPIKeys and LimitPublicPorts bound how many of each a tenant
	// keeps. Replacing an existing one never counts as a new one.
	LimitEnvironments Limit = "environments"
	LimitSecrets      Limit = "secrets"
	LimitSecretStores Limit = "secret_stores"
	LimitConnections  Limit = "connections"
	LimitAPIKeys      Limit = "api_keys"
	LimitPublicPorts  Limit = "public_ports"
	// LimitAPIRate is the sustained rate of API requests per second, and
	// LimitAPIBurst the bucket size: how many requests may arrive at once.
	LimitAPIRate  Limit = "api_requests_per_second"
	LimitAPIBurst Limit = "api_burst"
	// Traffic through the shared relay and egress proxy, in bytes per UTC
	// day and per UTC calendar month.
	LimitRelayBytesPerDay    Limit = "relay_bytes_per_day"
	LimitRelayBytesPerMonth  Limit = "relay_bytes_per_month"
	LimitEgressBytesPerDay   Limit = "egress_bytes_per_day"
	LimitEgressBytesPerMonth Limit = "egress_bytes_per_month"
)

// Limits maps limits to values; 0 is unlimited.
type Limits map[Limit]int64

const (
	gib = int64(1) << 30
	tib = int64(1) << 40
)

// defaultLimits are the server-wide defaults when the operator sets none.
var defaultLimits = Limits{
	LimitRunningSandboxes:    100,
	LimitSandboxesPerHour:    1000,
	LimitSessions:            500,
	LimitEnvironments:        200,
	LimitSecrets:             1000,
	LimitSecretStores:        50,
	LimitConnections:         50,
	LimitAPIKeys:             200,
	LimitPublicPorts:         500,
	LimitAPIRate:             100,
	LimitAPIBurst:            1000,
	LimitRelayBytesPerDay:    0,
	LimitRelayBytesPerMonth:  10 * tib,
	LimitEgressBytesPerDay:   0,
	LimitEgressBytesPerMonth: 10 * tib,
}

// DefaultLimits returns a copy of the built-in defaults.
func DefaultLimits() Limits { return maps.Clone(defaultLimits) }

// LimitNames lists every limit, in a stable order.
func LimitNames() []Limit {
	out := slices.Collect(maps.Keys(defaultLimits))
	slices.Sort(out)
	return out
}

// KnownLimit reports whether name is a limit.
func KnownLimit(name string) bool {
	_, ok := defaultLimits[Limit(name)]
	return ok
}

func (l Limit) isBytes() bool { return strings.Contains(string(l), "_bytes_") }

// ParseLimit parses a limit's value: a non-negative integer, 0 or
// "unlimited" for no limit, and for the traffic limits also a size such as
// "500GB", "2TiB" or "10 GiB" (KB, MB, GB, TB are powers of 1000; KiB, MiB,
// GiB, TiB of 1024).
func ParseLimit(l Limit, raw string) (int64, error) {
	v := strings.TrimSpace(strings.ToLower(raw))
	if v == "unlimited" || v == "none" || v == "off" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("limit %s must not be negative", l)
		}
		return n, nil
	}
	if !l.isBytes() {
		return 0, fmt.Errorf("limit %s must be a whole number, 0 or \"unlimited\", got %q", l, raw)
	}
	units := []struct {
		suffix string
		mult   int64
	}{
		{"kib", 1 << 10}, {"mib", 1 << 20}, {"gib", 1 << 30}, {"tib", 1 << 40},
		{"kb", 1e3}, {"mb", 1e6}, {"gb", 1e9}, {"tb", 1e12}, {"b", 1},
	}
	for _, u := range units {
		num, ok := strings.CutSuffix(v, u.suffix)
		if !ok {
			continue
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
		if err != nil || f < 0 || f*float64(u.mult) > 9e18 {
			break
		}
		return int64(f * float64(u.mult)), nil
	}
	return 0, fmt.Errorf("limit %s must be a byte count such as 500GB or 2TiB, 0 or \"unlimited\", got %q", l, raw)
}

// FormatLimit renders a value for messages and operator output.
func FormatLimit(l Limit, v int64) string {
	if v == 0 {
		return "unlimited"
	}
	if !l.isBytes() {
		return strconv.FormatInt(v, 10)
	}
	for _, u := range []struct {
		name string
		size int64
	}{{"TiB", tib}, {"GiB", gib}, {"MiB", 1 << 20}, {"KiB", 1 << 10}} {
		if v >= u.size {
			f := float64(v) / float64(u.size)
			if f == float64(int64(f)) {
				return fmt.Sprintf("%d %s", int64(f), u.name)
			}
			return fmt.Sprintf("%.1f %s", f, u.name)
		}
	}
	return fmt.Sprintf("%d bytes", v)
}

// mergeLimits returns defaults with every known override applied.
func mergeLimits(defaults, overrides Limits) Limits {
	out := maps.Clone(defaults)
	for k, v := range overrides {
		if _, ok := defaultLimits[k]; ok && v >= 0 {
			out[k] = v
		}
	}
	return out
}

// decodeOverrides reads tenants.limits. Unknown names are ignored, so an
// older binary reading a newer row does not fail.
func decodeOverrides(raw []byte) Limits {
	out := Limits{}
	if len(raw) == 0 {
		return out
	}
	var m map[string]int64
	if err := json.Unmarshal(raw, &m); err != nil {
		return out
	}
	for k, v := range m {
		if KnownLimit(k) && v >= 0 {
			out[Limit(k)] = v
		}
	}
	return out
}

// serverLimits are the server-wide defaults this server runs with.
func (s *Server) serverLimits() Limits {
	if s.limits == nil {
		return defaultLimits
	}
	return s.limits
}

// tenantLimits returns the effective limits of a tenant.
func (s *Server) tenantLimits(ctx context.Context, q querier, tenant string) (Limits, error) {
	var raw []byte
	err := q.QueryRow(ctx, `SELECT limits FROM tenants WHERE id = $1`, tenant).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.serverLimits(), nil
	}
	if err != nil {
		return nil, err
	}
	return mergeLimits(s.serverLimits(), decodeOverrides(raw)), nil
}

// limitReached is the error of a call that would go over a limit.
func limitReached(l Limit, v int64, hint string) error {
	msg := fmt.Sprintf("the %s limit of this account (%s) is reached", l, FormatLimit(l, v))
	if hint != "" {
		msg += ": " + hint
	}
	return connect.NewError(connect.CodeResourceExhausted, errors.New(msg))
}

// limitHints say what to do about a reached count limit.
var limitHints = map[Limit]string{
	LimitRunningSandboxes: "stop or delete a sandbox first",
	LimitSandboxesPerHour: "wait before creating more sandboxes",
	LimitSessions:         "end a session first",
	LimitEnvironments:     "delete an environment first",
	LimitSecrets:          "delete a secret first",
	LimitSecretStores:     "delete a secret store first",
	LimitConnections:      "delete a connection first",
	LimitAPIKeys:          "revoke API keys you no longer use (POST /auth/revoke, or POST /auth/boat/disconnect for all sign-in keys)",
	LimitPublicPorts:      "unpublish a port first",
}

// limitCounts are the queries that count what a count limit bounds. $1 is
// the tenant; $2, where used, a name or key that is being replaced and so
// does not count.
var limitCounts = map[Limit]string{
	LimitRunningSandboxes: `SELECT count(*) FROM sandboxes WHERE tenant_id = $1 AND state IN ('pending', 'provisioning', 'running')`,
	LimitSandboxesPerHour: `
		SELECT count(*) FROM sandboxes WHERE tenant_id = $1 AND (
		    claimed_at > now() - interval '1 hour'
		    OR (claimed_at IS NULL AND NOT unassigned AND created_at > now() - interval '1 hour'))`,
	LimitSessions:     `SELECT count(*) FROM sessions WHERE tenant_id = $1 AND ended_at IS NULL`,
	LimitEnvironments: `SELECT count(*) FROM environments WHERE tenant_id = $1 AND name <> $2`,
	LimitSecrets:      `SELECT count(*) FROM secrets WHERE tenant_id = $1 AND name <> $2`,
	LimitSecretStores: `SELECT count(*) FROM secret_stores WHERE tenant_id = $1 AND name <> $2`,
	LimitConnections:  `SELECT count(*) FROM connections WHERE tenant_id = $1`,
	LimitAPIKeys:      `SELECT count(*) FROM api_keys WHERE tenant_id = $1`,
	LimitPublicPorts: `
		SELECT count(*) FROM public_ports p JOIN sandboxes s ON s.id = p.sandbox_id
		WHERE p.tenant_id = $1 AND s.state <> 'deleted' AND NOT (p.sandbox_id = $2 AND p.port = $3)`,
}

// checkLimit refuses with RESOURCE_EXHAUSTED when one more of what l
// bounds would go over the tenant's limit. args fill $2 onwards of the
// count query.
//
// The check and the insert that follows are not one transaction, so
// concurrent calls of one tenant can go over by the number of calls in
// flight. Sandboxes, where that matters most, are checked again under a
// per-tenant lock in the insert's transaction (lockedSandboxCheck).
func (s *Server) checkLimit(ctx context.Context, q querier, tenant string, l Limit, args ...any) error {
	lim, err := s.tenantLimits(ctx, q, tenant)
	if err != nil {
		return err
	}
	return checkCount(ctx, q, tenant, l, lim[l], args...)
}

func checkCount(ctx context.Context, q querier, tenant string, l Limit, limit int64, args ...any) error {
	if limit <= 0 {
		return nil
	}
	var n int64
	if err := q.QueryRow(ctx, limitCounts[l], append([]any{tenant}, args...)...).Scan(&n); err != nil {
		return err
	}
	if n >= limit {
		return limitReached(l, limit, limitHints[l])
	}
	return nil
}

// lockTenant takes a per-tenant transaction lock, so limit checks of one
// tenant that must be exact run one at a time across replicas.
func lockTenant(ctx context.Context, tx pgx.Tx, tenant string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('farstar-tenant:' || $1, 0))`, tenant)
	return err
}

// sandboxCheck is what creating one more sandbox must pass: perHour is false
// for a start of a stopped sandbox, which is not a new one.
func (s *Server) sandboxCheck(perHour bool) func(ctx context.Context, tx pgx.Tx, tenant string) error {
	return func(ctx context.Context, tx pgx.Tx, tenant string) error {
		if err := lockTenant(ctx, tx, tenant); err != nil {
			return err
		}
		lim, err := s.tenantLimits(ctx, tx, tenant)
		if err != nil {
			return err
		}
		if err := checkCount(ctx, tx, tenant, LimitRunningSandboxes, lim[LimitRunningSandboxes]); err != nil {
			return err
		}
		if perHour {
			return checkCount(ctx, tx, tenant, LimitSandboxesPerHour, lim[LimitSandboxesPerHour])
		}
		return nil
	}
}

// poolRoom is how many more sandboxes a pool refill may add for the tenant
// without going over its running_sandboxes limit; -1 means no limit. It
// runs in planRefills' transaction under the tenant lock.
func (s *Server) poolRoom(ctx context.Context, tx pgx.Tx, tenant string) (int, error) {
	if err := lockTenant(ctx, tx, tenant); err != nil {
		return 0, err
	}
	lim, err := s.tenantLimits(ctx, tx, tenant)
	if err != nil {
		return 0, err
	}
	limit := lim[LimitRunningSandboxes]
	if limit <= 0 {
		return -1, nil
	}
	var n int64
	if err := tx.QueryRow(ctx, limitCounts[LimitRunningSandboxes], tenant).Scan(&n); err != nil {
		return 0, err
	}
	return int(max(0, limit-n)), nil
}
