// Package agentapi defines the HTTP API the in-sandbox agent serves through
// the tunnel, and a Go client that reaches it through a relay.
package agentapi

import "time"

// UpgradeTCP is the Upgrade protocol name for raw TCP port forwarding.
const UpgradeTCP = "farstar-tcp"

// ExecRequest is the body of POST /v1/exec.
type ExecRequest struct {
	// Cmd is the program and its arguments. It is not run through a shell.
	Cmd []string `json:"cmd"`
	Cwd string   `json:"cwd,omitempty"`
	// Env is added to the agent's own environment.
	Env   map[string]string `json:"env,omitempty"`
	Stdin []byte            `json:"stdin,omitempty"`
	// TimeoutSeconds kills the command after this long; zero means no limit.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// Exec event types.
const (
	EventStdout = "stdout"
	EventStderr = "stderr"
	EventExit   = "exit"
	EventError  = "error"
)

// ExecEvent is one line of the POST /v1/exec response stream. The stream is
// newline-delimited JSON and always ends with an exit or error event.
type ExecEvent struct {
	Type string `json:"type"`
	// Data is output bytes for stdout and stderr events.
	Data []byte `json:"data,omitempty"`
	// Code is the exit code for exit events; -1 means killed by a signal.
	Code int `json:"code"`
	// Message explains an error event.
	Message string `json:"message,omitempty"`
	// Reason is a stable code for an error event: ReasonTimeout or
	// ReasonStartFailed. Clients should branch on it, not on Message.
	Reason string `json:"reason,omitempty"`
}

// Exec error reasons.
const (
	// ReasonTimeout means the command ran past its timeout and was killed.
	ReasonTimeout = "timeout"
	// ReasonStartFailed means the command could not be started.
	ReasonStartFailed = "start_failed"
)

// ExecResult is a collected command run.
type ExecResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Info is the response of GET /v1/info.
type Info struct {
	Version  string `json:"version"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
}

// FileEntry is one entry of GET /v1/files/list.
type FileEntry struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	Mode    uint32    `json:"mode"`
	IsDir   bool      `json:"is_dir"`
	ModTime time.Time `json:"mod_time"`
}

// PTYStart is the first WebSocket message a client sends on GET /v1/pty. It
// is a text message; later binary messages are terminal input.
type PTYStart struct {
	// Cmd defaults to the user's shell.
	Cmd  []string          `json:"cmd,omitempty"`
	Cwd  string            `json:"cwd,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
	Cols uint16            `json:"cols,omitempty"`
	Rows uint16            `json:"rows,omitempty"`
}

// PTYSize is a terminal size.
type PTYSize struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// PTYControl is a text message on the PTY WebSocket after the start message.
// Clients send Resize; the agent sends Exit once and then closes.
type PTYControl struct {
	Resize *PTYSize `json:"resize,omitempty"`
	Exit   *int     `json:"exit,omitempty"`
}

// Status is the relay's view of a sandbox's agent connection.
type Status struct {
	Connected bool     `json:"connected"`
	Classes   []string `json:"classes"`
}

// TokenRequest is the body of PUT /v1/token: the sandbox token the agent
// must use from now on. Only a caller holding an agent-scope token for the
// sandbox can reach the endpoint.
type TokenRequest struct {
	// Token is a sandbox token with the agent scope for the same sandbox.
	Token string `json:"token"`
}

// TokenResponse is the response of PUT /v1/token.
type TokenResponse struct {
	// ExpiresAt is when the new token expires.
	ExpiresAt time.Time `json:"expires_at"`
	// Tunnels is how many live relay tunnels were re-authenticated with the
	// new token and therefore stay open past the old token's expiry.
	Tunnels int `json:"tunnels"`
}

// ErrorBody is the JSON body of every error response.
type ErrorBody struct {
	Error string `json:"error"`
}

// HeaderDesktopAccess is set by the relay on every desktop request it
// forwards to the agent, from the caller's token scopes. The relay removes
// any value a caller sent. The agent treats a missing or unknown value as
// DesktopAccessView.
const HeaderDesktopAccess = "Farstar-Desktop-Access"

// Values of HeaderDesktopAccess.
const (
	// DesktopAccessControl lets the caller start, stop and drive the desktop.
	DesktopAccessControl = "control"
	// DesktopAccessView lets the caller watch the desktop only.
	DesktopAccessView = "view"
)

// DesktopStartRequest is the body of POST /v1/desktop/start. Zero values
// take the agent's defaults or, when a desktop is already running, accept it
// as it is.
type DesktopStartRequest struct {
	// Width and Height are the screen size in pixels.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	// FPS caps the stream's frame rate.
	FPS int `json:"fps,omitempty"`
	// ReadOnly makes the desktop watch-only for every viewer, including
	// those with the desktop scope.
	ReadOnly bool `json:"read_only,omitempty"`
}

// Desktop states reported in DesktopStatus.
const (
	DesktopStopped    = "stopped"
	DesktopStarting   = "starting"
	DesktopRunning    = "running"
	DesktopRestarting = "restarting"
)

// DesktopStatus is the response of the /v1/desktop/start, stop and status
// endpoints.
type DesktopStatus struct {
	// State is one of the Desktop state constants.
	State string `json:"state"`
	// Display is the X11 display inside the sandbox, such as ":99". Programs
	// started with DISPLAY set to it appear on the desktop.
	Display  string `json:"display,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	FPS      int    `json:"fps,omitempty"`
	ReadOnly bool   `json:"read_only"`
	// WindowManager is the window manager the agent started, if any.
	WindowManager string `json:"window_manager,omitempty"`
	// Restarts counts how often the streamer was restarted after exiting.
	Restarts int `json:"restarts"`
	// Error is the most recent failure, with the failed program's output.
	Error string `json:"error,omitempty"`
	// StartedAt is when the desktop was started.
	StartedAt *time.Time `json:"started_at,omitempty"`
}
