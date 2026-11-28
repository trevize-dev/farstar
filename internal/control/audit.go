package control

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

// The audit trail: operator and account actions, in audit_events. A record
// names who acted, what they did, the tenant and the object, and a few
// details. It never holds a secret, an API key, a token or a code: details
// are chosen by the code below, never copied from a request.

// Audit actions.
const (
	AuditSignIn          = "account.sign_in"
	AuditAPIKeyCreated   = "api_key.created"
	AuditAPIKeyRevoked   = "api_key.revoked"
	AuditDeleteRequested = "account.deletion_requested"
	AuditDeleted         = "account.deleted"
	AuditSuspended       = "account.suspended"
	AuditUnsuspended     = "account.unsuspended"
	AuditLimitsSet       = "limits.set"
	AuditLimitsCleared   = "limits.cleared"
	AuditTakedownPort    = "takedown.public_port"
	AuditTakedownSandbox = "takedown.sandbox"
)

// Actors other than an operator ("operator:<name>").
const (
	actorSystem = "system"
)

func actorTenant(tenant string) string { return "tenant:" + tenant }

// AuditEvent is one record of the trail.
type AuditEvent struct {
	ID       int64
	At       time.Time
	Actor    string
	Action   string
	TenantID string
	Target   string
	Detail   map[string]string
}

func recordAudit(ctx context.Context, q querier, ev AuditEvent) error {
	detail := ev.Detail
	if detail == nil {
		detail = map[string]string{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO audit_events (actor, action, tenant_id, target, detail) VALUES ($1, $2, $3, $4, $5)`,
		ev.Actor, ev.Action, ev.TenantID, ev.Target, raw)
	return err
}

// audit records an event and logs a failure: the action itself has
// happened, so a lost record must not fail it.
func (s *Server) audit(ctx context.Context, ev AuditEvent) {
	if err := recordAudit(context.WithoutCancel(ctx), s.store.db, ev); err != nil {
		s.log.Error("could not write an audit record", "action", ev.Action, "tenant", ev.TenantID, "error", err)
	}
}

// AuditFilter selects records for listAudit.
type AuditFilter struct {
	// Tenant, when set, keeps the records of one tenant.
	Tenant string
	// Since, when set, keeps records at or after it.
	Since time.Time
	// Limit bounds the records returned, newest first; 0 means 100.
	Limit int
}

func listAudit(ctx context.Context, q querier, f AuditFilter) ([]AuditEvent, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	var since *time.Time
	if !f.Since.IsZero() {
		since = &f.Since
	}
	rows, err := q.Query(ctx, `
		SELECT id, at, actor, action, tenant_id, target, detail FROM audit_events
		WHERE ($1 = '' OR tenant_id = $1) AND ($2::timestamptz IS NULL OR at >= $2)
		ORDER BY at DESC, id DESC LIMIT $3`, f.Tenant, since, f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AuditEvent, error) {
		var ev AuditEvent
		var raw []byte
		if err := r.Scan(&ev.ID, &ev.At, &ev.Actor, &ev.Action, &ev.TenantID, &ev.Target, &raw); err != nil {
			return ev, err
		}
		_ = json.Unmarshal(raw, &ev.Detail)
		return ev, nil
	})
}
