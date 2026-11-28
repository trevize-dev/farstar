package control

import (
	"strings"
	"testing"
)

// A sign-in started on another name of the server than its public URL is
// moved to the public origin first, so the browser cookie and boat's
// redirect meet on the same host.
func TestSignInStartedOnAnotherHostName(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	if !strings.Contains(e.api.URL, "127.0.0.1") {
		t.Skipf("test server is not on 127.0.0.1: %s", e.api.URL)
	}
	other := strings.Replace(e.api.URL, "127.0.0.1", "localhost", 1)
	r := startSignIn(t, other, browser(t))
	if r.redirect == nil || r.redirect.Query().Get("code") == "" {
		t.Fatalf("sign-in did not return a code: status %d, redirect %v", r.status, r.redirect)
	}
	if got := r.redirect.Query().Get("state"); got != r.state {
		t.Fatalf("state = %q, want %q", got, r.state)
	}
}
