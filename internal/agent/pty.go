package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"

	"farstar.sh/farstar/internal/agentapi"
)

// pty serves an interactive terminal over a WebSocket. Binary messages carry
// terminal bytes in both directions; text messages carry JSON control.
func (h *handler) pty(w http.ResponseWriter, r *http.Request) {
	// The relay authenticated the caller with a bearer token, which browsers
	// do not attach automatically, so there is no cross-site risk to guard.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	startCtx, startCancel := context.WithTimeout(ctx, 30*time.Second)
	typ, data, err := c.Read(startCtx)
	startCancel()
	if err != nil {
		return
	}
	var start agentapi.PTYStart
	if typ != websocket.MessageText || json.Unmarshal(data, &start) != nil {
		_ = c.Close(websocket.StatusUnsupportedData, "first message must be a JSON start message")
		return
	}
	argv := start.Cmd
	if len(argv) == 0 {
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		argv = []string{shell}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = start.Cwd
	// TERM is a default: the caller's own value wins.
	cmd.Env = mergeEnv(start.Env, "TERM=xterm-256color")
	size := &pty.Winsize{Cols: start.Cols, Rows: start.Rows}
	if size.Cols == 0 || size.Rows == 0 {
		size.Cols, size.Rows = 80, 24
	}
	term, err := pty.StartWithSize(cmd, size)
	if err != nil {
		_ = c.Close(websocket.StatusInternalError, truncate(err.Error(), 100))
		return
	}
	defer term.Close()

	// Terminal output to the client. A failed write means the client is
	// gone, which ends the session.
	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		buf := make([]byte, 32<<10)
		for {
			n, err := term.Read(buf)
			if n > 0 {
				if c.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
					cancel()
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// Client input and control to the terminal. A read error means the
	// client went away, which ends the session.
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		defer cancel()
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				if _, err := term.Write(data); err != nil {
					return
				}
				continue
			}
			var ctl agentapi.PTYControl
			if json.Unmarshal(data, &ctl) == nil && ctl.Resize != nil {
				_ = pty.Setsize(term, &pty.Winsize{Cols: ctl.Resize.Cols, Rows: ctl.Resize.Rows})
			}
		}
	}()

	exited := make(chan int, 1)
	go func() {
		err := cmd.Wait()
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			exited <- 0
		case errors.As(err, &exitErr):
			exited <- exitErr.ExitCode()
		default:
			exited <- -1
		}
	}()

	select {
	case code := <-exited:
		// Let buffered output drain before reporting the exit.
		select {
		case <-outputDone:
		case <-time.After(2 * time.Second):
		}
		msg, _ := json.Marshal(agentapi.PTYControl{Exit: &code})
		_ = c.Write(ctx, websocket.MessageText, msg)
		// Close performs the closing handshake, which the input goroutine's
		// pending Read takes part in; it then returns and cancels.
		_ = c.Close(websocket.StatusNormalClosure, "")
	case <-ctx.Done():
		// The shell leads its own session and process group (the pty
		// package starts it with setsid): kill the whole group, so its
		// children do not outlive the terminal.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
	}
	// Stop the input goroutine before the terminal is closed under it.
	cancel()
	c.CloseNow()
	<-inputDone
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
