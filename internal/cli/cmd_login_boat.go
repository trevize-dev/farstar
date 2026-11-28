package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

// boatLoginTimeout bounds how long login --boat waits for the browser.
var boatLoginTimeout = 5 * time.Minute

type boatLoginResult struct {
	OK          bool   `json:"ok"`
	APIURL      string `json:"api_url"`
	ConfigPath  string `json:"config_path"`
	Verified    bool   `json:"verified"`
	TenantID    string `json:"tenant_id"`
	DisplayName string `json:"display_name"`
}

// boatCallback is what the browser brought back to the loopback listener.
type boatCallback struct {
	code, err, desc string
}

func randomURLSafe(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

var boatDonePage = template.Must(template.New("done").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Farstar</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:36rem;margin:4rem auto;padding:0 1rem}</style></head>
<body><h1>{{.Title}}</h1><p>{{.Message}}</p></body></html>
`))

// loginBoat signs in with boat through the control plane: it opens the
// browser at /auth/boat/start with a loopback redirect, waits for the code
// and trades it, with its PKCE verifier, for an API key.
func (a *app) loginBoat(ctx context.Context, noVerify bool) error {
	s, err := a.resolveSettings()
	if err != nil {
		return err
	}
	if s.apiURL == "" {
		if !isTerminal(a.stdin) {
			return usagef("an API URL is required: pass --api-url or set %s", envAPIURL)
		}
		if s.apiURL, err = a.promptLine("API URL"); err != nil {
			return err
		}
		s.apiURL = strings.TrimRight(s.apiURL, "/")
	}
	if err := validateAPIURL(s.apiURL); err != nil {
		return err
	}
	if plainHTTPRemote(s.apiURL) {
		fmt.Fprintf(a.stderr, "farstar: warning: %s is plain http: the API key travels unencrypted; use https\n", s.apiURL)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("could not listen on 127.0.0.1 for the sign-in: %w", err)
	}
	redirectURI := "http://" + ln.Addr().String() + "/callback"
	state, verifier := randomURLSafe(32), randomURLSafe(48)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	got := make(chan boatCallback, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/callback" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		cb := boatCallback{code: q.Get("code"), err: q.Get("error"), desc: q.Get("error_description")}
		title, msg := "Signed in", "You can close this tab and go back to the terminal."
		if cb.err != "" || cb.code == "" {
			title, msg = "Sign-in failed", signInError(cb)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = boatDonePage.Execute(w, struct{ Title, Message string }{title, msg})
		select {
		case got <- cb:
		default:
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	start := s.apiURL + "/auth/boat/start?" + url.Values{
		"redirect_uri": {redirectURI}, "state": {state},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}.Encode()
	fmt.Fprintf(a.stderr, "Opening your browser to sign in with boat. If it does not open, visit:\n  %s\n", start)
	if err := openBrowser(start); err != nil {
		fmt.Fprintf(a.stderr, "farstar: could not open a browser: %v\n", err)
	}

	wait, cancel := context.WithTimeout(ctx, boatLoginTimeout)
	defer cancel()
	var cb boatCallback
	select {
	case cb = <-got:
	case <-wait.Done():
		return fmt.Errorf("sign-in with boat did not finish within %s; nothing was saved", boatLoginTimeout)
	}
	if cb.err != "" || cb.code == "" {
		return fmt.Errorf("sign-in with boat failed, nothing was saved: %s", signInError(cb))
	}

	tok, err := a.exchangeSignInCode(ctx, s.apiURL, cb.code, verifier, redirectURI)
	if err != nil {
		return err
	}
	s.apiKey = tok.APIKey
	if !noVerify {
		if _, err := newAPI(a.http, s).connections.ListProviders(ctx, connect.NewRequest(&farstarv1.ListProvidersRequest{})); err != nil {
			ce := classify(err)
			ce.msg = "login failed, nothing was saved: " + ce.msg
			return ce
		}
	}
	path, err := saveConfig(fileConfig{APIURL: s.apiURL, APIKey: s.apiKey})
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(boatLoginResult{OK: true, APIURL: s.apiURL, ConfigPath: path, Verified: !noVerify, TenantID: tok.TenantID, DisplayName: tok.DisplayName})
	}
	who := tok.DisplayName
	if who == "" {
		who = "your boat account"
	}
	fmt.Fprintf(a.stdout, "Signed in to %s as %s\nSaved to %s\n", s.apiURL, who, path)
	return nil
}

func signInError(cb boatCallback) string {
	switch {
	case cb.desc != "":
		return cb.desc
	case cb.err == "access_denied":
		return "the sign-in was cancelled"
	case cb.err != "":
		return cb.err
	}
	return "no code came back"
}

type signInToken struct {
	APIKey      string `json:"api_key"`
	TenantID    string `json:"tenant_id"`
	DisplayName string `json:"display_name"`
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

func (a *app) exchangeSignInCode(ctx context.Context, apiURL, code, verifier, redirectURI string) (signInToken, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirectURI}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/auth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return signInToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := a.http.Do(req)
	if err != nil {
		return signInToken{}, fmt.Errorf("could not reach the control plane: %w", err)
	}
	defer res.Body.Close()
	var tok signInToken
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&tok); err != nil {
		return signInToken{}, fmt.Errorf("the control plane answered %d without a valid token response", res.StatusCode)
	}
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(tok.APIKey, "fsk_") {
		msg := tok.Description
		if msg == "" {
			msg = tok.Error
		}
		if msg == "" {
			msg = res.Status
		}
		return signInToken{}, errors.New("sign-in with boat failed, nothing was saved: " + msg)
	}
	return tok, nil
}
