package egress

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"farstar.sh/farstar/internal/token"
)

func TestParseConnectTargetIsStrict(t *testing.T) {
	for _, a := range []string{
		"*.svc.example.test:443",
		"..example.test:443",
		"a;b.svc.example.test:443",
		"[api.example.test]:443",
		"api.example.test..:443",
		"api.example.test:0443",
		"[fe80::1%eth0]:443",
		"::1:443",
		"-a.example.test:443",
		strings.Repeat("a.", 127) + "test:443",
	} {
		if h, p, ok := parseConnectTarget(a); ok {
			t.Errorf("parseConnectTarget(%q) = %q, %q, accepted", a, h, p)
		}
	}
	for a, want := range map[string]string{
		"API.example.test.:443": "api.example.test",
		"127.0.0.1:443":         "127.0.0.1",
		"[::1]:443":             "::1",
	} {
		if h, _, ok := parseConnectTarget(a); !ok || h != want {
			t.Errorf("parseConnectTarget(%q) = %q, %v; want %q", a, h, ok, want)
		}
	}
	for hdr, want := range map[string]bool{
		"api.example.test":       true,
		"api.example.test:443":   true,
		"API.example.test.":      true,
		"[api.example.test]:443": false,
		"api.example.test..":     false,
		"api.example.test:8443":  false,
	} {
		if got := sameAuthority(hdr, "api.example.test", "443"); got != want {
			t.Errorf("sameAuthority(%q) = %v, want %v", hdr, got, want)
		}
	}
}

func TestWildcardConnectIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tn := h.connect("*.svc.example.test:443", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusBadRequest {
		t.Errorf("CONNECT to a wildcard: status = %d, want 400", tn.resp.StatusCode)
	}
	if _, err := h.ca.Leaf("*.svc.example.test"); !errors.Is(err, ErrNotPermitted) {
		t.Errorf("wildcard leaf: %v", err)
	}
}

func TestLeafValidityFollowsTheCA(t *testing.T) {
	certPEM, keyPEM, err := GenerateCA([]string{"*.svc.example.com"}, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := ParseAuthority(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	caCert := ca.Certificate()
	now := caCert.NotBefore.Add(time.Minute)
	ca.now = func() time.Time { return now }

	l1, err := ca.Leaf("a.svc.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if l1.Leaf.NotBefore.Before(caCert.NotBefore) || !l1.Leaf.NotAfter.Equal(caCert.NotAfter) {
		t.Errorf("leaf validity %v - %v outside the CA's %v - %v", l1.Leaf.NotBefore, l1.Leaf.NotAfter, caCert.NotBefore, caCert.NotAfter)
	}
	// Less than a day of CA validity left: the leaf is reused, not re-signed
	// on every CONNECT.
	now = now.Add(time.Hour)
	if l2, err := ca.Leaf("a.svc.example.com"); err != nil || l2 != l1 {
		t.Errorf("second leaf = %p, %v; want the cached %p", l2, err, l1)
	}
	// After the CA ends no leaf is signed.
	now = caCert.NotAfter.Add(time.Second)
	if _, err := ca.Leaf("a.svc.example.com"); !errors.Is(err, ErrCAExpired) {
		t.Errorf("leaf after CA expiry: %v", err)
	}

	// A name too long for the common name gets only a SAN.
	now = caCert.NotBefore.Add(time.Minute)
	long := strings.Repeat("a", 60) + ".b.svc.example.com"
	l3, err := ca.Leaf(long)
	if err != nil {
		t.Fatal(err)
	}
	if l3.Leaf.Subject.CommonName != "" || len(l3.Leaf.DNSNames) != 1 || l3.Leaf.DNSNames[0] != long {
		t.Errorf("long name: CN %q, SANs %v", l3.Leaf.Subject.CommonName, l3.Leaf.DNSNames)
	}
}

func TestBlockedAddrZonesAndSpecialRanges(t *testing.T) {
	for _, s := range []string{"2606:4700:4700::1111%eth0", "fe80::1%eth0", "fec0::1", "::ffff:0:a00:1", "3fff::1", "5f00::1", "192.88.99.1"} {
		if !blockedAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s is not blocked", s)
		}
	}
	if err := guardControl("tcp6", "[2606:4700:4700::1111%eth0]:443", nil); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("control hook with a zone: %v", err)
	}
}

func TestGuardedDialerTimeoutCoversTheLookup(t *testing.T) {
	d := &guardedDialer{timeout: 100 * time.Millisecond, lookup: func(ctx context.Context, _ string) ([]netip.Addr, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	start := time.Now()
	if _, err := d.DialContext(context.Background(), "tcp", "slow.example.com:443"); err == nil {
		t.Fatal("dial succeeded")
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("dial took %v, want about the timeout", el)
	}
}

// blockingResolver answers once release is closed, counting calls.
type blockingResolver struct {
	calls   atomic.Int32
	release chan struct{}
	grant   *Grant
}

func (b *blockingResolver) Resolve(ctx context.Context, _ Sandbox) (*Grant, error) {
	b.calls.Add(1)
	select {
	case <-b.release:
		return b.grant, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestCachedResolverSharesLookups(t *testing.T) {
	inner := &blockingResolver{release: make(chan struct{}), grant: testGrant(t)}
	c := NewCachedResolver(inner, time.Minute)
	sb := Sandbox{ID: "a"}
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if g, err := c.Resolve(context.Background(), sb); err != nil || g != inner.grant {
				t.Errorf("Resolve = %v, %v", g, err)
			}
		}()
	}
	for inner.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(inner.release)
	wg.Wait()
	if n := inner.calls.Load(); n != 1 {
		t.Errorf("10 concurrent misses made %d lookups, want 1", n)
	}
}

func TestCachedResolverForgetBeatsALookupInFlight(t *testing.T) {
	inner := &blockingResolver{release: make(chan struct{}), grant: testGrant(t)}
	c := NewCachedResolver(inner, time.Minute)
	sb := Sandbox{ID: "a"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = c.Resolve(context.Background(), sb)
	}()
	for inner.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	c.Forget(sb) // the grant is revoked while the lookup runs
	close(inner.release)
	<-done
	_, _ = c.Resolve(context.Background(), sb)
	if n := inner.calls.Load(); n != 2 {
		t.Errorf("lookups = %d, want 2: the stale answer was cached", n)
	}
}

func TestCachedResolverWithoutTTL(t *testing.T) {
	mem := NewMemoryResolver()
	mem.Set("a", testGrant(t))
	inner := &countingResolver{inner: mem}
	c := NewCachedResolver(inner, 0)
	for range 3 {
		_, _ = c.Resolve(context.Background(), Sandbox{ID: "a"})
	}
	if inner.calls != 3 || len(c.entries) != 0 {
		t.Errorf("calls = %d, entries = %d; want 3 and 0", inner.calls, len(c.entries))
	}
}

func TestPartialSuffixMatchesNaive(t *testing.T) {
	naive := func(data []byte, repl []replacement) int {
		longest := 0
		for _, r := range repl {
			for l := min(len(r.from)-1, len(data)); l > 0; l-- {
				if bytes.HasPrefix(r.from, data[len(data)-l:]) {
					longest = max(longest, l)
					break
				}
			}
		}
		return longest
	}
	rng := rand.New(rand.NewPCG(1, 2))
	word := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = "ab"[rng.IntN(2)]
		}
		return string(b)
	}
	for range 2000 {
		secrets := []Secret{{Value: word(8 + rng.IntN(8)), Placeholder: "P1"}, {Value: word(8 + rng.IntN(8)), Placeholder: "P2"}}
		s := newScrubber(nil, secrets)
		data := []byte(word(rng.IntN(40)))
		if got, want := s.partialSuffix(data), naive(data, s.repl); got != want {
			t.Fatalf("partialSuffix(%q) with %q, %q = %d, want %d", data, secrets[0].Value, secrets[1].Value, got, want)
		}
	}
	// A pathological value stays fast: linear, not quadratic.
	v := strings.Repeat("a", 64<<10) + "b"
	s := newScrubber(nil, []Secret{{Value: v, Placeholder: "P"}})
	data := bytes.Repeat([]byte("a"), 256<<10)
	start := time.Now()
	if got := s.partialSuffix(data); got != 64<<10 {
		t.Errorf("partialSuffix = %d", got)
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("partialSuffix took %v", el)
	}
}

// eofReader reports whether its source was read to the end.
type eofReader struct {
	r   io.Reader
	eof bool
}

func (e *eofReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF {
		e.eof = true
	}
	return n, err
}

func TestDeflateBodyIsReadToItsEnd(t *testing.T) {
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, _ = zw.Write([]byte("hello " + secretValue))
	_ = zw.Close()
	compressed := buf.Bytes()

	src := &eofReader{r: bytes.NewReader(append(append([]byte(nil), compressed...), "junk after the stream"...))}
	body, decoded, unsupported := scrubBody(io.NopCloser(src), []string{"deflate"}, []Secret{{Name: "s", Value: secretValue, Placeholder: phSecret}})
	if !decoded || unsupported != "" {
		t.Fatalf("decoded %v, unsupported %q", decoded, unsupported)
	}
	out, err := io.ReadAll(body)
	if err != nil || string(out) != "hello "+phSecret {
		t.Errorf("body = %q, %v", out, err)
	}
	if !src.eof {
		t.Error("the raw body was not read to its end")
	}
	_ = body.Close()

	// Too much after the stream fails the body.
	src = &eofReader{r: io.MultiReader(bytes.NewReader(compressed), bytes.NewReader(make([]byte, maxTrailingBytes+10)))}
	body, _, _ = scrubBody(io.NopCloser(src), []string{"deflate"}, nil)
	if _, err := io.ReadAll(body); !errors.Is(err, errTrailingData) {
		t.Errorf("long trailing data: %v", err)
	}
}

func TestTunnelsPerSandboxAreCapped(t *testing.T) {
	h := newHarness(t, harnessOpts{maxTunnels: 2})
	tok := bearer(h.egressToken())
	first := h.connect(hostAPI+":443", tok)
	second := h.connect(hostAPI+":443", tok)
	if first.resp.StatusCode != 200 || second.resp.StatusCode != 200 {
		t.Fatalf("first two tunnels: %d %d", first.resp.StatusCode, second.resp.StatusCode)
	}
	third := h.connect(hostAPI+":443", tok)
	if third.resp.StatusCode != http.StatusTooManyRequests || third.resp.Header.Get(ErrorHeader) != CodeTooManyTunnels {
		t.Errorf("third tunnel: %d %q", third.resp.StatusCode, third.resp.Header.Get(ErrorHeader))
	}
	_ = first.conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		tn := h.connect(hostAPI+":443", tok)
		if tn.resp.StatusCode == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a closed tunnel was never released")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHTTP2TunnelClosesAfterExpiry(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.sign(h.priv, time.Minute, token.ScopeEgress))
	c.Transport.(*http.Transport).ForceAttemptHTTP2 = true
	resp, _ := h.get(c, "https://"+hostAPI+"/", nil)
	if resp.StatusCode != 200 || resp.ProtoMajor != 2 {
		t.Fatalf("first request: %d %s", resp.StatusCode, resp.Proto)
	}
	h.advance(2 * time.Minute)
	resp, _ = h.get(c, "https://"+hostAPI+"/", nil)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeTokenExpired {
		t.Fatalf("after expiry: %d %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
	}
	deadline := time.Now().Add(3 * time.Second)
	for h.proxy.OpenTunnels() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d HTTP/2 tunnel(s) still open after the token expired", h.proxy.OpenTunnels())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHopByHopHeadersAreNotSwapped(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tn := h.connect(hostAPI+":443", bearer(h.egressToken()))
	tc, err := h.startTLS(tn, hostAPI)
	if err != nil {
		t.Fatal(err)
	}
	req := "GET /x HTTP/1.1\r\nHost: " + hostAPI + "\r\nProxy-Authorization: Bearer " + phSecret +
		"\r\nConnection: X-Sec\r\nX-Sec: " + phSecret + "\r\n\r\n"
	if _, err := io.WriteString(tc, req); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	got := h.lastRequest().Header
	if got.Get("Proxy-Authorization") != "" || got.Get("X-Sec") != "" {
		t.Errorf("hop-by-hop headers reached the upstream: %v", got)
	}
	rec := h.audit.find(t, func(r Record) bool { return r.Kind == KindRequest && r.Path == "/x" })
	if len(rec.Swapped) != 0 {
		t.Errorf("audit says %v were swapped into headers that were never sent", rec.Swapped)
	}
}
