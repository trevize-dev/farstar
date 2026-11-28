package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Activity is the response of GET /v1/activity: what is going on in the
// sandbox. The control plane uses it to decide when a session's sandbox is
// idle, so it errs on the side of busy.
type Activity struct {
	// Busy is set while anything listed in Reasons is going on.
	Busy bool `json:"busy"`
	// Reasons names what keeps the sandbox busy: "exec", "terminal",
	// "port-forward", "listen", "desktop", "hold:NAME" or "process:NAME".
	Reasons []string `json:"reasons"`
	// LastActiveAt is the last time the sandbox was busy, or when the agent
	// started when it has not been busy since.
	LastActiveAt time.Time `json:"last_active_at"`
	// IdleSeconds is how long the sandbox has not been busy; zero while it
	// is. It is computed by the agent, so it does not depend on clocks
	// agreeing.
	IdleSeconds int64 `json:"idle_seconds"`
	// StartedAt is when the agent started.
	StartedAt time.Time `json:"started_at"`
}

// HoldRequest is the body of PUT /v1/activity/holds/{name}: keep the sandbox
// busy for TTLSeconds, or until the hold is released. Holding again renews
// it.
type HoldRequest struct {
	TTLSeconds int `json:"ttl_seconds"`
}

// Restart policies of a supervised process.
const (
	// RestartAlways restarts the process whenever it exits.
	RestartAlways = "always"
	// RestartOnFailure restarts it when it exits with a non-zero code or
	// is killed by a signal.
	RestartOnFailure = "on-failure"
	// RestartNever leaves it exited.
	RestartNever = "never"
)

// Kinds of process activity probes.
const (
	// ProbeOpencode asks an opencode 2.4 server for its running sessions
	// (GET /api/session/active). It is busy while any session runs.
	ProbeOpencode = "opencode"
	// ProbeHTTP sends GET to URL, which answers {"busy": true|false}.
	ProbeHTTP = "http"
)

// ProcessActivity says how the agent finds out whether a supervised process
// is working. When the probe cannot be answered, the agent falls back to the
// CPU time of the process and its children: busy while they use any.
type ProcessActivity struct {
	Kind string `json:"kind"`
	URL  string `json:"url"`
	// Username and Password are sent as HTTP Basic credentials.
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// ProcessSpec is the body of PUT /v1/processes/{name}: a long-running process
// the agent starts, restarts according to Restart, and starts again after the
// agent itself was restarted, including after the sandbox was stopped and
// started.
type ProcessSpec struct {
	// Cmd is the program and its arguments. It is not run through a shell.
	Cmd []string `json:"cmd"`
	Cwd string   `json:"cwd,omitempty"`
	// Env is added to the agent's own environment. It is stored in the
	// sandbox so the process can be started again; put no secret values
	// in it (secrets reach a sandbox as placeholders anyway).
	Env map[string]string `json:"env,omitempty"`
	// Restart is RestartAlways (the default), RestartOnFailure or
	// RestartNever.
	Restart string `json:"restart,omitempty"`
	// KeepAwake makes the sandbox count as busy whenever the process runs.
	KeepAwake bool `json:"keep_awake,omitempty"`
	// Activity, when set, makes the sandbox count as busy while the probe
	// reports the process busy.
	Activity *ProcessActivity `json:"activity,omitempty"`
}

// Process states.
const (
	ProcessRunning = "running"
	// ProcessBackoff means the process exited and will be restarted.
	ProcessBackoff = "backoff"
	ProcessExited  = "exited"
	// ProcessFailed means it could not be started at all.
	ProcessFailed  = "failed"
	ProcessStopped = "stopped"
)

// ProcessStatus describes a supervised process.
type ProcessStatus struct {
	Name  string `json:"name"`
	State string `json:"state"`
	PID   int    `json:"pid,omitempty"`
	// Cmd, Cwd and Restart are from the spec; environment values are not
	// returned.
	Cmd       []string `json:"cmd"`
	Cwd       string   `json:"cwd,omitempty"`
	Restart   string   `json:"restart"`
	EnvKeys   []string `json:"env_keys,omitempty"`
	KeepAwake bool     `json:"keep_awake,omitempty"`
	// Restarts counts restarts after unexpected exits.
	Restarts  int        `json:"restarts"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	ExitedAt  *time.Time `json:"exited_at,omitempty"`
	// ExitCode is the last exit code; -1 means killed by a signal. Unset
	// while running and for a process the agent adopted from an earlier
	// agent, whose exit code it cannot see.
	ExitCode *int `json:"exit_code,omitempty"`
	// Busy is the last result of the activity probe, unset without one.
	Busy *bool `json:"busy,omitempty"`
	// Error is the most recent failure to start.
	Error string `json:"error,omitempty"`
	// Log is the path of the process's log file in the sandbox.
	Log string `json:"log"`
}

func (c *Client) sendJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	resp, err := c.do(ctx, method, path, nil, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Activity reports what is going on in the sandbox. Any token for the
// sandbox may ask.
func (c *Client) Activity(ctx context.Context) (Activity, error) {
	var a Activity
	return a, c.getJSON(ctx, "/agent/v1/activity", nil, &a)
}

// Hold keeps the sandbox busy for ttl or until Release. It needs the exec
// scope.
func (c *Client) Hold(ctx context.Context, name string, ttl time.Duration) error {
	return c.sendJSON(ctx, http.MethodPut, "/agent/v1/activity/holds/"+url.PathEscape(name), HoldRequest{TTLSeconds: int(ttl / time.Second)}, nil)
}

// Release drops a hold. It needs the exec scope.
func (c *Client) Release(ctx context.Context, name string) error {
	return c.sendJSON(ctx, http.MethodDelete, "/agent/v1/activity/holds/"+url.PathEscape(name), nil, nil)
}

// StartProcess starts a supervised process. Starting one that runs with the
// same spec returns its status; a different spec replaces it. It needs the
// exec scope.
func (c *Client) StartProcess(ctx context.Context, name string, spec ProcessSpec) (ProcessStatus, error) {
	var st ProcessStatus
	return st, c.sendJSON(ctx, http.MethodPut, "/agent/v1/processes/"+url.PathEscape(name), spec, &st)
}

// Processes lists the supervised processes.
func (c *Client) Processes(ctx context.Context) ([]ProcessStatus, error) {
	var out []ProcessStatus
	return out, c.getJSON(ctx, "/agent/v1/processes", nil, &out)
}

// Process returns one supervised process.
func (c *Client) Process(ctx context.Context, name string) (ProcessStatus, error) {
	var st ProcessStatus
	return st, c.getJSON(ctx, "/agent/v1/processes/"+url.PathEscape(name), nil, &st)
}

// RestartProcess stops a supervised process and starts it again.
func (c *Client) RestartProcess(ctx context.Context, name string) (ProcessStatus, error) {
	var st ProcessStatus
	return st, c.sendJSON(ctx, http.MethodPost, "/agent/v1/processes/"+url.PathEscape(name)+"/restart", nil, &st)
}

// StopProcess stops a supervised process and forgets it.
func (c *Client) StopProcess(ctx context.Context, name string) error {
	return c.sendJSON(ctx, http.MethodDelete, "/agent/v1/processes/"+url.PathEscape(name), nil, nil)
}

// ProcessLogs returns the last lines of a supervised process's output
// (stdout and stderr together); lines <= 0 means 200.
func (c *Client) ProcessLogs(ctx context.Context, name string, lines int) ([]byte, error) {
	q := url.Values{}
	if lines > 0 {
		q.Set("tail", strconv.Itoa(lines))
	}
	resp, err := c.do(ctx, http.MethodGet, "/agent/v1/processes/"+url.PathEscape(name)+"/logs", q, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}
