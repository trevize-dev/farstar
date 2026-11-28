package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"farstar.sh/farstar/internal/agentapi"
)

func TestDropQueryParam(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", ""},
		{"a=1&b", "a=1&b"},
		{"a;b=1&token=x", "a;b=1"},
		{"a=1;token=x&b=2", "b=2"},
		{"token=x", ""},
		{"x=%zz&token=1&flag", "x=%zz&flag"},
		{"tok%65n=1&b=2", "b=2"},
		{"tokens=1", "tokens=1"},
	} {
		if got := dropQueryParam(tc.raw, "token"); got != tc.want {
			t.Errorf("dropQueryParam(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestStripFarstarCookies(t *testing.T) {
	h := http.Header{"Cookie": {`a="x y"; farstar_preview=t; __Host-farstar_preview=t; b=1`, "__Host-farstar_desktop_sbx123=t"}}
	stripFarstarCookies(h)
	if got := h.Values("Cookie"); len(got) != 1 || got[0] != `a="x y"; b=1` {
		t.Errorf("cookies = %q", got)
	}
	// Untouched when there is nothing to strip, even if Go cannot parse it.
	h = http.Header{"Cookie": {"weird;;=x; b"}}
	stripFarstarCookies(h)
	if got := h.Get("Cookie"); got != "weird;;=x; b" {
		t.Errorf("cookie rewritten to %q", got)
	}
}

func TestFilterSetCookie(t *testing.T) {
	h := http.Header{"Set-Cookie": {
		"ok=1; Path=/",
		"own=1; Domain=3000-sbx123.preview.test",
		"dot=1; domain=.3000-SBX123.preview.test",
		"wide=1; Domain=preview.test",
		"parent=1; Domain=.test",
		"farstar_preview=x",
		"__Host-farstar_preview=x; Secure; Path=/",
		"__Host-farstar_desktop_sbx=x; Secure; Path=/",
		"twice=1; Domain=3000-sbx123.preview.test; Domain=preview.test",
	}}
	filterSetCookie(h, "3000-sbx123.preview.test:8080")
	want := []string{"ok=1; Path=/", "own=1; Domain=3000-sbx123.preview.test", "dot=1; domain=.3000-SBX123.preview.test"}
	got := h.Values("Set-Cookie")
	if len(got) != len(want) {
		t.Fatalf("Set-Cookie = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Set-Cookie[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestCookieRequestAllowed(t *testing.T) {
	req := func(method, host, origin string, https, ws bool) *http.Request {
		r := httptest.NewRequest(method, "http://"+host+"/", nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if https {
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		if ws {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		}
		return r
	}
	const h = "3000-sbx123.preview.test"
	for _, tc := range []struct {
		name string
		r    *http.Request
		want bool
	}{
		{"navigation", req("GET", h, "", true, false), true},
		{"same-origin POST", req("POST", h, "https://"+h, true, false), true},
		{"same-origin POST, default port", req("POST", h+":443", "https://"+h, true, false), true},
		{"POST without Origin", req("POST", h, "", true, false), false},
		{"sibling POST", req("POST", h, "https://8080-sbx999.preview.test", true, false), false},
		{"downgraded scheme", req("POST", h, "http://"+h, true, false), false},
		{"null origin", req("POST", h, "null", true, false), false},
		{"WebSocket without Origin", req("GET", h, "", true, true), false},
		{"sibling WebSocket", req("GET", h, "https://8080-sbx999.preview.test", true, true), false},
		{"same-origin WebSocket", req("GET", h, "https://"+h, true, true), true},
		{"cross-origin GET", req("GET", h, "https://evil.test", true, false), false},
		{"plain HTTP", req("PUT", h, "http://"+h, false, false), true},
	} {
		if got := cookieRequestAllowed(tc.r); got != tc.want {
			t.Errorf("%s: allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHasDotSegment(t *testing.T) {
	for p, want := range map[string]bool{
		"/v1/sandboxes/x/agent/v1/desktop/stream/../../exec": true,
		"/v1/sandboxes/x/agent/./v1/exec":                    true,
		"/v1/sandboxes/x/agent/v1/files/..":                  true,
		"/v1/sandboxes/x/agent/v1/desktop/stream/a..b/c.js":  false,
	} {
		if got := hasDotSegment(p); got != want {
			t.Errorf("hasDotSegment(%q) = %v", p, got)
		}
	}
}

func testRelay(t *testing.T, peers func(context.Context) []string) *Relay {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(nil)
	return New(Config{PublicKey: pub, PeerKey: bytes.Repeat([]byte("k"), MinPeerKeyBytes), Peers: peers})
}

func TestHopSignature(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := testRelay(t, nil)
	r.cfg.Now = func() time.Time { return now }
	signed := func(sandbox, method, path string) *http.Request {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set(hopHeader, r.signHop(sandbox, method, path))
		return req
	}
	if hop, ok := r.checkHop(httptest.NewRequest("GET", "/x", nil), "sbx123"); hop || !ok {
		t.Errorf("no header: hop=%v ok=%v", hop, ok)
	}
	if hop, ok := r.checkHop(signed("sbx123", "GET", "/x"), "sbx123"); !hop || !ok {
		t.Errorf("valid: hop=%v ok=%v", hop, ok)
	}
	for name, req := range map[string]*http.Request{
		"other sandbox": signed("sbx999", "GET", "/x"),
		"bare": func() *http.Request {
			q := httptest.NewRequest("GET", "/x", nil)
			q.Header.Set(hopHeader, "1")
			return q
		}(),
	} {
		if hop, ok := r.checkHop(req, "sbx123"); !hop || ok {
			t.Errorf("%s: hop=%v ok=%v, want refused", name, hop, ok)
		}
	}
	other := signed("sbx123", "GET", "/x")
	other.Method = "POST"
	if _, ok := r.checkHop(other, "sbx123"); ok {
		t.Error("a hop signed for GET was accepted for POST")
	}
	old := signed("sbx123", "GET", "/x")
	now = now.Add(time.Minute)
	if _, ok := r.checkHop(old, "sbx123"); ok {
		t.Error("a stale hop was accepted")
	}
	// Another key does not verify.
	r2 := testRelay(t, nil)
	r2.cfg.PeerKey = bytes.Repeat([]byte("x"), MinPeerKeyBytes)
	r2.cfg.Now = r.cfg.Now
	if _, ok := r2.checkHop(signed("sbx123", "GET", "/x"), "sbx123"); ok {
		t.Error("a hop signed with another key was accepted")
	}
}

func TestValidatePeerKey(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	peers := func(context.Context) []string { return nil }
	if err := (Config{PublicKey: pub, Peers: peers}).Validate(); err == nil {
		t.Error("peers without a key were accepted")
	}
	if err := (Config{PublicKey: pub, Peers: peers, PeerKey: make([]byte, 16)}).Validate(); err == nil {
		t.Error("a short peer key was accepted")
	}
	if err := (Config{PublicKey: pub, Peers: peers, PeerKey: make([]byte, 32)}).Validate(); err != nil {
		t.Error(err)
	}
}

// fakePeer answers signed discovery probes with a fixed status.
func fakePeer(t *testing.T, r *Relay, st agentapi.Status, probes *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		probes.Add(1)
		if req.Header.Get("Authorization") != "" {
			t.Error("a discovery probe carried an Authorization header")
		}
		sandbox := req.URL.Path[len(peerStatusPrefix):]
		if _, ok := r.checkHop(req, sandbox); !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(st)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestPeerForPicksTheRequestedClass(t *testing.T) {
	var probes atomic.Int32
	var urls []string
	r := testRelay(t, func(context.Context) []string { return urls })
	ctlOnly := fakePeer(t, r, agentapi.Status{Connected: true, Classes: []string{classControl}}, &probes)
	dataOnly := fakePeer(t, r, agentapi.Status{Connected: true, Classes: []string{classData}}, &probes)
	urls = []string{ctlOnly, dataOnly}

	if got := r.peerFor("sbx123", classData); got != dataOnly {
		t.Errorf("data class: peer = %q, want %q", got, dataOnly)
	}
	if got := r.peerFor("sbx123", classControl); got != ctlOnly {
		t.Errorf("control class: peer = %q, want %q", got, ctlOnly)
	}

	// Concurrent misses share one discovery.
	probes.Store(0)
	r.peers.forget("sbx456")
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.peerFor("sbx456", classData)
		}()
	}
	wg.Wait()
	if n := probes.Load(); n != int32(len(urls)) {
		t.Errorf("20 concurrent misses sent %d probes, want %d", n, len(urls))
	}
}

func TestPeerCacheIsBounded(t *testing.T) {
	c := newPeerCache()
	now := time.Now
	for i := range maxPeerCache + 50 {
		c.lookup(peerKey("sbx"+strconv.Itoa(i), classData), now, func() string { return "http://peer" })
	}
	if n := len(c.entries); n > maxPeerCache {
		t.Errorf("cache holds %d entries, limit %d", n, maxPeerCache)
	}
}
