package agent

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/tunnel"
)

// NewHandler returns the agent's HTTP API. Callers reach it only through the
// tunnel; the relay has already authenticated and authorized every request.
//
// Supervised processes started through it are not persisted and are not
// stopped with it.
func NewHandler(version string) http.Handler {
	sup, err := newSupervisor("", slog.Default())
	if err != nil {
		panic(err)
	}
	h, _ := newHandler(version, nil, newActivity(""), sup, 0)
	return h
}

// DefaultMaxUpload is the largest file PUT /v1/files accepts unless the agent
// is configured otherwise (Config.MaxUploadBytes).
const DefaultMaxUpload int64 = 2 << 30

// newHandler is NewHandler for a running agent: st, when set, lets the
// control plane replace the agent's token through PUT /v1/token. maxUpload
// bounds uploads; 0 means DefaultMaxUpload. The returned function stops what
// the handler started on its own, the desktop.
func newHandler(version string, st *state, act *activity, sup *supervisor, maxUpload int64) (http.Handler, func()) {
	if maxUpload <= 0 {
		maxUpload = DefaultMaxUpload
	}
	h := &handler{version: version, state: st, maxUpload: maxUpload}
	act.mu.Lock()
	act.busyFn = sup.busy
	act.mu.Unlock()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/activity", act.serveActivity)
	mux.HandleFunc("PUT /v1/activity/holds/{name}", act.serveHold)
	mux.HandleFunc("DELETE /v1/activity/holds/{name}", act.serveRelease)
	mux.HandleFunc("GET /v1/processes", sup.serveList)
	mux.HandleFunc("GET /v1/processes/{name}", sup.serveGet)
	mux.HandleFunc("PUT /v1/processes/{name}", sup.servePut)
	mux.HandleFunc("DELETE /v1/processes/{name}", sup.serveDelete)
	mux.HandleFunc("POST /v1/processes/{name}/restart", sup.serveRestart)
	mux.HandleFunc("GET /v1/processes/{name}/logs", sup.serveLogs)
	mux.HandleFunc("PUT /v1/token", h.replaceToken)
	mux.HandleFunc("GET /v1/info", h.info)
	mux.HandleFunc("POST /v1/exec", h.exec)
	mux.HandleFunc("GET /v1/pty", h.pty)
	mux.HandleFunc("GET /v1/dial", h.dial)
	mux.HandleFunc("GET /v1/listen", h.listen)
	mux.HandleFunc("GET /v1/files", h.getFile)
	mux.HandleFunc("PUT /v1/files", h.putFile)
	mux.HandleFunc("DELETE /v1/files", h.deleteFile)
	mux.HandleFunc("GET /v1/files/list", h.listFiles)
	dm := registerDesktop(mux)
	return act.track(mux), dm.Close
}

type handler struct {
	version string
	// state is nil when the handler is not part of a running agent.
	state *state
	// maxUpload is the largest file putFile accepts, in bytes.
	maxUpload int64
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, agentapi.ErrorBody{Error: msg})
}

func (h *handler) info(w http.ResponseWriter, _ *http.Request) {
	host, _ := os.Hostname()
	writeJSON(w, http.StatusOK, agentapi.Info{
		Version:  h.version,
		Hostname: host,
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
	})
}

// absPath returns the cleaned "path" query parameter, which must be absolute.
func absPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := r.URL.Query().Get("path")
	if !filepath.IsAbs(p) {
		writeError(w, http.StatusBadRequest, "path must be absolute")
		return "", false
	}
	return filepath.Clean(p), true
}

func fileError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, fs.ErrPermission):
		writeError(w, http.StatusForbidden, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// pseudoFS lists where the kernel serves generated files. Their reported size
// says nothing about their content: most files in /proc report 0 bytes, and
// files in /sys report a page.
var pseudoFS = []string{"/proc", "/sys"}

// sizeIsReliable reports whether the size of the regular file at p (already
// cleaned) can go into Content-Length.
func sizeIsReliable(p string, size int64) bool {
	if size == 0 {
		// Empty, or generated: stream it and let the end of the body tell.
		return false
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	for _, dir := range pseudoFS {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return false
		}
	}
	return true
}

func (h *handler) getFile(w http.ResponseWriter, r *http.Request) {
	p, ok := absPath(w, r)
	if !ok {
		return
	}
	// O_NONBLOCK: opening a FIFO without a writer would otherwise block
	// until one appears. It changes nothing for regular files, which are all
	// that is served.
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		fileError(w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fileError(w, err)
		return
	}
	switch {
	case st.IsDir():
		writeError(w, http.StatusBadRequest, "path is a directory")
		return
	case !st.Mode().IsRegular():
		writeError(w, http.StatusBadRequest, "path is not a regular file")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if sizeIsReliable(p, st.Size()) {
		w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	}
	_, _ = io.Copy(w, f)
}

func (h *handler) putFile(w http.ResponseWriter, r *http.Request) {
	p, ok := absPath(w, r)
	if !ok {
		return
	}
	mode := fs.FileMode(0o644)
	if m := r.URL.Query().Get("mode"); m != "" {
		v, err := strconv.ParseUint(m, 8, 32)
		if err != nil {
			writeError(w, http.StatusBadRequest, "mode must be octal")
			return
		}
		mode = fs.FileMode(v).Perm()
	}
	if r.ContentLength > h.maxUpload {
		writeError(w, http.StatusRequestEntityTooLarge, tooLarge(h.maxUpload))
		return
	}
	body := http.MaxBytesReader(w, r.Body, h.maxUpload)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fileError(w, err)
		return
	}
	// Write to a temporary file and rename, so readers never see a partial
	// file and a dropped connection leaves the old content in place.
	tmp, err := os.CreateTemp(dir, ".farstar-upload-*")
	if err != nil {
		fileError(w, err)
		return
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, body); err != nil {
		tmp.Close()
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeError(w, http.StatusRequestEntityTooLarge, tooLarge(h.maxUpload))
			return
		}
		writeError(w, http.StatusBadRequest, "upload interrupted: "+err.Error())
		return
	}
	if err := errors.Join(tmp.Chmod(mode), tmp.Close()); err != nil {
		fileError(w, err)
		return
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		fileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func tooLarge(limit int64) string {
	return "the file is larger than this agent accepts (" + strconv.FormatInt(limit, 10) + " bytes)"
}

// systemDirs are the top-level directories DELETE /v1/files refuses to
// remove, along with "/" itself. They are a guard against mistakes, not a
// security boundary: a files token can still delete anything under them.
var systemDirs = map[string]bool{
	"/bin": true, "/boot": true, "/dev": true, "/etc": true, "/home": true,
	"/lib": true, "/lib32": true, "/lib64": true, "/libx32": true, "/media": true,
	"/mnt": true, "/opt": true, "/proc": true, "/root": true, "/run": true,
	"/sbin": true, "/snap": true, "/srv": true, "/sys": true, "/tmp": true,
	"/usr": true, "/var": true,
}

func (h *handler) deleteFile(w http.ResponseWriter, r *http.Request) {
	p, ok := absPath(w, r)
	if !ok {
		return
	}
	if p == "/" || systemDirs[p] {
		writeError(w, http.StatusBadRequest, "refusing to delete "+p)
		return
	}
	if err := os.RemoveAll(p); err != nil {
		fileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) listFiles(w http.ResponseWriter, r *http.Request) {
	p, ok := absPath(w, r)
	if !ok {
		return
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		fileError(w, err)
		return
	}
	out := make([]agentapi.FileEntry, 0, len(entries))
	for _, e := range entries {
		st, err := e.Info()
		if err != nil {
			continue // removed while listing
		}
		out = append(out, agentapi.FileEntry{
			Name:    e.Name(),
			Size:    st.Size(),
			Mode:    uint32(st.Mode().Perm()),
			IsDir:   e.IsDir(),
			ModTime: st.ModTime(),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// upgradePort validates an upgrade request and returns its port parameter.
func upgradePort(w http.ResponseWriter, r *http.Request) (int, bool) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), agentapi.UpgradeTCP) {
		writeError(w, http.StatusBadRequest, "expected Upgrade: "+agentapi.UpgradeTCP)
		return 0, false
	}
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		writeError(w, http.StatusBadRequest, "port must be 1-65535")
		return 0, false
	}
	return port, true
}

// hijack switches the connection to a raw byte stream.
func hijack(w http.ResponseWriter) (io.ReadWriteCloser, bool) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeError(w, http.StatusInternalServerError, "connection cannot be upgraded")
		return nil, false
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return nil, false
	}
	_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + agentapi.UpgradeTCP + "\r\n\r\n")
	if err := buf.Flush(); err != nil {
		conn.Close()
		return nil, false
	}
	// buf.Reader may already hold bytes the peer sent after the request.
	return struct {
		io.Reader
		io.Writer
		io.Closer
	}{buf.Reader, conn, conn}, true
}

// listen opens a local port in the sandbox and carries every connection made
// to it back to the caller, as streams of a nested tunnel. It is how a
// sandbox reaches a service on a developer's machine. The listener lives as
// long as the request's connection.
func (h *handler) listen(w http.ResponseWriter, r *http.Request) {
	port, ok := upgradePort(w, r)
	if !ok {
		return
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		writeError(w, http.StatusConflict, "cannot listen on port "+strconv.Itoa(port)+": "+err.Error())
		return
	}
	defer ln.Close()
	conn, ok := hijack(w)
	if !ok {
		return
	}
	sess, err := tunnel.Client(conn)
	if err != nil {
		conn.Close()
		return
	}
	defer sess.Close()
	go func() {
		<-sess.CloseChan()
		ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		st, err := sess.Open()
		if err != nil {
			c.Close()
			return
		}
		go tunnel.Pipe(c, st)
	}
}

// dial upgrades the request to a raw TCP connection to a local port.
func (h *handler) dial(w http.ResponseWriter, r *http.Request) {
	port, ok := upgradePort(w, r)
	if !ok {
		return
	}
	target, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		writeError(w, http.StatusBadGateway, "nothing is listening on port "+strconv.Itoa(port))
		return
	}
	conn, ok := hijack(w)
	if !ok {
		target.Close()
		return
	}
	tunnel.Pipe(conn, target)
}
