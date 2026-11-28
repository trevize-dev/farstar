package cli

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
)

// Sessions: named, long-lived units of work in a sandbox, kept by the
// control plane (see docs/sessions.md). "farstar opencode" starts them; the
// commands here list, resume, pull and end them for any tool.

const (
	// toolOpencode is the Session.tool of opencode sessions.
	toolOpencode = "opencode"
	// opencodeProcess is the name of opencode's server among the agent's
	// supervised processes.
	opencodeProcess = "opencode"
	// defaultAutoStop is the idle time after which a session's sandbox is
	// stopped.
	defaultAutoStop = 30 * time.Minute
)

// Keys of Session.tool_config that this client writes.
const (
	toolKeyPort    = "port"
	toolKeyProcess = "process"
	toolKeyVersion = "version"
	// toolKeyOwnsSandbox is "false" when the session runs on a sandbox it
	// did not create, which ending it must not delete.
	toolKeyOwnsSandbox = "owns_sandbox"
)

var sessionNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

func validSessionName(s string) bool { return sessionNameRE.MatchString(s) }

// controlClients are the session and environment clients, built from the
// same settings as the other control-plane clients.
type controlClients struct {
	sessions farstarv1connect.SessionServiceClient
	envs     farstarv1connect.EnvironmentServiceClient
	api      *api
}

func (a *app) controlClients() (*controlClients, error) {
	api, err := a.api()
	if err != nil {
		return nil, err
	}
	key := api.settings.apiKey
	auth := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+key)
			return next(ctx, req)
		}
	}))
	return &controlClients{
		sessions: farstarv1connect.NewSessionServiceClient(a.http, api.settings.apiURL, auth),
		envs:     farstarv1connect.NewEnvironmentServiceClient(a.http, api.settings.apiURL, auth),
		api:      api,
	}, nil
}

// findSession returns the open session with this name or ID, or nil.
func (c *controlClients) findSession(ctx context.Context, ref string) (*farstarv1.Session, error) {
	resp, err := c.sessions.GetSession(ctx, connect.NewRequest(&farstarv1.GetSessionRequest{Id: ref}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if resp.Msg.GetSession().GetState() == farstarv1.SessionState_SESSION_STATE_ENDED {
		return nil, nil
	}
	return resp.Msg.GetSession(), nil
}

// mustSession returns an open session or a not-found error that says how to
// list them.
func (c *controlClients) mustSession(ctx context.Context, ref string) (*farstarv1.Session, error) {
	resp, err := c.sessions.GetSession(ctx, connect.NewRequest(&farstarv1.GetSessionRequest{Id: ref}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, &cliError{code: "not_found", msg: fmt.Sprintf("there is no session %q", ref), hint: "'farstar sessions' lists them", exit: exitError}
	}
	if err != nil {
		return nil, err
	}
	return resp.Msg.GetSession(), nil
}

// freeSessionName returns base, or base with the first free numeric suffix.
func (c *controlClients) freeSessionName(ctx context.Context, base string) (string, error) {
	for i := 1; i < 100; i++ {
		name := base
		if i > 1 {
			suffix := "-" + strconv.Itoa(i)
			name = base[:min(len(base), 63-len(suffix))] + suffix
		}
		s, err := c.findSession(ctx, name)
		if err != nil {
			return "", err
		}
		if s == nil {
			return name, nil
		}
	}
	return "", failf("error", "no free session name based on %q", base)
}

var nameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// defaultSessionName is REPO-BRANCH, made safe for a session name.
func defaultSessionName(r *localRepo) string {
	n := nameUnsafe.ReplaceAllString(path.Base(r.root)+"-"+r.branchLabel(), "-")
	n = strings.Trim(n, "-._")
	if len(n) > 50 {
		n = strings.TrimRight(n[:50], "-._")
	}
	if n == "" || !validSessionName(n) {
		return "session"
	}
	return n
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

var scpLikeRE = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

// repoIdentity names a repository the same way on every clone: its origin
// remote as host/path ("github.com/acme/app"), or "root:" and its first
// commit when it has no remote.
func repoIdentity(ctx context.Context, r *localRepo) string {
	if remote, err := r.git(ctx, nil, "remote", "get-url", "origin"); err == nil && remote != "" {
		if id := normalizeRemote(remote); id != "" {
			return id
		}
	}
	roots, err := r.git(ctx, nil, "rev-list", "--max-parents=0", "HEAD")
	if err != nil || roots == "" {
		return "root:" + r.head
	}
	lines := strings.Fields(roots)
	return "root:" + lines[len(lines)-1]
}

func normalizeRemote(raw string) string {
	raw = strings.TrimSpace(raw)
	var host, p string
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		host, p = u.Hostname(), u.Path
	} else if m := scpLikeRE.FindStringSubmatch(raw); m != nil && !strings.HasPrefix(raw, "/") {
		host, p = m[1], m[2]
	} else {
		return ""
	}
	p = strings.TrimSuffix(strings.Trim(p, "/"), ".git")
	if host == "" || p == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + p
}

// ---------------------------------------------------------------------------
// Commands
// ---------------------------------------------------------------------------

func workSessionCommands() []*command {
	return []*command{
		{
			name:  "sessions",
			short: "List sessions with their state and last activity",
			long: `Lists the sessions that have not ended, newest first. A session is a sandbox
with a checkout and a tool (such as opencode) that keeps running when you
leave; see docs/sessions.md.

STATE is running, stopped (by you or for being idle), starting, or lost (the
sandbox is gone). ACTIVE is what kept the sandbox busy at the last check, or
how long ago it last was. A session on a provider that cannot stop sandboxes
is marked "costs money while idle".`,
			example: "farstar sessions\nfarstar sessions --all --json",
			run:     runSessions,
		},
		{
			name:  "attach",
			args:  "NAME|ID [-- OPENCODE_ARGS...]",
			short: "Reconnect to a session, starting its sandbox first when it was stopped",
			long: `Resumes the session: starts its sandbox when it is stopped, makes sure the
tool's server runs (the agent restarts it), forwards its port again and opens
the local client on it. Quitting the client leaves the session running.

The local client runs in the session's directory, which must exist on this
machine for opencode; otherwise the URL and password are printed as with
--no-attach.`,
			example: "farstar attach fix-login",
			run:     runAttach,
		},
		{
			name:  "pull",
			args:  "NAME|ID",
			short: "Bring a session's work back as a local branch, leaving the session running",
			long: `Commits what is uncommitted in the session's checkout and fetches the new
commits into the local branch farstar/NAME, fast-forwarding it on later
pulls. Run it from the repository the session was started from, or from
another clone of it. Your working tree and current branch are not touched.

A stopped sandbox is started to pull from it; it stops again by itself when
idle.`,
			example: "farstar pull fix-login && git merge farstar/fix-login",
			run:     runPull,
		},
		{
			name:  "end",
			args:  "NAME|ID",
			short: "Pull a session's work, then end the session and delete its sandbox",
			long: `Brings the work back like 'farstar pull' and then ends the session, which
deletes its sandbox (not one the session was started on with --sandbox).
When the work cannot be brought back, nothing is ended; --discard ends the
session without bringing anything back.`,
			example: "farstar end fix-login\nfarstar end old-experiment --discard",
			run:     runEnd,
		},
	}
}

// sessionState is the lowercase state of a session.
func sessionState(s *farstarv1.Session) string {
	st := enumLabel(s.GetState().String(), "SESSION_STATE_")
	if s.GetState() == farstarv1.SessionState_SESSION_STATE_STOPPED && s.GetStopReason() != "" {
		st += " (" + s.GetStopReason() + ")"
	}
	return st
}

// activityLabel says what keeps a session busy, or how long it has been idle.
func activityLabel(s *farstarv1.Session, now time.Time) string {
	act := s.GetActivity()
	if act == nil || act.GetCheckedAt() == nil {
		return "-"
	}
	if act.GetBusy() {
		return "busy: " + strings.Join(act.GetReasons(), ",")
	}
	if la := act.GetLastActiveAt(); la != nil {
		return "idle " + agoLabel(now.Sub(la.AsTime()))
	}
	return "idle"
}

func agoLabel(d time.Duration) string {
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + "s"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(d/(24*time.Hour))) + "d"
}

func autoStopLabel(s *farstarv1.Session) string {
	d := s.GetAutoStopAfter().AsDuration()
	switch {
	case d == 0:
		return "never"
	case !s.GetCanStop():
		return "cannot stop"
	}
	return d.String()
}

func runSessions(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	all := fs.Bool("all", false, "Include ended sessions")
	repoOnly := fs.Bool("here", false, "Only sessions of the repository in the current directory")
	tool := fs.String("tool", "", "Only sessions of this `tool`")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	cl, err := a.controlClients()
	if err != nil {
		return err
	}
	req := &farstarv1.ListSessionsRequest{IncludeEnded: *all, Tool: *tool}
	if *repoOnly {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		repo, err := openLocalRepo(ctx, cwd)
		if err != nil {
			return err
		}
		req.Repo = repoIdentity(ctx, repo)
	}
	resp, err := cl.sessions.ListSessions(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	list := resp.Msg.GetSessions()
	if len(list) == 0 {
		fmt.Fprintln(a.stderr, "No sessions. 'farstar opencode' in a repository starts one.")
		return nil
	}
	now := time.Now()
	rows := make([][]string, 0, len(list))
	costly := false
	for _, s := range list {
		note := ""
		if s.GetState() == farstarv1.SessionState_SESSION_STATE_RUNNING && !s.GetCanStop() {
			note = "costs money while idle"
			costly = true
		}
		if s.GetEnvironment() != "" {
			note = strings.TrimLeft(note+", env "+s.GetEnvironment(), ", ")
		}
		rows = append(rows, []string{
			s.GetName(), sessionState(s), orDash(s.GetTool()), s.GetSandboxId(), orDash(s.GetSource().GetRepoPath()),
			activityLabel(s, now), autoStopLabel(s), orDash(note),
		})
	}
	a.table([]string{"NAME", "STATE", "TOOL", "SANDBOX", "FROM", "ACTIVE", "AUTO-STOP", "NOTE"}, rows)
	if costly {
		fmt.Fprintln(a.stderr, "\nSessions marked \"costs money while idle\" run on a provider that cannot stop sandboxes: end them with 'farstar end NAME' when done.")
	}
	return nil
}

// sessionFromRef builds an opencodeSession for an existing session: the
// local repository is the session's checkout path when it exists on this
// machine, else the repository in the current directory.
func (a *app) sessionFromRef(ctx context.Context, cl *controlClients, ref string, needRepo bool) (*opencodeSession, *farstarv1.Session, error) {
	ses, err := cl.mustSession(ctx, ref)
	if err != nil {
		return nil, nil, err
	}
	if ses.GetState() == farstarv1.SessionState_SESSION_STATE_ENDED {
		return nil, nil, failf("failed_precondition", "session %s has ended", ses.GetName())
	}
	if ses.GetState() == farstarv1.SessionState_SESSION_STATE_LOST {
		return nil, nil, &cliError{code: "failed_precondition", msg: fmt.Sprintf("the sandbox of session %s is gone (%s)", ses.GetName(), enumLabel(ses.GetSandboxState().String(), "SANDBOX_STATE_")), hint: "'farstar end " + ses.GetName() + " --discard' removes the session", exit: exitError}
	}
	s := &opencodeSession{a: a, ses: ses, dir: ses.GetDirectory()}
	s.opts.port = opencodeDefaultPort
	var repo *localRepo
	for _, dir := range []string{ses.GetSource().GetRepoPath(), "."} {
		if dir == "" {
			continue
		}
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		r, err := openLocalRepo(ctx, dir)
		if err != nil {
			continue
		}
		if dir == "." && ses.GetSource().GetRepo() != "" && repoIdentity(ctx, r) != ses.GetSource().GetRepo() {
			continue
		}
		repo = r
		break
	}
	if repo == nil && needRepo {
		return nil, nil, &cliError{
			code: "failed_precondition",
			msg:  fmt.Sprintf("session %s came from %s, which is not on this machine", ses.GetName(), orDash(ses.GetSource().GetRepoPath())),
			hint: "run the command from a clone of " + orDash(ses.GetSource().GetRepo()),
			exit: exitError,
		}
	}
	s.repo = repo
	return s, ses, nil
}

func runAttach(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	var o opencodeOptions
	fs.BoolVar(&o.noAttach, "no-attach", false, "Do not open the client: print the URL and keep the port forwarded until interrupted")
	fs.IntVar(&o.localPort, "local-port", 0, "Local `port` to forward (default: a free one)")
	fs.BoolVar(&o.upload, "upload-opencode", false, "Download opencode on this machine and upload it, for sandboxes that cannot reach github.com")
	pos, rest, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("usage is 'farstar attach NAME|ID' (see 'farstar attach --help')")
	}
	if a.json && !o.noAttach {
		return usagef("--json needs --no-attach: an attached client owns the terminal")
	}
	cl, err := a.controlClients()
	if err != nil {
		return err
	}
	s, ses, err := a.sessionFromRef(ctx, cl, pos[0], false)
	if err != nil {
		return err
	}
	if ses.GetTool() != toolOpencode {
		return failf("failed_precondition", "session %s runs %s; this command attaches opencode sessions", ses.GetName(), orDash(ses.GetTool()))
	}
	o.port, o.args = s.opts.port, rest
	s.opts = o
	if s.repo == nil && !o.noAttach {
		fmt.Fprintf(a.stderr, "farstar: %s is not on this machine, so opencode cannot be opened here; printing the URL instead.\n", s.dir)
	}
	if err := s.resume(ctx, ses); err != nil {
		return err
	}
	runErr := s.run(ctx)
	return s.finish(ctx, runErr)
}

// pullSession brings a session's work back. The sandbox is started when it
// is stopped.
func (a *app) pullSession(ctx context.Context, cl *controlClients, ref string) (*opencodeSession, opencodeExit, error) {
	s, ses, err := a.sessionFromRef(ctx, cl, ref, true)
	if err != nil {
		return nil, opencodeExit{}, err
	}
	res := opencodeExit{Event: "pull", Session: ses.GetName(), SandboxID: ses.GetSandboxId()}
	if err := s.resume(ctx, ses); err != nil {
		return nil, res, err
	}
	if s.facts, err = s.sess.probeSandbox(ctx); err != nil {
		return nil, res, err
	}
	s.state = path.Join(s.facts.home, ".farstar", "opencode")
	if err := s.bringBack(ctx, &res); err != nil {
		return nil, res, err
	}
	return s, res, nil
}

func runPull(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	cl, err := a.controlClients()
	if err != nil {
		return err
	}
	_, res, err := a.pullSession(ctx, cl, pos[0])
	if err != nil {
		return err
	}
	if a.json {
		return a.printEvent(res)
	}
	printPulled(a.stdout, res)
	fmt.Fprintf(a.stdout, "Session %s keeps running.\n", res.Session)
	return nil
}

func runEnd(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	discard := fs.Bool("discard", false, "End the session without bringing its work back")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	cl, err := a.controlClients()
	if err != nil {
		return err
	}
	res := opencodeExit{Event: "end"}
	var ses *farstarv1.Session
	if *discard {
		if ses, err = cl.mustSession(ctx, pos[0]); err != nil {
			return err
		}
		res.Session, res.SandboxID = ses.GetName(), ses.GetSandboxId()
	} else {
		var s *opencodeSession
		s, res, err = a.pullSession(ctx, cl, pos[0])
		if err != nil {
			ce := classify(err)
			ce.msg = "the session was not ended: " + ce.msg
			if ce.hint == "" {
				ce.hint = "fix the problem and run 'farstar end " + pos[0] + "' again, or add --discard to end it without its work"
			}
			return ce
		}
		res.Event, ses = "end", s.ses
	}
	keep := ses.GetToolConfig()[toolKeyOwnsSandbox] == "false"
	if _, err := cl.sessions.EndSession(ctx, connect.NewRequest(&farstarv1.EndSessionRequest{Id: ses.GetId(), KeepSandbox: keep})); err != nil {
		return err
	}
	res.Deleted = !keep
	if a.json {
		return a.printEvent(res)
	}
	if !*discard {
		printPulled(a.stdout, res)
	}
	if res.Deleted {
		fmt.Fprintf(a.stdout, "Ended session %s and deleted sandbox %s.\n", res.Session, res.SandboxID)
	} else {
		fmt.Fprintf(a.stdout, "Ended session %s; sandbox %s was kept (the session did not create it).\n", res.Session, res.SandboxID)
	}
	return nil
}

// holdRenew is how often a client renews its keep-alive hold; the hold
// lasts three times as long, so a client that dies lets go soon after.
var holdRenew = time.Minute

// holdWhile keeps a keep-alive hold on the sandbox until the returned
// function is called, which releases it. Failures are ignored: the hold only
// delays an idle stop.
func (s *session) holdWhile(ctx context.Context, name string) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(holdRenew)
		defer t.Stop()
		for {
			if c, err := s.client(ctx); err == nil {
				_ = c.Hold(ctx, name, 3*holdRenew)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return func() {
		cancel()
		<-done
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		if c, err := s.client(rctx); err == nil {
			_ = c.Release(rctx, name)
		}
	}
}

// shortHost is this machine's name, made safe for a hold name.
func shortHost() string {
	h := strings.Trim(nameUnsafe.ReplaceAllString(hostname(), "-"), "-._")
	if h == "" {
		return "client"
	}
	if len(h) > 40 {
		h = h[:40]
	}
	return h
}
