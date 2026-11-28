package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
)

// Environment variables that override the saved config.
const (
	envAPIURL = "FARSTAR_API_URL"
	envAPIKey = "FARSTAR_API_KEY"
)

// fileConfig is the content of config.json.
type fileConfig struct {
	APIURL string `json:"api_url"`
	APIKey string `json:"api_key"`
	// Local marks a login that "farstar local" saved for the server on this
	// machine; the CLI starts that server again when it is not running.
	Local bool `json:"local,omitempty"`
	// SSH is the "user@host" of a server reached through an SSH tunnel
	// ("farstar login --ssh"). APIURL is then the server's own loopback
	// address, as seen on that host.
	SSH string `json:"ssh,omitempty"`
	// Tunnel lists the host:port addresses, as seen on the SSH host, that
	// are reached through the tunnel: the control plane and the relay.
	Tunnel []string `json:"tunnel,omitempty"`
}

// configPath returns $XDG_CONFIG_HOME/farstar/config.json, falling back to
// ~/.config/farstar/config.json.
func configPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" || !filepath.IsAbs(dir) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot find the home directory: %w", err)
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "farstar", "config.json"), nil
}

// loadConfig reads the saved config. A missing file is an empty config.
func loadConfig() (fileConfig, error) {
	var cfg fileConfig
	path, err := configPath()
	if err != nil {
		return cfg, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	return cfg, nil
}

// saveConfig writes the config with mode 0600, replacing the file atomically.
func saveConfig(cfg fileConfig) (string, error) {
	path, err := configPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.json")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return "", err
	}
	if err := errors.Join(tmp.Chmod(0o600), tmp.Close()); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}

// settings is the resolved API URL and key, and where each came from:
// "flag", "env", "config" or "" when unset.
type settings struct {
	apiURL    string
	apiKey    string
	urlSource string
	keySource string
	// local and ssh come from the saved config, and only count when the
	// URL does too.
	local  bool
	ssh    string
	tunnel []string
}

// resolveSettings applies the precedence flag > environment > saved config.
func (a *app) resolveSettings() (settings, error) {
	cfg, err := loadConfig()
	if err != nil {
		return settings{}, err
	}
	pick := func(flagVal, envName, fileVal string) (string, string) {
		switch {
		case flagVal != "":
			return flagVal, "flag"
		case os.Getenv(envName) != "":
			return os.Getenv(envName), "env"
		case fileVal != "":
			return fileVal, "config"
		}
		return "", ""
	}
	var s settings
	s.apiURL, s.urlSource = pick(a.flagURL, envAPIURL, cfg.APIURL)
	s.apiKey, s.keySource = pick(a.flagKey, envAPIKey, cfg.APIKey)
	s.apiURL = strings.TrimRight(strings.TrimSpace(s.apiURL), "/")
	s.apiKey = strings.TrimSpace(s.apiKey)
	if s.urlSource == "config" {
		s.local, s.ssh, s.tunnel = cfg.Local, cfg.SSH, cfg.Tunnel
	}
	return s, nil
}

func validateAPIURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return usagef("the API URL must look like https://api.example.com, got %q", raw)
	}
	if u.User != nil {
		// The key goes in a header; a user and password in the URL would
		// be sent and stored as well, and printed in errors.
		return usagef("the API URL must not contain a user name or password; pass the key with --api-key")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return usagef("the API URL must not have a query or fragment, got %q", raw)
	}
	return nil
}

// plainHTTPRemote reports whether raw is a plain http:// URL to a host that
// is not on this machine or a private network, where the API key or a
// sandbox token would cross the internet unencrypted.
func plainHTTPRemote(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	return !localHost(u.Hostname())
}

// localHost reports whether host is this machine, a private or link-local
// address, or a name that only resolves locally.
func localHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || h == "host.docker.internal" ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") || !strings.Contains(h, ".") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// api is the set of control-plane clients for one API URL and key.
type api struct {
	settings    settings
	sandboxes   farstarv1connect.SandboxServiceClient
	connections farstarv1connect.ConnectionServiceClient
	secrets     farstarv1connect.SecretServiceClient
	stores      farstarv1connect.SecretStoreServiceClient
	pools       farstarv1connect.PoolServiceClient
	usage       farstarv1connect.UsageServiceClient
}

func newAPI(hc *http.Client, s settings) *api {
	auth := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+s.apiKey)
			return next(ctx, req)
		}
	})
	opts := connect.WithInterceptors(auth)
	return &api{
		settings:    s,
		sandboxes:   farstarv1connect.NewSandboxServiceClient(hc, s.apiURL, opts),
		connections: farstarv1connect.NewConnectionServiceClient(hc, s.apiURL, opts),
		secrets:     farstarv1connect.NewSecretServiceClient(hc, s.apiURL, opts),
		stores:      farstarv1connect.NewSecretStoreServiceClient(hc, s.apiURL, opts),
		pools:       farstarv1connect.NewPoolServiceClient(hc, s.apiURL, opts),
		usage:       farstarv1connect.NewUsageServiceClient(hc, s.apiURL, opts),
	}
}

// api returns the control-plane clients, failing with a pointer to
// "farstar login" when the URL or key is not configured.
func (a *app) api() (*api, error) {
	a.apiOnce.Do(func() {
		s, err := a.resolveSettings()
		if err != nil {
			a.apiErr = err
			return
		}
		// Nothing configured, or the saved login of the local server: make
		// sure the local server runs. A remote login never starts one.
		if (s.apiURL == "" && s.apiKey == "") || (s.local && s.keySource == "config") {
			if started, err := a.autoStartLocal(s); err != nil {
				a.apiErr = err
				return
			} else if started != nil {
				s = *started
			}
		}
		if s.apiURL == "" || s.apiKey == "" {
			missing := "an API URL and an API key"
			switch {
			case s.apiURL != "":
				missing = "an API key"
			case s.apiKey != "":
				missing = "an API URL"
			}
			a.apiErr = &cliError{
				code: "not_configured",
				msg:  "not logged in: " + missing + " is required",
				hint: "run 'farstar login --api-url URL --api-key KEY' or set " + envAPIURL + " and " + envAPIKey,
				exit: exitError,
			}
			return
		}
		if err := validateAPIURL(s.apiURL); err != nil {
			a.apiErr = err
			return
		}
		if err := a.useTransport(s); err != nil {
			a.apiErr = err
			return
		}
		a.apiVal = newAPI(a.http, s)
	})
	return a.apiVal, a.apiErr
}

// ---------------------------------------------------------------------------
// Sandbox tokens
// ---------------------------------------------------------------------------

// Sandbox token scopes, as accepted by CreateSandboxToken.
const (
	scopeExec  = "exec"
	scopeFiles = "files"
	scopePorts = "ports"
)

// tokenTTL is how long the tokens minted for a single command live. The
// relay checks a token when a request starts, so a long-running exec or
// terminal outlives its token without trouble.
const tokenTTL = 5 * time.Minute

// tokenSlack is how close to expiry a cached token is still handed out.
const tokenSlack = 30 * time.Second

// sandboxToken is a token held in memory for this process only.
type sandboxToken struct {
	token   string
	scopes  []string
	expires time.Time
}

func (t sandboxToken) covers(scopes []string) bool {
	for _, want := range scopes {
		found := false
		for _, have := range t.scopes {
			if have == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// rememberToken keeps a token in memory. Tokens are never written to disk.
func (a *app) rememberToken(id string, t sandboxToken) {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()
	live := a.tokens[id][:0]
	for _, old := range a.tokens[id] {
		if time.Until(old.expires) > tokenSlack {
			live = append(live, old)
		}
	}
	a.tokens[id] = append(live, t)
}

// token returns a sandbox token carrying scopes, reusing one this process
// already holds and otherwise minting a short-lived one with exactly those
// scopes.
func (a *app) token(ctx context.Context, id string, scopes ...string) (string, error) {
	a.tokenMu.Lock()
	for _, t := range a.tokens[id] {
		if t.covers(scopes) && time.Until(t.expires) > tokenSlack {
			a.tokenMu.Unlock()
			return t.token, nil
		}
	}
	a.tokenMu.Unlock()

	t, err := a.mintToken(ctx, id, tokenTTL, scopes...)
	if err != nil {
		return "", err
	}
	a.rememberToken(id, t)
	return t.token, nil
}

func (a *app) mintToken(ctx context.Context, id string, ttl time.Duration, scopes ...string) (sandboxToken, error) {
	api, err := a.api()
	if err != nil {
		return sandboxToken{}, err
	}
	resp, err := api.sandboxes.CreateSandboxToken(ctx, connect.NewRequest(&farstarv1.CreateSandboxTokenRequest{
		SandboxId: id,
		Scopes:    scopes,
		Ttl:       durationpb.New(ttl),
	}))
	if err != nil {
		return sandboxToken{}, err
	}
	if resp.Msg.GetToken() == "" {
		return sandboxToken{}, failf("error", "the control plane returned an empty sandbox token")
	}
	t := sandboxToken{token: resp.Msg.GetToken(), scopes: scopes, expires: time.Now().Add(ttl)}
	if exp := resp.Msg.GetExpiresAt(); exp != nil {
		t.expires = exp.AsTime()
	}
	return t, nil
}
