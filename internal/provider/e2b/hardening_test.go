package e2b

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

func TestNewRejectsBadDomain(t *testing.T) {
	for _, domain := range []string{"e2b.app?x", "e2b.app#x", `e2b.app\x`, "evil.com/x", "a..b", "e2b.app:443"} {
		if _, err := New(provider.Credentials{"api_key": "k", "domain": domain}); err == nil {
			t.Errorf("domain %q accepted", domain)
		}
	}
}

func TestEnvdRequestValidatesHost(t *testing.T) {
	d, err := New(provider.Credentials{"api_key": "k"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct{ id, domain string }{
		{"abc@evil.com", "e2b.app"},
		{"abc/x", "e2b.app"},
		{"abc", "evil.com/x"},
		{"abc", "evil.com#"},
	} {
		if _, err := d.envdRequest(ctx, http.MethodGet, tc.id, session{domain: tc.domain}, "/health", nil); err == nil {
			t.Errorf("envdRequest(%q, %q) accepted", tc.id, tc.domain)
		}
	}
	if _, err := d.envdRequest(ctx, http.MethodGet, "i8xk2abc", session{domain: "e2b.app"}, "/health", nil); err != nil {
		t.Errorf("valid request refused: %v", err)
	}
}

func TestCallRefusesCrossOriginRedirect(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("X-API-Key")
	}))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	d, err := New(provider.Credentials{"api_key": "secret-key", "api_url": api.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Get(context.Background(), "abc"); err == nil {
		t.Fatal("Get followed a redirect to another origin")
	}
	if leaked != "" {
		t.Fatalf("API key reached the other origin: %q", leaked)
	}
}

func TestCallKeepsLongerCallerDeadline(t *testing.T) {
	ctx, cancel := withDefaultTimeout(context.Background(), time.Second)
	defer cancel()
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > time.Second {
		t.Fatalf("no default deadline applied")
	}
	long, cancelLong := context.WithTimeout(context.Background(), time.Hour)
	defer cancelLong()
	ctx2, cancel2 := withDefaultTimeout(long, time.Second)
	defer cancel2()
	if dl, _ := ctx2.Deadline(); time.Until(dl) < 30*time.Minute {
		t.Fatalf("caller deadline was shortened to %s", time.Until(dl))
	}
}

func TestReadEnvelopeShortBody(t *testing.T) {
	var head [5]byte
	binary.BigEndian.PutUint32(head[1:], maxEnvelope) // claims 32 MiB
	r := io.MultiReader(bytes.NewReader(head[:]), strings.NewReader("tiny"))
	if _, _, err := readEnvelope(r); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want ErrUnexpectedEOF", err)
	}
}

func TestExecReportsEndError(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())
	f.run = func(req startRequest) fakeResult {
		return fakeResult{stderr: "partial", endError: "wait: no child processes"}
	}
	res, err := d.Exec(context.Background(), sb.id, []string{"thing"}, provider.ExecOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode == 0 {
		t.Errorf("exit code 0 despite an envd error")
	}
	if !strings.Contains(string(res.Stderr), "wait: no child processes") {
		t.Errorf("stderr %q lacks the envd error", res.Stderr)
	}
}

func TestWriteFilePrivateModeIsStaged(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())
	if err := d.WriteFile(context.Background(), sb.id, "/root/.secret", strings.NewReader("s3cret"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, ok := f.files[sb.id+":/root/.secret"]
	if !ok || got.data != "s3cret" || got.mode != "0600" {
		t.Fatalf("file = %+v, %v", got, ok)
	}
	if len(f.dirs) != 1 || !strings.HasPrefix(f.dirs[0], sb.id+":/root/.farstar-write-") {
		t.Fatalf("staging dirs = %v", f.dirs)
	}
	for _, e := range f.execs {
		if e.req.Process.Cmd == "chmod" {
			t.Fatalf("plain chmod ran on the final path")
		}
	}
	for k := range f.files {
		if strings.Contains(k, ".farstar-write-") {
			t.Fatalf("staged file left behind: %s", k)
		}
	}
}

func TestWriteFileRejectsControlCharacters(t *testing.T) {
	_, d := newFake(t)
	for _, p := range []string{"/tmp/a\r\nContent-Type: x", "/tmp/a\x00", "/tmp/dir/"} {
		err := d.WriteFile(context.Background(), "abc", p, strings.NewReader("x"), 0)
		if provider.KindOf(err) != provider.KindInvalid {
			t.Errorf("WriteFile(%q) = %v, want invalid", p, err)
		}
	}
}

// slowReader blocks until released, to check WriteFile does not return
// while its goroutine still reads the caller's data.
type slowReader struct {
	release chan struct{}
	reading chan struct{}
	done    bool
}

func (r *slowReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	close(r.reading)
	<-r.release
	r.done = true
	return 0, io.EOF
}

func TestWriteFileWaitsForReader(t *testing.T) {
	f, d := newFake(t)
	sb := f.add(stateRunning, nil, time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	r := &slowReader{release: make(chan struct{}), reading: make(chan struct{})}
	errc := make(chan error, 1)
	go func() { errc <- d.WriteFile(ctx, sb.id, "/tmp/x", r, 0) }()
	<-r.reading
	cancel()
	select {
	case <-errc:
		t.Fatal("WriteFile returned while its goroutine was still reading data")
	case <-time.After(100 * time.Millisecond):
	}
	close(r.release)
	if err := <-errc; err == nil {
		t.Fatal("WriteFile succeeded after cancel")
	}
}
