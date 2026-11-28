package daytona

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

func TestRedirectToOtherOriginRefused(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization") + r.Header.Get("X-Daytona-Organization-ID")
	}))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	d, err := New(provider.Credentials{"api_key": "secret", "api_url": api.URL, "organization_id": "org"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Get(context.Background(), "abc"); err == nil {
		t.Fatal("Get followed a cross-origin redirect")
	}
	if leaked != "" {
		t.Fatalf("credentials reached the other origin: %q", leaked)
	}
}

func TestToolboxURLChecked(t *testing.T) {
	d, err := New(provider.Credentials{"api_key": "k"}) // https API
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"http://proxy.example.com/toolbox",
		"https://user:pw@proxy.example.com/toolbox",
		"https://proxy.example.com/toolbox?x=1",
		"https://proxy.example.com/toolbox#x",
		"ftp://proxy.example.com",
		"/relative",
	} {
		if err := d.checkToolboxURL(bad); err == nil {
			t.Errorf("checkToolboxURL(%q) accepted it", bad)
		}
		if got := d.rememberToolbox(&sandbox{ID: "s1", ToolboxProxyURL: bad}); got != "" {
			t.Errorf("rememberToolbox cached %q", got)
		}
	}
	if got := d.rememberToolbox(&sandbox{ID: "s1", ToolboxProxyURL: "https://proxy.app.daytona.io/toolbox/"}); got != "https://proxy.app.daytona.io/toolbox/s1" {
		t.Errorf("rememberToolbox = %q", got)
	}
}

func TestSessionCommandRefusesDashProgram(t *testing.T) {
	if _, err := sessionCommand([]string{"-c", "x"}, nil); err == nil {
		t.Fatal("a program name starting with '-' was accepted")
	}
}

func TestOlderThanComparesTimes(t *testing.T) {
	// Lexically "...T10:00:00Z" > "...T09:59:59.5+00:00" is wrong order for
	// mixed precision; the parsed times decide.
	a := &sandbox{ID: "b", CreatedAt: "2026-11-28T10:00:00.5Z"}
	b := &sandbox{ID: "a", CreatedAt: "2026-11-28T11:00:00+02:00"} // 09:00 UTC
	if !olderThan(b, a) || olderThan(a, b) {
		t.Fatal("olderThan did not compare as times")
	}
	c := &sandbox{ID: "c", CreatedAt: "garbage"}
	if !olderThan(a, c) {
		t.Fatal("a parsable time should win over an unparsable one")
	}
}

func TestBuildCreateLimits(t *testing.T) {
	d, _ := New(provider.Credentials{"api_key": "k"})
	req, err := d.buildCreate(provider.Spec{Image: "debian:12", AutoStopAfter: time.Duration(1<<63 - 1)})
	if err != nil {
		t.Fatal(err)
	}
	if req.AutoStopInterval == nil || *req.AutoStopInterval <= 0 {
		t.Fatalf("AutoStopInterval overflowed: %v", req.AutoStopInterval)
	}
	if _, err := d.buildCreate(provider.Spec{Image: "debian:12", CPU: 1e9}); err == nil {
		t.Fatal("absurd CPU accepted")
	}
}

func TestStartResumesPaused(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.sandboxes[sb.ID].State = statePaused
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.Start(ctx, sb.ID); err != nil {
		t.Fatalf("Start of a paused sandbox: %v", err)
	}
}

func TestWriteFileHardening(t *testing.T) {
	f := newFake(t)
	d := f.driver(nil)
	sb, err := d.Create(context.Background(), provider.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// nil data is an empty file, not a panic.
	if err := d.WriteFile(ctx, sb.ID, "/tmp/empty", nil, 0); err != nil {
		t.Fatalf("WriteFile(nil): %v", err)
	}
	if got, ok := f.files[sb.ID]["/tmp/empty"]; !ok || len(got.data) != 0 {
		t.Fatalf("empty file = %+v, %v", got, ok)
	}

	// Control characters never reach a multipart header.
	wantKind(t, d.WriteFile(ctx, sb.ID, "/tmp/a\r\nX-Evil: 1", strings.NewReader("x"), 0), provider.KindInvalid)

	// A private mode is staged in a 0700 directory and moved into place.
	if err := d.WriteFile(ctx, sb.ID, "/root/.secret", strings.NewReader("s3cret"), 0o600); err != nil {
		t.Fatalf("WriteFile private: %v", err)
	}
	got := f.files[sb.ID]["/root/.secret"]
	if string(got.data) != "s3cret" || got.mode != "0600" {
		t.Fatalf("private file = %+v", got)
	}
	for p := range f.files[sb.ID] {
		if strings.Contains(p, ".farstar-write-") {
			t.Fatalf("staging left behind: %s", p)
		}
	}
}
