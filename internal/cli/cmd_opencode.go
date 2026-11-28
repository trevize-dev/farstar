package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/agentapi"
)

func opencodeCommands() []*command {
	return []*command{
		{
			name:  "opencode",
			args:  "[-- OPENCODE_ARGS...]",
			short: "Start or resume an opencode session in a sandbox, driven from this terminal",
			long: `Run from inside a git repository. It starts a session: a sandbox with your
repository in it (the commit HEAD points at, plus uncommitted and untracked
changes; never ignored files, and nothing is pushed anywhere) and opencode's
server running there under the sandbox agent's supervision. The local opencode
is opened on it through a forwarded port.

Quitting opencode leaves the session running: the agent keeps working with
nobody attached. 'farstar attach NAME' comes back to it, 'farstar pull NAME'
brings the work back as a local branch farstar/NAME, 'farstar end NAME' does
both and deletes the sandbox, and 'farstar sessions' lists them. With --rm the
session ends when opencode exits, as before.

A session's sandbox is stopped after --auto-stop of idle time (default 30m):
idle means no opencode session running, no command, terminal or port forward.
'farstar attach' starts it again. Providers that cannot stop sandboxes keep
them running, and 'farstar sessions' says so.

--name names the session (default: REPO-BRANCH). Running with the name of an
existing session resumes it, so several sessions per repository are one
--name apart. When the repository has an environment ('farstar env build')
on the connection, the sandbox starts from its snapshot and only your current
changes are sent.

The sandbox checkout lives at the same absolute path as the local repository,
because opencode's client sends its working directory to the server.

Model credentials: store the provider's API key as a Farstar secret and pass
--secret NAME, so the sandbox only ever holds a placeholder. A sandbox with
secrets can reach only its secrets' hosts; pass --allow-host HOST for every
other host the agent needs, such as a package registry. See docs/opencode.md.

OPENCODE_ARGS are passed to the local opencode, after --server URL.

With --no-attach nothing is opened: the URL and password are printed and the
port stays forwarded until interrupted. --json needs --no-attach and prints
two objects, one line each: "ready" once the server answers and "exit" when
the command ends.

Exit code: opencode's own when it was attached.`,
			example: "farstar secrets put anthropic --host api.anthropic.com --env ANTHROPIC_API_KEY\nfarstar opencode --name fix-login --secret anthropic --allow-host registry.npmjs.org",
			run:     runOpencode,
		},
	}
}

type opencodeOptions struct {
	sandbox     string
	image       string
	connections stringList
	secrets     stringList
	allowHosts  stringList
	env         keyValues
	resources   resourceFlags
	lifetime    time.Duration
	keep        bool
	clean       bool
	copyAuth    bool
	noAttach    bool
	upload      bool
	dir         string
	port        int
	localPort   int
	args        []string // passed to the local opencode

	// name is the session's name; rm ends the session on exit.
	name string
	rm   bool
	// envName picks an environment; noEnv starts without one.
	envName string
	noEnv   bool
	// autoStop is the session's auto-stop; autoStopSet tells an explicit
	// value from the default.
	autoStop    time.Duration
	autoStopSet bool
}

type opencodeReady struct {
	Event           string `json:"event"` // "ready"
	Session         string `json:"session"`
	SandboxID       string `json:"sandbox_id"`
	URL             string `json:"url"`
	Username        string `json:"username"`
	Password        string `json:"password"`
	LocalPort       int    `json:"local_port"`
	Directory       string `json:"directory"`
	Branch          string `json:"branch"`
	OpencodeVersion string `json:"opencode_version"`
	// Environment is the environment the session started from, if any.
	Environment string `json:"environment,omitempty"`
}

type opencodeExit struct {
	Event     string `json:"event"` // "exit"
	Session   string `json:"session"`
	SandboxID string `json:"sandbox_id"`
	// Detached is set when the session keeps running.
	Detached bool `json:"detached"`
	// Branch is the local branch holding the sandbox's work, empty when the
	// sandbox had nothing new or the work was not brought back.
	Branch string `json:"branch"`
	// Commits is how many commits the branch has on top of what was sent.
	Commits int `json:"commits"`
	// CommittedUncommitted is set when uncommitted sandbox changes were
	// committed to bring them back.
	CommittedUncommitted bool `json:"committed_uncommitted"`
	Deleted              bool `json:"deleted"`
}

type opencodeSession struct {
	a *app
	// t3 is set when "farstar t3" drives this session, so that hints name
	// that command's flags.
	t3   bool
	opts opencodeOptions
	// repo is the local repository; nil when attaching from a machine that
	// does not have the session's checkout.
	repo *localRepo
	sess *session

	// ses is the Farstar session this run works in.
	ses *farstarv1.Session
	// resumed is set when the session existed before this run: its
	// checkout is used as it is.
	resumed bool
	// env is the environment the sandbox was started from, if any.
	env *farstarv1.Environment

	// created is set when the session created the sandbox, so ending it may
	// delete it.
	created bool
	facts   sandboxFacts
	// dir is the checkout inside the sandbox; state holds the server's
	// password.
	dir   string
	state string
	// synced is set once the sandbox has a checkout to bring work back from.
	synced   bool
	password string
	// branch is the local branch the sandbox's work is fetched into.
	branch string
	// localAuth is the file --copy-auth uploads.
	localAuth string
	// ready is set once the tool's server answered.
	ready bool
}

// opencodeLocalAuthPath returns where opencode 1 kept credentials on this
// machine, the file --copy-auth uploads. Tests replace it.
var opencodeLocalAuthPath = func() (string, error) {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "opencode", "auth.json"), nil
}

// opencodeStartTimeout is how long the server in the sandbox gets to answer.
var opencodeStartTimeout = 90 * time.Second

func runOpencode(ctx context.Context, a *app, c *command, args []string) error {
	var o opencodeOptions
	fs := a.flagSet(c)
	fs.StringVar(&o.name, "name", "", "Session `name` (default: REPO-BRANCH); the name of an existing session resumes it")
	fs.BoolVar(&o.rm, "rm", false, "End the session when opencode exits: bring the work back as a branch and delete the sandbox")
	fs.BoolVar(&o.noEnv, "no-environment", false, "Do not start from an environment")
	fs.DurationVar(&o.autoStop, "auto-stop", defaultAutoStop, "Stop the sandbox after this much idle time; 0 means never")
	fs.StringVar(&o.sandbox, "sandbox", "", "Use this existing sandbox `ID` instead of creating one; ending the session does not delete it")
	fs.StringVar(&o.image, "image", opencodeDefaultImage, "OCI `image` for the new sandbox; it needs /bin/sh and git, or a package manager to install git")
	fs.Var(&o.connections, "connection", "Connection `name` to try, in order (repeatable; default: all, by priority)")
	fs.Var(&o.secrets, "secret", "Secret `name` the sandbox may use through the egress proxy, such as a model provider's API key (repeatable)")
	fs.Var(&o.allowHosts, "allow-host", allowHostUsage)
	fs.Var(&o.env, "env", "Environment variable for opencode's server as `KEY=VALUE` (repeatable); the value is readable inside the sandbox")
	fs.StringVar(&o.envName, "environment", "", "Environment `NAME` to start from (default: the repository's environment on the connection, if any; see 'farstar env list')")
	o.resources.register(fs)
	fs.DurationVar(&o.lifetime, "lifetime", 0, "Delete the sandbox this long after creation, such as 4h (default: never)")
	fs.BoolVar(&o.keep, "keep", false, "Kept for compatibility: sessions are kept by default")
	fs.BoolVar(&o.clean, "clean", false, "Send committed state only, without uncommitted and untracked changes")
	fs.BoolVar(&o.copyAuth, "copy-auth", false, "Upload this machine's opencode auth.json; the credentials then live in the sandbox")
	fs.BoolVar(&o.noAttach, "no-attach", false, "Do not open opencode: print the URL and keep the port forwarded until interrupted")
	fs.BoolVar(&o.upload, "upload-opencode", false, "Download opencode on this machine and upload it, for sandboxes that cannot reach github.com")
	fs.StringVar(&o.dir, "dir", "", "Checkout `directory` in the sandbox (default: the local repository's path)")
	fs.IntVar(&o.port, "port", opencodeDefaultPort, "`port` opencode's server listens on inside the sandbox")
	fs.IntVar(&o.localPort, "local-port", 0, "Local `port` to forward (default: a free one)")
	pos, rest, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	o.args = rest
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "auto-stop" {
			o.autoStopSet = true
		}
	})
	if err := o.validate(a, fs); err != nil {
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
	s := &opencodeSession{a: a, opts: o, repo: repo, dir: o.dir}
	if s.dir == "" {
		s.dir = filepath.ToSlash(repo.root)
		if !path.IsAbs(s.dir) {
			return usagef("the repository path %q cannot exist in a Linux sandbox: pass --dir with an absolute sandbox path and use --no-attach", repo.root)
		}
	}
	if o.copyAuth {
		if s.localAuth, err = opencodeLocalAuthPath(); err != nil {
			return err
		}
		if st, err := os.Stat(s.localAuth); err != nil || st.IsDir() {
			return &cliError{
				code: "not_found",
				msg:  "--copy-auth: there is no " + s.localAuth,
				hint: "opencode 2 keeps credentials in its database, which is not copied; store the API key as a Farstar secret and pass --secret instead",
				exit: exitError,
			}
		}
	}

	if err := s.startSession(ctx); err != nil {
		return err
	}
	runErr := s.run(ctx)
	return s.finish(ctx, runErr)
}

func (o *opencodeOptions) validate(a *app, fs *flag.FlagSet) error {
	if a.json && !o.noAttach {
		return usagef("--json needs --no-attach: an attached opencode owns the terminal")
	}
	if len(o.args) > 0 && o.noAttach {
		return usagef("arguments after -- are for the local opencode and cannot be combined with --no-attach")
	}
	if o.lifetime < 0 || o.autoStop < 0 {
		return usagef("--lifetime and --auto-stop must not be negative")
	}
	if o.name != "" && !validSessionName(o.name) {
		return usagef("--name must be 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'")
	}
	if o.noEnv && o.envName != "" {
		return usagef("--environment and --no-environment cannot be combined")
	}
	if o.port < 1 || o.port > 65535 || o.localPort < 0 || o.localPort > 65535 {
		return usagef("--port and --local-port must be port numbers")
	}
	if o.dir != "" && !path.IsAbs(o.dir) {
		return usagef("--dir must be an absolute path in the sandbox")
	}
	o.dir = path.Clean(o.dir)
	if o.dir == "." {
		o.dir = ""
	}
	explicitImage := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "image" {
			explicitImage = true
		}
	})
	if explicitImage && o.envName != "" {
		return usagef("--image and --environment cannot be combined: an environment brings its own image")
	}
	if explicitImage {
		o.noEnv = true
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
		if o.envName != "" {
			return usagef("--environment only applies to a new sandbox and cannot be combined with --sandbox")
		}
		o.noEnv = true
	}
	return nil
}

// printEvent writes one JSON object on one line of stdout. The command prints
// more than one object over its lifetime, so each has to end at a newline.
func (a *app) printEvent(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = a.stdout.Write(append(raw, '\n'))
	return err
}

// say prints progress to stderr. Results go to stdout.
func (s *opencodeSession) say(format string, args ...any) {
	if !s.a.json {
		fmt.Fprintf(s.a.stderr, format+"\n", args...)
	}
}

// warn prints to stderr in every output mode.
func (s *opencodeSession) warn(format string, args ...any) {
	fmt.Fprintf(s.a.stderr, "farstar: warning: "+format+"\n", args...)
}

// startSession resumes the session named by --name when it exists, and
// otherwise creates one with its sandbox (or on the one named by --sandbox).
// It returns once the sandbox's agent can be reached.
func (s *opencodeSession) startSession(ctx context.Context) error {
	a, o := s.a, s.opts
	cl, err := a.controlClients()
	if err != nil {
		return err
	}
	if o.name != "" {
		existing, err := cl.findSession(ctx, o.name)
		if err != nil {
			return err
		}
		if existing != nil {
			if existing.GetTool() != toolOpencode {
				return failf("failed_precondition", "session %s runs %s, not opencode", existing.GetName(), orDash(existing.GetTool()))
			}
			if rp := existing.GetSource().GetRepoPath(); rp != "" && rp != s.repo.root {
				s.warn("session %s was started from %s, not from this repository (%s)", existing.GetName(), rp, s.repo.root)
			}
			s.say("Resuming session %s...", existing.GetName())
			return s.resume(ctx, existing)
		}
	}

	identity := repoIdentity(ctx, s.repo)
	name := o.name
	if name == "" {
		if name, err = cl.freeSessionName(ctx, defaultSessionName(s.repo)); err != nil {
			return err
		}
	}
	var env *farstarv1.Environment
	if !o.noEnv {
		if env, err = s.chooseEnvironment(ctx, cl, identity); err != nil {
			return err
		}
	}
	req := &farstarv1.CreateSessionRequest{
		Name:       name,
		Tool:       toolOpencode,
		ToolConfig: map[string]string{toolKeyPort: strconv.Itoa(o.port), toolKeyProcess: opencodeProcess, toolKeyVersion: opencodeVersion},
		Source: &farstarv1.SessionSource{
			Repo: identity, RepoPath: s.repo.root, Host: hostname(),
			BaseBranch: s.repo.branchLabel(), BaseCommit: s.repo.head,
		},
		Directory: s.dir,
		Branch:    s.repo.branchLabel(),
	}
	autoStop := o.autoStop
	if env != nil && !o.autoStopSet && env.GetAutoStopAfter().AsDuration() > 0 {
		autoStop = env.GetAutoStopAfter().AsDuration()
	}
	req.AutoStopAfter = durationpb.New(autoStop)
	if o.sandbox != "" {
		req.SandboxId = o.sandbox
		req.ToolConfig[toolKeyOwnsSandbox] = "false"
	} else {
		resources, err := o.resources.proto()
		if err != nil {
			return err
		}
		sb := &farstarv1.CreateSandboxRequest{
			Image:        o.image,
			Resources:    resources,
			Connections:  o.connections,
			Secrets:      o.secrets,
			AllowedHosts: o.allowHosts,
			Labels:       map[string]string{"farstar.app": "opencode", "farstar.session": name},
		}
		if env != nil {
			sb.Image, sb.SnapshotId, sb.Connections = "", env.GetSnapshotId(), nil
			req.Environment = env.GetName()
		}
		if o.lifetime > 0 {
			sb.Lifetime = durationpb.New(o.lifetime)
		}
		req.Sandbox = sb
		if env != nil {
			s.say("Creating session %s from environment %s...", name, env.GetName())
		} else {
			s.say("Creating session %s in a sandbox from %s...", name, o.image)
		}
	}
	started := time.Now()
	resp, err := cl.sessions.CreateSession(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	s.ses, s.env = resp.Msg.GetSession(), env
	s.created = resp.Msg.GetCreatedSandbox() != nil
	id := s.ses.GetSandboxId()
	if tok := resp.Msg.GetToken(); tok != "" {
		expires := time.Now().Add(tokenTTL)
		if exp := resp.Msg.GetTokenExpiresAt(); exp != nil {
			expires = exp.AsTime()
		}
		a.rememberToken(id, sandboxToken{token: tok, scopes: []string{scopeExec, scopeFiles, scopePorts}, expires: expires})
	}
	if s.created {
		s.say("Sandbox %s is running (%s).", id, time.Since(started).Round(100*time.Millisecond))
	}
	if err := s.connect(ctx, id); err != nil {
		if o.rm {
			s.endSession(context.WithoutCancel(ctx))
		}
		return err
	}
	return nil
}

// resume starts the sandbox of an existing session when it is stopped and
// connects to it. The checkout in the sandbox is used as it is.
func (s *opencodeSession) resume(ctx context.Context, ses *farstarv1.Session) error {
	cl, err := s.a.controlClients()
	if err != nil {
		return err
	}
	if ses.GetState() == farstarv1.SessionState_SESSION_STATE_STOPPED {
		s.say("Starting the stopped sandbox %s...", ses.GetSandboxId())
	}
	started := time.Now()
	resp, err := cl.sessions.ResumeSession(ctx, connect.NewRequest(&farstarv1.ResumeSessionRequest{Id: ses.GetId()}))
	if err != nil {
		return err
	}
	if resp.Msg.GetStarted() {
		s.say("Sandbox %s is running again (%s).", ses.GetSandboxId(), time.Since(started).Round(100*time.Millisecond))
	}
	s.ses, s.resumed = resp.Msg.GetSession(), true
	s.created = s.ses.GetToolConfig()[toolKeyOwnsSandbox] != "false"
	if d := s.ses.GetDirectory(); d != "" {
		s.dir = d
	}
	if p, err := strconv.Atoi(s.ses.GetToolConfig()[toolKeyPort]); err == nil && p > 0 {
		s.opts.port = p
	}
	id := s.ses.GetSandboxId()
	if tok := resp.Msg.GetToken(); tok != "" {
		expires := time.Now().Add(tokenTTL)
		if exp := resp.Msg.GetTokenExpiresAt(); exp != nil {
			expires = exp.AsTime()
		}
		s.a.rememberToken(id, sandboxToken{token: tok, scopes: []string{scopeExec, scopeFiles, scopePorts}, expires: expires})
	}
	return s.connect(ctx, id)
}

// connect opens the relay session and waits for the agent's tunnel.
func (s *opencodeSession) connect(ctx context.Context, id string) error {
	sess, err := s.a.openSession(ctx, id, scopeExec, scopeFiles, scopePorts)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(time.Minute)
	for {
		client, err := sess.client(ctx)
		if err != nil {
			return err
		}
		st, err := client.Status(ctx)
		if err == nil && st.Connected {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return failf("unavailable", "sandbox %s is not connected to its relay", id)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	s.sess = sess
	switch {
	case s.ses != nil:
		s.branch = "farstar/" + s.ses.GetName()
	case s.repo != nil:
		s.branch = "farstar/" + s.repo.branchLabel() + "-" + shortSandboxID(id)
	}
	return nil
}

// shortSandboxID shortens a sandbox ID for use in a branch name.
func shortSandboxID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// sessionName is the name of the session, or the sandbox ID without one.
func (s *opencodeSession) sessionName() string {
	if s.ses != nil {
		return s.ses.GetName()
	}
	if s.sess != nil {
		return s.sess.id()
	}
	return ""
}

// endSession ends the session; its sandbox is deleted when the session
// created it. It reports whether the sandbox was deleted.
func (s *opencodeSession) endSession(ctx context.Context) bool {
	if s.ses == nil {
		return false
	}
	cl, err := s.a.controlClients()
	if err == nil {
		_, err = cl.sessions.EndSession(ctx, connect.NewRequest(&farstarv1.EndSessionRequest{Id: s.ses.GetId(), KeepSandbox: !s.created}))
	}
	if err != nil {
		s.warn("could not end session %s: %s (run 'farstar end %s')", s.ses.GetName(), classify(err).msg, s.ses.GetName())
		return false
	}
	return s.created
}

// run prepares the sandbox, starts the server and attaches to it. It returns
// when opencode exits or, with --no-attach, when ctx is cancelled.
func (s *opencodeSession) run(ctx context.Context) error {
	var err error
	if s.facts, err = s.sess.probeSandbox(ctx); err != nil {
		return err
	}
	s.state = path.Join(s.facts.home, ".farstar", "opencode")
	if s.resumed {
		// The checkout holds the session's work: it is never overwritten.
		s.synced = true
		s.say("Using the session's checkout at %s in the sandbox; local changes made since are not sent.", s.dir)
	} else {
		if err := s.sess.ensureTools(ctx); err != nil {
			return err
		}
		if err := s.sendRepo(ctx); err != nil {
			return err
		}
	}
	bin, installed, err := s.sess.ensureOpencode(ctx, s.facts, s.opts.upload, s.say)
	if err != nil {
		return err
	}
	if installed {
		s.say("Installed opencode %s at %s.", opencodeVersion, bin)
	} else if !s.resumed {
		s.say("opencode %s is already in the sandbox at %s.", opencodeVersion, bin)
	}
	if s.opts.copyAuth {
		if err := s.uploadAuth(ctx); err != nil {
			return err
		}
	}

	// The forward runs until this function returns, also after ctx is
	// cancelled, so that it is this code that decides when it stops.
	fwd, err := s.sess.startForward(context.WithoutCancel(ctx), s.opts.port, s.opts.localPort)
	if err != nil {
		return err
	}
	defer fwd.Close()
	url := "http://" + fwd.addr
	if err := s.ensureServer(ctx, bin, url); err != nil {
		return err
	}
	s.ready = true
	// While this command forwards, someone is attached: hold the sandbox
	// awake even when no connection is open through the forward.
	stopHold := s.sess.holdWhile(context.WithoutCancel(ctx), "attached-"+shortHost())
	defer stopHold()

	if !s.opts.noAttach && s.repo != nil {
		attached, err := s.attach(ctx, url)
		if attached || err != nil {
			return err
		}
		// opencode could not be opened here; the reason was printed. Fall
		// back to what --no-attach does.
	}
	if err := s.printReady(url, fwd.port); err != nil {
		return err
	}
	<-ctx.Done()
	return nil // interrupted: the normal way to stop
}

// sendRepo puts the local repository into the sandbox.
func (s *opencodeSession) sendRepo(ctx context.Context) error {
	if s.env != nil {
		done, err := s.updateFromEnvironment(ctx)
		if err != nil || done {
			return err
		}
		// The environment's checkout could not be used: send as usual.
	}
	sess, repo := s.sess, s.repo
	out, err := sess.sandboxScript(ctx, prepareDirScript, nil, s.dir)
	if err != nil {
		return err
	}
	switch state := keyValueLines(out)["state"]; state {
	case "created":
	case "repo":
		// A checkout from an earlier run, or one the image came with. It is
		// used as it is: overwriting it could destroy work.
		out, err := sess.sandboxScript(ctx, adoptScript, nil, s.dir, repo.head)
		if err != nil {
			return err
		}
		if keyValueLines(out)["state"] == "foreign" {
			return &cliError{
				code: "failed_precondition",
				msg:  fmt.Sprintf("%s in sandbox %s already holds a repository that does not contain the local commit %s", s.dir, sess.id(), repo.head[:12]),
				hint: "pass --dir to use another directory, or remove that directory in the sandbox",
				exit: exitError,
			}
		}
		s.synced = true
		s.say("Using the checkout that is already at %s in the sandbox; nothing was sent.", s.dir)
		return nil
	case "occupied":
		return &cliError{
			code: "failed_precondition",
			msg:  fmt.Sprintf("%s in sandbox %s exists and is not empty", s.dir, sess.id()),
			hint: "pass --dir to use another directory",
			exit: exitError,
		}
	default:
		hint := "pass --dir with a directory under the sandbox's home (" + s.facts.home + ") and --no-attach; see 'Paths' in docs/opencode.md"
		if s.t3 {
			hint = "pass --dir with a directory under the sandbox's home (" + s.facts.home + ")"
		}
		return &cliError{
			code: "permission_denied",
			msg:  fmt.Sprintf("cannot create %s in sandbox %s: the sandbox user may not write there and has no passwordless sudo", s.dir, sess.id()),
			hint: hint,
			exit: exitError,
		}
	}

	snap, release, err := repo.snapshot(ctx, s.opts.clean)
	if err != nil {
		return err
	}
	defer release()

	client, err := sess.client(ctx)
	if err != nil {
		return err
	}
	bundle := path.Join(s.state, "in.bundle")
	pr, pw := io.Pipe()
	bundled := make(chan error, 1)
	go func() {
		err := repo.writeBundle(ctx, snap, pw)
		pw.CloseWithError(err)
		bundled <- err
	}()
	cr := &countingReader{r: pr}
	err = client.WriteFile(ctx, bundle, cr, 0o600)
	// Unblock the bundle writer if the upload stopped reading early.
	pr.CloseWithError(io.ErrClosedPipe)
	bundleErr := <-bundled
	switch {
	case err != nil:
		// When the upload fails the bundle writer only sees a closed pipe:
		// the upload's error is the one that explains it.
		return fmt.Errorf("uploading the repository: %w", err)
	case bundleErr != nil:
		return bundleErr
	}

	wip := ""
	if snap.wip != "" {
		wip = "wip"
	}
	if _, err := sess.sandboxScript(ctx, importScript, nil, s.dir, bundle, repo.branchLabel(), snap.refPrefix, wip, repo.name, repo.email); err != nil {
		return fmt.Errorf("checking out the repository in the sandbox: %w", err)
	}
	s.synced = true

	subject, _ := repo.git(ctx, nil, "log", "-1", "--format=%s", repo.head)
	s.say("Sent %s to %s:%s (%s)", repo.branchLabel(), sess.id(), s.dir, byteSize(cr.n))
	s.say("  commit %s %s", repo.head[:12], subject)
	switch {
	case s.opts.clean:
		s.say("  committed state only (--clean)")
	case len(snap.changes) == 0:
		s.say("  no uncommitted changes")
	default:
		s.say("  %d uncommitted or untracked file(s), as uncommitted changes:", len(snap.changes))
		const show = 20
		for i, line := range snap.changes {
			if i == show {
				s.say("    ... and %d more", len(snap.changes)-show)
				break
			}
			s.say("    %s", strings.ReplaceAll(line, "\t", " "))
		}
	}
	s.say("  ignored files are never sent")
	return nil
}

func byteSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// uploadAuth copies this machine's opencode credentials into the sandbox.
func (s *opencodeSession) uploadAuth(ctx context.Context) error {
	f, err := os.Open(s.localAuth)
	if err != nil {
		return err
	}
	defer f.Close()
	client, err := s.sess.client(ctx)
	if err != nil {
		return err
	}
	dst := path.Join(s.facts.dataDir, "opencode", "auth.json")
	if err := client.WriteFile(ctx, dst, f, 0o600); err != nil {
		return fmt.Errorf("uploading auth.json: %w", err)
	}
	s.warn("--copy-auth: your opencode credentials from %s are now stored in sandbox %s at %s. "+
		"Everything running in the sandbox can read them, they are part of any snapshot taken of it, "+
		"and they stay there until the sandbox is deleted.", s.localAuth, s.sess.id(), dst)
	return nil
}

// ---------------------------------------------------------------------------
// Server
// ---------------------------------------------------------------------------

// localHTTP talks to the forwarded port. It never uses a proxy, and no
// connection is kept, so each probe travels through a fresh tunnel.
var localHTTP = &http.Client{
	Timeout:   10 * time.Second,
	Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
}

// opencodeInfo is the part of GET /api/info that is read.
type opencodeInfo struct {
	Version string `json:"version"`
}

// probeServer asks the server behind url who it is. It returns the HTTP
// status, or 0 when nothing answered.
func probeServer(ctx context.Context, url, password string) (status int, info opencodeInfo) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/api/info", nil)
	if err != nil {
		return 0, info
	}
	req.SetBasicAuth(opencodeUser, password)
	resp, err := localHTTP.Do(req)
	if err != nil {
		return 0, info
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info)
	}
	return resp.StatusCode, info
}

// ensureServer makes sure opencode's server runs in the sandbox as a process
// supervised by the agent, and answers on the forwarded port. The agent
// restarts it when it exits and starts it again after the sandbox was
// stopped and started; its activity probe tells the agent whether an
// opencode session is running, which keeps an unattended sandbox awake. The
// password stays the same for the life of the session, so a resumed session
// is the same server with the same opencode sessions.
// opencodePasswordPattern is the password ensureServer generates: 24 random
// bytes in hex.
var opencodePasswordPattern = regexp.MustCompile(`^[0-9a-f]{48}$`)

func (s *opencodeSession) ensureServer(ctx context.Context, bin, url string) error {
	sess := s.sess
	client, err := sess.client(ctx)
	if err != nil {
		return err
	}
	passwordFile := path.Join(s.state, "password")
	if raw, err := client.ReadFile(ctx, passwordFile); err == nil {
		s.password = strings.TrimSpace(string(raw))
		// The file is in the sandbox, and the password is printed in a
		// command line to copy: it must be exactly what this code writes.
		if s.password != "" && !opencodePasswordPattern.MatchString(s.password) {
			return &cliError{
				code: "failed_precondition",
				msg:  fmt.Sprintf("the opencode password file %s in sandbox %s is not one Farstar wrote", passwordFile, sess.id()),
				hint: "end the session with 'farstar end', or remove that file in the sandbox, then start again",
				exit: exitError,
			}
		}
	}
	if s.password == "" {
		var raw [24]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return err
		}
		s.password = hex.EncodeToString(raw[:])
		if err := client.WriteFile(ctx, passwordFile, strings.NewReader(s.password+"\n"), 0o600); err != nil {
			return err
		}
	}
	env := map[string]string{}
	for k, v := range s.opts.env.m {
		env[k] = v
	}
	env["OPENCODE_PASSWORD"] = s.password
	local := "http://127.0.0.1:" + strconv.Itoa(s.opts.port)
	spec := agentapi.ProcessSpec{
		Cmd:     []string{bin, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(s.opts.port)},
		Cwd:     s.dir,
		Env:     env,
		Restart: agentapi.RestartAlways,
		Activity: &agentapi.ProcessActivity{
			Kind: agentapi.ProbeOpencode, URL: local, Username: opencodeUser, Password: s.password,
		},
	}
	if s.resumed && len(s.opts.env.m) == 0 {
		// Keep the environment the server was started with.
		if cur, err := client.Process(ctx, opencodeProcess); err == nil && cur.State == agentapi.ProcessRunning {
			if status, _ := probeServer(ctx, url, s.password); status == http.StatusOK {
				s.say("opencode's server is running in the sandbox.")
				return nil
			}
		}
	}
	st, err := client.StartProcess(ctx, opencodeProcess, spec)
	if err != nil {
		return fmt.Errorf("starting opencode's server: %w", err)
	}
	if st.State == agentapi.ProcessFailed {
		return &cliError{code: "unavailable", msg: fmt.Sprintf("opencode's server in sandbox %s could not be started: %s", sess.id(), st.Error), exit: exitError}
	}

	deadline := time.Now().Add(opencodeStartTimeout)
	lastStatus := 0
	announced := false
	for tries := 1; ; tries++ {
		status, info := probeServer(ctx, url, s.password)
		if status == http.StatusOK {
			if info.Version != "" && info.Version != opencodeVersion {
				s.warn("the server reports opencode %s, expected %s", info.Version, opencodeVersion)
			}
			return nil
		}
		if !announced && tries == 2 {
			s.say("Waiting for opencode's server in the sandbox...")
			announced = true
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if status != 0 {
			lastStatus = status
		}
		reason := ""
		switch {
		case time.Now().After(deadline):
			reason = fmt.Sprintf("did not answer within %s", opencodeStartTimeout)
		case tries%8 == 0:
			if cur, err := client.Process(ctx, opencodeProcess); err == nil && cur.State != agentapi.ProcessRunning && cur.Restarts >= 3 {
				reason = "keeps exiting"
			}
		}
		if reason != "" {
			msg := fmt.Sprintf("opencode's server in sandbox %s %s", sess.id(), reason)
			if lastStatus == http.StatusUnauthorized {
				msg += fmt.Sprintf("; something else on port %d refuses the password", s.opts.port)
			}
			if log, _ := client.ProcessLogs(context.WithoutCancel(ctx), opencodeProcess, 15); strings.TrimSpace(string(log)) != "" {
				msg += "\nserver log:\n" + strings.TrimRight(string(log), "\n")
			}
			return &cliError{code: "unavailable", msg: msg, hint: "pass --port to use another sandbox port; see 'Troubleshooting' in docs/opencode.md", exit: exitError}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (s *opencodeSession) printReady(url string, port int) error {
	a := s.a
	envName := ""
	if s.env != nil {
		envName = s.env.GetName()
	}
	if a.json {
		return a.printEvent(opencodeReady{
			Event: "ready", Session: s.sessionName(), SandboxID: s.sess.id(), URL: url, Username: opencodeUser, Password: s.password,
			LocalPort: port, Directory: s.dir, Branch: s.branch, OpencodeVersion: opencodeVersion, Environment: envName,
		})
	}
	stop := "press Ctrl-C to stop forwarding; the session keeps running"
	if s.opts.rm {
		stop = "press Ctrl-C to stop, bring the work back and end the session"
	}
	_, err := fmt.Fprintf(a.stdout, `Session:    %s
Sandbox:    %s
Directory:  %s
URL:        %s
Username:   %s
Password:   %s
Attach:     OPENCODE_PASSWORD=%s opencode --server %s
            (run it from %s; a browser can open the URL too)
Branch:     %s ('farstar pull %s' brings the work back there)
Forwarding until interrupted (%s)
`, s.sessionName(), s.sess.id(), s.dir, url, opencodeUser, s.password, s.password, url, s.localDirHint(), s.branch, s.sessionName(), stop)
	return err
}

func (s *opencodeSession) localDirHint() string {
	if s.repo != nil && s.dir == filepath.ToSlash(s.repo.root) {
		return s.repo.root
	}
	return "a local directory whose path is also " + s.dir
}

// ---------------------------------------------------------------------------
// Attach
// ---------------------------------------------------------------------------

// attach runs the local opencode against the forwarded server with the
// user's terminal. attached is false when opencode could not be run here at
// all; why was then printed. Otherwise err carries opencode's exit code.
func (s *opencodeSession) attach(ctx context.Context, url string) (attached bool, err error) {
	a := s.a
	bin, err := exec.LookPath("opencode")
	if err != nil {
		fmt.Fprintf(a.stderr, `farstar: opencode is not installed on this machine, so it cannot be opened here.
Install opencode %s with one of:
  curl -fsSL https://opencode.ai/v2/install | bash -s -- --version %s
  npm install -g @opencode/cli@%s
then attach to the URL below.
`, opencodeVersion, opencodeVersion, opencodeVersion)
		return false, nil
	}
	if v := localOpencodeVersion(ctx, bin); v != opencodeVersion {
		if major, _, _ := strings.Cut(v, "."); major != strings.SplitN(opencodeVersion, ".", 2)[0] {
			fmt.Fprintf(a.stderr, `farstar: the local opencode (%s) is version %q, which cannot talk to the opencode %s server in the sandbox.
Install opencode %s with:
  curl -fsSL https://opencode.ai/v2/install | bash -s -- --version %s
then attach to the URL below.
`, bin, v, opencodeVersion, opencodeVersion, opencodeVersion)
			return false, nil
		}
		s.warn("the local opencode is %s and the sandbox runs %s; if they do not get along, install %s locally", v, opencodeVersion, opencodeVersion)
	}

	// opencode's client names its own working directory as the place the
	// server should work in, so it has to run somewhere whose path is the
	// path of the checkout in the sandbox.
	dir := s.repo.cwd
	if root := filepath.ToSlash(s.repo.root); s.dir != root {
		rel, _ := filepath.Rel(s.repo.root, s.repo.cwd)
		dir = filepath.Join(filepath.FromSlash(s.dir), rel)
		resolved, err := filepath.EvalSymlinks(dir)
		if st, statErr := os.Stat(dir); err != nil || statErr != nil || !st.IsDir() || filepath.ToSlash(resolved) != filepath.ToSlash(dir) {
			fmt.Fprintf(a.stderr, `farstar: opencode cannot be opened here: its client tells the server to work in the
client's own directory, and %s (from --dir) is not a directory on this machine.
Open the URL below in a browser instead, or leave out --dir.
`, dir)
			return false, nil
		}
	}

	cmd := exec.Command(bin, append([]string{"--server", url}, s.opts.args...)...)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin, a.stdout, a.stderr
	// The password goes in the environment so it is not in the process list.
	cmd.Env = append(os.Environ(), "OPENCODE_PASSWORD="+s.password)
	if err := cmd.Start(); err != nil {
		return true, fmt.Errorf("starting %s: %w", bin, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		// Farstar was told to stop. Ask opencode to stop too, so that it can
		// restore the terminal, and do not wait for it for ever.
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err = <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			err = <-done
		}
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exitErr):
		code := exitErr.ExitCode()
		if code < 0 {
			code = exitKilled
		}
		return true, &remoteExit{code: code}
	}
	return true, err
}

// localOpencodeVersion returns the version the local opencode reports, or ""
// when it cannot be read.
func localOpencodeVersion(ctx context.Context, bin string) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	return strings.TrimPrefix(fields[len(fields)-1], "v")
}

// ---------------------------------------------------------------------------
// Bringing the work back
// ---------------------------------------------------------------------------

// finish reports how the run ended. By default the session keeps running
// (detached). With --rm the work is brought back, then the session ends and
// its sandbox is deleted when the session created it. runErr is what the run
// ended with.
func (s *opencodeSession) finish(ctx context.Context, runErr error) error {
	a, id := s.a, s.sess.id()
	res := opencodeExit{Event: "exit", Session: s.sessionName(), SandboxID: id}
	if runErr != nil && !s.ready && !s.resumed && !errors.Is(runErr, context.Canceled) && s.ses != nil {
		// A new session that never got its server running holds no work:
		// do not leave it behind.
		if s.endSession(context.WithoutCancel(ctx)) {
			s.say("Ended session %s and deleted sandbox %s: it could not be set up.", s.sessionName(), id)
		}
		return runErr
	}
	if !s.opts.rm {
		res.Detached = true
		if a.json {
			if err := a.printEvent(res); err != nil && runErr == nil {
				return err
			}
		} else {
			s.printDetached()
		}
		return runErr
	}

	// The session's context is usually cancelled by now. Cleanup gets its
	// own, which an interrupt from here on cancels.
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

	var backErr error
	if s.synced {
		s.say("Bringing the sandbox's work back...")
		backErr = s.bringBack(cctx, &res)
	}
	if backErr == nil {
		// Ending now would destroy work that could not be brought back.
		res.Deleted = s.endSession(cctx)
	}

	if a.json {
		if err := a.printEvent(res); err != nil && runErr == nil && backErr == nil {
			return err
		}
	} else {
		s.printExit(res, backErr)
	}
	if backErr != nil {
		ce := classify(backErr)
		if errors.Is(backErr, context.Canceled) {
			ce = &cliError{code: "interrupted", msg: "interrupted while bringing the work back", exit: exitInterrupted}
		} else {
			ce.msg = "could not bring the sandbox's work back: " + ce.msg
		}
		name := s.sessionName()
		ce.hint = fmt.Sprintf("session %s was kept: run 'farstar pull %s' to try again, or 'farstar end %s --discard' to discard it", name, name, name)
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			a.printError(ce)
			return runErr
		}
		return ce
	}
	return runErr
}

// printDetached tells the user the session keeps running and how to get
// back to it.
func (s *opencodeSession) printDetached() {
	w, name := s.a.stderr, s.sessionName()
	fmt.Fprintf(w, "\nSession %s keeps running in sandbox %s.\n", name, s.sess.id())
	fmt.Fprintf(w, "  Come back:      farstar attach %s\n", name)
	fmt.Fprintf(w, "  Get the work:   farstar pull %s   (into branch %s)\n", name, s.branch)
	fmt.Fprintf(w, "  Finish:         farstar end %s    (pulls, then deletes the sandbox)\n", name)
	if s.ses == nil {
		return
	}
	stop := s.ses.GetAutoStopAfter().AsDuration()
	switch {
	case stop == 0:
		fmt.Fprintln(w, "  It is never stopped for being idle (--auto-stop 0): it runs, and costs money, until you end it.")
	case !s.ses.GetCanStop():
		fmt.Fprintf(w, "  Provider %s cannot stop sandboxes: it keeps running, and costing money, until you end it.\n", orDash(s.ses.GetProvider()))
	default:
		fmt.Fprintf(w, "  It stops by itself after %s with nothing running; 'farstar attach' starts it again.\n", stop)
	}
}

func (s *opencodeSession) printExit(res opencodeExit, backErr error) {
	w := s.a.stdout
	if backErr == nil && s.synced {
		printPulled(w, res)
	}
	switch {
	case res.Deleted:
		fmt.Fprintf(w, "Ended session %s and deleted sandbox %s.\n", res.Session, res.SandboxID)
	case backErr == nil && s.ses != nil:
		fmt.Fprintf(w, "Ended session %s; sandbox %s was not created by it and was kept.\n", res.Session, res.SandboxID)
	}
}

// printPulled describes the branch the work was brought back to.
func printPulled(w io.Writer, res opencodeExit) {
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

// bringBack commits what is uncommitted in the sandbox, fetches what is new
// into a local branch and fills in res.
func (s *opencodeSession) bringBack(ctx context.Context, res *opencodeExit) error {
	sess, repo := s.sess, s.repo
	msg := "farstar: uncommitted changes from sandbox " + sess.id()
	out, err := sess.sandboxScript(ctx, collectScript, nil, s.dir, msg, repo.name, repo.email)
	if err != nil {
		return err
	}
	kv := keyValueLines(out)
	base, head := kv["base"], kv["head"]
	count, _ := strconv.Atoi(kv["count"])
	if base == "" || head == "" {
		return errors.New("the sandbox checkout did not report its state")
	}
	// What the sandbox prints is untrusted: only full commit IDs go to the
	// local git.
	if !validObjectID(base) || !validObjectID(head) {
		return fmt.Errorf("the sandbox checkout reported commits that are not commit IDs (base %q, head %q)", truncate(base, 80), truncate(head, 80))
	}
	if count == 0 || repo.onFarstarBranch(ctx, head) {
		// Nothing was done, or an earlier run already fetched it.
		return nil
	}

	mode := "new"
	if !repo.hasCommit(ctx, base) {
		// The upload came from another clone. Without the base commit here,
		// only a bundle with the full history can be fetched.
		mode = "full"
	}
	bundle := path.Join(s.state, "out.bundle")
	if _, err := sess.sandboxScript(ctx, bundleOutScript, nil, s.dir, bundle, mode); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "farstar-bundle-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	local := filepath.Join(tmp, "out.bundle")
	if _, err := s.a.download(ctx, remotePath{id: sess.id(), path: bundle}, local); err != nil {
		return err
	}
	branch, err := repo.fetchBundle(ctx, local, s.branch, head)
	if err != nil {
		return err
	}
	if client, err := sess.client(ctx); err == nil {
		_ = client.DeleteFile(ctx, bundle)
	}
	res.Branch = branch
	res.Commits = count
	res.CommittedUncommitted = kv["committed"] == "1"
	return nil
}

// ---------------------------------------------------------------------------
// Port forward
// ---------------------------------------------------------------------------

// portForward is a local listener piped to a port in a sandbox, the
// mechanism of "farstar forward" as a value that can be started and stopped.
type portForward struct {
	addr   string
	port   int
	ln     net.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// startForward listens on 127.0.0.1:localPort (0 picks a free port) and
// pipes every connection to remotePort in the sandbox until Close is called
// or ctx ends. A connection whose sandbox side cannot be reached is closed.
func (s *session) startForward(ctx context.Context, remotePort, localPort int) (*portForward, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)))
	if err != nil {
		return nil, failf("unavailable", "cannot listen on 127.0.0.1:%d: %v", localPort, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	f := &portForward{addr: ln.Addr().String(), ln: ln, cancel: cancel}
	if tcp, ok := ln.Addr().(*net.TCPAddr); ok {
		f.port = tcp.Port
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		_ = serveForward(ctx, ln, func(ctx context.Context) (io.ReadWriteCloser, error) {
			return s.dialPort(ctx, remotePort)
		}, nil)
	}()
	return f, nil
}

// Close stops listening and closes every forwarded connection.
func (f *portForward) Close() {
	f.cancel()
	_ = f.ln.Close()
	f.wg.Wait()
}
