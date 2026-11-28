package daytona

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// rememberToolbox caches the toolbox base URL from a sandbox DTO and returns
// it, or "" when the DTO has none or it is not acceptable. The toolbox API
// lives at {toolboxProxyUrl}/{sandboxId}.
func (d *Driver) rememberToolbox(sb *sandbox) string {
	if sb.ID == "" || sb.ToolboxProxyURL == "" {
		return ""
	}
	if err := d.checkToolboxURL(sb.ToolboxProxyURL); err != nil {
		return ""
	}
	base := strings.TrimRight(sb.ToolboxProxyURL, "/") + "/" + url.PathEscape(sb.ID)
	d.toolbox.Store(sb.ID, base)
	return base
}

// checkToolboxURL vets a toolbox proxy URL from the control API before the
// API key is sent to it: an absolute https URL (http only when the control
// API itself is plain http, as in a local setup) with a host and nothing in
// it that could carry or redirect the credentials.
func (d *Driver) checkToolboxURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("toolbox URL is not a URL: %w", err)
	}
	api, _ := url.Parse(d.apiURL)
	switch {
	case u.Scheme != "https" && !(u.Scheme == "http" && api != nil && api.Scheme == "http"):
		return fmt.Errorf("toolbox URL scheme %q is not https", u.Scheme)
	case u.Host == "" || u.Hostname() == "":
		return errors.New("toolbox URL has no host")
	case u.User != nil:
		return errors.New("toolbox URL carries user info")
	case u.RawQuery != "" || u.Fragment != "" || u.Opaque != "":
		return errors.New("toolbox URL carries a query or fragment")
	}
	return nil
}

// toolboxURL returns the toolbox base URL for a sandbox.
func (d *Driver) toolboxURL(ctx context.Context, id string) (string, error) {
	if base, ok := d.toolbox.Load(id); ok {
		return base, nil
	}
	sb, err := d.getRaw(ctx, id)
	if err != nil {
		return "", err
	}
	if sb.ToolboxProxyURL != "" {
		if err := d.checkToolboxURL(sb.ToolboxProxyURL); err != nil {
			return "", fmt.Errorf("Daytona returned an unusable toolbox URL for sandbox %s: %w", sb.ID, err)
		}
		if base := d.rememberToolbox(sb); base != "" {
			return base, nil
		}
	}
	// Older control planes leave toolboxProxyUrl out of the sandbox DTO.
	var out struct {
		URL string `json:"url"`
	}
	err = d.do(ctx, request{
		method: http.MethodGet,
		url:    d.apiURL + "/sandbox/" + url.PathEscape(sb.ID) + "/toolbox-proxy-url",
		out:    &out,
	})
	if err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", fmt.Errorf("Daytona returned no toolbox URL for sandbox %s", sb.ID)
	}
	if err := d.checkToolboxURL(out.URL); err != nil {
		return "", fmt.Errorf("Daytona returned an unusable toolbox URL for sandbox %s: %w", sb.ID, err)
	}
	sb.ToolboxProxyURL = out.URL
	return d.rememberToolbox(sb), nil
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// validEnvName reports whether name can be assigned in a POSIX shell.
func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// sessionCommand renders argv and env as the one line Daytona's session shell
// evaluates.
//
// A Daytona session is a long-lived shell, and the command is evaluated by
// that shell itself. Anything that changes or ends the shell at top level
// (`set -e`, `exit`, `return`) makes the exec call never return: no error, no
// exit code, until the client gives up. Measured on the live service:
// `set -e; true` hangs, `bash -c 'set -e; true'` returns in 0.35 s.
//
// So the argv is never handed to the session shell as shell text. It is
// passed, quoted, as arguments to a child `sh` that execs it. The session
// shell only ever sees one simple command, and a builtin such as `exit` in
// cmd[0] is looked up as a program (and fails with 127) instead of running in
// the session.
func sessionCommand(cmd []string, env map[string]string) (string, error) {
	if len(cmd) == 0 || cmd[0] == "" {
		return "", fmt.Errorf("empty command")
	}
	if strings.HasPrefix(cmd[0], "-") {
		// exec would read it as an option, and dash's exec has no "--".
		return "", fmt.Errorf("command %q starts with '-'", cmd[0])
	}
	var b strings.Builder
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !validEnvName(name) {
			return "", fmt.Errorf("invalid environment variable name %q", name)
		}
		if strings.ContainsRune(env[name], 0) {
			return "", fmt.Errorf("environment variable %s contains a NUL byte", name)
		}
		// Assignment prefixes apply to the child sh only.
		b.WriteString(name + "=" + shellQuote(env[name]) + " ")
	}
	b.WriteString(`sh -c 'exec "$@"' farstar-exec`)
	for _, arg := range cmd {
		if strings.ContainsRune(arg, 0) {
			return "", fmt.Errorf("command argument contains a NUL byte")
		}
		b.WriteString(" " + shellQuote(arg))
	}
	return b.String(), nil
}

// sessionExecResponse is the toolbox's SessionExecuteResponse.
type sessionExecResponse struct {
	CmdID    string `json:"cmdId"`
	ExitCode *int   `json:"exitCode"`
	// Output is the combined output; daemons before the stdout/stderr split
	// only send this.
	Output string `json:"output"`
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

// Exec runs cmd in the sandbox. cmd is an argv: it is executed as a program,
// not interpreted as shell text; pass []string{"sh", "-c", script} to run a
// script.
//
// Without a deadline on ctx the call is bounded by a ten minute default. When
// the bound is hit the command's session is deleted, which kills it.
//
// With opts.Detach the command is started and left running in its own
// session, which lives until the sandbox stops; the result is empty.
func (d *Driver) Exec(ctx context.Context, id string, cmd []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	const op = "exec"
	line, err := sessionCommand(cmd, opts.Env)
	if err != nil {
		return provider.ExecResult{}, errf(op, provider.KindInvalid, "%v", err)
	}
	ctx, cancel := withDefaultTimeout(ctx, d.execTimeout)
	defer cancel()

	base, err := d.toolboxURL(ctx, id)
	if err != nil {
		return provider.ExecResult{}, wrap(op, err)
	}
	// One session per call: sessions keep shell state, and a session left in
	// a bad state by one command must not poison the next.
	session := "farstar-exec-" + randomHex(8)
	if opts.Detach {
		session = "farstar-detach-" + randomHex(8)
	}
	err = d.do(ctx, request{
		method: http.MethodPost,
		url:    base + "/process/session",
		json:   map[string]string{"sessionId": session},
	})
	if err != nil {
		return provider.ExecResult{}, wrap(op, err)
	}
	// Deleting the session kills what runs in it, so a detached command
	// keeps its session unless it could not be started at all.
	keepSession := false
	defer func() {
		if !keepSession {
			d.deleteSession(base, session)
		}
	}()

	var res sessionExecResponse
	err = d.do(ctx, request{
		method: http.MethodPost,
		url:    base + "/process/session/" + url.PathEscape(session) + "/exec",
		json: map[string]any{
			"command":           line,
			"runAsync":          opts.Detach,
			"suppressInputEcho": true,
		},
		out:     &res,
		timeout: untilDeadline(ctx),
	})
	if err != nil {
		return provider.ExecResult{}, wrap(op, err)
	}
	if opts.Detach {
		keepSession = true
		return provider.ExecResult{}, nil
	}

	out := provider.ExecResult{Stdout: []byte(res.Stdout), Stderr: []byte(res.Stderr)}
	if res.Stdout == "" && res.Stderr == "" && res.Output != "" {
		out.Stdout = []byte(res.Output)
	}
	// The daemon omits exitCode when it is zero.
	if res.ExitCode != nil {
		out.ExitCode = *res.ExitCode
	}
	return out, nil
}

// deleteSession removes an exec session, killing anything still running in
// it. It uses its own deadline so it also runs after ctx has expired, which
// is exactly when a hung command has to be killed.
func (d *Driver) deleteSession(base, session string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_ = d.do(ctx, request{
		method: http.MethodDelete,
		url:    base + "/process/session/" + url.PathEscape(session),
	})
}

// untilDeadline is the time left on ctx, for a call that should run as long
// as its caller allows. ctx always has a deadline here.
func untilDeadline(ctx context.Context) time.Duration {
	dl, ok := ctx.Deadline()
	if !ok {
		return 0 // the per-call default
	}
	if left := time.Until(dl); left > 0 {
		return left
	}
	return time.Nanosecond
}

// WriteFile writes data to the absolute path p, creating parent directories
// and replacing an existing file. A non-zero mode sets the permission bits.
// data is streamed, not buffered.
//
// A mode that keeps the file from being read by group or others (0600,
// 0700, 0640) is never exposed under the toolbox's default mode: the file is
// uploaded into a fresh 0700 directory next to p, given its mode there, and
// then moved into place.
func (d *Driver) WriteFile(ctx context.Context, id, p string, data io.Reader, mode fs.FileMode) error {
	const op = "write_file"
	if !path.IsAbs(p) || hasControl(p) {
		return errf(op, provider.KindInvalid, "path %q must be absolute, without control characters", p)
	}
	if strings.HasSuffix(p, "/") {
		return errf(op, provider.KindInvalid, "path %q is a directory", p)
	}
	if data == nil {
		data = strings.NewReader("") // no data is an empty file
	}
	ctx, cancel := withDefaultTimeout(ctx, d.uploadTimeout)
	defer cancel()

	base, err := d.toolboxURL(ctx, id)
	if err != nil {
		return wrap(op, err)
	}

	perm := mode.Perm()
	target := p
	var stage string
	if perm != 0 && perm&0o044 != 0o044 {
		stage = path.Join(path.Dir(p), ".farstar-write-"+randomHex(8))
		err := d.do(ctx, request{
			method: http.MethodPost,
			url:    base + "/files/folder",
			query:  url.Values{"path": {stage}, "mode": {"0700"}},
		})
		if err != nil {
			return wrap(op, err)
		}
		defer func() {
			if stage == "" {
				return // moved into place
			}
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			_ = d.do(cctx, request{
				method: http.MethodDelete,
				url:    base + "/files",
				query:  url.Values{"path": {stage}, "recursive": {"true"}},
			})
		}()
		target = stage + "/file"
	}

	if err := d.upload(ctx, base, target, data); err != nil {
		return wrap(op, err)
	}

	if perm != 0 {
		err = d.do(ctx, request{
			method: http.MethodPost,
			url:    base + "/files/permissions",
			query:  url.Values{"path": {target}, "mode": {fmt.Sprintf("%04o", perm)}},
		})
		if err != nil {
			return wrap(op, err)
		}
	}
	if stage != "" {
		err = d.do(ctx, request{
			method: http.MethodPost,
			url:    base + "/files/move",
			query:  url.Values{"source": {target}, "destination": {p}},
		})
		if err != nil {
			return wrap(op, err)
		}
		// The move is done; removing the empty directory is the deferred
		// cleanup's job either way.
	}
	return nil
}

// upload streams data as a multipart body to the toolbox's upload-v2 at
// target. It returns only after the goroutine feeding the request has
// stopped reading data, so the caller owns data again.
func (d *Driver) upload(ctx context.Context, base, target string, data io.Reader) error {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	done := make(chan struct{})
	go func() {
		defer close(done)
		part, err := mw.CreateFormFile("file", path.Base(target))
		if err == nil {
			_, err = io.Copy(part, data)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	err := d.do(ctx, request{
		method:      http.MethodPost,
		url:         base + "/files/upload-v2",
		query:       url.Values{"path": {target}},
		body:        pr,
		contentType: mw.FormDataContentType(),
		timeout:     untilDeadline(ctx),
	})
	// Unblock the writer goroutine if the request ended before the body did,
	// and wait for it to let go of data.
	pr.CloseWithError(io.ErrClosedPipe)
	<-done
	return err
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
