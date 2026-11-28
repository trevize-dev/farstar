package control

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
)

// Sign in with boat.
//
// The caller is a public client on the developer's machine (an editor
// plugin, the CLI) with a loopback listener. It opens
//
//	GET /auth/boat/start?redirect_uri=http://127.0.0.1:PORT/cb&state=S&code_challenge=C&code_challenge_method=S256
//
// in the browser. Farstar keeps a pending sign-in in Postgres and sends the
// browser to boat with its own state and PKCE verifier. boat sends it back
// to /auth/boat/callback; Farstar exchanges boat's code, checks the granted
// scopes, reads GET /me, finds or creates the tenant of that boat account
// (keyed by boat's account ID), stores the tokens on the tenant's boat
// connection, and redirects to the caller's redirect_uri with a single-use
// Farstar code and the caller's state. The caller trades the code and its
// PKCE verifier for an API key at POST /auth/token.
//
// Nothing here logs a code, a token or a key.

// boatProvider is the driver name of the connections sign-in creates.
const boatProvider = "boat"

// codePrefix marks a Farstar authorization code.
const codePrefix = "fsc_"

// boatSignIn checks the sign-in configuration. It returns a nil client when
// sign-in is off.
func boatSignIn(cfg Config) (*boatClient, string, error) {
	if cfg.Boat.ClientID == "" {
		return nil, strings.TrimRight(cfg.PublicURL, "/"), nil
	}
	if cfg.PublicURL == "" {
		return nil, "", errors.New("control: sign-in with boat needs the public URL of the control plane (FARSTAR_PUBLIC_URL)")
	}
	u, err := parseBaseURL("PublicURL", cfg.PublicURL)
	if err != nil {
		return nil, "", err
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, "", fmt.Errorf("control: PublicURL must be an origin without a path, got %q", cfg.PublicURL)
	}
	if u.Scheme != "https" && !loopbackHost(u.Hostname()) {
		return nil, "", fmt.Errorf("control: PublicURL must use https (plain http only on loopback), got %q", cfg.PublicURL)
	}
	c, err := newBoatClient(cfg.Boat)
	if err != nil {
		return nil, "", err
	}
	return c, u.String(), nil
}

func loopbackHost(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

func (s *Server) callbackURL() string { return s.publicURL + "/auth/boat/callback" }

// mountSignIn adds the sign-in endpoints. Without a boat client ID they are
// not mounted, so they answer 404.
func (s *Server) mountSignIn(mux *http.ServeMux) {
	if s.boat == nil {
		return
	}
	mux.Handle("GET /auth/boat/start", s.limited(s.handleStart))
	mux.Handle("GET /auth/boat/callback", s.limited(s.handleCallback))
	mux.Handle("POST /auth/token", s.limited(s.handleToken))
	mux.Handle("POST /auth/revoke", s.limited(s.handleRevoke))
	mux.Handle("POST /auth/boat/disconnect", s.limited(s.handleDisconnect))
	mux.Handle("POST /auth/account/delete", s.limited(s.handleDeleteAccount))
}

// ---------------------------------------------------------------------------
// Rate limit
// ---------------------------------------------------------------------------

// ipLimiter allows each client IP a number of requests per minute, per
// replica. It is deliberately simple: a fixed one-minute window.
type ipLimiter struct {
	limit  func() int
	mu     sync.Mutex
	window time.Time
	counts map[string]int
}

func newIPLimiter(limit func() int) *ipLimiter {
	return &ipLimiter{limit: limit, counts: map[string]int{}}
}

func (l *ipLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.window) >= time.Minute {
		l.window, l.counts = now, map[string]int{}
	}
	l.counts[ip]++
	return l.counts[ip] <= l.limit()
}

func (s *Server) limited(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !s.authLimiter.allow(s.clientIP(r)) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many sign-in requests; try again in a minute", http.StatusTooManyRequests)
			return
		}
		h(w, r)
	})
}

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

// validLoopbackRedirect accepts only http://localhost[:port]/... and
// http://127.0.0.1[:port]/...: the caller's listener on its own machine.
// Anything else would turn sign-in into an open redirect that hands codes
// to another host.
func validLoopbackRedirect(raw string) bool {
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "#\\\x00") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.Fragment != "" {
		return false
	}
	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" {
		return false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 || u.Host != host+":"+p {
			return false
		}
	} else if u.Host != host {
		return false
	}
	return u.Path == "" || strings.HasPrefix(u.Path, "/")
}

// validChallenge accepts an S256 code challenge: 43 base64url characters.
func validChallenge(c string) bool {
	if len(c) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(c)
	return err == nil
}

// validVerifier accepts an RFC 7636 code verifier.
func validVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r)) {
			return false
		}
	}
	return true
}

func s256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func sha(v string) []byte {
	sum := sha256.Sum256([]byte(v))
	return sum[:]
}

func pendingBind(id string) string { return "auth-pending:" + id }

// signInCookie names the cookie that binds a pending sign-in to the
// browser that started it.
func signInCookie(id string) string { return "farstar_signin_" + id }

// longRandom returns 52 random characters (260 bits).
func longRandom() string { return randomText(26) + randomText(26) }

// ---------------------------------------------------------------------------
// Pages and redirects
// ---------------------------------------------------------------------------

var signInPage = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Farstar sign-in</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:36rem;margin:4rem auto;padding:0 1rem;color:#222;background:#fff}
@media (prefers-color-scheme: dark){body{color:#eee;background:#111}}</style></head>
<body><h1>{{.Title}}</h1><p>{{.Message}}</p></body></html>
`))

func page(w http.ResponseWriter, status int, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(status)
	_ = signInPage.Execute(w, struct{ Title, Message string }{title, msg})
}

// redirectTo sends the browser to a validated loopback redirect URI with
// extra query parameters.
func redirectTo(w http.ResponseWriter, r *http.Request, redirectURI string, params url.Values) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		page(w, http.StatusBadRequest, "Sign-in failed", "The redirect address is not valid.")
		return
	}
	q := u.Query()
	for k, vs := range params {
		q[k] = vs
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// fail sends the caller an OAuth error with its state.
func fail(w http.ResponseWriter, r *http.Request, redirectURI, state, code, desc string) {
	p := url.Values{"error": {code}}
	if desc != "" {
		p.Set("error_description", desc)
	}
	if state != "" {
		p.Set("state", state)
	}
	redirectTo(w, r, redirectURI, p)
}

// ---------------------------------------------------------------------------
// GET /auth/boat/start
// ---------------------------------------------------------------------------

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirectURI := q.Get("redirect_uri")
	if !validLoopbackRedirect(redirectURI) {
		// Never redirect to an address that failed the check.
		page(w, http.StatusBadRequest, "Sign-in refused",
			"redirect_uri must be http://localhost or http://127.0.0.1 (any port): the sign-in can only return to a program on your own machine.")
		return
	}
	// boat returns the browser to the public origin. A sign-in started on
	// another name of this server (127.0.0.1 instead of localhost, an
	// internal host name) would leave its cookie there and fail at the
	// callback, so move it to the public origin first.
	if pub, err := url.Parse(s.publicURL); err == nil && !strings.EqualFold(r.Host, pub.Host) {
		http.Redirect(w, r, s.publicURL+"/auth/boat/start?"+r.URL.RawQuery, http.StatusFound)
		return
	}
	state, challenge := q.Get("state"), q.Get("code_challenge")
	switch {
	case state == "" || len(state) > 512 || hasNUL(state):
		fail(w, r, redirectURI, "", "invalid_request", "state is required (at most 512 characters)")
		return
	case q.Get("code_challenge_method") != "S256":
		fail(w, r, redirectURI, state, "invalid_request", "code_challenge_method must be S256")
		return
	case !validChallenge(challenge):
		fail(w, r, redirectURI, state, "invalid_request", "code_challenge must be the base64url SHA-256 of the code verifier")
		return
	}

	id := newID("asi")
	boatState, verifier, browser := longRandom(), longRandom()+randomText(12), longRandom()
	sealed, err := s.box.seal([]byte(verifier), pendingBind(id))
	if err != nil {
		s.log.Error("sign-in: could not seal the verifier", "error", err)
		fail(w, r, redirectURI, state, "server_error", "")
		return
	}
	err = s.store.insertPending(r.Context(), pendingRow{
		ID: id, StateHash: sha(boatState), BrowserHash: sha(browser), Verifier: sealed,
		CallerRedirectURI: redirectURI, CallerState: state, CallerChallenge: challenge,
		ExpiresAt: time.Now().Add(s.tune.signInTTL),
	})
	if err != nil {
		s.log.Error("sign-in: could not store the pending sign-in", "error", err)
		fail(w, r, redirectURI, state, "server_error", "")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: signInCookie(id), Value: browser, Path: "/auth/boat/",
		MaxAge: int(s.tune.signInTTL / time.Second), HttpOnly: true,
		Secure: strings.HasPrefix(s.publicURL, "https://"), SameSite: http.SameSiteLaxMode,
	})
	authz, _ := url.Parse(s.boat.cfg.AuthorizeURL)
	aq := authz.Query()
	aq.Set("response_type", "code")
	aq.Set("client_id", s.boat.cfg.ClientID)
	aq.Set("redirect_uri", s.callbackURL())
	aq.Set("scope", strings.Join(s.boat.cfg.DriverScopes, " "))
	aq.Set("state", boatState)
	aq.Set("code_challenge", s256(verifier))
	aq.Set("code_challenge_method", "S256")
	authz.RawQuery = aq.Encode()
	http.Redirect(w, r, authz.String(), http.StatusSeeOther)
}

// ---------------------------------------------------------------------------
// GET /auth/boat/callback
// ---------------------------------------------------------------------------

// passOnErrors are boat's redirect errors handed to the caller as they are.
var passOnErrors = map[string]bool{
	"access_denied": true, "invalid_scope": true, "invalid_request": true,
	"server_error": true, "temporarily_unavailable": true, "unauthorized_client": true,
}

func (s *Server) handleCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	boatState := q.Get("state")
	if boatState == "" || len(boatState) > 512 {
		page(w, http.StatusBadRequest, "Sign-in failed", "The answer from boat has no valid state. Start the sign-in again.")
		return
	}
	p, err := s.store.takePending(ctx, sha(boatState))
	if errors.Is(err, errNotFound) {
		page(w, http.StatusBadRequest, "Sign-in failed", "This sign-in is unknown, was already used or has expired. Start it again.")
		return
	}
	if err != nil {
		s.log.Error("sign-in: could not load the pending sign-in", "error", err)
		page(w, http.StatusInternalServerError, "Sign-in failed", "Internal error. Try again.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: signInCookie(p.ID), Value: "", Path: "/auth/boat/", MaxAge: -1, HttpOnly: true,
		Secure: strings.HasPrefix(s.publicURL, "https://"), SameSite: http.SameSiteLaxMode})
	back := func(code, desc string) { fail(w, r, p.CallerRedirectURI, p.CallerState, code, desc) }

	// The browser that comes back must be the one that started.
	c, err := r.Cookie(signInCookie(p.ID))
	if err != nil || subtle.ConstantTimeCompare(sha(c.Value), p.BrowserHash) != 1 {
		back("access_denied", "the sign-in was finished in another browser than the one that started it")
		return
	}
	if iss := q.Get("iss"); iss != "" && iss != s.boat.issuer() {
		back("access_denied", "the answer came from an unexpected issuer")
		return
	}
	if e := q.Get("error"); e != "" {
		if !passOnErrors[e] {
			e = "server_error"
		}
		back(e, "")
		return
	}
	code := q.Get("code")
	if code == "" || len(code) > 2048 {
		back("server_error", "boat sent no code")
		return
	}
	verifier, err := s.box.open(p.Verifier, pendingBind(p.ID))
	if err != nil {
		s.log.Error("sign-in: the verifier does not open", "error", err)
		back("server_error", "")
		return
	}
	tr, err := s.boat.exchange(ctx, code, string(verifier), s.callbackURL())
	clear(verifier)
	if err != nil {
		s.log.Warn("sign-in: boat refused the code", "error", err)
		back("access_denied", "boat did not accept the sign-in; start it again")
		return
	}
	// From here on Farstar holds a grant; drop it on any failure.
	drop := func() {
		if tr.RefreshToken == "" {
			return
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := s.boat.revoke(rctx, tr.RefreshToken, "refresh_token"); err != nil {
			s.log.Warn("sign-in: could not revoke an unused grant", "error", err)
		}
	}
	if missing := missingScopes(tr.Scope, s.boat.cfg.DriverScopes); len(missing) > 0 {
		drop()
		back("insufficient_scope", "Farstar needs these boat permissions, which were not granted: "+strings.Join(missing, ", ")+". Sign in again and leave them ticked.")
		return
	}
	if tr.RefreshToken == "" {
		back("server_error", "boat returned no refresh token")
		return
	}
	acct, err := s.boat.me(ctx, tr.AccessToken)
	if err != nil {
		s.log.Warn("sign-in: GET /me failed", "error", err)
		drop()
		back("server_error", "could not read the boat account")
		return
	}

	farstarCode := codePrefix + longRandom()
	creds := map[string]string{}
	if s.boat.cfg.APIURL != defaultBoatAPIURL {
		creds["api_url"] = s.boat.cfg.APIURL
	}
	tenant, connID, err := s.store.signIn(ctx, signInInput{
		Issuer: boatIssuer, AccountID: acct.ID, DisplayName: acct.DisplayName, Provider: s.boatName,
		ExpiresAt: expiryOf(tr), Scopes: tr.Scope, ClientID: s.boat.cfg.ClientID,
		Seal: func(connectionID string) ([]byte, []byte, error) {
			sc, err := s.sealCredentials(connectionID, creds)
			if err != nil {
				return nil, nil, err
			}
			st, err := s.sealTokens(connectionID, oauthTokens{Access: tr.AccessToken, Refresh: tr.RefreshToken})
			return sc, st, err
		},
		Code: codeRow{
			CodeHash: sha(farstarCode), DisplayName: acct.DisplayName,
			CallerRedirectURI: p.CallerRedirectURI, CallerChallenge: p.CallerChallenge,
			ExpiresAt: time.Now().Add(s.tune.codeTTL),
		},
	})
	if errors.Is(err, errAccountDeleting) {
		drop()
		back("access_denied", "this account is being deleted; sign in again once that is done to start a new one")
		return
	}
	if err != nil {
		s.log.Error("sign-in: could not store the sign-in", "error", err)
		drop()
		back("server_error", "")
		return
	}
	s.drivers.forget(connID)
	s.log.Info("signed in with boat", "tenant", tenant, "connection", connID)
	s.audit(ctx, AuditEvent{Actor: actorTenant(tenant), Action: AuditSignIn, TenantID: tenant, Target: boatIssuer + ":" + acct.ID,
		Detail: map[string]string{"ip": s.clientIP(r), "connection": connID}})
	redirectTo(w, r, p.CallerRedirectURI, url.Values{"code": {farstarCode}, "state": {p.CallerState}})
}

// ---------------------------------------------------------------------------
// POST /auth/token
// ---------------------------------------------------------------------------

// TokenResponse is the answer of POST /auth/token.
type TokenResponse struct {
	APIKey      string `json:"api_key"`
	TokenType   string `json:"token_type"`
	TenantID    string `json:"tenant_id"`
	DisplayName string `json:"display_name"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthFail(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthFail(w, http.StatusBadRequest, "invalid_request", "the body must be a form")
		return
	}
	f := r.PostForm
	if f.Get("grant_type") != "authorization_code" {
		oauthFail(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code")
		return
	}
	code, verifier, redirectURI := f.Get("code"), f.Get("code_verifier"), f.Get("redirect_uri")
	if !strings.HasPrefix(code, codePrefix) || len(code) > 128 {
		oauthFail(w, http.StatusBadRequest, "invalid_grant", "the code is not valid")
		return
	}
	// The code is used up by this request whatever its outcome.
	c, err := s.store.takeCode(r.Context(), sha(code))
	if errors.Is(err, errNotFound) {
		oauthFail(w, http.StatusBadRequest, "invalid_grant", "the code is not valid, was already used or has expired")
		return
	}
	if err != nil {
		s.log.Error("sign-in: could not load a code", "error", err)
		oauthFail(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	if subtle.ConstantTimeCompare([]byte(redirectURI), []byte(c.CallerRedirectURI)) != 1 {
		oauthFail(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the one the sign-in started with")
		return
	}
	if !validVerifier(verifier) || subtle.ConstantTimeCompare([]byte(s256(verifier)), []byte(c.CallerChallenge)) != 1 {
		oauthFail(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match the code challenge")
		return
	}
	key := newAPIKey()
	keyID, err := s.issueSignInKey(r.Context(), c.TenantID, hashAPIKey(key))
	var refused *keyRefusal
	if errors.As(err, &refused) {
		oauthFail(w, refused.status, refused.code, refused.msg)
		return
	}
	if err != nil {
		s.log.Error("sign-in: could not store the API key", "error", err)
		oauthFail(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	s.audit(r.Context(), AuditEvent{Actor: actorTenant(c.TenantID), Action: AuditAPIKeyCreated, TenantID: c.TenantID, Target: keyID,
		Detail: map[string]string{"label": labelBoatSignIn, "ip": s.clientIP(r)}})
	writeJSON(w, http.StatusOK, TokenResponse{APIKey: key, TokenType: "Bearer", TenantID: c.TenantID, DisplayName: c.DisplayName})
}

// ---------------------------------------------------------------------------
// POST /auth/revoke and POST /auth/boat/disconnect
// ---------------------------------------------------------------------------

// handleRevoke deletes the API key it is called with.
func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	key := bearerToken(r.Header.Get("Authorization"))
	if !strings.HasPrefix(key, apiKeyPrefix) {
		oauthFail(w, http.StatusUnauthorized, "invalid_token", `send the API key as "Authorization: Bearer fsk_..."`)
		return
	}
	var tenant, keyID string
	err := s.store.db.QueryRow(r.Context(), `DELETE FROM api_keys WHERE key_hash = $1 RETURNING tenant_id, id`, hashAPIKey(key)).Scan(&tenant, &keyID)
	if err != nil && !errors.Is(noRows(err), errNotFound) {
		s.log.Error("sign-in: could not delete an API key", "error", err)
		oauthFail(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	if err == nil {
		s.audit(r.Context(), AuditEvent{Actor: actorTenant(tenant), Action: AuditAPIKeyRevoked, TenantID: tenant, Target: keyID,
			Detail: map[string]string{"ip": s.clientIP(r)}})
	}
	writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

// DisconnectResponse is the answer of POST /auth/boat/disconnect.
type DisconnectResponse struct {
	Connections int   `json:"connections"`
	APIKeys     int64 `json:"api_keys"`
}

// handleDisconnect ends the tenant's link with boat: it revokes the grant at
// boat, deletes the stored tokens (the connections stay, marked as needing
// sign-in) and deletes every API key sign-in made, the caller's among them.
func (s *Server) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := bearerToken(r.Header.Get("Authorization"))
	if !strings.HasPrefix(key, apiKeyPrefix) {
		oauthFail(w, http.StatusUnauthorized, "invalid_token", `send the API key as "Authorization: Bearer fsk_..."`)
		return
	}
	tenant, err := s.store.tenantByKeyHash(ctx, hashAPIKey(key))
	if errors.Is(err, errNotFound) {
		oauthFail(w, http.StatusUnauthorized, "invalid_token", "the API key is not valid")
		return
	}
	if err != nil {
		s.log.Error("disconnect: could not check the API key", "error", err)
		oauthFail(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	n, err := s.disconnectBoat(ctx, tenant)
	if err != nil {
		s.log.Error("disconnect failed", "tenant", tenant, "error", err)
		oauthFail(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	keys, err := s.store.deleteAPIKeysByLabel(ctx, tenant, labelBoatSignIn)
	if err != nil {
		s.log.Error("disconnect: could not delete the sign-in keys", "tenant", tenant, "error", err)
		oauthFail(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	s.audit(ctx, AuditEvent{Actor: actorTenant(tenant), Action: AuditAPIKeyRevoked, TenantID: tenant, Target: labelBoatSignIn,
		Detail: map[string]string{"keys": fmt.Sprint(keys), "boat_connections": fmt.Sprint(n), "ip": s.clientIP(r)}})
	writeJSON(w, http.StatusOK, DisconnectResponse{Connections: n, APIKeys: keys})
}

// disconnectBoat deletes the tokens of every OAuth boat connection of a
// tenant and revokes them at boat. A failed revoke is logged: the tokens are
// gone from Farstar either way.
func (s *Server) disconnectBoat(ctx context.Context, tenant string) (int, error) {
	ids, err := s.store.oauthConnections(ctx, tenant, s.boatName)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		unlock := s.refreshes.lock(id)
		o, err := s.store.disconnectOAuth(ctx, tenant, id, s.tune.refreshTimeout)
		unlock()
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return n, err
		}
		n++
		s.drivers.forget(id)
		t, err := s.openTokens(&o)
		if err != nil {
			s.log.Warn("disconnect: the stored token does not decrypt; not revoked at boat", "connection", id)
			continue
		}
		if err := s.boat.revoke(ctx, t.Refresh, "refresh_token"); err != nil {
			s.log.Warn("disconnect: revoking at boat failed", "connection", id, "error", err)
		}
	}
	return n, nil
}

// keyRefusal is why sign-in does not hand out an API key.
type keyRefusal struct {
	status    int
	code, msg string
}

func (k *keyRefusal) Error() string { return k.msg }

// issueSignInKey stores a sign-in API key for a tenant, unless the tenant is
// suspended or being deleted or has as many keys as its limit allows. The
// check and the insert hold the tenant lock, so concurrent sign-ins cannot
// go over the limit. It returns the key's ID.
func (s *Server) issueSignInKey(ctx context.Context, tenant string, keyHash []byte) (string, error) {
	id := newID("key")
	err := s.store.tx(ctx, func(tx pgx.Tx) error {
		if err := lockTenant(ctx, tx, tenant); err != nil {
			return err
		}
		var suspended, deleting bool
		var reason string
		if err := tx.QueryRow(ctx, `SELECT suspended_at IS NOT NULL, suspended_reason, deletion_requested_at IS NOT NULL FROM tenants WHERE id = $1`,
			tenant).Scan(&suspended, &reason, &deleting); err != nil {
			return err
		}
		switch {
		case deleting:
			return &keyRefusal{http.StatusForbidden, "access_denied", "this account is being deleted"}
		case suspended:
			return &keyRefusal{http.StatusForbidden, "access_denied", suspendedMessage(reason)}
		}
		if err := s.checkLimit(ctx, tx, tenant, LimitAPIKeys); err != nil {
			return &keyRefusal{http.StatusTooManyRequests, "limit_exceeded", connectMessage(err)}
		}
		_, err := tx.Exec(ctx, `INSERT INTO api_keys (id, tenant_id, key_hash, label) VALUES ($1, $2, $3, $4)`, id, tenant, keyHash, labelBoatSignIn)
		return err
	})
	return id, err
}

// connectMessage is the message of a Connect error, without its code.
func connectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// ---------------------------------------------------------------------------
// POST /auth/account/delete
// ---------------------------------------------------------------------------

// DeleteAccountResponse is the answer of POST /auth/account/delete.
type DeleteAccountResponse struct {
	Status   string `json:"status"`
	TenantID string `json:"tenant_id"`
}

// handleDeleteAccount queues the deletion of the caller's own account, the
// same deletion "farstar server tenants delete" queues. Only accounts made
// by sign-in can delete themselves; an operator's tenant is the operator's
// to delete. The answer comes once the request is stored; the sandboxes,
// the boat grant and the rows go within minutes, and the API key stops
// working at once.
func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := bearerToken(r.Header.Get("Authorization"))
	if !strings.HasPrefix(key, apiKeyPrefix) {
		oauthFail(w, http.StatusUnauthorized, "invalid_token", `send the API key as "Authorization: Bearer fsk_..."`)
		return
	}
	acct, err := s.accountByKeyHash(ctx, hashAPIKey(key))
	if errors.Is(err, errNotFound) {
		oauthFail(w, http.StatusUnauthorized, "invalid_token", "the API key is not valid")
		return
	}
	if err != nil {
		s.log.Error("account deletion: could not check the API key", "error", err)
		oauthFail(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	switch {
	case acct.Deleting:
		writeJSON(w, http.StatusAccepted, DeleteAccountResponse{Status: "deletion_queued", TenantID: acct.Tenant})
		return
	case acct.Suspended:
		oauthFail(w, http.StatusForbidden, "access_denied", suspendedMessage(acct.Reason))
		return
	case !acct.Identity:
		oauthFail(w, http.StatusForbidden, "access_denied", "only an account made by signing in can delete itself; ask the operator of this server")
		return
	}
	err = s.store.tx(ctx, func(tx pgx.Tx) error {
		_, err := requestDeletion(ctx, tx, acct.Tenant, false, AuditEvent{
			Actor: actorTenant(acct.Tenant), Target: "self-service", Detail: map[string]string{"ip": s.clientIP(r)}})
		return err
	})
	if err != nil {
		s.log.Error("account deletion: could not queue it", "tenant", acct.Tenant, "error", err)
		oauthFail(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	s.gate.forget(acct.Tenant)
	s.log.Info("account deletion requested by its owner", "tenant", acct.Tenant)
	writeJSON(w, http.StatusAccepted, DeleteAccountResponse{Status: "deletion_queued", TenantID: acct.Tenant})
}

// reapSignIns deletes expired pending sign-ins and codes.
func (s *Server) reapSignIns(ctx context.Context) error {
	if s.boat == nil {
		return nil
	}
	return s.store.reapAuth(ctx)
}
