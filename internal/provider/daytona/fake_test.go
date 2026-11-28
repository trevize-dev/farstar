package daytona

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

const fakeAPIKey = "test-key"

// fakeSandbox is one sandbox held by the fake Daytona API.
type fakeSandbox struct {
	sandbox
	// pollsLeft counts the GETs until State becomes nextState.
	pollsLeft int
	nextState string
}

type fakeFile struct {
	data []byte
	mode string
	dir  bool
}

// injected is a canned failure for one route.
type injected struct {
	times  int // remaining uses; negative means forever
	status int
	body   string
}

// fakeDaytona is an in-memory stand-in for the Daytona control API (under
// /api) and the toolbox proxy (under /toolbox/{sandboxId}).
type fakeDaytona struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	seq       int
	sandboxes map[string]*fakeSandbox
	snapshots map[string]*snapshot
	files     map[string]map[string]fakeFile
	sessions  map[string]bool
	failures  map[string]*injected

	// Knobs.
	initialState  string // state of a new sandbox; default "started"
	initialReason string // errorReason of a new sandbox
	startAfter    int    // GETs before a new sandbox turns "started"
	noRunner      bool   // leave runnerId empty
	listLag       bool   // the label listing never shows anything
	execDelay     time.Duration

	// Observations.
	createBodies []createRequest
	execBodies   []map[string]any
	headers      []http.Header
	deletedIDs   []string
}

func newFake(t *testing.T) *fakeDaytona {
	t.Helper()
	f := &fakeDaytona{
		t:            t,
		sandboxes:    map[string]*fakeSandbox{},
		snapshots:    map[string]*snapshot{},
		files:        map[string]map[string]fakeFile{},
		sessions:     map[string]bool{},
		failures:     map[string]*injected{},
		initialState: stateStarted,
	}
	mux := http.NewServeMux()
	route := func(pattern, name string, h func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+fakeAPIKey {
				writeErr(w, http.StatusUnauthorized, "Invalid credentials")
				return
			}
			f.mu.Lock()
			f.headers = append(f.headers, r.Header.Clone())
			inj := f.failures[name]
			if inj != nil && inj.times != 0 {
				if inj.times > 0 {
					inj.times--
				}
				f.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(inj.status)
				_, _ = io.WriteString(w, inj.body)
				return
			}
			f.mu.Unlock()
			h(w, r)
		})
	}
	route("POST /api/sandbox", "create", f.handleCreate)
	route("GET /api/sandbox", "list", f.handleList)
	route("GET /api/sandbox/{id}", "get", f.handleGet)
	route("DELETE /api/sandbox/{id}", "delete", f.handleDelete)
	route("POST /api/sandbox/{id}/start", "start", f.handleStart)
	route("POST /api/sandbox/{id}/stop", "stop", f.handleStop)
	route("POST /api/sandbox/{id}/snapshot", "snapshot", f.handleSnapshot)
	route("POST /api/sandbox/{id}/fork", "fork", func(w http.ResponseWriter, _ *http.Request) {
		writeErr(w, http.StatusUnprocessableEntity, "fork is not supported for this sandbox")
	})
	route("GET /api/snapshots/{ref}", "get_snapshot", f.handleGetSnapshot)
	route("DELETE /api/snapshots/{ref}", "delete_snapshot", f.handleDeleteSnapshot)
	route("POST /toolbox/{id}/process/session", "session", f.handleSession)
	route("POST /toolbox/{id}/process/session/{sid}/exec", "exec", f.handleExec)
	route("DELETE /toolbox/{id}/process/session/{sid}", "delete_session", f.handleDeleteSession)
	route("POST /toolbox/{id}/files/upload-v2", "upload", f.handleUpload)
	route("POST /toolbox/{id}/files/permissions", "chmod", f.handleChmod)
	route("POST /toolbox/{id}/files/folder", "mkdir", f.handleFolder)
	route("POST /toolbox/{id}/files/move", "move", f.handleMove)
	route("DELETE /toolbox/{id}/files", "rm", f.handleRemove)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// driver returns a Driver pointed at the fake, with bounds short enough for
// tests.
func (f *fakeDaytona) driver(extra provider.Credentials) *Driver {
	f.t.Helper()
	creds := provider.Credentials{"api_key": fakeAPIKey, "api_url": f.srv.URL + "/api/"}
	for k, v := range extra {
		creds[k] = v
	}
	d, err := New(creds)
	if err != nil {
		f.t.Fatalf("New: %v", err)
	}
	d.pollInterval = 5 * time.Millisecond
	d.createTimeout = 5 * time.Second
	d.probeTimeout = 2 * time.Second
	d.stateTimeout = 2 * time.Second
	d.snapshotTimeout = 2 * time.Second
	return d
}

// fail makes the next `times` calls to a route answer with status and a
// Daytona-style error body. A negative times fails forever.
func (f *fakeDaytona) fail(route string, times, status int, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := json.Marshal(map[string]any{"statusCode": status, "message": message, "error": http.StatusText(status)})
	f.failures[route] = &injected{times: times, status: status, body: string(body)}
}

func (f *fakeDaytona) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sandboxes)
}

func (f *fakeDaytona) creates() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.createBodies)
}

func (f *fakeDaytona) sessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions)
}

func writeErr(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": status, "message": message, "error": http.StatusText(status),
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// lookup finds a sandbox by ID or name. The caller holds f.mu.
func (f *fakeDaytona) lookup(idOrName string) *fakeSandbox {
	if sb, ok := f.sandboxes[idOrName]; ok {
		return sb
	}
	for _, sb := range f.sandboxes {
		if sb.Name == idOrName {
			return sb
		}
	}
	return nil
}

func (f *fakeDaytona) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createBodies = append(f.createBodies, req)
	if req.Name != "" && f.lookup(req.Name) != nil {
		writeErr(w, http.StatusConflict, "Sandbox with name "+req.Name+" already exists")
		return
	}
	f.seq++
	sb := &fakeSandbox{sandbox: sandbox{
		ID:              fmt.Sprintf("sbx-%d", f.seq),
		Name:            req.Name,
		State:           f.initialState,
		Target:          req.Target,
		Labels:          req.Labels,
		ErrorReason:     f.initialReason,
		CreatedAt:       time.Date(2026, 1, 1, 0, 0, f.seq, 0, time.UTC).Format(time.RFC3339Nano),
		ToolboxProxyURL: f.srv.URL + "/toolbox",
	}}
	if !f.noRunner {
		sb.RunnerID = "runner-1"
	}
	if sb.Target == "" {
		sb.Target = "us"
	}
	if f.startAfter > 0 {
		sb.State = stateCreating
		sb.pollsLeft = f.startAfter
		sb.nextState = stateStarted
	}
	f.sandboxes[sb.ID] = sb
	writeJSON(w, http.StatusOK, sb.sandbox)
}

func (f *fakeDaytona) handleList(w http.ResponseWriter, r *http.Request) {
	var filter map[string]string
	if raw := r.URL.Query().Get("labels"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &filter); err != nil {
			writeErr(w, http.StatusBadRequest, "labels must be JSON")
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []sandbox{}
	if !f.listLag {
		for _, sb := range f.sandboxes {
			match := true
			for k, v := range filter {
				if sb.Labels[k] != v {
					match = false
				}
			}
			if match {
				items = append(items, sb.sandbox)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": nil})
}

func (f *fakeDaytona) handleGet(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.lookup(r.PathValue("id"))
	if sb == nil {
		writeErr(w, http.StatusNotFound, "Sandbox not found")
		return
	}
	if sb.pollsLeft > 0 {
		sb.pollsLeft--
		if sb.pollsLeft == 0 {
			sb.State = sb.nextState
		}
	}
	writeJSON(w, http.StatusOK, sb.sandbox)
}

func (f *fakeDaytona) handleDelete(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.lookup(r.PathValue("id"))
	if sb == nil {
		writeErr(w, http.StatusNotFound, "Sandbox not found")
		return
	}
	delete(f.sandboxes, sb.ID)
	f.deletedIDs = append(f.deletedIDs, sb.ID)
	writeJSON(w, http.StatusOK, sb.sandbox)
}

func (f *fakeDaytona) transition(w http.ResponseWriter, r *http.Request, via, to string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.lookup(r.PathValue("id"))
	if sb == nil {
		writeErr(w, http.StatusNotFound, "Sandbox not found")
		return
	}
	sb.State, sb.pollsLeft, sb.nextState = via, 2, to
	writeJSON(w, http.StatusOK, sb.sandbox)
}

func (f *fakeDaytona) handleStart(w http.ResponseWriter, r *http.Request) {
	f.transition(w, r, "starting", stateStarted)
}

func (f *fakeDaytona) handleStop(w http.ResponseWriter, r *http.Request) {
	f.transition(w, r, stateStopping, stateStopped)
}

func (f *fakeDaytona) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.lookup(r.PathValue("id"))
	if sb == nil {
		writeErr(w, http.StatusNotFound, "Sandbox not found")
		return
	}
	f.snapshots[req.Name] = &snapshot{ID: "snap-" + req.Name, Name: req.Name, State: "snapshotting"}
	writeJSON(w, http.StatusOK, sb.sandbox)
}

func (f *fakeDaytona) handleGetSnapshot(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := f.snapshots[r.PathValue("ref")]
	if snap == nil {
		writeErr(w, http.StatusNotFound, "Snapshot not found")
		return
	}
	out := *snap
	snap.State = "active" // ready on the next poll
	writeJSON(w, http.StatusOK, out)
}

func (f *fakeDaytona) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name, snap := range f.snapshots {
		if snap.ID == r.PathValue("ref") {
			delete(f.snapshots, name)
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	writeErr(w, http.StatusNotFound, "Snapshot not found")
}

// running resolves a toolbox request to a started sandbox, or writes the
// error the real proxy sends. The caller must not hold f.mu.
func (f *fakeDaytona) running(w http.ResponseWriter, r *http.Request) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.sandboxes[r.PathValue("id")]
	if sb == nil {
		writeErr(w, http.StatusNotFound, "Sandbox not found")
		return false
	}
	if sb.State != stateStarted {
		writeErr(w, http.StatusBadRequest, "Sandbox is not started")
		return false
	}
	return true
}

func (f *fakeDaytona) handleSession(w http.ResponseWriter, r *http.Request) {
	if !f.running(w, r) {
		return
	}
	var req struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	f.sessions[req.SessionID] = true
	f.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeDaytona) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	delete(f.sessions, r.PathValue("sid"))
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// handleExec really runs the command line with the local sh, so the tests
// exercise the exact text the driver would send to a Daytona session.
func (f *fakeDaytona) handleExec(w http.ResponseWriter, r *http.Request) {
	if !f.running(w, r) {
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	known := f.sessions[r.PathValue("sid")]
	f.execBodies = append(f.execBodies, body)
	delay := f.execDelay
	f.mu.Unlock()
	if !known {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if async, _ := body["runAsync"].(bool); async {
		writeJSON(w, http.StatusAccepted, map[string]any{"cmdId": "cmd-1"})
		return
	}
	line, _ := body["command"].(string)
	cmd := exec.Command("sh", "-c", line)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	resp := map[string]any{"cmdId": "cmd-1", "stdout": "", "stderr": ""}
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Like the real daemon, only a non-zero exit code is sent.
		resp["exitCode"] = ee.ExitCode()
	}
	resp["stdout"], resp["stderr"] = stdout.String(), stderr.String()
	resp["output"] = stdout.String() + stderr.String()
	writeJSON(w, http.StatusOK, resp)
}

func (f *fakeDaytona) handleUpload(w http.ResponseWriter, r *http.Request) {
	if !f.running(w, r) {
		return
	}
	p := r.URL.Query().Get("path")
	file, _, err := r.FormFile("file")
	if err != nil || !strings.HasPrefix(p, "/") {
		writeErr(w, http.StatusBadRequest, "expected a multipart file and an absolute path")
		return
	}
	data, _ := io.ReadAll(file)
	f.mu.Lock()
	id := r.PathValue("id")
	if f.files[id] == nil {
		f.files[id] = map[string]fakeFile{}
	}
	f.files[id][p] = fakeFile{data: data, mode: "0644"}
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"name": p, "path": p, "type": "file"})
}

func (f *fakeDaytona) handleChmod(w http.ResponseWriter, r *http.Request) {
	if !f.running(w, r) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Query().Get("path")
	file, ok := f.files[r.PathValue("id")][p]
	if !ok {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	file.mode = r.URL.Query().Get("mode")
	f.files[r.PathValue("id")][p] = file
	w.WriteHeader(http.StatusOK)
}

func (f *fakeDaytona) handleFolder(w http.ResponseWriter, r *http.Request) {
	if !f.running(w, r) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id, p := r.PathValue("id"), r.URL.Query().Get("path")
	if f.files[id] == nil {
		f.files[id] = map[string]fakeFile{}
	}
	f.files[id][p] = fakeFile{dir: true, mode: r.URL.Query().Get("mode")}
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeDaytona) handleMove(w http.ResponseWriter, r *http.Request) {
	if !f.running(w, r) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	src, dst := r.URL.Query().Get("source"), r.URL.Query().Get("destination")
	file, ok := f.files[id][src]
	if !ok {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	delete(f.files[id], src)
	f.files[id][dst] = file
	w.WriteHeader(http.StatusOK)
}

func (f *fakeDaytona) handleRemove(w http.ResponseWriter, r *http.Request) {
	if !f.running(w, r) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id, p := r.PathValue("id"), r.URL.Query().Get("path")
	for k := range f.files[id] {
		if k == p || strings.HasPrefix(k, p+"/") {
			delete(f.files[id], k)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
