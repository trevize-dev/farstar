package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeSignIn is a control plane with only the sign-in endpoints.
type fakeSignIn struct {
	mu        sync.Mutex
	challenge string
	redirect  string
	deny      string
}

func (f *fakeSignIn) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/boat/start", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		f.challenge, f.redirect = q.Get("code_challenge"), q.Get("redirect_uri")
		deny := f.deny
		f.mu.Unlock()
		back, _ := url.Parse(q.Get("redirect_uri"))
		out := url.Values{"state": {q.Get("state")}}
		if deny != "" {
			out.Set("error", "insufficient_scope")
			out.Set("error_description", deny)
		} else {
			out.Set("code", "fsc_testcode")
		}
		back.RawQuery = out.Encode()
		http.Redirect(w, r, back.String(), http.StatusSeeOther)
	})
	mux.HandleFunc("POST /auth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if r.PostForm.Get("code") != "fsc_testcode" || r.PostForm.Get("redirect_uri") != f.redirect ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": "bad code"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"api_key": "fsk_fromsignin", "tenant_id": "tnt1", "display_name": "Octo Cat"})
	})
	return mux
}

func runBoatLogin(t *testing.T, apiURL string, args ...string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := Run(context.Background(), append([]string{"login", "--boat", "--api-url", apiURL, "--no-verify"}, args...), strings.NewReader(""), &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func TestLoginBoat(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envAPIURL, "")
	t.Setenv(envAPIKey, "")
	f := &fakeSignIn{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)

	// The "browser" follows the redirects down to the CLI's listener.
	var opened []string
	openBrowser = func(link string) error {
		opened = append(opened, link)
		go func() {
			res, err := http.Get(link)
			if err == nil {
				res.Body.Close()
			}
		}()
		return nil
	}
	t.Cleanup(func() { openBrowser = defaultOpenBrowser })

	code, stdout, stderr := runBoatLogin(t, srv.URL, "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, stdout, stderr)
	}
	var res boatLoginResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil || !res.OK || res.DisplayName != "Octo Cat" || res.TenantID != "tnt1" {
		t.Fatalf("result %q %v", stdout, err)
	}
	if strings.Contains(stdout+stderr, "fsk_fromsignin") {
		t.Fatal("the API key was printed")
	}
	u, _ := url.Parse(opened[0])
	if u.Path != "/auth/boat/start" || u.Query().Get("code_challenge_method") != "S256" || !strings.HasPrefix(u.Query().Get("redirect_uri"), "http://127.0.0.1:") {
		t.Fatalf("opened %s", opened[0])
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "farstar", "config.json"))
	if err != nil || !strings.Contains(string(raw), "fsk_fromsignin") {
		t.Fatalf("config %s %v", raw, err)
	}

	// A refused sign-in shows boat's reason and saves nothing.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	f.mu.Lock()
	f.deny = "missing: exec"
	f.mu.Unlock()
	code, _, stderr = runBoatLogin(t, srv.URL)
	if code == 0 || !strings.Contains(stderr, "missing: exec") || !strings.Contains(stderr, "nothing was saved") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "farstar", "config.json")); err == nil {
		t.Fatal("config written after a failed sign-in")
	}

	// --boat and --ssh do not mix.
	code, _, _ = runBoatLogin(t, srv.URL, "--ssh", "me@host")
	if code != 2 {
		t.Fatalf("--ssh: exit %d", code)
	}
}
