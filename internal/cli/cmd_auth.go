package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

func authCommands() []*command {
	return []*command{
		{
			name:  "login",
			short: "Save the control-plane URL and API key",
			long: `Checks the URL and key against the control plane, then saves them to
$XDG_CONFIG_HOME/farstar/config.json (default ~/.config/farstar) with mode 0600.

Values come from the flags, then FARSTAR_API_URL / FARSTAR_API_KEY, then the
saved config. Passing --api-key leaves the key in your shell history; set
FARSTAR_API_KEY or run login in a terminal to be prompted instead.

With --ssh user@host, logs in to a Farstar server on that machine that only
listens on its loopback (set up with the install script's --serve). It reads
the server's API key over SSH and from then on reaches the control plane and
the relay through an SSH tunnel that the CLI opens with your own ssh client
and config when a command needs it. The connection is shared between
commands and closes after 10 idle minutes. No port needs to be open but SSH.

With --boat, signs in with your boat account on a control plane that has
sign-in with boat turned on. The browser opens at the control plane, which
sends you to boat; the CLI waits on a 127.0.0.1 port for the answer and
saves the API key it gets. Your boat tokens stay on the control plane.`,
			example: "FARSTAR_API_KEY=fsk_... farstar login --api-url https://api.example.com\nfarstar login --ssh me@my-vps\nfarstar login --boat --api-url https://cloud.example.com",
			run:     runLogin,
		},
		{
			name:    "logout",
			short:   "Remove the saved config",
			example: "farstar logout",
			run:     runLogout,
		},
		{
			name:  "whoami",
			short: "Check that the saved login works (alias: status)",
			long: `Calls the control plane with the configured URL and key and reports where
each setting came from. The key itself is never printed.`,
			example: "farstar whoami --json",
			run:     runWhoami,
		},
	}
}

// exactArgs fails with a usage error unless pos has exactly n arguments.
func exactArgs(c *command, pos []string, n int) error {
	if len(pos) == n {
		return nil
	}
	if len(pos) < n {
		return usagef("missing argument: usage is 'farstar %s %s' (see 'farstar %s --help')", c.name, c.args, c.name)
	}
	return usagef("unexpected argument %q: usage is 'farstar %s %s'", pos[n], c.name, c.args)
}

// promptLine asks for a non-secret value on the terminal.
func (a *app) promptLine(label string) (string, error) {
	fmt.Fprintf(a.stderr, "%s: ", label)
	line, err := bufio.NewReader(a.stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

type loginResult struct {
	OK         bool   `json:"ok"`
	APIURL     string `json:"api_url"`
	ConfigPath string `json:"config_path"`
	Verified   bool   `json:"verified"`
}

func runLogin(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	noVerify := fs.Bool("no-verify", false, "Save without calling the control plane first")
	sshTarget := fs.String("ssh", "", "Log in to the Farstar server on `user@host` through an SSH tunnel")
	remoteBin := fs.String("remote-farstar", "farstar", "With --ssh: the farstar `command` on the remote machine")
	withBoat := fs.Bool("boat", false, "Sign in with your boat account in the browser instead of passing an API key")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	if *withBoat && *sshTarget != "" {
		return usagef("--boat and --ssh cannot be combined")
	}
	if *sshTarget != "" {
		return a.loginSSH(ctx, *sshTarget, *remoteBin, *noVerify)
	}
	if *withBoat {
		return a.loginBoat(ctx, *noVerify)
	}
	s, err := a.resolveSettings()
	if err != nil {
		return err
	}
	interactive := isTerminal(a.stdin)
	if s.apiURL == "" {
		if !interactive {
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
		fmt.Fprintf(a.stderr, "farstar: warning: %s is plain http: the API key and sandbox tokens travel unencrypted; use https\n", s.apiURL)
	}
	if s.apiKey == "" {
		if !interactive {
			return usagef("an API key is required: pass --api-key or set %s", envAPIKey)
		}
		if s.apiKey, err = a.promptSecret("API key"); err != nil {
			return err
		}
		if s.apiKey == "" {
			return usagef("an API key is required")
		}
	}
	if !*noVerify {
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
		return a.printJSON(loginResult{OK: true, APIURL: s.apiURL, ConfigPath: path, Verified: !*noVerify})
	}
	fmt.Fprintf(a.stdout, "Logged in to %s\nSaved to %s\n", s.apiURL, path)
	return nil
}

type logoutResult struct {
	OK         bool   `json:"ok"`
	ConfigPath string `json:"config_path"`
	Removed    bool   `json:"removed"`
}

func runLogout(_ context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	path, err := configPath()
	if err != nil {
		return err
	}
	if cfg, err := loadConfig(); err == nil && cfg.SSH != "" {
		if t, err := a.tunnel(cfg.SSH); err == nil {
			t.close(context.Background())
		}
	}
	removed := true
	if err := os.Remove(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed = false
	}
	if a.json {
		return a.printJSON(logoutResult{OK: true, ConfigPath: path, Removed: removed})
	}
	if removed {
		fmt.Fprintf(a.stdout, "Removed %s\n", path)
	} else {
		fmt.Fprintln(a.stdout, "Not logged in")
	}
	return nil
}

type whoamiResult struct {
	OK           bool     `json:"ok"`
	APIURL       string   `json:"api_url"`
	APIURLSource string   `json:"api_url_source"`
	APIKeySource string   `json:"api_key_source"`
	SSH          string   `json:"ssh,omitempty"`
	Local        bool     `json:"local,omitempty"`
	Providers    []string `json:"providers"`
	Connections  int      `json:"connections"`
}

func runWhoami(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	providers, err := api.connections.ListProviders(ctx, connect.NewRequest(&farstarv1.ListProvidersRequest{}))
	if err != nil {
		return err
	}
	conns, err := api.connections.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	if err != nil {
		return err
	}
	res := whoamiResult{
		OK:           true,
		APIURL:       api.settings.apiURL,
		APIURLSource: api.settings.urlSource,
		APIKeySource: api.settings.keySource,
		SSH:          api.settings.ssh,
		Local:        api.settings.local,
		Providers:    []string{},
		Connections:  len(conns.Msg.GetConnections()),
	}
	for _, p := range providers.Msg.GetProviders() {
		res.Providers = append(res.Providers, p.GetName())
	}
	if a.json {
		return a.printJSON(res)
	}
	fmt.Fprintf(a.stdout, "OK\nAPI URL:      %s (from %s)\nAPI key:      set (from %s)\nProviders:    %s\nConnections:  %d\n",
		res.APIURL, res.APIURLSource, res.APIKeySource, orDash(strings.Join(res.Providers, ", ")), res.Connections)
	switch {
	case res.SSH != "":
		fmt.Fprintf(a.stdout, "Via:          SSH tunnel to %s\n", res.SSH)
	case res.Local:
		fmt.Fprintln(a.stdout, "Via:          local server on this machine ('farstar local status')")
	}
	return nil
}
