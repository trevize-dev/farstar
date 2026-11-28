package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/provider"
)

// ---------------------------------------------------------------------------
// A fake boat: OAuth endpoints, GET /me and one sandbox endpoint
// ---------------------------------------------------------------------------

// testDriverScopes stands in for boat.RequiredScopes.
var testDriverScopes = []string{"sandbox.create", "sandbox.read", "sandbox.stop", "sandbox.resume", "sandbox.delete-own", "exec", "file.write", "snapshot.read", "snapshot.write"}

type fakeCode struct {
	challenge, redirect, scope string
	used                       bool
}

type fakeGrant struct {
	id     string
	scope  string
	ended  bool // revoked, disconnected or ended for a parallel/replayed refresh
	reason string
	// inflight counts refresh requests being answered.
	inflight int
}

type fakeRefresh struct {
	grant  *fakeGrant
	used   time.Time
	answer []byte
}

type fakeBoat struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	clientID  string
	secret    string
	accountID string
	name      string
	// grantScope, when set, is what the consent screen grants instead of
	// what was asked for.
	grantScope string
	deny       bool
	codes      map[string]*fakeCode
	refresh    map[string]*fakeRefresh
	access     map[string]*fakeGrant
	grants     []*fakeGrant
	// replayWindow is how long a used refresh token gets the same answer.
	replayWindow time.Duration
	refreshDelay time.Duration
	// dropAnswers makes the next refreshes rotate but lose their answer.
	dropAnswers  int
	refreshCalls int
	revoked      []string
	authorizeQ   url.Values
}

func newFakeBoat(t *testing.T) *fakeBoat {
	fb := &fakeBoat{
		t: t, clientID: "boatapp_test", secret: "shh", accountID: "acct_" + randomText(8), name: "Octo Cat",
		codes: map[string]*fakeCode{}, refresh: map[string]*fakeRefresh{}, access: map[string]*fakeGrant{},
		replayWindow: time.Minute,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/boat/oauth2/authorize", fb.authorize)
	mux.HandleFunc("POST /api/boat/oauth2/token", fb.token)
	mux.HandleFunc("POST /api/boat/oauth2/revoke", fb.revoke)
	mux.HandleFunc("GET /api/v1/me", fb.me)
	mux.HandleFunc("GET /api/v1/sandboxes/{id}", fb.sandbox)
	fb.srv = httptest.NewServer(mux)
	t.Cleanup(fb.srv.Close)
	return fb
}

func (fb *fakeBoat) config() BoatConfig {
	return BoatConfig{
		ClientID: fb.clientID, ClientSecret: fb.secret,
		AuthorizeURL: fb.srv.URL + "/api/boat/oauth2/authorize",
		TokenURL:     fb.srv.URL + "/api/boat/oauth2/token",
		RevokeURL:    fb.srv.URL + "/api/boat/oauth2/revoke",
		APIURL:       fb.srv.URL + "/api/v1",
		DriverScopes: testDriverScopes,
	}
}

func (fb *fakeBoat) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.authorizeQ = q
	back, _ := url.Parse(q.Get("redirect_uri"))
	out := url.Values{"state": {q.Get("state")}, "iss": {fb.srv.URL}}
	switch {
	case q.Get("client_id") != fb.clientID || q.Get("code_challenge_method") != "S256" || q.Get("response_type") != "code":
		out.Set("error", "invalid_request")
	case fb.deny:
		out.Set("error", "access_denied")
	default:
		scope := q.Get("scope")
		if fb.grantScope != "" {
			scope = fb.grantScope
		}
		code := "code_" + randomText(20)
		fb.codes[code] = &fakeCode{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), scope: scope}
		out.Set("code", code)
	}
	back.RawQuery = out.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func oauthErr(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": code})
}

// issue makes a new token pair for a grant (fb.mu held).
func (fb *fakeBoat) issue(g *fakeGrant) (string, []byte) {
	access, rt := "boat_"+randomText(24), "boatrt_"+randomText(24)
	for tok, gg := range fb.access {
		if gg == g {
			delete(fb.access, tok) // the old access token stops at once
		}
	}
	fb.access[access] = g
	fb.refresh[rt] = &fakeRefresh{grant: g}
	body, _ := json.Marshal(map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "refresh_token": rt, "scope": g.scope})
	return rt, body
}

func (fb *fakeBoat) end(g *fakeGrant, reason string) {
	g.ended, g.reason = true, reason
	for tok, gg := range fb.access {
		if gg == g {
			delete(fb.access, tok)
		}
	}
}

func (fb *fakeBoat) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f := r.PostForm
	fb.mu.Lock()
	if f.Get("client_id") != fb.clientID || f.Get("client_secret") != fb.secret {
		fb.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
		return
	}
	switch f.Get("grant_type") {
	case "authorization_code":
		defer fb.mu.Unlock()
		c := fb.codes[f.Get("code")]
		if c == nil || c.used || c.redirect != f.Get("redirect_uri") || s256(f.Get("code_verifier")) != c.challenge {
			oauthErr(w, "invalid_grant")
			return
		}
		c.used = true
		g := &fakeGrant{id: randomText(6), scope: c.scope}
		fb.grants = append(fb.grants, g)
		_, body := fb.issue(g)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	case "refresh_token":
		fb.refreshCalls++
		rec := fb.refresh[f.Get("refresh_token")]
		if rec == nil || rec.grant.ended {
			fb.mu.Unlock()
			oauthErr(w, "invalid_grant")
			return
		}
		g := rec.grant
		if !rec.used.IsZero() {
			if time.Since(rec.used) > fb.replayWindow {
				fb.end(g, "old refresh token replayed")
				fb.mu.Unlock()
				oauthErr(w, "invalid_grant")
				return
			}
			body := rec.answer
			fb.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
		if g.inflight > 0 {
			fb.end(g, "parallel refresh")
			fb.mu.Unlock()
			oauthErr(w, "invalid_grant")
			return
		}
		g.inflight++
		delay := fb.refreshDelay
		fb.mu.Unlock()
		time.Sleep(delay)
		fb.mu.Lock()
		g.inflight--
		if g.ended {
			fb.mu.Unlock()
			oauthErr(w, "invalid_grant")
			return
		}
		_, body := fb.issue(g)
		rec.used, rec.answer = time.Now(), body
		drop := fb.dropAnswers > 0
		if drop {
			fb.dropAnswers--
		}
		fb.mu.Unlock()
		if drop {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	default:
		fb.mu.Unlock()
		oauthErr(w, "unsupported_grant_type")
	}
}

func (fb *fakeBoat) revoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	tok := r.PostForm.Get("token")
	fb.revoked = append(fb.revoked, tok)
	if rec := fb.refresh[tok]; rec != nil {
		fb.end(rec.grant, "revoked")
	}
}

func (fb *fakeBoat) grantFor(r *http.Request) *fakeGrant {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
}

func (fb *fakeBoat) me(w http.ResponseWriter, r *http.Request) {
	g := fb.grantFor(r)
	if g == nil || !slices.Contains(strings.Fields(g.scope), "account.read") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "type": "user.info", "user": map[string]any{
		"id": fb.accountID, "login": "octocat", "email": "octocat@example.com", "displayName": fb.name,
	}})
}

func (fb *fakeBoat) sandbox(w http.ResponseWriter, r *http.Request) {
	if fb.grantFor(r) == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"id": r.PathValue("id"), "state": "ready"})
}

// expireAll makes every stored access token due for a refresh.
func (e *testEnv) expireTokens() {
	e.exec(`UPDATE connection_oauth SET expires_at = now()`)
}

// killAccess invalidates the current access tokens at boat without telling
// Farstar, as a refresh by someone else would.
func (fb *fakeBoat) killAccess() {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	clear(fb.access)
}

func (fb *fakeBoat) snapshot() (calls int, ended []string, revoked []string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for _, g := range fb.grants {
		if g.ended {
			ended = append(ended, g.reason)
		}
	}
	return fb.refreshCalls, ended, slices.Clone(fb.revoked)
}

// ---------------------------------------------------------------------------
// A token-source driver against the fake boat
// ---------------------------------------------------------------------------

const fakeBoatProvider = "fakeboat"

type tokenDriver struct {
	apiURL string
	tokens provider.TokenSource
}

func init() {
	provider.Register(fakeBoatProvider, func(creds provider.Credentials) (provider.Driver, error) {
		key := creds["api_key"]
		if key == "" {
			return nil, provider.Errorf(fakeBoatProvider, "new", provider.KindAuth, "api_key is required")
		}
		return tokenDriver{apiURL: creds["api_url"], tokens: func(context.Context, string) (string, error) { return key, nil }}, nil
	})
	provider.RegisterTokenFactory(fakeBoatProvider, func(creds provider.Credentials, tokens provider.TokenSource) (provider.Driver, error) {
		return tokenDriver{apiURL: creds["api_url"], tokens: tokens}, nil
	})
}

func (tokenDriver) Name() string                        { return fakeBoatProvider }
func (tokenDriver) Capabilities() provider.Capabilities { return provider.Capabilities{} }

func (d tokenDriver) Get(ctx context.Context, id string) (provider.Sandbox, error) {
	call := func(tok string) (int, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, d.apiURL+"/sandboxes/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		_ = res.Body.Close()
		return res.StatusCode, nil
	}
	tok, err := d.tokens(ctx, "")
	if err != nil {
		return provider.Sandbox{}, err
	}
	code, err := call(tok)
	if err == nil && code == http.StatusUnauthorized {
		if tok, err = d.tokens(ctx, tok); err != nil {
			return provider.Sandbox{}, err
		}
		code, err = call(tok)
	}
	if err != nil {
		return provider.Sandbox{}, err
	}
	if code != http.StatusOK {
		return provider.Sandbox{}, provider.Errorf(fakeBoatProvider, "get", provider.KindAuth, "boat answered %d", code)
	}
	return provider.Sandbox{ID: id, State: provider.StateRunning}, nil
}

func (tokenDriver) Create(context.Context, provider.Spec) (provider.Sandbox, error) {
	return provider.Sandbox{}, errors.New("not implemented")
}
func (tokenDriver) Delete(context.Context, string) error { return nil }
func (tokenDriver) Exec(context.Context, string, []string, provider.ExecOptions) (provider.ExecResult, error) {
	return provider.ExecResult{}, errors.New("not implemented")
}
func (tokenDriver) WriteFile(context.Context, string, string, io.Reader, fs.FileMode) error {
	return errors.New("not implemented")
}

// ---------------------------------------------------------------------------
// Test environment and a sign-in client
// ---------------------------------------------------------------------------

func withBoat(fb *fakeBoat) envOption {
	return func(cfg *Config) {
		cfg.PublicURL = "http://127.0.0.1"
		cfg.Boat = fb.config()
		cfg.AllowPrivateProviderURLs = true
	}
}

// boatServer readies a server for the fake: driver name, public URL and
// short retries.
func boatServer(s *Server, publicURL string) {
	s.boatName = fakeBoatProvider
	s.publicURL = publicURL
	s.boat.retryBase = 10 * time.Millisecond
	s.boat.retryWindow = 3 * time.Second
	s.boat.attemptWait = 2 * time.Second
}

func newBoatEnv(t *testing.T, fb *fakeBoat) *testEnv {
	e := newEnv(t, withBoat(fb))
	boatServer(e.s, e.api.URL)
	return e
}

const callerRedirect = "http://127.0.0.1:9/callback"

// browser is a cookie-keeping HTTP client that stops at the caller's
// loopback redirect.
func browser(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if strings.HasPrefix(req.URL.String(), "http://127.0.0.1:9/") || strings.HasPrefix(req.URL.String(), "http://localhost:9/") {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

type signInResult struct {
	status   int
	redirect *url.URL // where the browser was sent at the end
	verifier string
	state    string
}

// startSignIn runs the browser part of a sign-in and returns where it ended.
func startSignIn(t *testing.T, base string, hc *http.Client) signInResult {
	t.Helper()
	verifier := longRandom()
	state := "st-" + randomText(10)
	q := url.Values{"redirect_uri": {callerRedirect}, "state": {state}, "code_challenge": {s256(verifier)}, "code_challenge_method": {"S256"}}
	res, err := hc.Get(base + "/auth/boat/start?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out := signInResult{status: res.StatusCode, verifier: verifier, state: state}
	if loc := res.Header.Get("Location"); loc != "" {
		out.redirect, _ = url.Parse(loc)
	}
	return out
}

func exchangeCode(t *testing.T, base, code, verifier, redirectURI string) (int, map[string]string) {
	t.Helper()
	res, err := http.PostForm(base+"/auth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirectURI},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out := map[string]string{}
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// signIn runs a whole sign-in and returns the token response.
func signIn(t *testing.T, e *testEnv) map[string]string {
	t.Helper()
	r := startSignIn(t, e.api.URL, browser(t))
	if r.redirect == nil || r.redirect.Query().Get("code") == "" {
		t.Fatalf("sign-in did not return a code: status %d, redirect %v", r.status, r.redirect)
	}
	if got := r.redirect.Query().Get("state"); got != r.state {
		t.Fatalf("state = %q, want %q", got, r.state)
	}
	status, body := exchangeCode(t, e.api.URL, r.redirect.Query().Get("code"), r.verifier, callerRedirect)
	if status != http.StatusOK {
		t.Fatalf("token: %d %v", status, body)
	}
	return body
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestSignInOffWithoutClientID(t *testing.T) {
	e := newEnv(t)
	res, err := http.Get(e.api.URL + "/auth/boat/start")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404", res.StatusCode)
	}
}

func TestSignInConfigChecks(t *testing.T) {
	fb := &fakeBoat{clientID: "x"}
	_ = fb
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{Boat: BoatConfig{ClientID: "x", DriverScopes: testDriverScopes}}, "FARSTAR_PUBLIC_URL"},
		{Config{PublicURL: "http://farstar.example.com", Boat: BoatConfig{ClientID: "x", DriverScopes: testDriverScopes}}, "https"},
		{Config{PublicURL: "https://farstar.example.com/x", Boat: BoatConfig{ClientID: "x", DriverScopes: testDriverScopes}}, "origin"},
		{Config{PublicURL: "https://farstar.example.com", Boat: BoatConfig{ClientID: "x"}}, "scopes"},
		{Config{PublicURL: "https://farstar.example.com", Boat: BoatConfig{ClientID: "x", DriverScopes: []string{"host"}}}, "never asks"},
	} {
		if _, _, err := boatSignIn(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: err = %v, want %q", tc.cfg, err, tc.want)
		}
	}
	c, pub, err := boatSignIn(Config{PublicURL: "https://farstar.example.com/", Boat: BoatConfig{ClientID: "x", DriverScopes: testDriverScopes}})
	if err != nil || pub != "https://farstar.example.com" || c.cfg.TokenURL != defaultBoatTokenURL || c.cfg.DriverScopes[0] != "account.read" {
		t.Fatalf("defaults: %v %q %+v", err, pub, c)
	}
}

func TestValidLoopbackRedirect(t *testing.T) {
	good := []string{"http://localhost/cb", "http://127.0.0.1:4567/callback", "http://localhost:1/", "http://127.0.0.1:65535/a?x=1"}
	bad := []string{"", "https://127.0.0.1/cb", "http://evil.com/cb", "http://localhost.evil.com/cb", "http://127.0.0.1@evil.com/cb",
		"http://user@127.0.0.1/cb", "http://[::1]:80/cb", "http://127.0.0.1:0/cb", "http://127.0.0.1:99999/cb", "http://127.0.0.1/cb#frag",
		"http://127.0.0.2/cb", "javascript:alert(1)", "//127.0.0.1/cb", "http://127.0.0.1:80:80/cb", "http://127.0.0.1\\@evil.com/"}
	for _, u := range good {
		if !validLoopbackRedirect(u) {
			t.Errorf("%q refused", u)
		}
	}
	for _, u := range bad {
		if validLoopbackRedirect(u) {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestSignInFullFlow(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)

	r := startSignIn(t, e.api.URL, browser(t))
	// boat was asked for exactly the sign-in scopes, with PKCE, at the
	// callback on the public URL.
	fb.mu.Lock()
	aq := fb.authorizeQ
	fb.mu.Unlock()
	if aq.Get("redirect_uri") != e.api.URL+"/auth/boat/callback" || aq.Get("code_challenge_method") != "S256" || aq.Get("client_id") != fb.clientID {
		t.Fatalf("authorize query %v", aq)
	}
	if got := strings.Fields(aq.Get("scope")); !slices.Equal(got, signInScopes(testDriverScopes)) {
		t.Fatalf("scopes %v", got)
	}
	for _, s := range []string{"host", "billing.write", "environment.read"} {
		if slices.Contains(strings.Fields(aq.Get("scope")), s) {
			t.Fatalf("asked for %s", s)
		}
	}
	code := r.redirect.Query().Get("code")
	if r.redirect.Host != "127.0.0.1:9" || r.redirect.Path != "/callback" || !strings.HasPrefix(code, codePrefix) || r.redirect.Query().Get("state") != r.state {
		t.Fatalf("redirect %v", r.redirect)
	}
	if strings.Contains(r.redirect.RawQuery, "boat_") {
		t.Fatal("a boat token ended up in the URL")
	}
	status, body := exchangeCode(t, e.api.URL, code, r.verifier, callerRedirect)
	if status != http.StatusOK || !strings.HasPrefix(body["api_key"], apiKeyPrefix) || body["display_name"] != "Octo Cat" || body["tenant_id"] == "" {
		t.Fatalf("token: %d %v", status, body)
	}
	// Single use.
	if status, _ := exchangeCode(t, e.api.URL, code, r.verifier, callerRedirect); status != http.StatusBadRequest {
		t.Fatalf("second exchange: %d", status)
	}

	tn := e.clients(body["api_key"])
	conn := tn.connection("boat")
	if conn.Provider != fakeBoatProvider || conn.Health != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY {
		t.Fatalf("connection %+v", conn)
	}
	labels, err := e.s.store.apiKeyLabels(context.Background(), body["tenant_id"])
	if err != nil || labels[labelBoatSignIn] != 1 {
		t.Fatalf("labels %v %v", labels, err)
	}
	// The tokens are sealed, never stored in the clear.
	if n := e.count(`SELECT count(*) FROM connection_oauth WHERE position('boat_'::bytea in tokens) > 0`); n != 0 {
		t.Fatal("token stored in the clear")
	}

	// The driver gets the token through the store.
	h, err := e.s.openConnection(context.Background(), body["tenant_id"], conn.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.get(context.Background(), "sb1"); err != nil {
		t.Fatal(err)
	}

	// Signing in again with the same boat account lands on the same tenant
	// and connection.
	again := signIn(t, e)
	if again["tenant_id"] != body["tenant_id"] {
		t.Fatalf("second sign-in made tenant %s, want %s", again["tenant_id"], body["tenant_id"])
	}
	if n := e.count(`SELECT count(*) FROM connections WHERE tenant_id = $1`, body["tenant_id"]); n != 1 {
		t.Fatalf("%d connections", n)
	}
	// Another boat account gets its own tenant.
	fb.mu.Lock()
	fb.accountID = "acct_other"
	fb.mu.Unlock()
	other := signIn(t, e)
	if other["tenant_id"] == body["tenant_id"] {
		t.Fatal("two boat accounts share a tenant")
	}
}

func TestSignInPKCEAndRedirectChecks(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)

	// A wrong verifier fails and uses the code up.
	r := startSignIn(t, e.api.URL, browser(t))
	code := r.redirect.Query().Get("code")
	if status, body := exchangeCode(t, e.api.URL, code, longRandom(), callerRedirect); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("wrong verifier: %d %v", status, body)
	}
	if status, _ := exchangeCode(t, e.api.URL, code, r.verifier, callerRedirect); status != http.StatusBadRequest {
		t.Fatalf("code still worked after a failed attempt: %d", status)
	}
	// A different redirect_uri fails.
	r = startSignIn(t, e.api.URL, browser(t))
	if status, _ := exchangeCode(t, e.api.URL, r.redirect.Query().Get("code"), r.verifier, "http://127.0.0.1:9/other"); status != http.StatusBadRequest {
		t.Fatalf("redirect mismatch: %d", status)
	}
	// Garbage codes and grant types.
	if status, _ := exchangeCode(t, e.api.URL, "fsc_nope", r.verifier, callerRedirect); status != http.StatusBadRequest {
		t.Fatalf("unknown code: %d", status)
	}
	res, err := http.PostForm(e.api.URL+"/auth/token", url.Values{"grant_type": {"password"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("grant_type password: %d", res.StatusCode)
	}

	// An expired code fails.
	r = startSignIn(t, e.api.URL, browser(t))
	e.exec(`UPDATE auth_codes SET expires_at = now() - interval '1 second'`)
	if status, _ := exchangeCode(t, e.api.URL, r.redirect.Query().Get("code"), r.verifier, callerRedirect); status != http.StatusBadRequest {
		t.Fatalf("expired code: %d", status)
	}

	// A non-loopback redirect_uri is refused at the start, without a
	// redirect.
	hc := browser(t)
	for _, bad := range []string{"https://evil.example/cb", "http://localhost.evil.example/cb", "http://127.0.0.1@evil.example/"} {
		q := url.Values{"redirect_uri": {bad}, "state": {"x"}, "code_challenge": {s256(longRandom())}, "code_challenge_method": {"S256"}}
		res, err := hc.Get(e.api.URL + "/auth/boat/start?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest || res.Header.Get("Location") != "" {
			t.Fatalf("%s: status %d, location %q", bad, res.StatusCode, res.Header.Get("Location"))
		}
	}
	// plain method and bad challenges go back to the caller as errors.
	for _, q := range []url.Values{
		{"redirect_uri": {callerRedirect}, "state": {"x"}, "code_challenge": {s256("v")}, "code_challenge_method": {"plain"}},
		{"redirect_uri": {callerRedirect}, "state": {"x"}, "code_challenge": {"short"}, "code_challenge_method": {"S256"}},
		{"redirect_uri": {callerRedirect}, "code_challenge": {s256(longRandom())}, "code_challenge_method": {"S256"}},
	} {
		res, err := hc.Get(e.api.URL + "/auth/boat/start?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		loc, _ := url.Parse(res.Header.Get("Location"))
		if loc == nil || loc.Query().Get("error") != "invalid_request" {
			t.Fatalf("%v: location %v", q, loc)
		}
	}
	if n := e.count(`SELECT count(*) FROM tenants`); n != 1 { // the one sign-in that completed
		t.Fatalf("%d tenants", n)
	}
}

func TestSignInStateAndBrowserBinding(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	// An unknown state shows a page and goes nowhere.
	res, err := http.Get(e.api.URL + "/auth/boat/callback?state=forged&code=x")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged state: %d", res.StatusCode)
	}

	// A callback in another browser (no cookie) is refused.
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	q := url.Values{"redirect_uri": {callerRedirect}, "state": {"mine"}, "code_challenge": {s256(longRandom())}, "code_challenge_method": {"S256"}}
	res, err = hc.Get(e.api.URL + "/auth/boat/start?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	toBoat := res.Header.Get("Location")
	res, err = hc.Get(toBoat)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	callback := res.Header.Get("Location")
	res, err = hc.Get(callback) // no cookie jar: a different browser
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	loc, _ := url.Parse(res.Header.Get("Location"))
	if loc == nil || loc.Query().Get("error") != "access_denied" || loc.Query().Get("state") != "mine" {
		t.Fatalf("other browser: %v", loc)
	}
	// The state was used up: replaying the callback fails.
	res, err = hc.Get(callback)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed callback: %d", res.StatusCode)
	}
	if n := e.count(`SELECT count(*) FROM tenants`); n != 0 {
		t.Fatalf("%d tenants", n)
	}
}

func TestSignInDeniedAndUntickedScope(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)

	fb.mu.Lock()
	fb.deny = true
	fb.mu.Unlock()
	r := startSignIn(t, e.api.URL, browser(t))
	if r.redirect.Query().Get("error") != "access_denied" || r.redirect.Query().Get("state") != r.state || r.redirect.Query().Get("code") != "" {
		t.Fatalf("denied: %v", r.redirect)
	}

	fb.mu.Lock()
	fb.deny = false
	scopes := signInScopes(testDriverScopes)
	fb.grantScope = strings.Join(slices.DeleteFunc(slices.Clone(scopes), func(s string) bool { return s == "exec" }), " ")
	fb.mu.Unlock()
	r = startSignIn(t, e.api.URL, browser(t))
	q := r.redirect.Query()
	if q.Get("error") != "insufficient_scope" || !strings.Contains(q.Get("error_description"), "exec") || q.Get("state") != r.state {
		t.Fatalf("unticked scope: %v", r.redirect)
	}
	if _, _, revoked := fb.snapshot(); len(revoked) != 1 {
		t.Fatalf("the unused grant was not revoked: %v", revoked)
	}
	if n := e.count(`SELECT count(*) FROM tenants`); n != 0 {
		t.Fatalf("%d tenants", n)
	}
}

func TestOAuthRefreshSerializedAcrossReplicas(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	body := signIn(t, e)
	tenant := body["tenant_id"]
	conn := e.clients(body["api_key"]).connection("boat")

	s2 := e.newServer(withBoat(fb))
	boatServer(s2, e.api.URL)

	fb.mu.Lock()
	fb.refreshDelay = 300 * time.Millisecond
	fb.mu.Unlock()
	e.expireTokens()

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		s := e.s
		if i%2 == 1 {
			s = s2
		}
		wg.Go(func() {
			h, err := s.openConnection(context.Background(), tenant, conn.Id)
			if err == nil {
				_, err = h.get(context.Background(), fmt.Sprintf("sb%d", i))
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	calls, ended, _ := fb.snapshot()
	if calls != 1 || len(ended) != 0 {
		t.Fatalf("refresh calls %d, ended grants %v", calls, ended)
	}
}

func TestOAuthRejectedTokenAndLostAnswer(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	body := signIn(t, e)
	conn := e.clients(body["api_key"]).connection("boat")
	h, err := e.s.openConnection(context.Background(), body["tenant_id"], conn.Id)
	if err != nil {
		t.Fatal(err)
	}

	// The provider rejects a token that is not near expiry: refresh.
	fb.killAccess()
	if _, err := h.get(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := fb.snapshot(); calls != 1 {
		t.Fatalf("refresh calls %d", calls)
	}

	// The answer to a refresh is lost after boat rotated: the same request
	// goes again within the minute and gets the same pair.
	fb.mu.Lock()
	fb.dropAnswers = 1
	fb.mu.Unlock()
	e.expireTokens()
	if _, err := h.get(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	calls, ended, _ := fb.snapshot()
	if calls != 3 || len(ended) != 0 {
		t.Fatalf("refresh calls %d, ended %v", calls, ended)
	}
	// And the stored pair is the live one.
	if _, err := h.get(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := fb.snapshot(); calls != 3 {
		t.Fatalf("refresh calls %d", calls)
	}
}

func TestOAuthInvalidGrantNeedsSignIn(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	body := signIn(t, e)
	tn := e.clients(body["api_key"])
	conn := tn.connection("boat")

	// The person disconnects Farstar at boat.
	fb.mu.Lock()
	for _, g := range fb.grants {
		fb.end(g, "disconnected at boat")
	}
	fb.mu.Unlock()
	e.expireTokens()
	h, err := e.s.openConnection(context.Background(), body["tenant_id"], conn.Id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.get(context.Background(), "x")
	if provider.KindOf(err) != provider.KindAuth || !strings.Contains(err.Error(), "sign in with boat again") {
		t.Fatalf("err = %v", err)
	}
	if got := tn.connection("boat").Health; got != farstarv1.ConnectionHealth_CONNECTION_HEALTH_NEEDS_SIGN_IN {
		t.Fatalf("health %v", got)
	}
	// No more refresh attempts.
	before, _, _ := fb.snapshot()
	for range 3 {
		if _, err := e.s.openConnection(context.Background(), body["tenant_id"], conn.Id); provider.KindOf(err) != provider.KindAuth {
			t.Fatalf("open: %v", err)
		}
		if _, err := h.get(context.Background(), "x"); provider.KindOf(err) != provider.KindAuth {
			t.Fatalf("get: %v", err)
		}
	}
	if after, _, _ := fb.snapshot(); after != before {
		t.Fatalf("refresh retried: %d -> %d", before, after)
	}

	// Signing in again heals the connection in place.
	signIn(t, e)
	if got := tn.connection("boat").Health; got != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY {
		t.Fatalf("health after sign-in %v", got)
	}
	h, err = e.s.openConnection(context.Background(), body["tenant_id"], conn.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.get(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
}

func TestSignInRevokeAndDisconnect(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	first := signIn(t, e)
	second := signIn(t, e)

	post := func(path, key string) int {
		req, _ := http.NewRequest(http.MethodPost, e.api.URL+path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if got := post("/auth/revoke", ""); got != http.StatusUnauthorized {
		t.Fatalf("revoke without key: %d", got)
	}
	if got := post("/auth/revoke", first["api_key"]); got != http.StatusOK {
		t.Fatalf("revoke: %d", got)
	}
	_, err := e.clients(first["api_key"]).conns.ListConnections(context.Background(), connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	wantCode(t, err, connect.CodeUnauthenticated)

	// An operator key of the same tenant survives a disconnect.
	opKey := newAPIKey()
	if err := insertAPIKey(context.Background(), e.s.store.db, second["tenant_id"], hashAPIKey(opKey), ""); err != nil {
		t.Fatal(err)
	}
	if got := post("/auth/boat/disconnect", second["api_key"]); got != http.StatusOK {
		t.Fatalf("disconnect: %d", got)
	}
	if _, _, revoked := fb.snapshot(); len(revoked) != 1 || !strings.HasPrefix(revoked[0], "boatrt_") {
		t.Fatalf("revoked at boat: %v", revoked)
	}
	_, err = e.clients(second["api_key"]).conns.ListConnections(context.Background(), connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	wantCode(t, err, connect.CodeUnauthenticated)
	op := e.clients(opKey)
	if got := op.connection("boat").Health; got != farstarv1.ConnectionHealth_CONNECTION_HEALTH_NEEDS_SIGN_IN {
		t.Fatalf("health %v", got)
	}
	if n := e.count(`SELECT count(*) FROM connection_oauth`); n != 0 {
		t.Fatalf("%d token rows left", n)
	}
}

func TestOAuthConnectionToStaticKey(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	body := signIn(t, e)
	tn := e.clients(body["api_key"])
	conn := tn.connection("boat")
	_, err := tn.conns.UpdateConnection(context.Background(), connect.NewRequest(&farstarv1.UpdateConnectionRequest{
		Id: conn.Id, Credentials: map[string]string{"api_key": "boat_static", "api_url": fb.srv.URL + "/api/v1"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM connection_oauth`); n != 0 {
		t.Fatal("tokens kept after switching to a static key")
	}
	if n := e.count(`SELECT count(*) FROM connections WHERE auth_kind = 'static' AND id = $1`, conn.Id); n != 1 {
		t.Fatal("connection still OAuth")
	}
	// A static boat-style connection is created like any other.
	if _, err := tn.conns.CreateConnection(context.Background(), connect.NewRequest(&farstarv1.CreateConnectionRequest{
		Name: "static", Provider: fakeBoatProvider, Credentials: map[string]string{"api_key": "boat_x"},
	})); err != nil {
		t.Fatal(err)
	}
	// A later sign-in leaves the static connection alone and makes a new
	// OAuth one.
	signIn(t, e)
	if n := e.count(`SELECT count(*) FROM connections WHERE tenant_id = $1 AND auth_kind = 'oauth'`, body["tenant_id"]); n != 1 {
		t.Fatalf("%d OAuth connections", n)
	}
	if c := tn.connection("boat-2"); c.Provider != fakeBoatProvider {
		t.Fatalf("connection %+v", c)
	}
}

func TestSignInRateLimitAndReap(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	r := startSignIn(t, e.api.URL, browser(t)) // leaves a code behind
	_ = r
	// A pending sign-in that never came back.
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	q := url.Values{"redirect_uri": {callerRedirect}, "state": {"x"}, "code_challenge": {s256(longRandom())}, "code_challenge_method": {"S256"}}
	res, err := hc.Get(e.api.URL + "/auth/boat/start?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	e.exec(`UPDATE auth_pending SET expires_at = now() - interval '1 second'`)
	e.exec(`UPDATE auth_codes SET expires_at = now() - interval '1 second'`)
	if err := e.s.reapSignIns(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT (SELECT count(*) FROM auth_pending) + (SELECT count(*) FROM auth_codes)`); n != 0 {
		t.Fatalf("%d rows left", n)
	}

	e.s.tune.authRate = 2
	e.s.authLimiter = newIPLimiter(func() int { return 2 })
	statuses := []int{}
	for range 3 {
		res, err := http.PostForm(e.api.URL+"/auth/token", url.Values{})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		statuses = append(statuses, res.StatusCode)
	}
	if statuses[2] != http.StatusTooManyRequests || statuses[0] == http.StatusTooManyRequests {
		t.Fatalf("statuses %v", statuses)
	}
}

func TestMissingScopes(t *testing.T) {
	if got := missingScopes("a b  c", []string{"a", "c", "d"}); !slices.Equal(got, []string{"d"}) {
		t.Fatal(got)
	}
	if !validVerifier(longRandom()) || validVerifier("short") || validVerifier(strings.Repeat("a", 129)) || validVerifier(strings.Repeat("a", 42)+"!") {
		t.Fatal("verifier check")
	}
	if !validChallenge(s256("x")) || validChallenge("x") {
		t.Fatal("challenge check")
	}
}
