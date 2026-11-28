package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"farstar.sh/farstar/internal/local"
)

// LocalServe runs "farstar local serve" in the foreground. The farstar
// binary sets it; it is nil in tests and other embedders, which also turns
// off starting the local server automatically.
var LocalServe func(ctx context.Context) error

// envNoAutoStart turns off starting the local server automatically.
const envNoAutoStart = "FARSTAR_NO_AUTOSTART"

func localCommands() []*command {
	return []*command{
		{
			name:  "local start",
			short: "Start a Farstar server on this machine in the background",
			long: `Starts the control plane, relay and egress proxy on this machine, with an
embedded PostgreSQL, and waits until they are ready. Nothing needs to be set up
first: on the first start it generates keys and an API key, downloads
PostgreSQL once, and adds a Docker connection named "local" when Docker is
available. When you are not logged in anywhere else, it also saves a login for
this server, so every other command just works.

Any command that needs the API starts the local server by itself when no
login is configured; this command is for doing it explicitly.

State lives in $XDG_DATA_HOME/farstar (default ~/.local/share/farstar), or
FARSTAR_LOCAL_DIR. See docs/local.md.`,
			example: "farstar local start",
			run:     runLocalStart,
		},
		{
			name:    "local stop",
			short:   "Stop the local server",
			long:    "Stops the server and its PostgreSQL. Sandboxes stay as they are: Docker containers keep running and are reconciled on the next start.",
			example: "farstar local stop",
			run:     runLocalStop,
		},
		{
			name:    "local status",
			short:   "Show whether the local server runs, and where its state is",
			example: "farstar local status --json",
			run:     runLocalStatus,
		},
		{
			name:    "local logs",
			short:   "Print the local server's log",
			example: "farstar local logs -n 50 --follow",
			run:     runLocalLogs,
		},
		{
			name:  "local serve",
			short: "Run the local server in the foreground (for systemd and debugging)",
			long: `Runs what 'farstar local start' runs in the background, in the foreground,
until interrupted. A systemd unit uses this.`,
			example: "farstar local serve",
			run:     runLocalServe,
		},
		{
			name:  "local credentials",
			short: "Print the local server's API URL and API key",
			long: `Prints the API URL and the bootstrap API key of the local server. 'farstar
login --ssh' runs this on the remote machine to log in through the tunnel.
The output contains the API key.`,
			example: "farstar local credentials --json",
			run:     runLocalCredentials,
		},
	}
}

func (a *app) context() context.Context {
	if a.runCtx != nil {
		return a.runCtx
	}
	return context.Background()
}

func localLayout() (local.Layout, error) {
	l, err := local.DefaultLayout()
	if err != nil {
		return l, failf("error", "%v", err)
	}
	return l, nil
}

func localUnavailable() error {
	return &cliError{code: "unsupported", msg: "this build of farstar cannot run a local server", exit: exitError}
}

// startLocal starts the local server unless it is ready, printing one line
// to stderr when it has to start it.
func (a *app) startLocal(ctx context.Context, l local.Layout, announce bool) (local.Status, bool, error) {
	if st := local.GetStatus(ctx, l); st.Ready {
		return st, false, nil
	} else if announce {
		line := "farstar: starting a local server (state in " + l.Root + "; stop it with 'farstar local stop')"
		if !st.Initialized {
			line += "; the first start downloads PostgreSQL"
		}
		fmt.Fprintln(a.stderr, line)
	}
	exe, err := os.Executable()
	if err != nil {
		return local.Status{}, false, err
	}
	st, err := local.Start(ctx, l, local.StartOptions{Executable: exe})
	if err != nil {
		return st, false, &cliError{code: "local_start_failed", msg: "could not start the local server: " + err.Error(), hint: "see 'farstar local logs' and docs/local.md", exit: exitError}
	}
	return st, true, nil
}

// saveLocalLogin saves a login for the local server unless another login is
// saved, and keeps a saved local login in step with the server's key.
func saveLocalLogin(state local.State) (saved bool, err error) {
	cfg, err := loadConfig()
	if err != nil {
		return false, err
	}
	if cfg.APIURL != "" && !cfg.Local {
		return false, nil // a login of its own: leave it alone
	}
	want := fileConfig{APIURL: state.APIURL(), APIKey: state.APIKey, Local: true}
	if cfg.APIURL == want.APIURL && cfg.APIKey == want.APIKey && cfg.Local {
		return false, nil
	}
	_, err = saveConfig(want)
	return err == nil, err
}

// autoStartLocal starts the local server for a command that needs the API
// when no login is configured, or when the saved login is the local one. It
// returns nil when it did nothing.
func (a *app) autoStartLocal(s settings) (*settings, error) {
	if LocalServe == nil || os.Getenv(envNoAutoStart) != "" || s.ssh != "" {
		return nil, nil
	}
	l, err := localLayout()
	if err != nil {
		return nil, err
	}
	if _, _, err := a.startLocal(a.context(), l, true); err != nil {
		return nil, err
	}
	state, err := local.LoadState(l)
	if err != nil {
		return nil, err
	}
	if _, err := saveLocalLogin(state); err != nil {
		return nil, err
	}
	out := s
	out.apiURL, out.urlSource = state.APIURL(), "local"
	out.apiKey, out.keySource = state.APIKey, "local"
	out.local = true
	return &out, nil
}

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// useTransport makes the CLI reach the API and the relay: through the SSH
// tunnel for an SSH login, and with host.docker.internal mapped to loopback
// for a local server (that is the relay URL Docker sandboxes are given).
//
// For those two kinds of login the dialer is also installed for the whole
// process, because some connections (port forwards, exposures) are made by
// clients of their own. It only diverts the exact addresses of the server,
// so every other connection is dialled as before.
func (a *app) useTransport(s settings) error {
	if a.http == nil || (a.http.Transport != nil && a.http.Transport != http.DefaultTransport) {
		return nil // a client of the caller's own, as in tests
	}
	var wrap func(next dialFunc) dialFunc
	switch {
	case s.ssh != "":
		tun, err := a.tunnel(s.ssh)
		if err != nil {
			return err
		}
		through := map[string]bool{}
		for _, addr := range append([]string{hostPort(s.apiURL)}, s.tunnel...) {
			if addr != "" {
				through[addr] = true
			}
		}
		wrap = func(next dialFunc) dialFunc {
			return func(ctx context.Context, network, addr string) (net.Conn, error) {
				if through[addr] {
					return tun.dial(ctx, network, addr)
				}
				return next(ctx, network, addr)
			}
		}
	case s.local || isLoopbackURL(s.apiURL):
		wrap = func(next dialFunc) dialFunc { return local.RewriteDial("host.docker.internal", next) }
	default:
		return nil
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil
	}
	t := base.Clone()
	t.DialContext = wrap(dialerOf(t))
	if s.ssh != "" {
		t.Proxy = nil
	}
	a.http = &http.Client{Transport: t}
	if (s.ssh != "" || s.local) && processWideDial {
		installProcessDial.Do(func() {
			for _, pt := range []*http.Transport{base, upgradeTransport()} {
				if pt != nil {
					pt.DialContext = wrap(dialerOf(pt))
				}
			}
		})
	}
	return nil
}

// installProcessDial guards the process-wide dialer: one login per process.
var installProcessDial sync.Once

// processWideDial is turned off by tests, which run many logins in one
// process.
var processWideDial = true

func upgradeTransport() *http.Transport {
	t, _ := upgradeClient.Transport.(*http.Transport)
	return t
}

func dialerOf(t *http.Transport) dialFunc {
	if t.DialContext != nil {
		return t.DialContext
	}
	return (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
}

// hostPort returns the host:port a URL connects to.
func hostPort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Port() != "" {
		return u.Host
	}
	if u.Scheme == "https" {
		return net.JoinHostPort(u.Hostname(), "443")
	}
	return net.JoinHostPort(u.Hostname(), "80")
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

type localStartResult struct {
	OK         bool   `json:"ok"`
	Started    bool   `json:"started"`
	PID        int    `json:"pid"`
	APIURL     string `json:"api_url"`
	StateDir   string `json:"state_dir"`
	Log        string `json:"log"`
	LoginSaved bool   `json:"login_saved"`
}

func runLocalStart(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	if LocalServe == nil {
		return localUnavailable()
	}
	l, err := localLayout()
	if err != nil {
		return err
	}
	st, started, err := a.startLocal(ctx, l, false)
	if err != nil {
		return err
	}
	state, err := local.LoadState(l)
	if err != nil {
		return err
	}
	saved, err := saveLocalLogin(state)
	if err != nil {
		return err
	}
	res := localStartResult{OK: true, Started: started, PID: st.PID, APIURL: st.APIURL, StateDir: l.Root, Log: st.Log, LoginSaved: saved}
	if a.json {
		return a.printJSON(res)
	}
	verb := "Already running"
	if started {
		verb = "Started"
	}
	fmt.Fprintf(a.stdout, "%s: local Farstar server (pid %d)\nAPI:    %s\nState:  %s\nLog:    %s\n", verb, st.PID, st.APIURL, l.Root, st.Log)
	if saved {
		fmt.Fprintln(a.stdout, "Saved a login for it; try: farstar create --image debian:stable-slim")
	}
	return nil
}

type localStopResult struct {
	OK      bool `json:"ok"`
	Stopped bool `json:"stopped"`
}

func runLocalStop(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	l, err := localLayout()
	if err != nil {
		return err
	}
	stopped, err := local.Stop(ctx, l, 45*time.Second)
	if err != nil {
		return failf("error", "%v", err)
	}
	if a.json {
		return a.printJSON(localStopResult{OK: true, Stopped: stopped})
	}
	if stopped {
		fmt.Fprintln(a.stdout, "Stopped the local server")
	} else {
		fmt.Fprintln(a.stdout, "The local server is not running")
	}
	return nil
}

func runLocalStatus(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	l, err := localLayout()
	if err != nil {
		return err
	}
	st := local.GetStatus(ctx, l)
	if a.json {
		return a.printJSON(st)
	}
	state := "stopped"
	switch {
	case st.Ready:
		state = fmt.Sprintf("running (pid %d)", st.PID)
	case st.Running:
		state = fmt.Sprintf("starting or unhealthy (pid %d)", st.PID)
	case !st.Initialized:
		state = "never started"
	}
	fmt.Fprintf(a.stdout, "Server: %s\nAPI:    %s\nState:  %s\nLog:    %s\n", state, orDash(st.APIURL), st.Dir, st.Log)
	return nil
}

func runLocalLogs(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	n := fs.Int("n", 100, "Number of `lines` to print (-1 for all)")
	follow := fs.Bool("follow", false, "Keep printing new lines until interrupted")
	fs.BoolVar(follow, "f", false, "Short for --follow")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	l, err := localLayout()
	if err != nil {
		return err
	}
	if err := local.TailLog(ctx, l, *n, *follow, a.stdout); err != nil {
		return failf("not_found", "%v", err)
	}
	return nil
}

func runLocalServe(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	if LocalServe == nil {
		return localUnavailable()
	}
	if err := LocalServe(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return failf("error", "%v", err)
	}
	return nil
}

type localCredentials struct {
	APIURL   string `json:"api_url"`
	APIKey   string `json:"api_key"`
	RelayURL string `json:"relay_url,omitempty"`
}

func runLocalCredentials(_ context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	l, err := localLayout()
	if err != nil {
		return err
	}
	state, err := local.LoadState(l)
	if errors.Is(err, fs.ErrNotExist) {
		return &cliError{code: "not_found", msg: "no local server has been set up in " + l.Root, hint: "run 'farstar local start'", exit: exitError}
	}
	if err != nil {
		return err
	}
	creds := localCredentials{APIURL: state.APIURL(), APIKey: state.APIKey}
	if info, err := local.LoadInfo(l); err == nil {
		creds.RelayURL = info.RelayURL
	}
	if a.json {
		return a.printJSON(creds)
	}
	fmt.Fprintf(a.stdout, "API URL: %s\nAPI key: %s\n", state.APIURL(), state.APIKey)
	return nil
}
