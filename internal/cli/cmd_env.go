package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/agentapi"
)

// Environments: a snapshot of a sandbox with a repository's dependencies and
// tools installed, built from the recipe in .farstar/environment.toml. See
// docs/environments.md.

func envCommands() []*command {
	return []*command{
		{
			name:  "env build",
			short: "Build the repository's environment from .farstar/environment.toml",
			long: `Creates a sandbox from the recipe's image, sends the repository (committed
state only), runs the recipe's setup commands in the checkout, installs the
tools (opencode), snapshots the sandbox and records the environment. Then
the build sandbox is deleted.

'farstar opencode' and 'farstar create --environment NAME' start from the snapshot,
which takes seconds instead of a fresh install.

A snapshot can only be restored on the connection, and so the provider, it
was built on. Build again when the recipe changes: 'farstar env list' and
'farstar opencode' say when an environment is stale.

Secrets named in the recipe reach the build as placeholders only, as in
every sandbox, so the snapshot cannot contain a secret value. Do not put
secret values in the recipe's [env] table: it is stored in the snapshot.`,
			example: "farstar env build\nfarstar env build --name app-gpu --connection daytona",
			run:     runEnvBuild,
		},
		{
			name:    "env list",
			short:   "List environments (alias: env ls)",
			example: "farstar env list --json",
			run:     runEnvList,
		},
		{
			name:    "env show",
			args:    "NAME",
			short:   "Show an environment and its recipe",
			example: "farstar env show app",
			run:     runEnvShow,
		},
		{
			name:    "env remove",
			args:    "NAME...",
			short:   "Delete environments and their snapshots (alias: env rm)",
			example: "farstar env rm app",
			run:     runEnvRemove,
		},
	}
}

// localRecipeHash returns the hash of the recipe in the current repository
// when it is the repository of repo identity; "" otherwise.
func localRecipeHash(ctx context.Context) (identity, hash string) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", ""
	}
	r, err := openLocalRepo(ctx, cwd)
	if err != nil {
		return "", ""
	}
	raw, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(recipePath)))
	if err != nil {
		return repoIdentity(ctx, r), ""
	}
	return repoIdentity(ctx, r), recipeHash(raw)
}

// staleness describes whether an environment matches the local recipe.
func staleness(env *farstarv1.Environment, identity, hash string) string {
	switch {
	case identity == "" || env.GetRepo() != identity:
		return "-"
	case hash == "":
		return "no local recipe"
	case hash != env.GetRecipeHash():
		return "stale"
	}
	return "up to date"
}

func runEnvList(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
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
	resp, err := cl.envs.ListEnvironments(ctx, connect.NewRequest(&farstarv1.ListEnvironmentsRequest{}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	envs := resp.Msg.GetEnvironments()
	if len(envs) == 0 {
		fmt.Fprintln(a.stderr, "No environments. 'farstar env build' in a repository with "+recipePath+" builds one.")
		return nil
	}
	names := a.connNames(ctx)
	identity, hash := localRecipeHash(ctx)
	rows := make([][]string, 0, len(envs))
	for _, e := range envs {
		rows = append(rows, []string{
			e.GetName(), orDash(e.GetRepo()), connLabel(names, e.GetConnectionId()), e.GetProvider(),
			fmtTime(e.GetBuiltAt()), toolsLabel(e.GetTools()), staleness(e, identity, hash),
		})
	}
	a.table([]string{"NAME", "REPO", "CONNECTION", "PROVIDER", "BUILT", "TOOLS", "RECIPE"}, rows)
	return nil
}

func toolsLabel(m map[string]string) string {
	var parts []string
	for _, k := range sortedKeys(m) {
		parts = append(parts, k+" "+m[k])
	}
	return orDash(strings.Join(parts, ", "))
}

// connNames maps connection IDs to names, for display.
func (a *app) connNames(ctx context.Context) map[string]string {
	out := map[string]string{}
	api, err := a.api()
	if err != nil {
		return out
	}
	resp, err := api.connections.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	if err != nil {
		return out
	}
	for _, c := range resp.Msg.GetConnections() {
		out[c.GetId()] = c.GetName()
	}
	return out
}

func connLabel(names map[string]string, id string) string {
	if n, ok := names[id]; ok {
		return n
	}
	return id + " (gone)"
}

func runEnvShow(ctx context.Context, a *app, c *command, args []string) error {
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
	resp, err := cl.envs.GetEnvironment(ctx, connect.NewRequest(&farstarv1.GetEnvironmentRequest{Name: pos[0]}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	e := resp.Msg.GetEnvironment()
	identity, hash := localRecipeHash(ctx)
	names := a.connNames(ctx)
	w := a.stdout
	fmt.Fprintf(w, "Name:        %s\n", e.GetName())
	fmt.Fprintf(w, "Repository:  %s\n", orDash(e.GetRepo()))
	fmt.Fprintf(w, "Snapshot:    %s on connection %s (%s); it can only be restored there\n", e.GetSnapshotId(), connLabel(names, e.GetConnectionId()), e.GetProvider())
	fmt.Fprintf(w, "Image:       %s\n", orDash(e.GetImage()))
	fmt.Fprintf(w, "Directory:   %s\n", orDash(e.GetDirectory()))
	fmt.Fprintf(w, "Commit:      %s\n", orDash(e.GetBaseCommit()))
	fmt.Fprintf(w, "Tools:       %s\n", toolsLabel(e.GetTools()))
	if d := e.GetAutoStopAfter().AsDuration(); d > 0 {
		fmt.Fprintf(w, "Auto-stop:   %s\n", d)
	}
	if len(e.GetPorts()) > 0 {
		var ps []string
		for _, p := range e.GetPorts() {
			ps = append(ps, strconv.Itoa(int(p)))
		}
		fmt.Fprintf(w, "Ports:       %s\n", strings.Join(ps, ", "))
	}
	fmt.Fprintf(w, "Built:       %s in %s\n", fmtTime(e.GetBuiltAt()), e.GetBuildDuration().AsDuration().Round(time.Second))
	fmt.Fprintf(w, "Recipe:      %s (%s)\n", orDash(e.GetRecipePath()), staleness(e, identity, hash))
	if r := strings.TrimRight(e.GetRecipe(), "\n"); r != "" {
		fmt.Fprintln(w)
		for _, line := range strings.Split(r, "\n") {
			fmt.Fprintln(w, "  "+line)
		}
	}
	return nil
}

func runEnvRemove(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return usagef("usage is 'farstar env remove NAME...'")
	}
	cl, err := a.controlClients()
	if err != nil {
		return err
	}
	for _, name := range pos {
		if _, err := cl.envs.DeleteEnvironment(ctx, connect.NewRequest(&farstarv1.DeleteEnvironmentRequest{Name: name})); err != nil {
			return err
		}
		if !a.json {
			fmt.Fprintf(a.stdout, "Deleted environment %s and its snapshot.\n", name)
		}
	}
	if a.json {
		return a.printJSON(map[string][]string{"deleted": pos})
	}
	return nil
}

// buildTimings are the phases of an environment build.
type buildTimings struct {
	Create   time.Duration `json:"create"`
	Send     time.Duration `json:"send"`
	Setup    time.Duration `json:"setup"`
	Tools    time.Duration `json:"tools"`
	Snapshot time.Duration `json:"snapshot"`
	Total    time.Duration `json:"total"`
}

func (t buildTimings) String() string {
	r := func(d time.Duration) string { return d.Round(100 * time.Millisecond).String() }
	return fmt.Sprintf("create %s, send %s, setup %s, tools %s, snapshot %s; total %s",
		r(t.Create), r(t.Send), r(t.Setup), r(t.Tools), r(t.Snapshot), r(t.Total))
}

// cleanupBuildScript removes what the build left that sessions do not need:
// opencode's downloaded release archive. $1 home.
const cleanupBuildScript = `
rm -f "$1"/.farstar/opencode/*.tar.gz 2>/dev/null
sync 2>/dev/null
exit 0
`

func runEnvBuild(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	name := fs.String("name", "", "Environment `name` (default: the recipe's name, else the repository's directory name)")
	var connections stringList
	fs.Var(&connections, "connection", "Connection `name` to build on, in order (repeatable; default: all, by priority)")
	keep := fs.Bool("keep", false, "Keep the build sandbox instead of deleting it")
	upload := fs.Bool("upload-opencode", false, "Download opencode on this machine and upload it, for sandboxes that cannot reach github.com")
	dir := fs.String("dir", "", "Checkout `directory` in the sandbox (default: the local repository's path, which opencode needs)")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	if *dir != "" && !path.IsAbs(*dir) {
		return usagef("--dir must be an absolute path in the sandbox")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	repo, err := openLocalRepo(ctx, cwd)
	if err != nil {
		return err
	}
	rec, err := loadRecipe(repo.root)
	if errors.Is(err, os.ErrNotExist) {
		return &cliError{
			code: "not_found",
			msg:  "there is no " + recipePath + " in " + repo.root,
			hint: "create it, for example:\n  image = \"" + opencodeDefaultImage + "\"\n  setup = [\"npm ci\"]\nsee docs/environments.md",
			exit: exitError,
		}
	}
	if err != nil {
		return usagef("%v", err)
	}
	envName := *name
	if envName == "" {
		envName = rec.Name
	}
	if envName == "" {
		envName = strings.Trim(nameUnsafe.ReplaceAllString(filepath.Base(repo.root), "-"), "-._")
	}
	if !validSessionName(envName) {
		return usagef("environment name %q must be 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'", envName)
	}
	if out, _ := repo.git(ctx, nil, "status", "--porcelain", "--", recipePath); out != "" {
		fmt.Fprintf(a.stderr, "farstar: note: %s has uncommitted changes; the build uses the file as it is on disk.\n", recipePath)
	}
	cl, err := a.controlClients()
	if err != nil {
		return err
	}
	identity := repoIdentity(ctx, repo)
	image := rec.Image
	if image == "" {
		image = opencodeDefaultImage
	}
	say := func(format string, args ...any) {
		if !a.json {
			fmt.Fprintf(a.stderr, format+"\n", args...)
		}
	}

	var t buildTimings
	begin := time.Now()
	req := &farstarv1.CreateSandboxRequest{
		Image: image, Connections: connections, Secrets: rec.Secrets, AllowedHosts: rec.AllowHosts,
		Labels:   map[string]string{"farstar.app": "env-build", "farstar.environment": envName},
		Lifetime: durationpb.New(3 * time.Hour),
	}
	if rec.CPU > 0 || rec.MemoryMB > 0 || rec.DiskGB > 0 {
		req.Resources = &farstarv1.Resources{Cpu: rec.CPU, MemoryMb: int32(rec.MemoryMB), DiskGb: int32(rec.DiskGB)}
	}
	say("Building environment %s for %s: creating a sandbox from %s...", envName, identity, image)
	resp, err := cl.api.sandboxes.CreateSandbox(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	sb := resp.Msg.GetSandbox()
	id := sb.GetId()
	if tok := resp.Msg.GetToken(); tok != "" {
		expires := time.Now().Add(tokenTTL)
		if exp := resp.Msg.GetTokenExpiresAt(); exp != nil {
			expires = exp.AsTime()
		}
		a.rememberToken(id, sandboxToken{token: tok, scopes: []string{scopeExec, scopeFiles, scopePorts}, expires: expires})
	}
	t.Create = time.Since(begin)
	deleteBuild := func() {
		if *keep {
			say("Build sandbox %s was kept (--keep).", id)
			return
		}
		if _, err := cl.api.sandboxes.DeleteSandbox(context.WithoutCancel(ctx), connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: id})); err != nil {
			fmt.Fprintf(a.stderr, "farstar: warning: could not delete build sandbox %s: %s (run 'farstar delete %s')\n", id, classify(err).msg, id)
		}
	}
	if sb.GetState() == farstarv1.SandboxState_SANDBOX_STATE_FAILED {
		deleteBuild()
		return failf("failed_precondition", "sandbox %s failed: %s", id, sb.GetError())
	}

	s := &opencodeSession{a: a, repo: repo, dir: *dir}
	s.opts.clean, s.opts.upload = true, *upload
	if s.dir == "" {
		s.dir = filepath.ToSlash(repo.root)
	}
	env, err := s.buildEnvironment(ctx, cl, id, rec, envName, identity, image, &t, begin)
	deleteBuild()
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(&farstarv1.GetEnvironmentResponse{Environment: env})
	}
	fmt.Fprintf(a.stdout, "Built environment %s in %s (%s).\n", env.GetName(), t.Total.Round(100*time.Millisecond), t)
	fmt.Fprintf(a.stdout, "Snapshot %s on connection %s (%s): sessions start from it there only.\n", env.GetSnapshotId(), connLabel(a.connNames(ctx), env.GetConnectionId()), env.GetProvider())
	fmt.Fprintln(a.stdout, "  Use it: farstar opencode   (or farstar create --environment "+env.GetName()+")")
	return nil
}

// buildEnvironment runs the build steps in the sandbox s connects to and
// records the environment.
func (s *opencodeSession) buildEnvironment(ctx context.Context, cl *controlClients, id string, rec *recipe, name, identity, image string, t *buildTimings, begin time.Time) (*farstarv1.Environment, error) {
	a := s.a
	say := func(format string, args ...any) {
		if !a.json {
			fmt.Fprintf(a.stderr, format+"\n", args...)
		}
	}
	if err := s.connect(ctx, id); err != nil {
		return nil, err
	}
	var err error
	if s.facts, err = s.sess.probeSandbox(ctx); err != nil {
		return nil, err
	}
	s.state = path.Join(s.facts.home, ".farstar", "opencode")
	step := time.Now()
	if err := s.sess.ensureTools(ctx); err != nil {
		return nil, err
	}
	if err := s.sendRepo(ctx); err != nil {
		return nil, err
	}
	t.Send = time.Since(step)

	step = time.Now()
	for i, cmd := range rec.Setup {
		say("[%d/%d] %s", i+1, len(rec.Setup), cmd)
		var out io.Writer = a.stderr
		if a.json {
			out = io.Discard
		}
		code, err := s.sess.execStream(ctx, agentapi.ExecRequest{
			Cmd: []string{"sh", "-c", cmd}, Cwd: s.dir, Env: rec.Env, TimeoutSeconds: 3600,
		}, out, out)
		if err != nil {
			return nil, fmt.Errorf("setup command %d (%s): %w", i+1, cmd, err)
		}
		if code != 0 {
			return nil, &cliError{code: "failed_precondition", msg: fmt.Sprintf("setup command %d (%s) exited with code %d", i+1, cmd, code), hint: "fix the recipe, or pass --keep to inspect the build sandbox", exit: exitError}
		}
	}
	t.Setup = time.Since(step)

	step = time.Now()
	tools := map[string]string{}
	if v, ok := rec.Tools["opencode"]; ok || len(rec.Tools) == 0 {
		if v == "" {
			v = opencodeVersion
		}
		bin, _, err := s.sess.ensureOpencode(ctx, s.facts, s.opts.upload, say)
		if err != nil {
			return nil, err
		}
		say("opencode %s is at %s.", v, bin)
		tools["opencode"] = v
	}
	if _, err := s.sess.sandboxScript(ctx, cleanupBuildScript, nil, s.facts.home); err != nil {
		return nil, err
	}
	t.Tools = time.Since(step)

	step = time.Now()
	say("Snapshotting the sandbox...")
	snap, err := cl.api.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: id, Name: "env-" + name}))
	if err != nil {
		return nil, err
	}
	t.Snapshot = time.Since(step)
	t.Total = time.Since(begin)
	var ports []int32
	for _, p := range rec.Ports {
		ports = append(ports, int32(p))
	}
	put := &farstarv1.PutEnvironmentRequest{
		Name: name, Repo: identity, SnapshotId: snap.Msg.GetSnapshot().GetId(), Recipe: rec.raw, RecipePath: recipePath,
		RecipeHash: rec.hash, Image: image, BaseCommit: s.repo.head, Tools: tools, Ports: ports, Directory: s.dir,
		BuildDuration: durationpb.New(t.Total),
	}
	if rec.AutoStop > 0 {
		put.AutoStopAfter = durationpb.New(rec.AutoStop)
	}
	resp, err := cl.envs.PutEnvironment(ctx, connect.NewRequest(put))
	if err != nil {
		// Do not leave a snapshot behind that no environment records.
		_, _ = cl.api.sandboxes.DeleteSnapshot(context.WithoutCancel(ctx), connect.NewRequest(&farstarv1.DeleteSnapshotRequest{Id: put.SnapshotId}))
		return nil, err
	}
	return resp.Msg.GetEnvironment(), nil
}

// ---------------------------------------------------------------------------
// Starting from an environment
// ---------------------------------------------------------------------------

// chooseEnvironment picks the environment a new session starts from: the one
// named by --environment, else the repository's (the recipe's name first, then the
// most recently built). One built on a connection this run may not use, or
// whose connection is gone, is skipped with a one-line notice.
func (s *opencodeSession) chooseEnvironment(ctx context.Context, cl *controlClients, identity string) (*farstarv1.Environment, error) {
	o := s.opts
	rec, recErr := loadRecipe(s.repo.root)
	if recErr != nil && !errors.Is(recErr, os.ErrNotExist) {
		s.warn("%v", recErr)
	}
	var env *farstarv1.Environment
	if o.envName != "" {
		resp, err := cl.envs.GetEnvironment(ctx, connect.NewRequest(&farstarv1.GetEnvironmentRequest{Name: o.envName}))
		if err != nil {
			return nil, err
		}
		env = resp.Msg.GetEnvironment()
	} else {
		resp, err := cl.envs.ListEnvironments(ctx, connect.NewRequest(&farstarv1.ListEnvironmentsRequest{Repo: identity}))
		if err != nil {
			if connect.CodeOf(err) == connect.CodeUnimplemented {
				return nil, nil
			}
			return nil, err
		}
		for _, e := range resp.Msg.GetEnvironments() {
			if rec != nil && rec.Name != "" && e.GetName() == rec.Name {
				env = e
				break
			}
			if env == nil || e.GetBuiltAt().AsTime().After(env.GetBuiltAt().AsTime()) {
				env = e
			}
		}
		if env == nil {
			return nil, nil
		}
	}
	names := s.a.connNames(ctx)
	connName, exists := names[env.GetConnectionId()]
	switch {
	case !exists:
		s.notice("environment %s was built on a connection that no longer exists; starting without it", env.GetName())
		return nil, nil
	case len(o.connections) > 0 && !slices.Contains(o.connections, connName) && !slices.Contains(o.connections, env.GetConnectionId()):
		s.notice("environment %s was built on connection %s (%s) and snapshots only restore there; starting without it", env.GetName(), connName, env.GetProvider())
		return nil, nil
	}
	if rec != nil && rec.hash != env.GetRecipeHash() {
		s.notice("environment %s is stale: %s changed since it was built; 'farstar env build' updates it", env.GetName(), recipePath)
	}
	return env, nil
}

// notice prints a one-line note to stderr in every output mode.
func (s *opencodeSession) notice(format string, args ...any) {
	fmt.Fprintf(s.a.stderr, "farstar: note: "+format+"\n", args...)
}

// relocateScript moves the environment's checkout to the session's path
// when they differ. $1 from, $2 to.
const relocateScript = `
[ -e "$2/.git" ] && exit 0
[ -d "$1/.git" ] || exit 1
parent=$(dirname "$2")
mkdir -p "$parent" 2>/dev/null || { sudo -n mkdir -p "$parent" && sudo -n chown "$(id -u):$(id -g)" "$parent"; } || exit 1
if [ -d "$2" ] && [ -z "$(ls -A "$2" 2>/dev/null)" ]; then rmdir "$2" 2>/dev/null || true; fi
[ -e "$2" ] && exit 1
mv "$1" "$2" 2>/dev/null || sudo -n mv "$1" "$2"
`

// updateScript brings an environment's checkout to the uploaded state,
// keeping ignored files (installed dependencies, build caches). $1
// directory, $2 bundle or "-" when nothing new needs sending, $3 branch, $4
// temporary ref namespace, $5 "wip" when the upload carries uncommitted
// changes, $6 and $7 the committer identity, $8 the base commit.
const updateScript = `
set -eu
cd "$1"
git update-ref -d ` + sandboxRefWIP + ` 2>/dev/null || true
if [ "$2" != - ]; then
  git fetch -q --no-tags "$2" "+$4*:refs/farstar/*"
  rm -f "$2"
else
  git update-ref ` + sandboxRefBase + ` "$8"
fi
git config user.name "$6"
git config user.email "$7"
git checkout -q -f -B "$3" ` + sandboxRefBase + `
git clean -q -fd
if [ "$5" = wip ]; then
  git read-tree -u -m HEAD ` + sandboxRefWIP + `
  git reset -q
fi
`

// updateFromEnvironment updates the checkout the environment's snapshot
// holds to the local state, sending only what the snapshot lacks. It returns
// false when the checkout cannot be used, so the caller sends as usual.
func (s *opencodeSession) updateFromEnvironment(ctx context.Context) (bool, error) {
	sess, repo, env := s.sess, s.repo, s.env
	started := time.Now()
	if d := env.GetDirectory(); d != "" && d != s.dir {
		if _, err := sess.sandboxScript(ctx, relocateScript, nil, d, s.dir); err != nil {
			s.notice("the environment's checkout at %s could not be moved to %s; sending the repository as usual", d, s.dir)
			return false, nil
		}
	}
	out, err := sess.sandboxScript(ctx, prepareDirScript, nil, s.dir)
	if err != nil {
		return false, err
	}
	if keyValueLines(out)["state"] != "repo" {
		s.notice("the environment has no checkout at %s; sending the repository as usual", s.dir)
		return false, nil
	}
	snap, release, err := repo.snapshot(ctx, s.opts.clean)
	if err != nil {
		return false, err
	}
	defer release()
	since := ""
	if base := env.GetBaseCommit(); base != "" && repo.hasCommit(ctx, base) {
		since = base
	}
	bundle := "-"
	var sent int64
	if since == "" || since != snap.base || snap.wip != "" {
		client, err := sess.client(ctx)
		if err != nil {
			return false, err
		}
		bundle = path.Join(s.state, "in.bundle")
		pr, pw := io.Pipe()
		bundled := make(chan error, 1)
		go func() {
			err := repo.writeBundleSince(ctx, snap, pw, since)
			pw.CloseWithError(err)
			bundled <- err
		}()
		cr := &countingReader{r: pr}
		err = client.WriteFile(ctx, bundle, cr, 0o600)
		pr.CloseWithError(err)
		if bundleErr := <-bundled; bundleErr != nil {
			return false, bundleErr
		}
		if err != nil {
			return false, fmt.Errorf("uploading the repository: %w", err)
		}
		sent = cr.n
	}
	wip := ""
	if snap.wip != "" {
		wip = "wip"
	}
	if _, err := sess.sandboxScript(ctx, updateScript, nil, s.dir, bundle, repo.branchLabel(), snap.refPrefix, wip, repo.name, repo.email, snap.base); err != nil {
		return false, fmt.Errorf("updating the environment's checkout: %w", err)
	}
	s.synced = true
	s.say("Updated the environment's checkout at %s to %s %s (%d changed file(s), %s sent) in %s.",
		s.dir, repo.branchLabel(), repo.head[:12], len(snap.changes), byteSize(sent), time.Since(started).Round(100*time.Millisecond))
	return true, nil
}

// applyEnvironment makes a create request start from an environment's
// snapshot. When the request names connections the snapshot cannot be
// restored on, it starts from the environment's image instead, with a
// one-line notice.
func (a *app) applyEnvironment(ctx context.Context, req *farstarv1.CreateSandboxRequest, name string) error {
	if req.GetSnapshotId() != "" || req.GetPool() != "" {
		return usagef("--environment cannot be combined with --snapshot or --pool")
	}
	cl, err := a.controlClients()
	if err != nil {
		return err
	}
	resp, err := cl.envs.GetEnvironment(ctx, connect.NewRequest(&farstarv1.GetEnvironmentRequest{Name: name}))
	if err != nil {
		return err
	}
	env := resp.Msg.GetEnvironment()
	names := a.connNames(ctx)
	connName, exists := names[env.GetConnectionId()]
	if !exists || (len(req.GetConnections()) > 0 && !slices.Contains(req.GetConnections(), connName) && !slices.Contains(req.GetConnections(), env.GetConnectionId())) {
		if req.GetImage() == "" {
			req.Image = env.GetImage()
		}
		fmt.Fprintf(a.stderr, "farstar: note: environment %s was built on connection %s (%s) and its snapshot only restores there; starting from %s instead\n",
			env.GetName(), connLabel(names, env.GetConnectionId()), env.GetProvider(), req.GetImage())
		return nil
	}
	req.Image, req.SnapshotId, req.Connections = "", env.GetSnapshotId(), nil
	return nil
}
