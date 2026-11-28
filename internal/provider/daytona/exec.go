package daytona

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"

	"farstar.sh/farstar/internal/provider"
)

// rememberToolbox caches the toolbox base URL from a sandbox DTO. The toolbox
// API lives at {toolboxProxyUrl}/{sandboxId}.
func (d *Driver) rememberToolbox(sb *sandbox) {
	if sb.ID == "" || sb.ToolboxProxyURL == "" {
		return
	}
	d.toolbox.Store(sb.ID, strings.TrimRight(sb.ToolboxProxyURL, "/")+"/"+url.PathEscape(sb.ID))
}

// toolboxURL returns the toolbox base URL for a sandbox.
func (d *Driver) toolboxURL(ctx context.Context, id string) (string, error) {
	if v, ok := d.toolbox.Load(id); ok {
		return v.(string), nil
	}
	sb, err := d.getRaw(ctx, id)
	if err != nil {
		return "", err
	}
	if v, ok := d.toolbox.Load(sb.ID); ok {
		return v.(string), nil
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
	sb.ToolboxProxyURL = out.URL
	d.rememberToolbox(sb)
	v, _ := d.toolbox.Load(sb.ID)
	return v.(string), nil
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
	ctx, cancel := context.WithTimeout(ctx, d.execTimeout)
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
		timeout: d.execTimeout,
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

// WriteFile writes data to the absolute path p, creating parent directories
// and replacing an existing file. A non-zero mode sets the permission bits.
// data is streamed, not buffered.
func (d *Driver) WriteFile(ctx context.Context, id, p string, data io.Reader, mode fs.FileMode) error {
	const op = "write_file"
	if !path.IsAbs(p) || strings.ContainsRune(p, 0) {
		return errf(op, provider.KindInvalid, "path %q must be absolute", p)
	}
	if strings.HasSuffix(p, "/") {
		return errf(op, provider.KindInvalid, "path %q is a directory", p)
	}
	ctx, cancel := context.WithTimeout(ctx, d.uploadTimeout)
	defer cancel()

	base, err := d.toolboxURL(ctx, id)
	if err != nil {
		return wrap(op, err)
	}

	// Stream a multipart body: the toolbox takes the file in a "file" part.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("file", path.Base(p))
		if err == nil {
			_, err = io.Copy(part, data)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	err = d.do(ctx, request{
		method:      http.MethodPost,
		url:         base + "/files/upload-v2",
		query:       url.Values{"path": {p}},
		body:        pr,
		contentType: mw.FormDataContentType(),
		timeout:     d.uploadTimeout,
	})
	// Unblock the writer goroutine if the request ended before the body did.
	pr.CloseWithError(io.ErrClosedPipe)
	if err != nil {
		return wrap(op, err)
	}

	if perm := mode.Perm(); perm != 0 {
		err = d.do(ctx, request{
			method: http.MethodPost,
			url:    base + "/files/permissions",
			query:  url.Values{"path": {p}, "mode": {fmt.Sprintf("%04o", perm)}},
		})
		if err != nil {
			return wrap(op, err)
		}
	}
	return nil
}
