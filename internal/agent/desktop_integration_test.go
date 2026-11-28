package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/desktop"
	"farstar.sh/farstar/internal/desktop/desktoptest"
)

// TestDesktopWithRealVoxl runs the agent's desktop routes against the real
// voxl and Xvfb. It is opt-in, because it needs both installed (see
// docs/desktop.md):
//
//	FARSTAR_DESKTOP_INTEGRATION=1 go test ./internal/agent -run RealVoxl -v
func TestDesktopWithRealVoxl(t *testing.T) {
	if os.Getenv("FARSTAR_DESKTOP_INTEGRATION") == "" {
		t.Skip("set FARSTAR_DESKTOP_INTEGRATION=1 to run against a real voxl and Xvfb")
	}
	for _, bin := range []string{"voxl", "Xvfb"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("%s is not installed: %v", bin, err)
		}
	}
	m := desktop.New(desktop.Config{WindowManager: "none"})
	t.Cleanup(m.Close)
	mux := http.NewServeMux()
	registerDesktopManager(mux, m)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	const control, view = agentapi.DesktopAccessControl, agentapi.DesktopAccessView
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	code, body := call(t, "POST", srv.URL+"/v1/desktop/start", control, `{"width":1024,"height":768,"fps":15}`, nil)
	var st agentapi.DesktopStatus
	if json.Unmarshal([]byte(body), &st); code != 200 || st.State != agentapi.DesktopRunning || st.Display == "" {
		t.Fatalf("start = %d %s", code, body)
	}
	t.Logf("desktop running on display %s", st.Display)
	up, err := m.Upstream()
	if err != nil {
		t.Fatal(err)
	}

	// voxl itself: loopback only, and nothing without the agent's credential.
	if !strings.HasPrefix(up.Addr, "127.0.0.1:") {
		t.Fatalf("voxl listens on %s", up.Addr)
	}
	direct := func(mutate func(*http.Request)) int {
		req, _ := http.NewRequest("GET", "http://"+up.Addr+"/screenshot", nil)
		if mutate != nil {
			mutate(req)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := direct(nil); code != http.StatusUnauthorized {
		t.Errorf("voxl without the credential = %d, want 401", code)
	}
	if code := direct(func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+up.Credential) }); code != 200 {
		t.Errorf("voxl with the credential = %d, want 200", code)
	}
	if code := direct(func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+up.Credential)
		r.Host = "relay.example.com"
	}); code != http.StatusForbidden {
		t.Errorf("voxl asked for another host = %d, want 403", code)
	}

	// Through the agent: the page with relative URLs, and the screen.
	stream := srv.URL + "/v1/desktop/stream/"
	browser := http.Header{"Origin": {"https://relay.example.com"}, "Cookie": {"a=b"}}
	code, page := call(t, "GET", stream, view, "", browser)
	if code != 200 || !strings.Contains(page, `src="client.js"`) || strings.Contains(page, `src="/`) || strings.Contains(page, `href="/`) {
		t.Errorf("page = %d; it must load its assets by relative URL", code)
	}
	if strings.Contains(page, up.Credential) {
		t.Error("the page carries the voxl credential")
	}
	for _, asset := range []string{"client.js", "worker.js", "favicon.ico"} {
		if code, _ := call(t, "GET", stream+asset, view, "", browser); code != 200 {
			t.Errorf("GET %s = %d", asset, code)
		}
	}
	code, shot := call(t, "GET", stream+"screenshot", view, "", browser)
	if code != 200 {
		t.Fatalf("screenshot = %d %s", code, shot)
	}
	img, err := png.DecodeConfig(strings.NewReader(shot))
	if err != nil || img.Width != 1024 || img.Height != 768 {
		t.Errorf("screenshot is %dx%d (%v), want 1024x768", img.Width, img.Height, err)
	}
	if code, _ := call(t, "GET", stream+"files/list?path=", view, "", nil); code != http.StatusForbidden {
		t.Errorf("viewer files/list = %d, want 403", code)
	}
	if code, body := call(t, "GET", stream+"wait?idle=100&timeout=3000", view, "", nil); code != 200 || !strings.Contains(body, "seq") {
		t.Errorf("wait = %d %s", code, body)
	}

	// The socket, as a viewer and as a driver.
	wsURL := "ws" + strings.TrimPrefix(stream, "http") + "ws"
	open := func(access string) (*websocket.Conn, map[string]any) {
		t.Helper()
		c, _, err := desktoptest.Dial(ctx, t, wsURL, http.Header{agentapi.HeaderDesktopAccess: {access}, "Origin": {"https://relay.example.com"}})
		if err != nil {
			t.Fatalf("socket with access %q: %v", access, err)
		}
		// voxl sends video once the client asks for it, as its page does.
		if err := c.Write(ctx, websocket.MessageText, []byte("v,1")); err != nil {
			t.Fatal(err)
		}
		var hello map[string]any
		gotVideo := false
		for hello == nil || !gotVideo {
			typ, data, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("socket with access %q: %v (hello %v, video %v)", access, err, hello, gotVideo)
			}
			if typ == websocket.MessageBinary && data[0] == 0x01 {
				gotVideo = true
			}
			var msg map[string]any
			if typ == websocket.MessageText && json.Unmarshal(data, &msg) == nil && msg["t"] == "hello" {
				hello = msg
			}
		}
		return c, hello
	}
	viewer, hello := open(view)
	if hello["readOnly"] != true || hello["w"] != float64(1024) || hello["h"] != float64(768) || hello["files"] != nil {
		t.Errorf("viewer hello = %v", hello)
	}
	driver, hello := open(control)
	if hello["readOnly"] == true || hello["w"] != float64(1024) {
		t.Errorf("driver hello = %v", hello)
	}

	// A driver's input reaches the X server and a viewer's does not. The
	// pointer starts in the middle of the screen; xdotool, when installed,
	// reads where it is.
	pointer := func() string {
		out, err := exec.Command("xdotool", "getmouselocation").Output()
		if err != nil {
			return ""
		}
		return string(bytes.Fields(out)[0]) + " " + string(bytes.Fields(out)[1])
	}
	os.Setenv("DISPLAY", st.Display)
	if _, err := exec.LookPath("xdotool"); err != nil {
		t.Log("xdotool is not installed; not checking where the pointer went")
	} else {
		start := pointer()
		_ = viewer.Write(ctx, websocket.MessageText, []byte("m,40,50"))
		_ = viewer.Write(ctx, websocket.MessageText, []byte("kf"))
		time.Sleep(time.Second)
		if got := pointer(); got != start {
			t.Errorf("a viewer moved the pointer from %q to %q", start, got)
		}
		_ = driver.Write(ctx, websocket.MessageText, []byte("m,40,50"))
		desktoptest.WaitFor(t, "the driver's pointer move to arrive", func() bool { return pointer() == "x:40 y:50" })
	}

	// voxl is restarted when it dies, and the stream comes back.
	out, err := exec.Command("pkill", "-KILL", "-x", "voxl").CombinedOutput()
	if err != nil {
		t.Fatalf("pkill voxl: %v %s", err, out)
	}
	desktoptest.WaitFor(t, "voxl to be restarted", func() bool {
		s := m.Status()
		return s.Restarts >= 1 && s.State == desktop.StateRunning
	})
	if code, _ := call(t, "GET", stream+"screenshot", view, "", nil); code != 200 {
		t.Errorf("screenshot after the restart = %d", code)
	}

	code, body = call(t, "POST", srv.URL+"/v1/desktop/stop", control, "", nil)
	if code != 200 || !strings.Contains(body, agentapi.DesktopStopped) {
		t.Errorf("stop = %d %s", code, body)
	}
	for _, name := range []string{"voxl", "Xvfb"} {
		desktoptest.WaitFor(t, name+" to be gone", func() bool {
			return exec.Command("pgrep", "-x", name).Run() != nil
		})
	}
}
