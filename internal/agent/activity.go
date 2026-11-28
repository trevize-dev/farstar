package agent

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"farstar.sh/farstar/internal/agentapi"
)

// The agent's notion of activity: is anything going on in the sandbox that
// stopping it would interrupt? Client traffic alone is the wrong signal: an
// agent can work for an hour with nobody attached. So the tracker counts
//
//   - requests in flight that represent work or a person: commands, terminals,
//     port forwards (also previews), reverse listeners, desktop streams, file
//     transfers;
//   - keep-alive holds, set through the API or by a workload inside the
//     sandbox writing a file under <state dir>/holds (see holdsDir);
//   - supervised processes that report themselves busy (see supervisor.go).
//
// The sandbox counts as idle only when none of these holds. The tracker
// errs on the side of busy: a probe that cannot be answered is not idle.

// maxHoldTTL caps a hold, so a forgotten one cannot keep a sandbox up for
// ever.
const maxHoldTTL = 24 * time.Hour

// defaultFileHoldTTL is how long a hold file without an expiry in it holds,
// counted from its modification time.
const defaultFileHoldTTL = 2 * time.Minute

var holdNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

type activity struct {
	now     func() time.Time
	started time.Time
	// holdsDir is where workloads drop hold files; empty disables them.
	holdsDir string

	mu       sync.Mutex
	inflight map[string]int
	holds    map[string]time.Time // name -> expiry
	// lastActive is the last time anything was busy.
	lastActive time.Time
	// busyFn reports busy supervised processes; set by the supervisor.
	busyFn func() []string
}

func newActivity(holdsDir string) *activity {
	now := time.Now()
	return &activity{now: time.Now, started: now, lastActive: now, holdsDir: holdsDir, inflight: map[string]int{}, holds: map[string]time.Time{}}
}

// requestKind classifies an agent API request for activity. "" means the
// request does not count.
func requestKind(path string) string {
	switch {
	case path == "/v1/exec":
		return "exec"
	case path == "/v1/pty":
		return "terminal"
	case path == "/v1/dial":
		return "port-forward"
	case path == "/v1/listen":
		return "listen"
	case path == "/v1/files":
		return "files"
	case strings.HasPrefix(path, "/v1/desktop/stream/"):
		return "desktop"
	}
	return ""
}

// track wraps the agent's API so requests that count are counted while they
// run.
func (a *activity) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := requestKind(r.URL.Path)
		if kind == "" {
			next.ServeHTTP(w, r)
			return
		}
		a.begin(kind)
		defer a.end(kind)
		next.ServeHTTP(w, r)
	})
}

func (a *activity) begin(kind string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inflight[kind]++
	a.lastActive = a.now()
}

func (a *activity) end(kind string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inflight[kind]--
	if a.inflight[kind] <= 0 {
		delete(a.inflight, kind)
	}
	a.lastActive = a.now()
}

func (a *activity) hold(name string, ttl time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.holds[name] = a.now().Add(min(ttl, maxHoldTTL))
	a.lastActive = a.now()
}

func (a *activity) release(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.holds[name]; ok {
		delete(a.holds, name)
		a.lastActive = a.now()
	}
}

// fileHolds lists the live hold files. A file holds until the Unix time
// written in it, or for defaultFileHoldTTL after it was last modified when
// it holds no time.
func (a *activity) fileHolds(now time.Time) []string {
	if a.holdsDir == "" {
		return nil
	}
	entries, err := os.ReadDir(a.holdsDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !holdNameRE.MatchString(e.Name()) {
			continue
		}
		p := filepath.Join(a.holdsDir, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		until := info.ModTime().Add(defaultFileHoldTTL)
		if raw, err := os.ReadFile(p); err == nil {
			if n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && n > 0 {
				until = time.Unix(n, 0)
			}
		}
		if until.After(now) && until.Before(now.Add(maxHoldTTL)) {
			out = append(out, e.Name())
		} else if !until.After(now) {
			_ = os.Remove(p) // expired: tidy up
		}
	}
	return out
}

// snapshot reports the current activity.
func (a *activity) snapshot() agentapi.Activity {
	// Probes and the file system are consulted without the lock held.
	a.mu.Lock()
	busyFn := a.busyFn
	a.mu.Unlock()
	var procs []string
	if busyFn != nil {
		procs = busyFn()
	}
	now := a.now()
	files := a.fileHolds(now)

	a.mu.Lock()
	defer a.mu.Unlock()
	reasons := []string{}
	for kind := range a.inflight {
		reasons = append(reasons, kind)
	}
	for name, until := range a.holds {
		if until.After(now) {
			reasons = append(reasons, "hold:"+name)
		} else {
			delete(a.holds, name)
		}
	}
	for _, name := range files {
		reasons = append(reasons, "hold:"+name)
	}
	for _, name := range procs {
		reasons = append(reasons, "process:"+name)
	}
	slices.Sort(reasons)
	reasons = slices.Compact(reasons)
	out := agentapi.Activity{Busy: len(reasons) > 0, Reasons: reasons, StartedAt: a.started}
	if out.Busy {
		a.lastActive = now
	}
	out.LastActiveAt = a.lastActive
	if !out.Busy {
		out.IdleSeconds = int64(now.Sub(a.lastActive) / time.Second)
	}
	return out
}

func (a *activity) serveActivity(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.snapshot())
}

func (a *activity) serveHold(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !holdNameRE.MatchString(name) {
		writeError(w, http.StatusBadRequest, "a hold name is 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'")
		return
	}
	var req agentapi.HoldRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if req.TTLSeconds <= 0 {
		writeError(w, http.StatusBadRequest, "ttl_seconds must be positive")
		return
	}
	a.hold(name, time.Duration(req.TTLSeconds)*time.Second)
	w.WriteHeader(http.StatusNoContent)
}

func (a *activity) serveRelease(w http.ResponseWriter, r *http.Request) {
	a.release(r.PathValue("name"))
	w.WriteHeader(http.StatusNoContent)
}
