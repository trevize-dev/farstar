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
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/token"
)

// ---------------------------------------------------------------------------
// A fake t3
// ---------------------------------------------------------------------------

const (
	envFakeT3Log     = "FARSTAR_TEST_T3_LOG"
	envFakeT3Version = "FARSTAR_TEST_T3_VERSION"
	envFakeT3Fail    = "FARSTAR_TEST_T3_FAIL" // "serve": the server exits at once
)

// fakeT3Call is one invocation of the fake t3, as it logged it.
type fakeT3Call struct {
	Args      []string `json:"args"`
	Cwd       string   `json:"cwd"`
	NoBrowser string   `json:"no_browser"`
	Extra     string   `json:"extra"`
	Path      string   `json:"path"`
}

// TestHelperT3 is not a test: it is the fake t3, run by the script that
// writeFakeT3 creates.
func TestHelperT3(t *testing.T) {
	if os.Getenv(envFakeBinary) == "" || os.Getenv(envFakeT3Log) == "" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	os.Exit(fakeT3(args))
}

func fakeT3(args []string) int {
	version := os.Getenv(envFakeT3Version)
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("t3 v" + version)
		return 0
	}
	cwd, _ := os.Getwd()
	call := fakeT3Call{Args: args, Cwd: cwd, NoBrowser: os.Getenv("T3CODE_NO_BROWSER"), Extra: os.Getenv("FARSTAR_TEST_EXTRA"), Path: os.Getenv("PATH")}
	if f, err := os.OpenFile(os.Getenv(envFakeT3Log), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_ = json.NewEncoder(f).Encode(call)
		f.Close()
	}
	flagValue := func(name string) string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == name {
				return args[i+1]
			}
		}
		return ""
	}
	switch {
	case len(args) > 0 && args[0] == "serve":
		if os.Getenv(envFakeT3Fail) == "serve" {
			fmt.Fprintln(os.Stderr, "fake t3: cannot open the database")
			return 1
		}
		time.Sleep(300 * time.Millisecond) // a real server takes a moment
		mux := http.NewServeMux()
		mux.HandleFunc("GET /.well-known/t3/environment", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"environmentId": "env-fake-1", "label": "sandbox", "serverVersion": version,
				"platform": map[string]string{"os": "linux"}, "capabilities": map[string]any{},
			})
		})
		mux.HandleFunc("GET /pair", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, "T3 Code pairing page")
		})
		srv := &http.Server{Addr: net.JoinHostPort(flagValue("--host"), flagValue("--port")), Handler: mux}
		time.AfterFunc(3*time.Minute, func() { os.Exit(0) })
		fmt.Println("T3 Code listening on http://" + srv.Addr)
		if err := srv.ListenAndServe(); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		return 1
	case len(args) >= 3 && args[0] == "auth" && args[1] == "pairing" && args[2] == "create":
		base := flagValue("--base-url")
		cred := fmt.Sprintf("PAIR%d", time.Now().UnixNano())
		u := base + "/pair#token=" + cred
		fmt.Println("timestamp=... level=INFO msg=\"opening database\"") // log noise before the JSON
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"id": "p1", "credential": cred, "label": flagValue("--label"), "scopes": []string{"orchestration:read"},
			"expiresAt": time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339), "pairUrl": u,
		})
		return 0
	case len(args) >= 2 && args[0] == "project" && args[1] == "add":
		return 0
	case len(args) >= 2 && args[0] == "connect" && args[1] == "link":
		if flagValue("--base-dir") == "" || !strings.Contains(strings.Join(args, " "), "--headless") {
			fmt.Fprintln(os.Stderr, "fake t3: connect link without --headless --base-dir")
			return 64
		}
		fmt.Print("T3 Connect\n\n")
		fmt.Println("Sign in to T3 Connect. Open on any device:")
		fmt.Println("  https://clerk.t3.codes/oauth/device?user_code=ABCD-EFGH")
		fmt.Println("Code: ABCD-EFGH")
		fmt.Println("Waiting for approval. Expires in 10 min. Ctrl+C cancels.")
		if os.Getenv(envFakeT3Fail) == "connect" {
			fmt.Println("The sign-in expired.")
			return 1
		}
		time.Sleep(300 * time.Millisecond) // the user approves
		fmt.Println("✓ Authorized as tester@example.test\n\nNext\n  Restart it.")
		return 0
	case len(args) >= 2 && args[0] == "connect" && args[1] == "status":
		fmt.Println(`{"desired":true,"authenticated":true,"linked":true,"reachability":{"status":"reachable"}}`)
		return 0
	case len(args) >= 2 && args[0] == "connect" && args[1] == "logout":
		fmt.Println("T3 Connect is disabled locally.\nRevoked the relay-side environment record.\nSigned out of T3 Connect locally.")
		return 0
	}
	fmt.Fprintf(os.Stderr, "fake t3: unexpected arguments %q\n", args)
	return 64
}

func writeFakeT3(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec \"$" + envFakeBinary + "\" -test.run='^TestHelperT3$' -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "t3"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readFakeT3Calls(t *testing.T, log string) []fakeT3Call {
	t.Helper()
	f, err := os.Open(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var calls []fakeT3Call
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c fakeT3Call
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatalf("bad fake t3 log line %q: %v", sc.Text(), err)
		}
		calls = append(calls, c)
	}
	return calls
}

func serveCalls(calls []fakeT3Call) []fakeT3Call {
	var out []fakeT3Call
	for _, c := range calls {
		if len(c.Args) > 0 && c.Args[0] == "serve" {
			out = append(out, c)
		}
	}
	return out
}

// t3Fixture is the opencode fixture (a harness, a local repository with
// work in progress, a directory playing the sandbox) with a fake t3.
type t3Fixture struct {
	*opencodeFixture
	t3Log string
	state string
}

func newT3Fixture(t *testing.T) *t3Fixture {
	t.Helper()
	f := &t3Fixture{opencodeFixture: newOpencodeFixture(t)}
	f.t3Log = filepath.Join(filepath.Dir(f.log), "t3.log")
	f.state = filepath.Join(f.home, ".farstar", "t3")
	// Only the fake t3 may be found.
	var path []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == f.fakeBin || (dir != "" && !exists(filepath.Join(dir, "t3"))) {
			path = append(path, dir)
		}
	}
	t.Setenv("PATH", strings.Join(path, string(os.PathListSeparator)))
	t.Setenv(envFakeT3Log, f.t3Log)
	t.Setenv(envFakeT3Version, t3Version)
	writeFakeT3(t, f.fakeBin)
	t.Cleanup(f.stopT3)
	return f
}

func (f *t3Fixture) stopT3() {
	// A supervised server belongs to the agent; ask it to stop it.
	tok, _ := f.cp.sign([]string{token.ScopeExec}, time.Minute)
	c := &agentapi.Client{RelayURL: f.cp.relayURL, Sandbox: testSandbox, Token: tok}
	_ = c.StopProcess(context.Background(), t3ProcessName)
	raw, err := os.ReadFile(filepath.Join(f.state, "serve.pid"))
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 1 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func (f *t3Fixture) startT3(t *testing.T, want string, args ...string) (stdout, stderr *lineWriter, cancel context.CancelFunc, exit chan int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stdout, stderr = &lineWriter{}, &lineWriter{}
	exit = make(chan int, 1)
	go func() {
		exit <- Run(ctx, append([]string{"t3"}, args...), strings.NewReader(""), stdout, stderr)
	}()
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(stdout.String(), want) {
		select {
		case code := <-exit:
			t.Fatalf("t3 exited early with %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("t3 did not print %q\nstdout: %s\nstderr: %s", want, stdout.String(), stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	return stdout, stderr, cancel, exit
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestT3JSON(t *testing.T) {
	f := newT3Fixture(t)
	before := f.localState(t)

	stdout, stderr, cancel, exit := f.startT3(t, "\n",
		"--json", "--sandbox", testSandbox, "--dir", f.sandbox, "--port", f.port, "--env", "FARSTAR_TEST_EXTRA=set-by-env", "--preview")
	if strings.Count(stdout.String(), "\n") != 1 {
		t.Fatalf("the ready event is not one line:\n%s", stdout.String())
	}
	ready := decode[t3Ready](t, stdout.String())
	if ready.Event != "ready" || ready.SandboxID != testSandbox || ready.Directory != f.sandbox ||
		ready.Branch != "farstar/main-"+testSandbox || ready.T3Version != t3Version || ready.EnvironmentID != "env-fake-1" ||
		ready.LocalPort != t3StableLocalPort(testSandbox) || ready.URL != fmt.Sprintf("http://127.0.0.1:%d", ready.LocalPort) ||
		(ready.ProcessMode != t3ModeSupervised && ready.ProcessMode != t3ModeDetached) {
		t.Fatalf("ready = %+v\nstderr: %s", ready, stderr.String())
	}
	if !strings.HasPrefix(ready.PairingURL, ready.URL+"/pair#token=") || !strings.HasSuffix(ready.PairingURL, ready.PairingCode) || ready.ExpiresAt == "" {
		t.Errorf("pairing = %q code %q expires %q", ready.PairingURL, ready.PairingCode, ready.ExpiresAt)
	}
	if want := "t3code://pair?pairingUrl=" + url.QueryEscape(ready.PairingURL); ready.AppLink != want {
		t.Errorf("app link = %q, want %q", ready.AppLink, want)
	}
	t.Logf("process mode: %s", ready.ProcessMode)
	// The server answers through the forwarded port.
	if d, status := probeT3(context.Background(), ready.URL); status != http.StatusOK || d.EnvironmentID != "env-fake-1" || d.ServerVersion != t3Version {
		t.Errorf("descriptor through the forward = %d %+v", status, d)
	}
	// It was started in the checkout, bound to loopback, with farstar's home.
	serves := serveCalls(readFakeT3Calls(t, f.t3Log))
	if len(serves) != 1 {
		t.Fatalf("serve calls = %+v", serves)
	}
	want := []string{"serve", "--host", "127.0.0.1", "--port", f.port, "--base-dir", filepath.Join(f.home, ".t3"), "--no-browser"}
	if got := serves[0]; strings.Join(got.Args, " ") != strings.Join(want, " ") || got.Cwd != f.sandbox || got.NoBrowser != "1" || got.Extra != "set-by-env" {
		t.Errorf("serve call = %+v", got)
	}

	var added bool
	for _, c := range readFakeT3Calls(t, f.t3Log) {
		if strings.Join(c.Args, " ") == "project add --base-dir "+filepath.Join(f.home, ".t3")+" --title project "+f.sandbox {
			added = true
		}
	}
	if !added {
		t.Errorf("the checkout was not added as a project: %+v", readFakeT3Calls(t, f.t3Log))
	}

	// The preview link sets the relay's cookie, keeps T3 Code's fragment,
	// and the cookie then carries the browser to the server.
	if !strings.Contains(ready.PreviewPairingURL, "#token=") {
		t.Fatalf("preview link = %q", ready.PreviewPairingURL)
	}
	checkPreviewLink(t, f.cp.relayURL, ready.PreviewPairingURL)

	// Work done in the sandbox, then the interrupt.
	writeFile(t, filepath.Join(f.sandbox, "agent.txt"), "agent\n")
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Fatalf("exit code = %d\nstderr: %s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout is not two JSON lines:\n%s", stdout.String())
	}
	if strings.Contains(lines[1], `"session"`) || strings.Contains(lines[1], `"detached"`) {
		t.Errorf("the t3 exit event carries opencode-only fields: %s", lines[1])
	}
	done := decode[opencodeExit](t, lines[1])
	if done.Event != "exit" || done.Branch != ready.Branch || done.Commits != 1 || !done.CommittedUncommitted || done.Deleted {
		t.Errorf("exit = %+v", done)
	}
	if got := mustGit(t, f.repo, "show", done.Branch+":agent.txt"); got != "agent" {
		t.Errorf("%s:agent.txt = %q", done.Branch, got)
	}
	if after := f.localState(t); after != before {
		t.Error("the local repository changed")
	}
	f.cp.mu.Lock()
	if len(f.cp.created) != 0 || len(f.cp.deleted) != 0 {
		t.Errorf("created %d, deleted %v with --sandbox", len(f.cp.created), f.cp.deleted)
	}
	f.cp.mu.Unlock()

	// The server outlived the command; a second run finds it, starts no
	// other, and forwards the same local port.
	if _, status := probeT3(context.Background(), "http://127.0.0.1:"+f.port); status != http.StatusOK {
		t.Fatalf("the server did not survive: status %d", status)
	}
	out2, _, cancel2, exit2 := f.startT3(t, "Forwarding until interrupted", "--sandbox", testSandbox, "--port", f.port)
	for _, want := range []string{"Sandbox:      " + testSandbox, "Directory:    " + f.sandbox, ready.URL + "/pair#token=", "t3code://pair?pairingUrl=", "Add environment"} {
		if !strings.Contains(out2.String(), want) {
			t.Errorf("second run output lacks %q:\n%s", want, out2.String())
		}
	}
	if n := len(serveCalls(readFakeT3Calls(t, f.t3Log))); n != 1 {
		t.Errorf("a second server was started: %d serve calls", n)
	}

	// t3 pair mints a fresh link for the same local port while it runs.
	pair := decode[t3PairResult](t, f.ok("", "t3", "pair", testSandbox, "--json", "--ttl", "5m"))
	if pair.URL != ready.URL || !strings.HasPrefix(pair.PairingURL, ready.URL+"/pair#token=") || pair.PairingCode == ready.PairingCode {
		t.Errorf("t3 pair = %+v", pair)
	}
	// t3 pull brings work back without ending anything.
	writeFile(t, filepath.Join(f.sandbox, "more.txt"), "more\n")
	pulled := decode[opencodeExit](t, f.ok("", "t3", "pull", testSandbox, "--json"))
	if pulled.Branch == "" || pulled.Commits < 1 {
		t.Errorf("t3 pull = %+v", pulled)
	}
	if got := mustGit(t, f.repo, "show", pulled.Branch+":more.txt"); got != "more" {
		t.Errorf("%s:more.txt = %q", pulled.Branch, got)
	}
	if _, status := probeT3(context.Background(), ready.URL); status != http.StatusOK {
		t.Errorf("the forward stopped after t3 pull: %d", status)
	}
	cancel2()
	if code := waitExit(t, exit2); code != 0 {
		t.Errorf("second run exit code = %d", code)
	}
	if !strings.Contains(out2.String(), "was kept and T3 Code keeps running") {
		t.Errorf("second run output:\n%s", out2.String())
	}
}

// checkPreviewLink follows a preview pairing link the way a browser does,
// against the relay, with the preview hostname in the Host header.
func checkPreviewLink(t *testing.T, relayURL, link string) {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/pair" || u.Query().Get("farstar_token") == "" || !strings.HasPrefix(u.Fragment, "token=") {
		t.Fatalf("preview link = %s", link)
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, relayURL+u.RequestURI(), nil)
	req.Host = u.Host
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// No fragment in Location: the browser keeps the one it has, which
	// holds T3 Code's pairing token.
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/pair" {
		t.Fatalf("preview link: %d, Location %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("preview cookies = %v", cookies)
	}
	req, _ = http.NewRequest(http.MethodGet, relayURL+"/.well-known/t3/environment", nil)
	req.Host = u.Host
	req.AddCookie(cookies[0])
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var d t3Descriptor
	_ = json.NewDecoder(resp.Body).Decode(&d)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || d.EnvironmentID != "env-fake-1" {
		t.Errorf("descriptor through the preview = %d %+v", resp.StatusCode, d)
	}
	// What T3 Code's own clients send instead of the cookie: their bearer
	// token. The relay takes it for a Farstar token and refuses it, which is
	// why the apps cannot use the preview route (see docs/t3code.md).
	req, _ = http.NewRequest(http.MethodGet, relayURL+"/.well-known/t3/environment", nil)
	req.Host = u.Host
	req.AddCookie(cookies[0])
	req.Header.Set("Authorization", "Bearer t3-session-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a T3 bearer token on the preview host got %d; if the relay now passes it through, update docs/t3code.md", resp.StatusCode)
	}
}

func TestT3CreatesAndDeletes(t *testing.T) {
	f := newT3Fixture(t)
	stdout, stderr, cancel, exit := f.startT3(t, "Forwarding until interrupted", "--dir", f.sandbox, "--port", f.port, "--local-port", freePort(t), "--clean")
	if !strings.Contains(stderr.String(), "T3 Code "+t3Version+" is already in the sandbox at "+filepath.Join(f.fakeBin, "t3")) {
		t.Errorf("install skip not reported:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "committed state only (--clean)") {
		t.Errorf("--clean not honoured:\n%s", stderr.String())
	}
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Fatalf("exit code = %d\nstderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "no new work") || !strings.Contains(stdout.String(), "Deleted sandbox "+testSandbox) {
		t.Errorf("stdout:\n%s", stdout.String())
	}
	f.cp.mu.Lock()
	defer f.cp.mu.Unlock()
	if len(f.cp.created) != 1 || len(f.cp.deleted) != 1 {
		t.Fatalf("created %d, deleted %v", len(f.cp.created), f.cp.deleted)
	}
	if got := f.cp.created[0].GetLabels()["farstar.app"]; got != "t3" {
		t.Errorf("label farstar.app = %q", got)
	}
}

func TestT3ServerFails(t *testing.T) {
	f := newT3Fixture(t)
	t.Setenv(envFakeT3Fail, "serve")
	prev := t3StartTimeout
	t3StartTimeout = 5 * time.Second
	t.Cleanup(func() { t3StartTimeout = prev })
	code, _, stderr := f.run("", "t3", "--sandbox", testSandbox, "--dir", f.sandbox, "--port", f.port, "--local-port", freePort(t))
	if code != 1 || !strings.Contains(stderr, "T3 Code's server in sandbox "+testSandbox) || !strings.Contains(stderr, "cannot open the database") {
		t.Errorf("code = %d, stderr = %s", code, stderr)
	}
}

func TestT3Usage(t *testing.T) {
	f := newT3Fixture(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"t3", "--sandbox", testSandbox, "--image", "x"}, "--image only applies to a new sandbox"},
		{[]string{"t3", "--sandbox", testSandbox, "--secret", "x"}, "--secret only applies to a new sandbox"},
		{[]string{"t3", "--dir", "relative"}, "--dir must be an absolute path"},
		{[]string{"t3", "--agent", "claude"}, "only opencode can be installed"},
		{[]string{"t3", "--pair-ttl", "10s"}, "--pair-ttl must be at least 1m"},
		{[]string{"t3", "extra"}, "unexpected argument"},
		{[]string{"t3", "--port", "0"}, "must be port numbers"},
		{[]string{"t3", "pair"}, "argument"},
	} {
		code, stdout, stderr := f.run("", tc.args...)
		if code != exitUsage || stdout != "" || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", tc.args, code, stdout, stderr)
		}
	}
	// A sandbox without a T3 environment.
	code, _, stderr := f.run("", "t3", "pair", testSandbox, "--json")
	if code != 1 || !strings.Contains(stderr, `"code": "not_found"`) || !strings.Contains(stderr, "farstar t3 --sandbox") {
		t.Errorf("t3 pair without an environment: code=%d stderr=%q", code, stderr)
	}
	f.cp.mu.Lock()
	defer f.cp.mu.Unlock()
	if len(f.cp.created) != 0 {
		t.Errorf("a sandbox was created: %d", len(f.cp.created))
	}
}

func TestT3StableLocalPort(t *testing.T) {
	a, b := t3StableLocalPort("sbxaaaaaa"), t3StableLocalPort("sbxbbbbbb")
	if a != t3StableLocalPort("sbxaaaaaa") || a < t3LocalPortBase || a >= t3LocalPortBase+t3LocalPortRange || b < t3LocalPortBase || b >= t3LocalPortBase+t3LocalPortRange {
		t.Errorf("ports %d, %d", a, b)
	}
	if got := ttlString(15 * time.Minute); got != "15m" {
		t.Errorf("ttl = %q", got)
	}
	if got := ttlString(2 * time.Hour); got != "2h" {
		t.Errorf("ttl = %q", got)
	}
	if got := t3PairURL("http://127.0.0.1:1/", "a+b"); got != "http://127.0.0.1:1/pair#token=a%2Bb" {
		t.Errorf("pair URL = %q", got)
	}
}

// TestT3Install covers a sandbox without T3 Code at the pinned version. On
// Linux the release archive is installed from a test server, by the sandbox
// itself and by upload; elsewhere the sandbox is refused.
func TestT3Install(t *testing.T) {
	f := newT3Fixture(t)
	t.Setenv(envFakeT3Version, "0.0.1") // what is on PATH is too old

	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "t3-" + t3Version + "-linux/", Typeflag: tar.TypeDir, Mode: 0o755})
	script := "#!/bin/sh\necho 't3 v" + t3Version + "'\n"
	_ = tw.WriteHeader(&tar.Header{Name: "t3-" + t3Version + "-linux/t3", Mode: 0o755, Size: int64(len(script))})
	_, _ = tw.Write([]byte(script))
	_ = tw.Close()
	_ = gz.Close()
	sum := sha256.Sum256(archive.Bytes())
	prevSums, prevURL := t3SHA256, t3ReleaseURL
	t3SHA256 = map[string]string{}
	for name := range prevSums {
		t3SHA256[name] = hex.EncodeToString(sum[:])
	}
	sandboxMayDownload := true
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v"+t3Version+"/t3-"+t3Version+"-linux-") {
			http.NotFound(w, r)
			return
		}
		if !sandboxMayDownload && strings.HasPrefix(r.UserAgent(), "curl") {
			http.Error(w, "blocked", http.StatusForbidden)
			return
		}
		_, _ = w.Write(archive.Bytes())
	}))
	t3ReleaseURL = releases.URL
	t.Cleanup(func() {
		releases.Close()
		t3SHA256, t3ReleaseURL = prevSums, prevURL
	})

	s := f.session(t, opencodeOptions{})
	ctx := context.Background()
	t3Home := filepath.Join(f.home, ".t3")
	var said []string
	say := func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }

	if runtime.GOOS != "linux" {
		_, _, err := s.sess.ensureT3(ctx, s.facts, t3Home, false, say)
		if err == nil || !strings.Contains(err.Error(), "can only be installed in a Linux sandbox") {
			t.Fatalf("install in a %s sandbox: %v", runtime.GOOS, err)
		}
		return
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	want := filepath.Join(t3Home, "runtime", "versions", t3Version, "t3")
	bin, installed, err := s.sess.ensureT3(ctx, s.facts, t3Home, false, say)
	if err != nil || !installed || bin != want {
		t.Fatalf("install = %q, %v, %v (%q)", bin, installed, err, said)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(filepath.Dir(want), ".install-complete"))); got != t3Version {
		t.Errorf(".install-complete = %q", got)
	}
	if bin, installed, err = s.sess.ensureT3(ctx, s.facts, t3Home, false, say); err != nil || installed || bin != want {
		t.Fatalf("second ensure = %q, %v, %v", bin, installed, err)
	}
	// A sandbox that cannot download gets the archive uploaded.
	if err := os.RemoveAll(filepath.Dir(want)); err != nil {
		t.Fatal(err)
	}
	sandboxMayDownload = false
	said = nil
	if bin, installed, err = s.sess.ensureT3(ctx, s.facts, t3Home, false, say); err != nil || !installed || bin != want {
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
	for name := range t3SHA256 {
		t3SHA256[name] = strings.Repeat("0", 64)
	}
	if _, _, err = s.sess.ensureT3(ctx, s.facts, t3Home, false, say); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("a bad checksum was accepted: %v", err)
	}
	if exists(want) {
		t.Error("an archive with a bad checksum was installed")
	}
}

// fakeCloudflared serves a cloudflared "release" and points farstar at it.
func fakeCloudflared(t *testing.T) {
	t.Helper()
	bin := []byte("#!/bin/sh\necho 'cloudflared version " + cloudflaredVersion + " (built 2026-10-30)'\n")
	sum := sha256.Sum256(bin)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/"+cloudflaredVersion+"/cloudflared-linux-") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(bin)
	}))
	prevURL, prevSums := cloudflaredReleaseURL, cloudflaredSHA256
	cloudflaredReleaseURL = srv.URL
	cloudflaredSHA256 = map[string]string{"x64": hex.EncodeToString(sum[:]), "arm64": hex.EncodeToString(sum[:])}
	t.Cleanup(func() {
		srv.Close()
		cloudflaredReleaseURL, cloudflaredSHA256 = prevURL, prevSums
	})
}

func t3Calls(t *testing.T, log, prefix string) int {
	n := 0
	for _, c := range readFakeT3Calls(t, log) {
		if strings.HasPrefix(strings.Join(c.Args, " "), prefix) {
			n++
		}
	}
	return n
}

func TestT3Connect(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	f := newT3Fixture(t)
	fakeCloudflared(t)

	stdout, stderr, cancel, exit := f.startT3(t, `"event":"ready"`,
		"--json", "--connect", "--dir", f.sandbox, "--port", f.port, "--local-port", freePort(t))
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("want sign-in, connected and ready events, got:\n%s\nstderr: %s", stdout.String(), stderr.String())
	}
	si := decode[t3SignIn](t, lines[0])
	if si.Event != "connect_sign_in" || si.URL != "https://clerk.t3.codes/oauth/device?user_code=ABCD-EFGH" || si.Code != "ABCD-EFGH" ||
		si.ExpiresIn != 10 || !strings.Contains(si.Notice, "stored in the sandbox") || !strings.Contains(si.Notice, "host limit") {
		t.Errorf("sign-in event = %+v", si)
	}
	conn := decode[t3Connected](t, lines[1])
	if conn.Event != "connected" || conn.Identity != "tester@example.test" || conn.Reachable != "reachable" {
		t.Errorf("connected event = %+v", conn)
	}
	if ready := decode[t3Ready](t, lines[2]); ready.Event != "ready" {
		t.Errorf("ready = %+v", ready)
	}
	// cloudflared went where T3 Code looks for its managed copy, and the
	// server was started again after the sign-in.
	arch := "x64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64"
	}
	if !exists(filepath.Join(f.home, ".t3", "tools", "cloudflared", cloudflaredVersion, "linux-"+arch, "cloudflared")) {
		t.Error("cloudflared was not installed at the managed path")
	}
	if n := t3Calls(t, f.t3Log, "serve "); n != 2 {
		t.Errorf("serve calls = %d, want 2 (start and restart)", n)
	}
	if n := t3Calls(t, f.t3Log, "connect link --headless --base-dir "+filepath.Join(f.home, ".t3")); n != 1 {
		t.Errorf("connect link calls = %d", n)
	}

	// Ending the session deletes the sandbox, and disconnects it first.
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Fatalf("exit code = %d\nstderr: %s", code, stderr.String())
	}
	if n := t3Calls(t, f.t3Log, "connect logout --base-dir "); n != 1 {
		t.Errorf("connect logout calls = %d, want 1 before the delete", n)
	}
	f.cp.mu.Lock()
	defer f.cp.mu.Unlock()
	if len(f.cp.deleted) != 1 {
		t.Errorf("deleted = %v", f.cp.deleted)
	}
}

func TestT3ConnectCommands(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	f := newT3Fixture(t)
	fakeCloudflared(t)
	// --connect with an egress allowlist adds T3 Connect's hosts.
	stdout, stderr, cancel, exit := f.startT3(t, "Forwarding until interrupted",
		"--keep", "--secret", "anthropic", "--allow-host", "registry.npmjs.org", "--dir", f.sandbox, "--port", f.port, "--local-port", freePort(t))
	_ = stdout
	if strings.Contains(stderr.String(), "T3 Connect") {
		t.Errorf("T3 Connect mentioned without --connect:\n%s", stderr.String())
	}
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Fatalf("exit code = %d\nstderr: %s", code, stderr.String())
	}
	f.cp.mu.Lock()
	hosts := f.cp.created[0].GetAllowedHosts()
	f.cp.mu.Unlock()
	if strings.Join(hosts, ",") != "registry.npmjs.org" {
		t.Errorf("without --connect: allowed hosts = %v", hosts)
	}

	// t3 connect on the kept, running environment.
	code, out, errOut := f.run("", "t3", "connect", testSandbox)
	if code != 0 || !strings.Contains(errOut, "Code: ABCD-EFGH") || !strings.Contains(errOut, "stored IN THE SANDBOX") ||
		!strings.Contains(errOut, "host limit") || !strings.Contains(errOut, "linked to your T3 account as tester@example.test") {
		t.Fatalf("t3 connect: code=%d stdout=%q stderr=%s", code, out, errOut)
	}
	// A sign-in that does not complete fails with T3 Code's words.
	t.Setenv(envFakeT3Fail, "connect")
	code, _, errOut = f.run("", "t3", "connect", testSandbox)
	if code != 1 || !strings.Contains(errOut, "did not complete") || !strings.Contains(errOut, "The sign-in expired") {
		t.Errorf("failed sign-in: code=%d stderr=%s", code, errOut)
	}
	t.Setenv(envFakeT3Fail, "")
	// A sandbox behind the egress proxy must allow T3 Connect's hosts.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	code, _, errOut = f.run("", "t3", "connect", testSandbox)
	if code != 1 || !strings.Contains(errOut, "relay.t3.codes, clerk.t3.codes") || !strings.Contains(errOut, "--connect") {
		t.Errorf("proxied sandbox without the hosts: code=%d stderr=%s", code, errOut)
	}
	f.cp.mu.Lock()
	f.cp.allowedHosts = append([]string{"registry.npmjs.org"}, t3ConnectHosts...)
	f.cp.mu.Unlock()
	code, _, errOut = f.run("", "t3", "connect", testSandbox)
	if code != 0 || !strings.Contains(errOut, "7844") {
		t.Errorf("proxied sandbox with the hosts: code=%d stderr=%s", code, errOut)
	}
	t.Setenv("HTTPS_PROXY", "")
	// t3 disconnect.
	res := decode[struct {
		Disconnected bool `json:"disconnected"`
	}](t, f.ok("", "t3", "disconnect", testSandbox, "--json"))
	if !res.Disconnected || t3Calls(t, f.t3Log, "connect logout") != 1 {
		t.Errorf("disconnect = %+v", res)
	}

	// A new sandbox with --connect and an allowlist gets T3 Connect's hosts.
	stdout2, stderr2, cancel2, exit2 := f.startT3(t, "Forwarding until interrupted",
		"--keep", "--connect", "--secret", "anthropic", "--allow-host", "registry.npmjs.org", "--dir", f.sandbox, "--port", f.port, "--local-port", freePort(t))
	_ = stdout2
	cancel2()
	waitExit(t, exit2)
	f.cp.mu.Lock()
	hosts = f.cp.created[len(f.cp.created)-1].GetAllowedHosts()
	f.cp.mu.Unlock()
	if strings.Join(hosts, ",") != "registry.npmjs.org,relay.t3.codes,clerk.t3.codes" {
		t.Errorf("with --connect: allowed hosts = %v", hosts)
	}
	if e := stderr2.String(); !strings.Contains(e, "added allowed hosts relay.t3.codes, clerk.t3.codes") || !strings.Contains(e, "7844") {
		t.Errorf("stderr:\n%s", e)
	}
}

// fakePublicPorts implements PublicPortService in memory. It is served in
// front of the harness's control plane, which does not have it.
type fakePublicPorts struct {
	mu          sync.Mutex
	ports       map[string]*farstarv1.PublicPort // "sandbox/port"
	unpublished []string
}

func (f *fakePublicPorts) PublishPort(_ context.Context, req *connect.Request[farstarv1.PublishPortRequest]) (*connect.Response[farstarv1.PublishPortResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := fmt.Sprintf("%s/%d", req.Msg.GetSandboxId(), req.Msg.GetPort())
	p, ok := f.ports[k]
	if !ok {
		label := "pp" + strings.Repeat(string(rune('a'+len(f.ports))), 26)
		p = &farstarv1.PublicPort{SandboxId: req.Msg.GetSandboxId(), Port: req.Msg.GetPort(), Label: label, Url: "https://" + label + "." + testPreviewDomain}
		f.ports[k] = p
	}
	return connect.NewResponse(&farstarv1.PublishPortResponse{PublicPort: p}), nil
}

func (f *fakePublicPorts) ListPublicPorts(_ context.Context, req *connect.Request[farstarv1.ListPublicPortsRequest]) (*connect.Response[farstarv1.ListPublicPortsResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &farstarv1.ListPublicPortsResponse{}
	for _, p := range f.ports {
		if req.Msg.GetSandboxId() == "" || p.SandboxId == req.Msg.GetSandboxId() {
			out.PublicPorts = append(out.PublicPorts, p)
		}
	}
	return connect.NewResponse(out), nil
}

func (f *fakePublicPorts) UnpublishPort(_ context.Context, req *connect.Request[farstarv1.UnpublishPortRequest]) (*connect.Response[farstarv1.UnpublishPortResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := fmt.Sprintf("%s/%d", req.Msg.GetSandboxId(), req.Msg.GetPort())
	if _, ok := f.ports[k]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("port %d is not public", req.Msg.GetPort()))
	}
	delete(f.ports, k)
	f.unpublished = append(f.unpublished, k)
	return connect.NewResponse(&farstarv1.UnpublishPortResponse{}), nil
}

// withPublicPorts serves fakePublicPorts beside the harness's API.
func withPublicPorts(t *testing.T, h *harness) *fakePublicPorts {
	t.Helper()
	fp := &fakePublicPorts{ports: map[string]*farstarv1.PublicPort{}}
	target, _ := url.Parse(h.apiURL)
	mux := http.NewServeMux()
	path, handler := farstarv1connect.NewPublicPortServiceHandler(fp)
	mux.Handle(path, handler)
	mux.Handle("/", httputil.NewSingleHostReverseProxy(target))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv(envAPIURL, srv.URL)
	return fp
}

func TestT3Public(t *testing.T) {
	f := newT3Fixture(t)
	fp := withPublicPorts(t, f.harness)
	stdout, stderr, cancel, exit := f.startT3(t, "\n",
		"--json", "--public", "--dir", f.sandbox, "--port", f.port, "--local-port", freePort(t))
	ready := decode[t3Ready](t, stdout.String())
	pub := ready.Public
	if pub == nil {
		t.Fatalf("no public links: %s\nstderr: %s", stdout.String(), stderr.String())
	}
	origin := "https://pp" + strings.Repeat("a", 26) + "." + testPreviewDomain
	if pub.URL != origin || pub.PairingURL != origin+"/pair#token="+pub.PairingCode || pub.PairingCode == ready.PairingCode {
		t.Errorf("public = %+v (local code %s)", pub, ready.PairingCode)
	}
	wantHosted := "https://app.t3.codes/pair?host=" + url.QueryEscape(origin) + "&label=Farstar+" + testSandbox + "#token=" + pub.PairingCode
	if pub.HostedPairingURL != wantHosted {
		t.Errorf("hosted link\n got %s\nwant %s", pub.HostedPairingURL, wantHosted)
	}
	if pub.AppLink != "t3code://pair?pairingUrl="+url.QueryEscape(pub.PairingURL) {
		t.Errorf("app link = %s", pub.AppLink)
	}
	// The pairing code was minted for the public origin.
	if n := t3Calls(t, f.t3Log, "auth pairing create --base-dir "+filepath.Join(f.home, ".t3")+" --base-url "+origin); n != 1 {
		t.Errorf("pairing codes for the public origin: %d", n)
	}
	if len(fp.ports) != 1 || fp.ports[testSandbox+"/"+f.port] == nil {
		t.Errorf("published = %v", fp.ports)
	}

	// t3 pair mints for both routes.
	pair := decode[t3PairResult](t, f.ok("", "t3", "pair", testSandbox, "--json"))
	if pair.Public == nil || pair.Public.URL != origin || pair.Public.PairingCode == pub.PairingCode {
		t.Errorf("t3 pair public = %+v", pair.Public)
	}
	// ports list shows it.
	if out := f.ok("", "ports", "list", testSandbox); !strings.Contains(out, origin) || !strings.Contains(out, f.port) {
		t.Errorf("ports list:\n%s", out)
	}

	// Ending the session unpublishes before deleting.
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Fatalf("exit code = %d\nstderr: %s", code, stderr.String())
	}
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if len(fp.unpublished) != 1 || len(fp.ports) != 0 {
		t.Errorf("unpublished = %v, left = %v", fp.unpublished, fp.ports)
	}
}

func TestPortsCommands(t *testing.T) {
	h := newHarness(t)
	fp := withPublicPorts(t, h)
	out := h.ok("", "ports", "publish", testSandbox, "8080")
	if !strings.HasPrefix(out, "https://pp") {
		t.Errorf("publish: %q", out)
	}
	_, _, errOut := h.run("", "ports", "publish", testSandbox, "8080")
	if !strings.Contains(errOut, "anyone with this URL") {
		t.Errorf("no warning: %q", errOut)
	}
	list := decode[[]publicPortResult](t, h.ok("", "ports", "ls", "--json"))
	if len(list) != 1 || list[0].Port != 8080 || list[0].URL != strings.TrimSpace(out) {
		t.Errorf("list = %+v", list)
	}
	h.ok("", "ports", "rm", testSandbox, "8080")
	if code, _, errOut := h.run("", "ports", "unpublish", testSandbox, "8080", "--json"); code != 1 || !strings.Contains(errOut, "not_found") {
		t.Errorf("unpublish twice: %d %s", code, errOut)
	}
	if code, _, _ := h.run("", "ports", "publish", testSandbox, "http"); code != exitUsage {
		t.Errorf("bad port: %d", code)
	}
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if len(fp.unpublished) != 1 {
		t.Errorf("unpublished = %v", fp.unpublished)
	}
}

func TestT3PublicUnpublishedElsewhere(t *testing.T) {
	f := newT3Fixture(t)
	fp := withPublicPorts(t, f.harness)
	_, stderr, cancel, exit := f.startT3(t, "Forwarding until interrupted",
		"--public", "--keep", "--sandbox", testSandbox, "--dir", f.sandbox, "--port", f.port, "--local-port", freePort(t))
	// Revoked with 'farstar ports unpublish' while the session runs.
	f.ok("", "ports", "unpublish", testSandbox, f.port)
	pair := decode[t3PairResult](t, f.ok("", "t3", "pair", testSandbox, "--json"))
	if pair.Public != nil {
		t.Errorf("t3 pair minted a link for a revoked hostname: %+v", pair.Public)
	}
	cancel()
	if code := waitExit(t, exit); code != 0 {
		t.Fatalf("exit code = %d\nstderr: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "could not unpublish") {
		t.Errorf("stderr: %s", stderr.String())
	}
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if len(fp.ports) != 0 {
		t.Errorf("ports = %v", fp.ports)
	}
}
