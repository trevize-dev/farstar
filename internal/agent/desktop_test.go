package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/desktop"
	"farstar.sh/farstar/internal/desktop/desktoptest"
)

func TestMain(m *testing.M) {
	desktoptest.Main()
	os.Exit(m.Run())
}

// desktopServer serves the agent's desktop routes directly, as the relay
// reaches them through the tunnel.
func desktopServer(t *testing.T, mutate func(*desktop.Config)) (*httptest.Server, *desktoptest.Fakes) {
	t.Helper()
	f := desktoptest.Install(t)
	cfg := desktop.Config{VoxlPath: f.Voxl, XvfbPath: f.Xvfb, WindowManager: "none", RestartBackoff: 50 * time.Millisecond}
	if mutate != nil {
		mutate(&cfg)
	}
	m := desktop.New(cfg)
	t.Cleanup(m.Close)
	mux := http.NewServeMux()
	registerDesktopManager(mux, m)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, f
}

// call sends a request with the access the relay would have granted.
func call(t *testing.T, method, url, access, body string, header http.Header) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if access != "" {
		req.Header.Set(agentapi.HeaderDesktopAccess, access)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("%s %s: voxl's password prompt reached the caller", method, url)
	}
	return resp.StatusCode, string(raw)
}

func TestDesktopLifecycle(t *testing.T) {
	srv, f := desktopServer(t, nil)
	const control, view = agentapi.DesktopAccessControl, agentapi.DesktopAccessView

	var st agentapi.DesktopStatus
	code, body := call(t, "GET", srv.URL+"/v1/desktop/status", view, "", nil)
	if json.Unmarshal([]byte(body), &st); code != 200 || st.State != agentapi.DesktopStopped {
		t.Fatalf("status = %d %s", code, body)
	}
	if code, body := call(t, "GET", srv.URL+"/v1/desktop/stream/", control, "", nil); code != http.StatusServiceUnavailable || !strings.Contains(body, "stopped") {
		t.Errorf("stream before start = %d %s, want 503", code, body)
	}

	// Without the relay's grant, and with a view grant, nothing starts.
	for _, access := range []string{"", view, "CONTROL"} {
		if code, _ := call(t, "POST", srv.URL+"/v1/desktop/start", access, "{}", nil); code != http.StatusForbidden {
			t.Errorf("start with access %q = %d, want 403", access, code)
		}
	}
	if code, body := call(t, "POST", srv.URL+"/v1/desktop/start", control, `{"width":5}`, nil); code != http.StatusBadRequest {
		t.Errorf("bad width = %d %s, want 400", code, body)
	}
	if code, body := call(t, "POST", srv.URL+"/v1/desktop/start", control, `{`, nil); code != http.StatusBadRequest {
		t.Errorf("bad body = %d %s, want 400", code, body)
	}

	code, body = call(t, "POST", srv.URL+"/v1/desktop/start", control, `{"width":1024,"height":768,"fps":20}`, nil)
	if json.Unmarshal([]byte(body), &st); code != 200 || st.State != agentapi.DesktopRunning || st.Width != 1024 || st.Height != 768 || st.FPS != 20 || st.Display != ":99" || st.StartedAt == nil {
		t.Fatalf("start = %d %s", code, body)
	}
	password := f.Starts(t, "voxl")[0].Password
	if strings.Contains(body, password) {
		t.Error("the start response carries the voxl credential")
	}
	// An empty body means "whatever is running".
	if code, _ := call(t, "POST", srv.URL+"/v1/desktop/start", control, "", nil); code != 200 {
		t.Errorf("second start = %d, want 200", code)
	}
	if code, body := call(t, "POST", srv.URL+"/v1/desktop/start", control, `{"width":800}`, nil); code != http.StatusConflict {
		t.Errorf("start with another size = %d %s, want 409", code, body)
	}
	if n := len(f.Starts(t, "voxl")); n != 1 {
		t.Errorf("voxl was started %d times", n)
	}

	if code, _ := call(t, "POST", srv.URL+"/v1/desktop/stop", view, "", nil); code != http.StatusForbidden {
		t.Errorf("stop with view access = %d, want 403", code)
	}
	code, body = call(t, "POST", srv.URL+"/v1/desktop/stop", control, "", nil)
	if json.Unmarshal([]byte(body), &st); code != 200 || st.State != agentapi.DesktopStopped {
		t.Errorf("stop = %d %s", code, body)
	}
}

func TestDesktopMissingBinary(t *testing.T) {
	srv, _ := desktopServer(t, func(c *desktop.Config) { c.VoxlPath = "/no/such/voxl" })
	code, body := call(t, "POST", srv.URL+"/v1/desktop/start", agentapi.DesktopAccessControl, "{}", nil)
	if code != http.StatusNotImplemented || !strings.Contains(body, "voxl was not found") || !strings.Contains(body, "FARSTAR_VOXL_PATH") {
		t.Errorf("start without voxl = %d %s", code, body)
	}
}

func TestDesktopProxyInjectsTheCredential(t *testing.T) {
	srv, f := desktopServer(t, nil)
	const control, view = agentapi.DesktopAccessControl, agentapi.DesktopAccessView
	if code, body := call(t, "POST", srv.URL+"/v1/desktop/start", control, "{}", nil); code != 200 {
		t.Fatalf("start = %d %s", code, body)
	}
	password := f.Starts(t, "voxl")[0].Password
	stream := srv.URL + "/v1/desktop/stream/"

	// What a caller sends must neither reach voxl nor replace the agent's
	// credential.
	hostile := http.Header{
		"Authorization": {"Bearer guess"},
		"Cookie":        {"session=1"},
		"Origin":        {"https://relay.example.com"},
	}
	code, body := call(t, "GET", stream+"?token=guess&stats", control, "", hostile)
	if code != 200 || !strings.Contains(body, `src="client.js"`) {
		t.Fatalf("page = %d %s", code, body)
	}
	var page *desktoptest.Event
	for _, ev := range f.Events(t) {
		if ev.Kind == "http" && ev.Path == "/" {
			page = &ev
		}
	}
	if page == nil {
		t.Fatal("voxl did not see the page request")
	}
	if got := page.Header.Get("Authorization"); got != "Bearer "+password {
		t.Error("the agent did not inject voxl's credential")
	}
	if page.Query != "stats=" || !strings.HasPrefix(page.Host, "127.0.0.1:") {
		t.Errorf("voxl saw query %q host %q", page.Query, page.Host)
	}
	for _, h := range []string{"Cookie", "Origin", agentapi.HeaderDesktopAccess} {
		if page.Header.Get(h) != "" {
			t.Errorf("voxl saw the caller's %s header", h)
		}
	}

	for _, tc := range []struct {
		method, path, access string
		want                 int
	}{
		{"GET", "client.js", view, 200},
		{"GET", "screenshot", view, 200},
		{"GET", "stats", view, 200},
		{"GET", "files/list", view, 403},
		{"POST", "record/start", view, 403},
		{"POST", "screenshot", view, 403},
		{"GET", "files/list", "", 403},
		{"GET", "files/list", control, 200},
		{"POST", "record/start", control, 200},
		{"GET", "no/such", control, 404},
	} {
		if code, body := call(t, tc.method, stream+tc.path, tc.access, "", nil); code != tc.want {
			t.Errorf("%s %s with access %q = %d %s, want %d", tc.method, tc.path, tc.access, code, body, tc.want)
		}
	}
}

func TestDesktopSocket(t *testing.T) {
	srv, f := desktopServer(t, nil)
	if code, body := call(t, "POST", srv.URL+"/v1/desktop/start", agentapi.DesktopAccessControl, "{}", nil); code != 200 {
		t.Fatalf("start = %d %s", code, body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/desktop/stream/ws"
	open := func(access string) (*websocket.Conn, map[string]any) {
		t.Helper()
		c, _, err := desktoptest.Dial(ctx, t, wsURL, http.Header{
			agentapi.HeaderDesktopAccess: {access},
			"Origin":                     {"https://relay.example.com"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var hello map[string]any
		if err := json.Unmarshal(data, &hello); err != nil || hello["t"] != "hello" {
			t.Fatalf("first message = %q", data)
		}
		if typ, data, err := c.Read(ctx); err != nil || typ != websocket.MessageBinary || data[0] != 0x01 {
			t.Fatalf("video message: %v %q %v", typ, data, err)
		}
		return c, hello
	}
	send := func(c *websocket.Conn, typ websocket.MessageType, data string) {
		t.Helper()
		if err := c.Write(ctx, typ, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	reply := func(c *websocket.Conn) string {
		t.Helper()
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	driver, hello := open(agentapi.DesktopAccessControl)
	if hello["readOnly"] != false || hello["files"] == nil {
		t.Errorf("driver hello = %v", hello)
	}
	send(driver, websocket.MessageText, "m,10,20")
	if got := reply(driver); got != "got:m,10,20" {
		t.Errorf("driver input reply = %q", got)
	}
	send(driver, websocket.MessageBinary, "\x11png")
	if got := reply(driver); got != "gotbin:4" {
		t.Errorf("driver clipboard reply = %q", got)
	}

	viewer, hello := open(agentapi.DesktopAccessView)
	if hello["readOnly"] != true || hello["files"] != nil || hello["mic"] != false || hello["w"] != float64(1280) {
		t.Errorf("viewer hello = %v", hello)
	}
	// Everything that would act on the desktop, then one harmless ack. The
	// socket is ordered, so the ack's reply coming first proves the rest
	// was dropped.
	for _, input := range []string{"m,1,2", "b,1,1", "k,65,1", "sp,0,10", "s,0,1", "r", "c,pasted", "mi,1", "sz,800,600", "ds,1", "ax,1", ",m,1,2", " m,1,2"} {
		send(viewer, websocket.MessageText, input)
	}
	send(viewer, websocket.MessageBinary, "\x11png")
	send(viewer, websocket.MessageBinary, "\x12opus")
	send(viewer, websocket.MessageBinary, "a,1")
	send(viewer, websocket.MessageText, "a,7")
	if got := reply(viewer); got != "got:a,7" {
		t.Errorf("first reply to the viewer = %q, want only the ack to get through", got)
	}
	for _, allowed := range []string{"v,1", "au,0", "kf", "po,123"} {
		send(viewer, websocket.MessageText, allowed)
		if got := reply(viewer); got != "got:"+allowed {
			t.Errorf("reply to %q = %q", allowed, got)
		}
	}
	var fromViewer []string
	for _, ev := range f.Events(t) {
		if ev.Kind == "ws" {
			fromViewer = append(fromViewer, ev.Data)
		}
	}
	if got, want := strings.Join(fromViewer, " "), "m,10,20 4 a,7 v,1 au,0 kf po,123"; got != want {
		t.Errorf("voxl received %q, want %q", got, want)
	}

	// A request without the relay's grant is a viewer.
	anonymous, hello := open("")
	if hello["readOnly"] != true {
		t.Errorf("hello without a grant = %v", hello)
	}
	send(anonymous, websocket.MessageText, "k,65,1")
	send(anonymous, websocket.MessageText, "kf")
	if got := reply(anonymous); got != "got:kf" {
		t.Errorf("reply without a grant = %q", got)
	}
}

func TestViewerHelloLeavesOtherMessagesAlone(t *testing.T) {
	for _, msg := range []string{`{"t":"ping","s":12}`, `{"t":"clip","d":"say \"hello\""}`, `not json "hello"`} {
		if got := string(viewerHello([]byte(msg))); got != msg {
			t.Errorf("viewerHello(%s) = %s", msg, got)
		}
	}
}
