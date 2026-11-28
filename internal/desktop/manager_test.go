//go:build unix

package desktop_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"farstar.sh/farstar/internal/desktop"
	"farstar.sh/farstar/internal/desktop/desktoptest"
)

func TestMain(m *testing.M) {
	desktoptest.Main()
	os.Exit(m.Run())
}

func newManager(t *testing.T, f *desktoptest.Fakes, mutate func(*desktop.Config)) *desktop.Manager {
	t.Helper()
	cfg := desktop.Config{
		VoxlPath:       f.Voxl,
		XvfbPath:       f.Xvfb,
		WindowManager:  "none",
		StartTimeout:   15 * time.Second,
		StopGrace:      2 * time.Second,
		RestartBackoff: 50 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	m := desktop.New(cfg)
	t.Cleanup(m.Close)
	return m
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitGone(t *testing.T, pids ...int) {
	t.Helper()
	desktoptest.WaitFor(t, "the desktop's processes to exit", func() bool {
		return !slices.ContainsFunc(pids, alive)
	})
}

func pids(t *testing.T, f *desktoptest.Fakes) []int {
	t.Helper()
	var out []int
	for _, ev := range f.Events(t) {
		if ev.Kind == "start" {
			out = append(out, ev.PID)
		}
	}
	return out
}

func TestStartStatusStop(t *testing.T) {
	f := desktoptest.Install(t)
	m := newManager(t, f, nil)

	if st := m.Status(); st.State != desktop.StateStopped {
		t.Fatalf("initial state = %q", st.State)
	}
	if _, err := m.Upstream(); !errors.Is(err, desktop.ErrNotRunning) {
		t.Fatalf("upstream before start: %v", err)
	}

	st, err := m.Start(context.Background(), desktop.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if st.State != desktop.StateRunning || st.Display != ":99" || st.Width != 1280 || st.Height != 800 || st.FPS != 30 || st.ReadOnly || st.StartedAt.IsZero() {
		t.Errorf("status = %+v", st)
	}

	xvfb := f.Starts(t, "xvfb")
	if len(xvfb) != 1 || !slices.Contains(xvfb[0].Args, "1280x800x24") || !slices.Contains(xvfb[0].Args, "-displayfd") {
		t.Errorf("Xvfb starts = %+v", xvfb)
	}
	voxl := f.Starts(t, "voxl")
	if len(voxl) != 1 {
		t.Fatalf("voxl starts = %+v", voxl)
	}
	v := voxl[0]
	if v.Display != ":99" || !slices.Contains(v.Args, "--addr=127.0.0.1") || !slices.Contains(v.Args, "--framerate=30") || !slices.Contains(v.Args, "--file-transfers=none") {
		t.Errorf("voxl start = %+v", v)
	}
	if len(v.Password) != 64 {
		t.Errorf("voxl password has %d characters, want 64", len(v.Password))
	}
	if strings.Contains(strings.Join(v.Args, " "), v.Password) {
		t.Error("the voxl password is on the command line")
	}
	if slices.ContainsFunc(v.Args, func(a string) bool { return strings.HasPrefix(a, "--read-only") }) {
		t.Error("voxl was started read-only")
	}

	up, err := m.Upstream()
	if err != nil {
		t.Fatal(err)
	}
	if up.Credential != v.Password || !strings.HasPrefix(up.Addr, "127.0.0.1:") {
		t.Errorf("upstream = %q, credential matches = %v", up.Addr, up.Credential == v.Password)
	}
	// voxl turns away a request that does not carry the agent's credential.
	resp, err := http.Get("http://" + up.Addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("request without the credential: status = %d, want 401", resp.StatusCode)
	}

	if st := m.Stop(); st.State != desktop.StateStopped || st.Error != "" {
		t.Errorf("status after stop = %+v", st)
	}
	if _, err := m.Upstream(); !errors.Is(err, desktop.ErrNotRunning) {
		t.Errorf("upstream after stop: %v", err)
	}
	if c, err := net.DialTimeout("tcp", up.Addr, time.Second); err == nil {
		c.Close()
		t.Error("voxl's port is still open after stop")
	}
	waitGone(t, pids(t, f)...)
	m.Stop() // stopping twice is fine
}

func TestStartIsIdempotent(t *testing.T) {
	f := desktoptest.Install(t)
	m := newManager(t, f, nil)
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = m.Start(ctx, desktop.Options{Width: 1024, Height: 768})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// The same options, and options that leave the choice open, change nothing.
	for _, o := range []desktop.Options{{Width: 1024, Height: 768}, {}, {FPS: 30}} {
		st, err := m.Start(ctx, o)
		if err != nil || st.State != desktop.StateRunning || st.Width != 1024 || st.Height != 768 {
			t.Errorf("start %+v: status = %+v, err = %v", o, st, err)
		}
	}
	if n := len(f.Starts(t, "voxl")); n != 1 {
		t.Errorf("voxl was started %d times, want 1", n)
	}
	if n := len(f.Starts(t, "xvfb")); n != 1 {
		t.Errorf("Xvfb was started %d times, want 1", n)
	}

	for _, o := range []desktop.Options{{Width: 1920}, {FPS: 60}, {ReadOnly: true}} {
		if st, err := m.Start(ctx, o); !errors.Is(err, desktop.ErrConflict) || st.State != desktop.StateRunning {
			t.Errorf("start %+v: status = %+v, err = %v, want a conflict", o, st, err)
		}
	}
	for _, o := range []desktop.Options{{Width: 10}, {Height: 99999}, {FPS: 500}, {FPS: -1}} {
		if _, err := m.Start(ctx, o); !errors.Is(err, desktop.ErrInvalidOptions) {
			t.Errorf("start %+v: err = %v, want invalid options", o, err)
		}
	}
}

func TestReadOnlyDesktop(t *testing.T) {
	f := desktoptest.Install(t)
	m := newManager(t, f, func(c *desktop.Config) { c.VoxlArgs = []string{"--max-kbps=4000"} })
	st, err := m.Start(context.Background(), desktop.Options{ReadOnly: true, FPS: 15})
	if err != nil || !st.ReadOnly || st.FPS != 15 {
		t.Fatalf("status = %+v, err = %v", st, err)
	}
	args := f.Starts(t, "voxl")[0].Args
	if !slices.Contains(args, "--read-only=true") || !slices.Contains(args, "--framerate=15") {
		t.Errorf("voxl args = %v", args)
	}
	if args[len(args)-1] != "--max-kbps=4000" {
		t.Errorf("extra voxl flags must come last to override; args = %v", args)
	}
}

func TestVoxlRestartsAfterCrash(t *testing.T) {
	f := desktoptest.Install(t)
	m := newManager(t, f, nil)
	if _, err := m.Start(context.Background(), desktop.Options{}); err != nil {
		t.Fatal(err)
	}
	first := f.Starts(t, "voxl")[0]
	before, _ := m.Upstream()

	if err := syscall.Kill(first.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	desktoptest.WaitFor(t, "voxl to be restarted", func() bool {
		st := m.Status()
		return st.Restarts == 1 && st.State == desktop.StateRunning
	})

	starts := f.Starts(t, "voxl")
	if len(starts) != 2 || starts[1].PID == first.PID {
		t.Fatalf("voxl starts = %+v", starts)
	}
	if starts[1].Password != first.Password || starts[1].Display != first.Display {
		t.Error("the restarted voxl got another credential or display")
	}
	if n := len(f.Starts(t, "xvfb")); n != 1 {
		t.Errorf("Xvfb was started %d times, want 1", n)
	}
	st := m.Status()
	if !strings.Contains(st.Error, "voxl exited") || !strings.Contains(st.Error, "killed") {
		t.Errorf("status error = %q, want it to say voxl was killed", st.Error)
	}
	after, err := m.Upstream()
	if err != nil || after.Credential != before.Credential {
		t.Errorf("upstream after restart: %v", err)
	}
	resp, err := http.Get("http://" + after.Addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestStopKillsTheProcessGroup(t *testing.T) {
	f := desktoptest.Install(t)
	f.Set(t, "voxl-child", true)
	m := newManager(t, f, func(c *desktop.Config) { c.WindowManager = f.WM })
	st, err := m.Start(context.Background(), desktop.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if st.WindowManager != f.WM {
		t.Errorf("window manager = %q", st.WindowManager)
	}
	desktoptest.WaitFor(t, "the window manager to start", func() bool { return len(f.Starts(t, "wm")) == 1 })
	if wm := f.Starts(t, "wm")[0]; wm.Display != ":99" {
		t.Errorf("window manager DISPLAY = %q", wm.Display)
	}
	all := append(pids(t, f), f.ChildPID(t))
	if len(all) != 4 {
		t.Fatalf("expected Xvfb, voxl, the window manager and voxl's child; got pids %v", all)
	}
	for _, pid := range all {
		if !alive(pid) {
			t.Fatalf("pid %d is not running", pid)
		}
		if pgid, err := syscall.Getpgid(pid); err != nil || pgid == syscall.Getpgrp() {
			t.Errorf("pid %d: pgid = %d, err = %v; want a group of its own", pid, pgid, err)
		}
	}
	m.Stop()
	waitGone(t, all...)
}

func TestProcessesDieWithTheManager(t *testing.T) {
	f := desktoptest.Install(t)
	f.Set(t, "voxl-child", true)
	m := newManager(t, f, nil)
	if _, err := m.Start(context.Background(), desktop.Options{}); err != nil {
		t.Fatal(err)
	}
	all := append(pids(t, f), f.ChildPID(t))
	// What the kernel does when the agent exits, however it exits.
	desktop.Abandon(m)
	waitGone(t, all...)
}

func TestMissingBinaries(t *testing.T) {
	f := desktoptest.Install(t)
	ctx := context.Background()
	var missing *desktop.MissingBinaryError

	m := newManager(t, f, func(c *desktop.Config) { c.VoxlPath = "/no/such/voxl" })
	st, err := m.Start(ctx, desktop.Options{})
	if !errors.As(err, &missing) || missing.Name != "voxl" || !strings.Contains(err.Error(), desktop.EnvVoxlPath) {
		t.Errorf("missing voxl: %v", err)
	}
	if st.State != desktop.StateStopped || !strings.Contains(st.Error, "voxl") {
		t.Errorf("status = %+v", st)
	}

	m = newManager(t, f, func(c *desktop.Config) { c.XvfbPath = "/no/such/Xvfb" })
	if _, err := m.Start(ctx, desktop.Options{}); !errors.As(err, &missing) || missing.Name != "Xvfb" {
		t.Errorf("missing Xvfb: %v", err)
	}

	m = newManager(t, f, func(c *desktop.Config) { c.WindowManager = "/no/such/wm --flag" })
	if _, err := m.Start(ctx, desktop.Options{}); !errors.As(err, &missing) || missing.Name != "window manager" {
		t.Errorf("missing window manager: %v", err)
	}
	if n := len(f.Events(t)); n != 0 {
		t.Errorf("%d processes were started although a binary was missing", n)
	}

	// Without the configured path, an image that has no voxl says so too.
	t.Setenv("PATH", t.TempDir())
	m = desktop.New(desktop.Config{})
	if _, err := m.Start(ctx, desktop.Options{}); !errors.As(err, &missing) || !strings.Contains(err.Error(), "not found on PATH") {
		t.Errorf("empty PATH: %v", err)
	}
}

func TestExistingDisplayNeedsNoXvfb(t *testing.T) {
	f := desktoptest.Install(t)
	m := newManager(t, f, func(c *desktop.Config) {
		c.XvfbPath = "/no/such/Xvfb"
		c.Display = ":7"
		c.WindowManager = f.WM
	})
	st, err := m.Start(context.Background(), desktop.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Display != ":7" || st.Width != 0 || st.WindowManager != "" {
		t.Errorf("status = %+v", st)
	}
	if v := f.Starts(t, "voxl"); len(v) != 1 || v[0].Display != ":7" {
		t.Errorf("voxl starts = %+v", v)
	}
	if len(f.Starts(t, "xvfb"))+len(f.Starts(t, "wm")) != 0 {
		t.Error("Xvfb or a window manager was started on a display that already exists")
	}
}

func TestStartFailureReportsOutput(t *testing.T) {
	f := desktoptest.Install(t)
	m := newManager(t, f, nil)
	ctx := context.Background()

	f.Set(t, "voxl-fail", true)
	st, err := m.Start(ctx, desktop.Options{})
	if err == nil {
		t.Fatal("start succeeded although voxl exits at once")
	}
	if !strings.Contains(err.Error(), "cannot open display") {
		t.Errorf("error does not carry voxl's output: %v", err)
	}
	// The fake prints its password, as voxl does for one it made up.
	if !strings.Contains(err.Error(), "password is [redacted]") {
		t.Errorf("error does not redact the credential: %v", err)
	}
	for _, ev := range f.Starts(t, "voxl") {
		if strings.Contains(err.Error(), ev.Password) {
			t.Error("the error message carries the voxl credential")
		}
	}
	if st.State != desktop.StateStopped || st.Error != err.Error() {
		t.Errorf("status = %+v", st)
	}
	waitGone(t, pids(t, f)...)

	f.Set(t, "voxl-fail", false)
	f.Set(t, "xvfb-fail", true)
	if _, err := m.Start(ctx, desktop.Options{}); err == nil || !strings.Contains(err.Error(), "cannot establish any listening sockets") {
		t.Errorf("Xvfb failure: %v", err)
	}

	f.Set(t, "xvfb-fail", false)
	if st, err := m.Start(ctx, desktop.Options{}); err != nil || st.State != desktop.StateRunning || st.Error != "" {
		t.Errorf("start after the failures: status = %+v, err = %v", st, err)
	}
}

func TestExistingDisplayIgnoresTheSize(t *testing.T) {
	f := desktoptest.Install(t)
	m := newManager(t, f, func(c *desktop.Config) {
		c.XvfbPath = "/no/such/Xvfb"
		c.Display = ":7"
	})
	if _, err := m.Start(context.Background(), desktop.Options{}); err != nil {
		t.Fatal(err)
	}
	// The size of an existing display is not the manager's to set, so a
	// request for another one is no conflict. Another frame rate is.
	if _, err := m.Start(context.Background(), desktop.Options{Width: 1920, Height: 1080}); err != nil {
		t.Errorf("start with a size on an existing display: %v", err)
	}
	if _, err := m.Start(context.Background(), desktop.Options{FPS: 5}); !errors.Is(err, desktop.ErrConflict) {
		t.Errorf("start with another frame rate: %v, want ErrConflict", err)
	}
}

func TestStopKillsProcessesThatLeftTheGroup(t *testing.T) {
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skip("needs /proc to find processes outside the group")
	}
	f := desktoptest.Install(t)
	f.Set(t, "voxl-escape", true)
	m := newManager(t, f, nil)
	if _, err := m.Start(context.Background(), desktop.Options{}); err != nil {
		t.Fatal(err)
	}
	escaped := f.EscapedPID(t)
	if pgid, _ := syscall.Getpgid(escaped); pgid != escaped {
		t.Fatalf("the escaped child has pgid %d, want its own group", pgid)
	}
	m.Stop()
	waitGone(t, escaped)
}

func TestProcessesThatLeftTheGroupDieWithTheManager(t *testing.T) {
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skip("needs /proc to find processes outside the group")
	}
	f := desktoptest.Install(t)
	f.Set(t, "voxl-escape", true)
	m := newManager(t, f, nil)
	if _, err := m.Start(context.Background(), desktop.Options{}); err != nil {
		t.Fatal(err)
	}
	escaped := f.EscapedPID(t)
	desktop.Abandon(m)
	waitGone(t, escaped)
}
