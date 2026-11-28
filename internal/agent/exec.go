package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"farstar.sh/farstar/internal/agentapi"
)

// emitter writes exec events as newline-delimited JSON, flushing each one so
// output reaches the caller as it is produced.
//
// Once a write fails the caller cannot get any more output, so the emitter
// calls fail, which kills the command, and drops every later event.
type emitter struct {
	mu   sync.Mutex
	enc  *json.Encoder
	rc   *http.ResponseController
	fail func()
	err  error
}

func (e *emitter) emit(ev agentapi.ExecEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return e.err
	}
	err := e.enc.Encode(ev)
	if err == nil {
		err = e.rc.Flush()
	}
	if err != nil {
		e.err = err
		if e.fail != nil {
			e.fail()
		}
	}
	return err
}

type eventWriter struct {
	e   *emitter
	typ string
}

func (w eventWriter) Write(p []byte) (int, error) {
	if err := w.e.emit(agentapi.ExecEvent{Type: w.typ, Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// mergeEnv returns the agent's environment with defaults and then extra
// added. A later entry wins, so extra overrides both.
func mergeEnv(extra map[string]string, defaults ...string) []string {
	env := append(os.Environ(), defaults...)
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// maxExecTimeout is the longest timeout an exec request can set. Longer ones,
// which would overflow a time.Duration, are clamped to it.
const maxExecTimeout = 100 * 365 * 24 * time.Hour

// execTimeout converts ExecRequest.TimeoutSeconds; zero or less is no limit.
func execTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	if int64(seconds) > int64(maxExecTimeout/time.Second) {
		return maxExecTimeout
	}
	return time.Duration(seconds) * time.Second
}

func (h *handler) exec(w http.ResponseWriter, r *http.Request) {
	var req agentapi.ExecRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if len(req.Cmd) == 0 {
		writeError(w, http.StatusBadRequest, "cmd is required")
		return
	}

	// The request context ends when the caller disconnects, which kills the
	// command: nobody is left to read its output.
	ctx := r.Context()
	if d := execTimeout(req.TimeoutSeconds); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	// The command also ends when its output can no longer be delivered.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	cmd := exec.CommandContext(ctx, req.Cmd[0], req.Cmd[1:]...)
	cmd.Dir = req.Cwd
	cmd.Env = mergeEnv(req.Env)
	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	killGroupOnCancel(cmd)
	// A command that leaves a background child holding its output pipes
	// must not hang the request after the command itself has exited.
	cmd.WaitDelay = 2 * time.Second

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	em := &emitter{enc: json.NewEncoder(w), rc: http.NewResponseController(w), fail: func() { stop(errCallerGone) }}
	cmd.Stdout = eventWriter{em, agentapi.EventStdout}
	cmd.Stderr = eventWriter{em, agentapi.EventStderr}

	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case errors.Is(context.Cause(ctx), errCallerGone):
		// Nobody is left to tell.
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		_ = em.emit(agentapi.ExecEvent{Type: agentapi.EventExit, Code: cmd.ProcessState.ExitCode()})
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		_ = em.emit(agentapi.ExecEvent{Type: agentapi.EventError, Message: "command timed out", Reason: agentapi.ReasonTimeout})
	case errors.As(err, &exitErr):
		_ = em.emit(agentapi.ExecEvent{Type: agentapi.EventExit, Code: exitErr.ExitCode()})
	default:
		_ = em.emit(agentapi.ExecEvent{Type: agentapi.EventError, Message: err.Error(), Reason: agentapi.ReasonStartFailed})
	}
}

// errCallerGone ends a command whose output could not be written.
var errCallerGone = errors.New("the caller stopped reading the output")
