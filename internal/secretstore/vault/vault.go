// Package vault is the HashiCorp Vault secret store driver: KV version 2,
// authenticated by token or by AppRole, over Vault's plain HTTP API.
//
// The Vault SDK is deliberately not used: the driver needs four endpoints,
// and going through secretstore.NewHTTPClient keeps every request under the
// address policy and the no-redirect rule.
package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"farstar.sh/farstar/internal/secretstore"
)

// Kind is the store kind this package registers.
const Kind = "vault"

func init() { secretstore.Register(Kind, Open) }

// Auth methods.
const (
	AuthToken   = "token"
	AuthAppRole = "approle"
)

// Config is the non-secret configuration of a Vault store, stored as JSON.
type Config struct {
	// Address is the Vault URL, such as https://vault.example.com:8200.
	Address string `json:"address"`
	// Mount is the KV v2 mount path; "secret" when empty.
	Mount string `json:"mount,omitempty"`
	// Namespace is the Vault Enterprise namespace, if any.
	Namespace string `json:"namespace,omitempty"`
	// CACert is a PEM bundle trusted for Vault's certificate, in addition
	// to the system roots.
	CACert string `json:"ca_cert,omitempty"`
	// AuthMethod is AuthToken or AuthAppRole.
	AuthMethod string `json:"auth_method"`
	// AppRoleMount is the AppRole auth mount; "approle" when empty.
	AppRoleMount string `json:"approle_mount,omitempty"`
}

// Credentials are the secret part, stored sealed.
type Credentials struct {
	Token    string `json:"token,omitempty"`
	RoleID   string `json:"role_id,omitempty"`
	SecretID string `json:"secret_id,omitempty"`
}

// Validate checks c and fills in defaults.
func (c *Config) Validate(creds Credentials, opts secretstore.Options) error {
	if _, err := secretstore.ValidateURL(c.Address, opts); err != nil {
		return err
	}
	if c.Mount == "" {
		c.Mount = "secret"
	}
	if c.AppRoleMount == "" {
		c.AppRoleMount = "approle"
	}
	for name, p := range map[string]string{"mount": c.Mount, "approle_mount": c.AppRoleMount} {
		if !validPath(p) {
			return &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: " + name + " must be a path of letters, digits, '-', '_', '.' and '/'"}
		}
	}
	if c.Namespace != "" && !validPath(c.Namespace) {
		return &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: namespace must be a path of letters, digits, '-', '_', '.' and '/'"}
	}
	switch c.AuthMethod {
	case AuthToken:
		if creds.Token == "" || creds.RoleID != "" || creds.SecretID != "" {
			return &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: token auth needs a token, and only a token"}
		}
	case AuthAppRole:
		if creds.RoleID == "" || creds.SecretID == "" || creds.Token != "" {
			return &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: approle auth needs a role_id and a secret_id"}
		}
	default:
		return &secretstore.Error{Code: secretstore.CodeConfig, Msg: `vault: auth_method must be "token" or "approle"`}
	}
	for _, v := range []string{creds.Token, creds.RoleID, creds.SecretID} {
		if len(v) > 4096 || strings.ContainsAny(v, "\r\n\x00") {
			return &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: credentials must be single-line values of at most 4096 bytes"}
		}
	}
	return nil
}

// validPath accepts Vault mount and namespace paths without traversal.
func validPath(p string) bool {
	p = strings.Trim(p, "/")
	if p == "" || len(p) > 256 {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
	}
	return true
}

// ValidSecretPath reports whether p can name a secret: the same rules as a
// mount path, so a reference cannot climb out of the mount.
func ValidSecretPath(p string) bool { return validPath(p) }

// Store is one configured Vault.
type Store struct {
	cfg   Config
	creds Credentials
	base  *url.URL
	httpc *http.Client
	now   func() time.Time

	mu      sync.Mutex
	token   string    // AppRole login token; creds.Token for token auth
	expires time.Time // zero: does not expire (or unknown)
	ttl     time.Duration
	renew   bool
}

// Open implements secretstore.Factory.
func Open(config, credentials []byte, opts secretstore.Options) (secretstore.Store, error) {
	var cfg Config
	var creds Credentials
	if err := json.Unmarshal(config, &cfg); err != nil {
		return nil, &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: the stored configuration is not valid"}
	}
	if err := json.Unmarshal(credentials, &creds); err != nil {
		return nil, &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: the stored credentials are not valid"}
	}
	return New(cfg, creds, opts)
}

// New returns a Store for cfg.
func New(cfg Config, creds Credentials, opts secretstore.Options) (*Store, error) {
	if err := cfg.Validate(creds, opts); err != nil {
		return nil, err
	}
	base, _ := secretstore.ValidateURL(cfg.Address, opts)
	httpc, err := secretstore.NewHTTPClient(secretstore.HTTPOptions{Options: opts, CACert: cfg.CACert})
	if err != nil {
		return nil, err
	}
	s := &Store{cfg: cfg, creds: creds, base: base, httpc: httpc, now: time.Now}
	if cfg.AuthMethod == AuthToken {
		s.token = creds.Token
	}
	return s, nil
}

// errStatus is a non-2xx answer; the body is never kept.
type errStatus struct{ code int }

func (e errStatus) Error() string { return "vault: status " + strconv.Itoa(e.code) }

// maxBody caps what is read of a Vault response.
const maxBody = 1 << 20

// do sends one request and decodes a JSON answer into out. The response
// body is read only to decode it; it never reaches an error.
func (s *Store) do(ctx context.Context, method, path string, token string, body any, out any) error {
	u := *s.base
	path, u.RawQuery, _ = strings.Cut(path, "?")
	u.Path = s.base.Path + "/v1/" + strings.TrimLeft(path, "/")
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: the request could not be built"}
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if s.cfg.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", s.cfg.Namespace)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpc.Do(req)
	if err != nil {
		return secretstore.TransportError("vault", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return secretstore.TransportError("vault", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errStatus{resp.StatusCode}
	}
	if out != nil && json.Unmarshal(data, out) != nil {
		return &secretstore.Error{Code: secretstore.CodeUnreachable, Msg: "vault: the answer was not valid JSON"}
	}
	return nil
}

type authResponse struct {
	Auth *struct {
		ClientToken   string `json:"client_token"`
		LeaseDuration int64  `json:"lease_duration"`
		Renewable     bool   `json:"renewable"`
	} `json:"auth"`
}

// currentToken returns a usable token, logging in with AppRole (or renewing
// the login token) when it is missing or close to expiry. force discards
// the current token first, after Vault refused it.
func (s *Store) currentToken(ctx context.Context, force bool) (string, error) {
	if s.cfg.AuthMethod == AuthToken {
		return s.creds.Token, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if force {
		s.token = ""
	}
	if s.token != "" && (s.expires.IsZero() || now.Before(s.expires.Add(-s.ttl/3))) {
		return s.token, nil
	}
	// Renew a renewable token that is near, not past, its expiry.
	if s.token != "" && s.renew && now.Before(s.expires) {
		var ar authResponse
		if err := s.do(ctx, http.MethodPost, "auth/token/renew-self", s.token, map[string]any{}, &ar); err == nil && ar.Auth != nil && ar.Auth.ClientToken != "" {
			s.setToken(ar, now)
			return s.token, nil
		}
	}
	var ar authResponse
	err := s.do(ctx, http.MethodPost, "auth/"+strings.Trim(s.cfg.AppRoleMount, "/")+"/login", "",
		map[string]string{"role_id": s.creds.RoleID, "secret_id": s.creds.SecretID}, &ar)
	if err != nil {
		return "", authError(err)
	}
	if ar.Auth == nil || ar.Auth.ClientToken == "" {
		return "", &secretstore.Error{Code: secretstore.CodeAuth, Msg: "vault: the AppRole login returned no token"}
	}
	s.setToken(ar, now)
	return s.token, nil
}

func (s *Store) setToken(ar authResponse, now time.Time) {
	s.token = ar.Auth.ClientToken
	s.renew = ar.Auth.Renewable
	s.ttl = time.Duration(ar.Auth.LeaseDuration) * time.Second
	s.expires = time.Time{}
	if s.ttl > 0 {
		s.expires = now.Add(s.ttl)
	}
}

func authError(err error) error {
	if st, ok := err.(errStatus); ok {
		switch st.code {
		case 400, 401, 403:
			return &secretstore.Error{Code: secretstore.CodeAuth, Msg: "vault: the credentials were refused"}
		}
		return &secretstore.Error{Code: secretstore.CodeUnreachable, Msg: fmt.Sprintf("vault: login answered %d", st.code)}
	}
	return err
}

type kvResponse struct {
	Data *struct {
		Data     map[string]any `json:"data"`
		Metadata struct {
			Version      int    `json:"version"`
			DeletionTime string `json:"deletion_time"`
			Destroyed    bool   `json:"destroyed"`
		} `json:"metadata"`
	} `json:"data"`
}

// Read implements secretstore.Store.
func (s *Store) Read(ctx context.Context, ref secretstore.Ref) (secretstore.Value, error) {
	if !validPath(ref.Path) || ref.Key == "" {
		return secretstore.Value{}, &secretstore.Error{Code: secretstore.CodeConfig, Msg: "vault: the reference needs a path and a key"}
	}
	path := strings.Trim(s.cfg.Mount, "/") + "/data/" + strings.Trim(ref.Path, "/")
	if ref.Version > 0 {
		path += "?version=" + strconv.Itoa(ref.Version)
	}
	var kv kvResponse
	err := s.withToken(ctx, func(token string) error { return s.get(ctx, path, token, &kv) })
	if err != nil {
		return secretstore.Value{}, readError(err, ref)
	}
	if kv.Data == nil || kv.Data.Data == nil || kv.Data.Metadata.Destroyed || kv.Data.Metadata.DeletionTime != "" {
		return secretstore.Value{}, &secretstore.Error{Code: secretstore.CodeNotFound, Msg: "vault: no secret at " + ref.Path + versionText(ref)}
	}
	raw, ok := kv.Data.Data[ref.Key]
	if !ok {
		return secretstore.Value{}, &secretstore.Error{Code: secretstore.CodeNotFound, Msg: fmt.Sprintf("vault: the secret at %s has no key %q", ref.Path, ref.Key)}
	}
	str, ok := raw.(string)
	if !ok {
		return secretstore.Value{}, &secretstore.Error{Code: secretstore.CodeInvalid, Msg: fmt.Sprintf("vault: key %q at %s is not a string", ref.Key, ref.Path)}
	}
	return secretstore.Value{Data: str, Version: strconv.Itoa(kv.Data.Metadata.Version)}, nil
}

// get is a GET whose path may carry a query.
func (s *Store) get(ctx context.Context, pathQuery, token string, out any) error {
	return s.do(ctx, http.MethodGet, pathQuery, token, nil, out)
}

// withToken runs fn with a token, and once more with a fresh AppRole login
// when Vault refuses the token (it may have been revoked or expired early).
func (s *Store) withToken(ctx context.Context, fn func(token string) error) error {
	token, err := s.currentToken(ctx, false)
	if err != nil {
		return err
	}
	err = fn(token)
	if st, ok := err.(errStatus); ok && st.code == http.StatusForbidden && s.cfg.AuthMethod == AuthAppRole {
		if token, err = s.currentToken(ctx, true); err != nil {
			return err
		}
		err = fn(token)
	}
	return err
}

func readError(err error, ref secretstore.Ref) error {
	if st, ok := err.(errStatus); ok {
		switch st.code {
		case http.StatusNotFound:
			return &secretstore.Error{Code: secretstore.CodeNotFound, Msg: "vault: no secret at " + ref.Path + versionText(ref)}
		case http.StatusForbidden:
			return &secretstore.Error{Code: secretstore.CodeDenied, Msg: "vault: permission denied reading " + ref.Path}
		case http.StatusUnauthorized:
			return &secretstore.Error{Code: secretstore.CodeAuth, Msg: "vault: the credentials were refused"}
		}
		return &secretstore.Error{Code: secretstore.CodeUnreachable, Msg: fmt.Sprintf("vault: reading %s answered %d", ref.Path, st.code)}
	}
	return err
}

func versionText(ref secretstore.Ref) string {
	if ref.Version > 0 {
		return " (version " + strconv.Itoa(ref.Version) + ")"
	}
	return ""
}

// Test implements secretstore.Store: it logs in (AppRole) and looks up its
// own token, which any valid token may do, then reads ref if one is given.
func (s *Store) Test(ctx context.Context, ref *secretstore.Ref) error {
	err := s.withToken(ctx, func(token string) error {
		return s.do(ctx, http.MethodGet, "auth/token/lookup-self", token, nil, nil)
	})
	if err != nil {
		if _, ok := err.(errStatus); ok {
			return authError(err)
		}
		return err
	}
	if ref != nil {
		_, err := s.Read(ctx, *ref)
		return err
	}
	return nil
}
