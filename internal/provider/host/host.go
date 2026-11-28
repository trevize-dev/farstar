//go:build unix

package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"farstar.sh/farstar/internal/datadir"
	"farstar.sh/farstar/internal/provider"
)

// Name is the registered driver name.
const Name = "host"

// MarkerEnv tags every process of a host sandbox with the sandbox directory.
const MarkerEnv = "FARSTAR_HOST_SANDBOX"

// controlDir is the fixed directory the control plane uses inside every
// sandbox (internal/control's sandboxDir). The driver maps it per sandbox.
const controlDir = "/tmp/.farstar"

// Warning is shown once when a host connection is added.
const Warning = "warning: host sandboxes are NOT isolated: they run as this server's user, on its kernel and network, and can read each other's files. Only run code you trust."

func init() {
	provider.Register(Name, func(creds provider.Credentials) (provider.Driver, error) {
		return New(creds["root"])
	})
}

// Driver is the host driver for one sandbox root.
type Driver struct {
	root string
	// mu serialises Create so idempotency keys are checked and claimed
	// atomically within this process.
	mu sync.Mutex
	// killTimeout bounds how long Delete and Stop keep killing.
	killTimeout time.Duration
}

// New returns a driver whose sandboxes live under root, or under the default
// root when root is empty.
func New(root string) (*Driver, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil, provider.Errorf(Name, "new", provider.KindUnsupported, "the host driver runs on Linux and macOS only")
	}
	if root == "" {
		dir, err := datadir.Dir()
		if err != nil {
			return nil, provider.Errorf(Name, "new", provider.KindInvalid, "%v", err)
		}
		root = filepath.Join(dir, "sandboxes")
	}
	if !filepath.IsAbs(root) {
		return nil, provider.Errorf(Name, "new", provider.KindInvalid, "root must be an absolute path, got %q", root)
	}
	// Resolve symlinks so the cwd check (which sees resolved paths) matches.
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, provider.Errorf(Name, "new", provider.KindUnavailable, "create root: %v", err)
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	return &Driver{root: filepath.Clean(root), killTimeout: 15 * time.Second}, nil
}

// Root is the directory sandboxes are created in.
func (d *Driver) Root() string { return d.root }

func (d *Driver) Name() string { return Name }

func (d *Driver) Capabilities() provider.Capabilities {
	return provider.Capabilities{Stop: true}
}

// meta is <dir>/meta.json.
type meta struct {
	ID             string            `json:"id"`
	State          provider.State    `json:"state"`
	CreatedAt      time.Time         `json:"created_at"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
}

func (d *Driver) errf(op string, kind provider.Kind, format string, args ...any) error {
	return provider.Errorf(Name, op, kind, format, args...)
}

// dir returns the directory of a sandbox ID, rejecting IDs that could
// escape the root.
func (d *Driver) dir(id string) (string, bool) {
	if !validID(id) {
		return "", false
	}
	return filepath.Join(d.root, id), true
}

func validID(id string) bool {
	if !strings.HasPrefix(id, "h-") || len(id) > 64 {
		return false
	}
	for _, r := range id[2:] {
		if !(r >= 'a' && r <= 'f' || r >= '0' && r <= '9') {
			return false
		}
	}
	return len(id) > 2
}

func (d *Driver) readMeta(id string) (meta, string, error) {
	dir, ok := d.dir(id)
	if !ok {
		return meta{}, "", d.errf("get", provider.KindNotFound, "no sandbox %q", id)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return meta{}, dir, d.errf("get", provider.KindNotFound, "no sandbox %q", id)
	}
	if err != nil {
		return meta{}, dir, d.errf("get", provider.KindUnavailable, "%v", err)
	}
	var m meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return meta{}, dir, d.errf("get", provider.KindUnavailable, "%s: %v", id, err)
	}
	return m, dir, nil
}

func writeMeta(dir string, m meta) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".meta.json.tmp")
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "meta.json"))
}

func sandboxOf(m meta) provider.Sandbox {
	return provider.Sandbox{ID: m.ID, State: m.State, CreatedAt: m.CreatedAt}
}

func (d *Driver) Create(ctx context.Context, spec provider.Spec) (provider.Sandbox, error) {
	if spec.GPU != "" {
		return provider.Sandbox{}, d.errf("create", provider.KindUnsupported, "host sandboxes have no GPU support")
	}
	if spec.Snapshot != "" {
		return provider.Sandbox{}, d.errf("create", provider.KindUnsupported, "host sandboxes cannot restore snapshots")
	}
	if err := ctx.Err(); err != nil {
		return provider.Sandbox{}, d.errf("create", provider.KindUnavailable, "%v", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if spec.IdempotencyKey != "" {
		if m, ok := d.findByKey(spec.IdempotencyKey); ok {
			return sandboxOf(m), nil
		}
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return provider.Sandbox{}, d.errf("create", provider.KindUnavailable, "%v", err)
	}
	id := "h-" + hex.EncodeToString(b[:])
	dir := filepath.Join(d.root, id)
	for _, sub := range []string{"home", "tmp", filepath.Join("tmp", ".farstar")} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return provider.Sandbox{}, d.errf("create", provider.KindUnavailable, "%v", err)
		}
	}
	m := meta{
		ID:             id,
		State:          provider.StateRunning,
		CreatedAt:      time.Now().UTC(),
		IdempotencyKey: spec.IdempotencyKey,
		Labels:         maps.Clone(spec.Labels),
		Env:            maps.Clone(spec.Env),
	}
	if err := writeMeta(dir, m); err != nil {
		_ = os.RemoveAll(dir)
		return provider.Sandbox{}, d.errf("create", provider.KindUnavailable, "%v", err)
	}
	return sandboxOf(m), nil
}

func (d *Driver) findByKey(key string) (meta, bool) {
	entries, err := os.ReadDir(d.root)
	if err != nil {
		return meta{}, false
	}
	for _, e := range entries {
		if !e.IsDir() || !validID(e.Name()) {
			continue
		}
		m, _, err := d.readMeta(e.Name())
		if err == nil && m.IdempotencyKey == key {
			return m, true
		}
	}
	return meta{}, false
}

func (d *Driver) Get(_ context.Context, id string) (provider.Sandbox, error) {
	m, _, err := d.readMeta(id)
	if err != nil {
		return provider.Sandbox{}, err
	}
	return sandboxOf(m), nil
}

func (d *Driver) Delete(ctx context.Context, id string) error {
	dir, ok := d.dir(id)
	if !ok {
		return nil
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := d.killAll(ctx, dir); err != nil {
		return d.errf("delete", provider.KindUnavailable, "%v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		// A file may have been made read-only by a sandbox process.
		_ = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
		if err := os.RemoveAll(dir); err != nil {
			return d.errf("delete", provider.KindUnavailable, "%v", err)
		}
	}
	return nil
}

func (d *Driver) Stop(ctx context.Context, id string) error {
	m, dir, err := d.readMeta(id)
	if err != nil {
		return err
	}
	if err := d.killAll(ctx, dir); err != nil {
		return d.errf("stop", provider.KindUnavailable, "%v", err)
	}
	m.State = provider.StateStopped
	if err := writeMeta(dir, m); err != nil {
		return d.errf("stop", provider.KindUnavailable, "%v", err)
	}
	return nil
}

func (d *Driver) Start(_ context.Context, id string) error {
	m, dir, err := d.readMeta(id)
	if err != nil {
		return err
	}
	m.State = provider.StateRunning
	if err := writeMeta(dir, m); err != nil {
		return d.errf("start", provider.KindUnavailable, "%v", err)
	}
	return nil
}

// killAll kills every process of the sandbox until none is left. Processes
// are stopped first so a parent cannot fork new children between the scan
// and the kill.
func (d *Driver) killAll(ctx context.Context, dir string) error {
	deadline := time.Now().Add(d.killTimeout)
	for {
		pids, err := sandboxProcesses(dir)
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			return nil
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGSTOP)
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("processes %v of %s are still alive", pids, dir)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// mapPath maps the control plane's fixed /tmp/.farstar to the sandbox's own.
func mapPath(dir, s string) string {
	return strings.ReplaceAll(s, controlDir, filepath.Join(dir, "tmp", ".farstar"))
}

// environ builds the environment of a sandbox process from scratch.
func environ(dir string, m meta, extra map[string]string) []string {
	env := map[string]string{
		"HOME":    filepath.Join(dir, "home"),
		"TMPDIR":  filepath.Join(dir, "tmp"),
		"PATH":    defaultPath(),
		"SHELL":   "/bin/sh",
		"LANG":    "C.UTF-8",
		MarkerEnv: dir,
	}
	for _, k := range []string{"USER", "LOGNAME", "LANG", "LC_ALL", "TZ"} {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	for k, v := range m.Env {
		env[k] = mapPath(dir, v)
	}
	for k, v := range extra {
		env[k] = mapPath(dir, v)
	}
	env[MarkerEnv] = dir
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// defaultPath is the server's PATH plus the usual system directories and
// ~/.local/bin, so tools installed for the user are found.
func defaultPath() string {
	parts := filepath.SplitList(os.Getenv("PATH"))
	if home, err := os.UserHomeDir(); err == nil {
		parts = append(parts, filepath.Join(home, ".local", "bin"))
	}
	parts = append(parts, "/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin")
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return strings.Join(out, string(filepath.ListSeparator))
}

func (d *Driver) Exec(ctx context.Context, id string, argv []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	m, dir, err := d.readMeta(id)
	if err != nil {
		return provider.ExecResult{}, err
	}
	if m.State != provider.StateRunning {
		return provider.ExecResult{}, d.errf("exec", provider.KindInvalid, "sandbox %s is %s", id, m.State)
	}
	if len(argv) == 0 {
		return provider.ExecResult{}, d.errf("exec", provider.KindInvalid, "empty command")
	}
	args := make([]string, len(argv))
	for i, a := range argv {
		args[i] = mapPath(dir, a)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = filepath.Join(dir, "home")
	cmd.Env = environ(dir, m, opts.Env)
	// A new session: no controlling terminal and no signals from the server.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if opts.Detach {
		devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			return provider.ExecResult{}, d.errf("exec", provider.KindUnavailable, "%v", err)
		}
		defer devnull.Close()
		cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
		if err := cmd.Start(); err != nil {
			return provider.ExecResult{}, execStartError(d, err)
		}
		if err := recordSession(dir, cmd.Process.Pid); err != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			return provider.ExecResult{}, d.errf("exec", provider.KindUnavailable, "record session: %v", err)
		}
		// Reap it so it does not linger as a zombie while the server runs.
		go func() { _ = cmd.Wait() }()
		return provider.ExecResult{}, nil
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return provider.ExecResult{}, execStartError(d, err)
	}
	if err := recordSession(dir, cmd.Process.Pid); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return provider.ExecResult{}, d.errf("exec", provider.KindUnavailable, "record session: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		// The process leads its own session and group: kill the group.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return provider.ExecResult{}, d.errf("exec", provider.KindUnavailable, "%v", ctx.Err())
	}
	res := provider.ExecResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
		if res.ExitCode < 0 {
			res.ExitCode = 128 + 9
		}
	default:
		return res, d.errf("exec", provider.KindUnavailable, "%v", err)
	}
	return res, nil
}

func execStartError(d *Driver, err error) error {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return d.errf("exec", provider.KindInvalid, "%v", err)
	}
	return d.errf("exec", provider.KindUnavailable, "%v", err)
}

func (d *Driver) WriteFile(ctx context.Context, id, path string, data io.Reader, mode fs.FileMode) error {
	m, dir, err := d.readMeta(id)
	if err != nil {
		return err
	}
	if m.State != provider.StateRunning {
		return d.errf("write", provider.KindInvalid, "sandbox %s is %s", id, m.State)
	}
	if !filepath.IsAbs(path) {
		return d.errf("write", provider.KindInvalid, "path must be absolute, got %q", path)
	}
	path = filepath.Clean(path)
	target := path
	switch {
	case path == controlDir || strings.HasPrefix(path, controlDir+"/"):
		target = mapPath(dir, path)
	case strings.HasPrefix(path, dir+"/"):
	default:
		return d.errf("write", provider.KindInvalid, "host sandboxes only accept files under %s or %s, not %q", controlDir, dir, path)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return d.errf("write", provider.KindUnavailable, "%v", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".upload-*")
	if err != nil {
		return d.errf("write", provider.KindUnavailable, "%v", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, ctxReader{ctx, data}); err != nil {
		tmp.Close()
		return d.errf("write", provider.KindUnavailable, "%v", err)
	}
	if err := errors.Join(tmp.Chmod(mode.Perm()), tmp.Close()); err != nil {
		return d.errf("write", provider.KindUnavailable, "%v", err)
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return d.errf("write", provider.KindUnavailable, "%v", err)
	}
	return nil
}

// ctxReader stops a copy when ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

var (
	_ provider.Driver  = (*Driver)(nil)
	_ provider.Stopper = (*Driver)(nil)
)
