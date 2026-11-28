package agentapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Client reaches one sandbox's agent through a relay.
type Client struct {
	// RelayURL is the relay's base URL, such as https://relay.example.com.
	RelayURL string
	// Sandbox is the Farstar sandbox ID.
	Sandbox string
	// Token is a sandbox token with the scopes the calls need.
	Token string
	// HTTP is the client to use; nil means http.DefaultClient.
	HTTP *http.Client
}

// StatusError is returned for non-2xx responses.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("farstar: %d %s: %s", e.Code, http.StatusText(e.Code), e.Message)
}

// ExecError is an error event of the exec stream: the command did not run to
// an exit code. ExecStream and Exec return it; use errors.As to get it.
type ExecError struct {
	// Reason is the agent's stable code, such as ReasonTimeout or
	// ReasonStartFailed. Agents older than the field send none.
	Reason string
	// Message is the agent's description of the failure.
	Message string
}

func (e *ExecError) Error() string { return "farstar: exec: " + e.Message }

// TimedOut reports whether the command was killed for running past its
// timeout. An agent that sends no reason is recognised by its message.
func (e *ExecError) TimedOut() bool {
	if e.Reason != "" {
		return e.Reason == ReasonTimeout
	}
	return strings.Contains(e.Message, "command timed out")
}

// sandboxURL is the relay address of the sandbox, without a trailing slash.
// A RelayURL that ends in "/" is accepted.
func (c *Client) sandboxURL() string {
	return strings.TrimRight(c.RelayURL, "/") + "/v1/sandboxes/" + url.PathEscape(c.Sandbox)
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body io.Reader) (*http.Response, error) {
	u := c.sandboxURL() + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var eb ErrorBody
		msg := string(bytes.TrimSpace(raw))
		if json.Unmarshal(raw, &eb) == nil && eb.Error != "" {
			msg = eb.Error
		}
		return nil, &StatusError{Code: resp.StatusCode, Message: msg}
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	resp, err := c.do(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// Status reports whether the sandbox's agent is connected to the relay.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	return s, c.getJSON(ctx, "/status", nil, &s)
}

// Info returns the agent's description of itself.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var i Info
	return i, c.getJSON(ctx, "/agent/v1/info", nil, &i)
}

// ExecStream runs a command and calls fn for every output event. It returns
// the exit code. When the agent reports that the command did not run to an
// exit code (it timed out, or could not start), the error is an *ExecError.
func (c *Client) ExecStream(ctx context.Context, req ExecRequest, fn func(ExecEvent) error) (int, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/agent/v1/exec", nil, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		var ev ExecEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return 0, fmt.Errorf("farstar: bad exec event: %w", err)
		}
		switch ev.Type {
		case EventExit:
			return ev.Code, nil
		case EventError:
			return 0, &ExecError{Reason: ev.Reason, Message: ev.Message}
		default:
			if fn != nil {
				if err := fn(ev); err != nil {
					return 0, err
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("farstar: exec stream ended without an exit event")
}

// Exec runs a command and collects its output.
func (c *Client) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	var res ExecResult
	code, err := c.ExecStream(ctx, req, func(ev ExecEvent) error {
		switch ev.Type {
		case EventStdout:
			res.Stdout = append(res.Stdout, ev.Data...)
		case EventStderr:
			res.Stderr = append(res.Stderr, ev.Data...)
		}
		return nil
	})
	res.ExitCode = code
	return res, err
}

// ReplaceToken hands the agent a new agent-scope token. The agent
// re-authenticates its live tunnels with it, so they stay open past the old
// token's expiry, and uses it for every later reconnect. The client's own
// Token must carry the agent scope.
func (c *Client) ReplaceToken(ctx context.Context, newToken string) (TokenResponse, error) {
	var out TokenResponse
	body, err := json.Marshal(TokenRequest{Token: newToken})
	if err != nil {
		return out, err
	}
	resp, err := c.do(ctx, http.MethodPut, "/agent/v1/token", nil, bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

func pathQuery(path string) url.Values { return url.Values{"path": {path}} }

// ReadFile returns the contents of an absolute path in the sandbox.
func (c *Client) ReadFile(ctx context.Context, path string) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, "/agent/v1/files", pathQuery(path), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// WriteFile writes data to an absolute path, creating parent directories.
func (c *Client) WriteFile(ctx context.Context, path string, data io.Reader, mode fs.FileMode) error {
	q := pathQuery(path)
	q.Set("mode", strconv.FormatUint(uint64(mode.Perm()), 8))
	resp, err := c.do(ctx, http.MethodPut, "/agent/v1/files", q, data)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// DeleteFile removes a file or directory tree.
func (c *Client) DeleteFile(ctx context.Context, path string) error {
	resp, err := c.do(ctx, http.MethodDelete, "/agent/v1/files", pathQuery(path), nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// ListFiles lists a directory.
func (c *Client) ListFiles(ctx context.Context, path string) ([]FileEntry, error) {
	var out []FileEntry
	return out, c.getJSON(ctx, "/agent/v1/files/list", pathQuery(path), &out)
}

// DesktopStart starts the sandbox's desktop and waits until it can be
// streamed. Starting a desktop that already runs with these options returns
// its status. It needs the desktop scope.
func (c *Client) DesktopStart(ctx context.Context, req DesktopStartRequest) (DesktopStatus, error) {
	var st DesktopStatus
	body, err := json.Marshal(req)
	if err != nil {
		return st, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/agent/v1/desktop/start", nil, bytes.NewReader(body))
	if err != nil {
		return st, err
	}
	defer resp.Body.Close()
	return st, json.NewDecoder(resp.Body).Decode(&st)
}

// DesktopStop stops the sandbox's desktop. It needs the desktop scope.
func (c *Client) DesktopStop(ctx context.Context) (DesktopStatus, error) {
	var st DesktopStatus
	resp, err := c.do(ctx, http.MethodPost, "/agent/v1/desktop/stop", nil, nil)
	if err != nil {
		return st, err
	}
	defer resp.Body.Close()
	return st, json.NewDecoder(resp.Body).Decode(&st)
}

// DesktopStatus reports the state of the sandbox's desktop. It needs the
// desktop or the desktop:view scope.
func (c *Client) DesktopStatus(ctx context.Context) (DesktopStatus, error) {
	var st DesktopStatus
	return st, c.getJSON(ctx, "/agent/v1/desktop/status", nil, &st)
}

// DesktopStreamURL returns the address of the desktop's stream. A browser
// shows the desktop there; programs reach the streamer's HTTP endpoints, such
// as "screenshot", below it with an Authorization header.
func (c *Client) DesktopStreamURL() string {
	return c.sandboxURL() + "/agent/v1/desktop/stream/"
}

// DesktopViewerLink returns a link that opens the desktop in a browser. The
// relay exchanges the token in it for a cookie and redirects, so the token
// does not stay in the address bar. Whoever has the link has the access of
// its token: sign one with only the desktop:view scope for a watch-only
// link, and give it a short expiry.
func DesktopViewerLink(relayURL, sandbox, token string) string {
	c := Client{RelayURL: relayURL, Sandbox: sandbox}
	return c.DesktopStreamURL() + "?token=" + url.QueryEscape(token)
}
