package boat

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// defaultInlineMax is the largest file sent inline in PUT /files. boat takes
// up to 5 MiB there; anything larger goes through an upload URL.
const defaultInlineMax = 4 << 20

// maxCommandSeconds is the longest timeoutSeconds boat takes.
const maxCommandSeconds = 600

// commandStartWait is how long boat holds a command while the sandbox
// starts, on top of the command's own timeout.
const commandStartWait = 75 * time.Second

// maxMachineRetries bounds the retries of calls the sandbox machine could
// not take yet (starting, restoring its disk).
const maxMachineRetries = 10

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// commandLine renders argv and env as the one command string boat runs.
// The argv is never shell text: it is passed, quoted, to a child sh that
// execs it, so a builtin such as `exit` in cmd[0] is looked up as a program.
// Env becomes assignment prefixes of that sh. boat keeps every command
// string for 7 days in the sandbox's command history, so neither may carry a
// secret.
func commandLine(cmd []string, env map[string]string) (string, error) {
	if len(cmd) == 0 || cmd[0] == "" {
		return "", errors.New("empty command")
	}
	if strings.HasPrefix(cmd[0], "-") {
		return "", fmt.Errorf("command %q starts with '-'", cmd[0])
	}
	var b strings.Builder
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !envName.MatchString(name) {
			return "", fmt.Errorf("invalid environment variable name %q", name)
		}
		if strings.ContainsRune(env[name], 0) {
			return "", fmt.Errorf("environment variable %s contains a NUL byte", name)
		}
		b.WriteString(name + "=" + shellQuote(env[name]) + " ")
	}
	b.WriteString(`sh -c 'exec "$@"' farstar-exec`)
	for _, arg := range cmd {
		if strings.ContainsRune(arg, 0) {
			return "", errors.New("command argument contains a NUL byte")
		}
		b.WriteString(" " + shellQuote(arg))
	}
	return b.String(), nil
}

// commandResponse is boat's CommandResponse or CommandStartedResponse.
type commandResponse struct {
	ExitCode  *int    `json:"exitCode"`
	Signal    *string `json:"signal"`
	Stdout    string  `json:"stdout"`
	Stderr    string  `json:"stderr"`
	TimedOut  bool    `json:"timedOut"`
	OOMKilled bool    `json:"oomKilled"`
	ProcessID int     `json:"processId"`
}

// machineRetry reports whether a call the sandbox machine refused may be sent
// again as it is. sent says the call has an effect that may already have
// happened (a command): then only answers that prove it did not run count.
func machineRetry(err error, sent bool) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Code {
	case codeSandboxStarting, codeLegacyStarting:
		return true
	case codeDirectFailed, codeLegacyDirectFailed:
		restoring := ae.Message == "sandbox_restoring" || ae.detail("message") == "sandbox_restoring"
		if sent {
			return restoring
		}
		return restoring || ae.retryable()
	}
	return false
}

// machineCall sends a call that goes to the sandbox's machine, retrying the
// answers that say the machine is not ready yet.
func (d *Driver) machineCall(ctx context.Context, r request, sent bool) error {
	for attempt := 0; ; attempt++ {
		err := d.do(ctx, r)
		if err == nil || attempt >= maxMachineRetries || !machineRetry(err, sent) {
			return err
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			return err
		}
	}
}

// Exec runs cmd in the sandbox as the sandbox user `user` (passwordless sudo
// gives root). cmd is an argv: pass []string{"sh", "-c", script} to run a
// script.
//
// A command runs for at most 10 minutes (boat's limit), less when ctx ends
// sooner. With opts.Detach boat starts the command in the background and the
// call returns at once with an empty result; the command has no time limit.
func (d *Driver) Exec(ctx context.Context, id string, cmd []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	const op = "exec"
	if id == "" {
		return provider.ExecResult{}, errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	line, err := commandLine(cmd, opts.Env)
	if err != nil {
		return provider.ExecResult{}, errf(op, provider.KindInvalid, "%v", err)
	}
	ctx, cancel := withDefaultTimeout(ctx, d.execTimeout)
	defer cancel()
	p := "/sandboxes/" + url.PathEscape(id) + "/commands"

	if opts.Detach {
		var out commandResponse
		err := d.machineCall(ctx, request{op: op, method: http.MethodPost, path: p,
			json: map[string]any{"command": line, "detached": true}, out: &out,
			timeout: commandStartWait + d.callTimeout}, true)
		if err != nil {
			return provider.ExecResult{}, wrap(op, err)
		}
		return provider.ExecResult{}, nil
	}

	secs := maxCommandSeconds
	if left := untilDeadline(ctx); left > 0 {
		secs = int(math.Min(maxCommandSeconds, math.Max(1, math.Floor(left.Seconds()))))
	}
	var out commandResponse
	err = d.machineCall(ctx, request{op: op, method: http.MethodPost, path: p,
		json: map[string]any{"command": line, "timeoutSeconds": secs}, out: &out,
		timeout: time.Duration(secs)*time.Second + commandStartWait}, true)
	if err != nil {
		return provider.ExecResult{}, wrap(op, err)
	}
	res := provider.ExecResult{Stdout: []byte(out.Stdout), Stderr: []byte(out.Stderr)}
	switch {
	case out.TimedOut:
		return res, errf(op, provider.KindUnavailable, "command did not finish within %d s", secs)
	case out.ExitCode != nil:
		res.ExitCode = *out.ExitCode
	default:
		// Killed by a signal, or the out-of-memory killer.
		res.ExitCode = -1
		if out.OOMKilled {
			res.ExitCode = 137
		}
	}
	return res, nil
}

// File locations the files API accepts. A path elsewhere is written under
// /tmp and moved into place with a command.
var fileRoots = []string{"/home/user", "/tmp"}

func inFileRoots(p string) bool {
	for _, root := range fileRoots {
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
	}
	return false
}

// WriteFile writes data to the absolute path p, creating parent directories
// and replacing an existing file, as the sandbox user. A non-zero mode sets
// the permission bits.
//
// boat's files API only writes under /home/user and /tmp. A file for another
// place (such as /dev/shm) is written into a fresh 0700 directory under /tmp
// and moved into place with `mv`, which needs the sandbox user to be allowed
// to write there. A private mode (one that keeps group or others from
// reading, such as 0600) is staged the same way, so the file is never visible
// under the default mode.
//
// Files up to 4 MiB go inline; larger ones through a signed upload URL, to
// which no credentials are sent.
func (d *Driver) WriteFile(ctx context.Context, id, p string, data io.Reader, mode fs.FileMode) error {
	const op = "write_file"
	if id == "" {
		return errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	if !path.IsAbs(p) || hasControl(p) || strings.HasSuffix(p, "/") {
		return errf(op, provider.KindInvalid, "path %q must be an absolute file path without control characters", p)
	}
	clean := path.Clean(p)
	if clean == "/" {
		return errf(op, provider.KindInvalid, "path %q is a directory", p)
	}
	if data == nil {
		data = strings.NewReader("")
	}
	ctx, cancel := withDefaultTimeout(ctx, d.uploadTimeout)
	defer cancel()

	perm := mode.Perm()
	private := perm != 0 && perm&0o044 != 0o044
	target := clean
	var stage string
	if private || !inFileRoots(clean) {
		stage = "/tmp/.farstar-write-" + randomHex(8)
		err := d.machineCall(ctx, request{op: op, method: http.MethodPost,
			path: d.filesPath(id, "/folder"), json: map[string]string{"path": stage, "mode": "700"}}, false)
		if err != nil {
			return wrap(op, err)
		}
		defer func() {
			if stage == "" {
				return
			}
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			_ = d.do(cctx, request{op: op, method: http.MethodDelete, path: d.filesPath(id, ""),
				query: url.Values{"path": {stage}, "recursive": {"true"}}})
		}()
		target = stage + "/file"
	}

	if err := d.upload(ctx, id, target, data); err != nil {
		return wrap(op, err)
	}
	if perm != 0 {
		err := d.machineCall(ctx, request{op: op, method: http.MethodPost, path: d.filesPath(id, "/permissions"),
			json: map[string]string{"path": target, "mode": fmt.Sprintf("%03o", perm)}}, false)
		if err != nil {
			return wrap(op, err)
		}
	}
	if stage == "" {
		return nil
	}
	if inFileRoots(clean) {
		err := d.machineCall(ctx, request{op: op, method: http.MethodPost, path: d.filesPath(id, "/move"),
			json: map[string]any{"source": target, "destination": clean, "overwrite": true}}, false)
		if err != nil {
			return wrap(op, err)
		}
		return nil
	}
	res, err := d.Exec(ctx, id, []string{"sh", "-c", `mkdir -p -- "$1" && mv -f -- "$2" "$3"`, "farstar-write",
		path.Dir(clean), target, clean}, provider.ExecOptions{})
	if err != nil {
		return wrap(op, err)
	}
	if res.ExitCode != 0 {
		return errf(op, provider.KindInvalid, "cannot move the file to %s as the sandbox user (exit %d): %s",
			clean, res.ExitCode, strings.TrimSpace(string(res.Stderr)))
	}
	return nil
}

func (d *Driver) filesPath(id, sub string) string {
	return "/sandboxes/" + url.PathEscape(id) + "/files" + sub
}

// upload writes data to target: inline when it is small, else through an
// upload URL. A larger file is spooled to a temporary file first, so the
// upload has a known length.
func (d *Driver) upload(ctx context.Context, id, target string, data io.Reader) error {
	head, err := io.ReadAll(io.LimitReader(data, int64(d.inlineMax)+1))
	if err != nil {
		return fmt.Errorf("read file data: %w", err)
	}
	if len(head) <= d.inlineMax {
		err := d.machineCall(ctx, request{op: "write_file", method: http.MethodPut, path: d.filesPath(id, ""),
			json:    map[string]string{"path": target, "content": base64.StdEncoding.EncodeToString(head), "encoding": "base64"},
			timeout: untilDeadline(ctx)}, false)
		if codeOf(err) != codeFileTooLarge {
			return err
		}
		// A lower inline limit than documented: take the upload URL.
	}
	spool, err := os.CreateTemp("", "farstar-boat-upload-*")
	if err != nil {
		return fmt.Errorf("spool file data: %w", err)
	}
	defer func() {
		spool.Close()
		os.Remove(spool.Name())
	}()
	if _, err := spool.Write(head); err != nil {
		return fmt.Errorf("spool file data: %w", err)
	}
	size, err := io.Copy(spool, data)
	if err != nil {
		return fmt.Errorf("spool file data: %w", err)
	}
	size += int64(len(head))
	return d.uploadURL(ctx, id, target, spool, size)
}

// uploadURL PUTs size bytes of f to a signed upload URL for target.
func (d *Driver) uploadURL(ctx context.Context, id, target string, f *os.File, size int64) error {
	var out struct {
		URL    string `json:"url"`
		Method string `json:"method"`
	}
	err := d.machineCall(ctx, request{op: "write_file", method: http.MethodPost, path: d.filesPath(id, "/upload-url"),
		json: map[string]any{"path": target, "ttlSeconds": 3600}, out: &out}, false)
	if err != nil {
		return err
	}
	if out.Method != "" && !strings.EqualFold(out.Method, http.MethodPut) {
		return fmt.Errorf("boat returned an upload URL for method %q", out.Method)
	}
	u, err := d.checkSignedURL(out.URL)
	if err != nil {
		return fmt.Errorf("boat returned an unusable upload URL: %w", err)
	}
	for attempt := 0; ; attempt++ {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("rewind file data: %w", err)
		}
		err = d.putSigned(ctx, u, io.NewSectionReader(f, 0, size), size)
		if err == nil || attempt >= 2 || !machineRetry(err, false) {
			return err
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			return err
		}
	}
}

// checkSignedURL vets a signed URL from the API before data goes to it: an
// absolute https URL (http only when the API itself is plain http, as in a
// test) with a host and no user info.
func (d *Driver) checkSignedURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("not a URL")
	}
	api, _ := url.Parse(d.apiURL)
	switch {
	case u.Scheme != "https" && !(u.Scheme == "http" && api != nil && api.Scheme == "http"):
		return nil, fmt.Errorf("scheme %q is not https", u.Scheme)
	case u.Hostname() == "":
		return nil, errors.New("no host")
	case u.User != nil:
		return nil, errors.New("carries user info")
	case u.Fragment != "" || u.Opaque != "":
		return nil, errors.New("carries a fragment")
	}
	return u, nil
}

// putSigned uploads body to a signed URL. The URL is the credential: no
// Authorization header is sent, and the URL never appears in an error.
func (d *Driver) putSigned(ctx context.Context, u *url.URL, body io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), body)
	if err != nil {
		return errors.New("build upload request")
	}
	req.ContentLength = size
	if size == 0 {
		req.Body = http.NoBody
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "farstar-boat-driver")
	where := u.Scheme + "://" + u.Host
	resp, err := d.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("PUT upload URL on %s: %w", where, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ae := parseAPIError("write_file", resp.StatusCode, resp.Header, bytes.TrimSpace(raw))
		// The URL itself is the credential; a 401 or 403 here means it
		// expired, not that the account's token is bad.
		if ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden {
			ae.Status, ae.Code = http.StatusConflict, "upload_url_refused"
		}
		return ae
	}
	return nil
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
