package relay_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

func TestPreviewCookiesOverHTTPS(t *testing.T) {
	e := start(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, c := range r.Cookies() {
			if strings.Contains(c.Name, "farstar_") {
				t.Errorf("cookie %s reached the application", c.Name)
			}
		}
		w.Header().Add("Set-Cookie", "app=1; Path=/")
		w.Header().Add("Set-Cookie", "own=1; Domain="+r.Host)
		w.Header().Add("Set-Cookie", "wide=1; Domain="+previewDomain)
		w.Header().Add("Set-Cookie", "__Host-farstar_preview=forged; Secure; Path=/")
		w.Header().Add("Set-Cookie", "farstar_desktop=forged; Domain="+previewDomain)
		fmt.Fprintf(w, "%s q=%s cookie=%s", r.Method, r.URL.RawQuery, r.Header.Get("Cookie"))
	}))
	defer backend.Close()
	host := fmt.Sprintf("%d-%s.%s", portOf(backend), sandbox, previewDomain)
	tok := e.token(sandbox, time.Hour, token.ScopePorts)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path string, mutate func(*http.Request)) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, e.relay.URL+path, nil)
		req.Host = host
		req.Header.Set("X-Forwarded-Proto", "https")
		if mutate != nil {
			mutate(req)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}

	resp, _ := do("GET", "/p?flag&farstar_token="+url.QueryEscape(tok)+"&a;b=1", nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/p?flag&a;b=1" {
		t.Fatalf("link: %d location %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cs := resp.Cookies()
	if len(cs) != 1 || cs[0].Name != "__Host-farstar_preview" || !cs[0].Secure || cs[0].Path != "/" || cs[0].Domain != "" {
		t.Fatalf("link cookie = %+v", cs)
	}
	cookie := cs[0].Name + "=" + cs[0].Value + "; app=1"
	withCookie := func(origin string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("Cookie", cookie)
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
		}
	}

	// Navigation with the cookie works and keeps the query as it was.
	resp, body := do("GET", "/p?flag&a;b=1", withCookie(""))
	if resp.StatusCode != 200 || body != "GET q=flag&a;b=1 cookie=app=1" {
		t.Errorf("GET with cookie: %d %q", resp.StatusCode, body)
	}
	got := resp.Header.Values("Set-Cookie")
	if len(got) != 2 || !strings.HasPrefix(got[0], "app=1") || !strings.HasPrefix(got[1], "own=1") {
		t.Errorf("Set-Cookie passed to the browser = %q", got)
	}

	// The unprefixed name, which a sibling host could set, is not accepted.
	if resp, _ := do("GET", "/", func(r *http.Request) { r.Header.Set("Cookie", "farstar_preview="+tok) }); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unprefixed cookie over HTTPS: %d, want 401", resp.StatusCode)
	}

	// State-changing requests and sockets need this host's origin.
	for name, tc := range map[string]struct {
		method, origin string
		want           int
	}{
		"POST same origin":      {"POST", "https://" + host, 200},
		"POST no origin":        {"POST", "", 403},
		"POST sibling":          {"POST", "https://8080-sbxother1." + previewDomain, 403},
		"POST downgraded":       {"POST", "http://" + host, 403},
		"GET cross-origin read": {"GET", "https://8080-sbxother1." + previewDomain, 403},
	} {
		if resp, _ := do(tc.method, "/", withCookie(tc.origin)); resp.StatusCode != tc.want {
			t.Errorf("%s: %d, want %d", name, resp.StatusCode, tc.want)
		}
	}
	resp, _ = do("GET", "/", func(r *http.Request) {
		withCookie("https://8080-sbxother1." + previewDomain)(r)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("sibling WebSocket with cookie: %d, want 403", resp.StatusCode)
	}
	// A bearer token is not something a browser attaches by itself.
	if resp, _ := do("POST", "/", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("Origin", "https://elsewhere.example")
	}); resp.StatusCode != 200 {
		t.Errorf("bearer POST from another origin: %d, want 200", resp.StatusCode)
	}
}

func TestDesktopCookieOverHTTPS(t *testing.T) {
	e := start(t)
	link := e.relay.URL + "/v1/sandboxes/" + sandbox + "/agent/v1/desktop/stream/?token=" + url.QueryEscape(e.token(sandbox, time.Hour, token.ScopeDesktopView))
	resp := fetch(t, "GET", link, func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") })
	cs := resp.Cookies()
	if resp.StatusCode != http.StatusFound || len(cs) != 1 {
		t.Fatalf("link: %d cookies %v", resp.StatusCode, cs)
	}
	if c := cs[0]; c.Name != "__Host-farstar_desktop_"+sandbox || !c.Secure || c.Path != "/" || c.Domain != "" {
		t.Errorf("desktop cookie = %+v", c)
	}
}

func TestSandboxRouteHardening(t *testing.T) {
	e := start(t)
	base := e.relay.URL + "/v1/sandboxes/" + sandbox
	exec := e.token(sandbox, time.Hour, token.ScopeExec, token.ScopeDesktopView)

	// The token goes in the query only on a terminal or desktop WebSocket.
	for _, p := range []string{"/agent/v1/info", "/agent/v1/exec", "/status"} {
		if resp := fetch(t, "GET", base+p+"?token="+url.QueryEscape(exec), nil); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s with ?token=: %d, want 401", p, resp.StatusCode)
		}
	}
	// Dot segments never reach the scope check.
	req, _ := http.NewRequest("GET", base+"/agent/v1/desktop/stream/x", nil)
	req.URL.Path = "/v1/sandboxes/" + sandbox + "/agent/v1/desktop/stream/../../exec"
	req.Header.Set("Authorization", "Bearer "+exec)
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("dot segments: %d, want 400", resp.StatusCode)
	}
	// A hop header from outside is refused, signed or not.
	for _, v := range []string{"1", "v1.1.AAAA"} {
		if resp := fetch(t, "GET", base+"/agent/v1/info", func(r *http.Request) {
			withBearer(exec)(r)
			r.Header.Set("Farstar-Relay-Hop", v)
		}); resp.StatusCode != http.StatusForbidden {
			t.Errorf("hop header %q: %d, want 403", v, resp.StatusCode)
		}
	}
	// A relay miss is marked as such.
	other := e.token("sbxnowhere1", time.Hour, token.ScopeExec)
	resp2 := fetch(t, "GET", e.relay.URL+"/v1/sandboxes/sbxnowhere1/agent/v1/info", withBearer(other))
	if resp2.StatusCode != http.StatusServiceUnavailable || resp2.Header.Get(relay.MissHeader) == "" {
		t.Errorf("unconnected sandbox: %d, miss header %q", resp2.StatusCode, resp2.Header.Get(relay.MissHeader))
	}
}
