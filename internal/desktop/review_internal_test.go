//go:build unix

package desktop

import (
	"context"
	"os"
	"strconv"
	"testing"
)

func TestCompatible(t *testing.T) {
	running := Options{Width: 1280, Height: 800, FPS: 30}
	if compatible(running, Options{Width: 1920}, false) {
		t.Error("another size is compatible with a desktop the manager sized")
	}
	if !compatible(running, Options{Width: 1920, Height: 1080}, true) {
		t.Error("the size counts on an existing display")
	}
	if compatible(running, Options{FPS: 10}, true) || compatible(running, Options{ReadOnly: true}, true) {
		t.Error("frame rate or read-only ignored on an existing display")
	}
}

func TestStartProcAfterTeardownBegan(t *testing.T) {
	st := &stack{m: New(Config{})}
	st.ctx, st.cancel = context.WithCancel(context.Background())
	defer st.cancel()
	st.stopping = true
	if p, err := st.startProc("sleep", "/bin/sleep", []string{"60"}, nil, nil); err == nil {
		_ = p.cmd.Process.Kill()
		t.Fatal("a process was started while the stack was being torn down")
	}
}

func TestClearDisplayLock(t *testing.T) {
	const n = "48213"
	lock := "/tmp/.X" + n + "-lock"
	t.Cleanup(func() { _ = os.Remove(lock) })

	// A live owner keeps its lock.
	if err := os.WriteFile(lock, []byte("      "+strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
		t.Skipf("cannot write %s: %v", lock, err)
	}
	clearDisplayLock(":" + n)
	if _, err := os.Stat(lock); err != nil {
		t.Fatal("the lock of a running server was removed")
	}
	// A dead one does not.
	if err := os.WriteFile(lock, []byte("2147483646\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	clearDisplayLock(":" + n)
	if _, err := os.Stat(lock); err == nil {
		t.Error("a stale lock was left behind")
	}
	// Displays that are not plain numbers are ignored.
	for _, d := range []string{"", "7", ":", ":../x", "host:7"} {
		clearDisplayLock(d)
	}
}
