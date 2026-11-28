package egress

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestHostMatches(t *testing.T) {
	cases := []struct {
		pattern, host string
		want          bool
	}{
		{"api.example.com", "api.example.com", true},
		{"api.example.com", "API.Example.com.", true},
		{"api.example.com", "v2.api.example.com", false},
		{"api.example.com", "example.com", false},
		{"*.example.com", "api.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "badexample.com", false},
		{"*.example.com", "example.com.evil.test", false},
		{"", "example.com", false},
		{"example.com", "", false},
	}
	for _, tc := range cases {
		if got := HostMatches(tc.pattern, tc.host); got != tc.want {
			t.Errorf("HostMatches(%q, %q) = %v, want %v", tc.pattern, tc.host, got, tc.want)
		}
	}
}

func TestValidateHostPattern(t *testing.T) {
	for _, ok := range []string{"example.com", "*.example.com", "a-b.example.com", "localhost"} {
		if err := ValidateHostPattern(ok); err != nil {
			t.Errorf("ValidateHostPattern(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "*", "*.", "https://example.com", "example.com:443", "example.com/x",
		"a.*.example.com", "10.0.0.1", "::1", "-a.example.com", "a..example.com", "user@example.com"} {
		if err := ValidateHostPattern(bad); err == nil {
			t.Errorf("ValidateHostPattern(%q) accepted it", bad)
		}
	}
}

func TestPlaceholders(t *testing.T) {
	a, b := NewPlaceholder(), NewPlaceholder()
	if !ValidPlaceholder(a) || !ValidPlaceholder(b) || a == b {
		t.Errorf("placeholders %q, %q", a, b)
	}
	for _, bad := range []string{"", "fst_ph_short", "fst_ph_AAAAAAAAAAAAAAAAAAAAAAAA", a + "a", "x" + a} {
		if ValidPlaceholder(bad) {
			t.Errorf("ValidPlaceholder(%q) = true", bad)
		}
	}
}

func TestGrantValidate(t *testing.T) {
	if err := testGrant(t).Validate(); err != nil {
		t.Fatalf("valid grant: %v", err)
	}
	cases := map[string]func(*Grant){
		"no id":                 func(g *Grant) { g.ID = "" },
		"no CA":                 func(g *Grant) { g.CA = nil },
		"bad allowed host":      func(g *Grant) { g.AllowedHosts = []string{"https://x"} },
		"no secret name":        func(g *Grant) { g.Secrets[0].Name = "" },
		"bad placeholder":       func(g *Grant) { g.Secrets[0].Placeholder = "PLACEHOLDER" },
		"duplicate placeholder": func(g *Grant) { g.Secrets[1].Placeholder = g.Secrets[0].Placeholder },
		"empty value":           func(g *Grant) { g.Secrets[0].Value = "" },
		"newline in value":      func(g *Grant) { g.Secrets[0].Value = "a\nb" },
		"bad secret host":       func(g *Grant) { g.Secrets[0].Hosts = []string{"1.2.3.4"} },
		"rule on Host":          func(g *Grant) { g.Secrets[1].Header = &HeaderRule{Name: "Host", Format: HeaderRaw} },
		"bearer outside Authorization": func(g *Grant) {
			g.Secrets[1].Header = &HeaderRule{Name: "X-Api-Key", Format: HeaderBearer}
		},
		"unknown format": func(g *Grant) { g.Secrets[1].Header = &HeaderRule{Name: "X-Api-Key", Format: "token"} },
	}
	for name, mutate := range cases {
		g := testGrant(t)
		mutate(g)
		err := g.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), secretValue) || strings.Contains(err.Error(), ruledValue) {
			t.Errorf("%s: the error holds a secret value", name)
		}
	}
}

func TestGrantHosts(t *testing.T) {
	g := testGrant(t)
	got := strings.Join(g.Hosts(), ",")
	if got != hostOther+",*.svc.example.test,"+hostAPI {
		t.Errorf("Hosts() = %s", got)
	}
	if !g.AllowsHost(hostAPI) || !g.AllowsHost(hostWild) || g.AllowsHost(hostDenied) {
		t.Error("AllowsHost is wrong")
	}
}

func TestHeaderRules(t *testing.T) {
	g := &Grant{Secrets: []Secret{
		{Name: "B", Placeholder: phSecret, Value: "real-bearer-value", Hosts: []string{hostAPI},
			Header: &HeaderRule{Name: "Authorization", Format: HeaderBearer}},
		{Name: "U", Placeholder: phRuled, Value: "real-basic-value", Hosts: []string{hostOther},
			Header: &HeaderRule{Name: "authorization", Format: HeaderBasic}},
	}}
	// Bearer rule: exactly "Bearer <placeholder>".
	h := http.Header{"Authorization": {"bearer " + phSecret}}
	if pb := checkHeaders(h, hostAPI, g); pb != nil {
		t.Fatalf("bearer rule refused: %+v", pb)
	}
	if res := swapHeaders(h, hostAPI, g); h.Get("Authorization") != "bearer real-bearer-value" || res.Basic {
		t.Errorf("bearer swap = %q", h.Get("Authorization"))
	}
	for _, v := range []string{"Bearer " + phSecret + " extra", "token " + phSecret, basic("u", phSecret)} {
		if pb := checkHeaders(http.Header{"Authorization": {v}}, hostAPI, g); pb == nil || pb.code != CodePlaceholderWrongHeader {
			t.Errorf("%q: problem = %+v", v, pb)
		}
	}
	// Basic rule: the placeholder as the whole credential, or inside it.
	h = http.Header{"Authorization": {basic("user", phRuled)}}
	if pb := checkHeaders(h, hostOther, g); pb != nil {
		t.Fatalf("basic rule refused: %+v", pb)
	}
	res := swapHeaders(h, hostOther, g)
	if h.Get("Authorization") != basic("user", "real-basic-value") || !res.Basic || res.Swapped[0] != "U" {
		t.Errorf("basic swap = %q, %+v", h.Get("Authorization"), res)
	}
	// The right header on the wrong host is a host problem.
	if pb := checkHeaders(http.Header{"Authorization": {"Bearer " + phSecret}}, hostOther, g); pb == nil || pb.code != CodePlaceholderWrongHost {
		t.Errorf("wrong host: %+v", pb)
	}
}

func TestSwapLeavesOtherHostsSecretsAlone(t *testing.T) {
	g := testGrant(t)
	h := http.Header{"X-Custom": {"prefix-" + phSecret + "-suffix"}, "Cookie": {"k=" + phSecret}}
	res := swapHeaders(h, hostOther, g) // the secret is for hostAPI only
	if len(res.Swapped) != 0 || h.Get("X-Custom") != "prefix-"+phSecret+"-suffix" {
		t.Errorf("swapped on the wrong host: %v %v", res, h)
	}
	res = swapHeaders(h, hostAPI, g)
	if h.Get("X-Custom") != "prefix-"+secretValue+"-suffix" || h.Get("Cookie") != "k="+secretValue || len(res.Swapped) != 1 {
		t.Errorf("substring swap: %v %v", res, h)
	}
}

func TestFilterAcceptEncoding(t *testing.T) {
	cases := map[string]string{
		"gzip, br":                   "gzip",
		"br, zstd":                   "identity",
		"gzip;q=0, deflate":          "deflate",
		"gzip;q=0.5, identity, zstd": "gzip;q=0.5, identity",
	}
	for in, want := range cases {
		h := http.Header{"Accept-Encoding": {in}}
		filterAcceptEncoding(h)
		if got := h.Get("Accept-Encoding"); got != want {
			t.Errorf("filter(%q) = %q, want %q", in, got, want)
		}
	}
	h := http.Header{}
	filterAcceptEncoding(h)
	if _, ok := h["Accept-Encoding"]; ok {
		t.Error("an absent Accept-Encoding was added")
	}
}

func TestScrubberCatchesValuesSplitAcrossReads(t *testing.T) {
	secrets := []Secret{
		{Placeholder: phSecret, Value: secretValue},
		{Placeholder: phRuled, Value: ruledValue},
		{Placeholder: phUnknown, Value: "short"}, // under minScrubLength: left alone
	}
	in := "a" + secretValue + "b" + secretValue[:10] + "c" + ruledValue + secretValue + " short " + secretValue[:5]
	want := "a" + phSecret + "b" + secretValue[:10] + "c" + phRuled + phSecret + " short " + secretValue[:5]
	for name, src := range map[string]io.Reader{
		"whole":        strings.NewReader(in),
		"byte by byte": iotest.OneByteReader(strings.NewReader(in)),
		"halves":       iotest.HalfReader(strings.NewReader(in)),
	} {
		got, err := io.ReadAll(newScrubber(src, secrets))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

func TestScrubberDropsHeldBytesOnError(t *testing.T) {
	// A read error while a partial value is held back must not release it.
	src := io.MultiReader(strings.NewReader("x"+secretValue[:10]), iotest.ErrReader(errors.New("boom")))
	got, err := io.ReadAll(newScrubber(src, []Secret{{Placeholder: phSecret, Value: secretValue}}))
	if err == nil || string(got) != "x" {
		t.Errorf("got %q, err %v", got, err)
	}
}

func TestScrubBodyCodings(t *testing.T) {
	for _, tc := range []struct {
		lines       []string
		decoded     bool
		unsupported string
	}{
		{nil, false, ""},
		{[]string{"identity"}, false, ""},
		{[]string{"gzip"}, true, ""},
		{[]string{"identity", "deflate"}, true, ""},
		{[]string{"br"}, false, "br"},
		{[]string{"gzip, gzip"}, false, "gzip, gzip"},
		{[]string{"gzip", "br"}, false, "gzip, br"},
	} {
		_, decoded, unsupported := scrubBody(io.NopCloser(strings.NewReader("")), tc.lines, nil)
		if decoded != tc.decoded || unsupported != tc.unsupported {
			t.Errorf("%v: decoded %v, unsupported %q", tc.lines, decoded, unsupported)
		}
	}
}

func TestAuthority(t *testing.T) {
	certPEM, keyPEM, err := GenerateCA([]string{"api.example.com", "*.svc.example.com"}, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := ParseAuthority(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ca.CertPEM(), certPEM) {
		t.Error("CertPEM differs from the generated certificate")
	}
	cert := ca.Certificate()
	if !cert.IsCA || !cert.MaxPathLenZero || !cert.PermittedDNSDomainsCritical {
		t.Errorf("CA shape: isCA %v, pathlen0 %v, critical %v", cert.IsCA, cert.MaxPathLenZero, cert.PermittedDNSDomainsCritical)
	}

	leaf, err := ca.Leaf("API.example.com.")
	if err != nil {
		t.Fatal(err)
	}
	again, err := ca.Leaf("api.example.com")
	if err != nil || again != leaf {
		t.Errorf("leaf not cached: %v", err)
	}
	// A standard verifier accepts the leaf for its name and nothing else.
	opts := x509.VerifyOptions{Roots: ca.Pool(), DNSName: "api.example.com"}
	if _, err := leaf.Leaf.Verify(opts); err != nil {
		t.Errorf("leaf does not verify: %v", err)
	}
	if _, err := ca.Leaf("x.svc.example.com"); err != nil {
		t.Errorf("subdomain leaf: %v", err)
	}
	for _, host := range []string{"example.com", "evil.test", "api.example.com.evil.test", ""} {
		if _, err := ca.Leaf(host); !errors.Is(err, ErrNotPermitted) {
			t.Errorf("Leaf(%q) = %v, want ErrNotPermitted", host, err)
		}
	}

	// A leaked CA key cannot vouch for other names: a certificate it signs
	// for an outside name fails verification on the name constraints.
	key, err := parseECKey(mustPEM(t, keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	rogue := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "bank.test"}, DNSNames: []string{"bank.test"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, rogue, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	rogueCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rogueCert.Verify(x509.VerifyOptions{Roots: ca.Pool(), DNSName: "bank.test"}); err == nil {
		t.Error("a certificate outside the name constraints verified")
	}
}

func mustPEM(t *testing.T, b []byte) *pem.Block {
	t.Helper()
	blk, _ := pem.Decode(b)
	if blk == nil {
		t.Fatal("not PEM")
	}
	return blk
}

func TestParseAuthorityRejects(t *testing.T) {
	certPEM, keyPEM, err := GenerateCA([]string{"example.com"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, otherKey, err := GenerateCA([]string{"example.com"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// A CA without name constraints could vouch for any host.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "unconstrained"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	unconstrained := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	unconstrainedKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	cases := map[string][2][]byte{
		"not PEM":             {[]byte("nope"), keyPEM},
		"key not PEM":         {certPEM, []byte("nope")},
		"key of another CA":   {certPEM, otherKey},
		"no name constraints": {unconstrained, unconstrainedKey},
	}
	for name, in := range cases {
		if _, err := ParseAuthority(in[0], in[1]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Expired.
	later := func() time.Time { return time.Now().Add(2 * time.Hour) }
	if _, err := parseAuthority(certPEM, keyPEM, later); err == nil {
		t.Error("an expired CA was accepted")
	}
	if _, _, err := GenerateCA(nil, time.Hour); err == nil {
		t.Error("GenerateCA without hosts succeeded")
	}
	if _, _, err := GenerateCA([]string{"10.0.0.1"}, time.Hour); err == nil {
		t.Error("GenerateCA for an IP address succeeded")
	}
}

func TestBlockedAddr(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "::1", "fe80::1", "fc00::1", "fdaa::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1",
		"64:ff9b::a00:1", "224.0.0.1", "255.255.255.255"} {
		if !blockedAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s is not blocked", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "2606:4700:4700::1111"} {
		if blockedAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s is blocked", s)
		}
	}
}

func TestGuardedDialer(t *testing.T) {
	ctx := context.Background()
	d := &guardedDialer{lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("10.0.0.5")}, nil
	}}
	// A public-looking name that resolves to internal addresses.
	if _, err := d.DialContext(ctx, "tcp", "rebind.example.com:443"); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("name resolving to private addresses: %v", err)
	}
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "169.254.169.254:80"} {
		if _, err := d.DialContext(ctx, "tcp", addr); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("%s: %v", addr, err)
		}
	}
	if err := guardControl("tcp4", "10.0.0.1:443", nil); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("control hook: %v", err)
	}
	if err := guardControl("tcp4", "1.1.1.1:443", nil); err != nil {
		t.Errorf("control hook refused a public address: %v", err)
	}
}

type countingResolver struct {
	inner GrantResolver
	calls int
	err   error
}

func (c *countingResolver) Resolve(ctx context.Context, sb Sandbox) (*Grant, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	return c.inner.Resolve(ctx, sb)
}

func TestCachedResolver(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryResolver()
	g := testGrant(t)
	mem.Set("a", g)
	inner := &countingResolver{inner: mem}
	c := NewCachedResolver(inner, 30*time.Second)
	now := time.Now()
	c.now = func() time.Time { return now }

	a, missing := Sandbox{ID: "a", Tenant: "t"}, Sandbox{ID: "missing"}
	for range 3 {
		if got, err := c.Resolve(ctx, a); err != nil || got != g {
			t.Fatalf("Resolve = %v, %v", got, err)
		}
		if _, err := c.Resolve(ctx, missing); !errors.Is(err, ErrNoGrant) {
			t.Fatalf("missing: %v", err)
		}
	}
	if inner.calls != 2 {
		t.Errorf("inner calls = %d, want 2", inner.calls)
	}

	// "No grant" expires after five seconds, a grant after the ttl.
	now = now.Add(6 * time.Second)
	_, _ = c.Resolve(ctx, a)
	_, _ = c.Resolve(ctx, missing)
	if inner.calls != 3 {
		t.Errorf("inner calls = %d, want 3", inner.calls)
	}
	mem.Delete("a")
	if _, err := c.Resolve(ctx, a); err != nil {
		t.Errorf("a revoked grant should be served until the ttl: %v", err)
	}
	now = now.Add(30 * time.Second)
	if _, err := c.Resolve(ctx, a); !errors.Is(err, ErrNoGrant) {
		t.Errorf("after the ttl: %v", err)
	}

	// Forget drops an entry at once; errors are not cached.
	mem.Set("b", g)
	b := Sandbox{ID: "b"}
	_, _ = c.Resolve(ctx, b)
	mem.Delete("b")
	c.Forget(b)
	if _, err := c.Resolve(ctx, b); !errors.Is(err, ErrNoGrant) {
		t.Errorf("after Forget: %v", err)
	}
	inner.err = errors.New("down")
	before := inner.calls
	for range 2 {
		if _, err := c.Resolve(ctx, Sandbox{ID: "c"}); err == nil || errors.Is(err, ErrNoGrant) {
			t.Errorf("error = %v", err)
		}
	}
	if inner.calls != before+2 {
		t.Error("an error was cached")
	}
}

func TestSlogAuditor(t *testing.T) {
	var buf bytes.Buffer
	a := NewSlogAuditor(slog.New(slog.NewJSONHandler(&buf, nil)))
	a.Audit(context.Background(), Record{
		Time: time.Unix(1700000000, 0), Kind: KindRequest, Sandbox: "sbx", Tenant: "tnt", GrantID: "g",
		Host: "api.example.com", Port: "443", Method: "POST", Path: "/v1", Status: 200,
		Swapped: []string{"API_KEY"}, BasicAuth: true, Duration: 1500 * time.Microsecond,
	})
	a.Audit(context.Background(), Record{Kind: KindConnect, Status: 407, Error: CodeMissingToken})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d", len(lines))
	}
	var first struct {
		Msg        string   `json:"msg"`
		Kind       string   `json:"kind"`
		Sandbox    string   `json:"sandbox"`
		Grant      string   `json:"grant"`
		Host       string   `json:"host"`
		Status     int      `json:"status"`
		Swapped    []string `json:"swapped"`
		BasicAuth  bool     `json:"basicAuth"`
		DurationMs float64  `json:"durationMs"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if first.Msg != "egress" || first.Kind != KindRequest || first.Sandbox != "sbx" || first.Grant != "g" ||
		first.Host != "api.example.com" || first.Status != 200 || len(first.Swapped) != 1 || !first.BasicAuth || first.DurationMs != 1.5 {
		t.Errorf("first line = %+v", first)
	}
	if !strings.Contains(lines[1], `"error":"missing_token"`) || !strings.Contains(lines[1], `"swapped":[]`) {
		t.Errorf("second line = %s", lines[1])
	}
	if NewSlogAuditor(nil) == nil {
		t.Error("nil logger")
	}
}

func TestProxyToken(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"Bearer abc", "abc", true},
		{"  bearer   abc  ", "abc", true},
		{basic("farstar", "abc"), "abc", true},
		{basic("abc", ""), "abc", true},
		{basic("", ""), "", false},
		{"Bearer", "", false},
		{"abc", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		if got, ok := proxyToken(tc.in); got != tc.want || ok != tc.ok {
			t.Errorf("proxyToken(%q) = %q, %v", tc.in, got, ok)
		}
	}
}
