package cli

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/agentapi"
)

// runUntil runs a command until it prints want on stdout, like
// startOpencode does for "farstar opencode".
func (f *opencodeFixture) runUntil(t *testing.T, want string, args ...string) (stdout, stderr *lineWriter, cancel context.CancelFunc, exit chan int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stdout, stderr = &lineWriter{}, &lineWriter{}
	exit = make(chan int, 1)
	go func() { exit <- Run(ctx, args, strings.NewReader(""), stdout, stderr) }()
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(stdout.String(), want) {
		select {
		case code := <-exit:
			t.Fatalf("farstar %v exited early with %d\nstdout: %s\nstderr: %s", args, code, stdout.String(), stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("farstar %v did not print %q\nstdout: %s\nstderr: %s", args, want, stdout.String(), stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	return stdout, stderr, cancel, exit
}

// decodeProto reads an API message printed by --json.
func decodeProto[T proto.Message](t *testing.T, raw string) T {
	t.Helper()
	var zero T
	msg := zero.ProtoReflect().New().Interface()
	if err := protojson.Unmarshal([]byte(raw), msg); err != nil {
		t.Fatalf("output is not a %T: %v\n%s", zero, err, raw)
	}
	out, ok := msg.(T)
	if !ok {
		t.Fatalf("decoded %T", msg)
	}
	return out
}

// password reads the server password from a --no-attach block.
func passwordFrom(t *testing.T, out string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "Password:   "); ok {
			return strings.TrimSpace(v)
		}
	}
	t.Fatalf("no password in:\n%s", out)
	return ""
}

// A detached session: quitting leaves it running and listed; attach comes
// back to the same server; pull brings work back without ending it; end
// pulls and deletes.
func TestDetachedSession(t *testing.T) {
	f := newOpencodeFixture(t)
	before := f.localState(t)

	out, errOut, cancel, exit := f.startOpencode(t, "Forwarding until interrupted", "--name", "fix-login", "--no-attach", "--dir", f.sandbox, "--port", f.port, "--auto-stop", "10m")
	pw := passwordFrom(t, out.String())
	// While the command forwards, the client holds the sandbox awake.
	tok, _ := f.cp.sign(nil, time.Minute)
	ac := &agentapi.Client{RelayURL: f.cp.relayURL, Sandbox: testSandbox, Token: tok}
	if act, err := ac.Activity(context.Background()); err != nil || !slices.ContainsFunc(act.Reasons, func(r string) bool { return strings.HasPrefix(r, "hold:attached-") }) {
		t.Errorf("activity while forwarding = %+v, %v; want a hold:attached-* reason", act, err)
	}
	if !strings.Contains(out.String(), "Session:    fix-login") || !strings.Contains(out.String(), "farstar pull fix-login") {
		t.Errorf("ready block:\n%s", out.String())
	}
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut.String())
	}
	if act, err := ac.Activity(context.Background()); err != nil || act.Busy {
		t.Errorf("activity after detaching = %+v, %v; the hold must be released", act, err)
	}
	for _, want := range []string{"Session fix-login keeps running in sandbox " + testSandbox, "farstar attach fix-login", "farstar end fix-login", "stops by itself after 10m0s"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("detach message lacks %q:\n%s", want, errOut.String())
		}
	}
	f.cp.mu.Lock()
	created, deleted := len(f.cp.created), len(f.cp.deleted)
	f.cp.mu.Unlock()
	if created != 1 || deleted != 0 {
		t.Fatalf("created %d, deleted %d: the session must keep its sandbox", created, deleted)
	}
	// The server is still up, supervised by the agent, with nobody attached.
	if status, _ := probeDirect(f.port, pw); status != http.StatusOK {
		t.Fatalf("the server did not survive the detach: %d", status)
	}

	// Listed, with the source and the tool.
	list := decodeProto[*farstarv1.ListSessionsResponse](t, f.ok("", "sessions", "--json"))
	if len(list.Sessions) != 1 {
		t.Fatalf("sessions = %+v", list.Sessions)
	}
	ses := list.Sessions[0]
	if ses.GetName() != "fix-login" || ses.GetTool() != toolOpencode || ses.GetSource().GetRepoPath() != f.repo ||
		ses.GetSource().GetBaseCommit() != f.head || ses.GetDirectory() != f.sandbox || ses.GetToolConfig()[toolKeyPort] != f.port ||
		ses.GetAutoStopAfter().AsDuration() != 10*time.Minute || !strings.HasPrefix(ses.GetSource().GetRepo(), "root:") {
		t.Errorf("session = %+v", ses)
	}
	table := f.ok("", "sessions")
	for _, want := range []string{"NAME", "fix-login", "running", "opencode", testSandbox, "10m0s"} {
		if !strings.Contains(table, want) {
			t.Errorf("table lacks %q:\n%s", want, table)
		}
	}

	// A stopped sandbox is started by attach, and the same server (same
	// password) answers again; no second server is started.
	f.cp.mu.Lock()
	f.cp.state = farstarv1.SandboxState_SANDBOX_STATE_STOPPED
	f.cp.mu.Unlock()
	out2, err2, cancel2, exit2 := f.runUntil(t, "Forwarding until interrupted", "attach", "fix-login", "--no-attach")
	if got := passwordFrom(t, out2.String()); got != pw {
		t.Errorf("attach: password %q, want the session's %q", got, pw)
	}
	if !strings.Contains(err2.String(), "Starting the stopped sandbox") || !strings.Contains(err2.String(), "is running again") {
		t.Errorf("attach did not start the stopped sandbox:\n%s", err2.String())
	}
	cancel2()
	waitExit(t, exit2)
	if calls := readFakeCalls(t, f.log); len(calls) != 1 || calls[0].Mode != "serve" {
		t.Errorf("serve calls = %+v; attach must reuse the running server", calls)
	}

	// Running opencode with the name of an existing session resumes it.
	out3, err3, cancel3, exit3 := f.startOpencode(t, "Forwarding until interrupted", "--name", "fix-login", "--no-attach")
	if !strings.Contains(err3.String(), "Resuming session fix-login") || passwordFrom(t, out3.String()) != pw {
		t.Errorf("--name of an existing session:\n%s\n%s", out3.String(), err3.String())
	}
	cancel3()
	waitExit(t, exit3)
	if n := len(decodeProto[*farstarv1.ListSessionsResponse](t, f.ok("", "sessions", "--json")).Sessions); n != 1 {
		t.Errorf("%d sessions after resuming by name", n)
	}

	// Work done while nobody is attached comes back with pull, which leaves
	// the session running.
	writeFile(t, filepath.Join(f.sandbox, "agent.txt"), "agent\n")
	pulled := decode[opencodeExit](t, f.ok("", "pull", "fix-login", "--json"))
	if pulled.Branch != "farstar/fix-login" || pulled.Commits != 1 || !pulled.CommittedUncommitted || pulled.Deleted {
		t.Errorf("pull = %+v", pulled)
	}
	if got := mustGit(t, f.repo, "show", "farstar/fix-login:agent.txt"); got != "agent" {
		t.Errorf("pulled agent.txt = %q", got)
	}
	// More work, pulled again: the branch fast-forwards.
	writeFile(t, filepath.Join(f.sandbox, "more.txt"), "more\n")
	if out := f.ok("", "pull", "fix-login"); !strings.Contains(out, "farstar/fix-login (2 new commit(s)") || !strings.Contains(out, "keeps running") {
		t.Errorf("second pull:\n%s", out)
	}
	if got := mustGit(t, f.repo, "show", "farstar/fix-login:more.txt"); got != "more" {
		t.Errorf("second pull: more.txt = %q", got)
	}
	f.cp.mu.Lock()
	deleted = len(f.cp.deleted)
	f.cp.mu.Unlock()
	if deleted != 0 {
		t.Error("pull deleted the sandbox")
	}

	// end pulls and then deletes.
	writeFile(t, filepath.Join(f.sandbox, "last.txt"), "last\n")
	out4 := f.ok("", "end", "fix-login")
	if !strings.Contains(out4, "Ended session fix-login and deleted sandbox "+testSandbox) || !strings.Contains(out4, "3 new commit(s)") {
		t.Errorf("end:\n%s", out4)
	}
	if got := mustGit(t, f.repo, "show", "farstar/fix-login:last.txt"); got != "last" {
		t.Errorf("end did not pull: last.txt = %q", got)
	}
	f.cp.mu.Lock()
	if !slices.Equal(f.cp.deleted, []string{testSandbox}) {
		t.Errorf("deleted = %v", f.cp.deleted)
	}
	f.cp.mu.Unlock()
	if n := len(decodeProto[*farstarv1.ListSessionsResponse](t, f.ok("", "sessions", "--json")).Sessions); n != 0 {
		t.Errorf("%d sessions listed after end", n)
	}
	if after := f.localState(t); after != before {
		t.Error("the local repository changed")
	}
	code, _, stderr := f.run("", "attach", "fix-login")
	if code != 1 || !strings.Contains(stderr, `there is no session "fix-login"`) {
		t.Errorf("attach after end: %d %s", code, stderr)
	}
}

func TestSessionNamesAndCosts(t *testing.T) {
	f := newOpencodeFixture(t)
	// Two sessions of one repository, one sandbox each (here both are the
	// harness's sandbox).
	for _, args := range [][]string{
		{"--no-attach", "--dir", f.sandbox, "--port", f.port},
		{"--no-attach", "--dir", f.sandbox, "--port", f.port},
	} {
		_, _, cancel, exit := f.startOpencode(t, "Forwarding until interrupted", args...)
		cancel()
		waitExit(t, exit)
	}
	list := decodeProto[*farstarv1.ListSessionsResponse](t, f.ok("", "sessions", "--json"))
	var names []string
	for _, s := range list.Sessions {
		names = append(names, s.GetName())
	}
	if !slices.Equal(names, []string{"project-main", "project-main-2"}) {
		t.Errorf("default names = %v", names)
	}

	// A provider that cannot stop: listed as costing money, and said so on
	// detach.
	f.cp.work.mu.Lock()
	f.cp.work.canStop = false
	f.cp.work.mu.Unlock()
	if out := f.ok("", "sessions"); !strings.Contains(out, "costs money while idle") || !strings.Contains(out, "cannot stop") {
		t.Errorf("sessions on a provider without stop:\n%s", out)
	}
	_, errOut, cancel, exit := f.startOpencode(t, "Forwarding until interrupted", "--name", "third", "--no-attach", "--dir", f.sandbox, "--port", f.port)
	cancel()
	waitExit(t, exit)
	if !strings.Contains(errOut.String(), "cannot stop sandboxes: it keeps running, and costing money") {
		t.Errorf("detach on a provider without stop:\n%s", errOut.String())
	}

	// --discard ends without pulling.
	if out := f.ok("", "end", "third", "--discard"); !strings.Contains(out, "Ended session third") || strings.Contains(out, "branch") {
		t.Errorf("end --discard:\n%s", out)
	}
	code, _, stderr := f.run("", "opencode", "--name", "bad name")
	if code != exitUsage || !strings.Contains(stderr, "--name must be") {
		t.Errorf("bad name: %d %s", code, stderr)
	}
}

const testRecipe = `# The repository's environment.
name = "project"
image = "buildpack-deps:stable-scm"
setup = [
  "mkdir -p build && echo deps > build/deps.txt",
  'echo "$GREETING" > build/greeting.txt',
  'printf %s "$NPM_TOKEN" > build/token.txt',
]
secrets = ["npm"]
allow_hosts = ["registry.npmjs.org"]
ports = [4096, 5173]
auto_stop = "45m"

[env]
GREETING = "hello from the recipe"

[tools]
opencode = "2.4.1"
`

func TestEnvironmentBuildAndStart(t *testing.T) {
	f := newOpencodeFixture(t)
	// The sandbox holds only the secret's placeholder, as every Farstar
	// sandbox does; the real value never leaves the control plane.
	const placeholder = "farstar-placeholder-npm-0001"
	const realValue = "npm_real_secret_value_0123456789"
	t.Setenv("NPM_TOKEN", placeholder)
	f.ok("", "secrets", "put", "npm", "--host", "registry.npmjs.org", "--env", "NPM_TOKEN", "--value", realValue)

	writeFile(t, filepath.Join(f.repo, ".farstar", "environment.toml"), testRecipe)
	mustGit(t, f.repo, "add", ".farstar/environment.toml")
	mustGit(t, f.repo, "commit", "-q", "-m", "add recipe")
	head := mustGit(t, f.repo, "rev-parse", "HEAD")

	out := f.ok("", "env", "build", "--dir", f.sandbox)
	if !strings.Contains(out, "Built environment project in") || !strings.Contains(out, "sessions start from it there only") {
		t.Errorf("env build:\n%s", out)
	}
	f.cp.mu.Lock()
	build := f.cp.created[len(f.cp.created)-1]
	snaps := len(f.cp.snapshots)
	deleted := slices.Clone(f.cp.deleted)
	f.cp.mu.Unlock()
	if build.GetImage() != "buildpack-deps:stable-scm" || !slices.Equal(build.GetSecrets(), []string{"npm"}) || !slices.Equal(build.GetAllowedHosts(), []string{"registry.npmjs.org"}) {
		t.Errorf("build sandbox request = %v", build)
	}
	if snaps != 1 || !slices.Equal(deleted, []string{testSandbox}) {
		t.Errorf("snapshots %d, deleted %v: the build must snapshot and then delete its sandbox", snaps, deleted)
	}
	// The setup ran in the checkout, with the recipe's environment;
	// committed state only was sent.
	if got := readFile(t, filepath.Join(f.sandbox, "build", "greeting.txt")); got != "hello from the recipe\n" {
		t.Errorf("greeting = %q", got)
	}
	if exists(filepath.Join(f.sandbox, "src", "new.go")) || readFile(t, filepath.Join(f.sandbox, "README.md")) != "first\nsecond\n" {
		t.Error("the build sent uncommitted changes")
	}
	f.cp.work.mu.Lock()
	put := f.cp.work.puts[0]
	f.cp.work.mu.Unlock()
	if put.GetName() != "project" || put.GetRecipeHash() != recipeHash([]byte(testRecipe)) || put.GetBaseCommit() != head ||
		put.GetTools()["opencode"] != opencodeVersion || put.GetDirectory() != f.sandbox || put.GetAutoStopAfter().AsDuration() != 45*time.Minute ||
		!slices.Equal(put.GetPorts(), []int32{4096, 5173}) || put.GetBuildDuration().AsDuration() <= 0 {
		t.Errorf("recorded environment = %v", put)
	}

	// No real secret value in anything snapshotted or recorded: the
	// sandbox's files and the environment record.
	if got := readFile(t, filepath.Join(f.sandbox, "build", "token.txt")); got != placeholder {
		t.Errorf("the build saw %q for the secret, want its placeholder", got)
	}
	_ = filepath.Walk(f.sandbox, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			if raw, _ := os.ReadFile(p); strings.Contains(string(raw), realValue) {
				t.Errorf("%s holds the real secret value", p)
			}
		}
		return nil
	})
	if strings.Contains(put.String(), realValue) {
		t.Error("the environment record holds the real secret value")
	}

	// env list and show.
	if out := f.ok("", "env", "list"); !strings.Contains(out, "project") || !strings.Contains(out, "up to date") || !strings.Contains(out, "opencode "+opencodeVersion) {
		t.Errorf("env list:\n%s", out)
	}
	if out := f.ok("", "env", "show", "project"); !strings.Contains(out, "can only be restored there") || !strings.Contains(out, `setup = [`) {
		t.Errorf("env show:\n%s", out)
	}

	// A session starts from the snapshot and only the local changes are
	// sent on top; the installed dependencies (ignored files) survive.
	f.cp.mu.Lock()
	f.cp.connections["main"] = nil
	f.cp.mu.Unlock()
	writeFile(t, filepath.Join(f.repo, "local-change.txt"), "not committed\n")
	_, errOut, cancel, exit := f.startOpencode(t, "Forwarding until interrupted", "--name", "from-env", "--no-attach", "--dir", f.sandbox, "--port", f.port)
	cancel()
	waitExit(t, exit)
	f.cp.mu.Lock()
	start := f.cp.created[len(f.cp.created)-1]
	f.cp.mu.Unlock()
	if start.GetSnapshotId() != put.GetSnapshotId() || start.GetImage() != "" {
		t.Errorf("session sandbox request = %v, want the environment's snapshot", start)
	}
	if !strings.Contains(errOut.String(), "Updated the environment's checkout") || !strings.Contains(errOut.String(), "from environment project") {
		t.Errorf("start from environment:\n%s", errOut.String())
	}
	if got := readFile(t, filepath.Join(f.sandbox, "local-change.txt")); got != "not committed\n" {
		t.Errorf("local change in the sandbox = %q", got)
	}
	if !exists(filepath.Join(f.sandbox, "build", "deps.txt")) {
		t.Error("the environment's installed dependencies were removed by the update")
	}
	ses := decodeProto[*farstarv1.GetSessionResponse](t, mustSessionJSON(t, "from-env"))
	if ses.Session.GetEnvironment() != "project" || ses.Session.GetAutoStopAfter().AsDuration() != 45*time.Minute {
		t.Errorf("session from an environment = %+v", ses.Session)
	}

	// A changed recipe: the environment is stale, and said so.
	writeFile(t, filepath.Join(f.repo, ".farstar", "environment.toml"), testRecipe+"# changed\n")
	if out := f.ok("", "env", "list"); !strings.Contains(out, "stale") {
		t.Errorf("env list after a recipe change:\n%s", out)
	}
	_, errOut, cancel, exit = f.startOpencode(t, "Forwarding until interrupted", "--name", "stale", "--no-attach", "--dir", f.sandbox, "--port", f.port)
	cancel()
	waitExit(t, exit)
	if !strings.Contains(errOut.String(), "environment project is stale") {
		t.Errorf("no stale notice:\n%s", errOut.String())
	}

	// Another connection: the snapshot cannot be restored there, so the
	// session starts normally with a one-line notice.
	_, errOut, cancel, exit = f.startOpencode(t, "Forwarding until interrupted", "--name", "elsewhere", "--connection", "other", "--no-attach", "--dir", f.sandbox, "--port", f.port)
	cancel()
	waitExit(t, exit)
	f.cp.mu.Lock()
	last := f.cp.created[len(f.cp.created)-1]
	f.cp.mu.Unlock()
	if last.GetSnapshotId() != "" || last.GetImage() != opencodeDefaultImage || !strings.Contains(errOut.String(), "snapshots only restore there") {
		t.Errorf("other connection: request %v\n%s", last, errOut.String())
	}

	// create --environment starts a plain sandbox from the snapshot.
	f.ok("", "create", "--environment", "project", "--env", "A=b")
	f.cp.mu.Lock()
	last = f.cp.created[len(f.cp.created)-1]
	f.cp.mu.Unlock()
	if last.GetSnapshotId() != put.GetSnapshotId() || last.GetEnv()["A"] != "b" {
		t.Errorf("create --environment: %v", last)
	}

	f.ok("", "env", "rm", "project")
	if out := f.ok("", "env", "list", "--json"); strings.Contains(out, `"project"`) {
		t.Errorf("env rm left it:\n%s", out)
	}
}

func mustSessionJSON(t *testing.T, name string) string {
	t.Helper()
	cl, err := (&app{http: http.DefaultClient, tokens: map[string][]sandboxToken{}}).controlClients()
	if err != nil {
		t.Fatal(err)
	}
	s, err := cl.findSession(context.Background(), name)
	if err != nil || s == nil {
		t.Fatalf("session %s: %v", name, err)
	}
	raw, err := protoJSON.Marshal(&farstarv1.GetSessionResponse{Session: s})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRecipeParser(t *testing.T) {
	r, err := parseRecipe(testRecipe + "\n[resources]\ncpu = 2\nmemory_mb = 4_096\n")
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "project" || r.Image != "buildpack-deps:stable-scm" || len(r.Setup) != 3 || r.Setup[1] != `echo "$GREETING" > build/greeting.txt` ||
		r.Env["GREETING"] != "hello from the recipe" || r.AutoStop != 45*time.Minute || r.CPU != 2 || r.MemoryMB != 4096 ||
		!slices.Equal(r.Ports, []int{4096, 5173}) || r.Tools["opencode"] != opencodeVersion {
		t.Errorf("recipe = %+v", r)
	}
	multi, err := parseRecipe("setup = [\"\"\"\nset -e\necho \\\"hi\\\"\n\"\"\"]\n")
	if err != nil || len(multi.Setup) != 1 || multi.Setup[0] != "set -e\necho \"hi\"\n" {
		t.Errorf("multi-line string: %+v %v", multi, err)
	}
	for _, bad := range []string{
		"imgae = \"x\"\n",        // typo
		"[tools]\nvim = \"9\"\n", // unknown tool
		"[tools]\nopencode = \"1.0.0\"\n",
		"ports = [0]\n",
		"auto_stop = \"soon\"\n",
		"setup = \"one\"\n",
		"name = \"a\"\nname = \"b\"\n",
		"a.b = 1\n",
		"[[x]]\n",
		"image = \"unterminated\n",
		"image = bare\n",
	} {
		if _, err := parseRecipe(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestRepoIdentity(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/acme/app.git":   "github.com/acme/app",
		"git@github.com:acme/app.git":       "github.com/acme/app",
		"ssh://git@GitHub.com:22/acme/app":  "github.com/acme/app",
		"https://user:pw@gitlab.com/a/b/c/": "gitlab.com/a/b/c",
		"/srv/git/app.git":                  "",
	} {
		if got := normalizeRemote(raw); got != want {
			t.Errorf("normalizeRemote(%q) = %q, want %q", raw, got, want)
		}
	}
}
