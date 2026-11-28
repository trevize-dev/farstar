package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/signal"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/term"

	"farstar.sh/farstar/internal/agentapi"
)

type shellResult struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

func runShell(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	cwd := fs.String("cwd", "", "Working `directory` in the sandbox")
	var env keyValues
	fs.Var(&env, "env", "Environment variable as `KEY=VALUE` (repeatable)")
	pos, cmd, err := a.parse(c, fs, args, true)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	code, err := a.shell(ctx, pos[0], agentapi.PTYStart{Cmd: cmd, Cwd: *cwd, Env: env.m})
	if err != nil {
		return &exitWith{err: err, code: exitRemoteSetup}
	}
	if code < 0 {
		if !a.json {
			fmt.Fprintln(a.stderr, "farstar: the remote command was killed by a signal")
		}
		code = exitKilled
	}
	if code != 0 {
		return &remoteExit{code: code}
	}
	return nil
}

// shell runs a terminal session and returns the remote exit code. The local
// terminal is put in raw mode only for the duration of this call: every
// return path, including errors and signals, goes through the deferred
// restore.
func (a *app) shell(ctx context.Context, id string, start agentapi.PTYStart) (int, error) {
	sess, err := a.openSession(ctx, id, scopeExec)
	if err != nil {
		return 0, err
	}
	tok, err := sess.token(ctx)
	if err != nil {
		return 0, err
	}

	stdinFD, _ := fileDescriptor(a.stdin)
	stdoutFD, _ := fileDescriptor(a.stdout)
	interactive := !a.json && isTerminal(a.stdin) && isTerminal(a.stdout)
	if interactive {
		if cols, rows, err := term.GetSize(stdoutFD); err == nil {
			start.Cols, start.Rows = uint16(cols), uint16(rows)
		}
	}

	// A hangup or quit must unwind through the deferred restore below
	// rather than kill the process with the terminal still in raw mode.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if len(hangupSignals) > 0 {
		sigCtx, stop := signal.NotifyContext(ctx, hangupSignals...)
		defer stop()
		ctx = sigCtx
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 30*time.Second)
	conn, resp, err := websocket.Dial(dialCtx, sess.agentURL("/v1/pty", nil), &websocket.DialOptions{
		HTTPClient: a.http,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}},
	})
	dialCancel()
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols && resp.Body != nil {
			return 0, relayError(resp)
		}
		return 0, fmt.Errorf("could not open a terminal: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)

	startMsg, err := json.Marshal(start)
	if err != nil {
		return 0, err
	}
	if err := conn.Write(ctx, websocket.MessageText, startMsg); err != nil {
		return 0, fmt.Errorf("could not start the terminal: %w", err)
	}

	if interactive {
		state, err := term.MakeRaw(stdinFD)
		if err != nil {
			return 0, fmt.Errorf("could not put the terminal in raw mode: %w", err)
		}
		defer func() { _ = term.Restore(stdinFD, state) }()
		stopResize := watchResize(func() {
			cols, rows, err := term.GetSize(stdoutFD)
			if err != nil {
				return
			}
			msg, _ := json.Marshal(agentapi.PTYControl{Resize: &agentapi.PTYSize{Cols: uint16(cols), Rows: uint16(rows)}})
			_ = conn.Write(ctx, websocket.MessageText, msg)
		})
		defer stopResize()
	}

	// Local input to the remote terminal. In an interactive session this
	// goroutine is still blocked in Read when the session ends; the process
	// exits right after, so it is left behind on purpose.
	go func() {
		buf := make([]byte, 32<<10)
		last := byte('\n')
		for {
			n, err := a.stdin.Read(buf)
			if n > 0 {
				last = buf[n-1]
				if conn.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				if !interactive && errors.Is(err, io.EOF) {
					// End of a piped script: send end-of-input the way a
					// keyboard would. A second one is needed when the last
					// line was not terminated.
					eot := []byte{4}
					if last != '\n' {
						eot = []byte{4, 4}
					}
					_ = conn.Write(ctx, websocket.MessageBinary, eot)
				}
				return
			}
		}
	}()

	var collected bytes.Buffer
	out := a.stdout
	if a.json {
		out = &collected
	}
	exit, exited := 0, false
	var readErr error
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			readErr = err
			break
		}
		if typ == websocket.MessageBinary {
			if _, err := out.Write(data); err != nil {
				return 0, err
			}
			continue
		}
		var ctl agentapi.PTYControl
		if json.Unmarshal(data, &ctl) == nil && ctl.Exit != nil {
			exit, exited = *ctl.Exit, true
		}
	}
	if !exited {
		if ctx.Err() != nil {
			return 0, context.Canceled
		}
		var ce websocket.CloseError
		if errors.As(readErr, &ce) && ce.Reason != "" {
			return 0, fmt.Errorf("the terminal could not be started: %s", ce.Reason)
		}
		return 0, fmt.Errorf("the terminal connection was lost: %w", readErr)
	}
	if a.json {
		return exit, a.printJSON(shellResult{Output: collected.String(), ExitCode: exit})
	}
	return exit, nil
}
