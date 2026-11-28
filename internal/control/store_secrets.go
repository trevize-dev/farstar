package control

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------------------
// Secrets
// ---------------------------------------------------------------------------

// maxSecretVersions is how many versions of an inline secret are kept, the
// current one included. Older ones are deleted when a new one is written.
const maxSecretVersions = 10

// rotationGrace is how long after a rotation the previous value is still
// scrubbed from responses: an upstream may echo the old credential for a
// while (cached sessions, slow token revocation). It is never sent.
const rotationGrace = 10 * time.Minute

type secretRow struct {
	ID          string
	TenantID    string
	Name        string
	Value       []byte // sealed current value; empty for a reference
	Hosts       []string
	Env         string
	Placeholder string
	UpdatedAt   time.Time

	Description  string
	HeaderName   string
	HeaderFormat string // "", "bearer", "basic" or "raw"
	// Version is the current version of the inline value.
	Version         int32
	PreviousVersion int32
	RotatedAt       *time.Time

	// A reference: StoreID is empty for an inline secret.
	StoreID    string
	StoreName  string
	RefPath    string
	RefKey     string
	RefVersion int32

	// PreviousValue is the sealed previous version while it is still in
	// its grace period; only set by sandboxGrant.
	PreviousValue []byte
}

// isRef reports whether the value lives in a secret store.
func (s *secretRow) isRef() bool { return s.StoreID != "" }

const secretCols = `s.id, s.tenant_id, s.name, s.value, s.hosts, s.env, s.placeholder, s.updated_at,
	s.description, s.header_name, s.header_format, s.version, s.previous_version, s.rotated_at,
	COALESCE(s.store_id, ''), COALESCE(st.name, ''), s.ref_path, s.ref_key, s.ref_version`

const secretFrom = ` FROM secrets s LEFT JOIN secret_stores st ON st.id = s.store_id `

func scanSecret(row pgx.Row, extra ...any) (secretRow, error) {
	var s secretRow
	dest := []any{&s.ID, &s.TenantID, &s.Name, &s.Value, &s.Hosts, &s.Env, &s.Placeholder, &s.UpdatedAt,
		&s.Description, &s.HeaderName, &s.HeaderFormat, &s.Version, &s.PreviousVersion, &s.RotatedAt,
		&s.StoreID, &s.StoreName, &s.RefPath, &s.RefKey, &s.RefVersion}
	err := row.Scan(append(dest, extra...)...)
	return s, noRows(err)
}

// secretWrite is a PutSecret as the store applies it.
type secretWrite struct {
	TenantID     string
	Name         string
	Hosts        []string
	Env          string
	Description  string
	HeaderName   string
	HeaderFormat string

	// An inline value: Value is sealed (with secretBind), and Unchanged
	// reports whether a stored sealed value holds the same plaintext, in
	// which case no new version is made.
	Value     []byte
	Unchanged func(sealed []byte) bool

	// Or a reference.
	StoreID    string
	RefPath    string
	RefKey     string
	RefVersion int32
}

// putSecret creates a secret or replaces it. The ID and the placeholder of
// an existing secret are kept. A new inline value becomes version
// current+1, the old version stays retained (and scrubbed for the grace
// period); only the newest maxSecretVersions are kept. Switching to a
// reference keeps the inline versions, so a rollback can switch back.
func (st *store) putSecret(ctx context.Context, w secretWrite) (secretRow, error) {
	var out secretRow
	err := pgx.BeginFunc(ctx, st.db, func(tx pgx.Tx) error {
		cur, err := scanSecret(tx.QueryRow(ctx, `SELECT `+secretCols+secretFrom+`
			WHERE s.tenant_id = $1 AND s.name = $2 FOR UPDATE OF s`, w.TenantID, w.Name))
		exists := err == nil
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		var id string
		if !exists {
			id = newID("sec")
			version := int32(0)
			value := []byte{}
			if w.StoreID == "" {
				version, value = 1, w.Value
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO secrets (id, tenant_id, name, value, hosts, env, placeholder, description,
					header_name, header_format, version, store_id, ref_path, ref_key, ref_version)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULLIF($12, ''), $13, $14, $15)`,
				id, w.TenantID, w.Name, value, w.Hosts, w.Env, newPlaceholder(), w.Description,
				w.HeaderName, w.HeaderFormat, version, w.StoreID, w.RefPath, w.RefKey, w.RefVersion); err != nil {
				return err
			}
			if w.StoreID == "" {
				if _, err := tx.Exec(ctx, `INSERT INTO secret_versions (secret_id, tenant_id, version, value) VALUES ($1, $2, 1, $3)`,
					id, w.TenantID, w.Value); err != nil {
					return err
				}
			}
		} else {
			id = cur.ID
			if _, err := tx.Exec(ctx, `
				UPDATE secrets SET hosts = $2, env = $3, description = $4, header_name = $5, header_format = $6,
					store_id = NULLIF($7, ''), ref_path = $8, ref_key = $9, ref_version = $10, updated_at = now()
				WHERE id = $1`,
				id, w.Hosts, w.Env, w.Description, w.HeaderName, w.HeaderFormat,
				w.StoreID, w.RefPath, w.RefKey, w.RefVersion); err != nil {
				return err
			}
			switch {
			case w.StoreID != "":
				// A reference holds no value of its own.
				if _, err := tx.Exec(ctx, `UPDATE secrets SET value = ''::bytea, previous_version = 0, rotated_at = NULL WHERE id = $1`, id); err != nil {
					return err
				}
			case !cur.isRef() && w.Unchanged != nil && w.Unchanged(cur.Value):
				// Same value: metadata only, no new version.
			default:
				if err := newVersion(ctx, tx, id, w.TenantID, cur, w.Value); err != nil {
					return err
				}
			}
		}
		out, err = scanSecret(tx.QueryRow(ctx, `SELECT `+secretCols+secretFrom+`WHERE s.id = $1`, id))
		return err
	})
	return out, err
}

// newVersion makes sealed the current value of a locked secret as version
// current+1. The version that was current becomes the previous one (when
// it was inline), scrubbed during the grace period.
func newVersion(ctx context.Context, tx pgx.Tx, id, tenant string, cur secretRow, sealed []byte) error {
	var next int32
	if err := tx.QueryRow(ctx, `SELECT GREATEST($2::int, COALESCE(max(version), 0)) + 1 FROM secret_versions WHERE secret_id = $1`,
		id, cur.Version).Scan(&next); err != nil {
		return err
	}
	prev := cur.Version
	if cur.isRef() {
		prev = 0
	}
	if _, err := tx.Exec(ctx, `INSERT INTO secret_versions (secret_id, tenant_id, version, value) VALUES ($1, $2, $3, $4)`,
		id, tenant, next, sealed); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE secrets SET value = $2, version = $3, previous_version = $4, rotated_at = now(),
			store_id = NULL, ref_path = '', ref_key = '', ref_version = 0, updated_at = now()
		WHERE id = $1`, id, sealed, next, prev); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		DELETE FROM secret_versions WHERE secret_id = $1 AND version NOT IN (
			SELECT version FROM secret_versions WHERE secret_id = $1 ORDER BY version DESC LIMIT $2)`,
		id, maxSecretVersions)
	return err
}

func (st *store) listSecrets(ctx context.Context, tenant string) ([]secretRow, error) {
	rows, err := st.db.Query(ctx, `SELECT `+secretCols+secretFrom+`WHERE s.tenant_id = $1 ORDER BY s.name`, tenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (secretRow, error) { return scanSecret(r) })
}

func (st *store) secret(ctx context.Context, tenant, name string) (secretRow, error) {
	return scanSecret(st.db.QueryRow(ctx, `SELECT `+secretCols+secretFrom+`WHERE s.tenant_id = $1 AND s.name = $2`, tenant, name))
}

// deleteSecret removes a secret, its versions and, through the foreign key,
// every grant of it.
func (st *store) deleteSecret(ctx context.Context, tenant, name string) error {
	tag, err := st.db.Exec(ctx, `DELETE FROM secrets WHERE tenant_id = $1 AND name = $2`, tenant, name)
	if err == nil && tag.RowsAffected() == 0 {
		return errNotFound
	}
	return err
}

// secretVersionRow is one retained version, without its value.
type secretVersionRow struct {
	Version   int32
	CreatedAt time.Time
}

func (st *store) secretVersions(ctx context.Context, tenant, name string) (secretRow, []secretVersionRow, error) {
	sec, err := st.secret(ctx, tenant, name)
	if err != nil {
		return sec, nil, err
	}
	rows, err := st.db.Query(ctx, `SELECT version, created_at FROM secret_versions WHERE secret_id = $1 AND tenant_id = $2 ORDER BY version DESC`, sec.ID, tenant)
	if err != nil {
		return sec, nil, err
	}
	vs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (secretVersionRow, error) {
		var v secretVersionRow
		return v, r.Scan(&v.Version, &v.CreatedAt)
	})
	return sec, vs, err
}

// errVersionCurrent is returned when the current version would be deleted.
var errVersionCurrent = errors.New("control: the current version cannot be deleted")

// rollbackSecret makes version the current value again, as a new version,
// so history only moves forward and the grace scrub of the replaced value
// works as for any rotation. reseal re-seals the stored value under the
// primary key. Rolling back a reference switches it back to inline.
func (st *store) rollbackSecret(ctx context.Context, tenant, name string, version int32, reseal func([]byte) ([]byte, error)) (secretRow, error) {
	var out secretRow
	err := pgx.BeginFunc(ctx, st.db, func(tx pgx.Tx) error {
		cur, err := scanSecret(tx.QueryRow(ctx, `SELECT `+secretCols+secretFrom+`
			WHERE s.tenant_id = $1 AND s.name = $2 FOR UPDATE OF s`, tenant, name))
		if err != nil {
			return err
		}
		var sealed []byte
		err = tx.QueryRow(ctx, `SELECT value FROM secret_versions WHERE secret_id = $1 AND version = $2`, cur.ID, version).Scan(&sealed)
		if err != nil {
			return noRows(err)
		}
		if version != cur.Version || cur.isRef() {
			if sealed, err = reseal(sealed); err != nil {
				return err
			}
			if err := newVersion(ctx, tx, cur.ID, tenant, cur, sealed); err != nil {
				return err
			}
		}
		out, err = scanSecret(tx.QueryRow(ctx, `SELECT `+secretCols+secretFrom+`WHERE s.id = $1`, cur.ID))
		return err
	})
	return out, err
}

// deleteSecretVersion deletes one retained version that is not current.
// Deleting the previous version also ends its grace-period scrubbing: the
// value is gone.
func (st *store) deleteSecretVersion(ctx context.Context, tenant, name string, version int32) error {
	return pgx.BeginFunc(ctx, st.db, func(tx pgx.Tx) error {
		cur, err := scanSecret(tx.QueryRow(ctx, `SELECT `+secretCols+secretFrom+`
			WHERE s.tenant_id = $1 AND s.name = $2 FOR UPDATE OF s`, tenant, name))
		if err != nil {
			return err
		}
		if version == cur.Version && !cur.isRef() {
			return errVersionCurrent
		}
		tag, err := tx.Exec(ctx, `DELETE FROM secret_versions WHERE secret_id = $1 AND version = $2`, cur.ID, version)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		if version == cur.PreviousVersion {
			_, err = tx.Exec(ctx, `UPDATE secrets SET previous_version = 0 WHERE id = $1`, cur.ID)
		}
		return err
	})
}

// grantRow is a sandbox's egress grant as stored.
type grantRow struct {
	TenantID     string
	CACert       string
	CAKey        []byte // sealed
	AllowedHosts []string
	Secrets      []secretRow
}

// sandboxGrant returns the egress grant of a sandbox that may still use the
// proxy, or errNotFound: when the sandbox has no grant, or is not (about to
// be) running. The sandbox ID comes from a verified token, so this is the one
// lookup that is not scoped by a caller-supplied tenant; the tenant it
// returns is the owner and scopes the secret lookup.
func (st *store) sandboxGrant(ctx context.Context, sandboxID string) (grantRow, error) {
	var g grantRow
	err := st.db.QueryRow(ctx, `
		SELECT g.tenant_id, g.ca_cert, g.ca_key, s.allowed_hosts
		FROM sandbox_grants g JOIN sandboxes s ON s.id = g.sandbox_id AND s.tenant_id = g.tenant_id
		WHERE g.sandbox_id = $1 AND s.state IN ('pending', 'provisioning', 'running')`, sandboxID).
		Scan(&g.TenantID, &g.CACert, &g.CAKey, &g.AllowedHosts)
	if err != nil {
		return g, noRows(err)
	}
	rows, err := st.db.Query(ctx, `
		SELECT `+secretCols+`, COALESCE(pv.value, ''::bytea)
		FROM sandbox_secrets g
		JOIN secrets s ON s.id = g.secret_id AND s.tenant_id = g.tenant_id
		LEFT JOIN secret_stores st ON st.id = s.store_id
		LEFT JOIN secret_versions pv ON pv.secret_id = s.id AND pv.version = s.previous_version
			AND s.rotated_at > now() - make_interval(secs => $3)
		WHERE g.sandbox_id = $1 AND g.tenant_id = $2
		ORDER BY s.name`, sandboxID, g.TenantID, rotationGrace.Seconds())
	if err != nil {
		return g, err
	}
	g.Secrets, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (secretRow, error) {
		var prev []byte
		s, err := scanSecret(r, &prev)
		s.PreviousValue = prev
		return s, err
	})
	return g, err
}

// grantCACert returns the CA certificate a sandbox must trust, or errNotFound
// when the sandbox was created without secrets.
func (st *store) grantCACert(ctx context.Context, tenant, sandboxID string) (string, error) {
	var cert string
	err := st.db.QueryRow(ctx, `SELECT ca_cert FROM sandbox_grants WHERE tenant_id = $1 AND sandbox_id = $2`, tenant, sandboxID).Scan(&cert)
	return cert, noRows(err)
}

// ---------------------------------------------------------------------------
// Secret stores
// ---------------------------------------------------------------------------

type storeRow struct {
	ID          string
	TenantID    string
	Name        string
	Kind        string
	Config      []byte // JSON
	Credentials []byte // sealed JSON
	CacheTTL    time.Duration
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

const storeCols = `id, tenant_id, name, kind, config, credentials, cache_ttl_seconds, created_at, updated_at`

func scanStore(row pgx.Row) (storeRow, error) {
	var s storeRow
	var ttl int32
	err := row.Scan(&s.ID, &s.TenantID, &s.Name, &s.Kind, &s.Config, &s.Credentials, &ttl, &s.CreatedAt, &s.UpdatedAt)
	s.CacheTTL = time.Duration(ttl) * time.Second
	return s, noRows(err)
}

// storeBind binds sealed store credentials to their store.
func storeBind(id string) string { return "secret-store:" + id }

// putStore creates or replaces a store. prepare is called with the row ID
// (new or existing) and returns the configuration and the sealed
// credentials, or nil credentials to keep the stored ones.
func (st *store) putStore(ctx context.Context, tenant, name, kind string, ttl time.Duration, prepare func(id string, existing bool) (config, sealed []byte, err error)) (storeRow, error) {
	var out storeRow
	err := pgx.BeginFunc(ctx, st.db, func(tx pgx.Tx) error {
		cur, err := scanStore(tx.QueryRow(ctx, `SELECT `+storeCols+` FROM secret_stores WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, tenant, name))
		exists := err == nil
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		id := cur.ID
		if !exists {
			id = newID("sst")
		}
		config, sealed, err := prepare(id, exists)
		if err != nil {
			return err
		}
		if !exists {
			out, err = scanStore(tx.QueryRow(ctx, `
				INSERT INTO secret_stores (id, tenant_id, name, kind, config, credentials, cache_ttl_seconds)
				VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+storeCols,
				id, tenant, name, kind, config, sealed, int32(ttl/time.Second)))
			return err
		}
		if sealed == nil {
			sealed = cur.Credentials
		}
		out, err = scanStore(tx.QueryRow(ctx, `
			UPDATE secret_stores SET kind = $2, config = $3, credentials = $4, cache_ttl_seconds = $5, updated_at = now()
			WHERE id = $1 RETURNING `+storeCols,
			id, kind, config, sealed, int32(ttl/time.Second)))
		return err
	})
	return out, err
}

func (st *store) listStores(ctx context.Context, tenant string) ([]storeRow, error) {
	rows, err := st.db.Query(ctx, `SELECT `+storeCols+` FROM secret_stores WHERE tenant_id = $1 ORDER BY name`, tenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (storeRow, error) { return scanStore(r) })
}

func (st *store) storeByName(ctx context.Context, tenant, name string) (storeRow, error) {
	return scanStore(st.db.QueryRow(ctx, `SELECT `+storeCols+` FROM secret_stores WHERE tenant_id = $1 AND name = $2`, tenant, name))
}

// storesByID reads the stores of referenced secrets during grant
// resolution.
func (st *store) storesByID(ctx context.Context, tenant string, ids []string) (map[string]storeRow, error) {
	rows, err := st.db.Query(ctx, `SELECT `+storeCols+` FROM secret_stores WHERE tenant_id = $1 AND id = ANY($2)`, tenant, ids)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (storeRow, error) { return scanStore(r) })
	out := map[string]storeRow{}
	for _, s := range list {
		out[s.ID] = s
	}
	return out, err
}

// deleteStore removes a store that no secret refers to.
func (st *store) deleteStore(ctx context.Context, tenant, name string) error {
	tag, err := st.db.Exec(ctx, `
		DELETE FROM secret_stores WHERE tenant_id = $1 AND name = $2
		AND NOT EXISTS (SELECT 1 FROM secrets WHERE store_id = secret_stores.id)`, tenant, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, err := st.storeByName(ctx, tenant, name); err != nil {
			return err
		}
		return errInUse
	}
	return nil
}
