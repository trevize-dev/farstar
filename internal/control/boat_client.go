package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// BoatConfig configures sign-in with boat and the OAuth-backed boat
// connections it creates. Sign-in is off when ClientID is empty.
type BoatConfig struct {
	// ClientID and ClientSecret are the OAuth app's credentials
	// (FARSTAR_BOAT_CLIENT_ID, FARSTAR_BOAT_CLIENT_SECRET). The secret is
	// optional: an app made with --no-secret works without it.
	ClientID     string
	ClientSecret string
	// AuthorizeURL, TokenURL, RevokeURL and APIURL replace boat's
	// endpoints. Empty means boat.dev. Tests point them at a fake.
	AuthorizeURL string
	TokenURL     string
	RevokeURL    string
	APIURL       string
	// DriverScopes are the scopes the boat driver needs (the server passes
	// boat.RequiredScopes). Sign-in asks for these plus account.read, and
	// fails when the person unticks any of them. Required with ClientID.
	DriverScopes []string
}

const (
	defaultBoatAuthorizeURL = "https://boat.dev/api/boat/oauth2/authorize"
	defaultBoatTokenURL     = "https://boat.dev/api/boat/oauth2/token"
	defaultBoatRevokeURL    = "https://boat.dev/api/boat/oauth2/revoke"
	defaultBoatAPIURL       = "https://boat.dev/api/v1"
)

// boatIssuer is the tenant_identities.issuer of boat accounts.
const boatIssuer = "boat"

// signInScopes are the scopes sign-in asks for and requires: account.read
// for GET /me, and the driver's. The driver owns its list
// (boat.RequiredScopes); no host, billing or environment scope is added.
func signInScopes(driver []string) []string {
	out := []string{"account.read"}
	for _, sc := range driver {
		if !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out
}

// missingScopes returns the scopes of want that granted (space separated,
// as in a token response) does not hold.
func missingScopes(granted string, want []string) []string {
	have := strings.Fields(granted)
	var out []string
	for _, w := range want {
		if !slices.Contains(have, w) {
			out = append(out, w)
		}
	}
	return out
}

// boatClient talks to boat's OAuth endpoints and to GET /me.
type boatClient struct {
	cfg  BoatConfig
	http *http.Client
	// Retrying a token request whose answer was lost: boat answers the
	// same request the same way within a minute, so it is safe to send it
	// again until retryWindow has passed since the first try.
	retryWindow time.Duration
	retryBase   time.Duration
	attemptWait time.Duration
}

func newBoatClient(cfg BoatConfig) (*boatClient, error) {
	set := func(v *string, def string) {
		if *v == "" {
			*v = def
		}
	}
	set(&cfg.AuthorizeURL, defaultBoatAuthorizeURL)
	set(&cfg.TokenURL, defaultBoatTokenURL)
	set(&cfg.RevokeURL, defaultBoatRevokeURL)
	set(&cfg.APIURL, defaultBoatAPIURL)
	cfg.APIURL = strings.TrimRight(cfg.APIURL, "/")
	if len(cfg.DriverScopes) == 0 {
		return nil, errors.New("control: sign-in with boat needs the boat driver's scopes (BoatConfig.DriverScopes)")
	}
	for _, sc := range cfg.DriverScopes {
		if sc == "" || strings.ContainsAny(sc, " \t\n") {
			return nil, fmt.Errorf("control: boat scope %q is not valid", sc)
		}
		if sc == "host" || sc == "billing.write" || strings.HasPrefix(sc, "environment.") {
			return nil, fmt.Errorf("control: sign-in never asks for the boat scope %q", sc)
		}
	}
	cfg.DriverScopes = signInScopes(cfg.DriverScopes)
	for name, v := range map[string]string{
		"boat authorize URL": cfg.AuthorizeURL, "boat token URL": cfg.TokenURL,
		"boat revoke URL": cfg.RevokeURL, "boat API URL": cfg.APIURL,
	} {
		if _, err := parseBaseURL(name, v); err != nil {
			return nil, err
		}
	}
	return &boatClient{
		cfg: cfg,
		http: &http.Client{
			Timeout: 30 * time.Second,
			// Tokens and codes never follow a redirect.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		retryWindow: 50 * time.Second,
		retryBase:   time.Second,
		attemptWait: 15 * time.Second,
	}, nil
}

// issuer is the origin boat names in the iss parameter of its redirect.
func (c *boatClient) issuer() string {
	u, err := url.Parse(c.cfg.AuthorizeURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// tokenResponse is boat's answer to a token request.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// oauthError is an OAuth error answer, such as invalid_grant.
type oauthError struct {
	Status      int
	Code        string
	Description string
}

func (e *oauthError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("boat answered %d %s: %s", e.Status, e.Code, e.Description)
	}
	return fmt.Sprintf("boat answered %d %s", e.Status, e.Code)
}

// isInvalidGrant reports whether boat refused the grant itself: the refresh
// token (or code) is wrong, used, expired or revoked.
func isInvalidGrant(err error) bool {
	var oe *oauthError
	return errors.As(err, &oe) && oe.Code == "invalid_grant"
}

// retryable reports whether a token request may be sent again: no answer
// arrived, or boat failed on its side.
func retryable(err error) bool {
	var oe *oauthError
	if errors.As(err, &oe) {
		return oe.Status >= 500 || oe.Status == http.StatusTooManyRequests
	}
	return !errors.Is(err, context.Canceled)
}

func (c *boatClient) form(vals url.Values) url.Values {
	vals.Set("client_id", c.cfg.ClientID)
	if c.cfg.ClientSecret != "" {
		vals.Set("client_secret", c.cfg.ClientSecret)
	}
	return vals
}

// post sends one form to an OAuth endpoint and decodes a JSON answer into
// out (when not nil). Errors never include the form.
func (c *boatClient) post(ctx context.Context, endpoint string, form url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, c.attemptWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		// The URL holds no secret, but keep the error short.
		return fmt.Errorf("boat could not be reached: %w", errors.Unwrap(err))
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("boat's answer was cut off: %w", err)
	}
	if res.StatusCode/100 != 2 {
		oe := &oauthError{Status: res.StatusCode}
		var e struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		if json.Unmarshal(body, &e) == nil {
			oe.Code, oe.Description = e.Error, truncate(e.Description, 300)
		}
		if oe.Code == "" {
			oe.Code = "http_error"
		}
		return oe
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return &oauthError{Status: res.StatusCode, Code: "bad_response", Description: "the answer is not valid JSON"}
	}
	return nil
}

// token sends a token request, and sends the identical request again while
// no answer arrives, within the retry window.
func (c *boatClient) token(ctx context.Context, form url.Values) (tokenResponse, error) {
	form = c.form(form)
	start := time.Now()
	wait := c.retryBase
	for {
		var tr tokenResponse
		err := c.post(ctx, c.cfg.TokenURL, form, &tr)
		if err == nil {
			if tr.AccessToken == "" {
				return tr, &oauthError{Status: http.StatusOK, Code: "bad_response", Description: "no access_token in the answer"}
			}
			return tr, nil
		}
		if !retryable(err) || time.Since(start)+wait > c.retryWindow || ctx.Err() != nil {
			return tr, err
		}
		select {
		case <-ctx.Done():
			return tr, err
		case <-time.After(wait):
		}
		wait *= 2
	}
}

// exchange trades an authorization code for tokens.
func (c *boatClient) exchange(ctx context.Context, code, verifier, redirectURI string) (tokenResponse, error) {
	return c.token(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	})
}

// refresh trades a refresh token for a new pair.
func (c *boatClient) refresh(ctx context.Context, refreshToken string) (tokenResponse, error) {
	return c.token(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
}

// revoke gives up the grant behind a token.
func (c *boatClient) revoke(ctx context.Context, token, hint string) error {
	return c.post(ctx, c.cfg.RevokeURL, c.form(url.Values{"token": {token}, "token_type_hint": {hint}}), nil)
}

// boatAccount is what sign-in reads from GET /me.
type boatAccount struct {
	ID          string
	DisplayName string
}

// me reads the account an access token belongs to.
func (c *boatClient) me(ctx context.Context, accessToken string) (boatAccount, error) {
	ctx, cancel := context.WithTimeout(ctx, c.attemptWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.APIURL+"/me", nil)
	if err != nil {
		return boatAccount{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return boatAccount{}, fmt.Errorf("boat could not be reached: %w", errors.Unwrap(err))
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	if err != nil {
		return boatAccount{}, err
	}
	if res.StatusCode != http.StatusOK {
		return boatAccount{}, fmt.Errorf("boat answered %d to GET /me", res.StatusCode)
	}
	var m struct {
		User struct {
			ID          string `json:"id"`
			Login       string `json:"login"`
			DisplayName string `json:"displayName"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return boatAccount{}, errors.New("boat's answer to GET /me is not valid JSON")
	}
	if m.User.ID == "" || len(m.User.ID) > 200 || hasNUL(m.User.ID) {
		return boatAccount{}, errors.New("boat's answer to GET /me has no account id")
	}
	name := m.User.DisplayName
	if name == "" {
		name = m.User.Login
	}
	if hasNUL(name) {
		name = ""
	}
	return boatAccount{ID: m.User.ID, DisplayName: truncate(name, 200)}, nil
}

// truncate cuts s to at most n bytes, on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
