package control

import (
	"bytes"
	"context"
	"net/url"
	"testing"
	"time"

	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/provider"
	"farstar.sh/farstar/internal/relay"
)

// These tests need no database.

func TestIdentifiers(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		id := newID("sbx")
		if !relay.ValidSandboxID(id) || seen[id] {
			t.Fatalf("bad or repeated sandbox ID %q", id)
		}
		seen[id] = true
	}
	if ph := newPlaceholder(); !egress.ValidPlaceholder(ph) {
		t.Errorf("placeholder %q is not in the format the egress proxy scans for", ph)
	}
	key := newAPIKey()
	if len(key) != len(apiKeyPrefix)+52 || bytes.Contains(hashAPIKey(key), []byte(key)) {
		t.Errorf("API key %q", key)
	}
}

func TestSealer(t *testing.T) {
	if _, err := newSealer(make([]byte, 16)); err == nil {
		t.Error("a 16-byte key was accepted")
	}
	box, err := newSealer(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := box.seal([]byte("value"), "row-1")
	b, _ := box.seal([]byte("value"), "row-1")
	if bytes.Equal(a, b) {
		t.Error("sealing twice gave the same ciphertext")
	}
	if got, err := box.open(a, "row-1"); err != nil || string(got) != "value" {
		t.Errorf("open = %q, %v", got, err)
	}
	if _, err := box.open(a, "row-2"); err == nil {
		t.Error("opened under another binding")
	}
	a[len(a)-1] ^= 1
	if _, err := box.open(a, "row-1"); err == nil {
		t.Error("opened a tampered ciphertext")
	}
}

func TestEgressProxyURL(t *testing.T) {
	u, _ := url.Parse("https://egress.example.com:8443/ignored")
	s := &Server{egressURL: u}
	got, err := url.Parse(s.egressProxyURL("fst1.abc.def"))
	if err != nil {
		t.Fatal(err)
	}
	pass, _ := got.User.Password()
	if got.Scheme != "https" || got.Host != "egress.example.com:8443" || got.Path != "" || got.User.Username() != "farstar" || pass != "fst1.abc.def" {
		t.Errorf("proxy URL = %s", got)
	}
}

func TestGuardedDeadline(t *testing.T) {
	s := &Server{tune: defaultTuning()}
	c := &connHandle{s: s, row: connectionRow{Name: "c", Provider: "p"}, slots: make(chan struct{}, 1)}
	release := make(chan struct{})
	late := make(chan string, 1)

	// A call that ignores its context still returns at the deadline.
	start := time.Now()
	_, err := guarded(context.Background(), c, "create", 50*time.Millisecond, func(context.Context) (string, error) {
		<-release
		return "late-result", nil
	}, func(v string) { late <- v })
	if provider.KindOf(err) != provider.KindUnavailable || time.Since(start) > 2*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
	// Its slot stays taken, so the next call fails fast instead of piling up.
	if _, err := guarded(context.Background(), c, "get", time.Minute, func(context.Context) (string, error) { return "", nil }, nil); provider.KindOf(err) != provider.KindUnavailable {
		t.Fatalf("second call: %v", err)
	}
	// When the driver finally answers, the result goes to the late handler
	// and the slot is free again.
	close(release)
	select {
	case v := <-late:
		if v != "late-result" {
			t.Errorf("late = %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the late result was dropped")
	}
	if v, err := guarded(context.Background(), c, "get", time.Minute, func(context.Context) (string, error) { return "ok", nil }, nil); err != nil || v != "ok" {
		t.Fatalf("after release: %q %v", v, err)
	}
	// A panicking driver is an error, not a crash.
	if _, err := guarded(context.Background(), c, "get", time.Minute, func(context.Context) (string, error) { panic("boom") }, nil); err == nil {
		t.Error("a driver panic was swallowed")
	}
}

func TestAgentArch(t *testing.T) {
	for in, want := range map[string]string{"x86_64\n": "amd64", "aarch64": "arm64", "arm64": "arm64", "amd64": "amd64"} {
		if got, err := agentArch(in); err != nil || got != want {
			t.Errorf("agentArch(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := agentArch("riscv64"); err == nil {
		t.Error("an unsupported architecture was accepted")
	}
}
