package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/agentapi"
)

func sessionCommands() []*command {
	return []*command{
		{
			name:  "exec",
			args:  "ID -- CMD [ARGS...]",
			short: "Run a command in a sandbox",
			long: `Streams the command's stdout and stderr to the local stdout and stderr as
they are produced and exits with the command's exit code. The command is not
run through a shell; use 'sh -c "..."' for pipes and redirects.

Stdin: when stdin is not a terminal, it is read to the end before the command
starts, and what was read is passed to the command. The command does not start
until stdin is closed. A harness that runs farstar with stdin as an open pipe
it never closes (many agent runners and CI steps do) must pass --no-stdin, or
exec waits forever. At most 20 MiB of stdin is accepted.

With --json nothing is streamed: one object {"stdout","stderr","exit_code"}
is printed when the command ends.

Exit codes: the command's own code; 124 when --timeout expires; 125 when
Farstar could not run the command; 137 when the command was killed by a signal.`,
			example: "farstar exec sbx4k2m9q --cwd /app --env CI=1 --timeout 5m -- npm test",
			run:     runExec,
		},
		{
			name:  "shell",
			args:  "ID [-- CMD [ARGS...]]",
			short: "Open an interactive terminal in a sandbox",
			long: `Opens a terminal running the sandbox user's shell, or CMD. Exits with the
remote exit code (125 when Farstar could not open the terminal).

When stdin is not a terminal, it is sent to the remote terminal as typed input
and end-of-input is sent when it ends, so a script can be piped in. The remote
terminal echoes what it receives. For clean, separate output streams use
'farstar exec' instead.

With --json the terminal output is collected and printed as one object
{"output","exit_code"} when the session ends.`,
			example: "farstar shell sbx4k2m9q",
			run:     runShell,
		},
		{
			name:  "cp",
			args:  "SRC DST",
			short: "Copy a file or directory to or from a sandbox",
			long: `One of SRC and DST is ID:/absolute/path, the other is a local path. A local
path of "-" means stdin (upload) or stdout (download). Parent directories are
created. Uploads keep the local file's permission bits.

A directory is copied with everything in it, like cp -r: when DST is an
existing directory (or ends in "/"), the copy goes inside it under the
source's name; otherwise DST becomes the copy. Regular files, directories
and symbolic links are copied. Directory copies need tar in the sandbox
image. A download never writes outside DST.

A local file whose name contains a colon must be written as ./name.`,
			example: "farstar cp ./build.tar.gz sbx4k2m9q:/tmp/build.tar.gz\nfarstar cp sbx4k2m9q:/app/coverage.xml ./coverage.xml",
			run:     runCp,
		},
		{
			name:  "forward",
			args:  "ID REMOTE_PORT[:LOCAL_PORT]",
			short: "Forward a local port to a port in a sandbox",
			long: `Listens on 127.0.0.1:LOCAL_PORT (default: the same number as REMOTE_PORT;
0 picks a free port) and pipes every connection to REMOTE_PORT inside the
sandbox. Prints the local address, then runs until interrupted.`,
			example: "farstar forward sbx4k2m9q 5432:15432",
			run:     runForward,
		},
		{
			name:  "expose",
			args:  "ID LOCAL_PORT[:SANDBOX_PORT]",
			short: "Make a local service reachable inside a sandbox",
			long: `The reverse of forward. The sandbox listens on 127.0.0.1:SANDBOX_PORT
(default: the same number as LOCAL_PORT) and every connection made there is
piped to 127.0.0.1:LOCAL_PORT on this machine. Prints what is exposed where,
then runs until interrupted; the sandbox port closes when it stops.`,
			example: "farstar expose sbx4k2m9q 5432",
			run:     runExpose,
		},
		{
			name:  "preview",
			args:  "ID PORT",
			short: "Print a browser link to a port in a sandbox",
			long: `Mints a token that can only reach the sandbox's ports and prints a link that
carries it. Anyone with the link can open the port until the token expires, so
treat the link as a secret.

The link uses the scheme the installation serves previews on: https, or http
on a local installation without TLS.`,
			example: "farstar preview sbx4k2m9q 3000 --open",
			run:     runPreview,
		},
	}
}

// session is a running sandbox reached through its relay.
type session struct {
	a       *app
	sandbox *farstarv1.Sandbox
	relay   string
	scopes  []string
}

// openSession looks the sandbox up and checks it can be reached. scopes are
// the only scopes the tokens minted for this session will carry.
func (a *app) openSession(ctx context.Context, id string, scopes ...string) (*session, error) {
	api, err := a.api()
	if err != nil {
		return nil, err
	}
	resp, err := api.sandboxes.GetSandbox(ctx, connect.NewRequest(&farstarv1.GetSandboxRequest{Id: id}))
	if err != nil {
		return nil, err
	}
	sb := resp.Msg.GetSandbox()
	switch sb.GetState() {
	case farstarv1.SandboxState_SANDBOX_STATE_STOPPED:
		return nil, &cliError{code: "failed_precondition", msg: "sandbox " + id + " is stopped", hint: "run 'farstar start " + id + "'", exit: exitError}
	case farstarv1.SandboxState_SANDBOX_STATE_PENDING, farstarv1.SandboxState_SANDBOX_STATE_PROVISIONING,
		farstarv1.SandboxState_SANDBOX_STATE_FAILED, farstarv1.SandboxState_SANDBOX_STATE_DELETED:
		return nil, failf("failed_precondition", "sandbox %s is %s, not running", id, sandboxState(sb))
	}
	relay := strings.TrimRight(sb.GetRelayUrl(), "/")
	if relay == "" {
		return nil, failf("failed_precondition", "sandbox %s has no relay URL", id)
	}
	if ru, err := url.Parse(relay); err != nil || (ru.Scheme != "http" && ru.Scheme != "https") || ru.Host == "" ||
		ru.User != nil || ru.RawQuery != "" || ru.Fragment != "" {
		return nil, failf("failed_precondition", "sandbox %s has an unusable relay URL %q", id, relay)
	}
	if plainHTTPRemote(relay) {
		a.warnOnce("relay:"+relay, "the relay %s is plain http: sandbox tokens and traffic travel unencrypted", relay)
	}
	return &session{a: a, sandbox: sb, relay: relay, scopes: scopes}, nil
}

func (s *session) id() string { return s.sandbox.GetId() }

func (s *session) token(ctx context.Context) (string, error) {
	return s.a.token(ctx, s.id(), s.scopes...)
}

// client returns an agent API client carrying a current token.
func (s *session) client(ctx context.Context) (*agentapi.Client, error) {
	tok, err := s.token(ctx)
	if err != nil {
		return nil, err
	}
	return &agentapi.Client{RelayURL: s.relay, Sandbox: s.id(), Token: tok, HTTP: s.a.http}, nil
}

// agentURL returns the relay URL of an agent API path.
func (s *session) agentURL(agentPath string, q url.Values) string {
	u := s.relay + "/v1/sandboxes/" + url.PathEscape(s.id()) + "/agent" + agentPath
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// relayError reads a failed relay response into an agentapi.StatusError.
func relayError(resp *http.Response) error {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := string(bytes.TrimSpace(raw))
	var eb agentapi.ErrorBody
	if json.Unmarshal(raw, &eb) == nil && eb.Error != "" {
		msg = eb.Error
	}
	return &agentapi.StatusError{Code: resp.StatusCode, Message: msg}
}

// ---------------------------------------------------------------------------
// exec
// ---------------------------------------------------------------------------

// maxExecStdin bounds stdin for exec: the agent accepts the whole request,
// stdin included, as one JSON body of at most 32 MiB.
const maxExecStdin = 20 << 20

type execResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

func runExec(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	cwd := fs.String("cwd", "", "Working `directory` in the sandbox")
	var env keyValues
	fs.Var(&env, "env", "Environment variable as `KEY=VALUE` (repeatable)")
	timeout := fs.Duration("timeout", 0, "Kill the command after this long, such as 30s (default: no limit)")
	noStdin := fs.Bool("no-stdin", false, "Do not read stdin; required when stdin is a pipe that is never closed")
	pos, cmd, err := a.parse(c, fs, args, true)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	if len(cmd) == 0 {
		return usagef("a command is required: farstar exec %s -- CMD [ARGS...]", pos[0])
	}
	if *timeout < 0 {
		return usagef("--timeout must not be negative")
	}
	req := agentapi.ExecRequest{
		Cmd:            cmd,
		Cwd:            *cwd,
		Env:            env.m,
		TimeoutSeconds: int(math.Ceil(timeout.Seconds())),
	}
	code, err := a.exec(ctx, pos[0], req, !*noStdin)
	if err != nil {
		var ee *execError
		if errors.As(err, &ee) && ee.timedOut() {
			return &cliError{code: "deadline_exceeded", msg: fmt.Sprintf("command timed out after %s", *timeout), exit: exitTimeout}
		}
		return &exitWith{err: err, code: exitRemoteSetup}
	}
	if code < 0 {
		if !a.json {
			fmt.Fprintln(a.stderr, "farstar: the command was killed by a signal")
		}
		code = exitKilled
	}
	if code != 0 {
		return &remoteExit{code: code}
	}
	return nil
}

func (a *app) exec(ctx context.Context, id string, req agentapi.ExecRequest, readStdin bool) (int, error) {
	sess, err := a.openSession(ctx, id, scopeExec)
	if err != nil {
		return 0, err
	}
	if readStdin && !isTerminal(a.stdin) {
		if req.Stdin, err = a.readAllStdin(maxExecStdin); err != nil {
			return 0, err
		}
	}
	if a.json {
		var stdout, stderr bytes.Buffer
		code, err := sess.execStream(ctx, req, &stdout, &stderr)
		if err != nil {
			return 0, err
		}
		return code, a.printJSON(execResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: code})
	}
	return sess.execStream(ctx, req, a.stdout, a.stderr)
}

// execError is an error event of the exec stream: the command did not run to
// an exit code.
type execError struct {
	// reason is the agent's stable code, empty from agents older than the
	// field.
	reason  string
	message string
}

func (e *execError) Error() string { return "exec: " + e.message }

// timedOut reports whether the command was killed for running past its
// timeout. Agents that send no reason are recognised by their message.
func (e *execError) timedOut() bool {
	if e.reason != "" {
		return e.reason == agentapi.ReasonTimeout
	}
	return strings.Contains(e.message, "command timed out")
}

// execStream runs a command, copies its output to stdout and stderr as it
// arrives and returns the exit code. An error event becomes an *execError.
// agentapi.Client.ExecStream reduces an error event to its message, so the
// stream is read here to keep the reason.
func (s *session) execStream(ctx context.Context, req agentapi.ExecRequest, stdout, stderr io.Writer) (int, error) {
	tok, err := s.token(ctx)
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.agentURL("/v1/exec", nil), bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	hreq.Header.Set("Authorization", "Bearer "+tok)
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := s.a.http.Do(hreq)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode >= 300 {
		return 0, relayError(resp)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		var ev agentapi.ExecEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return 0, fmt.Errorf("bad exec event: %w", err)
		}
		switch ev.Type {
		case agentapi.EventExit:
			return ev.Code, nil
		case agentapi.EventError:
			return 0, &execError{reason: ev.Reason, message: ev.Message}
		case agentapi.EventStdout:
			_, err = stdout.Write(ev.Data)
		case agentapi.EventStderr:
			_, err = stderr.Write(ev.Data)
		}
		if err != nil {
			return 0, err
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("exec stream ended without an exit event")
}

// ---------------------------------------------------------------------------
// cp
// ---------------------------------------------------------------------------

// remotePath is the ID:/path side of a copy.
type remotePath struct {
	id   string
	path string
}

// parseRemote recognises ID:/absolute/path. A colon after a single letter is
// left alone so Windows drive paths stay local.
func parseRemote(s string) (remotePath, bool, error) {
	i := strings.IndexByte(s, ':')
	if i < 2 || strings.ContainsAny(s[:i], `/\.`) {
		return remotePath{}, false, nil
	}
	p := s[i+1:]
	if !strings.HasPrefix(p, "/") {
		return remotePath{}, false, usagef("sandbox paths must be absolute: %q should look like %s:/path", s, s[:i])
	}
	return remotePath{id: s[:i], path: p}, true, nil
}

type cpResult struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Bytes       int64  `json:"bytes"`
}

func runCp(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 2); err != nil {
		return err
	}
	src, srcRemote, err := parseRemote(pos[0])
	if err != nil {
		return err
	}
	dst, dstRemote, err := parseRemote(pos[1])
	if err != nil {
		return err
	}
	var res cpResult
	switch {
	case srcRemote && dstRemote:
		return usagef("copying between two sandboxes is not supported: one side must be a local path")
	case !srcRemote && !dstRemote:
		return usagef("one of SRC and DST must be a sandbox path such as ID:/path")
	case dstRemote:
		res, err = a.upload(ctx, pos[0], dst)
	default:
		res, err = a.download(ctx, src, pos[1])
	}
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(res)
	}
	if res.Destination != "-" {
		fmt.Fprintf(a.stdout, "Copied %s to %s (%d bytes)\n", res.Source, res.Destination, res.Bytes)
	}
	return nil
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (a *app) upload(ctx context.Context, local string, dst remotePath) (cpResult, error) {
	var body io.Reader
	mode := os.FileMode(0o644)
	if local == "-" {
		if strings.HasSuffix(dst.path, "/") {
			return cpResult{}, usagef("the destination must name a file when reading from stdin")
		}
		body = a.stdin
	} else {
		f, err := os.Open(local)
		if err != nil {
			return cpResult{}, failf("not_found", "%v", err)
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return cpResult{}, err
		}
		if st.IsDir() {
			f.Close()
			return a.uploadDir(ctx, local, dst)
		}
		mode = st.Mode().Perm()
		if strings.HasSuffix(dst.path, "/") {
			dst.path += filepath.Base(local)
		}
		body = f
	}
	sess, err := a.openSession(ctx, dst.id, scopeFiles)
	if err != nil {
		return cpResult{}, err
	}
	client, err := sess.client(ctx)
	if err != nil {
		return cpResult{}, err
	}
	cr := &countingReader{r: body}
	// The body is streamed with chunked encoding; nothing is buffered here.
	if err := client.WriteFile(ctx, dst.path, cr, mode); err != nil {
		return cpResult{}, err
	}
	return cpResult{Source: local, Destination: dst.id + ":" + dst.path, Bytes: cr.n}, nil
}

// getFile starts a download of a sandbox file. agentapi.Client.ReadFile
// buffers the whole file in memory, so the request is made directly. A
// directory is reported as errRemoteDir.
func (s *session) getFile(ctx context.Context, p string) (*http.Response, error) {
	tok, err := s.token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.agentURL("/v1/files", url.Values{"path": {p}}), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := s.a.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		err := relayError(resp)
		var se *agentapi.StatusError
		if errors.As(err, &se) && se.Code == http.StatusBadRequest && strings.Contains(se.Message, "is a directory") {
			return nil, errRemoteDir
		}
		return nil, err
	}
	return resp, nil
}

// download streams a sandbox file to a local path, or copies a sandbox
// directory with downloadDir.
func (a *app) download(ctx context.Context, src remotePath, local string) (cpResult, error) {
	toStdout := local == "-"
	if toStdout && a.json {
		return cpResult{}, usagef("--json cannot be combined with writing the file to stdout")
	}
	sess, err := a.openSession(ctx, src.id, scopeFiles)
	if err != nil {
		return cpResult{}, err
	}
	resp, err := sess.getFile(ctx, src.path)
	if errors.Is(err, errRemoteDir) {
		if toStdout {
			return cpResult{}, usagef("%s:%s is a directory and cannot be written to stdout", src.id, src.path)
		}
		return a.downloadDir(ctx, src, local)
	}
	if err != nil {
		return cpResult{}, err
	}
	defer resp.Body.Close()
	if !toStdout {
		if st, err := os.Stat(local); (err == nil && st.IsDir()) || strings.HasSuffix(local, string(filepath.Separator)) {
			// Name the file after the sandbox path, cleaned first: a path
			// such as "/x/.." must not become ".." here.
			name := path.Base(path.Clean(src.path))
			if name == "/" || name == "." || name == ".." {
				return cpResult{}, usagef("cannot name a local file after %q: give the destination file name", src.path)
			}
			local = filepath.Join(local, name)
		}
	}

	res := cpResult{Source: src.id + ":" + src.path, Destination: local}
	if toStdout {
		res.Bytes, err = io.Copy(a.stdout, resp.Body)
		return res, err
	}
	// Write next to the destination and rename, so an interrupted download
	// never leaves a partial file under the final name.
	dir := filepath.Dir(local)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return cpResult{}, err
	}
	tmp, err := os.CreateTemp(dir, ".farstar-download-*")
	if err != nil {
		return cpResult{}, err
	}
	defer os.Remove(tmp.Name())
	res.Bytes, err = io.Copy(tmp, resp.Body)
	if err == nil && resp.ContentLength >= 0 && res.Bytes != resp.ContentLength {
		err = fmt.Errorf("download ended after %d of %d bytes", res.Bytes, resp.ContentLength)
	}
	if err != nil {
		tmp.Close()
		return cpResult{}, err
	}
	if err := errors.Join(tmp.Chmod(0o644), tmp.Close()); err != nil {
		return cpResult{}, err
	}
	if err := os.Rename(tmp.Name(), local); err != nil {
		return cpResult{}, err
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// preview
// ---------------------------------------------------------------------------

// openBrowser opens a URL in the user's browser. Tests replace it.
var openBrowser = defaultOpenBrowser

// sandboxIDPattern is the shape of a Farstar sandbox ID (see the relay).
var sandboxIDPattern = regexp.MustCompile(`^[a-z0-9]{6,40}$`)

var hostLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// validPreviewHost reports whether s is a DNS name, optionally with a port,
// and nothing else: no userinfo, path, query or fragment.
func validPreviewHost(s string) bool {
	host := s
	if h, port, err := net.SplitHostPort(s); err == nil {
		if _, perr := parsePort(port, false); perr != nil {
			return false
		}
		host = h
	}
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.ToLower(host), ".") {
		if !hostLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}

type previewResult struct {
	URL       string `json:"url"`
	SandboxID string `json:"sandbox_id"`
	Port      int    `json:"port"`
	ExpiresAt string `json:"expires_at"`
}

func parsePort(s string, allowZero bool) (int, error) {
	n := 0
	if s == "" {
		return 0, usagef("a port is required")
	}
	for _, r := range s {
		if r < '0' || r > '9' || n > 65535 {
			return 0, usagef("%q is not a port number", s)
		}
		n = n*10 + int(r-'0')
	}
	if n > 65535 || (n == 0 && !allowZero) {
		return 0, usagef("port %s is out of range", s)
	}
	return n, nil
}

// previewScheme returns the scheme the sandbox's previews are served on:
// "http" when the sandbox says so, otherwise "https". Servers from before the
// field existed leave it empty and serve https.
func previewScheme(sb *farstarv1.Sandbox) string {
	if sb.GetPreviewScheme() == "http" {
		return "http"
	}
	return "https"
}

func runPreview(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	open := fs.Bool("open", false, "Open the link in your browser")
	ttl := fs.Duration("ttl", time.Hour, "How long the link works; the server may cap it")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 2); err != nil {
		return err
	}
	port, err := parsePort(pos[1], false)
	if err != nil {
		return err
	}
	if *ttl <= 0 {
		return usagef("--ttl must be positive")
	}
	sess, err := a.openSession(ctx, pos[0], scopePorts)
	if err != nil {
		return err
	}
	domain := strings.Trim(sess.sandbox.GetPreviewDomain(), ".")
	if domain != "" && !validPreviewHost(domain) {
		// The domain comes from the server and becomes the host of a link
		// that carries a token: refuse anything that could move it.
		return failf("failed_precondition", "the server reports an unusable preview domain %q", truncate(domain, 80))
	}
	if !sandboxIDPattern.MatchString(sess.id()) {
		return failf("failed_precondition", "the sandbox ID %q cannot be part of a preview host name", truncate(sess.id(), 80))
	}
	if domain == "" {
		return &cliError{
			code: "failed_precondition",
			msg:  "previews are not enabled on this Farstar installation (the sandbox has no preview domain)",
			hint: fmt.Sprintf("use 'farstar forward %s %d' instead", sess.id(), port),
			exit: exitError,
		}
	}
	// Always a fresh token of its own: a preview link is handed to a
	// browser, so it must carry the ports scope and nothing else.
	tok, err := a.mintToken(ctx, sess.id(), *ttl, scopePorts)
	if err != nil {
		return err
	}
	link := fmt.Sprintf("%s://%d-%s.%s/?farstar_token=%s", previewScheme(sess.sandbox), port, sess.id(), domain, url.QueryEscape(tok.token))
	if a.json {
		err = a.printJSON(previewResult{URL: link, SandboxID: sess.id(), Port: port, ExpiresAt: tok.expires.UTC().Format(time.RFC3339)})
	} else {
		_, err = fmt.Fprintln(a.stdout, link)
	}
	if err != nil {
		return err
	}
	if *open {
		if err := openBrowser(link); err != nil {
			return failf("error", "could not open a browser: %v", err)
		}
	}
	return nil
}
