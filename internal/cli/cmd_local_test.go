//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"farstar.sh/farstar/internal/local"
)

const envFakeSSH = "FARSTAR_TEST_FAKE_SSH"

// TestHelperSSH is not a test: it is the fake ssh that writeFakeSSH
// installs. It records every call and implements just enough of ssh: a
// master that "-O check" can find, "-W host:port" stdio forwarding (dialled
// for real, as from the server) and one remote command.
func TestHelperSSH(t *testing.T) {
	if os.Getenv(envFakeSSH) == "" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	os.Exit(fakeSSH(args))
}

func fakeSSH(args []string) int {
	dir := os.Getenv(envFakeSSH)
	f, _ := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(f, strings.Join(args, " "))
	f.Close()
	master := filepath.Join(dir, "master")
	has := func(flag string) int {
		for i, a := range args {
			if a == flag {
				return i
			}
		}
		return -1
	}
	switch {
	case has("-O") >= 0 && args[has("-O")+1] == "check":
		if _, err := os.Stat(master); err != nil {
			return 255
		}
		return 0
	case has("-O") >= 0 && args[has("-O")+1] == "exit":
		os.Remove(master)
		return 0
	case has("-N") >= 0:
		// A real master creates its ControlPath socket.
		for i, a := range args {
			if p, ok := strings.CutPrefix(a, "ControlPath="); ok && i > 0 {
				os.WriteFile(p, nil, 0o600)
			}
		}
		os.WriteFile(master, nil, 0o600)
		return 0
	case has("-W") >= 0:
		conn, err := net.Dial("tcp", args[has("-W")+1])
		if err != nil {
			fmt.Fprintln(os.Stderr, "channel 0: open failed: connect failed:", err)
			return 255
		}
		go func() { io.Copy(conn, os.Stdin); conn.(*net.TCPConn).CloseWrite() }()
		io.Copy(os.Stdout, conn)
		return 0
	default:
		if strings.Contains(args[len(args)-1], "local credentials --json") {
			fmt.Println(os.Getenv("FARSTAR_TEST_SSH_CREDS"))
			return 0
		}
		fmt.Fprintln(os.Stderr, "fake ssh: unexpected", args)
		return 2
	}
}

// writeFakeSSH points sshCommand at a script that runs TestHelperSSH and
// returns the directory where calls are recorded.
func writeFakeSSH(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "ssh")
	body := fmt.Sprintf("#!/bin/sh\nexec %q -test.run='^TestHelperSSH$' -- \"$@\"\n", exe)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envFakeSSH, dir)
	old := sshCommand
	sshCommand = script
	processWideDial = false
	t.Cleanup(func() { sshCommand = old; processWideDial = true })
	return dir
}

func calls(t *testing.T, dir string) string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(dir, "calls"))
	return string(raw)
}

func TestLoginSSH(t *testing.T) {
	h := newHarness(t)
	// Short socket paths: XDG_RUNTIME_DIR is where control sockets go.
	runDir, err := os.MkdirTemp("/tmp", "fss")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runDir) })
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	dir := writeFakeSSH(t)
	creds, _ := json.Marshal(localCredentials{APIURL: h.apiURL, APIKey: testKey, RelayURL: h.cp.relayURL})
	t.Setenv("FARSTAR_TEST_SSH_CREDS", string(creds))
	// The login comes from the saved config, not the environment.
	t.Setenv(envAPIURL, "")
	t.Setenv(envAPIKey, "")

	if code, _, stderr := h.run("", "login", "--ssh", "-oProxyCommand=x"); code != exitUsage {
		t.Fatalf("an option as target: exit %d %s", code, stderr)
	}

	var res sshLoginResult
	if err := json.Unmarshal([]byte(h.ok("", "login", "--ssh", "me@box", "--json")), &res); err != nil || !res.OK || !res.Verified || res.SSH != "me@box" {
		t.Fatalf("login: %+v %v", res, err)
	}
	cfg, err := loadConfig()
	if err != nil || cfg.SSH != "me@box" || cfg.APIKey != testKey || cfg.APIURL != h.apiURL || len(cfg.Tunnel) != 1 || cfg.Tunnel[0] != strings.TrimPrefix(h.cp.relayURL, "http://") {
		t.Fatalf("saved config %+v %v", cfg, err)
	}
	log := calls(t, dir)
	if !strings.Contains(log, "-W "+strings.TrimPrefix(h.apiURL, "http://")+" me@box") {
		t.Errorf("the API was not reached through the tunnel:\n%s", log)
	}
	if strings.Count(log, "-N") != 1 {
		t.Errorf("expected one master connection:\n%s", log)
	}

	who := decode[whoamiResult](t, h.ok("", "whoami", "--json"))
	if who.SSH != "me@box" || who.APIURLSource != "config" {
		t.Errorf("whoami %+v", who)
	}
	// A command in the sandbox goes to the relay through the tunnel, over
	// the same master.
	out := h.ok("", "exec", testSandbox, "--", "echo", "hi")
	if !strings.Contains(out, "hi") {
		t.Errorf("exec through the tunnel: %q", out)
	}
	log = calls(t, dir)
	if !strings.Contains(log, "-W "+strings.TrimPrefix(h.cp.relayURL, "http://")+" me@box") {
		t.Errorf("the relay was not reached through the tunnel:\n%s", log)
	}
	if strings.Count(log, "-N") != 1 {
		t.Errorf("a second command opened another master:\n%s", log)
	}

	h.ok("", "logout")
	if !strings.Contains(calls(t, dir), "-O exit me@box") {
		t.Error("logout did not close the SSH connection")
	}
}

func TestLoginSSHUnreachable(t *testing.T) {
	h := newHarness(t)
	runDir, _ := os.MkdirTemp("/tmp", "fss")
	t.Cleanup(func() { os.RemoveAll(runDir) })
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	writeFakeSSH(t)
	t.Setenv(envAPIURL, "")
	t.Setenv(envAPIKey, "")
	// The server reports an API on a port nothing listens on.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + ln.Addr().String()
	ln.Close()
	creds, _ := json.Marshal(localCredentials{APIURL: dead, APIKey: testKey})
	t.Setenv("FARSTAR_TEST_SSH_CREDS", string(creds))
	if code, _, stderr := h.run("", "login", "--ssh", "me@box"); code == 0 || !strings.Contains(stderr, "nothing was saved") {
		t.Fatalf("login to a dead server: exit %d %s", code, stderr)
	}
	if cfg, _ := loadConfig(); cfg.APIURL != "" {
		t.Errorf("a failed login saved %+v", cfg)
	}
}

func TestSaveLocalLogin(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	st := local.State{ControlPort: 47080, APIKey: "fsk_local"}
	if saved, err := saveLocalLogin(st); err != nil || !saved {
		t.Fatalf("first: %v %v", saved, err)
	}
	cfg, _ := loadConfig()
	if !cfg.Local || cfg.APIURL != "http://127.0.0.1:47080" || cfg.APIKey != "fsk_local" {
		t.Fatalf("saved %+v", cfg)
	}
	if saved, _ := saveLocalLogin(st); saved {
		t.Error("an unchanged login was saved again")
	}
	// A login of the user's own is never replaced.
	if _, err := saveConfig(fileConfig{APIURL: "https://api.example.com", APIKey: "fsk_remote"}); err != nil {
		t.Fatal(err)
	}
	if saved, _ := saveLocalLogin(st); saved {
		t.Error("a remote login was replaced by the local one")
	}
	if cfg, _ := loadConfig(); cfg.APIURL != "https://api.example.com" {
		t.Errorf("config is now %+v", cfg)
	}
}

// TestNoAutoStartWhenRemote: without the hook (as in this test binary) or
// with a remote login, nothing tries to start a local server.
func TestNoAutoStart(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envAPIURL, "")
	t.Setenv(envAPIKey, "")
	a := &app{stderr: io.Discard}
	if got, err := a.autoStartLocal(settings{}); got != nil || err != nil {
		t.Errorf("without LocalServe: %v %v", got, err)
	}
	LocalServe = func(context.Context) error { return nil }
	t.Cleanup(func() { LocalServe = nil })
	if got, err := a.autoStartLocal(settings{ssh: "me@box"}); got != nil || err != nil {
		t.Errorf("with an SSH login: %v %v", got, err)
	}
	t.Setenv(envNoAutoStart, "1")
	if got, err := a.autoStartLocal(settings{}); got != nil || err != nil {
		t.Errorf("with %s: %v %v", envNoAutoStart, got, err)
	}
}

func TestHostPort(t *testing.T) {
	for in, want := range map[string]string{
		"http://127.0.0.1:47080":    "127.0.0.1:47080",
		"https://relay.example.com": "relay.example.com:443",
		"http://172.17.0.1":         "172.17.0.1:80",
		"::bad":                     "",
	} {
		if got := hostPort(in); got != want {
			t.Errorf("hostPort(%q) = %q, want %q", in, got, want)
		}
	}
}
