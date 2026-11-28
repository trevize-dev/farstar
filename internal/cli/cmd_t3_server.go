package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"farstar.sh/farstar/internal/agentapi"
)

// This file holds the parts of "farstar t3" that talk to T3 Code's server:
// starting it so that it outlives the command, asking whether it is up,
// minting pairing links, and the small record a sandbox keeps about its T3
// environment.
//
// Two of those sit behind small functions on purpose, so that they can move
// to the session layer once it is served:
//
//   - startT3Process, t3ProcessAlive and t3ProcessLog use the agent's
//     supervised processes (PUT /agent/v1/processes/{name}) and fall back to
//     a detached nohup start when the agent does not have them yet.
//   - loadT3Record and saveT3Record keep the session's bookkeeping in a file
//     in the sandbox. SessionService (docs/sessions.md) would hold the same
//     fields in tool_config.

const (
	// t3DefaultPort is the port T3 Code's server listens on inside the
	// sandbox. It is T3 Code's own default.
	t3DefaultPort = 3773
	// t3ProcessName names the supervised process.
	t3ProcessName = "t3"
	// t3DefaultPairTTL is how long a printed pairing link works.
	t3DefaultPairTTL = 15 * time.Minute
	// t3Label is the label of the pairing links farstar mints, shown in
	// the environment's Settings → Sharing & access.
	t3Label = "farstar"
)

// Process modes recorded for a running server.
const (
	t3ModeSupervised = "supervised"
	t3ModeDetached   = "detached"
)

// t3StartTimeout is how long the server in the sandbox gets to answer.
var t3StartTimeout = 120 * time.Second

// t3LocalPortRange is where the default local port is picked from: the same
// sandbox gets the same port every time, so the route T3 Code saved for the
// environment keeps working when the forward is started again.
const (
	t3LocalPortBase  = 37000
	t3LocalPortRange = 2000
)

func t3StableLocalPort(sandboxID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sandboxID))
	return t3LocalPortBase + int(h.Sum32()%t3LocalPortRange)
}

// ---------------------------------------------------------------------------
// Bookkeeping
// ---------------------------------------------------------------------------

// t3Record is what a sandbox remembers about its T3 environment, so that
// "farstar t3 --sandbox", "t3 pair" and "t3 pull" find it again.
type t3Record struct {
	Version   string `json:"version"`
	Port      int    `json:"port"`
	LocalPort int    `json:"local_port"`
	Directory string `json:"directory"`
	Home      string `json:"t3_home"`
	Bin       string `json:"bin"`
	Mode      string `json:"process_mode"`
	Branch    string `json:"branch"`
	// EnvironmentID is T3 Code's own ID for the environment.
	EnvironmentID string `json:"environment_id,omitempty"`
	// PathDirs are put first on the server's PATH (agent CLIs farstar
	// installed); Env is the server's extra environment. Both are kept so
	// the server can be started again the same way.
	PathDirs []string          `json:"path_dirs,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	// Connected is set once the environment signed in to T3 Connect, so
	// that ending the session disconnects it.
	Connected bool `json:"t3_connect,omitempty"`
	// PublicURL is the public port's origin, when the server port is
	// published (cmd_t3_public.go).
	PublicURL string `json:"public_url,omitempty"`
}

func t3StateDir(home string) string { return path.Join(home, ".farstar", "t3") }

func t3RecordPath(home string) string { return path.Join(t3StateDir(home), "session.json") }

// loadT3Record reads the sandbox's record. ok is false when there is none.
func loadT3Record(ctx context.Context, sess *session, home string) (rec t3Record, ok bool, err error) {
	client, err := sess.client(ctx)
	if err != nil {
		return rec, false, err
	}
	raw, err := client.ReadFile(ctx, t3RecordPath(home))
	if err != nil {
		var se *agentapi.StatusError
		if errors.As(err, &se) && se.Code == http.StatusNotFound {
			return rec, false, nil
		}
		return rec, false, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return rec, false, nil // unreadable: treat as absent
	}
	return rec, true, nil
}

func saveT3Record(ctx context.Context, sess *session, home string, rec t3Record) error {
	client, err := sess.client(ctx)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return client.WriteFile(ctx, t3RecordPath(home), strings.NewReader(string(raw)+"\n"), 0o600)
}

// ---------------------------------------------------------------------------
// Process
// ---------------------------------------------------------------------------

// t3ServeCmd is the command line of the server. It binds to the sandbox's
// loopback only: nothing outside the sandbox reaches it except through the
// agent, and T3 Code then runs its "loopback-browser" auth policy, which
// still requires a pairing token from every client.
func t3ServeCmd(bin string, port int, home string) []string {
	return []string{bin, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(port), "--base-dir", home, "--no-browser"}
}

// startDetachedScript starts a command so that it outlives the exec that
// started it: detached from the terminal session where setsid exists,
// immune to hangups, and with no pipe back to the caller. $1 directory,
// $2 state directory, the rest the command. Its log and PID go where
// serverAliveScript and serverLogScript look.
const startDetachedScript = `
set -eu
cd "$1"
state=$2
shift 2
mkdir -p "$state"
if command -v setsid >/dev/null 2>&1; then
  nohup setsid "$@" >"$state/serve.log" 2>&1 </dev/null &
else
  nohup "$@" >"$state/serve.log" 2>&1 </dev/null &
fi
echo $! >"$state/serve.pid"
`

// unsupported reports an agent that does not know an API path.
func unsupported(err error) bool {
	var se *agentapi.StatusError
	return errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusMethodNotAllowed)
}

// startT3Process starts the server and returns how it runs.
func startT3Process(ctx context.Context, sess *session, cmd []string, dir, state string, env map[string]string) (mode string, err error) {
	client, err := sess.client(ctx)
	if err != nil {
		return "", err
	}
	spec := agentapi.ProcessSpec{Cmd: cmd, Cwd: dir, Env: env, Restart: agentapi.RestartOnFailure}
	if _, err := client.StartProcess(ctx, t3ProcessName, spec); err == nil {
		return t3ModeSupervised, nil
	} else if !unsupported(err) {
		return "", err
	}
	args := append([]string{dir, state}, cmd...)
	if _, err := sess.sandboxScript(ctx, startDetachedScript, env, args...); err != nil {
		return "", err
	}
	return t3ModeDetached, nil
}

// t3ProcessAlive reports whether a started server process still exists.
func t3ProcessAlive(ctx context.Context, sess *session, mode, state string) bool {
	if mode == t3ModeSupervised {
		client, err := sess.client(ctx)
		if err != nil {
			return true // cannot tell
		}
		st, err := client.Process(ctx, t3ProcessName)
		if err != nil {
			return !unsupported(err)
		}
		// A process that keeps exiting is restarted for ever; after a few
		// restarts it counts as exited, so the log is shown.
		return st.State == agentapi.ProcessRunning || (st.State == agentapi.ProcessBackoff && st.Restarts < 3)
	}
	_, err := sess.sandboxScript(ctx, serverAliveScript, nil, state)
	return scriptExit(err) == 0
}

// t3ProcessLog returns the end of the server's output.
func t3ProcessLog(ctx context.Context, sess *session, mode, state string) string {
	if mode == t3ModeSupervised {
		client, err := sess.client(ctx)
		if err != nil {
			return ""
		}
		raw, _ := client.ProcessLogs(ctx, t3ProcessName, 30)
		return string(raw)
	}
	out, _ := sess.sandboxScript(ctx, serverLogScript, nil, state)
	return out
}

// t3LogHint says where the full log is.
func t3LogHint(mode, state string) string {
	if mode == t3ModeSupervised {
		return "the supervised process '" + t3ProcessName + "' (GET /agent/v1/processes/" + t3ProcessName + "/logs)"
	}
	return path.Join(state, "serve.log")
}

// ---------------------------------------------------------------------------
// Probe
// ---------------------------------------------------------------------------

// t3Descriptor is the part of GET /.well-known/t3/environment that is read.
type t3Descriptor struct {
	EnvironmentID string `json:"environmentId"`
	Label         string `json:"label"`
	ServerVersion string `json:"serverVersion"`
}

// probeT3 asks the server behind base who it is. ok is false when nothing
// that looks like T3 Code answered.
func probeT3(ctx context.Context, base string) (d t3Descriptor, status int) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/.well-known/t3/environment", nil)
	if err != nil {
		return d, 0
	}
	resp, err := localHTTP.Do(req)
	if err != nil {
		return d, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d) != nil || d.EnvironmentID == "" {
			return t3Descriptor{}, -1 // something else on the port
		}
	}
	return d, resp.StatusCode
}

// ---------------------------------------------------------------------------
// Pairing
// ---------------------------------------------------------------------------

// t3Pairing is a one-time pairing link for a T3 Code client.
type t3Pairing struct {
	Credential string `json:"credential"`
	ExpiresAt  string `json:"expiresAt"`
	PairURL    string `json:"pairUrl"`
}

// pairScript mints a pairing credential. $1 t3, $2 T3 home, $3 base URL,
// $4 TTL, $5 label.
const pairScript = `exec "$1" auth pairing create --base-dir "$2" --base-url "$3" --ttl "$4" --label "$5" --json`

// mintT3Pairing asks T3 Code in the sandbox for a pairing link whose URL
// points at base, the address the client reaches the server at.
func mintT3Pairing(ctx context.Context, sess *session, rec t3Record, base string, ttl time.Duration) (t3Pairing, error) {
	out, err := sess.sandboxScript(ctx, pairScript, map[string]string{"T3CODE_NO_BROWSER": "1"}, rec.Bin, rec.Home, base, ttlString(ttl), t3Label)
	if err != nil {
		return t3Pairing{}, fmt.Errorf("minting a T3 Code pairing link: %w", err)
	}
	// The JSON object is the last thing printed; anything before it is log
	// output.
	start := strings.Index(out, "{")
	var p t3Pairing
	if start < 0 || json.Unmarshal([]byte(out[start:]), &p) != nil || p.Credential == "" {
		return t3Pairing{}, failf("unavailable", "T3 Code in sandbox %s printed no pairing credential", sess.id())
	}
	if p.PairURL == "" {
		p.PairURL = t3PairURL(base, p.Credential)
	}
	return p, nil
}

// projectAddScript adds the checkout to T3 Code as a project. $1 t3, $2 T3
// home, $3 directory, $4 title.
const projectAddScript = `exec "$1" project add --base-dir "$2" --title "$4" "$3"`

// addT3Project makes the checkout a project of the environment. It returns
// what T3 Code said when that failed; a project that exists already is the
// usual reason on a second run.
func addT3Project(ctx context.Context, sess *session, rec t3Record, title string) error {
	_, err := sess.sandboxScript(ctx, projectAddScript, map[string]string{"T3CODE_NO_BROWSER": "1"}, rec.Bin, rec.Home, rec.Directory, title)
	return err
}

// ttlString renders a duration the way T3 Code's --ttl reads it.
func ttlString(d time.Duration) string {
	if d%time.Hour == 0 {
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	if d%time.Minute == 0 {
		return strconv.Itoa(int(d/time.Minute)) + "m"
	}
	return strconv.Itoa(int((d+time.Second-1)/time.Second)) + "s"
}

// t3PairURL builds T3 Code's pairing URL: the token travels in the fragment,
// so it never reaches a server in a request line.
func t3PairURL(base, credential string) string {
	return strings.TrimRight(base, "/") + "/pair#" + url.Values{"token": {credential}}.Encode()
}

// t3AppLink is the link that opens the pairing URL in the T3 Code desktop
// and mobile apps.
func t3AppLink(pairURL string) string {
	return "t3code://pair?" + url.Values{"pairingUrl": {pairURL}}.Encode()
}
