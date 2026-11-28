package provider

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewHTTPClientRedirects(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("X-API-Key")
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
		case "/here":
			http.Redirect(w, r, "/done", http.StatusFound)
		case "/done":
			w.Write([]byte(r.Header.Get("X-API-Key")))
		}
	}))
	defer origin.Close()

	c := NewHTTPClient(nil)
	req, _ := http.NewRequest(http.MethodGet, origin.URL+"/away", nil)
	req.Header.Set("X-API-Key", "secret")
	_, err := c.Do(req)
	if !errors.Is(err, ErrCrossOriginRedirect) {
		t.Fatalf("cross-origin redirect: err = %v, want ErrCrossOriginRedirect", err)
	}
	if leaked != "" {
		t.Fatalf("key reached the other origin: %q", leaked)
	}

	req, _ = http.NewRequest(http.MethodGet, origin.URL+"/here", nil)
	req.Header.Set("X-API-Key", "secret")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("same-origin redirect: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("same-origin redirect: status %d", resp.StatusCode)
	}
}

func TestValidHostname(t *testing.T) {
	for _, ok := range []string{"e2b.app", "E2B.dev", "a.b-c.example", "localhost"} {
		if !ValidHostname(ok) {
			t.Errorf("ValidHostname(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "e2b.app:443", "a@b", "a/b", "a?b", "a#b", `a\b`, "-a.com", "a-.com", "a..b", "a b", "evil.com/x", "a.com."} {
		if ValidHostname(bad) {
			t.Errorf("ValidHostname(%q) = true", bad)
		}
	}
}

func TestCacheBounded(t *testing.T) {
	c := NewCache[string, int](3)
	for i, k := range []string{"a", "b", "c", "d"} {
		c.Store(k, i)
	}
	if c.Len() != 3 {
		t.Fatalf("Len = %d, want 3", c.Len())
	}
	if _, ok := c.Load("a"); ok {
		t.Error("oldest entry was kept")
	}
	if v, ok := c.Load("d"); !ok || v != 3 {
		t.Errorf("Load(d) = %d, %v", v, ok)
	}
	// Deleting and re-adding many keys keeps the order queue bounded.
	for i := 0; i < 100; i++ {
		c.Store("x", i)
		c.Delete("x")
	}
	if len(c.order) > 2*c.max+1 {
		t.Errorf("order queue grew to %d", len(c.order))
	}
}

func TestGuardPrivateAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c := NewHTTPClient(nil)

	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("guard off: %v", err)
	}
	resp.Body.Close()

	GuardPrivateAddresses(true)
	defer GuardPrivateAddresses(false)
	c.CloseIdleConnections() // the guard applies when dialling
	if _, err := c.Get(srv.URL); !errors.Is(err, ErrPrivateAddress) {
		t.Fatalf("guard on: err = %v, want ErrPrivateAddress", err)
	}
	if err := checkDialIP(net.ParseIP("169.254.169.254")); err == nil {
		t.Fatal("link-local allowed")
	}
	if err := checkDialIP(net.ParseIP("93.184.216.34")); err != nil {
		t.Fatalf("public address refused: %v", err)
	}
}
