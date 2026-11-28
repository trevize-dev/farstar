package e2b

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

const testAPIKey = "e2b_test_key"

// fakeSandbox is one sandbox held by the fake control API.
type fakeSandbox struct {
	id        string
	template  string
	state     string
	token     string
	metadata  map[string]string
	startedAt time.Time
}

// override lets a test answer one request itself. It returns false to let the
// fake handle the request normally.
type override func(w http.ResponseWriter, r *http.Request) bool

// fakeE2B is an in-memory stand-in for the E2B control API and for envd.
type fakeE2B struct {
	t    *testing.T
	api  *httptest.Server
	envd *httptest.Server

	mu        sync.Mutex
	sandboxes map[string]*fakeSandbox
	nextID    int
	requests  []string // "METHOD path" of every control API call
	creates   []apiNewSandbox
	connects  []apiConnect
	snapshots []apiSnapshotRequest
	templates map[string]bool // snapshot IDs that exist

	apiOverride  override
	envdOverride override
	// afterCreate runs with the lock held right after a sandbox is created.
	afterCreate func(sb *fakeSandbox)

	// envdNotReady makes that many command starts answer "port is not
	// open", as the proxy does while envd boots. A negative value never
	// recovers.
	envdNotReady int
	execs        []fakeExec
	files        map[string]fakeFile // "sandboxID:path"
	dirs         []string            // staging directories, "sandboxID:path"
	// run handles commands the built-in interpreter does not know.
	run func(req startRequest) fakeResult
}

type fakeExec struct {
	sandboxID string
	req       startRequest
	header    http.Header
}

type fakeFile struct {
	data string
	user string
	mode string
}

// fakeResult is what a command does in the fake envd.
type fakeResult struct {
	stdout, stderr string
	exitCode       int
	signaled       bool   // ended by a signal instead of exiting
	errCode        string // end the stream with this Connect error instead
	errMessage     string
	cut            bool // drop the connection after the start event
	hang           bool // never finish; wait for the client to go away
	endError       string
}

func newFake(t *testing.T) (*fakeE2B, *Driver) {
	t.Helper()
	f := &fakeE2B{
		t:         t,
		sandboxes: map[string]*fakeSandbox{},
		templates: map[string]bool{},
		files:     map[string]fakeFile{},
	}
	f.api = httptest.NewServer(http.HandlerFunc(f.serveAPI))
	f.envd = httptest.NewServer(http.HandlerFunc(f.serveEnvd))
	t.Cleanup(f.api.Close)
	t.Cleanup(f.envd.Close)

	d, err := New(provider.Credentials{"api_key": testAPIKey, "api_url": f.api.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.envdURL = func(string, string) string { return f.envd.URL }
	d.readyBackoff = time.Millisecond
	d.readyTimeout = 5 * time.Second
	return f, d
}

// add puts a sandbox into the fake without going through the driver.
func (f *fakeE2B) add(state string, metadata map[string]string, startedAt time.Time) *fakeSandbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addLocked(state, metadata, startedAt)
}

func (f *fakeE2B) addLocked(state string, metadata map[string]string, startedAt time.Time) *fakeSandbox {
	f.nextID++
	sb := &fakeSandbox{
		id:        fmt.Sprintf("sbx%d", f.nextID),
		template:  "base",
		state:     state,
		token:     fmt.Sprintf("token-%d", f.nextID),
		metadata:  metadata,
		startedAt: startedAt,
	}
	f.sandboxes[sb.id] = sb
	return sb
}

func (f *fakeE2B) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeE2B) exists(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.sandboxes[id]
	return ok
}

func (f *fakeE2B) stateOf(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb, ok := f.sandboxes[id]; ok {
		return sb.state
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"code": status, "message": message})
}

func (f *fakeE2B) detail(sb *fakeSandbox, withToken bool) map[string]any {
	d := map[string]any{
		"sandboxID":   sb.id,
		"templateID":  sb.template,
		"clientID":    "deprecated",
		"startedAt":   sb.startedAt.Format(time.RFC3339Nano),
		"endAt":       sb.startedAt.Add(time.Hour).Format(time.RFC3339Nano),
		"state":       sb.state,
		"metadata":    sb.metadata,
		"envdVersion": "0.6.4",
		"cpuCount":    2,
		"memoryMB":    512,
		"diskSizeMB":  1024,
		"domain":      nil,
	}
	if withToken {
		d["envdAccessToken"] = sb.token
	}
	return d
}

func (f *fakeE2B) serveAPI(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.EscapedPath()
	f.requests = append(f.requests, r.Method+" "+path)

	if r.Header.Get("X-API-Key") != testAPIKey {
		apiError(w, http.StatusUnauthorized, "invalid API key")
		return
	}
	if f.apiOverride != nil && f.apiOverride(w, r) {
		return
	}

	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case r.Method == http.MethodPost && path == "/v2/sandboxes":
		var body apiNewSandbox
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		f.creates = append(f.creates, body)
		sb := f.addLocked(stateRunning, body.Metadata, time.Now().UTC())
		sb.template = body.TemplateID
		if f.afterCreate != nil {
			f.afterCreate(sb)
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"sandboxID": sb.id, "templateID": sb.template, "clientID": "deprecated",
			"envdVersion": "0.6.4", "envdAccessToken": sb.token, "domain": nil,
		})

	case r.Method == http.MethodGet && path == "/v2/sandboxes":
		want, _ := url.ParseQuery(r.URL.Query().Get("metadata"))
		states := strings.Split(r.URL.Query().Get("state"), ",")
		out := []map[string]any{}
		for _, sb := range f.sandboxes {
			match := strings.Contains(","+strings.Join(states, ",")+",", ","+sb.state+",")
			for k := range want {
				if sb.metadata[k] != want.Get(k) {
					match = false
				}
			}
			if match {
				out = append(out, f.detail(sb, false))
			}
		}
		writeJSON(w, http.StatusOK, out)

	case len(parts) == 2 && parts[0] == "sandboxes" && r.Method == http.MethodGet:
		sb, ok := f.sandboxes[parts[1]]
		if !ok {
			apiError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		writeJSON(w, http.StatusOK, f.detail(sb, true))

	case len(parts) == 2 && parts[0] == "sandboxes" && r.Method == http.MethodDelete:
		if _, ok := f.sandboxes[parts[1]]; !ok {
			apiError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		delete(f.sandboxes, parts[1])
		w.WriteHeader(http.StatusNoContent)

	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "pause" && r.Method == http.MethodPost:
		sb, ok := f.sandboxes[parts[1]]
		switch {
		case !ok:
			apiError(w, http.StatusNotFound, "sandbox not found")
		case sb.state == statePaused:
			apiError(w, http.StatusConflict, "sandbox is already paused")
		default:
			sb.state = statePaused
			w.WriteHeader(http.StatusNoContent)
		}

	case len(parts) == 4 && parts[0] == "v2" && parts[1] == "sandboxes" && parts[3] == "connect" && r.Method == http.MethodPost:
		sb, ok := f.sandboxes[parts[2]]
		if !ok {
			apiError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		var body apiConnect
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.connects = append(f.connects, body)
		status := http.StatusOK
		if sb.state == statePaused {
			sb.state = stateRunning
			status = http.StatusCreated
		}
		writeJSON(w, status, map[string]any{
			"sandboxID": sb.id, "templateID": sb.template, "clientID": "deprecated",
			"envdVersion": "0.6.4", "envdAccessToken": sb.token,
		})

	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "snapshots" && r.Method == http.MethodPost:
		if _, ok := f.sandboxes[parts[1]]; !ok {
			apiError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		var body apiSnapshotRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.snapshots = append(f.snapshots, body)
		id := "team/" + body.Name + ":default"
		f.templates[id] = true
		writeJSON(w, http.StatusCreated, map[string]any{"snapshotID": id, "names": []string{id}})

	case len(parts) == 2 && parts[0] == "templates" && r.Method == http.MethodDelete:
		id, _ := url.PathUnescape(parts[1])
		if !f.templates[id] {
			apiError(w, http.StatusNotFound, "template not found")
			return
		}
		delete(f.templates, id)
		w.WriteHeader(http.StatusNoContent)

	default:
		apiError(w, http.StatusNotImplemented, "fake: no route for "+r.Method+" "+path)
	}
}

// proxyError answers the way the E2B proxy in front of envd does.
func proxyError(w http.ResponseWriter, id, message string) {
	writeJSON(w, http.StatusBadGateway, map[string]any{"sandboxId": id, "message": message, "code": http.StatusBadGateway})
}

func envelope(flags byte, v any) []byte {
	raw, _ := json.Marshal(v)
	out := make([]byte, 5, 5+len(raw))
	out[0] = flags
	binary.BigEndian.PutUint32(out[1:], uint32(len(raw)))
	return append(out, raw...)
}

func (f *fakeE2B) serveEnvd(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("E2b-Sandbox-Id")
	f.mu.Lock()
	sb, ok := f.sandboxes[id]
	running := ok && sb.state == stateRunning
	token := ""
	if ok {
		token = sb.token
	}
	ov := f.envdOverride
	f.mu.Unlock()

	if r.Header.Get("E2b-Sandbox-Port") != "49983" {
		proxyError(w, id, "fake: missing E2b-Sandbox-Port")
		return
	}
	if !running {
		proxyError(w, id, "The sandbox was not found")
		return
	}
	if r.Header.Get("X-Access-Token") != token {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"code": 401, "message": "unauthorized access, please provide a valid access token or method signing if supported"})
		return
	}
	if ov != nil && ov(w, r) {
		return
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
		f.serveStart(w, r, id)
	case r.Method == http.MethodPost && r.URL.Path == "/files":
		f.serveFiles(w, r, id)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"code": 404, "message": "fake envd: no route"})
	}
}

func (f *fakeE2B) serveStart(w http.ResponseWriter, r *http.Request, id string) {
	f.mu.Lock()
	notReady := f.envdNotReady != 0
	if f.envdNotReady > 0 {
		f.envdNotReady--
	}
	f.mu.Unlock()
	if notReady {
		proxyError(w, id, "The sandbox is running but port is not open")
		return
	}

	if ct := r.Header.Get("Content-Type"); ct != "application/connect+json" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"code": "unknown", "message": "bad content type " + ct})
		return
	}
	if r.Header.Get("Connect-Protocol-Version") != "1" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_argument", "message": "missing Connect-Protocol-Version"})
		return
	}
	flags, payload, err := readEnvelope(r.Body)
	if err != nil || flags != 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_argument", "message": "bad envelope"})
		return
	}
	var req startRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_argument", "message": err.Error()})
		return
	}

	f.mu.Lock()
	f.execs = append(f.execs, fakeExec{sandboxID: id, req: req, header: r.Header.Clone()})
	res := f.interpret(id, req)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/connect+json")
	w.WriteHeader(http.StatusOK)
	flusher := w.(http.Flusher)
	send := func(flags byte, v any) {
		_, _ = w.Write(envelope(flags, v))
		flusher.Flush()
	}
	event := func(kind string, v any) map[string]any {
		return map[string]any{"event": map[string]any{kind: v}}
	}

	if res.errCode != "" {
		send(flagEndStream, map[string]any{"error": map[string]any{"code": res.errCode, "message": res.errMessage}})
		return
	}
	send(0, event("start", map[string]any{"pid": 4242}))
	if res.cut {
		panic(http.ErrAbortHandler)
	}
	if res.hang {
		send(0, event("keepalive", map[string]any{}))
		<-r.Context().Done()
		return
	}
	if res.stdout != "" {
		// Split in two to exercise reassembly.
		half := len(res.stdout) / 2
		for _, chunk := range []string{res.stdout[:half], res.stdout[half:]} {
			if chunk != "" {
				send(0, event("data", map[string]any{"stdout": base64.StdEncoding.EncodeToString([]byte(chunk))}))
			}
		}
	}
	send(0, event("keepalive", map[string]any{}))
	if res.stderr != "" {
		send(0, event("data", map[string]any{"stderr": base64.StdEncoding.EncodeToString([]byte(res.stderr))}))
	}
	end := map[string]any{"exited": !res.signaled, "status": fmt.Sprintf("exit status %d", res.exitCode)}
	if res.signaled {
		end["status"] = "signal: killed"
	}
	if res.endError != "" {
		end["error"] = res.endError
	}
	if res.exitCode != 0 {
		// proto3 JSON omits zero values, so a zero exit code is absent.
		end["exitCode"] = res.exitCode
	}
	send(0, event("end", end))
	send(flagEndStream, map[string]any{})
}

// interpret is a tiny command interpreter. It runs with the lock held.
func (f *fakeE2B) interpret(id string, req startRequest) fakeResult {
	args := req.Process.Args
	switch req.Process.Cmd {
	case "true":
		return fakeResult{}
	case "chmod":
		if len(args) == 2 {
			if file, ok := f.files[id+":"+args[1]]; ok {
				file.mode = args[0]
				f.files[id+":"+args[1]] = file
				return fakeResult{}
			}
		}
		return fakeResult{stderr: "chmod: no such file\n", exitCode: 1}
	case "sh":
		// The fixed scripts of a private WriteFile: argv is
		// -c SCRIPT farstar-write ARGS...
		if len(args) >= 3 && args[0] == "-c" {
			rest := args[3:]
			switch {
			case args[1] == writePrepareScript && len(rest) == 1:
				f.dirs = append(f.dirs, id+":"+rest[0])
				return fakeResult{}
			case args[1] == writeFinishScript && len(rest) == 4:
				file, ok := f.files[id+":"+rest[1]]
				if !ok {
					return fakeResult{stderr: "chmod: no such file\n", exitCode: 1}
				}
				file.mode = rest[0]
				delete(f.files, id+":"+rest[1])
				f.files[id+":"+rest[2]] = file
				return fakeResult{}
			}
		}
	case "rm":
		return fakeResult{}
	case "cat":
		if len(args) == 1 {
			if file, ok := f.files[id+":"+args[0]]; ok {
				return fakeResult{stdout: file.data}
			}
		}
		return fakeResult{stderr: "cat: no such file\n", exitCode: 1}
	}
	if f.run != nil {
		return f.run(req)
	}
	return fakeResult{errCode: "invalid_argument", errMessage: "fake: unknown command " + req.Process.Cmd}
}

func (f *fakeE2B) serveFiles(w http.ResponseWriter, r *http.Request, id string) {
	path := r.URL.Query().Get("path")
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "message": "unsupported content type"})
		return
	}
	part, err := mr.NextPart()
	if err != nil || part.FormName() != "file" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "message": "no file part"})
		return
	}
	data, err := io.ReadAll(part)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"code": 500, "message": err.Error()})
		return
	}
	f.mu.Lock()
	f.files[id+":"+path] = fakeFile{data: string(data), user: r.URL.Query().Get("username")}
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, []map[string]any{{"path": path, "name": path[strings.LastIndex(path, "/")+1:], "type": "file"}})
}
