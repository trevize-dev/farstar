//go:build linux || darwin

package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

func newDriver(t *testing.T) *Driver {
	t.Helper()
	d, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.killTimeout = 5 * time.Second
	return d
}

func create(t *testing.T, d *Driver, spec provider.Spec) provider.Sandbox {
	t.Helper()
	sb, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Delete(context.Background(), sb.ID) })
	return sb
}

func run(t *testing.T, d *Driver, id string, script string) provider.ExecResult {
	t.Helper()
	res, err := d.Exec(context.Background(), id, []string{"sh", "-c", script}, provider.ExecOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// waitDead polls until pid is gone (or a zombie we cannot see past).
func waitDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for alive(pid) {
		if zombie(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// zombie reports whether pid has exited but was not reaped yet (its parent
// is this test process, which reaps detached children in a goroutine).
func zombie(pid int) bool {
	if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		f := strings.Fields(string(raw))
		return len(f) > 2 && f[2] == "Z"
	}
	return false
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pid in %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLifecycle(t *testing.T) {
	d := newDriver(t)
	ctx := context.Background()
	sb := create(t, d, provider.Spec{
		Image:          "ignored:latest",
		Env:            map[string]string{"GREETING": "hi", "CA": "/tmp/.farstar/ca-bundle.pem"},
		Labels:         map[string]string{"farstar.sandbox-id": "sbx_1"},
		IdempotencyKey: "k1",
	})
	if sb.State != provider.StateRunning || !strings.HasPrefix(sb.ID, "h-") {
		t.Fatalf("created %+v", sb)
	}
	again, err := d.Create(ctx, provider.Spec{IdempotencyKey: "k1"})
	if err != nil || again.ID != sb.ID {
		t.Fatalf("idempotent create = %+v, %v", again, err)
	}

	dir := filepath.Join(d.Root(), sb.ID)
	res := run(t, d, sb.ID, `echo "$GREETING|$HOME|$(pwd -P)|$CA|$TMPDIR"; echo err >&2; exit 3`)
	want := "hi|" + dir + "/home|" + dir + "/home|" + dir + "/tmp/.farstar/ca-bundle.pem|" + dir + "/tmp"
	if got := strings.TrimSpace(string(res.Stdout)); got != want || res.ExitCode != 3 || strings.TrimSpace(string(res.Stderr)) != "err" {
		t.Fatalf("exec = %q / %q / %d, want %q", got, res.Stderr, res.ExitCode, want)
	}
	// The server's environment never reaches a sandbox.
	t.Setenv("FARSTAR_SIGNING_KEY", "do-not-leak")
	if res := run(t, d, sb.ID, `echo "[${FARSTAR_SIGNING_KEY:-}]"`); strings.TrimSpace(string(res.Stdout)) != "[]" {
		t.Fatalf("server env leaked: %q", res.Stdout)
	}

	if err := d.WriteFile(ctx, sb.ID, "/tmp/.farstar/probe.txt", strings.NewReader("data"), 0o640); err != nil {
		t.Fatal(err)
	}
	if res := run(t, d, sb.ID, "cat /tmp/.farstar/probe.txt"); string(res.Stdout) != "data" {
		t.Fatalf("mapped read = %q (%s)", res.Stdout, res.Stderr)
	}
	if fi, err := os.Stat(filepath.Join(dir, "tmp", ".farstar", "probe.txt")); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("mapped file: %v %v", fi, err)
	}
	if err := d.WriteFile(ctx, sb.ID, "/etc/farstar-test", strings.NewReader("x"), 0o644); provider.KindOf(err) != provider.KindInvalid {
		t.Fatalf("write outside the sandbox: %v", err)
	}

	// Stop kills processes and keeps the directory; Exec is refused.
	run(t, d, sb.ID, `sleep 300 </dev/null >/dev/null 2>&1 & echo $! > "$HOME/stop.pid"`)
	pid := readPid(t, filepath.Join(dir, "home", "stop.pid"))
	if err := d.Stop(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	waitDead(t, pid)
	if got, _ := d.Get(ctx, sb.ID); got.State != provider.StateStopped {
		t.Fatalf("after stop: %+v", got)
	}
	if _, err := d.Exec(ctx, sb.ID, []string{"true"}, provider.ExecOptions{}); provider.KindOf(err) != provider.KindInvalid {
		t.Fatalf("exec on stopped: %v", err)
	}
	if err := d.Start(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if res := run(t, d, sb.ID, "cat /tmp/.farstar/probe.txt"); string(res.Stdout) != "data" {
		t.Fatalf("disk lost across stop/start: %q", res.Stdout)
	}

	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory left behind: %v", err)
	}
	if _, err := d.Get(ctx, sb.ID); provider.KindOf(err) != provider.KindNotFound {
		t.Fatalf("get after delete: %v", err)
	}
	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if _, err := d.Get(ctx, "../etc"); provider.KindOf(err) != provider.KindNotFound {
		t.Fatalf("path traversal id: %v", err)
	}
}

func TestExecContextKillsGroup(t *testing.T) {
	d := newDriver(t)
	sb := create(t, d, provider.Spec{})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := d.Exec(ctx, sb.ID, []string{"sh", "-c", "sleep 30"}, provider.ExecOptions{})
	if provider.KindOf(err) != provider.KindUnavailable || time.Since(start) > 5*time.Second {
		t.Fatalf("exec past deadline: %v after %s", err, time.Since(start))
	}
}

// TestDeleteKillsDetachedGrandchild starts the agent the way the control
// plane does (detached), and the "agent" leaves a grandchild that is
// reparented to init. Delete must kill both.
func TestDeleteKillsDetachedGrandchild(t *testing.T) {
	d := newDriver(t)
	ctx := context.Background()
	sb := create(t, d, provider.Spec{})
	dir := filepath.Join(d.Root(), sb.ID)
	_, err := d.Exec(ctx, sb.ID, []string{"sh", "-c", `
(sh -c 'echo $$ > "$HOME/gc.pid"; exec sleep 300' </dev/null >/dev/null 2>&1 &)
echo $$ > /tmp/.farstar/agent.pid
exec sleep 300`}, provider.ExecOptions{Detach: true})
	if err != nil {
		t.Fatal(err)
	}
	agent := readPid(t, filepath.Join(dir, "tmp", ".farstar", "agent.pid"))
	grandchild := readPid(t, filepath.Join(dir, "home", "gc.pid"))
	if !alive(agent) || !alive(grandchild) {
		t.Fatal("processes did not start")
	}
	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	waitDead(t, agent)
	waitDead(t, grandchild)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory left behind: %v", err)
	}
}

// TestTrackingSurvivesRestart deletes a sandbox through a new driver, as
// after a server restart: nothing is kept in memory.
func TestTrackingSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	first, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sb, err := first.Create(ctx, provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Exec(ctx, sb.ID, []string{"sh", "-c", `echo $$ > "$HOME/p.pid"; exec sleep 300`}, provider.ExecOptions{Detach: true}); err != nil {
		t.Fatal(err)
	}
	pid := readPid(t, filepath.Join(first.Root(), sb.ID, "home", "p.pid"))

	second, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := second.Get(ctx, sb.ID); err != nil || got.State != provider.StateRunning {
		t.Fatalf("get from a new driver: %+v %v", got, err)
	}
	if err := second.Delete(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	waitDead(t, pid)
}

// TestSandboxesDoNotShareBootstrapFiles: two sandboxes on one machine see
// different /tmp/.farstar directories.
func TestSandboxesDoNotShareBootstrapFiles(t *testing.T) {
	d := newDriver(t)
	ctx := context.Background()
	a := create(t, d, provider.Spec{})
	b := create(t, d, provider.Spec{})
	if err := d.WriteFile(ctx, a.ID, "/tmp/.farstar/farstar-agent.new", strings.NewReader("A"), 0o755); err != nil {
		t.Fatal(err)
	}
	if res := run(t, d, b.ID, "cat /tmp/.farstar/farstar-agent.new"); res.ExitCode == 0 {
		t.Fatalf("sandbox b reads a's bootstrap file: %q", res.Stdout)
	}
	if res := run(t, d, a.ID, "cat /tmp/.farstar/farstar-agent.new"); string(res.Stdout) != "A" {
		t.Fatalf("sandbox a cannot read its own file: %q %q", res.Stdout, res.Stderr)
	}
	// Deleting one leaves the other's processes alone.
	if _, err := d.Exec(ctx, b.ID, []string{"sh", "-c", `echo $$ > "$HOME/p.pid"; exec sleep 300`}, provider.ExecOptions{Detach: true}); err != nil {
		t.Fatal(err)
	}
	pid := readPid(t, filepath.Join(d.Root(), b.ID, "home", "p.pid"))
	if err := d.Delete(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if !alive(pid) {
		t.Fatal("deleting sandbox a killed sandbox b's process")
	}
}

func TestRejects(t *testing.T) {
	d := newDriver(t)
	ctx := context.Background()
	if _, err := d.Create(ctx, provider.Spec{GPU: "a100"}); provider.KindOf(err) != provider.KindUnsupported {
		t.Errorf("gpu: %v", err)
	}
	if _, err := d.Create(ctx, provider.Spec{Snapshot: "x"}); provider.KindOf(err) != provider.KindUnsupported {
		t.Errorf("snapshot: %v", err)
	}
	if _, err := New("relative/path"); provider.KindOf(err) != provider.KindInvalid {
		t.Errorf("relative root: %v", err)
	}
	if _, err := provider.New(Name, provider.Credentials{"root": t.TempDir()}); err != nil {
		t.Errorf("registered factory: %v", err)
	}
}
