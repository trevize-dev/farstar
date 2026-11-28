package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"

	"github.com/coder/websocket"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/desktop"
)

// desktopStreamPrefix is where the agent serves the streamer. Everything
// below it is the streamer's own URL space.
const desktopStreamPrefix = "/v1/desktop/stream"

// desktopHandler serves the desktop API: the lifecycle of the display stack
// and a reverse proxy to voxl, the streamer.
//
// voxl listens on the loopback interface and asks for a password only the
// agent knows. The proxy adds it to every request it forwards, so the stream
// is reachable through the agent, and so through the relay's token check,
// and by no other route.
type desktopHandler struct {
	m     *desktop.Manager
	proxy *httputil.ReverseProxy
}

// registerDesktop adds the desktop routes, configured from the environment.
// It returns the manager, which the caller closes to stop the desktop.
func registerDesktop(mux *http.ServeMux) *desktop.Manager {
	m := desktop.New(desktop.ConfigFromEnv())
	registerDesktopManager(mux, m)
	return m
}

func registerDesktopManager(mux *http.ServeMux, m *desktop.Manager) {
	d := &desktopHandler{m: m}
	d.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			up := pr.In.Context().Value(upstreamKey{}).(desktop.Upstream)
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = up.Addr
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, desktopStreamPrefix)
			pr.Out.URL.RawPath = ""
			// voxl takes its password as "token" too; a caller must not be
			// able to try one.
			q := pr.Out.URL.Query()
			q.Del("token")
			pr.Out.URL.RawQuery = q.Encode()
			// voxl only answers for an address, and turns away a browser
			// whose page came from another origin. The relay has already
			// checked the caller, so present the request as a local program.
			pr.Out.Host = up.Addr
			for _, h := range []string{"Origin", "Referer", "Cookie", "Forwarded", agentapi.HeaderDesktopAccess} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Set("Authorization", "Bearer "+up.Credential)
		},
		Transport: &http.Transport{
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     30 * time.Second,
		},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			// A browser shown this header would ask its user for voxl's
			// password, which nobody outside the agent has.
			resp.Header.Del("WWW-Authenticate")
			if resp.StatusCode == http.StatusUnauthorized {
				return errors.New("the desktop streamer refused the agent's credential")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadGateway, "desktop streamer: "+err.Error())
		},
	}
	mux.HandleFunc("POST /v1/desktop/start", d.start)
	mux.HandleFunc("POST /v1/desktop/stop", d.stop)
	mux.HandleFunc("GET /v1/desktop/status", d.status)
	mux.HandleFunc(desktopStreamPrefix+"/", d.stream)
}

type upstreamKey struct{}

// canControl reports whether the relay granted the caller control of the
// desktop. Anything else, including no header at all, is view-only.
func canControl(r *http.Request) bool {
	return r.Header.Get(agentapi.HeaderDesktopAccess) == agentapi.DesktopAccessControl
}

func desktopStatus(s desktop.Status) agentapi.DesktopStatus {
	out := agentapi.DesktopStatus{
		State:         s.State,
		Display:       s.Display,
		Width:         s.Width,
		Height:        s.Height,
		FPS:           s.FPS,
		ReadOnly:      s.ReadOnly,
		WindowManager: s.WindowManager,
		Restarts:      s.Restarts,
		Error:         s.Error,
	}
	if !s.StartedAt.IsZero() {
		out.StartedAt = &s.StartedAt
	}
	return out
}

func (d *desktopHandler) start(w http.ResponseWriter, r *http.Request) {
	if !canControl(r) {
		writeError(w, http.StatusForbidden, "starting the desktop needs the desktop scope")
		return
	}
	var req agentapi.DesktopStartRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	st, err := d.m.Start(r.Context(), desktop.Options{Width: req.Width, Height: req.Height, FPS: req.FPS, ReadOnly: req.ReadOnly})
	var missing *desktop.MissingBinaryError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, desktopStatus(st))
	case errors.Is(err, desktop.ErrInvalidOptions):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, desktop.ErrConflict):
		writeError(w, http.StatusConflict, err.Error()+"; stop the desktop first")
	case errors.As(err, &missing):
		// The sandbox image cannot do this, however often it is asked.
		writeError(w, http.StatusNotImplemented, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (d *desktopHandler) stop(w http.ResponseWriter, r *http.Request) {
	if !canControl(r) {
		writeError(w, http.StatusForbidden, "stopping the desktop needs the desktop scope")
		return
	}
	writeJSON(w, http.StatusOK, desktopStatus(d.m.Stop()))
}

func (d *desktopHandler) status(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, desktopStatus(d.m.Status()))
}

// viewerPaths are the streamer's endpoints a view-only caller may GET: the
// page and its assets, the socket, and the endpoints that only look at the
// screen. Files and recordings are not among them.
var viewerPaths = map[string]bool{
	"/":            true,
	"/index.html":  true,
	"/client.js":   true,
	"/worker.js":   true,
	"/audio.js":    true,
	"/mic.js":      true,
	"/favicon.ico": true,
	"/inter.woff2": true,
	"/healthz":     true,
	"/ws":          true,
	"/screenshot":  true,
	"/stats":       true,
	"/wait":        true,
}

// viewerCommands are the socket commands a viewer may send: frame acks,
// video and audio on and off, keyframe requests and ping replies. They are
// what voxl itself accepts from a --read-only viewer; every other command
// acts on the desktop.
var viewerCommands = map[string]bool{"a": true, "v": true, "au": true, "kf": true, "po": true}

// maxViewerCommand bounds a viewer's command, and maxViewerArgs its
// arguments: frame ids, switches and timestamps.
const (
	maxViewerCommand = 128
	maxViewerArgs    = 4
)

// viewerCommand reports whether a viewer may send msg: one of
// viewerCommands, followed by a few numeric arguments.
func viewerCommand(msg []byte) bool {
	if len(msg) > maxViewerCommand {
		return false
	}
	parts := bytes.Split(msg, []byte(","))
	if !viewerCommands[string(parts[0])] || len(parts)-1 > maxViewerArgs {
		return false
	}
	for _, arg := range parts[1:] {
		if !numericArg(arg) {
			return false
		}
	}
	return true
}

func numericArg(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if (c < '0' || c > '9') && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

// viewerHello marks voxl's hello message read-only, so the page hides the
// controls a viewer cannot use. Other messages pass through unchanged.
func viewerHello(msg []byte) []byte {
	if !bytes.Contains(msg, []byte(`"hello"`)) {
		return msg
	}
	var hello map[string]json.RawMessage
	if json.Unmarshal(msg, &hello) != nil || string(hello["t"]) != `"hello"` {
		return msg
	}
	hello["readOnly"] = json.RawMessage("true")
	hello["mic"] = json.RawMessage("false")
	delete(hello, "files")
	delete(hello, "resize")
	out, err := json.Marshal(hello)
	if err != nil {
		return msg
	}
	return out
}

// headerHasToken reports whether any of the header's comma-separated values
// is token, ignoring case.
func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

func isWebSocket(r *http.Request) bool {
	return headerHasToken(r.Header, "Upgrade", "websocket") && headerHasToken(r.Header, "Connection", "upgrade")
}

// viewerSocketPath is voxl's socket: video out, input in.
const viewerSocketPath = "/ws"

func (d *desktopHandler) stream(w http.ResponseWriter, r *http.Request) {
	up, err := d.m.Upstream()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "the desktop is "+d.m.Status().State+"; start it with POST /v1/desktop/start")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, desktopStreamPrefix)
	if !canControl(r) {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !viewerPaths[path] {
			writeError(w, http.StatusForbidden, "this needs the desktop scope; the token only allows watching")
			return
		}
		// A viewer's socket never reaches voxl directly, whatever its
		// headers say, and no other request of a viewer may switch
		// protocols through the proxy.
		if path == viewerSocketPath {
			if !isWebSocket(r) {
				writeError(w, http.StatusBadRequest, "expected a WebSocket upgrade")
				return
			}
			d.viewerSocket(w, r, up)
			return
		}
		if r.Header.Get("Upgrade") != "" || headerHasToken(r.Header, "Connection", "upgrade") {
			writeError(w, http.StatusForbidden, "this needs the desktop scope; the token only allows watching")
			return
		}
	}
	d.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), upstreamKey{}, up)))
}

// viewerSocket relays voxl's socket to a view-only caller message by
// message, forwarding the video and dropping everything the caller sends
// that would act on the desktop.
func (d *desktopHandler) viewerSocket(w http.ResponseWriter, r *http.Request, up desktop.Upstream) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dialCtx, dialCancel := context.WithTimeout(ctx, 10*time.Second)
	target := "ws://" + up.Addr + strings.TrimPrefix(r.URL.Path, desktopStreamPrefix)
	server, _, err := websocket.Dial(dialCtx, target, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + up.Credential}},
	})
	dialCancel()
	if err != nil {
		writeError(w, http.StatusBadGateway, "desktop streamer: the stream could not be opened")
		return
	}
	defer server.CloseNow()
	server.SetReadLimit(-1) // video frames

	// The relay authenticated the caller and checked its origin.
	viewer, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer viewer.CloseNow()
	viewer.SetReadLimit(64 << 10) // nothing a viewer may send is large

	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		defer cancel()
		for {
			typ, data, err := viewer.Read(ctx)
			if err != nil {
				return
			}
			// Binary messages are clipboard images and microphone audio.
			if typ != websocket.MessageText || !viewerCommand(data) {
				continue
			}
			if server.Write(ctx, typ, data) != nil {
				return
			}
		}
	}()
	for {
		typ, data, err := server.Read(ctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageText {
			data = viewerHello(data)
		}
		if viewer.Write(ctx, typ, data) != nil {
			break
		}
	}
	// The closing handshake runs while the input goroutine still reads: its
	// Read sees the viewer's close frame and returns. Then stop it for good
	// and wait, so nothing uses either socket after this returns.
	_ = viewer.Close(websocket.StatusGoingAway, "")
	cancel()
	viewer.CloseNow()
	server.CloseNow()
	<-inputDone
}
