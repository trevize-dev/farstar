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
type emitter struct {
	mu  sync.Mutex
	enc *json.Encoder
	rc  *http.ResponseController
}

func (e *emitter) emit(ev agentapi.ExecEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.enc.Encode(ev)
	_ = e.rc.Flush()
}

type eventWriter struct {
	e   *emitter
	typ string
}

func (w eventWriter) Write(p []byte) (int, error) {
	w.e.emit(agentapi.ExecEvent{Type: w.typ, Data: p})
	return len(p), nil
}

func mergeEnv(extra map[string]string) []string {
	env := os.Environ()
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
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
	if req.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
		defer cancel()
	}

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
	em := &emitter{enc: json.NewEncoder(w), rc: http.NewResponseController(w)}
	cmd.Stdout = eventWriter{em, agentapi.EventStdout}
	cmd.Stderr = eventWriter{em, agentapi.EventStderr}

	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		em.emit(agentapi.ExecEvent{Type: agentapi.EventExit, Code: cmd.ProcessState.ExitCode()})
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		em.emit(agentapi.ExecEvent{Type: agentapi.EventError, Message: "command timed out", Reason: agentapi.ReasonTimeout})
	case errors.As(err, &exitErr):
		em.emit(agentapi.ExecEvent{Type: agentapi.EventExit, Code: exitErr.ExitCode()})
	default:
		em.emit(agentapi.ExecEvent{Type: agentapi.EventError, Message: err.Error(), Reason: agentapi.ReasonStartFailed})
	}
}
