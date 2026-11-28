package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/agentapi"
)

// T3 Connect is T3 Code's own route for phones, app.t3.codes and other
// machines: the environment signs in to the owner's T3 account and runs
// cloudflared, which dials out to Cloudflare and gets a tunnel hostname that
// clients reach. Everything below was read from T3 Code at the pinned
// version (tag v0.1.13) and from its 0.1.13 Linux build:
//
//   - "t3 connect link --headless --base-dir DIR" signs the CLI in with
//     Clerk's OAuth device authorization grant, prints
//     "Open on any device:\n  URL\nCode: CODE\nWaiting for approval. Expires
//     in N min.", and marks the environment to link on the server's next
//     start. Plain "t3 connect" is "t3 up --connect", which installs a
//     background service: not what a supervised server wants.
//   - Before signing in it needs cloudflared. Missing, it asks on the
//     terminal whether to download it; there is no terminal here, so farstar
//     installs the pinned build where T3 Code looks for its managed copy:
//     $T3CODE_HOME/tools/cloudflared/<version>/linux-<arch>/cloudflared.
//   - "t3 connect logout" disables T3 Connect, revokes the environment's
//     record on T3's relay (which frees the account's host slot) and deletes
//     the stored sign-in. "t3 connect unlink" keeps the sign-in.

// t3ConnectHosts are the HTTPS hosts T3 Connect calls from the sandbox:
// T3's relay (the build-time relay URL of the 0.1.13 release) and Clerk's
// frontend API (decoded from the release's Clerk publishable key), which
// serves /oauth/device_authorization and /oauth/token for the sign-in.
var t3ConnectHosts = []string{"relay.t3.codes", "clerk.t3.codes"}

// cloudflaredVersion and cloudflaredSHA256 are T3 Code 0.1.13's pinned relay
// client (CLOUDFLARED_VERSION and CLOUDFLARED_RELEASE_ASSETS in
// packages/shared/src/relayClient.ts).
const cloudflaredVersion = "2026.10.4"

var cloudflaredSHA256 = map[string]string{
	"arm64": "2b7203b4fb0ba28a0c1e12f8855ce2c25f76d266a8d5edafac5540b6812acff6",
	"x64":   "ae5e8add7884b0531d66bbca4570d1de491ff6da51e4ebe7eb160cdf241d9e42",
}

// cloudflaredReleaseURL is where cloudflared is downloaded from. Tests
// replace it.
var cloudflaredReleaseURL = "https://github.com/cloudflare/cloudflared/releases/download"

// t3ConnectTimeout bounds the wait for the sign-in. T3 Code's device codes
// expire sooner.
var t3ConnectTimeout = 20 * time.Minute

// t3SignIn is what "t3 connect link" asks the user to do.
type t3SignIn struct {
	Event     string `json:"event"` // "connect_sign_in"
	SandboxID string `json:"sandbox_id"`
	URL       string `json:"verification_url"`
	Code      string `json:"user_code"`
	ExpiresIn int    `json:"expires_in_minutes,omitempty"`
	// Notice says where the sign-in is kept and what it costs.
	Notice string `json:"notice"`
}

// t3Connected is printed once the environment is linked.
type t3Connected struct {
	Event     string `json:"event"` // "connected"
	SandboxID string `json:"sandbox_id"`
	// Identity is the T3 account T3 Code reports, when it does.
	Identity string `json:"identity,omitempty"`
	// Reachable is what "t3 connect status" said after the restart:
	// "reachable", another status, or "" when it could not tell.
	Reachable string `json:"reachability,omitempty"`
}

func cloudflaredArch(f sandboxFacts) (string, error) {
	switch f.arch {
	case "x86_64", "amd64":
		return "x64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	}
	return "", failf("failed_precondition", "T3 Connect's relay client has no build for the sandbox's architecture %q", f.arch)
}

// installCloudflaredScript installs one binary. $1 URL, $2 SHA-256, $3
// target. Exit code 3: the sandbox could not download; the file may then be
// uploaded to $3.part first.
const installCloudflaredScript = `
set -eu
mkdir -p "$(dirname "$3")"
if [ -x "$3" ] && "$3" --version 2>/dev/null | grep -q "$4"; then echo "$3"; exit 0; fi
if [ ! -s "$3.part" ]; then
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 2 --connect-timeout 20 -o "$3.part" "$1" || { rm -f "$3.part"; exit 3; }
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$3.part" "$1" || { rm -f "$3.part"; exit 3; }
  else
    exit 3
  fi
fi
if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum "$3.part" | cut -d' ' -f1); else got=$(shasum -a 256 "$3.part" | cut -d' ' -f1); fi
if [ "$got" != "$2" ]; then rm -f "$3.part"; echo "checksum mismatch for cloudflared: got $got, want $2" >&2; exit 4; fi
chmod 755 "$3.part"
mv "$3.part" "$3"
echo "$3"
`

// ensureCloudflared installs T3 Code's pinned cloudflared at the managed
// path inside t3Home, downloading it here and uploading it when the sandbox
// cannot reach GitHub.
func (s *session) ensureCloudflared(ctx context.Context, f sandboxFacts, t3Home string, say func(string, ...any)) error {
	arch, err := cloudflaredArch(f)
	if err != nil {
		return err
	}
	asset := "cloudflared-linux-" + map[string]string{"x64": "amd64", "arm64": "arm64"}[arch]
	url := cloudflaredReleaseURL + "/" + cloudflaredVersion + "/" + asset
	sum := cloudflaredSHA256[arch]
	target := path.Join(t3Home, "tools", "cloudflared", cloudflaredVersion, "linux-"+arch, "cloudflared")
	_, err = s.sandboxScript(ctx, installCloudflaredScript, nil, url, sum, target, cloudflaredVersion)
	if err == nil {
		return nil
	}
	if scriptExit(err) != scriptExitNoDownload {
		return fmt.Errorf("installing cloudflared for T3 Connect: %w", err)
	}
	say("The sandbox cannot download cloudflared; downloading it here and uploading it instead...")
	local, err := s.a.cachedDownload(ctx, url, filepath.Join("cloudflared", cloudflaredVersion), asset, sum)
	if err != nil {
		return err
	}
	file, err := os.Open(local)
	if err != nil {
		return err
	}
	defer file.Close()
	client, err := s.client(ctx)
	if err != nil {
		return err
	}
	if err := client.WriteFile(ctx, target+".part", file, 0o700); err != nil {
		return fmt.Errorf("uploading cloudflared: %w", err)
	}
	if _, err := s.sandboxScript(ctx, installCloudflaredScript, nil, url, sum, target, cloudflaredVersion); err != nil {
		return fmt.Errorf("installing cloudflared for T3 Connect: %w", err)
	}
	return nil
}

// cachedDownload returns a verified local copy of url in the user cache
// directory under farstar/sub/name.
func (a *app) cachedDownload(ctx context.Context, url, sub, name, sum string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "farstar", sub)
	target := filepath.Join(dir, name)
	if got, err := fileSHA256(target); err == nil && got == sum {
		return target, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading %s: %s", url, resp.Status)
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return "", fmt.Errorf("checksum mismatch for %s: got %s, want %s", name, got, sum)
	}
	return target, os.Rename(tmp.Name(), target)
}

// proxiedScript reports whether the sandbox sends HTTPS through the egress
// proxy. Only the presence of the variable is printed: its value holds the
// sandbox's egress token.
const proxiedScript = `if [ -n "${HTTPS_PROXY:-}${https_proxy:-}" ]; then echo proxied=1; fi`

// checkConnectEgress makes sure a sandbox whose HTTPS goes through the
// egress proxy may reach T3 Connect's hosts.
func (s *t3Session) checkConnectEgress(ctx context.Context) error {
	sess := s.oc.sess
	out, err := sess.sandboxScript(ctx, proxiedScript, nil)
	if err != nil || keyValueLines(out)["proxied"] != "1" {
		return err
	}
	allowed := map[string]bool{}
	for _, h := range sess.sandbox.GetAllowedHosts() {
		allowed[h] = true
	}
	var missing []string
	for _, h := range t3ConnectHosts {
		if !allowed[h] {
			missing = append(missing, h)
		}
	}
	if len(missing) > 0 {
		return &cliError{
			code: "failed_precondition",
			msg:  fmt.Sprintf("sandbox %s sends HTTPS through the egress proxy and may not reach %s, which T3 Connect needs", sess.id(), strings.Join(missing, ", ")),
			hint: "allowed hosts are fixed when a sandbox is created: start a new one with 'farstar t3 --connect', which adds them",
			exit: exitError,
		}
	}
	s.warn("this sandbox uses the egress proxy. T3 Connect's tunnel (cloudflared) connects to Cloudflare on TCP/UDP port 7844, which the proxy cannot carry: it works only if the provider lets the sandbox reach port 7844 directly")
	return nil
}

// signInWriter watches "t3 connect link" output for the sign-in prompt.
// Other lines go to pass, when set.
type signInWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	all     bytes.Buffer
	url     string
	code    string
	minutes int
	sent    bool
	onReady func(t3SignIn)
	pass    io.Writer
}

var expiresRe = regexp.MustCompile(`Expires in (\d+) min`)

// signInKeep bounds what signInWriter holds: the tail of the output for
// error messages, and the unfinished last line. A process that prints
// without end cannot exhaust memory.
const signInKeep = 64 << 10

func (w *signInWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.all.Write(p)
	if over := w.all.Len() - signInKeep; over > 0 {
		w.all.Next(over)
	}
	w.buf.Write(p)
	for {
		line, err := w.buf.ReadString('\n')
		if err != nil {
			if len(line) > signInKeep {
				line = line[len(line)-signInKeep:] // an endless line: keep its tail
			}
			w.buf.Reset()
			w.buf.WriteString(line)
			break
		}
		if w.pass != nil {
			_, _ = io.WriteString(w.pass, line)
		}
		t := strings.TrimSpace(line)
		switch {
		case w.url == "" && (strings.HasPrefix(t, "https://") || strings.HasPrefix(t, "http://")):
			w.url = t
		case strings.HasPrefix(t, "Code: "):
			w.code = strings.TrimSpace(strings.TrimPrefix(t, "Code: "))
		case expiresRe.MatchString(t):
			w.minutes, _ = strconv.Atoi(expiresRe.FindStringSubmatch(t)[1])
		}
		// The prompt ends with the "Waiting for approval" line.
		if !w.sent && w.url != "" && w.code != "" && w.onReady != nil && strings.HasPrefix(t, "Waiting") {
			w.sent = true
			w.onReady(t3SignIn{URL: w.url, Code: w.code, ExpiresIn: w.minutes})
		}
	}
	return len(p), nil
}

func (w *signInWriter) output() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.all.String()
}

var identityRe = regexp.MustCompile(`✓ (?:Authorized|Signed in) as (.+)`)

// connect signs the environment in to T3 Connect and restarts the server so
// that it links. The server must be running and s.rec filled in.
func (s *t3Session) connect(ctx context.Context) (t3Connected, error) {
	sess, a := s.oc.sess, s.oc.a
	res := t3Connected{Event: "connected", SandboxID: sess.id()}
	if err := s.checkConnectEgress(ctx); err != nil {
		return res, err
	}
	s.say("Installing T3 Connect's relay client (cloudflared %s)...", cloudflaredVersion)
	if err := sess.ensureCloudflared(ctx, s.oc.facts, s.rec.Home, s.say); err != nil {
		return res, err
	}

	if !a.json {
		fmt.Fprintf(a.stderr, `
T3 Connect: signing this sandbox in to your T3 account.
  The sign-in is stored IN THE SANDBOX (%s/userdata): everything running there can use it,
  and snapshots of the sandbox contain it.
  The sandbox counts against your account's T3 Connect host limit until it is disconnected:
  'farstar t3 disconnect %s' (done for you when 'farstar t3' deletes the sandbox).

`, s.rec.Home, sess.id())
	}
	w := &signInWriter{onReady: func(si t3SignIn) {
		si.Event, si.SandboxID = "connect_sign_in", sess.id()
		si.Notice = fmt.Sprintf("The T3 account sign-in is stored in the sandbox (%s/userdata) and the sandbox counts against the account's T3 Connect host limit until 'farstar t3 disconnect %s'.", s.rec.Home, sess.id())
		if a.json {
			_ = a.printEvent(si)
		}
	}}
	if !a.json {
		w.pass = a.stderr
	}
	cctx, cancel := context.WithTimeout(ctx, t3ConnectTimeout)
	defer cancel()
	code, err := sess.execStream(cctx, agentapi.ExecRequest{
		Cmd:            []string{s.rec.Bin, "connect", "link", "--headless", "--base-dir", s.rec.Home},
		Cwd:            s.rec.Directory,
		Env:            map[string]string{"T3CODE_NO_BROWSER": "1"},
		TimeoutSeconds: int(t3ConnectTimeout / time.Second),
	}, w, w)
	if err != nil {
		return res, fmt.Errorf("T3 Connect sign-in: %w", err)
	}
	out := w.output()
	if code != 0 || !strings.Contains(out, "✓ Authorized") {
		return res, &cliError{
			code: "unavailable",
			msg:  fmt.Sprintf("T3 Connect sign-in in sandbox %s did not complete (exit code %d):\n%s", sess.id(), code, lastLines(out, 8)),
			hint: "run 'farstar t3 connect " + sess.id() + "' to try again; see 'T3 Connect' in docs/t3code.md",
			exit: exitError,
		}
	}
	if m := identityRe.FindStringSubmatch(out); m != nil {
		res.Identity = strings.TrimSpace(m[1])
	}
	s.rec.Connected = true
	if err := saveT3Record(ctx, sess, s.oc.facts.home, s.rec); err != nil {
		return res, err
	}

	s.say("Restarting T3 Code's server so that it links...")
	if err := s.restartServer(ctx); err != nil {
		return res, err
	}
	res.Reachable = s.connectReachability(ctx)
	return res, nil
}

// restartServer restarts the server and waits until it answers inside the
// sandbox.
func (s *t3Session) restartServer(ctx context.Context) error {
	sess := s.oc.sess
	if s.rec.Mode == t3ModeSupervised {
		client, err := sess.client(ctx)
		if err != nil {
			return err
		}
		if _, err := client.RestartProcess(ctx, t3ProcessName); err != nil {
			return fmt.Errorf("restarting T3 Code's server: %w", err)
		}
	} else {
		const stop = `pid=$(cat "$1/serve.pid" 2>/dev/null) || exit 0; kill "$pid" 2>/dev/null; i=0; while kill -0 "$pid" 2>/dev/null && [ $i -lt 50 ]; do sleep 0.2; i=$((i+1)); done`
		if _, err := sess.sandboxScript(ctx, stop, nil, s.oc.state); err != nil {
			return err
		}
		if _, err := startT3Process(ctx, sess, s.serveCmd(), s.rec.Directory, s.oc.state, s.serveEnv()); err != nil {
			return fmt.Errorf("restarting T3 Code's server: %w", err)
		}
	}
	const wait = `i=0; while [ $i -lt 240 ]; do curl -fsS -o /dev/null "http://127.0.0.1:$1/.well-known/t3/environment" 2>/dev/null && exit 0; sleep 0.5; i=$((i+1)); done; exit 1`
	if _, err := sess.sandboxScript(ctx, wait, nil, strconv.Itoa(s.rec.Port)); err != nil {
		log := strings.TrimSpace(t3ProcessLog(context.WithoutCancel(ctx), sess, s.rec.Mode, s.oc.state))
		return failf("unavailable", "T3 Code's server in sandbox %s did not come back after the restart\nserver log:\n%s", sess.id(), log)
	}
	return nil
}

// connectReachability asks "t3 connect status" whether other devices can
// reach the environment, giving the tunnel a little time to come up.
func (s *t3Session) connectReachability(ctx context.Context) string {
	var last string
	for i := 0; i < 10; i++ {
		out, err := s.oc.sess.sandboxScript(ctx, `exec "$1" connect status --json --base-dir "$2"`, nil, s.rec.Bin, s.rec.Home)
		if err == nil {
			var st struct {
				Linked       bool `json:"linked"`
				Reachability *struct {
					Status string `json:"status"`
				} `json:"reachability"`
			}
			if start := strings.Index(out, "{"); start >= 0 && json.Unmarshal([]byte(out[start:]), &st) == nil {
				if st.Reachability != nil {
					last = st.Reachability.Status
				} else if st.Linked {
					last = "linked"
				}
				if last == "reachable" {
					return last
				}
			}
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(3 * time.Second):
		}
	}
	return last
}

// disconnect runs "t3 connect logout" in the sandbox: T3 Connect off, the
// relay's record of the environment revoked (freeing the host slot), the
// stored sign-in deleted. Best effort: the result is reported, not returned.
func (s *t3Session) disconnect(ctx context.Context) bool {
	sess := s.oc.sess
	s.say("Disconnecting sandbox %s from T3 Connect...", sess.id())
	out, err := sess.sandboxScript(ctx, `exec "$1" connect logout --base-dir "$2" 2>&1`, map[string]string{"T3CODE_NO_BROWSER": "1"}, s.rec.Bin, s.rec.Home)
	if err != nil || !strings.Contains(out, "Revoked the relay-side environment record") {
		msg := strings.TrimSpace(out)
		if err != nil {
			msg = err.Error()
		}
		s.warn("could not disconnect sandbox %s from T3 Connect cleanly (%s). Remove the host on the T3 Connect page of your T3 account, or the sandbox keeps counting against your host limit", sess.id(), lastLines(msg, 3))
		return false
	}
	s.rec.Connected = false
	_ = saveT3Record(ctx, sess, s.oc.facts.home, s.rec)
	s.say("Disconnected from T3 Connect; the sign-in was removed from the sandbox.")
	return true
}

// ---------------------------------------------------------------------------
// t3 connect, t3 disconnect
// ---------------------------------------------------------------------------

func runT3Connect(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	s, err := openT3(ctx, a, pos[0], nil)
	if err != nil {
		return err
	}
	if d, status := s.probeInside(ctx); status != http.StatusOK {
		return &cliError{code: "failed_precondition", msg: "T3 Code's server is not running in sandbox " + pos[0], hint: "run 'farstar t3 --sandbox " + pos[0] + " --connect' instead", exit: exitError}
	} else {
		s.rec.EnvironmentID = d.EnvironmentID
	}
	res, err := s.connect(ctx)
	if err != nil {
		return err
	}
	return s.printConnected(res)
}

func runT3Disconnect(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	s, err := openT3(ctx, a, pos[0], nil)
	if err != nil {
		return err
	}
	ok := s.disconnect(ctx)
	if a.json {
		return a.printJSON(struct {
			SandboxID    string `json:"sandbox_id"`
			Disconnected bool   `json:"disconnected"`
		}{pos[0], ok})
	}
	if !ok {
		return &cliError{code: "unavailable", msg: "T3 Connect disconnect did not complete", exit: exitError, quiet: true}
	}
	fmt.Fprintf(a.stdout, "Sandbox %s is disconnected from T3 Connect.\n", pos[0])
	return nil
}

// probeInside asks the server for its descriptor from inside the sandbox.
func (s *t3Session) probeInside(ctx context.Context) (t3Descriptor, int) {
	out, err := s.oc.sess.sandboxScript(ctx, `curl -fsS "http://127.0.0.1:$1/.well-known/t3/environment"`, nil, strconv.Itoa(s.rec.Port))
	var d t3Descriptor
	if err != nil || json.Unmarshal([]byte(out), &d) != nil || d.EnvironmentID == "" {
		return d, 0
	}
	return d, http.StatusOK
}

func (s *t3Session) printConnected(res t3Connected) error {
	a := s.oc.a
	if a.json {
		return a.printEvent(res)
	}
	who := ""
	if res.Identity != "" {
		who = " as " + res.Identity
	}
	reach := res.Reachable
	if reach == "" {
		reach = "not reported yet"
	}
	_, err := fmt.Fprintf(a.stderr, `T3 Connect: sandbox %s is linked to your T3 account%s (reachability: %s).
  Sign in to the same account in the T3 Code mobile app, app.t3.codes or another
  desktop and pick this environment.
  Before deleting the sandbox, run 'farstar t3 disconnect %s' to free the host slot.
`, res.SandboxID, who, reach, res.SandboxID)
	return err
}

// releaseT3Connect disconnects a sandbox from T3 Connect before it is
// deleted, so it stops counting against the account's host limit. It is best
// effort and never stops the delete: a sandbox that was not started by
// "farstar t3", or was never connected, is left alone.
func (a *app) releaseT3Connect(ctx context.Context, id string) {
	api, err := a.api()
	if err != nil {
		return
	}
	resp, err := api.sandboxes.GetSandbox(ctx, connect.NewRequest(&farstarv1.GetSandboxRequest{Id: id}))
	if err != nil || resp.Msg.GetSandbox().GetLabels()["farstar.app"] != "t3" {
		return
	}
	const hint = "if it was connected to T3 Connect, remove the host on the T3 Connect page of your T3 account"
	if resp.Msg.GetSandbox().GetState() != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		fmt.Fprintf(a.stderr, "farstar: sandbox %s is not running, so it cannot be checked; %s\n", id, hint)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	s, err := openT3(ctx, a, id, nil)
	if err != nil {
		var ce *cliError
		if errors.As(err, &ce) && ce.code == "not_found" {
			return // no T3 Code environment in it
		}
		fmt.Fprintf(a.stderr, "farstar: could not check sandbox %s for a T3 Connect link (%v); %s\n", id, err, hint)
		return
	}
	if s.rec.Connected {
		s.disconnect(ctx)
	}
}
