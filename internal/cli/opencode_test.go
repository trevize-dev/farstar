package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// A fake opencode
// ---------------------------------------------------------------------------

// Environment of the fake opencode. The agent runs in the test process, so
// what a test sets here reaches both "the sandbox" and "this machine".
const (
	envFakeBinary  = "FARSTAR_TEST_BINARY"
	envFakeLog     = "FARSTAR_TEST_OPENCODE_LOG"
	envFakeVersion = "FARSTAR_TEST_OPENCODE_VERSION"
	envFakeExit    = "FARSTAR_TEST_OPENCODE_EXIT"
	envFakeDelay   = "FARSTAR_TEST_OPENCODE_DELAY"
	envFakeWork    = "FARSTAR_TEST_OPENCODE_WORK"
)

// fakeCall is one invocation of the fake opencode, as it logged it.
type fakeCall struct {
	Mode     string   `json:"mode"` // "serve" or "attach"
	Args     []string `json:"args"`
	Cwd      string   `json:"cwd"`
	Password string   `json:"password"`
	Extra    string   `json:"extra"`  // $FARSTAR_TEST_EXTRA, set through --env
	Status   int      `json:"status"` // attach: what GET /api/info answered
	Stdin    string   `json:"stdin"`  // attach: what arrived on stdin
}

// TestHelperOpencode is not a test: it is the fake opencode, run by the
// script that writeFakeOpencode creates.
func TestHelperOpencode(t *testing.T) {
	if os.Getenv(envFakeBinary) == "" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	os.Exit(fakeOpencode(args))
}

func fakeOpencode(args []string) int {
	version := os.Getenv(envFakeVersion)
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("opencode v" + version)
		return 0
	}
	cwd, _ := os.Getwd()
	call := fakeCall{Args: args, Cwd: cwd, Password: os.Getenv("OPENCODE_PASSWORD"), Extra: os.Getenv("FARSTAR_TEST_EXTRA")}
	record := func() {
		f, err := os.OpenFile(os.Getenv(envFakeLog), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		_ = json.NewEncoder(f).Encode(call)
	}
	switch {
	case len(args) == 5 && args[0] == "serve" && args[1] == "--hostname" && args[3] == "--port":
		call.Mode = "serve"
		record()
		// A real server takes a moment before it listens.
		if ms, _ := strconv.Atoi(os.Getenv(envFakeDelay)); ms > 0 {
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/api/info", func(w http.ResponseWriter, r *http.Request) {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "opencode" || pass != call.Password {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"version": version})
		})
		// opencode 2.4's list of running sessions: none.
		mux.HandleFunc("/api/session/active", func(w http.ResponseWriter, r *http.Request) {
			if user, pass, ok := r.BasicAuth(); !ok || user != "opencode" || pass != call.Password {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":{}}`))
		})
		srv := &http.Server{Addr: net.JoinHostPort(args[2], args[4]), Handler: mux}
		// Never outlive the test run by much if a test fails to stop it.
		time.AfterFunc(3*time.Minute, func() { os.Exit(0) })
		fmt.Println("server listening on http://" + srv.Addr)
		if err := srv.ListenAndServe(); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		return 1
	case len(args) >= 2 && args[0] == "--server":
		call.Mode = "attach"
		req, _ := http.NewRequest(http.MethodGet, args[1]+"/api/info", nil)
		req.SetBasicAuth("opencode", call.Password)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			call.Status = resp.StatusCode
			resp.Body.Close()
		}
		in, _ := io.ReadAll(os.Stdin)
		call.Stdin = string(in)
		fmt.Println("fake opencode attached")
		// What the agent in the sandbox "did" during the session.
		if work := os.Getenv(envFakeWork); work != "" {
			if out, err := exec.Command("sh", "-c", work).CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "work failed: %v\n%s", err, out)
				return 99
			}
		}
		record()
		code, _ := strconv.Atoi(os.Getenv(envFakeExit))
		return code
	}
	fmt.Fprintf(os.Stderr, "fake opencode: unexpected arguments %q\n", args)
	return 64
}

// writeFakeOpencode puts an executable named opencode in dir.
func writeFakeOpencode(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec \"$" + envFakeBinary + "\" -test.run='^TestHelperOpencode$' -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readFakeCalls(t *testing.T, log string) []fakeCall {
	t.Helper()
	f, err := os.Open(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var calls []fakeCall
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c fakeCall
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatalf("bad fake opencode log line %q: %v", sc.Text(), err)
		}
		calls = append(calls, c)
	}
	return calls
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// opencodeFixture is a harness plus a local repository with uncommitted
// work, a directory that plays the sandbox's filesystem, and a fake opencode.
type opencodeFixture struct {
	*harness
	repo    string // the local repository; the working directory
	head    string // its HEAD commit
	home    string // $HOME, of "the sandbox" and of this machine alike
	sandbox string // checkout directory "in the sandbox"
	state   string // where the server's log, PID and password are kept
	fakeBin string // directory on PATH holding the fake opencode
	log     string // the fake opencode's call log
	port    string // free port for the server "in the sandbox"
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func exists(name string) bool {
	_, err := os.Lstat(name)
	return err == nil
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func newOpencodeFixture(t *testing.T) *opencodeFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	h := newHarness(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &opencodeFixture{
		harness: h,
		repo:    filepath.Join(tmp, "local", "project"),
		home:    filepath.Join(tmp, "home"),
		sandbox: filepath.Join(tmp, "sandbox", "project"),
		fakeBin: filepath.Join(tmp, "bin"),
		log:     filepath.Join(tmp, "opencode.log"),
		port:    freePort(t),
	}
	f.state = filepath.Join(f.home, ".farstar", "opencode")
	for _, d := range []string{f.repo, f.home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// No user or system git configuration, no real home directory.
	t.Setenv("HOME", f.home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	// Only the fake opencode may be found, never one installed on this
	// machine.
	path := []string{f.fakeBin}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir != "" && !exists(filepath.Join(dir, "opencode")) {
			path = append(path, dir)
		}
	}
	t.Setenv("PATH", strings.Join(path, string(os.PathListSeparator)))
	t.Setenv(envFakeBinary, self)
	t.Setenv(envFakeLog, f.log)
	t.Setenv(envFakeVersion, opencodeVersion)
	t.Setenv(envFakeDelay, "400")
	writeFakeOpencode(t, f.fakeBin)
	t.Cleanup(f.stopServer)

	// A repository with history, an ignore file, and work in progress of
	// every kind.
	mustGit(t, f.repo, "init", "-q", "-b", "main")
	mustGit(t, f.repo, "config", "user.name", "Local Dev")
	mustGit(t, f.repo, "config", "user.email", "dev@example.test")
	writeFile(t, filepath.Join(f.repo, ".gitignore"), ".env\nbuild/\n")
	writeFile(t, filepath.Join(f.repo, "README.md"), "first\n")
	writeFile(t, filepath.Join(f.repo, "gone.txt"), "to be deleted\n")
	writeFile(t, filepath.Join(f.repo, "src", "main.go"), "package main\n")
	mustGit(t, f.repo, "add", "-A")
	mustGit(t, f.repo, "commit", "-q", "-m", "first commit")
	writeFile(t, filepath.Join(f.repo, "README.md"), "first\nsecond\n")
	mustGit(t, f.repo, "commit", "-q", "-am", "second commit")
	f.head = mustGit(t, f.repo, "rev-parse", "HEAD")

	writeFile(t, filepath.Join(f.repo, "README.md"), "first\nsecond\nedited, not committed\n") // modified
	writeFile(t, filepath.Join(f.repo, "staged.txt"), "staged\n")                              // staged
	mustGit(t, f.repo, "add", "staged.txt")
	writeFile(t, filepath.Join(f.repo, "src", "new.go"), "package main // untracked\n") // untracked
	if err := os.Remove(filepath.Join(f.repo, "gone.txt")); err != nil {                // deleted
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.repo, ".env"), "API_KEY=must-never-leave\n")  // ignored
	writeFile(t, filepath.Join(f.repo, "build", "out.bin"), "ignored build\n") // ignored
	t.Chdir(f.repo)
	return f
}

// stopServer kills the fake server a test left running "in the sandbox".
func (f *opencodeFixture) stopServer() {
	raw, err := os.ReadFile(filepath.Join(f.state, "serve.pid"))
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 1 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// localState is everything about the local repository that bringing work
// back must leave alone.
func (f *opencodeFixture) localState(t *testing.T) string {
	t.Helper()
	return strings.Join([]string{
		mustGit(t, f.repo, "rev-parse", "HEAD"),
		mustGit(t, f.repo, "symbolic-ref", "HEAD"),
		mustGit(t, f.repo, "status", "--porcelain=v1", "--untracked-files=all", "--ignored"),
		mustGit(t, f.repo, "diff"),
		mustGit(t, f.repo, "diff", "--cached"),
		mustGit(t, f.repo, "stash", "list"),
	}, "\n--\n")
}

// session returns an opencodeSession wired to the harness's sandbox, as
// runOpencode builds it.
func (f *opencodeFixture) session(t *testing.T, opts opencodeOptions) *opencodeSession {
	t.Helper()
	ctx := context.Background()
	a := &app{stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, http: http.DefaultClient, tokens: map[string][]sandboxToken{}}
	repo, err := openLocalRepo(ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	s := &opencodeSession{a: a, opts: opts, repo: repo, dir: f.sandbox}
	if err := s.connect(ctx, testSandbox); err != nil {
		t.Fatal(err)
	}
	if s.facts, err = s.sess.probeSandbox(ctx); err != nil {
		t.Fatal(err)
	}
	s.state = f.state
	return s
}

// ---------------------------------------------------------------------------
// Repository transfer
// ---------------------------------------------------------------------------

func TestOpencodeRepoTransfer(t *testing.T) {
	f := newOpencodeFixture(t)
	ctx := context.Background()
	before := f.localState(t)
	s := f.session(t, opencodeOptions{})
	if s.facts.home != f.home {
		t.Fatalf("sandbox home = %q, want %q", s.facts.home, f.home)
	}
	if s.branch != "farstar/main-"+testSandbox {
		t.Fatalf("branch = %q", s.branch)
	}

	// --- in ---
	if err := s.sendRepo(ctx); err != nil {
		t.Fatal(err)
	}
	if got := mustGit(t, f.sandbox, "rev-parse", "HEAD"); got != f.head {
		t.Errorf("sandbox HEAD = %s, want the local HEAD %s", got, f.head)
	}
	if got := mustGit(t, f.sandbox, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Errorf("sandbox branch = %q, want main", got)
	}
	if got := mustGit(t, f.sandbox, "log", "--format=%s"); got != "second commit\nfirst commit" {
		t.Errorf("sandbox history = %q", got)
	}
	// Uncommitted and untracked changes arrive, as uncommitted changes.
	if got := readFile(t, filepath.Join(f.sandbox, "README.md")); got != "first\nsecond\nedited, not committed\n" {
		t.Errorf("modified file in the sandbox = %q", got)
	}
	if got := readFile(t, filepath.Join(f.sandbox, "src", "new.go")); !strings.Contains(got, "untracked") {
		t.Errorf("untracked file in the sandbox = %q", got)
	}
	if got := readFile(t, filepath.Join(f.sandbox, "staged.txt")); got != "staged\n" {
		t.Errorf("staged file in the sandbox = %q", got)
	}
	if exists(filepath.Join(f.sandbox, "gone.txt")) {
		t.Error("a file deleted locally still exists in the sandbox")
	}
	// mustGit trims, so the first line has lost its leading space.
	status := mustGit(t, f.sandbox, "status", "--porcelain=v1", "--untracked-files=all")
	for _, want := range []string{" M README.md", " D gone.txt", "?? src/new.go", "?? staged.txt"} {
		if !strings.Contains("\n "+status+"\n", "\n"+want+"\n") {
			t.Errorf("sandbox status lacks %q:\n%s", want, status)
		}
	}
	// Ignored files never leave the machine: not as files, and not as
	// objects in the sandbox repository either.
	for _, name := range []string{".env", "build"} {
		if exists(filepath.Join(f.sandbox, name)) {
			t.Errorf("ignored %s was sent to the sandbox", name)
		}
	}
	objects := mustGit(t, f.sandbox, "rev-list", "--objects", "--all", "--reflog")
	if strings.Contains(objects, ".env") || strings.Contains(objects, "out.bin") {
		t.Errorf("an ignored file is in the sandbox repository:\n%s", objects)
	}
	if exists(filepath.Join(f.state, "in.bundle")) {
		t.Error("the uploaded bundle was left in the sandbox")
	}
	if got := mustGit(t, f.sandbox, "config", "user.name"); got != "Local Dev" {
		t.Errorf("sandbox committer = %q", got)
	}
	// The local repository is as it was, with no temporary refs left.
	if after := f.localState(t); after != before {
		t.Errorf("sending changed the local repository:\n--- before\n%s\n--- after\n%s", before, after)
	}
	if refs := mustGit(t, f.repo, "for-each-ref", "refs/farstar"); refs != "" {
		t.Errorf("temporary refs were left behind:\n%s", refs)
	}

	// --- back, with nothing done in the sandbox ---
	var res opencodeExit
	if err := s.bringBack(ctx, &res); err != nil {
		t.Fatal(err)
	}
	if res.Branch != "" || res.Commits != 0 {
		t.Errorf("an untouched sandbox produced %+v", res)
	}
	if got := mustGit(t, f.sandbox, "status", "--porcelain=v1", "--untracked-files=all"); got != status {
		t.Errorf("collecting changed the sandbox's working tree:\n%s", got)
	}
	if mustGit(t, f.repo, "branch", "--list", "farstar/*") != "" {
		t.Error("a branch was created although the sandbox had no new work")
	}

	// --- back, with a sandbox commit and sandbox changes left uncommitted ---
	writeFile(t, filepath.Join(f.sandbox, "agent.txt"), "written by the agent\n")
	mustGit(t, f.sandbox, "add", "agent.txt")
	mustGit(t, f.sandbox, "commit", "-q", "-m", "agent: add agent.txt")
	writeFile(t, filepath.Join(f.sandbox, "loose.txt"), "never committed by the agent\n")
	res = opencodeExit{}
	if err := s.bringBack(ctx, &res); err != nil {
		t.Fatal(err)
	}
	branch := "farstar/main-" + testSandbox
	if res.Branch != branch || res.Commits != 2 || !res.CommittedUncommitted {
		t.Fatalf("bringBack = %+v, want branch %s with 2 commits", res, branch)
	}
	if got := mustGit(t, f.repo, "log", "--format=%s", f.head+".."+branch); got != "farstar: uncommitted changes from sandbox "+testSandbox+"\nagent: add agent.txt" {
		t.Errorf("commits on %s = %q", branch, got)
	}
	for name, want := range map[string]string{
		"agent.txt":  "written by the agent\n",
		"loose.txt":  "never committed by the agent\n",
		"src/new.go": "package main // untracked\n",
		"README.md":  "first\nsecond\nedited, not committed\n",
	} {
		if got := mustGit(t, f.repo, "show", branch+":"+name); got != strings.TrimSpace(want) {
			t.Errorf("%s:%s = %q", branch, name, got)
		}
	}
	if after := f.localState(t); after != before {
		t.Errorf("bringing work back changed the working tree or current branch:\n--- before\n%s\n--- after\n%s", before, after)
	}
	for _, name := range []string{"agent.txt", "loose.txt"} {
		if exists(filepath.Join(f.repo, name)) {
			t.Errorf("%s appeared in the local working tree", name)
		}
	}
	if exists(filepath.Join(f.state, "out.bundle")) {
		t.Error("the returned bundle was left in the sandbox")
	}

	// --- again: more sandbox work fast-forwards the same branch ---
	writeFile(t, filepath.Join(f.sandbox, "agent.txt"), "written by the agent, twice\n")
	mustGit(t, f.sandbox, "commit", "-q", "-am", "agent: again")
	res = opencodeExit{}
	if err := s.bringBack(ctx, &res); err != nil {
		t.Fatal(err)
	}
	if res.Branch != branch || res.Commits != 3 || res.CommittedUncommitted {
		t.Errorf("second bringBack = %+v", res)
	}
	if got, want := mustGit(t, f.repo, "rev-parse", branch), mustGit(t, f.sandbox, "rev-parse", "HEAD"); got != want {
		t.Errorf("%s = %s, want the sandbox HEAD %s", branch, got, want)
	}

	// --- never forced: a branch that moved on locally is left alone ---
	tree := mustGit(t, f.repo, "rev-parse", branch+"^{tree}")
	cmd := exec.Command("git", "commit-tree", tree, "-p", branch, "-m", "local commit on the farstar branch")
	cmd.Dir = f.repo
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	mine := strings.TrimSpace(string(out))
	mustGit(t, f.repo, "update-ref", "refs/heads/"+branch, mine)
	writeFile(t, filepath.Join(f.sandbox, "third.txt"), "third\n")
	res = opencodeExit{}
	if err := s.bringBack(ctx, &res); err != nil {
		t.Fatal(err)
	}
	if res.Branch != branch+"-2" {
		t.Errorf("diverged branch: work went to %q, want %s-2", res.Branch, branch)
	}
	if got := mustGit(t, f.repo, "rev-parse", branch); got != mine {
		t.Errorf("%s was moved from %s to %s", branch, mine, got)
	}
	if got := mustGit(t, f.repo, "show", branch+"-2:third.txt"); got != "third" {
		t.Errorf("%s-2:third.txt = %q", branch, got)
	}
	if after := f.localState(t); after != before {
		t.Error("the local repository changed")
	}
}

func TestOpencodeRepoTransferClean(t *testing.T) {
	f := newOpencodeFixture(t)
	ctx := context.Background()
	before := f.localState(t)
	s := f.session(t, opencodeOptions{clean: true})
	if err := s.sendRepo(ctx); err != nil {
		t.Fatal(err)
	}
	if got := mustGit(t, f.sandbox, "status", "--porcelain=v1", "--untracked-files=all"); got != "" {
		t.Errorf("--clean sent uncommitted changes:\n%s", got)
	}
	if got := readFile(t, filepath.Join(f.sandbox, "README.md")); got != "first\nsecond\n" {
		t.Errorf("README.md = %q, want the committed content", got)
	}
	if exists(filepath.Join(f.sandbox, "src", "new.go")) || exists(filepath.Join(f.sandbox, ".env")) {
		t.Error("--clean sent an untracked or ignored file")
	}
	if !exists(filepath.Join(f.sandbox, "gone.txt")) {
		t.Error("--clean applied a local deletion")
	}
	if after := f.localState(t); after != before {
		t.Error("the local repository changed")
	}

	// A second run finds the checkout and leaves it alone.
	writeFile(t, filepath.Join(f.sandbox, "kept.txt"), "sandbox work\n")
	again := f.session(t, opencodeOptions{})
	if err := again.sendRepo(ctx); err != nil {
		t.Fatal(err)
	}
	if !again.synced || !exists(filepath.Join(f.sandbox, "kept.txt")) || exists(filepath.Join(f.sandbox, "src", "new.go")) {
		t.Error("an existing sandbox checkout was overwritten")
	}

	// A directory that holds something else is refused.
	other := f.session(t, opencodeOptions{})
	other.dir = filepath.Join(filepath.Dir(f.sandbox), "occupied")
	writeFile(t, filepath.Join(other.dir, "file"), "x")
	if err := other.sendRepo(ctx); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("sendRepo into an occupied directory: %v", err)
	}
}

func TestOpencodeDetachedHead(t *testing.T) {
	f := newOpencodeFixture(t)
	ctx := context.Background()
	mustGit(t, f.repo, "stash", "-q", "--include-untracked")
	mustGit(t, f.repo, "checkout", "-q", "--detach", "HEAD~1")
	head := mustGit(t, f.repo, "rev-parse", "HEAD")
	s := f.session(t, opencodeOptions{})
	want := "farstar/detached-" + head[:7] + "-" + testSandbox
	if s.branch != want {
		t.Fatalf("branch = %q, want %q", s.branch, want)
	}
	if err := s.sendRepo(ctx); err != nil {
		t.Fatal(err)
	}
	if got := mustGit(t, f.sandbox, "rev-parse", "HEAD"); got != head {
		t.Errorf("sandbox HEAD = %s, want %s", got, head)
	}
	writeFile(t, filepath.Join(f.sandbox, "x.txt"), "x\n")
	var res opencodeExit
	if err := s.bringBack(ctx, &res); err != nil {
		t.Fatal(err)
	}
	if res.Branch != want || res.Commits != 1 || !res.CommittedUncommitted {
		t.Errorf("bringBack = %+v", res)
	}
	if got := mustGit(t, f.repo, "rev-parse", "HEAD"); got != head {
		t.Error("the detached HEAD moved")
	}
}

// ---------------------------------------------------------------------------
// The command
// ---------------------------------------------------------------------------

func TestOpencodeAttach(t *testing.T) {
	f := newOpencodeFixture(t)
	before := f.localState(t)
	t.Setenv(envFakeExit, "7")
	// What the agent does while the user is attached: one commit, and one
	// change it leaves uncommitted.
	t.Setenv(envFakeWork, fmt.Sprintf(`cd %q && echo done > agent.txt && git add agent.txt && git commit -q -m "agent: work" && echo loose > loose.txt`, f.sandbox))

	code, stdout, stderr := f.run("typed by the user\n", "opencode", "--rm",
		"--dir", f.sandbox, "--port", f.port, "--secret", "anthropic", "--allow-host", "registry.npmjs.org", "--allow-host", "*.github.com",
		"--lifetime", "2h", "--cpu", "2", "--memory", "4096",
		"--env", "FARSTAR_TEST_EXTRA=from-env-flag", "--", "--continue")
	if code != 7 {
		t.Fatalf("exit code = %d, want opencode's 7\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	assertNoSecrets(t, "opencode", stdout, stderr)

	// The sandbox was created as asked.
	f.cp.mu.Lock()
	created, deleted := f.cp.created, f.cp.deleted
	f.cp.mu.Unlock()
	if len(created) != 1 {
		t.Fatalf("created %d sandboxes", len(created))
	}
	req := created[0]
	if req.GetImage() != opencodeDefaultImage || !reflect.DeepEqual(req.GetSecrets(), []string{"anthropic"}) ||
		!reflect.DeepEqual(req.GetAllowedHosts(), []string{"registry.npmjs.org", "*.github.com"}) ||
		req.GetLifetime().AsDuration() != 2*time.Hour || req.GetResources().GetCpu() != 2 || req.GetResources().GetMemoryMb() != 4096 {
		t.Errorf("create request = %v", req)
	}

	// The install was skipped: opencode at the pinned version is on PATH.
	if !strings.Contains(stderr, "opencode "+opencodeVersion+" is already in the sandbox") || strings.Contains(stderr, "Installing opencode") {
		t.Errorf("the install was not skipped:\n%s", stderr)
	}
	// What was sent is printed.
	for _, want := range []string{"Sent main to " + testSandbox, f.head[:12] + " second commit", "4 uncommitted or untracked file(s)", "M README.md", "A src/new.go", "D gone.txt", "ignored files are never sent"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stdout+stderr, ".env") {
		t.Errorf("an ignored file is mentioned:\n%s\n%s", stdout, stderr)
	}

	calls := readFakeCalls(t, f.log)
	if len(calls) != 2 || calls[0].Mode != "serve" || calls[1].Mode != "attach" {
		t.Fatalf("fake opencode calls = %+v", calls)
	}
	serve, attach := calls[0], calls[1]
	// The server: bound to loopback in the checkout, with a password and the
	// --env variable, started in the background and found once it answered.
	if !reflect.DeepEqual(serve.Args, []string{"serve", "--hostname", "127.0.0.1", "--port", f.port}) {
		t.Errorf("serve args = %q", serve.Args)
	}
	if serve.Cwd != f.sandbox || len(serve.Password) < 32 || serve.Extra != "from-env-flag" {
		t.Errorf("serve call = %+v", serve)
	}
	// The local opencode: attached to a local port that reaches the server,
	// in the directory whose path is the checkout's, with the user's stdin.
	if len(attach.Args) != 3 || attach.Args[0] != "--server" || !strings.HasPrefix(attach.Args[1], "http://127.0.0.1:") || attach.Args[2] != "--continue" {
		t.Errorf("attach args = %q", attach.Args)
	}
	if strings.HasSuffix(attach.Args[1], ":"+f.port) {
		t.Errorf("attach used the sandbox port %s instead of a forwarded one", f.port)
	}
	if attach.Status != http.StatusOK || attach.Password != serve.Password || attach.Cwd != f.sandbox || attach.Stdin != "typed by the user\n" {
		t.Errorf("attach call = %+v", attach)
	}
	if !strings.Contains(stdout, "fake opencode attached") {
		t.Errorf("opencode's output did not reach stdout:\n%s", stdout)
	}
	for _, out := range []string{stdout, stderr} {
		if strings.Contains(out, serve.Password) {
			t.Errorf("the server password was printed while attached:\n%s", out)
		}
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(f.state, "password"))); got != serve.Password {
		t.Errorf("stored password = %q", got)
	}
	// The forward is gone.
	if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(attach.Args[1], "http://"), time.Second); err == nil {
		conn.Close()
		t.Error("the local port is still open after the command ended")
	}

	// The work came back as a branch, and nothing else changed locally.
	branch := "farstar/project-main"
	for _, want := range []string{"branch " + branch + " (2 new commit(s)", "git merge " + branch, "Ended session project-main and deleted sandbox " + testSandbox} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if got := mustGit(t, f.repo, "show", branch+":agent.txt"); got != "done" {
		t.Errorf("%s:agent.txt = %q", branch, got)
	}
	if got := mustGit(t, f.repo, "show", branch+":loose.txt"); got != "loose" {
		t.Errorf("%s:loose.txt = %q", branch, got)
	}
	if after := f.localState(t); after != before {
		t.Errorf("the local repository changed:\n--- before\n%s\n--- after\n%s", before, after)
	}
	if !reflect.DeepEqual(deleted, []string{testSandbox}) {
		t.Errorf("deleted = %v, want the created sandbox", deleted)
	}
	// Without --copy-auth nothing of opencode's local data is uploaded.
	if exists(filepath.Join(f.home, ".local", "share", "opencode")) {
		t.Error("opencode data was uploaded without --copy-auth")
	}
}

// startOpencode runs the command until it prints want on stdout.
func (f *opencodeFixture) startOpencode(t *testing.T, want string, args ...string) (stdout, stderr *lineWriter, cancel context.CancelFunc, exit chan int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stdout, stderr = &lineWriter{}, &lineWriter{}
	exit = make(chan int, 1)
	go func() {
		exit <- Run(ctx, append([]string{"opencode"}, args...), strings.NewReader(""), stdout, stderr)
	}()
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(stdout.String(), want) {
		select {
		case code := <-exit:
			t.Fatalf("opencode exited early with %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("opencode did not print %q\nstdout: %s\nstderr: %s", want, stdout.String(), stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	return stdout, stderr, cancel, exit
}

func waitExit(t *testing.T, exit chan int) int {
	t.Helper()
	select {
	case code := <-exit:
		return code
	case <-time.After(60 * time.Second):
		t.Fatal("the command did not stop when interrupted")
		return -1
	}
}

func TestOpencodeNoAttachJSON(t *testing.T) {
	f := newOpencodeFixture(t)
	before := f.localState(t)
	auth := filepath.Join(filepath.Dir(f.repo), "auth.json")
	writeFile(t, auth, `{"anthropic":{"type":"api","key":"sk-fake-not-a-real-key"}}`)
	prev := opencodeLocalAuthPath
	opencodeLocalAuthPath = func() (string, error) { return auth, nil }
	t.Cleanup(func() { opencodeLocalAuthPath = prev })

	stdout, stderr, cancel, exit := f.startOpencode(t, "\n",
		"--no-attach", "--json", "--rm", "--sandbox", testSandbox, "--dir", f.sandbox, "--port", f.port, "--copy-auth")
	if strings.Count(stdout.String(), "\n") != 1 {
		t.Fatalf("the ready event is not one line:\n%s", stdout.String())
	}
	ready := decode[opencodeReady](t, stdout.String())
	if ready.Event != "ready" || ready.SandboxID != testSandbox || ready.Username != "opencode" || ready.Directory != f.sandbox ||
		ready.Branch != "farstar/project-main" || ready.Session != "project-main" || ready.OpencodeVersion != opencodeVersion || ready.LocalPort == 0 ||
		ready.URL != fmt.Sprintf("http://127.0.0.1:%d", ready.LocalPort) {
		t.Fatalf("ready = %+v", ready)
	}
	// The server answers through the forwarded port, and only with the
	// password.
	if status, info := probeServer(context.Background(), ready.URL, ready.Password); status != http.StatusOK || info.Version != opencodeVersion {
		t.Errorf("GET /api/info through the forward = %d %+v", status, info)
	}
	if status, _ := probeServer(context.Background(), ready.URL, "wrong"); status != http.StatusUnauthorized {
		t.Errorf("a wrong password got status %d", status)
	}
	if calls := readFakeCalls(t, f.log); len(calls) != 1 || calls[0].Mode != "serve" {
		t.Errorf("--no-attach ran opencode locally: %+v", calls)
	}

	// --copy-auth uploaded the file, readable by the owner only, and warned.
	uploaded := filepath.Join(f.home, ".local", "share", "opencode", "auth.json")
	if got := readFile(t, uploaded); !strings.Contains(got, "sk-fake-not-a-real-key") {
		t.Errorf("uploaded auth.json = %q", got)
	}
	if st, err := os.Stat(uploaded); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("uploaded auth.json mode = %v, %v", st.Mode().Perm(), err)
	}
	if e := stderr.String(); !strings.Contains(e, "warning: --copy-auth") || !strings.Contains(e, "snapshot") || strings.Contains(e, "sk-fake") {
		t.Errorf("--copy-auth warning: %q", e)
	}

	// Work done in the sandbox while it was running.
	writeFile(t, filepath.Join(f.sandbox, "agent.txt"), "agent\n")
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Fatalf("exit code = %d\nstderr: %s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout is not two JSON lines:\n%s", stdout.String())
	}
	done := decode[opencodeExit](t, lines[1])
	if done.Event != "exit" || done.SandboxID != testSandbox || done.Branch != ready.Branch || done.Commits != 1 || !done.CommittedUncommitted || done.Deleted {
		t.Errorf("exit = %+v", done)
	}
	if got := mustGit(t, f.repo, "show", done.Branch+":agent.txt"); got != "agent" {
		t.Errorf("%s:agent.txt = %q", done.Branch, got)
	}
	if after := f.localState(t); after != before {
		t.Error("the local repository changed")
	}
	// A sandbox given with --sandbox is neither created nor deleted.
	f.cp.mu.Lock()
	if len(f.cp.created) != 0 || len(f.cp.deleted) != 0 {
		t.Errorf("created %d, deleted %v with --sandbox", len(f.cp.created), f.cp.deleted)
	}
	f.cp.mu.Unlock()

	// The server outlived the command that started it; a second run finds
	// it and does not start another.
	if status, _ := probeDirect(f.port, ready.Password); status != http.StatusOK {
		t.Fatalf("the server did not survive: status %d", status)
	}
	out2, _, cancel2, exit2 := f.startOpencode(t, "Forwarding until interrupted", "--no-attach", "--rm", "--sandbox", testSandbox, "--dir", f.sandbox, "--port", f.port)
	for _, want := range []string{"Sandbox:    " + testSandbox, "Password:   " + ready.Password, "opencode --server http://127.0.0.1:", "Branch:     " + ready.Branch} {
		if !strings.Contains(out2.String(), want) {
			t.Errorf("--no-attach output lacks %q:\n%s", want, out2.String())
		}
	}
	cancel2()
	if code := waitExit(t, exit2); code != 0 {
		t.Errorf("second run exit code = %d", code)
	}
	if !strings.Contains(out2.String(), "no new work") || !strings.Contains(out2.String(), "was kept") {
		t.Errorf("second run output:\n%s", out2.String())
	}
	if calls := readFakeCalls(t, f.log); len(calls) != 1 {
		t.Errorf("a second server was started: %+v", calls)
	}
}

// probeDirect asks the server "in the sandbox" directly, without a forward.
func probeDirect(port, password string) (int, opencodeInfo) {
	return probeServer(context.Background(), "http://127.0.0.1:"+port, password)
}

func TestOpencodeNotInstalledLocally(t *testing.T) {
	f := newOpencodeFixture(t)
	// opencode exists in the sandbox only, where farstar installs it, and
	// not on PATH. That is also the "already installed by farstar" case.
	if err := os.Remove(filepath.Join(f.fakeBin, "opencode")); err != nil {
		t.Fatal(err)
	}
	installDir := filepath.Join(f.home, ".farstar", "opencode", opencodeVersion)
	writeFakeOpencode(t, installDir)

	stdout, stderr, cancel, exit := f.startOpencode(t, "Forwarding until interrupted", "--dir", f.sandbox, "--port", f.port)
	e := stderr.String()
	for _, want := range []string{"opencode is not installed on this machine", "https://opencode.ai/v2/install", "--version " + opencodeVersion, "already in the sandbox at " + filepath.Join(installDir, "opencode")} {
		if !strings.Contains(e, want) {
			t.Errorf("stderr lacks %q:\n%s", want, e)
		}
	}
	if !strings.Contains(stdout.String(), "URL:        http://127.0.0.1:") {
		t.Errorf("the URL was not printed:\n%s", stdout.String())
	}
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Errorf("exit code = %d\nstderr: %s", code, stderr.String())
	}
	f.cp.mu.Lock()
	defer f.cp.mu.Unlock()
	if len(f.cp.created) != 1 || len(f.cp.deleted) != 0 {
		t.Errorf("detached: created %d, deleted %v", len(f.cp.created), f.cp.deleted)
	}
	if e := stderr.String(); !strings.Contains(e, "Session project-main keeps running in sandbox "+testSandbox) || !strings.Contains(e, "farstar attach project-main") {
		t.Errorf("stderr:\n%s", e)
	}
}

// TestOpencodeInstall covers a sandbox whose opencode is not the pinned
// version. On Linux the release archive is installed from a test server, by
// the sandbox itself and by upload; elsewhere the sandbox is refused.
func TestOpencodeInstall(t *testing.T) {
	f := newOpencodeFixture(t)
	t.Setenv(envFakeVersion, "1.0.0") // what is on PATH is too old

	// A release archive holding an "opencode" that reports the pinned
	// version.
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	script := "#!/bin/sh\necho 'opencode v" + opencodeVersion + "'\n"
	_ = tw.WriteHeader(&tar.Header{Name: "opencode", Mode: 0o755, Size: int64(len(script))})
	_, _ = tw.Write([]byte(script))
	_ = tw.Close()
	_ = gz.Close()
	sum := sha256.Sum256(archive.Bytes())
	prevSums, prevURL := opencodeSHA256, opencodeReleaseURL
	opencodeSHA256 = map[string]string{}
	for name := range prevSums {
		opencodeSHA256[name] = hex.EncodeToString(sum[:])
	}
	sandboxMayDownload := true
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v"+opencodeVersion+"/opencode-linux-") {
			http.NotFound(w, r)
			return
		}
		if !sandboxMayDownload && strings.HasPrefix(r.UserAgent(), "curl") {
			http.Error(w, "blocked", http.StatusForbidden)
			return
		}
		_, _ = w.Write(archive.Bytes())
	}))
	opencodeReleaseURL = releases.URL
	t.Cleanup(func() {
		releases.Close()
		opencodeSHA256, opencodeReleaseURL = prevSums, prevURL
	})

	s := f.session(t, opencodeOptions{})
	ctx := context.Background()
	var said []string
	say := func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }

	if runtime.GOOS != "linux" {
		_, _, err := s.sess.ensureOpencode(ctx, s.facts, false, say)
		if err == nil || !strings.Contains(err.Error(), "can only be installed in a Linux sandbox") {
			t.Fatalf("install in a %s sandbox: %v", runtime.GOOS, err)
		}
		// The whole command fails the same way and removes its sandbox.
		code, _, stderr := f.run("", "opencode", "--dir", f.sandbox, "--port", f.port)
		if code != 1 || !strings.Contains(stderr, "Linux sandbox") {
			t.Errorf("code = %d, stderr = %s", code, stderr)
		}
		f.cp.mu.Lock()
		defer f.cp.mu.Unlock()
		if !reflect.DeepEqual(f.cp.deleted, []string{testSandbox}) {
			t.Errorf("the sandbox of a failed run was not deleted: %v", f.cp.deleted)
		}
		if calls := readFakeCalls(t, f.log); len(calls) != 0 {
			t.Errorf("opencode was started although the install failed: %+v", calls)
		}
		return
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}

	want := filepath.Join(f.home, ".farstar", "opencode", opencodeVersion, "opencode")
	bin, installed, err := s.sess.ensureOpencode(ctx, s.facts, false, say)
	if err != nil || !installed || bin != want {
		t.Fatalf("install = %q, %v, %v (%q)", bin, installed, err, said)
	}
	// Installed once: the next run finds it.
	if bin, installed, err = s.sess.ensureOpencode(ctx, s.facts, false, say); err != nil || installed || bin != want {
		t.Fatalf("second ensure = %q, %v, %v", bin, installed, err)
	}

	// A sandbox that cannot download gets the archive uploaded.
	if err := os.RemoveAll(filepath.Dir(want)); err != nil {
		t.Fatal(err)
	}
	sandboxMayDownload = false
	said = nil
	if bin, installed, err = s.sess.ensureOpencode(ctx, s.facts, false, say); err != nil || !installed || bin != want {
		t.Fatalf("install by upload = %q, %v, %v (%q)", bin, installed, err, said)
	}
	if !strings.Contains(strings.Join(said, "\n"), "downloading it here and uploading it") {
		t.Errorf("progress = %q", said)
	}

	// A wrong checksum is refused.
	if err := os.RemoveAll(filepath.Dir(want)); err != nil {
		t.Fatal(err)
	}
	sandboxMayDownload = true
	for name := range opencodeSHA256 {
		opencodeSHA256[name] = strings.Repeat("0", 64)
	}
	if _, _, err = s.sess.ensureOpencode(ctx, s.facts, false, say); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("a bad checksum was accepted: %v", err)
	}
	if exists(want) {
		t.Error("an archive with a bad checksum was installed")
	}
}

func TestOpencodeUsage(t *testing.T) {
	f := newOpencodeFixture(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"opencode", "--json"}, "--json needs --no-attach"},
		{[]string{"opencode", "--sandbox", testSandbox, "--image", "x"}, "--image only applies to a new sandbox"},
		{[]string{"opencode", "--sandbox", testSandbox, "--allow-host", "x.test"}, "--allow-host only applies to a new sandbox"},
		{[]string{"opencode", "--no-attach", "--", "--continue"}, "cannot be combined with --no-attach"},
		{[]string{"opencode", "--dir", "relative"}, "--dir must be an absolute path"},
		{[]string{"opencode", "extra"}, "unexpected argument"},
		{[]string{"opencode", "--port", "0"}, "must be port numbers"},
	} {
		code, stdout, stderr := f.run("", tc.args...)
		if code != exitUsage || stdout != "" || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", tc.args, code, stdout, stderr)
		}
	}
	// --copy-auth without a local auth.json fails before anything is made.
	code, _, stderr := f.run("", "opencode", "--copy-auth")
	if code != 1 || !strings.Contains(stderr, "--copy-auth: there is no") || !strings.Contains(stderr, "--secret") {
		t.Errorf("--copy-auth without auth.json: code=%d stderr=%q", code, stderr)
	}
	// Outside a repository, and in one without commits.
	empty := t.TempDir()
	t.Chdir(empty)
	code, _, stderr = f.run("", "opencode", "--json", "--no-attach")
	if code != 1 || !strings.Contains(stderr, `"code": "failed_precondition"`) || !strings.Contains(stderr, "inside a git repository") {
		t.Errorf("outside a repository: code=%d stderr=%q", code, stderr)
	}
	mustGit(t, empty, "init", "-q")
	code, _, stderr = f.run("", "opencode")
	if code != 1 || !strings.Contains(stderr, "no commits yet") {
		t.Errorf("repository without commits: code=%d stderr=%q", code, stderr)
	}
	f.cp.mu.Lock()
	defer f.cp.mu.Unlock()
	if len(f.cp.created) != 0 {
		t.Errorf("a sandbox was created by a command that could not run: %d", len(f.cp.created))
	}
	if calls := readFakeCalls(t, f.log); len(calls) != 0 {
		t.Errorf("opencode was run: %+v", calls)
	}
}
