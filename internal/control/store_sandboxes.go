package control

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Sandbox states as stored.
const (
	statePending      = "pending"
	stateProvisioning = "provisioning"
	stateRunning      = "running"
	stateStopped      = "stopped"
	stateFailed       = "failed"
	stateDeleted      = "deleted"
)

type sandboxRow struct {
	ID                string
	TenantID          string
	State             string
	ConnectionID      string
	Provider          string
	ProviderSandboxID string
	Image             string
	SnapshotID        string
	Region            string
	CPU               float64
	MemoryMB          int32
	DiskGB            int32
	GPU               string
	Labels            map[string]string
	IdempotencyKey    *string
	LifetimeSeconds   int64
	AutoStopSeconds   int64
	PoolID            *string
	PoolName          string
	Unassigned        bool
	Error             string
	ErrorKind         string
	CreatedAt         time.Time
	ReadyAt           *time.Time
	ExpiresAt         *time.Time
	AllowedHosts      []string
	// AgentTokenExpiresAt is when the token the agent holds expires.
	AgentTokenExpiresAt *time.Time
}

// settled reports whether creation has finished, one way or the other.
func (sb *sandboxRow) settled() bool {
	return sb.State != statePending && sb.State != stateProvisioning
}

const sandboxCols = `id, tenant_id, state, connection_id, provider, provider_sandbox_id, image, snapshot_id, region,
	cpu, memory_mb, disk_gb, gpu, labels, idempotency_key, lifetime_seconds, auto_stop_seconds,
	pool_id, pool_name, unassigned, error, error_kind, created_at, ready_at, expires_at, allowed_hosts, agent_token_expires_at`

func scanSandbox(row pgx.Row) (sandboxRow, error) {
	var s sandboxRow
	err := row.Scan(&s.ID, &s.TenantID, &s.State, &s.ConnectionID, &s.Provider, &s.ProviderSandboxID, &s.Image, &s.SnapshotID, &s.Region,
		&s.CPU, &s.MemoryMB, &s.DiskGB, &s.GPU, &s.Labels, &s.IdempotencyKey, &s.LifetimeSeconds, &s.AutoStopSeconds,
		&s.PoolID, &s.PoolName, &s.Unassigned, &s.Error, &s.ErrorKind, &s.CreatedAt, &s.ReadyAt, &s.ExpiresAt, &s.AllowedHosts, &s.AgentTokenExpiresAt)
	return s, noRows(err)
}

func collectSandboxes(rows pgx.Rows, err error) ([]sandboxRow, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (sandboxRow, error) { return scanSandbox(r) })
}

const insertSandboxSQL = `
	INSERT INTO sandboxes (id, tenant_id, state, image, snapshot_id, region, cpu, memory_mb, disk_gb, gpu, labels,
	    idempotency_key, lifetime_seconds, auto_stop_seconds, pool_id, pool_name, unassigned, expires_at, allowed_hosts)
	VALUES ($1, $2, 'pending', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)`

func insertSandboxArgs(sb *sandboxRow) []any {
	labels := sb.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	hosts := sb.AllowedHosts
	if hosts == nil {
		hosts = []string{}
	}
	return []any{sb.ID, sb.TenantID, sb.Image, sb.SnapshotID, sb.Region, sb.CPU, sb.MemoryMB, sb.DiskGB, sb.GPU, labels,
		sb.IdempotencyKey, sb.LifetimeSeconds, sb.AutoStopSeconds, sb.PoolID, sb.PoolName, sb.Unassigned, sb.ExpiresAt, hosts}
}

// grantInsert is the egress grant written together with a new sandbox.
type grantInsert struct {
	SecretIDs []string
	CACert    string
	CAKey     []byte // sealed
}

// insertSandbox accepts a sandbox in PENDING together with its secret
// grants. With an idempotency key that is already taken nothing is written
// and the sandbox that owns the key is returned with inserted=false; this
// also holds when two calls race, because the unique index makes the loser
// wait for the winner's commit.
//
// check, when set, runs first in the same transaction (the per-tenant limit
// check, see sandboxCheck); its error is returned as it is.
func (st *store) insertSandbox(ctx context.Context, sb sandboxRow, grant *grantInsert, check func(ctx context.Context, tx pgx.Tx, tenant string) error) (row sandboxRow, inserted bool, err error) {
	err = st.tx(ctx, func(tx pgx.Tx) error {
		if check != nil {
			if err := check(ctx, tx, sb.TenantID); err != nil {
				return err
			}
		}
		row, err = scanSandbox(tx.QueryRow(ctx, insertSandboxSQL+`
			ON CONFLICT (tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
			RETURNING `+sandboxCols, insertSandboxArgs(&sb)...))
		if err == errNotFound {
			return nil // key taken; resolved below, outside the transaction
		}
		if err != nil {
			return err
		}
		inserted = true
		if grant == nil {
			return nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sandbox_grants (sandbox_id, tenant_id, ca_cert, ca_key) VALUES ($1, $2, $3, $4)`,
			sb.ID, sb.TenantID, grant.CACert, grant.CAKey); err != nil {
			return err
		}
		for _, id := range grant.SecretIDs {
			if _, err := tx.Exec(ctx, `INSERT INTO sandbox_secrets (sandbox_id, secret_id, tenant_id) VALUES ($1, $2, $3)`, sb.ID, id, sb.TenantID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || inserted {
		return row, inserted, err
	}
	row, err = st.sandboxByKey(ctx, sb.TenantID, *sb.IdempotencyKey)
	return row, false, err
}

// sandbox returns a sandbox the tenant can see. Warm-pool sandboxes that have
// not been handed out are hidden.
func (st *store) sandbox(ctx context.Context, tenant, id string) (sandboxRow, error) {
	return scanSandbox(st.db.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE tenant_id = $1 AND id = $2 AND NOT unassigned`, tenant, id))
}

// sandboxAny is sandbox including unassigned pool sandboxes, for internal use.
func (st *store) sandboxAny(ctx context.Context, tenant, id string) (sandboxRow, error) {
	return scanSandbox(st.db.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE tenant_id = $1 AND id = $2`, tenant, id))
}

func (st *store) sandboxByKey(ctx context.Context, tenant, key string) (sandboxRow, error) {
	return scanSandbox(st.db.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key))
}

// pageCursor is the position after the last row of a page.
type pageCursor struct {
	CreatedAt time.Time
	ID        string
}

// listSandboxes returns one page, newest first.
func (st *store) listSandboxes(ctx context.Context, tenant string, labels map[string]string, includeTerminated bool, after *pageCursor, limit int) ([]sandboxRow, error) {
	if labels == nil {
		labels = map[string]string{}
	}
	var afterAt *time.Time
	var afterID string
	if after != nil {
		afterAt, afterID = &after.CreatedAt, after.ID
	}
	return collectSandboxes(st.db.Query(ctx, `
		SELECT `+sandboxCols+` FROM sandboxes
		WHERE tenant_id = $1 AND NOT unassigned
		  AND ($2 OR state NOT IN ('failed', 'deleted'))
		  AND labels @> $3
		  AND ($4::timestamptz IS NULL OR (created_at, id) < ($4, $5))
		ORDER BY created_at DESC, id DESC
		LIMIT $6`, tenant, includeTerminated, labels, afterAt, afterID, limit))
}

type attemptRow struct {
	SandboxID    string
	Seq          int32
	ConnectionID string
	Provider     string
	Error        string
	ErrorKind    string
	Duration     time.Duration
}

func (st *store) insertAttempt(ctx context.Context, tenant string, a attemptRow) error {
	_, err := st.db.Exec(ctx, `
		INSERT INTO placement_attempts (sandbox_id, seq, tenant_id, connection_id, provider, error, error_kind, duration_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		a.SandboxID, a.Seq, tenant, a.ConnectionID, a.Provider, a.Error, a.ErrorKind, a.Duration.Milliseconds())
	return err
}

// attempts returns the placement attempts of the given sandboxes, in order.
func (st *store) attempts(ctx context.Context, tenant string, sandboxIDs []string) (map[string][]attemptRow, error) {
	out := map[string][]attemptRow{}
	if len(sandboxIDs) == 0 {
		return out, nil
	}
	rows, err := st.db.Query(ctx, `
		SELECT sandbox_id, seq, connection_id, provider, error, error_kind, duration_ms
		FROM placement_attempts WHERE tenant_id = $1 AND sandbox_id = ANY($2)
		ORDER BY sandbox_id, seq`, tenant, sandboxIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a attemptRow
		var ms int64
		if err := rows.Scan(&a.SandboxID, &a.Seq, &a.ConnectionID, &a.Provider, &a.Error, &a.ErrorKind, &ms); err != nil {
			return nil, err
		}
		a.Duration = time.Duration(ms) * time.Millisecond
		out[a.SandboxID] = append(out[a.SandboxID], a)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// State transitions
//
// Every transition locks the row, checks the state it expects and writes the
// new state, the usage event and any owed provider delete in one transaction.
// Two actors racing on a sandbox (a create and a delete, two replicas'
// reconcilers) therefore cannot both win, and the loser can tell.
// ---------------------------------------------------------------------------

func lockSandbox(ctx context.Context, tx pgx.Tx, tenant, id string) (sandboxRow, error) {
	return scanSandbox(tx.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, id))
}

func setState(ctx context.Context, tx pgx.Tx, sb *sandboxRow, state, errMsg, errKind string) error {
	_, err := tx.Exec(ctx, `
		UPDATE sandboxes SET state = $3, error = $4, error_kind = $5, updated_at = now()
		WHERE tenant_id = $1 AND id = $2`, sb.TenantID, sb.ID, state, errMsg, errKind)
	sb.State, sb.Error, sb.ErrorKind = state, errMsg, errKind
	return err
}

// transition runs fn on the locked row. fn reports whether it applied.
func (st *store) transition(ctx context.Context, tenant, id string, fn func(tx pgx.Tx, sb *sandboxRow) (bool, error)) (row sandboxRow, applied bool, err error) {
	err = st.tx(ctx, func(tx pgx.Tx) error {
		row, err = lockSandbox(ctx, tx, tenant, id)
		if err != nil {
			return err
		}
		applied, err = fn(tx, &row)
		return err
	})
	return row, applied, err
}

// toProvisioning records the provider sandbox of a PENDING sandbox. It does
// not apply when the sandbox was deleted or failed in the meantime; the
// caller then owns the provider sandbox and must delete it.
func (st *store) toProvisioning(ctx context.Context, tenant, id string, c *connectionRow, providerSandboxID, region string) (sandboxRow, bool, error) {
	return st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		if sb.State != statePending {
			return false, nil
		}
		if region == "" {
			region = sb.Region
		}
		_, err := tx.Exec(ctx, `
			UPDATE sandboxes SET connection_id = $3, provider = $4, provider_sandbox_id = $5, region = $6
			WHERE tenant_id = $1 AND id = $2`, tenant, id, c.ID, c.Provider, providerSandboxID, region)
		if err != nil {
			return false, err
		}
		sb.ConnectionID, sb.Provider, sb.ProviderSandboxID, sb.Region = c.ID, c.Provider, providerSandboxID, region
		return true, setState(ctx, tx, sb, stateProvisioning, "", "")
	})
}

// backToPending gives up on the provider sandbox of a PROVISIONING sandbox so
// the next placement candidate can be tried, and queues its deletion.
func (st *store) backToPending(ctx context.Context, tenant, id string, grace time.Duration) (sandboxRow, bool, error) {
	return st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		if sb.State != stateProvisioning {
			return false, nil
		}
		if _, err := queueCleanup(ctx, tx, tenant, sb.ConnectionID, sb.ProviderSandboxID, id, "bootstrap failed", grace); err != nil {
			return false, err
		}
		_, err := tx.Exec(ctx, `
			UPDATE sandboxes SET connection_id = '', provider = '', provider_sandbox_id = ''
			WHERE tenant_id = $1 AND id = $2`, tenant, id)
		if err != nil {
			return false, err
		}
		sb.ConnectionID, sb.Provider, sb.ProviderSandboxID = "", "", ""
		return true, setState(ctx, tx, sb, statePending, "", "")
	})
}

// toRunning marks a PROVISIONING sandbox RUNNING and starts its usage.
// tokenExpiry is when the agent token it was started with expires.
func (st *store) toRunning(ctx context.Context, tenant, id string, tokenExpiry time.Time) (sandboxRow, bool, error) {
	return st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		if sb.State != stateProvisioning {
			return false, nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sandboxes SET ready_at = now(), checked_at = now(), agent_token_expires_at = $3, token_renew_attempt_at = NULL
			WHERE tenant_id = $1 AND id = $2`, tenant, id, tokenExpiry); err != nil {
			return false, err
		}
		sb.AgentTokenExpiresAt = &tokenExpiry
		if err := recordUsage(ctx, tx, sb, usageStarted); err != nil {
			return false, err
		}
		return true, setState(ctx, tx, sb, stateRunning, "", "")
	})
}

// failSandbox marks a sandbox FAILED. Unless the provider sandbox is known to
// be gone, its deletion is queued in the same transaction.
func (st *store) failSandbox(ctx context.Context, tenant, id, msg, kind string, providerGone bool, grace time.Duration) (sandboxRow, bool, error) {
	return st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		switch sb.State {
		case statePending, stateProvisioning, stateRunning:
		default:
			return false, nil
		}
		if sb.ProviderSandboxID != "" && !providerGone {
			if _, err := queueCleanup(ctx, tx, tenant, sb.ConnectionID, sb.ProviderSandboxID, id, "sandbox failed: "+kind, grace); err != nil {
				return false, err
			}
		}
		if sb.State == stateRunning {
			if err := recordUsage(ctx, tx, sb, usageDeleted); err != nil {
				return false, err
			}
		}
		return true, setState(ctx, tx, sb, stateFailed, msg, kind)
	})
}

// deleteLocked marks a locked sandbox DELETED, ends its usage and queues the
// provider delete. It is a no-op on a sandbox that is already DELETED.
func deleteLocked(ctx context.Context, tx pgx.Tx, sb *sandboxRow, grace time.Duration) error {
	if sb.State == stateDeleted {
		return nil
	}
	// A FAILED sandbox either has its delete queued already or is gone.
	if sb.ProviderSandboxID != "" && sb.State != stateFailed {
		if _, err := queueCleanup(ctx, tx, sb.TenantID, sb.ConnectionID, sb.ProviderSandboxID, sb.ID, "sandbox deleted", grace); err != nil {
			return err
		}
	}
	if sb.State == stateRunning || sb.State == stateStopped {
		if err := recordUsage(ctx, tx, sb, usageDeleted); err != nil {
			return err
		}
	}
	return setState(ctx, tx, sb, stateDeleted, sb.Error, sb.ErrorKind)
}

// deleteSandbox marks a sandbox DELETED; see deleteLocked. With visibleOnly,
// unassigned pool sandboxes count as missing.
func (st *store) deleteSandbox(ctx context.Context, tenant, id string, visibleOnly bool, grace time.Duration) (sandboxRow, error) {
	row, _, err := st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		if visibleOnly && sb.Unassigned {
			return false, errNotFound
		}
		return true, deleteLocked(ctx, tx, sb, grace)
	})
	return row, err
}

// expireSandbox deletes a sandbox that is past its expiry. It reports false
// when the sandbox was already deleted (by another replica, say) or failed.
func (st *store) expireSandbox(ctx context.Context, tenant, id string, grace time.Duration) (bool, error) {
	_, applied, err := st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		if sb.State == stateDeleted || sb.State == stateFailed || sb.ExpiresAt == nil {
			return false, nil
		}
		return true, deleteLocked(ctx, tx, sb, grace)
	})
	return applied, err
}

// retireIfUnassigned deletes a pooled sandbox unless it was claimed meanwhile.
func (st *store) retireIfUnassigned(ctx context.Context, tenant, id string, grace time.Duration) (sandboxRow, bool, error) {
	return st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		if !sb.Unassigned || sb.State == stateDeleted {
			return false, nil
		}
		return true, deleteLocked(ctx, tx, sb, grace)
	})
}

// stopSandbox marks a RUNNING sandbox STOPPED and pauses its usage.
func (st *store) stopSandbox(ctx context.Context, tenant, id string) (sandboxRow, bool, error) {
	return st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		if sb.State != stateRunning {
			return false, nil
		}
		if err := recordUsage(ctx, tx, sb, usageStopped); err != nil {
			return false, err
		}
		return true, setState(ctx, tx, sb, stateStopped, "", "")
	})
}

// restartSandbox marks a STOPPED sandbox RUNNING and resumes its usage.
// tokenExpiry is when the agent token it was restarted with expires.
func (st *store) restartSandbox(ctx context.Context, tenant, id string, tokenExpiry time.Time) (sandboxRow, bool, error) {
	return st.transition(ctx, tenant, id, func(tx pgx.Tx, sb *sandboxRow) (bool, error) {
		if sb.State != stateStopped {
			return false, nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sandboxes SET checked_at = now(), agent_token_expires_at = $3, token_renew_attempt_at = NULL
			WHERE tenant_id = $1 AND id = $2`, tenant, id, tokenExpiry); err != nil {
			return false, err
		}
		sb.AgentTokenExpiresAt = &tokenExpiry
		if err := recordUsage(ctx, tx, sb, usageStarted); err != nil {
			return false, err
		}
		return true, setState(ctx, tx, sb, stateRunning, "", "")
	})
}

// acquireLease takes the per-sandbox operation lease used by stop, start,
// snapshot and the agent restart of token renewal. The lease expires on its
// own if the holder dies. It returns the holder token releaseLease needs, or
// "" when another holder has the lease.
func (st *store) acquireLease(ctx context.Context, tenant, id string, d time.Duration) (string, error) {
	holder := randomText(24)
	tag, err := st.db.Exec(ctx, `
		UPDATE sandboxes SET lease_until = now() + make_interval(secs => $3), lease_token = $4
		WHERE tenant_id = $1 AND id = $2 AND (lease_until IS NULL OR lease_until < now())`, tenant, id, d.Seconds(), holder)
	if err != nil || tag.RowsAffected() != 1 {
		return "", err
	}
	return holder, nil
}

// releaseLease gives the lease up, but only while holder still has it: a
// holder that outlived its lease must not end the next holder's.
func (st *store) releaseLease(ctx context.Context, tenant, id, holder string) error {
	_, err := st.db.Exec(ctx, `
		UPDATE sandboxes SET lease_until = NULL, lease_token = NULL
		WHERE tenant_id = $1 AND id = $2 AND lease_token = $3`, tenant, id, holder)
	return err
}

// ---------------------------------------------------------------------------
// Pools
// ---------------------------------------------------------------------------

type poolRow struct {
	ID            string
	TenantID      string
	Name          string
	ConnectionID  string
	Image         string
	CPU           float64
	MemoryMB      int32
	DiskGB        int32
	GPU           string
	Region        string
	Size          int32
	MaxAgeSeconds int64
}

// sameSpec reports whether sandboxes warmed for o are still right for p.
func (p *poolRow) sameSpec(o *poolRow) bool {
	return p.ConnectionID == o.ConnectionID && p.Image == o.Image && p.CPU == o.CPU && p.MemoryMB == o.MemoryMB &&
		p.DiskGB == o.DiskGB && p.GPU == o.GPU && p.Region == o.Region
}

const poolCols = `id, tenant_id, name, connection_id, image, cpu, memory_mb, disk_gb, gpu, region, size, max_age_seconds`

func scanPool(row pgx.Row) (poolRow, error) {
	var p poolRow
	err := row.Scan(&p.ID, &p.TenantID, &p.Name, &p.ConnectionID, &p.Image, &p.CPU, &p.MemoryMB, &p.DiskGB, &p.GPU, &p.Region, &p.Size, &p.MaxAgeSeconds)
	return p, noRows(err)
}

func collectPools(rows pgx.Rows, err error) ([]poolRow, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (poolRow, error) { return scanPool(r) })
}

// retireUnassigned deletes the not-yet-claimed sandboxes of a pool. Locking
// them first means a concurrent claim either got the sandbox before us or
// does not see it any more.
func retireUnassigned(ctx context.Context, tx pgx.Tx, tenant, poolID string, grace time.Duration) ([]sandboxRow, error) {
	rows, err := collectSandboxes(tx.Query(ctx, `
		SELECT `+sandboxCols+` FROM sandboxes
		WHERE tenant_id = $1 AND pool_id = $2 AND unassigned AND state IN ('pending', 'provisioning', 'running', 'stopped')
		FOR UPDATE`, tenant, poolID))
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if err := deleteLocked(ctx, tx, &rows[i], grace); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// trimUnassigned retires the unclaimed sandboxes of a pool beyond size. Ready
// sandboxes are kept before ones still warming up, older before newer, and a
// sandbox reserved by a claim in progress is left to that claim.
func trimUnassigned(ctx context.Context, tx pgx.Tx, tenant, poolID string, size int32, grace time.Duration) ([]sandboxRow, error) {
	rows, err := collectSandboxes(tx.Query(ctx, `
		SELECT `+sandboxCols+` FROM sandboxes
		WHERE tenant_id = $1 AND pool_id = $2 AND unassigned AND state IN ('pending', 'provisioning', 'running', 'stopped')
		  AND (reserved_until IS NULL OR reserved_until < now())
		ORDER BY (state = 'running') DESC, created_at, id
		OFFSET $3
		FOR UPDATE`, tenant, poolID, size))
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if err := deleteLocked(ctx, tx, &rows[i], grace); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// putPool creates or replaces a pool. When the sandbox spec changed, the
// sandboxes warmed for the old spec are retired; when the size shrank, the
// sandboxes beyond it are. Both are returned.
func (st *store) putPool(ctx context.Context, p poolRow, grace time.Duration) (row poolRow, retired []sandboxRow, err error) {
	err = st.tx(ctx, func(tx pgx.Tx) error {
		old, err := scanPool(tx.QueryRow(ctx, `SELECT `+poolCols+` FROM pools WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, p.TenantID, p.Name))
		switch {
		case err == errNotFound:
		case err != nil:
			return err
		case !old.sameSpec(&p):
			if retired, err = retireUnassigned(ctx, tx, p.TenantID, old.ID, grace); err != nil {
				return err
			}
		}
		row, err = scanPool(tx.QueryRow(ctx, `
			INSERT INTO pools (id, tenant_id, name, connection_id, image, cpu, memory_mb, disk_gb, gpu, region, size, max_age_seconds)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (tenant_id, name) DO UPDATE
			SET connection_id = EXCLUDED.connection_id, image = EXCLUDED.image, cpu = EXCLUDED.cpu, memory_mb = EXCLUDED.memory_mb,
			    disk_gb = EXCLUDED.disk_gb, gpu = EXCLUDED.gpu, region = EXCLUDED.region, size = EXCLUDED.size,
			    max_age_seconds = EXCLUDED.max_age_seconds, next_refill_at = NULL, updated_at = now()
			RETURNING `+poolCols,
			p.ID, p.TenantID, p.Name, p.ConnectionID, p.Image, p.CPU, p.MemoryMB, p.DiskGB, p.GPU, p.Region, p.Size, p.MaxAgeSeconds))
		if err != nil {
			return err
		}
		trimmed, err := trimUnassigned(ctx, tx, row.TenantID, row.ID, row.Size, grace)
		retired = append(retired, trimmed...)
		return err
	})
	return row, retired, err
}

func (st *store) listPools(ctx context.Context, tenant string) ([]poolRow, error) {
	return collectPools(st.db.Query(ctx, `SELECT `+poolCols+` FROM pools WHERE tenant_id = $1 ORDER BY name`, tenant))
}

func (st *store) pool(ctx context.Context, tenant, name string) (poolRow, error) {
	return scanPool(st.db.QueryRow(ctx, `SELECT `+poolCols+` FROM pools WHERE tenant_id = $1 AND name = $2`, tenant, name))
}

// poolReady counts, per pool ID, the sandboxes that can be claimed now.
func (st *store) poolReady(ctx context.Context, tenant string) (map[string]int32, error) {
	rows, err := st.db.Query(ctx, `
		SELECT pool_id, count(*)::integer FROM sandboxes
		WHERE tenant_id = $1 AND unassigned AND state = 'running' AND pool_id IS NOT NULL
		GROUP BY pool_id`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int32{}
	for rows.Next() {
		var id string
		var n int32
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// deletePool removes a pool and retires its unclaimed sandboxes. Sandboxes
// already handed out keep running.
func (st *store) deletePool(ctx context.Context, tenant, name string, grace time.Duration) (retired []sandboxRow, err error) {
	err = st.tx(ctx, func(tx pgx.Tx) error {
		p, err := scanPool(tx.QueryRow(ctx, `SELECT `+poolCols+` FROM pools WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, tenant, name))
		if err != nil {
			return err
		}
		if retired, err = retireUnassigned(ctx, tx, tenant, p.ID, grace); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM pools WHERE tenant_id = $1 AND id = $2`, tenant, p.ID)
		return err
	})
	return retired, err
}

// poolReservation is how long a create may check a reserved pool sandbox
// before other claims may take it again.
const poolReservation = time.Minute

// reservePooled sets one ready sandbox of a pool aside for a create that
// still has to check it, or returns errNotFound when none is ready. The
// sandbox stays unassigned, so the tenant does not see it and it carries no
// idempotency key yet; other claims skip it until the reservation lapses.
// SKIP LOCKED makes concurrent claims take different sandboxes instead of
// queueing on the same one.
func (st *store) reservePooled(ctx context.Context, tenant, poolID string) (sandboxRow, error) {
	return scanSandbox(st.db.QueryRow(ctx, `
		UPDATE sandboxes SET reserved_until = now() + make_interval(secs => $3)
		WHERE id = (
		    SELECT id FROM sandboxes
		    WHERE tenant_id = $1 AND pool_id = $2 AND unassigned AND state = 'running'
		      AND (reserved_until IS NULL OR reserved_until < now())
		    ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING `+sandboxCols, tenant, poolID, poolReservation.Seconds()))
}

// claimReserved hands a reserved pool sandbox to the caller. It returns
// errNotFound when the sandbox was retired, failed or claimed meanwhile, and
// a unique violation, claiming nothing, when the idempotency key is taken.
func (st *store) claimReserved(ctx context.Context, tenant, id string, key *string, labels map[string]string, lifetime time.Duration) (sandboxRow, error) {
	if labels == nil {
		labels = map[string]string{}
	}
	return scanSandbox(st.db.QueryRow(ctx, `
		UPDATE sandboxes
		SET unassigned = false, reserved_until = NULL, claimed_at = now(), idempotency_key = $3, labels = $4,
		    lifetime_seconds = $5::bigint,
		    expires_at = CASE WHEN $5::bigint > 0 THEN now() + make_interval(secs => $5::bigint) END,
		    updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND unassigned AND state = 'running'
		RETURNING `+sandboxCols, tenant, id, key, labels, int64(lifetime.Seconds())))
}

// releaseReserved returns a reserved pool sandbox to the pool unused.
func (st *store) releaseReserved(ctx context.Context, tenant, id string) error {
	_, err := st.db.Exec(ctx, `UPDATE sandboxes SET reserved_until = NULL WHERE tenant_id = $1 AND id = $2 AND unassigned`, tenant, id)
	return err
}

// setPoolBackoff pauses refilling a pool after a failed warm-up.
func (st *store) setPoolBackoff(ctx context.Context, tenant, poolID string, d time.Duration) error {
	_, err := st.db.Exec(ctx, `UPDATE pools SET next_refill_at = now() + make_interval(secs => $3) WHERE tenant_id = $1 AND id = $2`, tenant, poolID, d.Seconds())
	return err
}

// planRefills inserts PENDING sandboxes for every pool that is short, at most
// burst per pool, and returns them with their pool. The pool row lock plus
// the inserted rows are the reservation: another replica planning at the same
// time skips the locked pool, and afterwards counts the new rows.
//
// room, when set, returns how many sandboxes the tenant may still get
// (-1: no limit); it runs in the same transaction. Pools of suspended
// tenants and of tenants being deleted are not refilled.
func (st *store) planRefills(ctx context.Context, burst int, room func(ctx context.Context, tx pgx.Tx, tenant string) (int, error)) (planned []sandboxRow, pools map[string]poolRow, err error) {
	pools = map[string]poolRow{}
	err = st.tx(ctx, func(tx pgx.Tx) error {
		due, err := collectPools(tx.Query(ctx, `
			SELECT `+poolCols+` FROM pools
			WHERE size > 0 AND (next_refill_at IS NULL OR next_refill_at <= now())
			  AND tenant_id NOT IN (SELECT id FROM tenants WHERE suspended_at IS NOT NULL OR deletion_requested_at IS NOT NULL)
			ORDER BY id FOR UPDATE SKIP LOCKED`))
		if err != nil {
			return err
		}
		for _, p := range due {
			var have int
			if err := tx.QueryRow(ctx, `
				SELECT count(*) FROM sandboxes
				WHERE tenant_id = $1 AND pool_id = $2 AND unassigned AND state IN ('pending', 'provisioning', 'running')`,
				p.TenantID, p.ID).Scan(&have); err != nil {
				return err
			}
			need := min(int(p.Size)-have, burst)
			if room != nil && need > 0 {
				left, err := room(ctx, tx, p.TenantID)
				if err != nil {
					return err
				}
				if left >= 0 {
					need = min(need, left)
				}
			}
			for range max(need, 0) {
				sb := sandboxRow{
					ID: newID("sbx"), TenantID: p.TenantID, Image: p.Image, Region: p.Region,
					CPU: p.CPU, MemoryMB: p.MemoryMB, DiskGB: p.DiskGB, GPU: p.GPU,
					PoolID: &p.ID, PoolName: p.Name, Unassigned: true,
				}
				row, err := scanSandbox(tx.QueryRow(ctx, insertSandboxSQL+` RETURNING `+sandboxCols, insertSandboxArgs(&sb)...))
				if err != nil {
					return err
				}
				planned = append(planned, row)
				pools[p.ID] = p
			}
		}
		return nil
	})
	return planned, pools, err
}

// ---------------------------------------------------------------------------
// Reconciler queries. These run across tenants; every row they return
// carries its tenant ID and all follow-up work is scoped to it.
// ---------------------------------------------------------------------------

// expiredSandboxes lists sandboxes past their expiry that still exist.
func (st *store) expiredSandboxes(ctx context.Context, limit int) ([]sandboxRow, error) {
	return collectSandboxes(st.db.Query(ctx, `
		SELECT `+sandboxCols+` FROM sandboxes
		WHERE expires_at <= now() AND state IN ('pending', 'provisioning', 'running', 'stopped')
		ORDER BY expires_at LIMIT $1`, limit))
}

// stuckSandboxes lists sandboxes whose creation has not settled in time.
func (st *store) stuckSandboxes(ctx context.Context, olderThan time.Duration, limit int) ([]sandboxRow, error) {
	return collectSandboxes(st.db.Query(ctx, `
		SELECT `+sandboxCols+` FROM sandboxes
		WHERE state IN ('pending', 'provisioning') AND created_at < now() - make_interval(secs => $1)
		ORDER BY created_at LIMIT $2`, olderThan.Seconds(), limit))
}

// staleUnassigned lists warm sandboxes that should be replaced: older than
// their pool's max age, or left behind by a deleted pool.
func (st *store) staleUnassigned(ctx context.Context, limit int) ([]sandboxRow, error) {
	return collectSandboxes(st.db.Query(ctx, `
		SELECT `+prefixed("s", sandboxCols)+` FROM sandboxes s LEFT JOIN pools p ON p.id = s.pool_id
		WHERE s.unassigned AND s.state IN ('running', 'stopped')
		  AND (p.id IS NULL OR s.state = 'stopped' OR s.ready_at < now() - make_interval(secs => p.max_age_seconds))
		ORDER BY s.created_at LIMIT $1`, limit))
}

// claimLivenessBatch hands out RUNNING sandboxes that have not been compared
// with their provider for a while, and stamps them so no other replica checks
// the same ones. A sandbox under an operation lease is left out: a stop,
// start or snapshot may change its provider state for a while (docker commit
// pauses the container).
func (st *store) claimLivenessBatch(ctx context.Context, every time.Duration, limit int) ([]sandboxRow, error) {
	return collectSandboxes(st.db.Query(ctx, `
		UPDATE sandboxes SET checked_at = now()
		WHERE id IN (
		    SELECT id FROM sandboxes
		    WHERE state = 'running' AND (checked_at IS NULL OR checked_at < now() - make_interval(secs => $1))
		      AND (lease_until IS NULL OR lease_until < now())
		    ORDER BY checked_at NULLS FIRST LIMIT $2 FOR UPDATE SKIP LOCKED)
		RETURNING `+sandboxCols, every.Seconds(), limit))
}

// claimTokenRenewals hands out RUNNING sandboxes whose agent token expires
// within renewBefore (or is of unknown age) and can still be extended, and
// that have not expired themselves (the reaper deletes those), and stamps
// them so they are not picked again, by any replica, for retryEvery.
func (st *store) claimTokenRenewals(ctx context.Context, renewBefore, retryEvery time.Duration, limit int) ([]sandboxRow, error) {
	return collectSandboxes(st.db.Query(ctx, `
		UPDATE sandboxes SET token_renew_attempt_at = now()
		WHERE id IN (
		    SELECT id FROM sandboxes
		    WHERE state = 'running'
		      AND (expires_at IS NULL OR expires_at > now())
		      AND (agent_token_expires_at IS NULL OR agent_token_expires_at < now() + make_interval(secs => $1))
		      AND (expires_at IS NULL OR agent_token_expires_at IS NULL OR agent_token_expires_at < expires_at)
		      AND (token_renew_attempt_at IS NULL OR token_renew_attempt_at < now() - make_interval(secs => $2))
		    ORDER BY agent_token_expires_at NULLS FIRST LIMIT $3 FOR UPDATE SKIP LOCKED)
		RETURNING `+sandboxCols, renewBefore.Seconds(), retryEvery.Seconds(), limit))
}

// setAgentTokenExpiry records the expiry of the token a running sandbox's
// agent now holds.
func (st *store) setAgentTokenExpiry(ctx context.Context, tenant, id string, expiry time.Time) error {
	_, err := st.db.Exec(ctx, `
		UPDATE sandboxes SET agent_token_expires_at = $3
		WHERE tenant_id = $1 AND id = $2 AND state = 'running'`, tenant, id, expiry)
	return err
}
