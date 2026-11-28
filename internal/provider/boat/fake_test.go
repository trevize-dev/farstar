package boat

import (
	"encoding/base64"
	"encoding/json"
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

const fakeKey = "boat_test_key"

type fakeSandbox struct {
	sandbox
	pollsLeft int
	nextState string
	env       map[string]string
}

type fakeFile struct {
	data []byte
	mode string
	dir  bool
}

// injected is a canned answer for one route.
type injected struct {
	times  int // remaining uses; negative means forever
	status int
	body   string
	header http.Header
}

// fakeBoat is an in-memory stand-in for the boat API under /api/v1 and for
// the signed upload URLs under /upload.
type fakeBoat struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	seq       int
	tokens    map[string]bool // accepted bearer tokens
	sandboxes map[string]*fakeSandbox
	files     map[string]map[string]fakeFile
	saved     map[string]*savedSnapshot
	idem      map[string]idemEntry
	uploads   map[string]string // upload token -> "sandbox\x00path"
	failures  map[string][]*injected

	// Knobs.
	startPolls    int // GETs before a new or resumed sandbox is ready
	stopPolls     int
	snapPolls     int
	inlineLimit   int // PUT /files refuses more than this; 0 means 5 MiB
	finalState    string
	trialAccount  bool
	snapshotFails bool

	// Observations.
	creates     []map[string]any
	createHdrs  []http.Header
	commands    []map[string]any
	auths       []string
	requests    []string
	uploadAuths []string
	deleted     []string
}

type idemEntry struct {
	body string
	id   string
}

func newFake(t *testing.T) *fakeBoat {
	t.Helper()
	f := &fakeBoat{
		t:          t,
		tokens:     map[string]bool{fakeKey: true},
		sandboxes:  map[string]*fakeSandbox{},
		files:      map[string]map[string]fakeFile{},
		saved:      map[string]*savedSnapshot{},
		idem:       map[string]idemEntry{},
		uploads:    map[string]string{},
		failures:   map[string][]*injected{},
		startPolls: 1,
		stopPolls:  1,
		snapPolls:  1,
		finalState: stateIdle,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// driver returns an API-key driver for the fake with short timings.
func (f *fakeBoat) driver(creds provider.Credentials) *Driver {
	f.t.Helper()
	c := provider.Credentials{"api_key": fakeKey, "api_url": f.srv.URL + "/api/v1"}
	for k, v := range creds {
		c[k] = v
	}
	d, err := New(c)
	if err != nil {
		f.t.Fatal(err)
	}
	fast(d)
	return d
}

func fast(d *Driver) {
	d.pollInterval = 5 * time.Millisecond
	d.createTimeout = 5 * time.Second
	d.stateTimeout = 5 * time.Second
	d.snapshotTimeout = 5 * time.Second
	d.probeTimeout = 2 * time.Second
	d.maxRateWait = 2 * time.Second
}

// fail makes the next n requests to route ("METHOD /pattern", with {id} for
// a sandbox id) answer status and body.
func (f *fakeBoat) fail(route string, n, status int, body string, header http.Header) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[route] = append(f.failures[route], &injected{times: n, status: status, body: body, header: header})
}

func errBody(status int, code, msg string, details map[string]any) string {
	b, _ := json.Marshal(map[string]any{
		"ok": false, "type": "sandbox.error", "status": status, "code": code, "message": msg,
		"error": map[string]any{"code": code, "message": msg, "status": status, "details": details},
	})
	return string(b)
}

func (f *fakeBoat) writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	io.WriteString(w, errBody(status, code, msg, nil))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// route turns a request path into its pattern: sandbox ids become {id}.
func route(method, p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		if strings.HasPrefix(s, "bx_") {
			parts[i] = "{id}"
		}
		if i > 0 && parts[i-1] == "saved-snapshots" && s != "" {
			parts[i] = "{name}"
		}
	}
	return method + " " + strings.Join(parts, "/")
}

func (f *fakeBoat) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/upload/") {
		f.serveUpload(w, r)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/v1")
	rt := route(r.Method, p)
	f.mu.Lock()
	f.requests = append(f.requests, rt)
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	if list := f.failures[rt]; len(list) > 0 {
		inj := list[0]
		if inj.times > 0 {
			inj.times--
			if inj.times == 0 {
				f.failures[rt] = list[1:]
			}
		}
		f.mu.Unlock()
		for k, vs := range inj.header {
			w.Header()[k] = vs
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(inj.status)
		io.WriteString(w, inj.body)
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !f.tokens[tok] {
		f.mu.Unlock()
		f.writeErr(w, 401, "unauthorized", "Unauthorized")
		return
	}
	f.mu.Unlock()

	var body map[string]any
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				f.writeErr(w, 400, "invalid_json", "Request body must be valid JSON.")
				return
			}
		}
	}
	segs := strings.Split(strings.Trim(p, "/"), "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case rt == "POST /sandboxes":
		f.create(w, r, body)
	case len(segs) >= 2 && segs[0] == "sandboxes":
		sb := f.sandboxes[segs[1]]
		if sb == nil {
			f.writeErr(w, 404, "not_found", "Sandbox not found")
			return
		}
		f.sandboxRoute(w, r, sb, segs[2:], body)
	case rt == "POST /saved-snapshots":
		id, _ := body["sandboxId"].(string)
		name, _ := body["name"].(string)
		if f.sandboxes[id] == nil {
			f.writeErr(w, 404, "not_found", "Sandbox not found")
			return
		}
		if !savedSnapshotName.MatchString(name) {
			f.writeErr(w, 400, "invalid_name", "bad name")
			return
		}
		f.saved[name] = &savedSnapshot{Name: name, Status: "saving"}
		writeJSON(w, 202, map[string]any{"ok": true, "status": "saving", "snapshot": f.saved[name]})
	case len(segs) == 2 && segs[0] == "saved-snapshots":
		s := f.saved[segs[1]]
		if s == nil {
			f.writeErr(w, 404, "snapshot_not_found", "Saved snapshot not found")
			return
		}
		if r.Method == http.MethodDelete {
			delete(f.saved, segs[1])
			writeJSON(w, 200, map[string]any{"ok": true, "name": segs[1], "status": "deleted"})
			return
		}
		if s.Status == "saving" {
			f.snapPolls--
			if f.snapPolls <= 0 {
				s.Status = "ready"
				if f.snapshotFails {
					s.Status, s.Error = "failed", "capture failed"
				}
			}
		}
		writeJSON(w, 200, map[string]any{"ok": true, "snapshot": s})
	default:
		f.writeErr(w, 404, "not_found", "no route "+rt)
	}
}

func (f *fakeBoat) create(w http.ResponseWriter, r *http.Request, body map[string]any) {
	f.creates = append(f.creates, body)
	f.createHdrs = append(f.createHdrs, r.Header.Clone())
	if f.trialAccount && body["ttlSeconds"] == nil {
		f.writeErr(w, 400, codeTrialAutoStop, "The free trial needs an auto-stop of 2 hours at most.")
		return
	}
	raw, _ := json.Marshal(body)
	key := r.Header.Get("Idempotency-Key")
	if key != "" {
		if e, ok := f.idem[key]; ok {
			if e.body != string(raw) {
				f.writeErr(w, 409, codeIdemReused, "key reused with another body")
				return
			}
			writeJSON(w, 202, map[string]any{"ok": true, "status": "provisioning", "sandbox": f.sandboxes[e.id].sandbox})
			return
		}
	}
	if from, _ := body["from"].(string); from != "" {
		if s := f.saved[from]; s == nil || s.Status != "ready" {
			f.writeErr(w, 404, "snapshot_not_found", "Saved snapshot not found")
			return
		}
	}
	f.seq++
	id := fakeID(f.seq)
	now := time.Now().UTC().Format(time.RFC3339)
	labels := map[string]string{}
	if l, ok := body["labels"].(map[string]any); ok {
		for k, v := range l {
			labels[k], _ = v.(string)
		}
	}
	env := map[string]string{}
	if e, ok := body["env"].(map[string]any); ok {
		for k, v := range e {
			env[k], _ = v.(string)
		}
	}
	sb := &fakeSandbox{
		sandbox:   sandbox{ID: id, Name: "Sandbox", State: stateProvisioning, Labels: labels, CreatedAt: &now},
		pollsLeft: f.startPolls,
		nextState: f.finalState,
		env:       env,
	}
	f.sandboxes[id] = sb
	f.files[id] = map[string]fakeFile{}
	if key != "" {
		f.idem[key] = idemEntry{body: string(raw), id: id}
	}
	writeJSON(w, 202, map[string]any{"ok": true, "type": "sandbox.created", "status": "provisioning", "sandbox": sb.sandbox})
}

func inRoots(p string) bool { return inFileRoots(p) }

// fakeID renders n in boat's sandbox id alphabet.
func fakeID(n int) string {
	const alphabet = "23456789abcdefghjkmnpqrstuvwxyz"
	b := []byte("bx_22222222")
	for i := len(b) - 1; n > 0 && i >= 3; i-- {
		b[i] = alphabet[n%len(alphabet)]
		n /= len(alphabet)
	}
	return string(b)
}

func (f *fakeBoat) sandboxRoute(w http.ResponseWriter, r *http.Request, sb *fakeSandbox, rest []string, body map[string]any) {
	sub := strings.Join(rest, "/")
	str := func(k string) string { s, _ := body[k].(string); return s }
	files := f.files[sb.ID]
	switch {
	case sub == "" && r.Method == http.MethodGet:
		if sb.pollsLeft > 0 {
			sb.pollsLeft--
			if sb.pollsLeft == 0 {
				sb.State = sb.nextState
			}
		}
		writeJSON(w, 200, map[string]any{"ok": true, "type": "sandbox.info", "sandbox": sb.sandbox})
	case sub == "" && r.Method == http.MethodDelete:
		if r.Header.Get("X-Ascii-Confirm-Delete") != sb.ID {
			f.writeErr(w, 409, "confirmation_required", "confirm header mismatch")
			return
		}
		delete(f.sandboxes, sb.ID)
		f.deleted = append(f.deleted, sb.ID)
		writeJSON(w, 202, map[string]any{"ok": true, "operation": map[string]any{"id": "bdop_x", "status": "pending"}})
	case sub == "stop":
		if sb.State == stateArchived {
			writeJSON(w, 200, map[string]any{"ok": true, "status": "archived", "id": sb.ID})
			return
		}
		sb.State, sb.pollsLeft, sb.nextState = stateArchiving, f.stopPolls, stateArchived
		writeJSON(w, 202, map[string]any{"ok": true, "status": "archiving", "id": sb.ID})
	case sub == "resume":
		if up(sb.State) {
			writeJSON(w, 202, map[string]any{"ok": true, "status": "ready", "id": sb.ID})
			return
		}
		sb.State, sb.pollsLeft, sb.nextState = stateProvisioning, f.startPolls, stateReady
		writeJSON(w, 202, map[string]any{"ok": true, "status": "resuming", "id": sb.ID})
	case sub == "commands":
		f.commands = append(f.commands, body)
		if !up(sb.State) {
			f.writeErr(w, 409, codeMachineNotRunning, "no machine")
			return
		}
		line := str("command")
		if det, _ := body["detached"].(bool); det {
			writeJSON(w, 200, map[string]any{"ok": true, "type": "command.started", "processId": 7, "pid": 1234, "command": line})
			return
		}
		f.runCommand(w, sb, line)
	case sub == "files" && r.Method == http.MethodPut:
		p := str("path")
		if !inRoots(p) {
			f.writeErr(w, 400, "invalid_path", "path must be under /home/user or /tmp")
			return
		}
		data, err := base64.StdEncoding.DecodeString(str("content"))
		if err != nil || str("encoding") != "base64" {
			f.writeErr(w, 400, "invalid_encoding", "bad content")
			return
		}
		limit := f.inlineLimit
		if limit == 0 {
			limit = 5 << 20
		}
		if len(data) > limit {
			f.writeErr(w, 413, codeFileTooLarge, "too large")
			return
		}
		files[p] = fakeFile{data: data, mode: "0644"}
		writeJSON(w, 200, map[string]any{"ok": true, "type": "file.written", "path": p, "size": len(data)})
	case sub == "files" && r.Method == http.MethodDelete:
		p := r.URL.Query().Get("path")
		for k := range files {
			if k == p || strings.HasPrefix(k, p+"/") {
				delete(files, k)
			}
		}
		writeJSON(w, 200, map[string]any{"ok": true, "type": "file.deleted", "path": p})
	case sub == "files/folder":
		p := str("path")
		if !inRoots(p) {
			f.writeErr(w, 400, "invalid_path", "path must be under /home/user or /tmp")
			return
		}
		files[p] = fakeFile{dir: true, mode: "0" + str("mode")}
		writeJSON(w, 200, map[string]any{"ok": true, "type": "folder.created", "path": p})
	case sub == "files/permissions":
		p := str("path")
		ff, ok := files[p]
		if !ok {
			f.writeErr(w, 404, "not_found", "no such file")
			return
		}
		ff.mode = "0" + str("mode")
		files[p] = ff
		writeJSON(w, 200, map[string]any{"ok": true, "type": "file.permissions_set", "path": p, "mode": ff.mode})
	case sub == "files/move":
		src, dst := str("source"), str("destination")
		if !inRoots(src) || !inRoots(dst) {
			f.writeErr(w, 400, "invalid_path", "path must be under /home/user or /tmp")
			return
		}
		ff, ok := files[src]
		if !ok {
			f.writeErr(w, 404, "not_found", "no such file")
			return
		}
		files[dst] = ff
		delete(files, src)
		writeJSON(w, 200, map[string]any{"ok": true, "type": "file.moved", "path": src, "destination": dst})
	case sub == "files/upload-url":
		p := str("path")
		if !inRoots(p) {
			f.writeErr(w, 400, "invalid_path", "path must be under /home/user or /tmp")
			return
		}
		tok := randomHex(8)
		f.uploads[tok] = sb.ID + "\x00" + p
		writeJSON(w, 200, map[string]any{"ok": true, "type": "file.upload_url", "url": f.srv.URL + "/upload/" + tok + "?sig=secret",
			"method": "PUT", "path": p, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	default:
		f.writeErr(w, 404, "not_found", "no route "+sub)
	}
}

// runCommand answers a synchronous command. The fake knows the driver's own
// move script; anything else runs in a local sh (tests only send echo-like
// commands).
func (f *fakeBoat) runCommand(w http.ResponseWriter, sb *fakeSandbox, line string) {
	reply := func(code int, stdout, stderr string) {
		writeJSON(w, 200, map[string]any{"ok": true, "type": "command.finished", "success": code == 0,
			"exitCode": code, "stdout": stdout, "stderr": stderr, "timedOut": false})
	}
	if strings.Contains(line, `mv -f -- "$2" "$3"`) {
		args := shellWords(line)
		n := len(args)
		src, dst := args[n-2], args[n-1]
		ff, ok := f.files[sb.ID][src]
		if !ok {
			reply(1, "", "mv: cannot stat")
			return
		}
		if strings.HasPrefix(dst, "/root/") {
			reply(1, "", "mv: Permission denied")
			return
		}
		f.files[sb.ID][dst] = ff
		delete(f.files[sb.ID], src)
		reply(0, "", "")
		return
	}
	cmd := exec.Command("sh", "-c", line)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	for k, v := range sb.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = 127
		}
	}
	reply(code, stdout.String(), stderr.String())
}

// shellWords splits a line made of single-quoted words and bare words.
func shellWords(line string) []string {
	var out []string
	var cur strings.Builder
	in, have := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case in && c == '\'':
			in = false
		case in:
			cur.WriteByte(c)
		case c == '\'':
			in, have = true, true
		case c == '\\' && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
			have = true
		case c == ' ':
			if have {
				out = append(out, cur.String())
				cur.Reset()
				have = false
			}
		default:
			cur.WriteByte(c)
			have = true
		}
	}
	if have {
		out = append(out, cur.String())
	}
	return out
}

func (f *fakeBoat) serveUpload(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.URL.Path, "/upload/")
	data, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadAuths = append(f.uploadAuths, r.Header.Get("Authorization"))
	target, ok := f.uploads[tok]
	if !ok || r.Method != http.MethodPut || r.URL.Query().Get("sig") != "secret" {
		http.Error(w, "bad upload url", http.StatusForbidden)
		return
	}
	if r.ContentLength != int64(len(data)) {
		http.Error(w, "length mismatch", http.StatusBadRequest)
		return
	}
	id, p, _ := strings.Cut(target, "\x00")
	f.files[id][p] = fakeFile{data: data, mode: "0644"}
	w.WriteHeader(http.StatusOK)
}

func (f *fakeBoat) count(rt string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if r == rt {
			n++
		}
	}
	return n
}
