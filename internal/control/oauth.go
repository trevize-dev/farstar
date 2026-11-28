package control

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"farstar.sh/farstar/internal/provider"
)

// Connections backed by OAuth tokens.
//
// A boat connection made by sign-in holds an access token that lasts an
// hour and a refresh token that boat rotates on every refresh. boat ends
// the connection when it sees two refreshes in parallel or an old refresh
// token again after a minute, so exactly one refresh per connection may run
// at a time across every replica: the refresh holds a row lock on the
// connection's token row, re-reads the row once it has the lock (a waiter
// then finds the token its predecessor stored and uses it), and stores the
// new pair before anyone uses it.

const (
	authStatic = "static"
	authOAuth  = "oauth"
)

// oauthTokens is the sealed content of connection_oauth.tokens.
type oauthTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

// oauthBind binds sealed tokens to their connection.
func oauthBind(connectionID string) string { return "connection-oauth:" + connectionID }

func (s *Server) sealTokens(connectionID string, t oauthTokens) ([]byte, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return s.box.seal(raw, oauthBind(connectionID))
}

func (s *Server) openTokens(o *oauthRow) (oauthTokens, error) {
	raw, err := s.box.open(o.Tokens, oauthBind(o.ConnectionID))
	if err != nil {
		return oauthTokens{}, err
	}
	defer clear(raw)
	var t oauthTokens
	return t, json.Unmarshal(raw, &t)
}

// errSignInAgain is what callers see of a connection whose grant is gone.
func errSignInAgain(providerName string) error {
	return provider.Errorf(providerName, "auth", provider.KindAuth, "sign in with boat again")
}

// tokenFresh reports whether an access token that expires at exp may still
// be handed out.
func (s *Server) tokenFresh(exp time.Time) bool {
	return time.Until(exp) > s.tune.tokenRefreshMargin
}

func sameToken(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// tokenSource is the provider.TokenSource of an OAuth connection. It reads
// the stored token on every call, so a token another replica refreshed is
// picked up at once and a cached driver never holds on to a stale one.
func (s *Server) tokenSource(row connectionRow) provider.TokenSource {
	tenant, id, prov := row.TenantID, row.ID, row.Provider
	return func(ctx context.Context, rejected string) (string, error) {
		o, err := s.store.connectionOAuth(ctx, tenant, id)
		if errors.Is(err, errNotFound) {
			return "", errSignInAgain(prov)
		}
		if err != nil {
			return "", s.hideInternal("could not read a connection's token", err)
		}
		if o.NeedsSignIn {
			return "", errSignInAgain(prov)
		}
		t, err := s.openTokens(&o)
		if err != nil {
			return "", provider.Errorf(prov, "auth", provider.KindAuth, "the stored token does not decrypt: %v", err)
		}
		if s.tokenFresh(o.ExpiresAt) && (rejected == "" || !sameToken(rejected, t.Access)) {
			return t.Access, nil
		}
		return s.refreshToken(ctx, tenant, id, prov, rejected)
	}
}

// refreshLocks serializes refreshes of one connection within this process,
// so goroutines queue here instead of each holding a database connection
// while they wait on the row lock.
type refreshLocks struct {
	mu    sync.Mutex
	locks map[string]*refreshLock
}

type refreshLock struct {
	mu   sync.Mutex
	refs int
}

func (r *refreshLocks) lock(id string) func() {
	r.mu.Lock()
	if r.locks == nil {
		r.locks = map[string]*refreshLock{}
	}
	l := r.locks[id]
	if l == nil {
		l = &refreshLock{}
		r.locks[id] = l
	}
	l.refs++
	r.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		r.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(r.locks, id)
		}
		r.mu.Unlock()
	}
}

// refreshToken returns a usable access token for the connection, refreshing
// it unless the holder of the lock before us already did.
func (s *Server) refreshToken(ctx context.Context, tenant, id, prov, rejected string) (string, error) {
	if s.boat == nil {
		return "", provider.Errorf(prov, "auth", provider.KindAuth, "sign-in with boat is not configured on this server, so its tokens cannot be refreshed")
	}
	unlock := s.refreshes.lock(id)
	defer unlock()

	// Once boat has rotated the pair, the answer must be stored even when
	// the caller has gone away: run detached, with its own deadline.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.tune.refreshTimeout)
	defer cancel()

	var (
		access   string
		signedIn = true
	)
	err := s.store.tx(rctx, func(tx pgx.Tx) error {
		o, err := lockConnectionOAuth(rctx, tx, tenant, id, s.tune.refreshTimeout)
		if errors.Is(err, errNotFound) {
			signedIn = false
			return nil
		}
		if err != nil {
			return err
		}
		if o.NeedsSignIn {
			signedIn = false
			return nil
		}
		t, err := s.openTokens(&o)
		if err != nil {
			return provider.Errorf(prov, "auth", provider.KindAuth, "the stored token does not decrypt: %v", err)
		}
		// Re-read under the lock: whoever held it before may have
		// refreshed already.
		if s.tokenFresh(o.ExpiresAt) && (rejected == "" || !sameToken(rejected, t.Access)) {
			access = t.Access
			return nil
		}
		res, err := s.boat.refresh(rctx, t.Refresh)
		if isInvalidGrant(err) {
			// The grant is gone (revoked, disconnected, or ended by boat).
			// Retrying cannot help: stop until the person signs in again.
			s.log.Warn("boat refused a connection's refresh token; it needs sign-in", "connection", id)
			signedIn = false
			return markNeedsSignIn(rctx, tx, tenant, id)
		}
		if err != nil {
			return provider.Errorf(prov, "auth", provider.KindUnavailable, "refreshing the access token failed: %v", err)
		}
		next := oauthTokens{Access: res.AccessToken, Refresh: res.RefreshToken}
		if next.Refresh == "" {
			next.Refresh = t.Refresh
		}
		sealed, err := s.sealTokens(id, next)
		if err != nil {
			return err
		}
		if err := storeRefreshed(rctx, tx, tenant, id, sealed, expiryOf(res), res.Scope); err != nil {
			return err
		}
		access = res.AccessToken
		return nil
	})
	if err != nil {
		if isProviderError(err) {
			return "", err
		}
		// Boat may have rotated the pair while the new one was not stored.
		// A retry within a minute sends the same refresh token and gets
		// the same answer, so this is not fatal yet.
		return "", s.hideInternal("could not store a refreshed connection token", err)
	}
	if !signedIn {
		return "", errSignInAgain(prov)
	}
	return access, nil
}

// expiryOf is when a token from res expires. boat's tokens last an hour;
// a missing or odd lifetime is read as that.
func expiryOf(res tokenResponse) time.Time {
	life := time.Duration(res.ExpiresIn) * time.Second
	if life <= 0 || life > 24*time.Hour {
		life = time.Hour
	}
	return time.Now().Add(life)
}

// newDriver builds the driver of a connection row: from its static
// credentials, or with a token source for an OAuth connection.
func (s *Server) newDriver(row connectionRow, creds provider.Credentials) (provider.Driver, error) {
	if row.AuthKind != authOAuth {
		return provider.New(row.Provider, creds)
	}
	return provider.NewWithTokenSource(row.Provider, creds, s.tokenSource(row))
}
