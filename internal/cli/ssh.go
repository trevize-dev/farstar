package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// sshPersist is how long the shared SSH connection stays up after the last
// command used it.
const sshPersist = "10m"

// sshTunnel reaches a Farstar server's loopback-only listeners through the
// user's own ssh client. One multiplexed master connection per host is kept
// in the background (ControlMaster, ControlPersist), so only the first
// command pays for the SSH handshake. Every TCP connection the CLI makes,
// to the control plane or to the relay, is an "ssh -W host:port" stdio
// forward over that master: the address is resolved and dialled on the
// server, so 127.0.0.1 there means the server's own loopback.
type sshTunnel struct {
	target      string // [user@]host, as for ssh
	socket      string
	interactive bool
	stderr      io.Writer

	mu    sync.Mutex
	ready bool
}

// sshCommand is the ssh binary; tests replace it.
var sshCommand = "ssh"

func (a *app) tunnel(target string) (*sshTunnel, error) {
	if a.sshTunnels == nil {
		a.sshTunnels = map[string]*sshTunnel{}
	}
	if t, ok := a.sshTunnels[target]; ok {
		return t, nil
	}
	sock, err := sshSocketPath(target)
	if err != nil {
		return nil, err
	}
	t := &sshTunnel{target: target, socket: sock, interactive: isTerminal(a.stdin), stderr: a.stderr}
	a.sshTunnels[target] = t
	return t, nil
}

// sshSocketPath is where the control socket of target lives. Unix socket
// paths are short (104 bytes on macOS), so it is a hash under a short,
// private directory.
func sshSocketPath(target string) (string, error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" || !filepath.IsAbs(dir) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".cache")
	}
	dir = filepath.Join(dir, "farstar", "ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(target))
	return filepath.Join(dir, hex.EncodeToString(sum[:6])), nil
}

func validSSHTarget(target string) error {
	if target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t\n'\"`$;&|<>") {
		return usagef("--ssh takes [user@]host as for ssh, got %q", target)
	}
	return nil
}

// ensure makes sure the master connection is up.
func (t *sshTunnel) ensure(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ready {
		return nil
	}
	if t.check(ctx) {
		t.ready = true
		return nil
	}
	// Two commands starting at once must not both open a master.
	unlock, err := lockSSH(t.socket + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if t.check(ctx) {
		t.ready = true
		return nil
	}
	args := []string{
		"-o", "ControlMaster=yes",
		"-o", "ControlPath=" + t.socket,
		"-o", "ControlPersist=" + sshPersist,
		"-o", "ServerAliveInterval=30",
		"-o", "ExitOnForwardFailure=yes",
	}
	if !t.interactive {
		args = append(args, "-o", "BatchMode=yes")
	}
	args = append(args, "-f", "-N", t.target)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, sshCommand, args...)
	if t.interactive {
		cmd.Stdin = os.Stdin // passwords and host key prompts
	}
	var stderr bytes.Buffer
	cmd.Stderr = io.MultiWriter(&stderr, t.stderr)
	if err := cmd.Run(); err != nil {
		return &cliError{
			code: "unavailable",
			msg:  fmt.Sprintf("cannot open an SSH connection to %s: %v", t.target, err),
			hint: "check that 'ssh " + t.target + "' works on its own",
			exit: exitError,
		}
	}
	t.ready = true
	return nil
}

// check reports whether a master is listening on the socket.
func (t *sshTunnel) check(ctx context.Context) bool {
	if _, err := os.Stat(t.socket); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, sshCommand, "-o", "ControlPath="+t.socket, "-O", "check", t.target).Run() == nil
}

// run runs a command on the host over the master and returns its stdout.
func (t *sshTunnel) run(ctx context.Context, remote string) ([]byte, error) {
	if err := t.ensure(ctx); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, sshCommand, "-o", "ControlPath="+t.socket, "-o", "ControlMaster=no", "-o", "BatchMode=yes", t.target, remote)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// close stops the master connection.
func (t *sshTunnel) close(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, sshCommand, "-o", "ControlPath="+t.socket, "-O", "exit", t.target).Run()
}

// dial opens a TCP connection to addr as seen from the host.
func (t *sshTunnel) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	if err := t.ensure(ctx); err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return nil, err
	}
	cmd := exec.Command(sshCommand, "-o", "ControlPath="+t.socket, "-o", "ControlMaster=no", "-o", "BatchMode=yes", "-W", addr, t.target)
	cmd.Stdin, cmd.Stdout = inR, outW
	c := &pipeConn{r: outR, w: inW, cmd: cmd, addr: addr, done: make(chan struct{})}
	cmd.Stderr = &c.stderr
	if err := cmd.Start(); err != nil {
		outR.Close()
		outW.Close()
		inR.Close()
		inW.Close()
		return nil, err
	}
	inR.Close()
	outW.Close()
	go func() {
		_ = cmd.Wait()
		close(c.done)
	}()
	return c, nil
}

// pipeConn is a net.Conn over the stdio of an "ssh -W" process.
type pipeConn struct {
	r, w   *os.File
	cmd    *exec.Cmd
	addr   string
	stderr lockedBuffer
	done   chan struct{}
	once   sync.Once
}

func (c *pipeConn) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if errors.Is(err, io.EOF) && n == 0 {
		// ssh reports a refused forward on stderr and exits.
		select {
		case <-c.done:
		case <-time.After(200 * time.Millisecond):
		}
		if msg := strings.TrimSpace(c.stderr.String()); msg != "" {
			return 0, fmt.Errorf("ssh tunnel to %s: %s", c.addr, msg)
		}
	}
	return n, err
}

func (c *pipeConn) Write(p []byte) (int, error) { return c.w.Write(p) }

func (c *pipeConn) Close() error {
	c.once.Do(func() {
		c.w.Close()
		c.r.Close()
		select {
		case <-c.done:
		case <-time.After(2 * time.Second):
			_ = c.cmd.Process.Kill()
		}
	})
	return nil
}

func (c *pipeConn) LocalAddr() net.Addr  { return pipeAddr("ssh") }
func (c *pipeConn) RemoteAddr() net.Addr { return pipeAddr(c.addr) }

func (c *pipeConn) SetDeadline(t time.Time) error {
	return errors.Join(c.r.SetReadDeadline(t), c.w.SetWriteDeadline(t))
}
func (c *pipeConn) SetReadDeadline(t time.Time) error  { return c.r.SetReadDeadline(t) }
func (c *pipeConn) SetWriteDeadline(t time.Time) error { return c.w.SetWriteDeadline(t) }

type pipeAddr string

func (a pipeAddr) Network() string { return "ssh" }
func (a pipeAddr) String() string  { return string(a) }

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
