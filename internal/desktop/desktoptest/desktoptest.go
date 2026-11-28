// Package desktoptest provides stand-ins for the voxl and Xvfb programs, so
// the desktop stack can be tested on machines that have neither.
//
// The stand-ins are the test binary itself, started again through small
// launcher scripts. A test package that uses Install must call Main first
// thing in its TestMain.
package desktoptest

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	envRole  = "FARSTAR_DESKTOP_FAKE"
	envState = "FARSTAR_DESKTOP_FAKE_STATE"
)

// Main runs a stand-in program and exits when the process was started
// through one of Install's launchers. Otherwise it returns at once.
func Main() {
	role := os.Getenv(envRole)
	if role == "" {
		return
	}
	state := os.Getenv(envState)
	switch role {
	case "voxl":
		runVoxl(state, os.Args[1:])
	case "xvfb":
		runXvfb(state, os.Args[1:])
	default:
		record(state, Event{Kind: "start", Program: role, Args: os.Args[1:], Display: os.Getenv("DISPLAY")})
		waitForSignal()
	}
	os.Exit(0)
}

// Event is one line of a stand-in's log.
type Event struct {
	// Kind is "start", "http" or "ws".
	Kind string `json:"kind"`
	// Program is "voxl", "xvfb" or "wm".
	Program string   `json:"program,omitempty"`
	PID     int      `json:"pid,omitempty"`
	Args    []string `json:"args,omitempty"`
	Display string   `json:"display,omitempty"`
	// Password is the VOXL_PASSWORD the fake voxl was started with.
	Password string `json:"password,omitempty"`

	// Fields of an "http" event: one request the fake voxl received.
	Method string      `json:"method,omitempty"`
	Path   string      `json:"path,omitempty"`
	Query  string      `json:"query,omitempty"`
	Host   string      `json:"host,omitempty"`
	Header http.Header `json:"header,omitempty"`
	// Status is 200 for a request voxl let in, else its refusal.
	Status int `json:"status,omitempty"`

	// Fields of a "ws" event: one message a viewer sent.
	Binary bool   `json:"binary,omitempty"`
	Data   string `json:"data,omitempty"`
}

var recordMu sync.Mutex

func record(state string, ev Event) {
	recordMu.Lock()
	defer recordMu.Unlock()
	if ev.Kind == "start" {
		ev.PID = os.Getpid()
	}
	f, err := os.OpenFile(filepath.Join(state, "events.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	line, _ := json.Marshal(ev)
	_, _ = f.Write(append(line, '\n'))
}

func waitForSignal() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	<-ch
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func runXvfb(state string, args []string) {
	if exists(filepath.Join(state, "xvfb-fail")) {
		fmt.Fprintln(os.Stderr, "fake Xvfb: cannot establish any listening sockets")
		os.Exit(1)
	}
	record(state, Event{Kind: "start", Program: "xvfb", Args: args})
	for i, a := range args {
		if a == "-displayfd" && i+1 < len(args) {
			fd, _ := strconv.Atoi(args[i+1])
			f := os.NewFile(uintptr(fd), "displayfd")
			fmt.Fprintln(f, "99")
			f.Close()
		}
	}
	waitForSignal()
}

func flagValue(args []string, name string) string {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
			return v
		}
	}
	return ""
}

// runVoxl imitates the parts of voxl the agent relies on: the loopback
// listener, the password, the host and origin checks, the page with its
// relative URLs, and the socket's hello and commands.
func runVoxl(state string, args []string) {
	if exists(filepath.Join(state, "voxl-fail")) {
		fmt.Fprintln(os.Stderr, "fake voxl: video init failed: cannot open display, password is "+os.Getenv("VOXL_PASSWORD"))
		os.Exit(1)
	}
	if exists(filepath.Join(state, "voxl-escape")) {
		// A descendant that leaves the process group, as daemons do.
		child := exec.Command("sleep", "600")
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err == nil {
			_ = os.WriteFile(filepath.Join(state, "voxl-escape.pid"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
	}
	if exists(filepath.Join(state, "voxl-child")) {
		// A descendant that would outlive voxl unless its group is killed.
		child := exec.Command("sleep", "600")
		if err := child.Start(); err == nil {
			_ = os.WriteFile(filepath.Join(state, "voxl-child.pid"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
	}
	password := os.Getenv("VOXL_PASSWORD")
	addr := net.JoinHostPort(flagValue(args, "addr"), flagValue(args, "port"))
	readOnly := flagValue(args, "read-only") == "true"

	mux := http.NewServeMux()
	text := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }
	}
	mux.HandleFunc("GET /{$}", text(`<!doctype html><title>fake voxl</title><script src="client.js"></script>`))
	mux.HandleFunc("GET /client.js", text(`new WebSocket(new URL('ws', location.href))`))
	mux.HandleFunc("GET /healthz", text("ok"))
	mux.HandleFunc("GET /screenshot", text("PNG"))
	mux.HandleFunc("GET /stats", text(`{"clients":[]}`))
	mux.HandleFunc("GET /files/list", text(`[]`))
	mux.HandleFunc("POST /record/start", text(`{"id":1}`))
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		hello := fmt.Sprintf(`{"t":"hello","w":1280,"h":800,"audio":false,"mic":true,"files":{"upload":true,"download":true,"dir":"Downloads"},"readOnly":%t}`, readOnly)
		_ = c.Write(ctx, websocket.MessageText, []byte(hello))
		_ = c.Write(ctx, websocket.MessageBinary, []byte{0x01, 0, 0, 0, 0, 1})
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				record(state, Event{Kind: "ws", Binary: true, Data: strconv.Itoa(len(data))})
				_ = c.Write(ctx, websocket.MessageText, []byte("gotbin:"+strconv.Itoa(len(data))))
				continue
			}
			record(state, Event{Kind: "ws", Data: string(data)})
			_ = c.Write(ctx, websocket.MessageText, []byte("got:"+string(data)))
		}
	})

	public := map[string]bool{"/client.js": true, "/healthz": true}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Like voxl: only answer for an address, only its own page, and
		// only with the password.
		status, why := http.StatusOK, ""
		host, _, _ := net.SplitHostPort(r.Host)
		origin := r.Header.Get("Origin")
		switch {
		case net.ParseIP(host) == nil && host != "localhost":
			status, why = http.StatusForbidden, "voxl doesn't answer for the host "+host
		case origin != "" && origin != "http://"+r.Host:
			status, why = http.StatusForbidden, "voxl only takes requests from its own page"
		case !public[r.URL.Path] && r.Header.Get("Authorization") != "Bearer "+password && r.URL.Query().Get("token") != password:
			status, why = http.StatusUnauthorized, "voxl needs its password"
			w.Header().Set("WWW-Authenticate", `Basic realm="voxl", charset="UTF-8"`)
		}
		// Logged before it is served, so a socket shows up while it is open.
		if r.URL.Path != "/healthz" {
			record(state, Event{Kind: "http", Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Host: r.Host, Header: r.Header.Clone(), Status: status})
		}
		if status != http.StatusOK {
			http.Error(w, why, status)
			return
		}
		mux.ServeHTTP(w, r)
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake voxl: bind:", err)
		os.Exit(1)
	}
	record(state, Event{Kind: "start", Program: "voxl", Args: args, Display: os.Getenv("DISPLAY"), Password: password})
	go func() { _ = http.Serve(ln, handler) }()
	waitForSignal()
}

// Fakes is an installed set of stand-in programs.
type Fakes struct {
	// Voxl, Xvfb and WM are the launchers' paths.
	Voxl string
	Xvfb string
	WM   string
	dir  string
}

// Install writes launchers for the stand-in programs into a new directory.
func Install(t testing.TB) *Fakes {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f := &Fakes{dir: dir}
	launcher := func(role string) string {
		path := filepath.Join(dir, role)
		script := fmt.Sprintf("#!/bin/sh\n%s=%s %s=%s exec %s \"$@\"\n", envRole, role, envState, shellQuote(dir), shellQuote(self))
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	f.Voxl, f.Xvfb, f.WM = launcher("voxl"), launcher("xvfb"), launcher("wm")
	return f
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Setenv points the agent's desktop configuration at the stand-ins for the
// rest of the test.
func (f *Fakes) Setenv(t testing.TB) {
	t.Helper()
	t.Setenv("FARSTAR_VOXL_PATH", f.Voxl)
	t.Setenv("FARSTAR_XVFB_PATH", f.Xvfb)
	t.Setenv("FARSTAR_DESKTOP_WM", "none")
	t.Setenv("FARSTAR_DESKTOP_DISPLAY", "")
	t.Setenv("FARSTAR_VOXL_ARGS", "")
}

// Set switches a stand-in's behaviour on or off. The switches are
// "voxl-fail" and "xvfb-fail" (exit at once with an error), "voxl-child"
// (voxl leaves a child process behind) and "voxl-escape" (voxl leaves a child
// behind in a session of its own).
func (f *Fakes) Set(t testing.TB, name string, on bool) {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if !on {
		_ = os.Remove(path)
		return
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ChildPID returns the process the "voxl-child" switch left behind.
func (f *Fakes) ChildPID(t testing.TB) int {
	t.Helper()
	return f.pidFile(t, "voxl-child.pid")
}

// EscapedPID returns the process the "voxl-escape" switch left behind.
func (f *Fakes) EscapedPID(t testing.TB) int {
	t.Helper()
	return f.pidFile(t, "voxl-escape.pid")
}

func (f *Fakes) pidFile(t testing.TB, name string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(string(raw))
	return pid
}

// Events returns everything the stand-ins logged so far.
func (f *Fakes) Events(t testing.TB) []Event {
	t.Helper()
	file, err := os.Open(filepath.Join(f.dir, "events.log"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	defer file.Close()
	var out []Event
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var ev Event
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

// Starts returns the start events of one program ("voxl", "xvfb" or "wm").
func (f *Fakes) Starts(t testing.TB, program string) []Event {
	t.Helper()
	var out []Event
	for _, ev := range f.Events(t) {
		if ev.Kind == "start" && ev.Program == program {
			out = append(out, ev)
		}
	}
	return out
}

// WaitFor polls until cond holds, failing the test after ten seconds.
func WaitFor(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Dial opens a WebSocket for a test and closes it when the test ends.
func Dial(ctx context.Context, t testing.TB, url string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err == nil {
		c.SetReadLimit(-1)
		t.Cleanup(func() { _ = c.CloseNow() })
	}
	return c, resp, err
}
