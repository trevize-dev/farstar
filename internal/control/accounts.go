package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Suspension and deletion of tenants.
//
// Both are states in the tenants row that every replica's reconciler acts
// on, so they survive restarts, need no particular replica and are safe to
// request again:
//
//   - A suspended tenant's API keys are refused (authInterceptor), its
//     agents, previews and public ports are refused by the relay (the
//     TenantGate), its egress grants by the proxy (grantResolver), its pools
//     are not refilled, and enforceSuspensions stops its running sandboxes,
//     or deletes those whose provider cannot stop. Nothing is deleted;
//     unsuspending makes everything usable again (stopped sandboxes are
//     started by their owner).
//   - A tenant being deleted is refused the same way. processDeletions then
//     deletes its sandboxes through the normal cleanup path, waits until the
//     providers confirmed every delete, revokes its boat grants and removes
//     its rows. A failure leaves the request in place with its error, and
//     the next pass (on any replica) starts again from the top: each step
//     skips what is already done.

// stopBySuspension is the stop reason of sandboxes stopped by a suspension.
const stopBySuspension = "suspended"

// deletionRetry spaces out attempts of a deletion that failed; deletionLease
// is how long one attempt may take before another replica may try.
const (
	deletionRetry = 30 * time.Second
	deletionLease = 10 * time.Minute
)

// enforceSuspensions stops the running sandboxes of suspended tenants.
func (s *Server) enforceSuspensions(ctx context.Context) error {
	rows, err := collectSandboxes(s.store.db.Query(ctx, `
		SELECT `+sandboxCols+` FROM sandboxes
		WHERE state = 'running' AND (lease_until IS NULL OR lease_until < now())
		  AND tenant_id IN (SELECT id FROM tenants WHERE suspended_at IS NOT NULL AND deletion_requested_at IS NULL)
		ORDER BY id LIMIT $1`, reconcileBatch))
	if err != nil {
		return err
	}
	each(rows, func(sb sandboxRow) {
		if sb.Unassigned {
			// A warm-pool sandbox nobody holds: there is nothing to keep.
			if _, applied, err := s.store.retireIfUnassigned(ctx, sb.TenantID, sb.ID, s.tune.cleanupGrace); err == nil && applied {
				s.dropSandbox(ctx, sb.TenantID, sb.ID)
			}
			return
		}
		_, err := s.stopRunning(ctx, sb, stopBySuspension)
		if errors.Is(err, errUnsupported) {
			// The provider cannot stop sandboxes: delete it instead.
			if _, err := s.store.deleteSandbox(ctx, sb.TenantID, sb.ID, false, s.tune.cleanupGrace); err == nil {
				s.log.Info("deleted a sandbox of a suspended tenant: its provider cannot stop it", "sandbox", sb.ID, "tenant", sb.TenantID)
				s.dropSandbox(ctx, sb.TenantID, sb.ID)
			}
			return
		}
		if err != nil {
			s.log.Warn("could not stop a sandbox of a suspended tenant; retrying", "sandbox", sb.ID, "tenant", sb.TenantID, "error", err)
			return
		}
		s.log.Info("stopped a sandbox of a suspended tenant", "sandbox", sb.ID, "tenant", sb.TenantID)
	})
	return nil
}

// processDeletions works on one tenant whose deletion is due.
func (s *Server) processDeletions(ctx context.Context) error {
	var tenant string
	var force bool
	err := s.store.db.QueryRow(ctx, `
		UPDATE tenants SET deletion_lease_until = now() + make_interval(secs => $1)
		WHERE id = (
		    SELECT id FROM tenants
		    WHERE deletion_requested_at IS NOT NULL AND (deletion_lease_until IS NULL OR deletion_lease_until < now())
		    ORDER BY deletion_requested_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id, deletion_force`, deletionLease.Seconds()).Scan(&tenant, &force)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.deleteTenant(ctx, tenant, force); err != nil {
		msg := err.Error()
		if len(msg) > 500 {
			msg = msg[:500]
		}
		s.log.Warn("tenant deletion did not finish; it is retried", "tenant", tenant, "error", err)
		_, uerr := s.store.db.Exec(context.WithoutCancel(ctx), `
			UPDATE tenants SET deletion_error = $2, deletion_lease_until = now() + make_interval(secs => $3) WHERE id = $1`,
			tenant, msg, deletionRetry.Seconds())
		return uerr
	}
	return nil
}

// deleteTenant runs one attempt of a tenant's deletion. Every step can run
// again after a failure of a later one.
func (s *Server) deleteTenant(ctx context.Context, tenant string, force bool) error {
	// 1. Every sandbox is marked deleted and its provider delete queued,
	// in one transaction per sandbox, as DeleteSandbox does.
	ids, err := pgxCollectStrings(s.store.db.Query(ctx, `SELECT id FROM sandboxes WHERE tenant_id = $1 AND state <> 'deleted' ORDER BY id`, tenant))
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.store.deleteSandbox(ctx, tenant, id, false, s.tune.cleanupGrace); err != nil && !errors.Is(err, errNotFound) {
			return fmt.Errorf("mark sandbox %s deleted: %w", id, err)
		}
	}
	// 2. The provider deletes, through the same path as the cleanup loop.
	rows, err := s.store.db.Query(ctx, `SELECT `+cleanupCols+` FROM provider_cleanups WHERE tenant_id = $1 ORDER BY id`, tenant)
	owed, err := pgxCollect(rows, err, scanCleanup)
	if err != nil {
		return err
	}
	var failed []string
	for _, c := range owed {
		if err := s.runCleanup(ctx, c); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", c.ProviderSandboxID, err))
		}
	}
	if len(failed) > 0 && !force {
		return fmt.Errorf("%d provider sandbox deletes failed and are retried (an operator can force the deletion): %s", len(failed), strings.Join(failed, "; "))
	}
	if len(failed) > 0 {
		s.log.Warn("forced tenant deletion leaves provider sandboxes behind", "tenant", tenant, "sandboxes", len(failed))
	}
	// 3. Snapshots at the provider, best effort: they are in the tenant's
	// own provider account, and a failure must not keep the tenant.
	snaps, err := s.store.listSnapshots(ctx, tenant)
	if err != nil {
		return err
	}
	for _, sn := range snaps {
		conn, err := s.openConnection(ctx, tenant, sn.ConnectionID)
		if err == nil {
			err = conn.deleteSnapshot(ctx, sn.ProviderRef)
		}
		if err != nil {
			s.log.Warn("could not delete a snapshot of a deleted tenant at its provider", "tenant", tenant, "snapshot", sn.ID, "error", err)
		}
	}
	// 4. The boat grants, last: the provider deletes above may need them.
	if s.boat != nil {
		if _, err := s.disconnectBoat(ctx, tenant); err != nil {
			return fmt.Errorf("revoke the boat grant: %w", err)
		}
	} else if ids, err := s.store.oauthConnections(ctx, tenant, s.boatName); err == nil && len(ids) > 0 {
		s.log.Warn("sign-in with boat is not configured on this server: the tenant's boat grant is deleted here but not revoked at boat", "tenant", tenant)
	}
	// 5. The rows. Everything tenant-owned goes with the tenant (ON DELETE
	// CASCADE); traffic and rate rows have no foreign key.
	var conns []string
	err = s.store.tx(ctx, func(tx pgx.Tx) error {
		var err error
		if conns, err = pgxCollectStrings(tx.Query(ctx, `SELECT id FROM connections WHERE tenant_id = $1`, tenant)); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM tenant_traffic WHERE tenant_id = $1`,
			`DELETE FROM api_rate_counts WHERE tenant_id = $1`,
			`DELETE FROM provider_cleanups WHERE tenant_id = $1`,
		} {
			if _, err := tx.Exec(ctx, q, tenant); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `DELETE FROM tenants WHERE id = $1 AND deletion_requested_at IS NOT NULL`, tenant)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil // deleted by someone else meanwhile, or the request was withdrawn
		}
		return recordAudit(ctx, tx, AuditEvent{Actor: actorSystem, Action: AuditDeleted, TenantID: tenant,
			Detail: map[string]string{"sandboxes": fmt.Sprint(len(ids)), "forced": fmt.Sprint(force && len(failed) > 0)}})
	})
	if err != nil {
		return fmt.Errorf("remove the rows: %w", err)
	}
	for _, id := range conns {
		s.drivers.forget(id)
	}
	if s.gate != nil {
		s.gate.forget(tenant)
	}
	s.log.Info("tenant deleted", "tenant", tenant, "sandboxes", len(ids))
	return nil
}

func pgxCollectStrings(rows pgx.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func pgxCollect[T any](rows pgx.Rows, err error, scan func(pgx.Row) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (T, error) { return scan(r) })
}

// requestDeletion queues a tenant's deletion. It reports false when the
// tenant does not exist.
// ev names who asked (Actor) and may add a Target and details; it is
// recorded in the same transaction when q is one.
func requestDeletion(ctx context.Context, q querier, tenant string, force bool, ev AuditEvent) (bool, error) {
	tag, err := q.Exec(ctx, `
		UPDATE tenants SET deletion_requested_at = COALESCE(deletion_requested_at, now()),
		       deletion_lease_until = NULL, deletion_error = '', deletion_force = deletion_force OR $2
		WHERE id = $1`, tenant, force)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if ev.Detail == nil {
		ev.Detail = map[string]string{}
	}
	if force {
		ev.Detail["force"] = "true"
	}
	ev.Action, ev.TenantID = AuditDeleteRequested, tenant
	return true, recordAudit(ctx, q, ev)
}

// accountState is what the API-key check needs to know of a tenant.
type accountState struct {
	Tenant    string
	Suspended bool
	Reason    string
	Deleting  bool
	Limits    Limits
	// Identity is set for tenants made by sign-in.
	Identity bool
}

// accountByKeyHash resolves an API key to its tenant and the tenant's state.
func (s *Server) accountByKeyHash(ctx context.Context, keyHash []byte) (accountState, error) {
	var a accountState
	var raw []byte
	err := s.store.db.QueryRow(ctx, `
		SELECT t.id, t.suspended_at IS NOT NULL, t.suspended_reason, t.deletion_requested_at IS NOT NULL, t.limits,
		       EXISTS (SELECT 1 FROM tenant_identities i WHERE i.tenant_id = t.id)
		FROM api_keys k JOIN tenants t ON t.id = k.tenant_id WHERE k.key_hash = $1`, keyHash).
		Scan(&a.Tenant, &a.Suspended, &a.Reason, &a.Deleting, &raw, &a.Identity)
	if err != nil {
		return a, noRows(err)
	}
	a.Limits = mergeLimits(s.serverLimits(), decodeOverrides(raw))
	return a, nil
}

// refusal is why a tenant's API key is refused, or "".
func (a *accountState) refusal() string {
	switch {
	case a.Deleting:
		return "this account is being deleted"
	case a.Suspended:
		return suspendedMessage(a.Reason)
	}
	return ""
}
