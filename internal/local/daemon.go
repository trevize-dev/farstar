package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Status describes the local server.
type Status struct {
	Running bool   `json:"running"`
	Ready   bool   `json:"ready"`
	PID     int    `json:"pid,omitempty"`
	Dir     string `json:"state_dir"`
	APIURL  string `json:"api_url,omitempty"`
	Log     string `json:"log"`
	// Initialized is false before the first start.
	Initialized bool `json:"initialized"`
}

// GetStatus reports whether a server holds the lock of l and is healthy.
func GetStatus(ctx context.Context, l Layout) Status {
	s := Status{Dir: l.Root, Log: l.ServerLog()}
	st, err := LoadState(l)
	if err == nil {
		s.Initialized = true
		s.APIURL = st.APIURL()
	}
	if !fileExists(l.LockPath()) {
		return s
	}
	unlock, err := lockFile(l.LockPath(), false)
	if err == nil {
		unlock()
		return s // nobody holds it
	}
	s.Running = true
	s.PID = readPid(l.PidPath())
	if s.APIURL != "" && readPid(l.ReadyPath()) == s.PID && healthy(ctx, s.APIURL) {
		s.Ready = true
	}
	return s
}

func healthy(ctx context.Context, apiURL string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// StartOptions configures Start.
type StartOptions struct {
	// Executable is the farstar binary to run as "farstar local serve".
	Executable string
	// Timeout bounds the wait for the server to be ready. The first start
	// downloads Postgres (about 15-35 MB), so the default is generous.
	Timeout time.Duration
}

// Start runs "farstar local serve" in the background and waits until it is
// ready. It returns at once when a server is already running.
func Start(ctx context.Context, l Layout, o StartOptions) (Status, error) {
	if o.Timeout == 0 {
		o.Timeout = 10 * time.Minute
	}
	if s := GetStatus(ctx, l); s.Running {
		if s.Ready {
			return s, nil
		}
		return waitReady(ctx, l, s.PID, nil, o.Timeout)
	}
	// Create the keys here, so they exist even if the spawn fails, and so
	// two concurrent starts agree on them.
	if _, _, err := EnsureState(l); err != nil {
		return Status{}, err
	}
	if err := os.MkdirAll(l.LogDir(), 0o700); err != nil {
		return Status{}, err
	}
	logf, err := os.OpenFile(l.ServerLog(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return Status{}, err
	}
	defer logf.Close()
	logStart, _ := logf.Seek(0, io.SeekEnd)
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return Status{}, err
	}
	defer devnull.Close()

	cmd := exec.Command(o.Executable, "local", "serve")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logf, logf
	cmd.Env = append(os.Environ(), EnvDetached+"=1", "FARSTAR_LOCAL_DIR="+l.Root)
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		return Status{}, fmt.Errorf("start %s local serve: %w", o.Executable, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	s, err := waitReady(ctx, l, cmd.Process.Pid, exited, o.Timeout)
	if err != nil {
		if tail := logSince(l.ServerLog(), logStart); tail != "" {
			err = fmt.Errorf("%w\n%s", err, tail)
		}
		return s, err
	}
	return s, nil
}

func waitReady(ctx context.Context, l Layout, pid int, exited <-chan error, timeout time.Duration) (Status, error) {
	deadline := time.Now().Add(timeout)
	for {
		s := GetStatus(ctx, l)
		if s.Ready && (pid == 0 || s.PID == pid) {
			return s, nil
		}
		select {
		case err := <-exited:
			if err == nil {
				err = errors.New("exited")
			}
			return s, fmt.Errorf("the local server stopped during start (%v); its log is %s", err, l.ServerLog())
		case <-ctx.Done():
			return s, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
		if exited == nil && pid != 0 && !processAlive(pid) {
			return s, fmt.Errorf("the local server (pid %d) is gone; see %s", pid, l.ServerLog())
		}
		if time.Now().After(deadline) {
			return s, fmt.Errorf("the local server was not ready within %s; see %s", timeout, l.ServerLog())
		}
	}
}

// logSince returns what was logged after offset, at most the last 20 lines.
func logSince(path string, offset int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// Stop asks the server to shut down and waits for it to exit. stopped is
// false when none was running.
func Stop(ctx context.Context, l Layout, timeout time.Duration) (stopped bool, err error) {
	s := GetStatus(ctx, l)
	if !s.Running {
		return false, nil
	}
	if s.PID <= 0 {
		return false, fmt.Errorf("a local server holds %s but wrote no pid to %s", l.LockPath(), l.PidPath())
	}
	if err := signal(s.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return false, err
	}
	deadline := time.Now().Add(timeout)
	for GetStatus(ctx, l).Running {
		if time.Now().After(deadline) {
			_ = signal(s.PID, syscall.SIGKILL)
			return true, fmt.Errorf("the local server (pid %d) did not stop within %s and was killed; Postgres may still be running and is stopped on the next start", s.PID, timeout)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return true, nil
}

// TailLog writes the last n lines of the server log to w; with follow it
// keeps writing what is appended until ctx is done.
func TailLog(ctx context.Context, l Layout, n int, follow bool, w io.Writer) error {
	f, err := os.Open(l.ServerLog())
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no log yet at %s (has the local server been started?)", l.ServerLog())
	}
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	lines := bytes.SplitAfter(raw, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	if n >= 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for _, line := range lines {
		if _, err := w.Write(line); err != nil {
			return err
		}
	}
	if !follow {
		return nil
	}
	buf := make([]byte, 32<<10)
	for {
		k, err := f.Read(buf)
		if k > 0 {
			if _, err := w.Write(buf[:k]); err != nil {
				return err
			}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if k == 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
}
