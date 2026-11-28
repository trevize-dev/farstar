package vault

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"farstar.sh/farstar/internal/secretstore"
)

const bodySecret = "VAULT-BODY-DETAIL-must-not-leak"

// fakeVault answers the few endpoints the driver uses.
type fakeVault struct {
	mu       sync.Mutex
	tokens   map[string]bool
	versions []map[string]any
	logins   atomic.Int32
	renews   atomic.Int32
	ttl      int64
	ns       string
	sawNS    atomic.Bool
}

func (f *fakeVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Vault-Namespace") == f.ns && f.ns != "" {
		f.sawNS.Store(true)
	}
	deny := func(code int) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"errors":["` + bodySecret + `"]}`))
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/approle/login":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["role_id"] != "role" || body["secret_id"] != "sid" {
			deny(400)
			return
		}
		n := f.logins.Add(1)
		tok := "approle-token-" + string(rune('a'+n))
		f.mu.Lock()
		f.tokens[tok] = true
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": tok, "lease_duration": f.ttl, "renewable": true}})
		return
	}
	f.mu.Lock()
	ok := f.tokens[r.Header.Get("X-Vault-Token")]
	f.mu.Unlock()
	if !ok {
		deny(403)
		return
	}
	switch {
	case r.URL.Path == "/v1/auth/token/renew-self":
		f.renews.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": r.Header.Get("X-Vault-Token"), "lease_duration": f.ttl, "renewable": true}})
	case r.URL.Path == "/v1/auth/token/lookup-self":
		_, _ = w.Write([]byte(`{"data":{}}`))
	case r.URL.Path == "/v1/secret/data/app/github":
		f.mu.Lock()
		defer f.mu.Unlock()
		v := len(f.versions)
		if q := r.URL.Query().Get("version"); q != "" {
			v = int(q[0] - '0')
		}
		if v < 1 || v > len(f.versions) {
			deny(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": f.versions[v-1], "metadata": map[string]any{"version": v}}})
	case r.URL.Path == "/v1/secret/data/forbidden":
		deny(403)
	case r.URL.Path == "/v1/secret/data/moved":
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	default:
		deny(404)
	}
}

func newFake(t *testing.T) (*fakeVault, *httptest.Server) {
	f := &fakeVault{tokens: map[string]bool{"root-token": true}, ttl: 3600,
		versions: []map[string]any{{"token": "value-v1-0123456789", "n": 5}, {"token": "value-v2-0123456789"}}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

var private = secretstore.Options{AllowPrivate: true}

func TestReadWithToken(t *testing.T) {
	_, srv := newFake(t)
	s, err := New(Config{Address: srv.URL, AuthMethod: AuthToken}, Credentials{Token: "root-token"}, private)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	v, err := s.Read(ctx, secretstore.Ref{Path: "app/github", Key: "token"})
	if err != nil || v.Data != "value-v2-0123456789" || v.Version != "2" {
		t.Fatalf("latest: %+v %v", v, err)
	}
	v, err = s.Read(ctx, secretstore.Ref{Path: "app/github", Key: "token", Version: 1})
	if err != nil || v.Data != "value-v1-0123456789" || v.Version != "1" {
		t.Fatalf("pinned: %+v %v", v, err)
	}
	for name, tc := range map[string]struct {
		ref  secretstore.Ref
		code string
	}{
		"missing key":     {secretstore.Ref{Path: "app/github", Key: "nope"}, secretstore.CodeNotFound},
		"not a string":    {secretstore.Ref{Path: "app/github", Key: "n", Version: 1}, secretstore.CodeInvalid},
		"missing version": {secretstore.Ref{Path: "app/github", Key: "token", Version: 9}, secretstore.CodeNotFound},
		"missing path":    {secretstore.Ref{Path: "app/other", Key: "token"}, secretstore.CodeNotFound},
		"denied":          {secretstore.Ref{Path: "forbidden", Key: "token"}, secretstore.CodeDenied},
		"redirect":        {secretstore.Ref{Path: "moved", Key: "token"}, secretstore.CodeUnreachable},
		"traversal":       {secretstore.Ref{Path: "../sys/raw", Key: "token"}, secretstore.CodeConfig},
	} {
		_, err := s.Read(ctx, tc.ref)
		if secretstore.CodeOf(err) != tc.code {
			t.Errorf("%s: %v (code %s), want %s", name, err, secretstore.CodeOf(err), tc.code)
		}
		if err != nil && (strings.Contains(err.Error(), bodySecret) || strings.Contains(err.Error(), "root-token")) {
			t.Errorf("%s: the error reflects the store's answer: %v", name, err)
		}
	}
	if err := s.Test(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Test(ctx, &secretstore.Ref{Path: "app/github", Key: "token"}); err != nil {
		t.Fatal(err)
	}
	bad, _ := New(Config{Address: srv.URL, AuthMethod: AuthToken}, Credentials{Token: "wrong"}, private)
	if err := bad.Test(ctx, nil); secretstore.CodeOf(err) != secretstore.CodeAuth || strings.Contains(err.Error(), bodySecret) {
		t.Fatalf("bad token: %v", err)
	}
}

func TestAppRoleLoginRenewAndRelogin(t *testing.T) {
	f, srv := newFake(t)
	f.ttl = 60
	s, err := New(Config{Address: srv.URL, AuthMethod: AuthAppRole}, Credentials{RoleID: "role", SecretID: "sid"}, private)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	ref := secretstore.Ref{Path: "app/github", Key: "token"}
	if _, err := s.Read(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(ctx, ref); err != nil || f.logins.Load() != 1 {
		t.Fatalf("token not reused: %d logins, %v", f.logins.Load(), err)
	}
	// Close to expiry: renewed, not a new login.
	now = now.Add(50 * time.Second)
	if _, err := s.Read(ctx, ref); err != nil || f.renews.Load() != 1 || f.logins.Load() != 1 {
		t.Fatalf("renew: %d renews, %d logins, %v", f.renews.Load(), f.logins.Load(), err)
	}
	// Past expiry: a new login.
	now = now.Add(2 * time.Minute)
	if _, err := s.Read(ctx, ref); err != nil || f.logins.Load() != 2 {
		t.Fatalf("expired: %d logins, %v", f.logins.Load(), err)
	}
	// Vault revoked the token early: one refused read, then a new login.
	f.mu.Lock()
	clear(f.tokens)
	f.mu.Unlock()
	if _, err := s.Read(ctx, ref); err != nil || f.logins.Load() != 3 {
		t.Fatalf("revoked: %d logins, %v", f.logins.Load(), err)
	}
	bad, _ := New(Config{Address: srv.URL, AuthMethod: AuthAppRole}, Credentials{RoleID: "role", SecretID: "nope"}, private)
	if _, err := bad.Read(ctx, ref); secretstore.CodeOf(err) != secretstore.CodeAuth || strings.Contains(err.Error(), bodySecret) {
		t.Fatalf("bad secret_id: %v", err)
	}
}

func TestNamespaceAndTLS(t *testing.T) {
	f := &fakeVault{tokens: map[string]bool{"root-token": true}, ns: "team-a", versions: []map[string]any{{"token": "tls-value-0123456"}}}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	ctx := context.Background()
	ref := secretstore.Ref{Path: "app/github", Key: "token"}

	untrusted, _ := New(Config{Address: srv.URL, AuthMethod: AuthToken}, Credentials{Token: "root-token"}, private)
	if _, err := untrusted.Read(ctx, ref); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("untrusted certificate: %v", err)
	}
	s, err := New(Config{Address: srv.URL, AuthMethod: AuthToken, Namespace: "team-a", CACert: caPEM}, Credentials{Token: "root-token"}, private)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.Read(ctx, ref); err != nil || v.Data != "tls-value-0123456" || !f.sawNS.Load() {
		t.Fatalf("tls read: %+v %v (namespace sent: %v)", v, err, f.sawNS.Load())
	}
}

func TestPrivateAddressesBlockedByDefault(t *testing.T) {
	_, srv := newFake(t)
	shared := secretstore.Options{}
	// http to loopback is refused when saving the store...
	if _, err := New(Config{Address: srv.URL, AuthMethod: AuthToken}, Credentials{Token: "root-token"}, shared); err == nil {
		t.Fatal("http to a loopback address was accepted")
	}
	for _, addr := range []string{"https://127.0.0.1:8200", "https://10.1.2.3", "https://[::1]:8200", "https://169.254.169.254"} {
		if _, err := New(Config{Address: addr, AuthMethod: AuthToken}, Credentials{Token: "t"}, shared); err == nil {
			t.Errorf("%s accepted", addr)
		}
	}
	// ...and a name that resolves to loopback is refused when dialing.
	s, err := New(Config{Address: "https://localhost:1", AuthMethod: AuthToken}, Credentials{Token: "t"}, shared)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Read(context.Background(), secretstore.Ref{Path: "a", Key: "b"})
	if err == nil || !strings.Contains(err.Error(), "private or internal network") {
		t.Fatalf("loopback name: %v", err)
	}
	// Link-local stays blocked even when private networks are allowed.
	if _, err := New(Config{Address: "http://169.254.169.254", AuthMethod: AuthToken}, Credentials{Token: "t"}, private); err == nil {
		t.Fatal("metadata address accepted with AllowPrivate")
	}
	for name, cfg := range map[string]Config{
		"credentials in url": {Address: "https://u:p@vault.example.com", AuthMethod: AuthToken},
		"query":              {Address: "https://vault.example.com?x=1", AuthMethod: AuthToken},
		"bad mount":          {Address: "https://vault.example.com", AuthMethod: AuthToken, Mount: "../sys"},
		"no auth method":     {Address: "https://vault.example.com"},
	} {
		if _, err := New(cfg, Credentials{Token: "t"}, shared); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := New(Config{Address: "https://vault.example.com", AuthMethod: AuthAppRole}, Credentials{Token: "t"}, shared); err == nil {
		t.Error("approle without role_id accepted")
	}
}
