package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

func t3Commands() []*command {
	return []*command{
		{
			name:  "t3",
			args:  "",
			short: "Run a T3 Code environment in a sandbox and pair your T3 Code app with it",
			long: `Run from inside a git repository. It creates a sandbox, sends the repository
there (the commit HEAD points at, plus uncommitted and untracked changes;
never ignored files, and nothing is pushed anywhere), installs T3 Code's
server, starts it in the checkout and forwards a local port to it. Then it
prints a one-time pairing link for your T3 Code app: the sandbox becomes one
more environment in the app, like a VPS, without a VPS.

The server binds to the sandbox's loopback interface and keeps running after
this command ends. The local port is the same for the same sandbox every
time, so the route the app saved keeps working whenever the forward runs
again ('farstar t3 --sandbox ID').

When interrupted, the work done in the sandbox is fetched into a new local
branch named farstar/BRANCH-SANDBOX (uncommitted sandbox changes are committed
there first). Your working tree and current branch are not touched. Then the
sandbox is deleted, unless --keep or --sandbox was given.

With --public the server port is also published on a public HTTPS hostname
(see docs/public-ports.md) and T3 Code's hosted-app pairing link is printed:
every T3 Code client on any device can pair, with no T3 account in the
sandbox. Anyone with the URL reaches T3 Code's pairing page; the one-time
pairing code is the lock.

With --connect the environment also signs in to T3 Connect, T3 Code's route
for phones, app.t3.codes and other machines: the sign-in URL and code are
printed, the sign-in is stored in the sandbox, and the sandbox counts against
your T3 Connect host limit until it is disconnected (done before 'farstar t3'
deletes it).

Related commands:
  farstar t3 pair ID        print a new pairing link for a running environment
  farstar t3 pull ID        bring the sandbox's work back now, without ending
  farstar t3 connect ID     sign a running environment in to T3 Connect
  farstar t3 disconnect ID  sign it out again and free the host slot

Agent credentials: store API keys as Farstar secrets and pass --secret NAME,
so the sandbox only ever holds placeholders. A sandbox with secrets can reach
only its secrets' hosts; pass --allow-host HOST for every other host the
agents need. Subscription logins (claude auth login, codex login, Connect with
ChatGPT) are stored in the sandbox instead. See docs/t3code.md.

--json prints two objects, one line each: "ready" once the server answers
and "exit" after the work was brought back.`,
			example: "farstar secrets put anthropic --host api.anthropic.com --env ANTHROPIC_API_KEY\nfarstar t3 --secret anthropic --allow-host registry.npmjs.org --lifetime 8h --keep",
			run:     runT3,
		},
		{
			name:  "t3 pair",
			args:  "ID",
			short: "Print a new T3 Code pairing link for a sandbox's environment",
			long: `The link points at the local port 'farstar t3' forwards for the sandbox, so
it works while that command (or 'farstar forward ID LOCAL:PORT' with the same
ports) runs on this machine.`,
			example: "farstar t3 pair sbx123 --ttl 30m",
			run:     runT3Pair,
		},
		{
			name:  "t3 connect",
			args:  "ID",
			short: "Sign a sandbox's T3 Code environment in to T3 Connect",
			long: `T3 Connect is T3 Code's route for phones, app.t3.codes and other machines.
This installs T3 Code's pinned relay client (cloudflared) in the sandbox, runs
't3 connect link --headless' there and prints its sign-in URL and code, waits
for you to approve it on any device, then restarts the server so it links.

The T3 account sign-in is stored in the sandbox (~/.t3/userdata), and the
sandbox counts against your account's T3 Connect host limit until
'farstar t3 disconnect ID'. With --json the sign-in prompt is a
"connect_sign_in" event and the result a "connected" event.`,
			example: "farstar t3 connect sbx123",
			run:     runT3Connect,
		},
		{
			name:  "t3 disconnect",
			args:  "ID",
			short: "Disconnect a sandbox's T3 Code environment from T3 Connect",
			long: `Runs 't3 connect logout' in the sandbox: T3 Connect is turned off, the
environment's record on T3's relay is revoked (freeing the host slot) and the
stored sign-in is deleted. Do this before deleting a connected sandbox;
'farstar t3' does it when it deletes one.`,
			example: "farstar t3 disconnect sbx123",
			run:     runT3Disconnect,
		},
		{
			name:  "t3 pull",
			args:  "ID",
			short: "Bring a T3 Code sandbox's work back into a local branch now",
			long: `Run from inside the repository the environment was started from. Uncommitted
changes in the sandbox checkout are committed there first, then the new
commits are fetched into the farstar/BRANCH-SANDBOX branch. The environment
keeps running.`,
			example: "farstar t3 pull sbx123",
			run:     runT3Pull,
		},
	}
}

// t3Options are the flags of "farstar t3".
type t3Options struct {
	sandbox     string
	image       string
	connections stringList
	secrets     stringList
	allowHosts  stringList
	env         keyValues
	agents      stringList
	resources   resourceFlags
	lifetime    time.Duration
	keep        bool
	clean       bool
	upload      bool
	preview     bool
	connect     bool
	public      bool
	dir         string
	port        int
	localPort   int
	pairTTL     time.Duration
}

// t3Ready is printed with --json once the server answers.
type t3Ready struct {
	Event       string `json:"event"` // "ready"
	SandboxID   string `json:"sandbox_id"`
	URL         string `json:"url"`
	LocalPort   int    `json:"local_port"`
	PairingURL  string `json:"pairing_url"`
	AppLink     string `json:"app_link"`
	PairingCode string `json:"pairing_code"`
	ExpiresAt   string `json:"pairing_expires_at"`
	// PreviewPairingURL is set with --preview: a link for a browser that
	// reaches the server through the relay's preview hostname.
	PreviewPairingURL string `json:"preview_pairing_url,omitempty"`
	// Public holds the links of the public route, with --public.
	Public        *t3PublicLinks `json:"public,omitempty"`
	EnvironmentID string         `json:"environment_id"`
	Directory     string         `json:"directory"`
	Branch        string         `json:"branch"`
	T3Version     string         `json:"t3_version"`
	ProcessMode   string         `json:"process_mode"`
}

// t3Session is one run of "farstar t3". The repository transfer and the
// sandbox connection are opencode's, reused as they are.
type t3Session struct {
	oc   *opencodeSession
	opts t3Options
	// home is T3CODE_HOME in the sandbox.
	home string
	rec  t3Record
}

func runT3(ctx context.Context, a *app, c *command, args []string) error {
	var o t3Options
	fs := a.flagSet(c)
	fs.StringVar(&o.sandbox, "sandbox", "", "Use this existing sandbox `ID` instead of creating one; it is not deleted on exit")
	fs.StringVar(&o.image, "image", opencodeDefaultImage, "OCI `image` for the new sandbox: Linux with glibc, /bin/sh and git (or a package manager to install it)")
	fs.Var(&o.connections, "connection", "Connection `name` to try, in order (repeatable; default: all, by priority)")
	fs.Var(&o.secrets, "secret", "Secret `name` the sandbox may use through the egress proxy, such as an agent's API key (repeatable)")
	fs.Var(&o.allowHosts, "allow-host", allowHostUsage)
	fs.Var(&o.env, "env", "Environment variable for T3 Code's server and the agents it starts, as `KEY=VALUE` (repeatable); the value is readable inside the sandbox")
	fs.Var(&o.agents, "agent", "Agent CLI to install in the sandbox for T3 Code to drive: opencode (repeatable; see docs/t3code.md for the others)")
	o.resources.register(fs)
	fs.DurationVar(&o.lifetime, "lifetime", 0, "Delete the sandbox this long after creation, such as 8h (default: never)")
	fs.BoolVar(&o.keep, "keep", false, "Do not delete the sandbox on exit")
	fs.BoolVar(&o.clean, "clean", false, "Send committed state only, without uncommitted and untracked changes")
	fs.BoolVar(&o.upload, "upload-t3", false, "Download T3 Code on this machine and upload it, for sandboxes that cannot reach github.com")
	fs.BoolVar(&o.connect, "connect", false, "Sign the environment in to T3 Connect, for phones, app.t3.codes and other machines; the sign-in is stored in the sandbox")
	fs.BoolVar(&o.public, "public", false, "Publish T3 Code's port on a public HTTPS hostname, for the T3 Code apps and app.t3.codes on any device; T3 Code's pairing is then the only lock")
	fs.BoolVar(&o.preview, "preview", false, "Also print a pairing link for a browser through the relay's preview hostname")
	fs.StringVar(&o.dir, "dir", "", "Checkout `directory` in the sandbox (default: ~/REPOSITORY-NAME)")
	fs.IntVar(&o.port, "port", t3DefaultPort, "`port` T3 Code's server listens on inside the sandbox")
	fs.IntVar(&o.localPort, "local-port", 0, "Local `port` to forward (default: one derived from the sandbox ID, the same every time)")
	fs.DurationVar(&o.pairTTL, "pair-ttl", t3DefaultPairTTL, "How long the printed pairing link works")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	if err := o.validate(fs); err != nil {
		return err
	}

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	repo, err := openLocalRepo(ctx, cwd)
	if err != nil {
		return err
	}
	s := &t3Session{
		oc:   &opencodeSession{a: a, t3: true, opts: opencodeOptions{clean: o.clean, keep: o.keep}, repo: repo, dir: o.dir},
		opts: o,
	}
	if err := s.acquireSandbox(ctx); err != nil {
		return err
	}
	runErr := s.run(ctx)
	return s.finish(ctx, runErr)
}

func (o *t3Options) validate(fs *flag.FlagSet) error {
	if o.lifetime < 0 {
		return usagef("--lifetime must not be negative")
	}
	if o.port < 1 || o.port > 65535 || o.localPort < 0 || o.localPort > 65535 {
		return usagef("--port and --local-port must be port numbers")
	}
	if o.pairTTL < time.Minute {
		return usagef("--pair-ttl must be at least 1m")
	}
	if o.dir != "" && !path.IsAbs(o.dir) {
		return usagef("--dir must be an absolute path in the sandbox")
	}
	o.dir = path.Clean(o.dir)
	if o.dir == "." {
		o.dir = ""
	}
	for _, ag := range o.agents {
		if ag != "opencode" {
			return usagef("--agent %q: only opencode can be installed by farstar; install claude, codex and the others in the image or with 'farstar exec' (see docs/t3code.md)", ag)
		}
	}
	if o.sandbox != "" {
		var clash []string
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "image", "connection", "secret", "allow-host", "cpu", "memory", "disk", "gpu", "lifetime":
				clash = append(clash, "--"+f.Name)
			}
		})
		if len(clash) > 0 {
			return usagef("%s only applies to a new sandbox and cannot be combined with --sandbox", strings.Join(clash, ", "))
		}
	}
	return nil
}

func (s *t3Session) say(format string, args ...any)  { s.oc.say(format, args...) }
func (s *t3Session) warn(format string, args ...any) { s.oc.warn(format, args...) }

// acquireSandbox creates the sandbox, or looks up the one named by --sandbox,
// and waits until its agent can be reached.
func (s *t3Session) acquireSandbox(ctx context.Context) error {
	a, o := s.oc.a, s.opts
	id := o.sandbox
	if id == "" {
		resources, err := o.resources.proto()
		if err != nil {
			return err
		}
		req := &farstarv1.CreateSandboxRequest{
			Image:        o.image,
			Resources:    resources,
			Connections:  o.connections,
			Secrets:      o.secrets,
			AllowedHosts: s.allowedHosts(),
			Labels:       map[string]string{"farstar.app": "t3"},
		}
		if o.lifetime > 0 {
			req.Lifetime = durationpb.New(o.lifetime)
		}
		api, err := a.api()
		if err != nil {
			return err
		}
		s.say("Creating a sandbox from %s...", o.image)
		resp, err := api.sandboxes.CreateSandbox(ctx, connect.NewRequest(req))
		if err != nil {
			return err
		}
		sb := resp.Msg.GetSandbox()
		if sb.GetId() == "" {
			return failf("error", "the control plane returned no sandbox")
		}
		id = sb.GetId()
		s.oc.created = true
		if tok := resp.Msg.GetToken(); tok != "" {
			expires := time.Now().Add(tokenTTL)
			if exp := resp.Msg.GetTokenExpiresAt(); exp != nil {
				expires = exp.AsTime()
			}
			a.rememberToken(id, sandboxToken{token: tok, scopes: []string{scopeExec, scopeFiles, scopePorts}, expires: expires})
		}
		if sb.GetState() == farstarv1.SandboxState_SANDBOX_STATE_FAILED {
			s.deleteSandbox(context.WithoutCancel(ctx), id)
			return failf("failed_precondition", "sandbox %s failed: %s", id, sb.GetError())
		}
	}
	err := s.oc.connect(ctx, id)
	if err != nil && s.oc.created {
		if o.keep {
			s.say("Sandbox %s was kept.", id)
		} else {
			s.deleteSandbox(context.WithoutCancel(ctx), id)
		}
	}
	return err
}

func (s *t3Session) deleteSandbox(ctx context.Context, id string) bool {
	api, err := s.oc.a.api()
	if err == nil {
		_, err = api.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: id}))
	}
	if err != nil {
		s.warn("could not delete sandbox %s: %s (run 'farstar delete %s')", id, classify(err).msg, id)
		return false
	}
	return true
}

// allowedHosts are the hosts a new sandbox is created with. With --connect
// they include T3 Connect's hosts, but only when the sandbox gets an egress
// grant anyway: adding hosts to a sandbox without secrets or allowed hosts
// would put all of its HTTPS behind the proxy's allowlist.
func (s *t3Session) allowedHosts() []string {
	o := s.opts
	hosts := append([]string(nil), o.allowHosts...)
	if !o.connect {
		return hosts
	}
	if len(o.secrets) == 0 && len(o.allowHosts) == 0 {
		s.say("T3 Connect: no allowed hosts added; this sandbox has no egress allowlist.")
		return hosts
	}
	have := map[string]bool{}
	for _, h := range hosts {
		have[h] = true
	}
	var added []string
	for _, h := range t3ConnectHosts {
		if !have[h] {
			hosts = append(hosts, h)
			added = append(added, h)
		}
	}
	if len(added) > 0 {
		s.say("T3 Connect: added allowed hosts %s.", strings.Join(added, ", "))
	}
	s.warn("T3 Connect's tunnel (cloudflared) connects to Cloudflare on TCP/UDP port 7844, which the egress proxy cannot carry: with --secret or --allow-host it works only if the provider lets the sandbox reach port 7844 directly")
	return hosts
}

// serveCmd is the server's command line, with farstar's agent CLIs first on
// its PATH (the agents it starts inherit it).
func (s *t3Session) serveCmd() []string {
	cmd := t3ServeCmd(s.rec.Bin, s.rec.Port, s.rec.Home)
	if len(s.rec.PathDirs) > 0 {
		cmd = append([]string{"sh", "-c", `PATH="$0:$PATH"; export PATH; exec "$@"`, strings.Join(s.rec.PathDirs, ":")}, cmd...)
	}
	return cmd
}

func (s *t3Session) serveEnv() map[string]string {
	env := map[string]string{"T3CODE_NO_BROWSER": "1"}
	for k, v := range s.rec.Env {
		env[k] = v
	}
	return env
}

// run prepares the sandbox, starts the server and keeps the port forwarded
// until ctx is cancelled.
func (s *t3Session) run(ctx context.Context) error {
	oc := s.oc
	sess := oc.sess
	var err error
	if oc.facts, err = sess.probeSandbox(ctx); err != nil {
		return err
	}
	// Bundles and the server's detached log live with the record.
	oc.state = t3StateDir(oc.facts.home)
	s.home = path.Join(oc.facts.home, ".t3")

	prev, hasPrev, err := loadT3Record(ctx, sess, oc.facts.home)
	if err != nil {
		return err
	}
	if oc.dir == "" {
		if hasPrev && prev.Directory != "" {
			oc.dir = prev.Directory
		} else {
			oc.dir = path.Join(oc.facts.home, filepath.Base(oc.repo.root))
		}
	}
	if err := sess.ensureTools(ctx); err != nil {
		return err
	}
	if err := oc.sendRepo(ctx); err != nil {
		return err
	}
	bin, installed, err := sess.ensureT3(ctx, oc.facts, s.home, s.opts.upload, s.say)
	if err != nil {
		return err
	}
	if installed {
		s.say("Installed T3 Code %s at %s.", t3Version, bin)
	} else {
		s.say("T3 Code %s is already in the sandbox at %s.", t3Version, bin)
	}
	var pathDirs []string
	for _, ag := range s.opts.agents {
		if ag == "opencode" {
			ocBin, _, err := sess.ensureOpencode(ctx, oc.facts, false, s.say)
			if err != nil {
				return err
			}
			s.say("opencode %s is at %s for T3 Code to drive.", opencodeVersion, ocBin)
			pathDirs = append(pathDirs, path.Dir(ocBin))
		}
	}

	// The forward runs until this function returns, also after ctx is
	// cancelled, so that it is this code that decides when it stops.
	fwd, err := s.forward(context.WithoutCancel(ctx), prev, hasPrev)
	if err != nil {
		return err
	}
	defer fwd.Close()
	base := "http://" + fwd.addr

	s.rec = t3Record{
		Version: t3Version, Port: s.opts.port, LocalPort: fwd.port, Directory: oc.dir,
		Home: s.home, Bin: bin, Branch: oc.branch, PathDirs: pathDirs, Env: s.opts.env.m,
		Connected: hasPrev && prev.Connected,
	}
	desc, err := s.ensureServer(ctx, base, prev, hasPrev)
	if err != nil {
		return err
	}
	s.rec.EnvironmentID = desc.EnvironmentID
	if err := addT3Project(ctx, sess, s.rec, filepath.Base(oc.repo.root)); err != nil {
		if !hasPrev {
			s.warn("could not add %s as a T3 Code project (%s); add it in the app with Add project", oc.dir, classify(err).msg)
		}
	} else {
		s.say("Added %s to T3 Code as a project.", oc.dir)
	}
	if err := saveT3Record(ctx, sess, oc.facts.home, s.rec); err != nil {
		return err
	}

	if s.opts.connect {
		if s.rec.Connected {
			s.say("This environment is already signed in to T3 Connect ('farstar t3 disconnect %s' ends that).", sess.id())
		} else {
			res, err := s.connect(ctx)
			if err != nil {
				return err
			}
			if err := s.printConnected(res); err != nil {
				return err
			}
		}
	}

	pairing, err := mintT3Pairing(ctx, sess, s.rec, base, s.opts.pairTTL)
	if err != nil {
		return err
	}
	var public *t3PublicLinks
	if s.opts.public {
		if err := s.publish(ctx); err != nil {
			return err
		}
	} else if err := s.checkPublished(ctx); err != nil {
		s.warn("could not check the public port: %s", classify(err).msg)
		s.rec.PublicURL = ""
	}
	if s.rec.PublicURL != "" {
		l, err := s.publicPairing(ctx, s.opts.pairTTL)
		if err != nil {
			return err
		}
		public = &l
	}
	previewLink := ""
	if s.opts.preview {
		if previewLink, err = s.previewPairing(ctx); err != nil {
			s.warn("%s", classify(err).msg)
		}
	}
	if err := s.printReady(base, fwd.port, desc, pairing, previewLink, public); err != nil {
		return err
	}
	<-ctx.Done()
	return nil // interrupted: the normal way to stop
}

// forward starts the local port forward on the requested port, else on the
// port this sandbox used before, else on the one derived from its ID.
func (s *t3Session) forward(ctx context.Context, prev t3Record, hasPrev bool) (*portForward, error) {
	sess := s.oc.sess
	if s.opts.localPort != 0 {
		return sess.startForward(ctx, s.opts.port, s.opts.localPort)
	}
	want := t3StableLocalPort(sess.id())
	if hasPrev && prev.LocalPort != 0 {
		want = prev.LocalPort
	}
	fwd, err := sess.startForward(ctx, s.opts.port, want)
	if err == nil {
		return fwd, nil
	}
	fwd, err = sess.startForward(ctx, s.opts.port, 0)
	if err != nil {
		return nil, err
	}
	s.warn("local port %d is in use, forwarding %d instead; an app that already paired with this environment needs its route changed to http://%s (or pass --local-port %d once the port is free)", want, fwd.port, fwd.addr, want)
	return fwd, nil
}

// ensureServer makes sure T3 Code's server answers on the sandbox port,
// starting it when it does not.
func (s *t3Session) ensureServer(ctx context.Context, base string, prev t3Record, hasPrev bool) (t3Descriptor, error) {
	sess := s.oc.sess
	if d, status := probeT3(ctx, base); status == http.StatusOK {
		if d.ServerVersion != t3Version {
			s.warn("the T3 Code server already running in the sandbox is version %s, not %s; it is used as it is ('farstar exec %s -- t3 update' or a new sandbox changes that)", d.ServerVersion, t3Version, sess.id())
		}
		if hasPrev {
			s.rec.Mode = prev.Mode
		}
		s.say("T3 Code's server is already running in the sandbox.")
		return d, nil
	} else if status != 0 {
		return t3Descriptor{}, &cliError{
			code: "failed_precondition",
			msg:  fmt.Sprintf("something that is not T3 Code answers on port %d in sandbox %s (status %d)", s.opts.port, sess.id(), status),
			hint: "pass --port to use another sandbox port",
			exit: exitError,
		}
	}

	s.say("Starting T3 Code's server in the sandbox...")
	mode, err := startT3Process(ctx, sess, s.serveCmd(), s.oc.dir, s.oc.state, s.serveEnv())
	if err != nil {
		return t3Descriptor{}, fmt.Errorf("starting T3 Code's server: %w", err)
	}
	s.rec.Mode = mode

	deadline := time.Now().Add(t3StartTimeout)
	for tries := 1; ; tries++ {
		d, status := probeT3(ctx, base)
		if status == http.StatusOK {
			if d.ServerVersion != t3Version {
				s.warn("the server reports T3 Code %s, expected %s", d.ServerVersion, t3Version)
			}
			return d, nil
		}
		if ctx.Err() != nil {
			return t3Descriptor{}, ctx.Err()
		}
		reason := ""
		switch {
		case time.Now().After(deadline):
			reason = fmt.Sprintf("did not answer within %s", t3StartTimeout)
		case tries%8 == 0:
			if !t3ProcessAlive(ctx, sess, mode, s.oc.state) {
				reason = "exited"
			}
		}
		if reason != "" {
			msg := fmt.Sprintf("T3 Code's server in sandbox %s %s", sess.id(), reason)
			if log := strings.TrimSpace(t3ProcessLog(context.WithoutCancel(ctx), sess, mode, s.oc.state)); log != "" {
				msg += "\nserver log:\n" + log
			}
			return t3Descriptor{}, &cliError{code: "unavailable", msg: msg, hint: "the full log is in " + t3LogHint(mode, s.oc.state) + "; see 'Troubleshooting' in docs/t3code.md", exit: exitError}
		}
		select {
		case <-ctx.Done():
			return t3Descriptor{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// previewPairing returns a link that opens T3 Code's web interface through
// the relay's preview hostname: the Farstar token in the query sets the
// preview cookie and is removed by a redirect, which keeps the fragment
// holding T3 Code's pairing token.
func (s *t3Session) previewPairing(ctx context.Context) (string, error) {
	sess := s.oc.sess
	domain := strings.Trim(sess.sandbox.GetPreviewDomain(), ".")
	if domain == "" {
		return "", failf("failed_precondition", "--preview: previews are not enabled on this Farstar installation")
	}
	tok, err := s.oc.a.mintToken(ctx, sess.id(), 12*time.Hour, scopePorts)
	if err != nil {
		return "", err
	}
	origin := fmt.Sprintf("%s://%d-%s.%s", previewScheme(sess.sandbox), s.opts.port, sess.id(), domain)
	p, err := mintT3Pairing(ctx, sess, s.rec, origin, s.opts.pairTTL)
	if err != nil {
		return "", err
	}
	return origin + "/pair?" + url.Values{"farstar_token": {tok.token}}.Encode() + "#" + url.Values{"token": {p.Credential}}.Encode(), nil
}

func (s *t3Session) printReady(base string, port int, d t3Descriptor, p t3Pairing, previewLink string, public *t3PublicLinks) error {
	a := s.oc.a
	if a.json {
		return a.printEvent(t3Ready{
			Event: "ready", SandboxID: s.oc.sess.id(), URL: base, LocalPort: port,
			PairingURL: p.PairURL, AppLink: t3AppLink(p.PairURL), PairingCode: p.Credential, ExpiresAt: p.ExpiresAt,
			PreviewPairingURL: previewLink, EnvironmentID: d.EnvironmentID, Directory: s.oc.dir,
			Branch: s.oc.branch, T3Version: t3Version, ProcessMode: s.rec.Mode, Public: public,
		})
	}
	id := s.oc.sess.id()
	var b strings.Builder
	fmt.Fprintf(&b, `Sandbox:      %s
Directory:    %s (opened as a T3 Code project)
Environment:  %s (T3 Code %s, environment %s)
Pairing URL:  %s
App link:     %s
Expires:      %s (one use; 'farstar t3 pair %s' prints a new one)
`, id, s.oc.dir, base, d.ServerVersion, d.EnvironmentID, p.PairURL, t3AppLink(p.PairURL), p.ExpiresAt, id)
	if previewLink != "" {
		fmt.Fprintf(&b, "Browser link: %s\n              (through the relay's preview hostname; T3 Code's web interface in a browser, one use)\n", previewLink)
	}
	if public != nil {
		s.printPublic(&b, public)
	}
	fmt.Fprintf(&b, `
To add it to the T3 Code desktop app on this machine, either open the app
link, or go to Settings → Environments → Add environment and paste the pairing
URL. A browser on this machine can open the pairing URL directly.

Branch:       %s (created on exit when the sandbox has new work)
Forwarding until interrupted (press Ctrl-C to stop and bring the work back)
`, s.oc.branch)
	_, err := fmt.Fprint(a.stdout, b.String())
	return err
}

// finish brings the sandbox's work back, deletes the sandbox when this run
// created it, and reports. runErr is what the session ended with.
func (s *t3Session) finish(ctx context.Context, runErr error) error {
	oc := s.oc
	a, id := oc.a, oc.sess.id()
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		select {
		case <-sig:
			cancel()
		case <-cctx.Done():
		}
	}()

	res := opencodeExit{Event: "exit", SandboxID: id}
	var backErr error
	if oc.synced {
		s.say("Bringing the sandbox's work back...")
		backErr = oc.bringBack(cctx, &res)
	}
	keep := s.opts.keep || !oc.created
	switch {
	case backErr != nil:
		keep = true // deleting the sandbox now would destroy the work
	case !keep:
		s.unpublish(cctx)
		if s.rec.Connected {
			// Best effort: a sandbox deleted while linked keeps counting
			// against the account's host limit until removed by hand.
			s.disconnect(cctx)
		}
		res.Deleted = s.deleteSandbox(cctx, id)
	}

	if a.json {
		if err := a.printEvent(t3ExitOf(res)); err != nil && runErr == nil && backErr == nil {
			return err
		}
	} else {
		printT3Exit(a, res, oc.synced, backErr)
	}
	if backErr != nil {
		ce := classify(backErr)
		if errors.Is(backErr, context.Canceled) {
			ce = &cliError{code: "interrupted", msg: "interrupted while bringing the work back", exit: exitInterrupted}
		} else {
			ce.msg = "could not bring the sandbox's work back: " + ce.msg
		}
		ce.hint = fmt.Sprintf("sandbox %s was kept: run 'farstar t3 pull %s' to try again, or 'farstar delete %s' to discard it", id, id, id)
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			a.printError(ce)
			return runErr
		}
		return ce
	}
	return runErr
}

// t3Exit is the exit (and pull) event of "farstar t3": the opencode event
// without the fields that only mean something for an opencode session.
type t3Exit struct {
	Event                string `json:"event"`
	SandboxID            string `json:"sandbox_id"`
	Branch               string `json:"branch"`
	Commits              int    `json:"commits"`
	CommittedUncommitted bool   `json:"committed_uncommitted"`
	Deleted              bool   `json:"deleted"`
}

func t3ExitOf(r opencodeExit) t3Exit {
	return t3Exit{Event: r.Event, SandboxID: r.SandboxID, Branch: r.Branch, Commits: r.Commits,
		CommittedUncommitted: r.CommittedUncommitted, Deleted: r.Deleted}
}

func printT3Exit(a *app, res opencodeExit, synced bool, backErr error) {
	w := a.stdout
	id := res.SandboxID
	if backErr == nil && synced {
		printBranch(w, res)
	}
	switch {
	case res.Deleted:
		fmt.Fprintf(w, "Deleted sandbox %s.\n", id)
	case backErr == nil:
		fmt.Fprintf(w, "Sandbox %s was kept and T3 Code keeps running there: 'farstar t3 --sandbox %s' forwards it again, 'farstar delete %s' removes it.\n", id, id, id)
	}
}

func printBranch(w interface{ Write([]byte) (int, error) }, res opencodeExit) {
	if res.Branch == "" {
		fmt.Fprintln(w, "The sandbox has no new work: nothing was fetched.")
		return
	}
	extra := ""
	if res.CommittedUncommitted {
		extra = ", the last one holding the sandbox's uncommitted changes"
	}
	fmt.Fprintf(w, "The sandbox's work is on branch %s (%d new commit(s)%s).\n", res.Branch, res.Commits, extra)
	fmt.Fprintf(w, "  Review: git log --stat HEAD..%s\n", res.Branch)
	fmt.Fprintf(w, "  Merge:  git merge %s\n", res.Branch)
	fmt.Fprintln(w, "Your working tree and current branch were not changed.")
}

// ---------------------------------------------------------------------------
// t3 pair, t3 pull
// ---------------------------------------------------------------------------

// t3PairResult is what "farstar t3 pair" prints with --json.
type t3PairResult struct {
	SandboxID         string         `json:"sandbox_id"`
	URL               string         `json:"url"`
	PairingURL        string         `json:"pairing_url"`
	AppLink           string         `json:"app_link"`
	PairingCode       string         `json:"pairing_code"`
	ExpiresAt         string         `json:"pairing_expires_at"`
	PreviewPairingURL string         `json:"preview_pairing_url,omitempty"`
	Public            *t3PublicLinks `json:"public,omitempty"`
	// T3Connect is set when the environment is signed in to T3 Connect,
	// whose clients need no pairing link.
	T3Connect bool `json:"t3_connect,omitempty"`
}

// openT3 connects to a sandbox that has a T3 environment and reads its
// record.
func openT3(ctx context.Context, a *app, id string, repo *localRepo) (*t3Session, error) {
	s := &t3Session{oc: &opencodeSession{a: a, t3: true, repo: repo}}
	sess, err := a.openSession(ctx, id, scopeExec, scopeFiles, scopePorts)
	if err != nil {
		return nil, err
	}
	s.oc.sess = sess
	if s.oc.facts, err = sess.probeSandbox(ctx); err != nil {
		return nil, err
	}
	rec, ok, err := loadT3Record(ctx, sess, s.oc.facts.home)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &cliError{
			code: "not_found",
			msg:  "sandbox " + id + " has no T3 Code environment started by farstar",
			hint: "run 'farstar t3 --sandbox " + id + "' first",
			exit: exitError,
		}
	}
	s.rec = rec
	s.home = rec.Home
	s.oc.dir = rec.Directory
	s.oc.state = t3StateDir(s.oc.facts.home)
	s.oc.branch = rec.Branch
	s.opts.port = rec.Port
	s.opts.pairTTL = t3DefaultPairTTL
	return s, nil
}

func runT3Pair(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	ttl := fs.Duration("ttl", t3DefaultPairTTL, "How long the link works")
	preview := fs.Bool("preview", false, "Also print a link for a browser through the relay's preview hostname")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	if *ttl < time.Minute {
		return usagef("--ttl must be at least 1m")
	}
	s, err := openT3(ctx, a, pos[0], nil)
	if err != nil {
		return err
	}
	s.opts.pairTTL = *ttl
	base := fmt.Sprintf("http://127.0.0.1:%d", s.rec.LocalPort)
	p, err := mintT3Pairing(ctx, s.oc.sess, s.rec, base, *ttl)
	if err != nil {
		return err
	}
	res := t3PairResult{SandboxID: pos[0], URL: base, PairingURL: p.PairURL, AppLink: t3AppLink(p.PairURL), PairingCode: p.Credential, ExpiresAt: p.ExpiresAt, T3Connect: s.rec.Connected}
	if err := s.checkPublished(ctx); err != nil {
		return err
	}
	if s.rec.PublicURL != "" {
		l, err := s.publicPairing(ctx, *ttl)
		if err != nil {
			return err
		}
		res.Public = &l
	}
	if *preview {
		if res.PreviewPairingURL, err = s.previewPairing(ctx); err != nil {
			return err
		}
	}
	if a.json {
		return a.printJSON(res)
	}
	fmt.Fprintf(a.stdout, "Pairing URL:  %s\nApp link:     %s\nExpires:      %s\n", res.PairingURL, res.AppLink, res.ExpiresAt)
	if res.PreviewPairingURL != "" {
		fmt.Fprintf(a.stdout, "Browser link: %s\n", res.PreviewPairingURL)
	}
	fmt.Fprintf(a.stdout, "It works while 'farstar t3 --sandbox %s' forwards %s on this machine.\n", pos[0], base)
	if res.Public != nil {
		var b strings.Builder
		s.printPublic(&b, res.Public)
		fmt.Fprint(a.stdout, b.String())
	}
	if res.T3Connect {
		fmt.Fprintln(a.stdout, "\nT3 Connect: this environment is signed in; devices on the same T3 account need no link.")
	}
	return nil
}

func runT3Pull(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	repo, err := openLocalRepo(ctx, cwd)
	if err != nil {
		return err
	}
	s, err := openT3(ctx, a, pos[0], repo)
	if err != nil {
		return err
	}
	if s.oc.branch == "" {
		s.oc.branch = "farstar/" + repo.branchLabel() + "-" + shortSandboxID(pos[0])
	}
	res := opencodeExit{Event: "pull", SandboxID: pos[0]}
	if err := s.oc.bringBack(ctx, &res); err != nil {
		return fmt.Errorf("could not bring the sandbox's work back: %w", err)
	}
	if a.json {
		return a.printJSON(t3ExitOf(res))
	}
	printBranch(a.stdout, res)
	return nil
}
