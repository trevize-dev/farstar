package e2b

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

const (
	// envdPort is the port envd listens on inside every E2B sandbox.
	envdPort = 49983
	// keepalivePingSeconds asks envd to send a keepalive event on an idle
	// command stream, so proxies do not drop it. E2B's SDKs use 50.
	keepalivePingSeconds = "50"

	// defaultExecTimeout bounds a foreground Exec whose context has no
	// deadline. It is also sent to envd, which kills the command when it
	// passes.
	defaultExecTimeout = 10 * time.Minute
	// detachStartTimeout bounds how long a detached Exec waits for envd to
	// report that the process started.
	detachStartTimeout = 60 * time.Second
	// defaultWriteTimeout bounds a WriteFile whose context has no deadline.
	defaultWriteTimeout = 10 * time.Minute

	// maxOutput caps how much of each of stdout and stderr Exec keeps.
	// Anything beyond it is dropped; Exec is a bootstrap primitive.
	maxOutput = 16 << 20
	// maxEnvelope caps one Connect stream message.
	maxEnvelope = 32 << 20
	// maxErrorBody caps how much of an error response is read.
	maxErrorBody = 64 << 10

	// Connect streaming envelope flags.
	flagCompressed = 0x01
	flagEndStream  = 0x02
)

// session is what the driver needs to reach envd in one sandbox.
type session struct {
	token  string
	domain string
}

// processConfig is envd's process.ProcessConfig in proto3 JSON.
type processConfig struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args"`
	Envs map[string]string `json:"envs,omitempty"`
}

// startRequest is envd's process.StartRequest in proto3 JSON.
type startRequest struct {
	Process processConfig `json:"process"`
	Stdin   bool          `json:"stdin"`
}

// startResponse is envd's process.StartResponse in proto3 JSON. bytes fields
// are base64, which encoding/json decodes into []byte.
type startResponse struct {
	Event struct {
		Start *struct {
			PID uint32 `json:"pid"`
		} `json:"start"`
		Data *struct {
			Stdout []byte `json:"stdout"`
			Stderr []byte `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode int32  `json:"exitCode"`
			Exited   bool   `json:"exited"`
			Status   string `json:"status"`
			Error    string `json:"error"`
		} `json:"end"`
	} `json:"event"`
}

// endStream is the final message of a Connect stream.
type endStream struct {
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// cachedSession returns the envd session for a sandbox, asking the control
// API when the driver has not seen the sandbox before.
func (d *Driver) cachedSession(ctx context.Context, op, id string) (session, error) {
	if s, ok := d.sessions.Load(id); ok {
		return s, nil
	}
	detail, err := d.getDetail(ctx, op, id)
	if err != nil {
		return session{}, err
	}
	if detail.State == statePaused {
		return session{}, errf(op, provider.KindUnavailable, "sandbox %s is paused; call Start first", id)
	}
	return d.storeSession(id, detail.EnvdAccessToken, detail.Domain), nil
}

// storeSession remembers how to reach envd in a sandbox.
func (d *Driver) storeSession(id, token, domain string) session {
	if domain == "" {
		domain = d.domain
	}
	s := session{token: token, domain: domain}
	d.sessions.Store(id, s)
	return s
}

// defaultEnvdURL is the envd base URL of a sandbox: the port and the sandbox
// ID form the host name under the sandbox domain.
func defaultEnvdURL(id, domain string) string {
	return fmt.Sprintf("https://%d-%s.%s", envdPort, id, domain)
}

// sandboxIDPattern is what an E2B sandbox ID may look like. The ID becomes
// part of envd's host name, so anything else could redirect the request
// (and its access token) to another host.
var sandboxIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,62}$`)

// envdRequest builds a request to envd with the headers every call carries.
func (d *Driver) envdRequest(ctx context.Context, method, id string, s session, path string, body io.Reader) (*http.Request, error) {
	if !sandboxIDPattern.MatchString(id) {
		return nil, fmt.Errorf("sandbox id %q is not a valid E2B sandbox ID", id)
	}
	if !provider.ValidHostname(s.domain) {
		return nil, fmt.Errorf("sandbox domain %q is not a host name", s.domain)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.envdURL(id, s.domain)+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	// The proxy routes on the host name; E2B's SDKs send these as well, for
	// deployments that route on headers.
	req.Header.Set("E2b-Sandbox-Id", id)
	req.Header.Set("E2b-Sandbox-Port", strconv.Itoa(envdPort))
	if s.token != "" {
		req.Header.Set("X-Access-Token", s.token)
	}
	return req, nil
}

// connectKind classifies a Connect error code from envd.
func connectKind(code, message string) provider.Kind {
	switch code {
	case "invalid_argument", "out_of_range", "failed_precondition":
		return provider.KindInvalid
	case "unauthenticated", "permission_denied":
		return provider.KindAuth
	case "not_found":
		return provider.KindNotFound
	case "resource_exhausted":
		return provider.KindRateLimited
	case "unimplemented":
		return provider.KindUnsupported
	case "unavailable":
		if isSandboxGone(message) {
			return provider.KindNotFound
		}
	}
	return provider.KindUnavailable
}

// isSandboxGone reports whether a message is the E2B proxy saying it has no
// such running sandbox ("The sandbox was not found").
func isSandboxGone(message string) bool {
	return strings.Contains(message, "was not found")
}

// envdStatusKind classifies a non-2xx HTTP answer from envd or the proxy in
// front of it.
func envdStatusKind(se *statusError) provider.Kind {
	switch se.Status {
	case http.StatusBadRequest:
		return provider.KindInvalid
	case http.StatusUnauthorized, http.StatusForbidden:
		return provider.KindAuth
	case http.StatusNotFound:
		return provider.KindNotFound
	case http.StatusTooManyRequests:
		return provider.KindRateLimited
	case http.StatusNotImplemented:
		return provider.KindUnsupported
	case http.StatusBadGateway:
		if isSandboxGone(se.Message) {
			return provider.KindNotFound
		}
	case http.StatusInsufficientStorage:
		// The sandbox disk is full; the same write cannot succeed.
		return provider.KindInvalid
	}
	// A Connect error can also arrive as a plain HTTP error with its code
	// in the body.
	if se.Code != "" {
		if k := connectKind(se.Code, se.Message); k != provider.KindUnavailable {
			return k
		}
	}
	return provider.KindUnavailable
}

// envdFailure turns a failed envd call into a driver error. The proxy answers
// "not found" for a sandbox that is gone and also for one that is paused, so
// that case is checked against the control API before it is reported.
func (d *Driver) envdFailure(ctx context.Context, op, id string, kind provider.Kind, cause error) error {
	if kind == provider.KindAuth || kind == provider.KindNotFound {
		// Whatever is cached may be stale; look the sandbox up next time.
		d.sessions.Delete(id)
	}
	if kind == provider.KindNotFound {
		// The caller's context may already be spent; this lookup gets its own.
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), apiTimeout)
		defer cancel()
		detail, err := d.getDetail(lookupCtx, op, id)
		switch {
		case err == nil && detail.State == statePaused:
			return &provider.Error{Kind: provider.KindUnavailable, Provider: driverName, Op: op,
				Err: fmt.Errorf("sandbox %s is paused; call Start first: %w", id, cause)}
		case err == nil:
			// The sandbox exists and runs, so envd is just not reachable.
			kind = provider.KindUnavailable
		case provider.KindOf(err) != provider.KindNotFound:
			// Could not tell; do not claim the sandbox is gone.
			kind = provider.KindUnavailable
		}
	}
	return &provider.Error{Kind: kind, Provider: driverName, Op: op, Err: cause}
}

// envdHTTPFailure reads a non-2xx envd response and maps it.
func (d *Driver) envdHTTPFailure(ctx context.Context, op, id string, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	se := parseStatusError(resp.StatusCode, raw)
	return d.envdFailure(ctx, op, id, envdStatusKind(se), se)
}

// Exec runs one command in the sandbox through envd and, unless opts.Detach
// is set, waits for it and returns its output and exit code.
//
// cmd is executed directly, not through a shell. A foreground command is
// bounded by ctx, or by ten minutes when ctx has no deadline; envd kills the
// command when that time passes. A detached command has no time limit and
// keeps running after Exec returns. A command that was killed by a signal
// reports exit code -1.
func (d *Driver) Exec(ctx context.Context, id string, cmd []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	return d.exec(ctx, "exec", id, cmd, opts)
}

func (d *Driver) exec(ctx context.Context, op, id string, cmd []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	if id == "" {
		return provider.ExecResult{}, errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	if len(cmd) == 0 || cmd[0] == "" {
		return provider.ExecResult{}, errf(op, provider.KindInvalid, "command is empty")
	}
	s, err := d.cachedSession(ctx, op, id)
	if err != nil {
		return provider.ExecResult{}, err
	}

	var cancel context.CancelFunc
	switch {
	case opts.Detach:
		ctx, cancel = context.WithTimeout(ctx, detachStartTimeout)
	default:
		if _, ok := ctx.Deadline(); ok {
			ctx, cancel = context.WithCancel(ctx)
		} else {
			ctx, cancel = context.WithTimeout(ctx, defaultExecTimeout)
		}
	}
	// Cancelling also closes the stream, which is how a detached Exec lets
	// go of a process that keeps running.
	defer cancel()

	msg, err := json.Marshal(startRequest{
		Process: processConfig{Cmd: cmd[0], Args: append([]string{}, cmd[1:]...), Envs: opts.Env},
	})
	if err != nil {
		return provider.ExecResult{}, errf(op, provider.KindInvalid, "encode command: %w", err)
	}
	body := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(body[1:], uint32(len(msg)))
	body = append(body, msg...)

	req, err := d.envdRequest(ctx, http.MethodPost, id, s, "/process.Process/Start", bytes.NewReader(body))
	if err != nil {
		return provider.ExecResult{}, errf(op, provider.KindInvalid, "build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Keepalive-Ping-Interval", keepalivePingSeconds)
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(d.user+":")))
	if !opts.Detach {
		// envd kills the process when this passes. A detached process must
		// outlive the call, so it gets none.
		if deadline, ok := ctx.Deadline(); ok {
			ms := time.Until(deadline).Milliseconds()
			if ms < 1 {
				ms = 1
			}
			req.Header.Set("Connect-Timeout-Ms", strconv.FormatInt(ms, 10))
		}
	}

	resp, err := d.http.Do(req)
	if err != nil {
		return provider.ExecResult{}, transportErr(op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return provider.ExecResult{}, d.envdHTTPFailure(ctx, op, id, resp)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/connect+json") {
		return provider.ExecResult{}, errf(op, provider.KindUnavailable, "unexpected content type %q from envd", ct)
	}

	var res provider.ExecResult
	started := false
	r := bufio.NewReader(resp.Body)
	for {
		flags, payload, err := readEnvelope(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = fmt.Errorf("command stream ended before the process exited: %w", io.ErrUnexpectedEOF)
			}
			return res, transportErr(op, err)
		}
		if flags&flagCompressed != 0 {
			return res, errf(op, provider.KindUnavailable, "envd sent a compressed message that was not asked for")
		}
		if flags&flagEndStream != 0 {
			var end endStream
			if err := json.Unmarshal(payload, &end); err != nil {
				return res, errf(op, provider.KindUnavailable, "decode end of stream: %w", err)
			}
			if end.Error != nil {
				cause := fmt.Errorf("envd: %s: %s", end.Error.Code, end.Error.Message)
				return res, d.envdFailure(ctx, op, id, connectKind(end.Error.Code, end.Error.Message), cause)
			}
			return res, errf(op, provider.KindUnavailable, "command stream ended before the process exited")
		}

		var ev startResponse
		if err := json.Unmarshal(payload, &ev); err != nil {
			return res, errf(op, provider.KindUnavailable, "decode process event: %w", err)
		}
		switch {
		case ev.Event.Start != nil:
			started = true
			if opts.Detach {
				return provider.ExecResult{}, nil
			}
		case ev.Event.Data != nil:
			res.Stdout = appendCapped(res.Stdout, ev.Event.Data.Stdout)
			res.Stderr = appendCapped(res.Stderr, ev.Event.Data.Stderr)
		case ev.Event.End != nil:
			if !started {
				return res, errf(op, provider.KindUnavailable, "envd reported an exit without a start")
			}
			res.ExitCode = int(ev.Event.End.ExitCode)
			if msg := ev.Event.End.Error; msg != "" {
				// envd's reason the process ended badly (a signal, a wait
				// failure). Keep it where the caller looks for errors.
				if len(res.Stderr) > 0 && !bytes.HasSuffix(res.Stderr, []byte("\n")) {
					res.Stderr = appendCapped(res.Stderr, []byte("\n"))
				}
				res.Stderr = appendCapped(res.Stderr, []byte("envd: "+msg+"\n"))
				if res.ExitCode == 0 {
					res.ExitCode = -1 // an error is never success
				}
			}
			if !ev.Event.End.Exited && res.ExitCode == 0 {
				// Killed by a signal: there is no exit code, and zero would
				// read as success.
				res.ExitCode = -1
			}
			return res, nil
		}
	}
}

// readEnvelope reads one Connect streaming message: a flags byte, a
// big-endian uint32 length, and that many bytes.
func readEnvelope(r io.Reader) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:1]); err != nil {
		return 0, nil, err
	}
	if _, err := io.ReadFull(r, head[1:]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(head[1:])
	if size > maxEnvelope {
		return 0, nil, fmt.Errorf("stream message of %d bytes exceeds the %d byte limit", size, maxEnvelope)
	}
	// Grow the buffer as bytes arrive instead of trusting the header with
	// an up-front allocation of up to maxEnvelope.
	var buf bytes.Buffer
	n, err := io.CopyN(&buf, r, int64(size))
	if err != nil {
		if errors.Is(err, io.EOF) || n < int64(size) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return head[0], buf.Bytes(), nil
}

// appendCapped appends data to buf, dropping what would exceed maxOutput.
func appendCapped(buf, data []byte) []byte {
	if room := maxOutput - len(buf); len(data) > room {
		if room <= 0 {
			return buf
		}
		data = data[:room]
	}
	return append(buf, data...)
}

// WriteFile streams data to an absolute path in the sandbox through envd's
// POST /files, which creates parent directories and makes the configured
// user the owner. envd has no way to set permissions on upload, so a non-zero
// mode is applied afterwards with chmod; a zero mode leaves envd's default
// (0666 less the umask).
//
// A mode that keeps the file from being read by group or others (0600,
// 0700, 0640) is never exposed under envd's default: the file is uploaded
// into a fresh directory only the user can enter, given its mode there, and
// then moved into place.
func (d *Driver) WriteFile(ctx context.Context, id, p string, data io.Reader, mode fs.FileMode) error {
	const op = "write_file"
	if id == "" {
		return errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	if !strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || hasControl(p) {
		return errf(op, provider.KindInvalid, "path %q is not an absolute file path", p)
	}
	if data == nil {
		data = strings.NewReader("")
	}
	s, err := d.cachedSession(ctx, op, id)
	if err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultWriteTimeout)
		defer cancel()
	}

	perm := mode.Perm()
	target, private := p, privateMode(perm)
	var stage string
	if private {
		stage = path.Join(path.Dir(p), ".farstar-write-"+randomSuffix())
		if err := d.run(ctx, op, id, writePrepareScript, stage); err != nil {
			return err
		}
		defer func() {
			if stage == "" {
				return // moved into place
			}
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			_, _ = d.exec(cctx, op, id, []string{"rm", "-rf", "--", stage}, provider.ExecOptions{})
		}()
		target = stage + "/file"
	}

	if err := d.upload(ctx, op, id, s, target, data); err != nil {
		return err
	}

	switch {
	case private:
		if err := d.run(ctx, op, id, writeFinishScript, fmt.Sprintf("%04o", perm), target, p, stage); err != nil {
			return err
		}
		stage = ""
	case perm != 0:
		res, err := d.exec(ctx, op, id, []string{"chmod", fmt.Sprintf("%04o", perm), p}, provider.ExecOptions{})
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return errf(op, provider.KindUnavailable, "chmod %04o %s exited %d: %s", perm, p, res.ExitCode, bytes.TrimSpace(res.Stderr))
		}
	}
	return nil
}

// The scripts of a private WriteFile. prepare makes the staging directory
// (mode 0700) next to the target; finish sets the mode, moves the file into
// place and removes the directory.
const (
	writePrepareScript = `mkdir -p -- "$(dirname -- "$1")" && mkdir -m 700 -- "$1"`
	writeFinishScript  = `chmod -- "$1" "$2" && mv -f -- "$2" "$3" && rmdir -- "$4"`
)

// run runs a fixed script with sh, passing args as $1, $2, ..., and fails
// when it exits non-zero.
func (d *Driver) run(ctx context.Context, op, id, script string, args ...string) error {
	argv := append([]string{"sh", "-c", script, "farstar-write"}, args...)
	res, err := d.exec(ctx, op, id, argv, provider.ExecOptions{})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return errf(op, provider.KindUnavailable, "write step exited %d: %s", res.ExitCode, bytes.TrimSpace(res.Stderr))
	}
	return nil
}

// upload streams data to envd's POST /files at target. It returns only after
// the goroutine feeding the request has stopped reading data, so the caller
// owns data again.
func (d *Driver) upload(ctx context.Context, op, id string, s session, target string, data io.Reader) error {
	// Multipart is the upload form every envd version accepts. The body is
	// streamed through a pipe so the file is never held in memory. The part
	// carries the path as its file name, like E2B's SDKs; WriteFile has
	// already refused control characters, so it cannot break the header.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	done := make(chan struct{})
	go func() {
		defer close(done)
		part, err := mw.CreateFormFile("file", target)
		if err == nil {
			_, err = io.Copy(part, data)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	defer func() {
		// Unblock the writer if the request ended early, then wait for it.
		pr.CloseWithError(io.ErrClosedPipe)
		<-done
	}()

	q := url.Values{}
	q.Set("path", target)
	q.Set("username", d.user)
	req, err := d.envdRequest(ctx, http.MethodPost, id, s, "/files?"+q.Encode(), pr)
	if err != nil {
		return errf(op, provider.KindInvalid, "build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := d.http.Do(req)
	if err != nil {
		return transportErr(op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return d.envdHTTPFailure(ctx, op, id, resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	return nil
}

// privateMode reports whether perm keeps group or others from reading, so
// the file must never exist under a more open default mode.
func privateMode(perm fs.FileMode) bool {
	return perm != 0 && perm&0o044 != 0o044
}

// hasControl reports whether s holds an ASCII control character.
func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// randomSuffix returns 16 random hex characters.
func randomSuffix() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
