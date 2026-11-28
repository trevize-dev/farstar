package control

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// store is every SQL statement the control plane runs. Methods that read or
// change tenant data take the tenant ID and filter on it.
//
// No method holds a transaction or a pooled connection across a provider
// call: a slow provider must never be able to exhaust the pool.
type store struct{ db *pgxpool.Pool }

// querier is satisfied by the pool and by a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (st *store) tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, st.db, fn)
}

// noRows maps pgx.ErrNoRows to errNotFound.
func noRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	return err
}

// ---------------------------------------------------------------------------
// Tenants and API keys
// ---------------------------------------------------------------------------

// createTenant inserts a tenant and its first API key hash.
func (st *store) createTenant(ctx context.Context, name string, keyHash []byte) error {
	return st.tx(ctx, func(tx pgx.Tx) error {
		id := newID("tnt")
		if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name) VALUES ($1, $2)`, id, name); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO api_keys (id, tenant_id, key_hash) VALUES ($1, $2, $3)`, newID("key"), id, keyHash)
		return err
	})
}

// ensureTenantKey makes sure a tenant with this name exists and that keyHash
// authenticates as it. It is safe to run from several replicas at once.
func (st *store) ensureTenantKey(ctx context.Context, name string, keyHash []byte) error {
	return st.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name) VALUES ($1, $2) ON CONFLICT (name) DO NOTHING`, newID("tnt"), name); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO api_keys (id, tenant_id, key_hash)
			SELECT $1, id, $3 FROM tenants WHERE name = $2
			ON CONFLICT (key_hash) DO NOTHING`, newID("key"), name, keyHash)
		return err
	})
}

func (st *store) tenantByKeyHash(ctx context.Context, keyHash []byte) (string, error) {
	var id string
	err := st.db.QueryRow(ctx, `SELECT tenant_id FROM api_keys WHERE key_hash = $1`, keyHash).Scan(&id)
	return id, noRows(err)
}

// ---------------------------------------------------------------------------
// Connections
// ---------------------------------------------------------------------------

type connectionRow struct {
	ID              string
	TenantID        string
	Name            string
	Provider        string
	Priority        int32
	Credentials     []byte // sealed
	BreakerFailures int32
	BreakerOpenedAt *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	// AuthKind is authStatic or authOAuth (oauth.go).
	AuthKind string
	// NeedsSignIn is set when the provider refused the connection's
	// refresh token.
	NeedsSignIn bool
}

const connectionCols = `id, tenant_id, name, provider, priority, credentials, breaker_failures, breaker_opened_at, created_at, updated_at, auth_kind, needs_sign_in`

func scanConnection(row pgx.Row) (connectionRow, error) {
	var c connectionRow
	err := row.Scan(&c.ID, &c.TenantID, &c.Name, &c.Provider, &c.Priority, &c.Credentials,
		&c.BreakerFailures, &c.BreakerOpenedAt, &c.CreatedAt, &c.UpdatedAt, &c.AuthKind, &c.NeedsSignIn)
	return c, noRows(err)
}

func (st *store) insertConnection(ctx context.Context, c connectionRow) (connectionRow, error) {
	return scanConnection(st.db.QueryRow(ctx, `
		INSERT INTO connections (id, tenant_id, name, provider, priority, credentials)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+connectionCols, c.ID, c.TenantID, c.Name, c.Provider, c.Priority, c.Credentials))
}

// listConnections returns the tenant's connections in placement order.
func (st *store) listConnections(ctx context.Context, tenant string) ([]connectionRow, error) {
	rows, err := st.db.Query(ctx, `SELECT `+connectionCols+` FROM connections WHERE tenant_id = $1 ORDER BY priority, created_at, id`, tenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (connectionRow, error) { return scanConnection(r) })
}

// connection finds a connection by ID or, failing that, by name.
func (st *store) connection(ctx context.Context, tenant, idOrName string) (connectionRow, error) {
	return scanConnection(st.db.QueryRow(ctx, `
		SELECT `+connectionCols+` FROM connections
		WHERE tenant_id = $1 AND (id = $2 OR name = $2)
		ORDER BY (id = $2) DESC LIMIT 1`, tenant, idOrName))
}

// updateConnection changes the priority and/or the sealed credentials.
// New static credentials turn an OAuth connection into a static one: its
// tokens are dropped.
func (st *store) updateConnection(ctx context.Context, tenant, id string, priority *int32, credentials []byte) (connectionRow, error) {
	var out connectionRow
	err := st.tx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = scanConnection(tx.QueryRow(ctx, `
			UPDATE connections
			SET priority = COALESCE($3, priority),
			    credentials = COALESCE($4, credentials),
			    auth_kind = CASE WHEN $4::bytea IS NULL THEN auth_kind ELSE 'static' END,
			    needs_sign_in = CASE WHEN $4::bytea IS NULL THEN needs_sign_in ELSE false END,
			    updated_at = now()
			WHERE tenant_id = $1 AND id = $2
			RETURNING `+connectionCols, tenant, id, priority, credentials))
		if err != nil || credentials == nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM connection_oauth WHERE tenant_id = $1 AND connection_id = $2`, tenant, id)
		return err
	})
	return out, err
}

// errInUse means the row is still referenced by live data.
var errInUse = errors.New("in use")

// deleteConnection removes a connection unless live sandboxes, pools,
// snapshots or pending provider deletes still need its credentials.
func (st *store) deleteConnection(ctx context.Context, tenant, id string) error {
	return st.tx(ctx, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT true FROM connections WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, id).Scan(&exists); err != nil {
			return noRows(err)
		}
		var live bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM sandboxes WHERE tenant_id = $1 AND connection_id = $2 AND state IN ('provisioning', 'running', 'stopped'))`,
			tenant, id).Scan(&live); err != nil {
			return err
		}
		if live {
			return errInUse
		}
		_, err := tx.Exec(ctx, `DELETE FROM connections WHERE tenant_id = $1 AND id = $2`, tenant, id)
		if isForeignKeyViolation(err) {
			return errInUse
		}
		return err
	})
}

// breakerFailure counts a failover-kind create failure and opens the breaker
// once threshold consecutive failures are reached. A failure while the
// breaker is already open (a failed trial) restarts the cool-down.
func (st *store) breakerFailure(ctx context.Context, tenant, id string, threshold int) error {
	_, err := st.db.Exec(ctx, `
		UPDATE connections
		SET breaker_failures = breaker_failures + 1,
		    breaker_opened_at = CASE
		        WHEN breaker_opened_at IS NOT NULL OR breaker_failures + 1 >= $3 THEN now()
		        ELSE NULL END
		WHERE tenant_id = $1 AND id = $2`, tenant, id, threshold)
	return err
}

// breakerSuccess closes the breaker.
func (st *store) breakerSuccess(ctx context.Context, tenant, id string) error {
	_, err := st.db.Exec(ctx, `
		UPDATE connections SET breaker_failures = 0, breaker_opened_at = NULL
		WHERE tenant_id = $1 AND id = $2 AND (breaker_failures <> 0 OR breaker_opened_at IS NOT NULL)`, tenant, id)
	return err
}

// breakerClaimTrial lets exactly one caller per cool-down through a half-open
// breaker. Claiming restarts the cool-down, so other callers (on any replica)
// keep seeing the breaker as open until the trial reports back.
func (st *store) breakerClaimTrial(ctx context.Context, tenant, id string, cooldown time.Duration) (bool, error) {
	tag, err := st.db.Exec(ctx, `
		UPDATE connections SET breaker_opened_at = now()
		WHERE tenant_id = $1 AND id = $2 AND breaker_opened_at <= now() - make_interval(secs => $3)`,
		tenant, id, cooldown.Seconds())
	return tag.RowsAffected() == 1, err
}

// Secrets, their versions, secret stores and egress grants are in
// store_secrets.go.

// ---------------------------------------------------------------------------
// Snapshots
// ---------------------------------------------------------------------------

type snapshotRow struct {
	ID             string
	TenantID       string
	Name           string
	SandboxID      string
	ConnectionID   string
	Provider       string
	ProviderRef    string
	IncludesMemory bool
	CreatedAt      time.Time
}

const snapshotCols = `id, tenant_id, name, sandbox_id, connection_id, provider, provider_ref, includes_memory, created_at`

func scanSnapshot(row pgx.Row) (snapshotRow, error) {
	var s snapshotRow
	err := row.Scan(&s.ID, &s.TenantID, &s.Name, &s.SandboxID, &s.ConnectionID, &s.Provider, &s.ProviderRef, &s.IncludesMemory, &s.CreatedAt)
	return s, noRows(err)
}

func (st *store) insertSnapshot(ctx context.Context, s snapshotRow) (snapshotRow, error) {
	return scanSnapshot(st.db.QueryRow(ctx, `
		INSERT INTO snapshots (id, tenant_id, name, sandbox_id, connection_id, provider, provider_ref, includes_memory)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING `+snapshotCols, s.ID, s.TenantID, s.Name, s.SandboxID, s.ConnectionID, s.Provider, s.ProviderRef, s.IncludesMemory))
}

func (st *store) listSnapshots(ctx context.Context, tenant string) ([]snapshotRow, error) {
	rows, err := st.db.Query(ctx, `SELECT `+snapshotCols+` FROM snapshots WHERE tenant_id = $1 ORDER BY created_at DESC, id`, tenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (snapshotRow, error) { return scanSnapshot(r) })
}

func (st *store) snapshot(ctx context.Context, tenant, id string) (snapshotRow, error) {
	return scanSnapshot(st.db.QueryRow(ctx, `SELECT `+snapshotCols+` FROM snapshots WHERE tenant_id = $1 AND id = $2`, tenant, id))
}

func (st *store) deleteSnapshot(ctx context.Context, tenant, id string) error {
	_, err := st.db.Exec(ctx, `DELETE FROM snapshots WHERE tenant_id = $1 AND id = $2`, tenant, id)
	return err
}

// ---------------------------------------------------------------------------
// Provider cleanups
// ---------------------------------------------------------------------------

type cleanupRow struct {
	ID                int64
	TenantID          string
	ConnectionID      string
	ProviderSandboxID string
	SandboxID         string
	Attempts          int32
}

const cleanupCols = `id, tenant_id, connection_id, provider_sandbox_id, sandbox_id, attempts`

func scanCleanup(row pgx.Row) (cleanupRow, error) {
	var c cleanupRow
	err := row.Scan(&c.ID, &c.TenantID, &c.ConnectionID, &c.ProviderSandboxID, &c.SandboxID, &c.Attempts)
	return c, noRows(err)
}

// queueCleanup records that a provider sandbox must be deleted. grace delays
// the background retry so the caller can try the delete itself first.
func queueCleanup(ctx context.Context, q querier, tenant, connectionID, providerSandboxID, sandboxID, reason string, grace time.Duration) (cleanupRow, error) {
	return scanCleanup(q.QueryRow(ctx, `
		INSERT INTO provider_cleanups (tenant_id, connection_id, provider_sandbox_id, sandbox_id, reason, next_attempt_at)
		VALUES ($1, $2, $3, $4, $5, now() + make_interval(secs => $6))
		ON CONFLICT (connection_id, provider_sandbox_id) DO UPDATE SET reason = provider_cleanups.reason
		RETURNING `+cleanupCols, tenant, connectionID, providerSandboxID, sandboxID, reason, grace.Seconds()))
}

// cleanupsForSandbox lists the provider deletes still owed for a sandbox.
func (st *store) cleanupsForSandbox(ctx context.Context, tenant, sandboxID string) ([]cleanupRow, error) {
	rows, err := st.db.Query(ctx, `SELECT `+cleanupCols+` FROM provider_cleanups WHERE tenant_id = $1 AND sandbox_id = $2 ORDER BY id`, tenant, sandboxID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (cleanupRow, error) { return scanCleanup(r) })
}

// claimDueCleanups hands out cleanups whose retry time has come and pushes
// that time forward, so replicas do not all retry the same delete.
func (st *store) claimDueCleanups(ctx context.Context, limit int, retryAfter time.Duration) ([]cleanupRow, error) {
	rows, err := st.db.Query(ctx, `
		UPDATE provider_cleanups
		SET attempts = attempts + 1,
		    next_attempt_at = now() + make_interval(secs => $2) * LEAST(attempts + 1, 20)
		WHERE id IN (
		    SELECT id FROM provider_cleanups WHERE next_attempt_at <= now()
		    ORDER BY next_attempt_at LIMIT $1 FOR UPDATE SKIP LOCKED)
		RETURNING `+cleanupCols, limit, retryAfter.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (cleanupRow, error) { return scanCleanup(r) })
}

func (st *store) finishCleanup(ctx context.Context, tenant string, id int64) error {
	_, err := st.db.Exec(ctx, `DELETE FROM provider_cleanups WHERE tenant_id = $1 AND id = $2`, tenant, id)
	return err
}

func (st *store) noteCleanupError(ctx context.Context, tenant string, id int64, msg string) error {
	_, err := st.db.Exec(ctx, `UPDATE provider_cleanups SET last_error = $3 WHERE tenant_id = $1 AND id = $2`, tenant, id, msg)
	return err
}

// ---------------------------------------------------------------------------
// Usage
// ---------------------------------------------------------------------------

const (
	usageStarted = "started"
	usageStopped = "stopped"
	usageDeleted = "deleted"
)

func recordUsage(ctx context.Context, q querier, sb *sandboxRow, kind string) error {
	_, err := q.Exec(ctx, `
		INSERT INTO usage_events (tenant_id, sandbox_id, kind, connection_id, provider, cpu, memory_mb)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		sb.TenantID, sb.ID, kind, sb.ConnectionID, sb.Provider, sb.CPU, sb.MemoryMB)
	return err
}

// connectionUsage is the sandbox time one connection hosted in a period.
type connectionUsage struct {
	ConnectionID string
	Provider     string
	Seconds      float64
	Sandboxes    int32
}

// usage returns, per connection, how long the tenant's sandboxes were
// started between from and to, and how many sandboxes that was.
//
// A sandbox is started from each 'started' event to its next event (a stop
// or a delete), or until to when there is none yet. Each such interval is
// clamped to the period, so a sandbox that started before from counts from
// from, and one that is still running counts up to to.
func (st *store) usage(ctx context.Context, tenant string, from, to time.Time) ([]connectionUsage, error) {
	rows, err := st.db.Query(ctx, `
		WITH ev AS (
		    SELECT sandbox_id, connection_id, provider, kind, at,
		           LEAD(at) OVER (PARTITION BY sandbox_id ORDER BY at, id) AS next_at
		    FROM usage_events WHERE tenant_id = $1 AND at < $3),
		iv AS (
		    SELECT sandbox_id, connection_id, provider,
		           GREATEST(at, $2) AS began, LEAST(COALESCE(next_at, $3), $3) AS ended
		    FROM ev WHERE kind = 'started' AND COALESCE(next_at, $3) > $2)
		SELECT connection_id, provider,
		       COALESCE(SUM(EXTRACT(EPOCH FROM (ended - began))), 0)::double precision,
		       COUNT(DISTINCT sandbox_id)::integer
		FROM iv GROUP BY connection_id, provider ORDER BY connection_id, provider`, tenant, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (connectionUsage, error) {
		var u connectionUsage
		return u, r.Scan(&u.ConnectionID, &u.Provider, &u.Seconds, &u.Sandboxes)
	})
}
