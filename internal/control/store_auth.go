package control

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------------------
// API keys by source
// ---------------------------------------------------------------------------

// API key labels. A key made by sign-in carries its source, so the keys of
// one source can be told apart and revoked together.
const labelBoatSignIn = "boat-signin"

func insertAPIKey(ctx context.Context, q querier, tenant string, keyHash []byte, label string) error {
	_, err := q.Exec(ctx, `INSERT INTO api_keys (id, tenant_id, key_hash, label) VALUES ($1, $2, $3, $4)`,
		newID("key"), tenant, keyHash, label)
	return err
}

// deleteAPIKey removes one key. It reports whether the key existed.
func (st *store) deleteAPIKey(ctx context.Context, keyHash []byte) (bool, error) {
	tag, err := st.db.Exec(ctx, `DELETE FROM api_keys WHERE key_hash = $1`, keyHash)
	return tag.RowsAffected() == 1, err
}

// deleteAPIKeysByLabel removes every key of a tenant that came from label.
func (st *store) deleteAPIKeysByLabel(ctx context.Context, tenant, label string) (int64, error) {
	tag, err := st.db.Exec(ctx, `DELETE FROM api_keys WHERE tenant_id = $1 AND label = $2`, tenant, label)
	return tag.RowsAffected(), err
}

// apiKeyLabels counts a tenant's keys per label (for tests and tools).
func (st *store) apiKeyLabels(ctx context.Context, tenant string) (map[string]int, error) {
	rows, err := st.db.Query(ctx, `SELECT label, count(*)::integer FROM api_keys WHERE tenant_id = $1 GROUP BY label`, tenant)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for rows.Next() {
		var l string
		var n int
		if err := rows.Scan(&l, &n); err != nil {
			rows.Close()
			return nil, err
		}
		out[l] = n
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Pending sign-ins and authorization codes
// ---------------------------------------------------------------------------

type pendingRow struct {
	ID                string
	StateHash         []byte
	BrowserHash       []byte
	Verifier          []byte // sealed
	CallerRedirectURI string
	CallerState       string
	CallerChallenge   string
	ExpiresAt         time.Time
}

func (st *store) insertPending(ctx context.Context, p pendingRow) error {
	_, err := st.db.Exec(ctx, `
		INSERT INTO auth_pending (id, state_hash, browser_hash, verifier, caller_redirect_uri, caller_state, caller_challenge, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		p.ID, p.StateHash, p.BrowserHash, p.Verifier, p.CallerRedirectURI, p.CallerState, p.CallerChallenge, p.ExpiresAt)
	return err
}

// takePending removes and returns the pending sign-in a state belongs to,
// so a state works once. Expired rows are not returned.
func (st *store) takePending(ctx context.Context, stateHash []byte) (pendingRow, error) {
	var p pendingRow
	err := st.db.QueryRow(ctx, `
		DELETE FROM auth_pending WHERE state_hash = $1
		RETURNING id, state_hash, browser_hash, verifier, caller_redirect_uri, caller_state, caller_challenge, expires_at`,
		stateHash).Scan(&p.ID, &p.StateHash, &p.BrowserHash, &p.Verifier, &p.CallerRedirectURI, &p.CallerState, &p.CallerChallenge, &p.ExpiresAt)
	if err != nil {
		return p, noRows(err)
	}
	if !time.Now().Before(p.ExpiresAt) {
		return p, errNotFound
	}
	return p, nil
}

type codeRow struct {
	CodeHash          []byte
	TenantID          string
	DisplayName       string
	CallerRedirectURI string
	CallerChallenge   string
	ExpiresAt         time.Time
}

func insertCode(ctx context.Context, q querier, c codeRow) error {
	_, err := q.Exec(ctx, `
		INSERT INTO auth_codes (code_hash, tenant_id, display_name, caller_redirect_uri, caller_challenge, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		c.CodeHash, c.TenantID, c.DisplayName, c.CallerRedirectURI, c.CallerChallenge, c.ExpiresAt)
	return err
}

// takeCode removes and returns a code, so it works once whatever the
// outcome of the request that presents it.
func (st *store) takeCode(ctx context.Context, codeHash []byte) (codeRow, error) {
	var c codeRow
	err := st.db.QueryRow(ctx, `
		DELETE FROM auth_codes WHERE code_hash = $1
		RETURNING code_hash, tenant_id, display_name, caller_redirect_uri, caller_challenge, expires_at`,
		codeHash).Scan(&c.CodeHash, &c.TenantID, &c.DisplayName, &c.CallerRedirectURI, &c.CallerChallenge, &c.ExpiresAt)
	if err != nil {
		return c, noRows(err)
	}
	if !time.Now().Before(c.ExpiresAt) {
		return c, errNotFound
	}
	return c, nil
}

// reapAuth deletes expired pending sign-ins and codes.
func (st *store) reapAuth(ctx context.Context) error {
	if _, err := st.db.Exec(ctx, `DELETE FROM auth_pending WHERE expires_at <= now()`); err != nil {
		return err
	}
	_, err := st.db.Exec(ctx, `DELETE FROM auth_codes WHERE expires_at <= now()`)
	return err
}

// ---------------------------------------------------------------------------
// OAuth tokens of connections
// ---------------------------------------------------------------------------

type oauthRow struct {
	ConnectionID string
	TenantID     string
	Provider     string
	Tokens       []byte // sealed oauthTokens
	ExpiresAt    time.Time
	Scopes       string
	NeedsSignIn  bool
}

const oauthSelect = `
	SELECT o.connection_id, o.tenant_id, c.provider, o.tokens, o.expires_at, o.scopes, c.needs_sign_in
	FROM connection_oauth o JOIN connections c ON c.id = o.connection_id AND c.tenant_id = o.tenant_id
	WHERE o.tenant_id = $1 AND o.connection_id = $2`

func scanOAuth(row pgx.Row) (oauthRow, error) {
	var o oauthRow
	err := row.Scan(&o.ConnectionID, &o.TenantID, &o.Provider, &o.Tokens, &o.ExpiresAt, &o.Scopes, &o.NeedsSignIn)
	return o, noRows(err)
}

func (st *store) connectionOAuth(ctx context.Context, tenant, connectionID string) (oauthRow, error) {
	return scanOAuth(st.db.QueryRow(ctx, oauthSelect, tenant, connectionID))
}

// lockConnectionOAuth reads the token row under a row lock held until tx
// ends. It waits at most wait for another refresh to finish.
func lockConnectionOAuth(ctx context.Context, tx pgx.Tx, tenant, connectionID string, wait time.Duration) (oauthRow, error) {
	if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'`, wait.Milliseconds())); err != nil {
		return oauthRow{}, err
	}
	return scanOAuth(tx.QueryRow(ctx, oauthSelect+` FOR UPDATE OF o`, tenant, connectionID))
}

func storeRefreshed(ctx context.Context, q querier, tenant, connectionID string, sealed []byte, expires time.Time, scopes string) error {
	_, err := q.Exec(ctx, `
		UPDATE connection_oauth
		SET tokens = $3, expires_at = $4, scopes = CASE WHEN $5 = '' THEN scopes ELSE $5 END,
		    refreshed_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND connection_id = $2`, tenant, connectionID, sealed, expires, scopes)
	return err
}

func markNeedsSignIn(ctx context.Context, q querier, tenant, connectionID string) error {
	_, err := q.Exec(ctx, `UPDATE connections SET needs_sign_in = true WHERE tenant_id = $1 AND id = $2`, tenant, connectionID)
	return err
}

// oauthConnections lists a tenant's OAuth-backed connections of a provider.
func (st *store) oauthConnections(ctx context.Context, tenant, providerName string) ([]string, error) {
	rows, err := st.db.Query(ctx, `SELECT id FROM connections WHERE tenant_id = $1 AND provider = $2 AND auth_kind = 'oauth' ORDER BY id`, tenant, providerName)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ---------------------------------------------------------------------------
// Sign-in: tenant, connection and code in one transaction
// ---------------------------------------------------------------------------

// signInInput is what a completed boat sign-in stores.
type signInInput struct {
	Issuer      string
	AccountID   string
	DisplayName string
	Provider    string
	ExpiresAt   time.Time
	Scopes      string
	ClientID    string
	// Seal returns the sealed static credentials and the sealed tokens for
	// the connection with this ID.
	Seal func(connectionID string) (creds, tokens []byte, err error)
	// Code is stored for the caller once everything else is.
	Code codeRow
}

// errAccountDeleting is returned by signIn for an account that is being
// deleted: it cannot be signed in to until the deletion is done.
var errAccountDeleting = errors.New("the account is being deleted")

// signIn finds or creates the tenant of an external account, creates or
// updates its OAuth connection with the new tokens and stores the caller's
// authorization code, all in one transaction. It returns the tenant and the
// connection ID.
func (st *store) signIn(ctx context.Context, in signInInput) (tenant, connectionID string, err error) {
	err = st.tx(ctx, func(tx pgx.Tx) error {
		var connID *string
		err := tx.QueryRow(ctx, `SELECT tenant_id, connection_id FROM tenant_identities WHERE issuer = $1 AND account_id = $2 FOR UPDATE`,
			in.Issuer, in.AccountID).Scan(&tenant, &connID)
		if errors.Is(err, pgx.ErrNoRows) {
			// A new account: a tenant of its own. Two first sign-ins of
			// the same account race on the identity's primary key; the
			// loser drops its tenant and uses the winner's.
			newTenant := newID("tnt")
			if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name) VALUES ($1, $2)`, newTenant, in.Issuer+"-"+randomText(12)); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
				INSERT INTO tenant_identities (issuer, account_id, tenant_id, display_name) VALUES ($1, $2, $3, $4)
				ON CONFLICT (issuer, account_id) DO NOTHING`, in.Issuer, in.AccountID, newTenant, in.DisplayName)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				if _, err := tx.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, newTenant); err != nil {
					return err
				}
			}
			err = tx.QueryRow(ctx, `SELECT tenant_id, connection_id FROM tenant_identities WHERE issuer = $1 AND account_id = $2 FOR UPDATE`,
				in.Issuer, in.AccountID).Scan(&tenant, &connID)
			if err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		var deleting bool
		if err := tx.QueryRow(ctx, `SELECT deletion_requested_at IS NOT NULL FROM tenants WHERE id = $1`, tenant).Scan(&deleting); err != nil {
			return err
		}
		if deleting {
			return errAccountDeleting
		}

		// Reuse the identity's connection while it is still an OAuth one;
		// a connection the tenant switched to a static key stays as it is.
		connectionID = ""
		if connID != nil {
			var kind string
			err := tx.QueryRow(ctx, `SELECT auth_kind FROM connections WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, *connID).Scan(&kind)
			if err == nil && kind == authOAuth {
				connectionID = *connID
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		fresh := connectionID == ""
		if fresh {
			connectionID = newID("con")
		}
		creds, tokens, err := in.Seal(connectionID)
		if err != nil {
			return err
		}
		if fresh {
			name, err := freeConnectionName(ctx, tx, tenant, boatProvider)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO connections (id, tenant_id, name, provider, credentials, auth_kind)
				VALUES ($1, $2, $3, $4, $5, 'oauth')`, connectionID, tenant, name, in.Provider, creds); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `
			UPDATE connections SET credentials = $3, needs_sign_in = false, updated_at = now()
			WHERE tenant_id = $1 AND id = $2`, tenant, connectionID, creds); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO connection_oauth (connection_id, tenant_id, tokens, expires_at, scopes, client_id)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (connection_id) DO UPDATE
			SET tokens = EXCLUDED.tokens, expires_at = EXCLUDED.expires_at, scopes = EXCLUDED.scopes,
			    client_id = EXCLUDED.client_id, refreshed_at = NULL, updated_at = now()`,
			connectionID, tenant, tokens, in.ExpiresAt, in.Scopes, in.ClientID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tenant_identities SET connection_id = $3, display_name = $4, updated_at = now()
			WHERE issuer = $1 AND account_id = $2`, in.Issuer, in.AccountID, connectionID, in.DisplayName); err != nil {
			return err
		}
		code := in.Code
		code.TenantID = tenant
		return insertCode(ctx, tx, code)
	})
	return tenant, connectionID, err
}

// freeConnectionName returns base, or base-2 ... base-99, whichever the
// tenant does not use yet.
func freeConnectionName(ctx context.Context, tx pgx.Tx, tenant, base string) (string, error) {
	rows, err := tx.Query(ctx, `SELECT name FROM connections WHERE tenant_id = $1 AND (name = $2 OR name LIKE $2 || '-%')`, tenant, base)
	if err != nil {
		return "", err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	used := map[string]bool{}
	for _, n := range names {
		used[n] = true
	}
	for i := 1; i < 100; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		if !used[name] {
			return name, nil
		}
	}
	return base + "-" + randomText(6), nil
}

// disconnectOAuth deletes a connection's tokens and marks it as needing
// sign-in. It returns the sealed tokens it deleted, for the revoke.
func (st *store) disconnectOAuth(ctx context.Context, tenant, connectionID string, wait time.Duration) (oauthRow, error) {
	var out oauthRow
	err := st.tx(ctx, func(tx pgx.Tx) error {
		var err error
		if out, err = lockConnectionOAuth(ctx, tx, tenant, connectionID, wait); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM connection_oauth WHERE tenant_id = $1 AND connection_id = $2`, tenant, connectionID); err != nil {
			return err
		}
		return markNeedsSignIn(ctx, tx, tenant, connectionID)
	})
	return out, err
}
