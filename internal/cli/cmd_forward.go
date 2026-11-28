package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"farstar.sh/farstar/internal/agentapi"
)

// halfCloseGrace is how long a forwarded connection stays open after the
// local side stops sending while the sandbox side is silent. The dial
// upgrade cannot signal a half-close, so this is what lets a client that
// shuts down its write side still receive the reply.
var halfCloseGrace = 10 * time.Second

type forwardResult struct {
	LocalAddress string `json:"local_address"`
	LocalPort    int    `json:"local_port"`
	SandboxID    string `json:"sandbox_id"`
	RemotePort   int    `json:"remote_port"`
}

func runForward(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 2); err != nil {
		return err
	}
	remoteStr, localStr, hasLocal := strings.Cut(pos[1], ":")
	remotePort, err := parsePort(remoteStr, false)
	if err != nil {
		return err
	}
	localPort := remotePort
	if hasLocal {
		if localPort, err = parsePort(localStr, true); err != nil {
			return err
		}
	}

	sess, err := a.openSession(ctx, pos[0], scopePorts)
	if err != nil {
		return err
	}
	// Fail now, not on the first connection, when the sandbox is unreachable.
	client, err := sess.client(ctx)
	if err != nil {
		return err
	}
	st, err := client.Status(ctx)
	if err != nil {
		return err
	}
	if !st.Connected {
		return failf("unavailable", "sandbox %s is not connected to its relay", sess.id())
	}

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)))
	if err != nil {
		return failf("unavailable", "cannot listen on 127.0.0.1:%d: %v", localPort, err)
	}
	defer ln.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stopClose()

	addr := ln.Addr().String()
	res := forwardResult{LocalAddress: addr, SandboxID: sess.id(), RemotePort: remotePort}
	if tcp, ok := ln.Addr().(*net.TCPAddr); ok {
		res.LocalPort = tcp.Port
	}
	if a.json {
		err = a.printJSON(res)
	} else {
		_, err = fmt.Fprintf(a.stdout, "Forwarding %s -> %s:%d (press Ctrl-C to stop)\n", addr, sess.id(), remotePort)
	}
	if err != nil {
		return err
	}

	var errMu sync.Mutex
	err = serveForward(ctx, ln, func(ctx context.Context) (io.ReadWriteCloser, error) {
		return sess.dialPort(ctx, remotePort)
	}, func(err error) {
		errMu.Lock()
		a.printError(classify(err))
		errMu.Unlock()
	})
	if ctx.Err() != nil {
		return nil // interrupted: the normal way to stop
	}
	return err
}

// maxForwardConns bounds the connections one forward carries at a time.
// Further clients wait in the listen backlog until one ends.
const maxForwardConns = 256

// serveForward accepts connections on ln and pipes each to a connection
// from dial, until ctx ends or ln fails for good. Every piped connection is
// closed and waited for before it returns, whatever ended it. A temporary
// accept error (such as running out of file descriptors) is waited out
// instead of ending the forward. onDialErr, when set, hears about
// connections whose sandbox side could not be reached.
func serveForward(ctx context.Context, ln net.Listener, dial func(context.Context) (io.ReadWriteCloser, error), onDialErr func(error)) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel() // ends the pipes of open connections
		wg.Wait()
	}()
	slots := make(chan struct{}, maxForwardConns)
	backoff := 5 * time.Millisecond
	for {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		conn, err := ln.Accept()
		if err != nil {
			<-slots
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || isTemporaryAccept(err) {
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return ctx.Err()
				}
				backoff = min(2*backoff, time.Second)
				continue
			}
			return err
		}
		backoff = 5 * time.Millisecond
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			remote, err := dial(ctx)
			if err != nil {
				_ = conn.Close()
				if ctx.Err() == nil && onDialErr != nil {
					onDialErr(err)
				}
				return
			}
			pipe(ctx, conn, remote)
		}()
	}
}

// isTemporaryAccept reports accept errors that go away on their own: the
// process or system ran out of file descriptors, or a connection was
// aborted before it was accepted.
func isTemporaryAccept(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ENOBUFS)
}

type exposeResult struct {
	SandboxID      string `json:"sandbox_id"`
	SandboxAddress string `json:"sandbox_address"`
	SandboxPort    int    `json:"sandbox_port"`
	LocalAddress   string `json:"local_address"`
	LocalPort      int    `json:"local_port"`
}

func runExpose(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 2); err != nil {
		return err
	}
	localStr, sandboxStr, hasSandbox := strings.Cut(pos[1], ":")
	localPort, err := parsePort(localStr, false)
	if err != nil {
		return err
	}
	sandboxPort := localPort
	if hasSandbox {
		if sandboxPort, err = parsePort(sandboxStr, false); err != nil {
			return err
		}
	}
	sess, err := a.openSession(ctx, pos[0], scopePorts)
	if err != nil {
		return err
	}
	client, err := sess.client(ctx)
	if err != nil {
		return err
	}
	exposure, err := client.Expose(ctx, sandboxPort)
	if err != nil {
		return failf("unavailable", "cannot expose port %d in sandbox %s: %v", sandboxPort, sess.id(), err)
	}
	defer exposure.Close()

	localAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort))
	res := exposeResult{
		SandboxID:      sess.id(),
		SandboxAddress: net.JoinHostPort("127.0.0.1", strconv.Itoa(sandboxPort)),
		SandboxPort:    sandboxPort,
		LocalAddress:   localAddr,
		LocalPort:      localPort,
	}
	if a.json {
		err = a.printJSON(res)
	} else {
		_, err = fmt.Fprintf(a.stdout, "Exposing %s as %s inside %s (press Ctrl-C to stop)\n", localAddr, res.SandboxAddress, sess.id())
	}
	if err != nil {
		return err
	}
	// Not fatal: the service may be started after the exposure.
	if probe, err := net.DialTimeout("tcp", localAddr, time.Second); err != nil {
		if !a.json {
			fmt.Fprintf(a.stderr, "farstar: warning: nothing is listening on %s yet; connections from the sandbox will be dropped until something is\n", localAddr)
		}
	} else {
		_ = probe.Close()
	}

	served := make(chan error, 1)
	go func() { served <- exposure.Serve(localAddr) }()
	select {
	case <-ctx.Done():
		_ = exposure.Close()
		<-served
		return nil // interrupted: the normal way to stop
	case err := <-served:
		return failf("unavailable", "the exposure of port %d in sandbox %s ended: %v", sandboxPort, sess.id(), err)
	}
}

// upgradeClient speaks HTTP/1.1 only. Protocol upgrades (101 Switching
// Protocols) do not exist in HTTP/2, which the default transport negotiates
// with any TLS relay that offers it.
var upgradeClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	TLSClientConfig:       &tls.Config{NextProtos: []string{"http/1.1"}},
	TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: 30 * time.Second,
}}

// dialPort opens a raw byte stream to a TCP port inside the sandbox using
// the relay's farstar-tcp upgrade.
func (s *session) dialPort(ctx context.Context, port int) (io.ReadWriteCloser, error) {
	tok, err := s.token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.agentURL("/v1/dial", url.Values{"port": {strconv.Itoa(port)}}), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", agentapi.UpgradeTCP)
	resp, err := upgradeClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, relayError(resp)
	}
	// After a 101 response net/http hands over the connection: the body is
	// readable and writable.
	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		resp.Body.Close()
		return nil, errors.New("the relay connection could not be upgraded to a byte stream")
	}
	return rwc, nil
}

// activityWriter records when data last passed through it.
type activityWriter struct {
	w    io.Writer
	last *atomic.Int64
}

func (w activityWriter) Write(p []byte) (int, error) {
	w.last.Store(time.Now().UnixNano())
	return w.w.Write(p)
}

// pipe copies between a local connection and a sandbox stream until either
// side ends or ctx is cancelled, then closes both.
func pipe(ctx context.Context, local net.Conn, remote io.ReadWriteCloser) {
	closeBoth := sync.OnceFunc(func() {
		_ = local.Close()
		_ = remote.Close()
	})
	defer closeBoth()
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()

	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	remoteDone := make(chan struct{})
	go func() {
		defer close(remoteDone)
		_, _ = io.Copy(activityWriter{w: local, last: &last}, remote)
		closeBoth()
	}()

	if _, err := io.Copy(remote, local); err == nil {
		// The local side finished sending. Keep delivering what the
		// sandbox still has to say, until it goes quiet.
		tick := time.NewTicker(halfCloseGrace / 10)
		defer tick.Stop()
	wait:
		for {
			select {
			case <-remoteDone:
				break wait
			case <-tick.C:
				if time.Since(time.Unix(0, last.Load())) > halfCloseGrace {
					break wait
				}
			}
		}
	}
	closeBoth()
	<-remoteDone
}

func defaultOpenBrowser(link string) error {
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return fmt.Errorf("refusing to open %q: not an http(s) link", link)
	}
	if u.RawQuery != "" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		// A query can carry a token, and xdg-open starts the browser with
		// the link as an argument, visible to every user of this machine
		// for as long as the browser runs. Point it at a private file that
		// forwards to the link instead. (open on macOS and the Windows
		// shell hand the link over without a long-lived argument.)
		page, err := writeRedirectPage(link)
		if err != nil {
			return err
		}
		link = page
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", link)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		cmd = exec.Command("xdg-open", link)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// redirectPageMaxAge is how long a page written by writeRedirectPage is kept
// before a later call removes it.
const redirectPageMaxAge = 2 * time.Minute

// writeRedirectPage writes a page that sends the browser on to link into a
// directory only the user can read, and returns its path. Pages older than
// redirectPageMaxAge are removed first.
func writeRedirectPage(link string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "farstar", "open")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > redirectPageMaxAge {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	js, err := json.Marshal(link) // escapes <, > and & as well
	if err != nil {
		return "", err
	}
	page := "<!doctype html><meta charset=utf-8><meta name=referrer content=no-referrer>" +
		"<meta http-equiv=refresh content=\"0;url=" + html.EscapeString(link) + "\">" +
		"<script>location.replace(" + string(js) + ")</script>\n"
	f, err := os.CreateTemp(dir, "open-*.html")
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(page); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return f.Name(), nil
}
