package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"farstar.sh/farstar/internal/token"
)

// Test fixtures. The "secret" values are made up.
const (
	hostAPI      = "api.example.test"      // has secrets
	hostOther    = "other.example.test"    // allowlisted, no secrets
	hostWild     = "a.svc.example.test"    // matched by *.svc.example.test
	hostDenied   = "denied.example.test"   // not in the grant
	hostUncov    = "uncovered.example.net" // allowed, but outside the CA
	sandboxID    = "sbx_test"
	tenantID     = "tnt_test"
	secretValue  = "FAKE-api-key-0123456789abcdef"
	ruledValue   = "FAKE-ruled-key-fedcba9876543210"
	secretName   = "API_KEY"
	ruledName    = "RULED_KEY"
	phSecret     = "fst_ph_aaaaaaaaaaaaaaaaaaaaaaaa"
	phRuled      = "fst_ph_bbbbbbbbbbbbbbbbbbbbbbbb"
	phUnknown    = "fst_ph_zzzzzzzzzzzzzzzzzzzzzzzz"
	ruledHeader  = "X-Api-Key"
	defaultToken = time.Hour
)

// captured is one request as the upstream saw it.
type captured struct {
	Method string
	Host   string
	Path   string
	Query  string
	Header http.Header
	Body   string
	Proto  int
}

// recAuditor records audit records.
type recAuditor struct {
	mu   sync.Mutex
	recs []Record
}

func (a *recAuditor) Audit(_ context.Context, r Record) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recs = append(a.recs, r)
}

func (a *recAuditor) all() []Record {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Record(nil), a.recs...)
}

// find waits for a record that matches.
func (a *recAuditor) find(t *testing.T, match func(Record) bool) Record {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		for _, r := range a.all() {
			if match(r) {
				return r
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no matching audit record in %+v", a.all())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type harness struct {
	t        *testing.T
	priv     ed25519.PrivateKey
	pub      ed25519.PublicKey
	resolver *MemoryResolver
	ca       *Authority
	proxy    *Proxy
	proxyURL *url.URL
	// proxyRoots trusts the proxy listener's own certificate (TLS mode).
	proxyRoots *x509.CertPool
	audit      *recAuditor
	logs       *syncBuffer

	upstream *httptest.Server
	handler  atomic.Pointer[http.HandlerFunc]

	mu     sync.Mutex
	seen   []captured
	dialed []string

	offset atomic.Int64 // clock offset in nanoseconds
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harnessOpts struct {
	// tlsListener serves the proxy with Proxy.Serve on a TLS listener
	// instead of mounting the handler in a plain httptest server.
	tlsListener bool
	// dial replaces the dialer that sends every upstream to the test server.
	dial DialFunc
	// resolver wraps the memory resolver.
	resolver func(*MemoryResolver) GrantResolver
	// maxTunnels sets Config.MaxTunnelsPerSandbox.
	maxTunnels int
	// meter sets Config.Meter.
	meter func(tenant string, n int64)
}

// testPKI is a stand-in for the public web PKI: a root plus one server
// certificate for the given names.
func testPKI(t *testing.T, names ...string) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "test upstream"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			leafTmpl.IPAddresses = append(leafTmpl.IPAddresses, ip)
		} else {
			leafTmpl.DNSNames = append(leafTmpl.DNSNames, n)
		}
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, root, &leafKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	return pool, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

// testGrant is the default grant of the harness sandbox.
func testGrant(t *testing.T) *Grant {
	t.Helper()
	g := &Grant{
		ID:           "grant_test",
		AllowedHosts: []string{hostOther, "*.svc.example.test"},
		Secrets: []Secret{
			{Name: secretName, Placeholder: phSecret, Value: secretValue, Hosts: []string{hostAPI}},
			{Name: ruledName, Placeholder: phRuled, Value: ruledValue, Hosts: []string{hostAPI},
				Header: &HeaderRule{Name: ruledHeader, Format: HeaderRaw}},
		},
	}
	certPEM, keyPEM, err := GenerateCA(g.Hosts(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := ParseAuthority(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	g.CA = ca
	return g
}

func newHarness(t *testing.T, opts harnessOpts) *harness {
	t.Helper()
	h := &harness{t: t, resolver: NewMemoryResolver(), audit: &recAuditor{}, logs: &syncBuffer{}}
	var err error
	h.pub, h.priv, err = ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	g := testGrant(t)
	h.ca = g.CA
	h.resolver.Set(sandboxID, g)

	upstreamRoots, upstreamCert := testPKI(t, hostAPI, hostOther, hostDenied, hostUncov, "*.svc.example.test")
	h.upstream = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.seen = append(h.seen, captured{
			Method: r.Method, Host: r.Host, Path: r.URL.Path, Query: r.URL.RawQuery,
			Header: r.Header.Clone(), Body: string(body), Proto: r.ProtoMajor,
		})
		h.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if fn := h.handler.Load(); fn != nil {
			(*fn)(w, r)
			return
		}
		echoHandler(w, r)
	}))
	h.upstream.TLS = &tls.Config{Certificates: []tls.Certificate{upstreamCert}}
	h.upstream.EnableHTTP2 = true
	h.upstream.StartTLS()
	t.Cleanup(h.upstream.Close)

	dial := opts.dial
	if dial == nil {
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			h.mu.Lock()
			h.dialed = append(h.dialed, addr)
			h.mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, h.upstream.Listener.Addr().String())
		}
	}
	var resolver GrantResolver = h.resolver
	if opts.resolver != nil {
		resolver = opts.resolver(h.resolver)
	}
	h.proxy = New(Config{
		PublicKeys:    []ed25519.PublicKey{h.pub},
		Resolver:      resolver,
		Auditor:       h.audit,
		Logger:        slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		UpstreamRoots: upstreamRoots,
		Dial:          dial,
		Now:           h.now,

		MaxTunnelsPerSandbox: opts.maxTunnels,
		Meter:                opts.meter,
	})
	t.Cleanup(func() { _ = h.proxy.Close() })

	if opts.tlsListener {
		roots, cert := testPKI(t, "127.0.0.1")
		h.proxyRoots = roots
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		tlsLn := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
		done := make(chan error, 1)
		go func() { done <- h.proxy.Serve(tlsLn) }()
		t.Cleanup(func() {
			_ = h.proxy.Close()
			if err := <-done; err != nil {
				t.Errorf("Serve: %v", err)
			}
		})
		h.proxyURL = &url.URL{Scheme: "https", Host: ln.Addr().String()}
	} else {
		srv := httptest.NewServer(h.proxy)
		t.Cleanup(srv.Close)
		h.proxyURL, err = url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// echoHandler reflects the request's credentials back in a header and in the
// body, the worst case for the scrubber.
func echoHandler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("X-Echo-Authorization", r.Header.Get("Authorization"))
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "authorization=%s\n%s=%s\nbody=%s\n", r.Header.Get("Authorization"),
		ruledHeader, r.Header.Get(ruledHeader), body)
}

func (h *harness) setHandler(fn http.HandlerFunc) { h.handler.Store(&fn) }

func (h *harness) now() time.Time { return time.Now().Add(time.Duration(h.offset.Load())) }

func (h *harness) advance(d time.Duration) { h.offset.Add(int64(d)) }

func (h *harness) requests() []captured {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]captured(nil), h.seen...)
}

func (h *harness) lastRequest() captured {
	h.t.Helper()
	reqs := h.requests()
	if len(reqs) == 0 {
		h.t.Fatal("the upstream saw no request")
	}
	return reqs[len(reqs)-1]
}

func (h *harness) dials() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.dialed...)
}

// sign mints a token for the harness sandbox.
func (h *harness) sign(key ed25519.PrivateKey, ttl time.Duration, scopes ...string) string {
	h.t.Helper()
	tok, err := token.Sign(key, token.Claims{
		Sandbox: sandboxID, Tenant: tenantID, Scopes: scopes, Expires: h.now().Add(ttl).Unix(),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

// egressToken mints a valid egress token.
func (h *harness) egressToken() string {
	return h.sign(h.priv, defaultToken, token.ScopeEgress)
}

// client is a sandbox workload: it reaches the proxy through a proxy URL
// with credentials (as HTTPS_PROXY would) and trusts only the grant CA for
// upstream hosts.
func (h *harness) client(tok string) *http.Client {
	h.t.Helper()
	u := *h.proxyURL
	u.User = url.UserPassword("farstar", tok)
	roots := h.ca.Pool()
	if h.proxyRoots != nil {
		roots = h.proxyRoots.Clone()
		roots.AddCert(h.ca.Certificate())
	}
	tr := &http.Transport{
		Proxy:           http.ProxyURL(&u),
		TLSClientConfig: &tls.Config{RootCAs: roots},
	}
	h.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

// get does a GET with headers and returns the response and its body.
func (h *harness) get(c *http.Client, rawURL string, header http.Header) (*http.Response, string) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	for k, vs := range header {
		req.Header[k] = vs
	}
	resp, err := c.Do(req)
	if err != nil {
		h.t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read body: %v", err)
	}
	return resp, string(body)
}

// tunnel is a raw CONNECT answer.
type tunnel struct {
	resp *http.Response
	body string
	conn net.Conn
	br   *bufio.Reader
}

// connect sends a raw CONNECT with the given Proxy-Authorization value
// (omitted when empty) over a plain connection to the proxy.
func (h *harness) connect(target, proxyAuth string) *tunnel {
	h.t.Helper()
	if h.proxyURL.Scheme != "http" {
		h.t.Fatal("connect needs the plain-HTTP harness")
	}
	conn, err := net.Dial("tcp", h.proxyURL.Host)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if proxyAuth != "" {
		req += "Proxy-Authorization: " + proxyAuth + "\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		h.t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		h.t.Fatalf("read CONNECT answer: %v", err)
	}
	tn := &tunnel{resp: resp, conn: conn, br: br}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		tn.body = string(b)
	}
	return tn
}

// startTLS does the client handshake inside an established tunnel.
func (h *harness) startTLS(tn *tunnel, serverName string) (*tls.Conn, error) {
	h.t.Helper()
	tc := tls.Client(&bufferedConn{Conn: tn.conn, r: tn.br}, &tls.Config{
		RootCAs: h.ca.Pool(), ServerName: serverName, NextProtos: []string{"http/1.1"},
	})
	if err := tc.Handshake(); err != nil {
		return nil, err
	}
	return tc, nil
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func bearer(tok string) string { return "Bearer " + tok }

func basic(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}
