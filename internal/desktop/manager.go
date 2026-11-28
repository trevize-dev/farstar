//go:build unix

package desktop

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Defaults applied by Start to options left at zero.
const (
	DefaultWidth  = 1280
	DefaultHeight = 800
	DefaultFPS    = 30
)

// States reported by Status.
const (
	// StateStopped means no desktop is running.
	StateStopped = "stopped"
	// StateStarting means the stack is coming up for the first time.
	StateStarting = "starting"
	// StateRunning means voxl is up and answering.
	StateRunning = "running"
	// StateRestarting means voxl exited and is being started again.
	StateRestarting = "restarting"
)

// Environment variables read by ConfigFromEnv.
const (
	// EnvVoxlPath names the voxl binary when it is not "voxl" on PATH.
	EnvVoxlPath = "FARSTAR_VOXL_PATH"
	// EnvXvfbPath names the Xvfb binary when it is not "Xvfb" on PATH.
	EnvXvfbPath = "FARSTAR_XVFB_PATH"
	// EnvDisplay names an X11 display that already exists, such as ":0".
	// The manager then starts neither Xvfb nor a window manager.
	EnvDisplay = "FARSTAR_DESKTOP_DISPLAY"
	// EnvWindowManager is the window manager command line, or "none".
	EnvWindowManager = "FARSTAR_DESKTOP_WM"
	// EnvVoxlArgs holds extra voxl flags, separated by spaces. They come
	// last on the command line, so they override the manager's own.
	EnvVoxlArgs = "FARSTAR_VOXL_ARGS"
)

var (
	// ErrInvalidOptions means Start was given a size or frame rate outside
	// the supported range.
	ErrInvalidOptions = errors.New("desktop: invalid options")
	// ErrConflict means a desktop is already running with other options.
	ErrConflict = errors.New("desktop: already running with different options")
	// ErrNotRunning means there is no desktop to stream.
	ErrNotRunning = errors.New("desktop: not running")
)

// MissingBinaryError reports a program the sandbox image does not provide.
type MissingBinaryError struct {
	// Name is the program, such as "voxl".
	Name string
	// Path is the configured location, or empty when PATH was searched.
	Path string
	// Env is the variable that configures the location.
	Env string
}

func (e *MissingBinaryError) Error() string {
	where := "was not found on PATH"
	if e.Path != "" {
		where = "was not found at " + strconv.Quote(e.Path)
	}
	msg := "desktop: " + e.Name + " " + where + "; desktop streaming needs it installed in the sandbox image"
	if e.Env != "" {
		msg += " (set " + e.Env + " if it lives elsewhere)"
	}
	return msg
}

// Config configures a Manager. The zero value looks everything up on PATH.
type Config struct {
	// VoxlPath is the voxl binary; empty means "voxl" on PATH.
	VoxlPath string
	// XvfbPath is the Xvfb binary; empty means "Xvfb" on PATH.
	XvfbPath string
	// Display is an existing X11 display to stream. When set, the manager
	// starts neither Xvfb nor a window manager, and the size in Options is
	// ignored.
	Display string
	// WindowManager is the window manager command line. Empty picks the
	// first one installed, if any; "none" starts none.
	WindowManager string
	// VoxlArgs are extra voxl flags, placed after the manager's own.
	VoxlArgs []string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
	// StartTimeout bounds how long Start waits for the display and for voxl
	// to answer. It defaults to 20 seconds.
	StartTimeout time.Duration
	// StopGrace is how long processes get to exit after SIGTERM before they
	// are killed. It defaults to 3 seconds.
	StopGrace time.Duration
	// RestartBackoff is the first delay before a crashed process is started
	// again; it doubles up to 15 seconds. It defaults to 500 milliseconds.
	RestartBackoff time.Duration
}

// ConfigFromEnv returns the configuration given by the FARSTAR_* environment
// variables.
func ConfigFromEnv() Config {
	return Config{
		VoxlPath:      os.Getenv(EnvVoxlPath),
		XvfbPath:      os.Getenv(EnvXvfbPath),
		Display:       os.Getenv(EnvDisplay),
		WindowManager: os.Getenv(EnvWindowManager),
		VoxlArgs:      strings.Fields(os.Getenv(EnvVoxlArgs)),
	}
}

// Options are the settings of one desktop. Zero values take the defaults.
type Options struct {
	// Width and Height are the screen size in pixels.
	Width  int
	Height int
	// FPS caps the stream's frame rate.
	FPS int
	// ReadOnly makes voxl refuse input, clipboard writes and uploads from
	// every viewer.
	ReadOnly bool
}

// Status describes the desktop.
type Status struct {
	// State is one of the State constants.
	State string
	// Display is the X11 display, such as ":99".
	Display string
	Width   int
	Height  int
	FPS     int
	// ReadOnly reports whether the whole desktop is watch-only.
	ReadOnly bool
	// WindowManager is the window manager that was started, if any.
	WindowManager string
	// Restarts counts how often voxl was started again after exiting.
	Restarts int
	// Error is the most recent failure, with the process's last output.
	Error string
	// StartedAt is when the desktop was started; zero when stopped.
	StartedAt time.Time
}

// Upstream is where the agent finds voxl. It must never reach a caller.
type Upstream struct {
	// Addr is voxl's loopback address, "127.0.0.1:<port>".
	Addr string
	// Credential is the password voxl asks for, sent as a bearer token.
	Credential string
}

// Manager starts, supervises and stops the display stack. It is safe for
// concurrent use. All processes it starts share one process group, which is
// killed on Stop and also when the process holding the Manager dies.
type Manager struct {
	cfg Config

	opMu sync.Mutex // serializes Start and Stop

	mu      sync.Mutex
	run     *stack
	lastErr string // why the last Start failed
}

// New returns a Manager. It starts nothing until Start is called.
func New(cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 20 * time.Second
	}
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = 3 * time.Second
	}
	if cfg.RestartBackoff <= 0 {
		cfg.RestartBackoff = 500 * time.Millisecond
	}
	return &Manager{cfg: cfg}
}

// stack is one running desktop.
type stack struct {
	m        *Manager
	opts     Options
	voxlPath string
	xvfbPath string
	display  string
	wm       string
	password string
	started  time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // supervisors and health checks

	// startMu makes starting a process and stopping the stack exclusive: a
	// process is either started before teardown signals the group, and so
	// receives the signals, or not at all.
	startMu  sync.Mutex
	stopping bool

	// marker is set in the environment of every process of the stack, and
	// so inherited by everything they start. Teardown finds processes that
	// left the process group (with setsid) by it.
	marker string

	// The watchdog is the process group's leader. It kills the group when
	// its stdin, a pipe held by this process, reaches end of file.
	pgid         int
	watchdogPipe io.Closer
	watchdogDone chan struct{}

	readyOnce sync.Once
	readyCh   chan struct{} // closed when voxl first answers
	failOnce  sync.Once
	failCh    chan struct{} // closed when voxl keeps exiting before answering

	// Guarded by Manager.mu.
	port      int
	ready     bool
	everReady bool
	restarts  int
	lastErr   string
}

// proc is one started process.
type proc struct {
	cmd  *exec.Cmd
	out  *tail
	done chan struct{}
	err  error // valid once done is closed
}

func validate(o Options) error {
	if o.Width != 0 && (o.Width < 320 || o.Width > 3840) {
		return fmt.Errorf("%w: width must be 320-3840", ErrInvalidOptions)
	}
	if o.Height != 0 && (o.Height < 240 || o.Height > 2160) {
		return fmt.Errorf("%w: height must be 240-2160", ErrInvalidOptions)
	}
	if o.FPS != 0 && (o.FPS < 1 || o.FPS > 60) {
		return fmt.Errorf("%w: fps must be 1-60", ErrInvalidOptions)
	}
	return nil
}

func withDefaults(o Options) Options {
	if o.Width == 0 {
		o.Width = DefaultWidth
	}
	if o.Height == 0 {
		o.Height = DefaultHeight
	}
	if o.FPS == 0 {
		o.FPS = DefaultFPS
	}
	return o
}

// compatible reports whether a running desktop satisfies a request. Fields
// the request leaves at zero accept whatever is running. On an existing
// display (external) the size is not the manager's to choose, so it is not
// compared.
func compatible(running, want Options, external bool) bool {
	sizeOK := external ||
		((want.Width == 0 || want.Width == running.Width) &&
			(want.Height == 0 || want.Height == running.Height))
	return sizeOK &&
		(want.FPS == 0 || want.FPS == running.FPS) &&
		want.ReadOnly == running.ReadOnly
}

func lookup(configured, name, env string) (string, error) {
	target := configured
	if target == "" {
		target = name
	}
	p, err := exec.LookPath(target)
	if err != nil {
		return "", &MissingBinaryError{Name: name, Path: configured, Env: env}
	}
	return p, nil
}

// windowManagers are tried in order when none is configured.
var windowManagers = []string{"startxfce4", "openbox", "fluxbox", "icewm", "twm"}

// windowManager returns the command to run, or nil for none.
func (c Config) windowManager() ([]string, error) {
	if strings.EqualFold(strings.TrimSpace(c.WindowManager), "none") {
		return nil, nil
	}
	if argv := strings.Fields(c.WindowManager); len(argv) > 0 {
		p, err := exec.LookPath(argv[0])
		if err != nil {
			return nil, &MissingBinaryError{Name: "window manager", Path: argv[0], Env: EnvWindowManager}
		}
		argv[0] = p
		return argv, nil
	}
	for _, name := range windowManagers {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if name == "startxfce4" {
			// XFCE wants a session bus; give it one that ends with it.
			if dbus, err := exec.LookPath("dbus-launch"); err == nil {
				return []string{dbus, "--exit-with-session", p}, nil
			}
		}
		return []string{p}, nil
	}
	return nil, nil
}

// Start brings the desktop up and returns once voxl answers. It is
// idempotent: when a desktop that satisfies opts is already running, Start
// returns its status. A running desktop with other options is ErrConflict;
// Stop it first.
func (m *Manager) Start(ctx context.Context, opts Options) (Status, error) {
	if err := validate(opts); err != nil {
		return m.Status(), err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	running := m.run
	m.mu.Unlock()
	if running != nil {
		if !compatible(running.opts, opts, m.cfg.Display != "") {
			return m.Status(), ErrConflict
		}
		return m.Status(), nil
	}

	st, err := m.launch(ctx, withDefaults(opts))
	if err != nil {
		if st != nil {
			m.teardown(st)
		}
		m.mu.Lock()
		m.lastErr = err.Error()
		m.mu.Unlock()
		return m.Status(), err
	}
	return m.Status(), nil
}

// launch starts every process and waits for voxl. On error the caller tears
// down the returned stack, if any.
func (m *Manager) launch(ctx context.Context, opts Options) (*stack, error) {
	voxlPath, err := lookup(m.cfg.VoxlPath, "voxl", EnvVoxlPath)
	if err != nil {
		return nil, err
	}
	xvfbPath := ""
	if m.cfg.Display == "" {
		if xvfbPath, err = lookup(m.cfg.XvfbPath, "Xvfb", EnvXvfbPath); err != nil {
			return nil, err
		}
	}
	var wm []string
	if m.cfg.Display == "" {
		if wm, err = m.cfg.windowManager(); err != nil {
			return nil, err
		}
	}
	sh, err := lookup("", "sh", "")
	if err != nil {
		return nil, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("desktop: generating the voxl credential: %w", err)
	}
	marker := make([]byte, 12)
	if _, err := rand.Read(marker); err != nil {
		return nil, fmt.Errorf("desktop: %w", err)
	}

	st := &stack{
		m:        m,
		opts:     opts,
		voxlPath: voxlPath,
		xvfbPath: xvfbPath,
		display:  m.cfg.Display,
		password: hex.EncodeToString(secret),
		marker:   hex.EncodeToString(marker),
		started:  time.Now(),
		readyCh:  make(chan struct{}),
		failCh:   make(chan struct{}),
	}
	st.ctx, st.cancel = context.WithCancel(context.Background())
	if err := st.startWatchdog(sh); err != nil {
		st.cancel()
		return nil, err
	}
	m.mu.Lock()
	m.run = st
	m.lastErr = ""
	m.mu.Unlock()

	deadline := time.NewTimer(m.cfg.StartTimeout)
	defer deadline.Stop()

	if st.display == "" {
		xvfb, err := st.startXvfb(ctx, deadline.C)
		if err != nil {
			return st, err
		}
		st.wg.Add(1)
		go st.supervise("Xvfb", xvfb, func() (*proc, error) {
			// The display number has to stay the same: programs already
			// running on the desktop were told to use it. The Xvfb that
			// died may have left its lock and socket behind, which would
			// make the new one refuse the display.
			display := st.currentDisplay()
			clearDisplayLock(display)
			return st.startProc("Xvfb", st.xvfbPath, st.xvfbArgs(display), os.Environ(), nil)
		}, st.noteExit)
	}
	if len(wm) > 0 {
		name := wm[0]
		for _, known := range windowManagers {
			if strings.HasSuffix(wm[len(wm)-1], "/"+known) {
				name = known
			}
		}
		m.mu.Lock()
		st.wm = name
		m.mu.Unlock()
		env := setEnv(os.Environ(), "DISPLAY", st.display)
		st.wg.Add(1)
		go st.supervise("window manager", nil, func() (*proc, error) {
			return st.startProc("window manager", wm[0], wm[1:], env, nil)
		}, func(msg string) { m.cfg.Logger.Warn(msg) })
	}
	st.wg.Add(1)
	go st.supervise("voxl", nil, st.startVoxl, st.noteVoxlExit)

	select {
	case <-st.readyCh:
		m.cfg.Logger.Info("desktop started", "display", st.display, "width", opts.Width, "height", opts.Height, "fps", opts.FPS)
		return st, nil
	case <-st.failCh:
		return st, errors.New("desktop: voxl keeps exiting before it answers: " + st.voxlError())
	case <-deadline.C:
		msg := "desktop: voxl did not answer within " + m.cfg.StartTimeout.String()
		if e := st.voxlError(); e != "" {
			msg += ": " + e
		}
		return st, errors.New(msg)
	case <-ctx.Done():
		return st, fmt.Errorf("desktop: start cancelled: %w", ctx.Err())
	}
}

// watchdogScript waits for its stdin to close, which happens when the
// process holding the Manager exits for any reason, and then ends the group.
// Before the final kill it also kills the processes that carry the stack's
// marker but left the group (with setsid), where /proc lists them.
const watchdogScript = `trap '' TERM INT HUP; read -r _; kill -TERM 0 2>/dev/null; sleep 2
for p in /proc/[0-9]*; do
  n=${p#/proc/}
  [ "$n" = "$$" ] && continue
  tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -qx "` + envMarker + `=$` + envMarker + `" && kill -KILL "$n" 2>/dev/null
done
kill -KILL 0`

func (st *stack) startWatchdog(sh string) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("desktop: %w", err)
	}
	cmd := exec.Command(sh, "-c", watchdogScript)
	cmd.Env = st.env(os.Environ())
	cmd.Stdin = pr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return fmt.Errorf("desktop: starting the process group: %w", err)
	}
	pr.Close()
	st.pgid = cmd.Process.Pid
	st.watchdogPipe = pw
	st.watchdogDone = make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(st.watchdogDone)
	}()
	return nil
}

func (st *stack) redact(s string) string {
	return strings.ReplaceAll(s, st.password, "[redacted]")
}

// envMarker is the variable that carries the stack's marker.
const envMarker = "FARSTAR_DESKTOP_STACK"

// env returns env with the stack's marker set.
func (st *stack) env(env []string) []string {
	return setEnv(env, envMarker, st.marker)
}

func (st *stack) currentDisplay() string {
	st.m.mu.Lock()
	defer st.m.mu.Unlock()
	return st.display
}

// clearDisplayLock removes the lock file and socket an X server left for
// display when it died without cleaning up. A lock whose process is alive
// belongs to a running server and is left alone.
func clearDisplayLock(display string) {
	n, ok := strings.CutPrefix(display, ":")
	if !ok || n == "" {
		return
	}
	if _, err := strconv.Atoi(n); err != nil {
		return
	}
	lock := "/tmp/.X" + n + "-lock"
	raw, err := os.ReadFile(lock)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
		if err := syscall.Kill(pid, 0); err == nil || errors.Is(err, syscall.EPERM) {
			return
		}
	}
	_ = os.Remove(lock)
	_ = os.Remove("/tmp/.X11-unix/X" + n)
}

// startProc starts a process in the stack's process group, capturing its
// recent output.
func (st *stack) startProc(name, path string, args, env []string, extra []*os.File) (*proc, error) {
	st.startMu.Lock()
	defer st.startMu.Unlock()
	if st.stopping {
		return nil, context.Canceled
	}
	if err := st.ctx.Err(); err != nil {
		return nil, err
	}
	out := &tail{max: 4096}
	cmd := exec.Command(path, args...)
	cmd.Env = st.env(env)
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.ExtraFiles = extra
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: st.pgid}
	// A grandchild holding the output pipe must not keep Wait from returning.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("desktop: starting %s: %w", name, err)
	}
	p := &proc{cmd: cmd, out: out, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// exitMessage describes why a process ended, with its last output.
func (st *stack) exitMessage(name string, p *proc) string {
	msg := name + " did not start properly"
	select {
	case <-p.done:
		msg = name + " exited"
		if p.err != nil {
			msg += " (" + p.err.Error() + ")"
		}
	default:
	}
	if out := p.out.String(); out != "" {
		msg += ": " + out
	}
	return st.redact(msg)
}

// supervise restarts a process whenever it exits, with backoff, until the
// stack is stopped. p is the already running process, or nil to start one.
func (st *stack) supervise(name string, p *proc, start func() (*proc, error), onExit func(msg string)) {
	defer st.wg.Done()
	const maxBackoff = 15 * time.Second
	backoff := st.m.cfg.RestartBackoff
	// pause waits before the next start and reports whether to go on.
	pause := func() bool {
		select {
		case <-st.ctx.Done():
			return false
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
		return true
	}
	for {
		if p == nil {
			var err error
			if p, err = start(); err != nil {
				if st.ctx.Err() != nil {
					return
				}
				onExit(st.redact(err.Error()))
				p = nil
				if !pause() {
					return
				}
				continue
			}
		}
		began := time.Now()
		select {
		case <-p.done:
		case <-st.ctx.Done():
			<-p.done // teardown kills the group
			return
		}
		if st.ctx.Err() != nil {
			return
		}
		// A process that stayed up for a while was healthy.
		if time.Since(began) > 30*time.Second {
			backoff = st.m.cfg.RestartBackoff
		}
		onExit(st.exitMessage(name, p))
		p = nil
		if !pause() {
			return
		}
	}
}

func (st *stack) noteExit(msg string) {
	st.m.cfg.Logger.Warn("desktop: " + msg)
	st.m.mu.Lock()
	st.lastErr = msg
	st.m.mu.Unlock()
}

func (st *stack) noteVoxlExit(msg string) {
	st.m.cfg.Logger.Warn("desktop: "+msg, "restarting", true)
	st.m.mu.Lock()
	st.ready = false
	st.restarts++
	st.lastErr = msg
	giveUp := !st.everReady && st.restarts >= 3
	st.m.mu.Unlock()
	if giveUp {
		st.failOnce.Do(func() { close(st.failCh) })
	}
}

func (st *stack) voxlError() string {
	st.m.mu.Lock()
	defer st.m.mu.Unlock()
	return st.lastErr
}

func (st *stack) xvfbArgs(display string) []string {
	screen := fmt.Sprintf("%dx%dx24", st.opts.Width, st.opts.Height)
	args := []string{"-screen", "0", screen, "-nolisten", "tcp", "-shmem"}
	if display == "" {
		// Xvfb picks a free display and writes its number to fd 3 once it
		// accepts connections.
		return append([]string{"-displayfd", "3"}, args...)
	}
	return append([]string{display}, args...)
}

// startXvfb starts Xvfb on a free display and waits until it is ready.
func (st *stack) startXvfb(ctx context.Context, deadline <-chan time.Time) (*proc, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("desktop: %w", err)
	}
	defer pr.Close()
	p, err := st.startProc("Xvfb", st.xvfbPath, st.xvfbArgs(""), os.Environ(), []*os.File{pw})
	pw.Close()
	if err != nil {
		return nil, err
	}
	number := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(pr).ReadString('\n')
		number <- strings.TrimSpace(line)
	}()
	select {
	case n := <-number:
		if _, err := strconv.Atoi(n); err != nil {
			// It closed the descriptor without a number: it is on its way out.
			select {
			case <-p.done:
			case <-time.After(2 * time.Second):
			}
			return nil, errors.New("desktop: Xvfb did not report a display: " + st.exitMessage("Xvfb", p))
		}
		st.m.mu.Lock()
		st.display = ":" + n
		st.m.mu.Unlock()
		return p, nil
	case <-p.done:
		return nil, errors.New("desktop: " + st.exitMessage("Xvfb", p))
	case <-deadline:
		return nil, errors.New("desktop: Xvfb did not become ready within " + st.m.cfg.StartTimeout.String())
	case <-ctx.Done():
		return nil, fmt.Errorf("desktop: start cancelled: %w", ctx.Err())
	}
}

func (st *stack) voxlArgs(port int) []string {
	args := []string{
		"--addr=127.0.0.1",
		"--port=" + strconv.Itoa(port),
		"--framerate=" + strconv.Itoa(st.opts.FPS),
		"--max-kbps=8000",
		"--enable-clipboard=true",
		// Files have their own scope and API; the desktop does not add a
		// second way to them.
		"--file-transfers=none",
		"--enable-resize=false",
		"--title=Farstar desktop",
	}
	if st.opts.ReadOnly {
		args = append(args, "--read-only=true")
	}
	return append(args, st.m.cfg.VoxlArgs...)
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// setEnv returns env with key set to value, replacing any existing entry.
func setEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return append(out, key+"="+value)
}

func (st *stack) startVoxl() (*proc, error) {
	port, err := freePort()
	if err != nil {
		return nil, fmt.Errorf("desktop: finding a port for voxl: %w", err)
	}
	st.m.mu.Lock()
	display := st.display
	st.m.mu.Unlock()
	// The password travels in the environment, never in argv, where every
	// process in the sandbox could read it from the process list.
	env := setEnv(setEnv(os.Environ(), "DISPLAY", display), "VOXL_PASSWORD", st.password)
	p, err := st.startProc("voxl", st.voxlPath, st.voxlArgs(port), env, nil)
	if err != nil {
		return nil, err
	}
	st.m.mu.Lock()
	st.port = port
	st.ready = false
	st.m.mu.Unlock()
	st.wg.Add(1)
	go func() {
		defer st.wg.Done()
		st.watchHealth(p, port)
	}()
	return p, nil
}

// watchHealth marks voxl ready once it answers its health check.
//
// The port was free when it was picked, but another process may have taken
// it before voxl did. So an answer only counts when the socket that gave it
// belongs to a process of this stack; until then the proxy, which sends
// voxl's password, is not pointed at the port.
func (st *stack) watchHealth(p *proc, port int) {
	hc := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/healthz"
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	warned := false
	for {
		if st.healthy(hc, url) {
			owned, err := listenerOwnedBy(port, st.marker)
			if err == nil && owned {
				break
			}
			if !warned {
				warned = true
				st.m.cfg.Logger.Warn("desktop: another process answers on voxl's port; waiting for voxl", "port", port, "error", err)
			}
		}
		select {
		case <-p.done:
			return
		case <-st.ctx.Done():
			return
		case <-tick.C:
		}
	}
	select {
	case <-p.done:
		return // exited right after answering
	default:
	}
	st.m.mu.Lock()
	if st.port == port {
		st.ready = true
		st.everReady = true
	}
	st.m.mu.Unlock()
	st.readyOnce.Do(func() { close(st.readyCh) })
}

// healthy reports whether url answers 200. The request ends with the stack.
func (st *stack) healthy(hc *http.Client, url string) bool {
	req, err := http.NewRequestWithContext(st.ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// Stop ends the desktop and every process started for it. It is idempotent.
func (m *Manager) Stop() Status {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	st := m.run
	m.mu.Unlock()
	if st != nil {
		m.teardown(st)
		m.cfg.Logger.Info("desktop stopped")
	}
	return m.Status()
}

// Close stops the desktop. Call it when the Manager is no longer needed.
func (m *Manager) Close() { m.Stop() }

func (st *stack) signal(sig syscall.Signal) {
	if st.pgid > 1 {
		_ = syscall.Kill(-st.pgid, sig)
	}
}

func (m *Manager) teardown(st *stack) {
	st.startMu.Lock()
	st.stopping = true
	st.startMu.Unlock()
	st.cancel()
	st.signal(syscall.SIGTERM)
	stopped := make(chan struct{})
	go func() {
		st.wg.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(m.cfg.StopGrace):
	}
	// The watchdog ignores SIGTERM, so this also ends it, along with
	// anything that outlived the grace period.
	st.signal(syscall.SIGKILL)
	// Processes that left the group with setsid did not get the signals.
	// One of them may be a process a supervisor waits for.
	killMarked(st.marker)
	<-stopped
	_ = st.watchdogPipe.Close()
	<-st.watchdogDone
	if st.xvfbPath != "" {
		clearDisplayLock(st.currentDisplay())
	}
	m.mu.Lock()
	if m.run == st {
		m.run = nil
	}
	m.mu.Unlock()
}

// Status reports the desktop's state.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.run
	if st == nil {
		return Status{State: StateStopped, Error: m.lastErr}
	}
	s := Status{
		State:         StateRestarting,
		Display:       st.display,
		FPS:           st.opts.FPS,
		ReadOnly:      st.opts.ReadOnly,
		WindowManager: st.wm,
		Restarts:      st.restarts,
		Error:         st.lastErr,
		StartedAt:     st.started,
	}
	if m.cfg.Display == "" {
		s.Width, s.Height = st.opts.Width, st.opts.Height
	}
	switch {
	case st.ready:
		s.State = StateRunning
	case !st.everReady:
		s.State = StateStarting
	}
	return s
}

// Upstream returns where voxl listens and the credential it asks for, or
// ErrNotRunning when voxl is not answering. It is for the agent's proxy only.
func (m *Manager) Upstream() (Upstream, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.run == nil || !m.run.ready {
		return Upstream{}, ErrNotRunning
	}
	return Upstream{
		Addr:       net.JoinHostPort("127.0.0.1", strconv.Itoa(m.run.port)),
		Credential: m.run.password,
	}, nil
}
