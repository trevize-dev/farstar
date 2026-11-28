package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"farstar.sh/farstar/internal/relay"
)

// Admin is what the operator commands of "farstar server" use. It talks to
// the database directly and never to a provider: work that needs a provider
// (stopping the sandboxes of a suspended tenant, deleting a tenant's
// sandboxes) is recorded here and done by the reconciler of every running
// control plane within seconds.
type Admin struct {
	db     *pgxpool.Pool
	st     *store
	limits Limits
}

// AdminConfig configures OpenAdmin.
type AdminConfig struct {
	DatabaseURL string
	// Limits are the server-wide defaults, for showing effective limits;
	// they should match the control plane's. Nil means the built-in ones.
	Limits Limits
}

// ErrNoTenant is returned for a tenant reference that matches none.
var ErrNoTenant = errors.New("no such tenant")

// OpenAdmin connects to the database. It applies no migrations: the
// control plane does that when it starts.
func OpenAdmin(ctx context.Context, cfg AdminConfig) (*Admin, error) {
	db, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("control: database: %w", err)
	}
	var ok bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('audit_events') IS NOT NULL`).Scan(&ok); err != nil {
		db.Close()
		return nil, fmt.Errorf("control: database: %w", err)
	}
	if !ok {
		db.Close()
		return nil, errors.New("control: the database has not been migrated to this release yet; start a control plane of this release once")
	}
	return &Admin{db: db, st: &store{db: db}, limits: mergeLimits(defaultLimits, cfg.Limits)}, nil
}

// Close closes the database pool.
func (a *Admin) Close() { a.db.Close() }

// OperatorActor names an operator in the audit trail.
func OperatorActor(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "unknown"
	}
	return "operator:" + name
}

// TenantInfo is an operator's view of a tenant.
type TenantInfo struct {
	ID        string
	Name      string
	Identity  string // "boat:<account ID>" for a tenant made by sign-in
	Display   string // the identity's display name
	CreatedAt time.Time

	SuspendedAt         *time.Time
	SuspendedReason     string
	DeletionRequestedAt *time.Time
	DeletionError       string

	RunningSandboxes int64
	Sandboxes        int64 // not deleted
	Sessions         int64 // not ended
	Environments     int64
	Secrets          int64
	SecretStores     int64
	Connections      int64
	APIKeys          int64
	PublicPorts      int64

	// Recent usage: sandbox time in the last 30 days and traffic today
	// and this month (UTC).
	SandboxSeconds30d  float64
	RelayBytesToday    int64
	RelayBytesMonth    int64
	EgressBytesToday   int64
	EgressBytesMonth   int64
	SandboxesLastHour  int64
	Overrides          Limits
	Effective          Limits
	LastAuditAt        *time.Time
	LastAuditAction    string
	PendingProviderDel int64
}

const tenantInfoSQL = `
	SELECT t.id, t.name, COALESCE(i.issuer || ':' || i.account_id, ''), COALESCE(i.display_name, ''), t.created_at,
	       t.suspended_at, t.suspended_reason, t.deletion_requested_at, t.deletion_error, t.limits,
	       (SELECT count(*) FROM sandboxes WHERE tenant_id = t.id AND state IN ('pending', 'provisioning', 'running')),
	       (SELECT count(*) FROM sandboxes WHERE tenant_id = t.id AND state <> 'deleted'),
	       (SELECT count(*) FROM sessions WHERE tenant_id = t.id AND ended_at IS NULL),
	       (SELECT count(*) FROM environments WHERE tenant_id = t.id),
	       (SELECT count(*) FROM secrets WHERE tenant_id = t.id),
	       (SELECT count(*) FROM secret_stores WHERE tenant_id = t.id),
	       (SELECT count(*) FROM connections WHERE tenant_id = t.id),
	       (SELECT count(*) FROM api_keys WHERE tenant_id = t.id),
	       (SELECT count(*) FROM public_ports p JOIN sandboxes s ON s.id = p.sandbox_id WHERE p.tenant_id = t.id AND s.state <> 'deleted'),
	       COALESCE((SELECT sum(bytes) FROM tenant_traffic WHERE tenant_id = t.id AND kind = 'relay' AND day = $1::date), 0)::bigint,
	       COALESCE((SELECT sum(bytes) FROM tenant_traffic WHERE tenant_id = t.id AND kind = 'relay' AND day >= $2::date), 0)::bigint,
	       COALESCE((SELECT sum(bytes) FROM tenant_traffic WHERE tenant_id = t.id AND kind = 'egress' AND day = $1::date), 0)::bigint,
	       COALESCE((SELECT sum(bytes) FROM tenant_traffic WHERE tenant_id = t.id AND kind = 'egress' AND day >= $2::date), 0)::bigint,
	       (SELECT count(*) FROM provider_cleanups WHERE tenant_id = t.id)
	FROM tenants t
	LEFT JOIN LATERAL (SELECT issuer, account_id, display_name FROM tenant_identities WHERE tenant_id = t.id ORDER BY created_at LIMIT 1) i ON true`

func (a *Admin) scanTenant(row pgx.Row) (TenantInfo, error) {
	var t TenantInfo
	var raw []byte
	err := row.Scan(&t.ID, &t.Name, &t.Identity, &t.Display, &t.CreatedAt,
		&t.SuspendedAt, &t.SuspendedReason, &t.DeletionRequestedAt, &t.DeletionError, &raw,
		&t.RunningSandboxes, &t.Sandboxes, &t.Sessions, &t.Environments, &t.Secrets, &t.SecretStores,
		&t.Connections, &t.APIKeys, &t.PublicPorts,
		&t.RelayBytesToday, &t.RelayBytesMonth, &t.EgressBytesToday, &t.EgressBytesMonth, &t.PendingProviderDel)
	if err != nil {
		return t, noRows(err)
	}
	t.Overrides = decodeOverrides(raw)
	t.Effective = mergeLimits(a.limits, t.Overrides)
	return t, nil
}

func periodDates(now time.Time) (day, month string) {
	now = now.UTC()
	return now.Format(time.DateOnly), time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
}

// ListTenants lists every tenant, newest first.
func (a *Admin) ListTenants(ctx context.Context) ([]TenantInfo, error) {
	day, month := periodDates(time.Now())
	rows, err := a.db.Query(ctx, tenantInfoSQL+` ORDER BY t.created_at DESC, t.id`, day, month)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TenantInfo, error) { return a.scanTenant(r) })
	if err != nil {
		return nil, err
	}
	for i := range out {
		if err := a.addUsage(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *Admin) addUsage(ctx context.Context, t *TenantInfo) error {
	now := time.Now()
	usage, err := a.st.usage(ctx, t.ID, now.Add(-30*24*time.Hour), now)
	if err != nil {
		return err
	}
	for _, u := range usage {
		t.SandboxSeconds30d += u.Seconds
	}
	return a.db.QueryRow(ctx, limitCounts[LimitSandboxesPerHour], t.ID).Scan(&t.SandboxesLastHour)
}

// resolveTenant finds a tenant by ID, name, identity ("boat:<account>") or
// identity account ID.
func (a *Admin) resolveTenant(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ErrNoTenant
	}
	ids, err := pgxCollectStrings(a.db.Query(ctx, `
		SELECT DISTINCT t.id FROM tenants t LEFT JOIN tenant_identities i ON i.tenant_id = t.id
		WHERE t.id = $1 OR t.name = $1 OR i.account_id = $1 OR i.issuer || ':' || i.account_id = $1
		LIMIT 2`, ref))
	if err != nil {
		return "", err
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("%w: %q", ErrNoTenant, ref)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("%q matches more than one tenant; use the tenant ID", ref)
}

// Tenant returns one tenant.
func (a *Admin) Tenant(ctx context.Context, ref string) (TenantInfo, error) {
	id, err := a.resolveTenant(ctx, ref)
	if err != nil {
		return TenantInfo{}, err
	}
	day, month := periodDates(time.Now())
	t, err := a.scanTenant(a.db.QueryRow(ctx, tenantInfoSQL+` WHERE t.id = $3`, day, month, id))
	if errors.Is(err, errNotFound) {
		return t, fmt.Errorf("%w: %q", ErrNoTenant, ref)
	}
	if err != nil {
		return t, err
	}
	if err := a.addUsage(ctx, &t); err != nil {
		return t, err
	}
	var at time.Time
	var action string
	if err := a.db.QueryRow(ctx, `SELECT at, action FROM audit_events WHERE tenant_id = $1 ORDER BY at DESC, id DESC LIMIT 1`, id).Scan(&at, &action); err == nil {
		t.LastAuditAt, t.LastAuditAction = &at, action
	}
	return t, nil
}

// TenantExists reports whether a tenant ID still exists.
func (a *Admin) TenantExists(ctx context.Context, id string) (exists bool, deletionError string, err error) {
	err = a.db.QueryRow(ctx, `SELECT deletion_error FROM tenants WHERE id = $1`, id).Scan(&deletionError)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	return err == nil, deletionError, err
}

// SetLimits sets limit overrides of a tenant; other overrides stay.
func (a *Admin) SetLimits(ctx context.Context, ref string, set Limits, actor string) (TenantInfo, error) {
	id, err := a.resolveTenant(ctx, ref)
	if err != nil {
		return TenantInfo{}, err
	}
	m := map[string]int64{}
	detail := map[string]string{}
	for k, v := range set {
		if !KnownLimit(string(k)) || v < 0 {
			return TenantInfo{}, fmt.Errorf("unknown limit %q", k)
		}
		m[string(k)] = v
		detail[string(k)] = strconv.FormatInt(v, 10)
	}
	raw, _ := json.Marshal(m)
	err = a.st.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE tenants SET limits = limits || $2::jsonb WHERE id = $1`, id, raw); err != nil {
			return err
		}
		return recordAudit(ctx, tx, AuditEvent{Actor: actor, Action: AuditLimitsSet, TenantID: id, Detail: detail})
	})
	if err != nil {
		return TenantInfo{}, err
	}
	return a.Tenant(ctx, id)
}

// ClearLimits removes overrides of a tenant, so the defaults apply again;
// no names removes every override.
func (a *Admin) ClearLimits(ctx context.Context, ref string, names []Limit, actor string) (TenantInfo, error) {
	id, err := a.resolveTenant(ctx, ref)
	if err != nil {
		return TenantInfo{}, err
	}
	keys := make([]string, 0, len(names))
	for _, n := range names {
		if !KnownLimit(string(n)) {
			return TenantInfo{}, fmt.Errorf("unknown limit %q", n)
		}
		keys = append(keys, string(n))
	}
	err = a.st.tx(ctx, func(tx pgx.Tx) error {
		var err error
		if len(keys) == 0 {
			_, err = tx.Exec(ctx, `UPDATE tenants SET limits = '{}' WHERE id = $1`, id)
		} else {
			_, err = tx.Exec(ctx, `UPDATE tenants SET limits = limits - $2::text[] WHERE id = $1`, id, keys)
		}
		if err != nil {
			return err
		}
		detail := map[string]string{"limits": "all"}
		if len(keys) > 0 {
			detail["limits"] = strings.Join(keys, ",")
		}
		return recordAudit(ctx, tx, AuditEvent{Actor: actor, Action: AuditLimitsCleared, TenantID: id, Detail: detail})
	})
	if err != nil {
		return TenantInfo{}, err
	}
	return a.Tenant(ctx, id)
}

// Suspend suspends a tenant. Its keys, agents, previews, public ports and
// egress grants are refused at once (within the relay's and proxy's
// few-second caches), and running control planes stop its sandboxes.
// Suspending a suspended tenant replaces the reason.
func (a *Admin) Suspend(ctx context.Context, ref, reason, actor string) (TenantInfo, error) {
	id, err := a.resolveTenant(ctx, ref)
	if err != nil {
		return TenantInfo{}, err
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > 300 {
		return TenantInfo{}, errors.New("the reason is longer than 300 characters")
	}
	err = a.st.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE tenants SET suspended_at = COALESCE(suspended_at, now()), suspended_reason = $2 WHERE id = $1`, id, reason); err != nil {
			return err
		}
		return recordAudit(ctx, tx, AuditEvent{Actor: actor, Action: AuditSuspended, TenantID: id, Detail: map[string]string{"reason": reason}})
	})
	if err != nil {
		return TenantInfo{}, err
	}
	return a.Tenant(ctx, id)
}

// Unsuspend lifts a suspension. Stopped sandboxes stay stopped until their
// owner starts them.
func (a *Admin) Unsuspend(ctx context.Context, ref, actor string) (TenantInfo, error) {
	id, err := a.resolveTenant(ctx, ref)
	if err != nil {
		return TenantInfo{}, err
	}
	err = a.st.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE tenants SET suspended_at = NULL, suspended_reason = '' WHERE id = $1`, id); err != nil {
			return err
		}
		return recordAudit(ctx, tx, AuditEvent{Actor: actor, Action: AuditUnsuspended, TenantID: id})
	})
	if err != nil {
		return TenantInfo{}, err
	}
	return a.Tenant(ctx, id)
}

// RequestDeletion queues a tenant's deletion and returns its ID. Running
// control planes do it (processDeletions). Requesting it again after a
// failure clears the error and retries at once. force lets the rows go even
// when provider deletes keep failing.
func (a *Admin) RequestDeletion(ctx context.Context, ref string, force bool, actor string) (string, error) {
	id, err := a.resolveTenant(ctx, ref)
	if err != nil {
		return "", err
	}
	err = a.st.tx(ctx, func(tx pgx.Tx) error {
		ok, err := requestDeletion(ctx, tx, id, force, AuditEvent{Actor: actor})
		if err == nil && !ok {
			return fmt.Errorf("%w: %q", ErrNoTenant, ref)
		}
		return err
	})
	return id, err
}

// Takedown is what a takedown removed.
type Takedown struct {
	TenantID  string
	SandboxID string
	Label     string // the public port's label, for a port takedown
	Port      int
}

// hostLabel reduces a URL, a hostname or a label to its first DNS label.
func hostLabel(ref string) string {
	ref = strings.TrimSpace(strings.ToLower(ref))
	if u, err := url.Parse(ref); err == nil && u.Host != "" {
		ref = u.Hostname()
	}
	if i := strings.IndexAny(ref, "/:"); i >= 0 {
		ref = ref[:i]
	}
	label, _, _ := strings.Cut(ref, ".")
	return label
}

// TakedownPublicPort unpublishes a public port, given its label, hostname
// or URL. Relays stop serving it within their cache time (5 seconds). The
// tenant can publish the port again under a new label; suspend the tenant
// to stop that.
func (a *Admin) TakedownPublicPort(ctx context.Context, ref, reason, actor string) (Takedown, error) {
	label := hostLabel(ref)
	if !relay.ValidPublicLabel(label) {
		return Takedown{}, fmt.Errorf("%q is not a public port label or hostname (pp... followed by 26 characters)", ref)
	}
	var t Takedown
	err := a.st.tx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `DELETE FROM public_ports WHERE label = $1 RETURNING tenant_id, sandbox_id, port, label`, label).
			Scan(&t.TenantID, &t.SandboxID, &t.Port, &t.Label)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no public port %s", label)
		}
		if err != nil {
			return err
		}
		return recordAudit(ctx, tx, AuditEvent{Actor: actor, Action: AuditTakedownPort, TenantID: t.TenantID, Target: label,
			Detail: map[string]string{"sandbox": t.SandboxID, "port": strconv.Itoa(t.Port), "reason": reason}})
	})
	return t, err
}

// TakedownSandbox deletes a sandbox, given its ID, a public port label or
// hostname, or a preview hostname ("<port>-<sandbox>.<domain>"). The row is
// marked deleted and the provider delete queued in one transaction; running
// control planes delete it at the provider within seconds. Its public ports
// and previews stop at once.
func (a *Admin) TakedownSandbox(ctx context.Context, ref, reason, actor string) (Takedown, error) {
	var t Takedown
	label := hostLabel(ref)
	var id string
	switch {
	case relay.ValidPublicLabel(label):
		if err := a.db.QueryRow(ctx, `SELECT sandbox_id FROM public_ports WHERE label = $1`, label).Scan(&id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return t, fmt.Errorf("no public port %s", label)
			}
			return t, err
		}
		t.Label = label
	case strings.Contains(label, "-"):
		_, sb, _ := strings.Cut(label, "-")
		id = sb
	default:
		id = strings.TrimSpace(ref)
	}
	if !relay.ValidSandboxID(id) {
		return t, fmt.Errorf("%q is not a sandbox ID, public port or preview hostname", ref)
	}
	var tenant string
	if err := a.db.QueryRow(ctx, `SELECT tenant_id FROM sandboxes WHERE id = $1`, id).Scan(&tenant); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return t, fmt.Errorf("no sandbox %s", id)
		}
		return t, err
	}
	if _, err := a.st.deleteSandbox(ctx, tenant, id, false, 0); err != nil {
		if errors.Is(err, errNotFound) {
			return t, fmt.Errorf("no sandbox %s", id)
		}
		return t, err
	}
	t.TenantID, t.SandboxID = tenant, id
	err := recordAudit(ctx, a.db, AuditEvent{Actor: actor, Action: AuditTakedownSandbox, TenantID: tenant, Target: id,
		Detail: map[string]string{"reason": reason, "ref": hostLabel(ref)}})
	return t, err
}

// Audit lists audit records, newest first. A tenant reference that no
// longer resolves (a deleted tenant) is used as a tenant ID.
func (a *Admin) Audit(ctx context.Context, tenantRef string, since time.Time, limit int) ([]AuditEvent, error) {
	tenant := ""
	if tenantRef != "" {
		id, err := a.resolveTenant(ctx, tenantRef)
		switch {
		case err == nil:
			tenant = id
		case errors.Is(err, ErrNoTenant):
			tenant = tenantRef
		default:
			return nil, err
		}
	}
	return listAudit(ctx, a.db, AuditFilter{Tenant: tenant, Since: since, Limit: limit})
}
