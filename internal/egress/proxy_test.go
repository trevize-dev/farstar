package egress

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"farstar.sh/farstar/internal/token"
)

// observed is everything of a response a sandbox process can read.
func observed(t *testing.T, resp *http.Response, body string) string {
	t.Helper()
	head, err := httputil.DumpResponse(resp, false)
	if err != nil {
		t.Fatal(err)
	}
	return string(head) + body
}

func mustNotContain(t *testing.T, what, haystack string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			t.Errorf("%s contains a real secret value", what)
		}
	}
}

func TestSwapAndScrubOverConnect(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())

	resp, body := h.get(c, "https://"+hostAPI+"/v1/things?page=2", http.Header{
		"Authorization": {"Bearer " + phSecret},
		ruledHeader:     {phRuled},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body %q", resp.StatusCode, body)
	}

	// The upstream got the real values, on the right host and path.
	up := h.lastRequest()
	if got := up.Header.Get("Authorization"); got != "Bearer "+secretValue {
		t.Errorf("upstream Authorization = %q, want the real value", got)
	}
	if got := up.Header.Get(ruledHeader); got != ruledValue {
		t.Errorf("upstream %s = %q, want the real value", ruledHeader, got)
	}
	if up.Host != hostAPI || up.Path != "/v1/things" || up.Query != "page=2" {
		t.Errorf("upstream saw %s %s?%s", up.Host, up.Path, up.Query)
	}
	if up.Header.Get("Proxy-Authorization") != "" {
		t.Error("the sandbox token was forwarded upstream")
	}
	if d := h.dials(); len(d) != 1 || d[0] != hostAPI+":443" {
		t.Errorf("dialed %v, want only %s:443", d, hostAPI)
	}

	// The sandbox sees placeholders where the upstream echoed the values.
	seen := observed(t, resp, body)
	mustNotContain(t, "the response", seen, secretValue, ruledValue)
	if got := resp.Header.Get("X-Echo-Authorization"); got != "Bearer "+phSecret {
		t.Errorf("echoed header = %q, want the placeholder back", got)
	}
	if !strings.Contains(body, "authorization=Bearer "+phSecret) || !strings.Contains(body, ruledHeader+"="+phRuled) {
		t.Errorf("body does not carry the placeholders: %q", body)
	}

	// The certificate the sandbox saw was issued by the grant CA.
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		t.Fatal("no TLS state on the response")
	}
	leaf := resp.TLS.PeerCertificates[0]
	if err := leaf.CheckSignatureFrom(h.ca.Certificate()); err != nil {
		t.Errorf("leaf is not signed by the grant CA: %v", err)
	}
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != hostAPI {
		t.Errorf("leaf names = %v", leaf.DNSNames)
	}

	// Audit: one connect record and one request record, names only.
	conn := h.audit.find(t, func(r Record) bool { return r.Kind == KindConnect })
	if conn.Sandbox != sandboxID || conn.Tenant != tenantID || conn.GrantID != "grant_test" ||
		conn.Host != hostAPI || conn.Port != "443" || conn.Status != http.StatusOK || conn.Error != "" {
		t.Errorf("connect record = %+v", conn)
	}
	req := h.audit.find(t, func(r Record) bool { return r.Kind == KindRequest })
	if req.Sandbox != sandboxID || req.Host != hostAPI || req.Method != http.MethodGet ||
		req.Path != "/v1/things" || req.Status != http.StatusOK {
		t.Errorf("request record = %+v", req)
	}
	if fmt.Sprint(req.Swapped) != fmt.Sprint([]string{secretName, ruledName}) {
		t.Errorf("swapped = %v", req.Swapped)
	}
	dump := fmt.Sprintf("%+v", h.audit.all())
	mustNotContain(t, "the audit trail", dump, secretValue, ruledValue)
	if strings.Contains(dump, "page=2") || strings.Contains(dump, phSecret) {
		t.Error("the audit trail holds a query string or a placeholder")
	}
	mustNotContain(t, "the proxy log", h.logs.String(), secretValue, ruledValue)
}

func TestHTTP2InsideTunnel(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatal("unexpected transport")
	}
	tr.ForceAttemptHTTP2 = true

	resp, body := h.get(c, "https://"+hostAPI+"/", http.Header{"Authorization": {"Bearer " + phSecret}})
	if resp.ProtoMajor != 2 {
		t.Errorf("client protocol = %s, want HTTP/2", resp.Proto)
	}
	if got := h.lastRequest().Header.Get("Authorization"); got != "Bearer "+secretValue {
		t.Errorf("upstream Authorization = %q", got)
	}
	mustNotContain(t, "the response", observed(t, resp, body), secretValue)
}

func TestServeOnTLSListener(t *testing.T) {
	h := newHarness(t, harnessOpts{tlsListener: true})
	c := h.client(h.egressToken())
	resp, body := h.get(c, "https://"+hostAPI+"/", http.Header{"Authorization": {"Bearer " + phSecret}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := h.lastRequest().Header.Get("Authorization"); got != "Bearer "+secretValue {
		t.Errorf("upstream Authorization = %q", got)
	}
	mustNotContain(t, "the response", observed(t, resp, body), secretValue)
}

func TestBasicCredentialSwap(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	// What a client sends for https://x-access-token:<placeholder>@host/.
	resp, body := h.get(c, "https://"+hostAPI+"/repo.git", http.Header{
		"Authorization": {basic("x-access-token", phSecret)},
	})
	if got, want := h.lastRequest().Header.Get("Authorization"), basic("x-access-token", secretValue); got != want {
		t.Errorf("upstream Authorization = %q, want the re-encoded real credential", got)
	}
	rec := h.audit.find(t, func(r Record) bool { return r.Kind == KindRequest })
	if !rec.BasicAuth || len(rec.Swapped) != 1 || rec.Swapped[0] != secretName {
		t.Errorf("record = %+v", rec)
	}
	mustNotContain(t, "the response", observed(t, resp, body), secretValue)
}

func TestTokenTransport(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tok := h.egressToken()
	for name, auth := range map[string]string{
		"bearer":            bearer(tok),
		"bearer lower case": "bearer " + tok,
		"basic password":    basic("farstar", tok),
		"basic user only":   basic(tok, ""),
	} {
		t.Run(name, func(t *testing.T) {
			tn := h.connect(hostAPI+":443", auth)
			if tn.resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d (%s)", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader))
			}
		})
	}
}

func TestTokenRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	_, otherKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	valid := h.egressToken()
	tampered := valid[:len(valid)-2] + "AA"
	if tampered == valid {
		tampered = valid[:len(valid)-2] + "QA"
	}
	cases := []struct {
		name string
		auth string
		code string
	}{
		{"no header", "", CodeMissingToken},
		{"empty bearer", "Bearer ", CodeMissingToken},
		{"unknown scheme", "Digest " + valid, CodeMissingToken},
		{"basic not base64", "Basic !!!", CodeMissingToken},
		{"not a token", bearer("hello"), CodeMalformedToken},
		{"wrong prefix", bearer("xyz1." + strings.SplitN(valid, ".", 2)[1]), CodeMalformedToken},
		{"signed by another key", bearer(h.sign(otherKey, defaultToken, token.ScopeEgress)), CodeBadSignature},
		{"tampered signature", bearer(tampered), CodeBadSignature},
		{"expired", bearer(h.sign(h.priv, -time.Second, token.ScopeEgress)), CodeTokenExpired},
		{"wrong scope", bearer(h.sign(h.priv, defaultToken, token.ScopeAgent, token.ScopeExec)), CodeTokenScope},
		{"no scopes", bearer(h.sign(h.priv, defaultToken)), CodeTokenScope},
		{"bad token as basic password", basic("farstar", "nope"), CodeMalformedToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tn := h.connect(hostAPI+":443", tc.auth)
			if tn.resp.StatusCode != http.StatusProxyAuthRequired {
				t.Errorf("status = %d, want 407", tn.resp.StatusCode)
			}
			if got := tn.resp.Header.Get(ErrorHeader); got != tc.code {
				t.Errorf("code = %q, want %q", got, tc.code)
			}
			if len(tn.resp.Header.Values("Proxy-Authenticate")) != 2 {
				t.Errorf("Proxy-Authenticate = %v", tn.resp.Header.Values("Proxy-Authenticate"))
			}
			rec := h.audit.find(t, func(r Record) bool { return r.Error == tc.code })
			if rec.Sandbox != "" || rec.Status != http.StatusProxyAuthRequired {
				t.Errorf("record = %+v", rec)
			}
		})
	}
	if len(h.dials()) != 0 || len(h.requests()) != 0 {
		t.Error("an unauthenticated request reached the upstream")
	}
}

func TestTokenWithoutGrant(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tok, err := token.Sign(h.priv, token.Claims{
		Sandbox: "sbx_other", Scopes: []string{token.ScopeEgress}, Expires: h.now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	tn := h.connect(hostAPI+":443", bearer(tok))
	if tn.resp.StatusCode != http.StatusForbidden || tn.resp.Header.Get(ErrorHeader) != CodeNoGrant {
		t.Errorf("status = %d, code = %q", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader))
	}
}

func TestKeyRotation(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	newPub, newPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := New(Config{PublicKeys: []ed25519.PublicKey{h.pub, newPub}, Resolver: h.resolver, Auditor: h.audit})
	defer p.Close()
	for name, key := range map[string]ed25519.PrivateKey{"old": h.priv, "new": newPriv} {
		req, err := http.NewRequest(http.MethodConnect, "http://proxy.invalid", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Proxy-Authorization", bearer(h.sign(key, defaultToken, token.ScopeEgress)))
		if claims, code := p.authenticate(req); code != "" || claims.Sandbox != sandboxID {
			t.Errorf("%s key: code = %q, claims = %+v", name, code, claims)
		}
	}
}

func TestHostNotOnAllowlist(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tok := h.egressToken()
	for _, target := range []string{
		hostDenied + ":443",        // not in the grant
		"example.test:443",         // parent of an allowed name
		"svc.example.test:443",     // the wildcard covers strict subdomains only
		hostAPI + ".evil.test:443", // suffix trick
		hostAPI + ":8443",          // allowed host, other port
		hostAPI + ":22",            // not HTTPS
		"127.0.0.1:443",            // literal address
		"169.254.169.254:443",      // metadata service
		"[::1]:443",                // loopback
	} {
		t.Run(target, func(t *testing.T) {
			tn := h.connect(target, bearer(tok))
			if tn.resp.StatusCode != http.StatusForbidden {
				t.Errorf("status = %d, want 403", tn.resp.StatusCode)
			}
			if got := tn.resp.Header.Get(ErrorHeader); got != CodeHostNotAllowed {
				t.Errorf("code = %q", got)
			}
			if !strings.Contains(tn.body, "allowlist") {
				t.Errorf("body = %q", tn.body)
			}
		})
	}
	if len(h.dials()) != 0 {
		t.Errorf("the proxy dialed %v for refused hosts", h.dials())
	}

	// The same refusal through an ordinary client.
	_, err := h.client(tok).Get("https://" + hostDenied + "/")
	if err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Errorf("client error = %v, want a 403 from the proxy", err)
	}
	rec := h.audit.find(t, func(r Record) bool { return r.Host == hostDenied })
	if rec.Error != CodeHostNotAllowed || rec.Status != http.StatusForbidden || rec.Sandbox != sandboxID {
		t.Errorf("record = %+v", rec)
	}
}

func TestBadConnectTarget(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tn := h.connect(hostAPI+":0", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusBadRequest || tn.resp.Header.Get(ErrorHeader) != CodeBadRequest {
		t.Errorf("status = %d, code = %q", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader))
	}
}

func TestAllowlistOnlyHosts(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	for _, host := range []string{hostOther, hostWild} {
		resp, _ := h.get(c, "https://"+host+"/", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d", host, resp.StatusCode)
		}
		if h.lastRequest().Host != host {
			t.Errorf("upstream host = %q, want %q", h.lastRequest().Host, host)
		}
	}
	for _, r := range h.audit.all() {
		if len(r.Swapped) != 0 {
			t.Errorf("a secret was sent to a host without secrets: %+v", r)
		}
	}
}

func TestPlainHTTPIsNeverForwarded(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	cases := []struct {
		host   string
		status int
		code   string
	}{
		{hostAPI, http.StatusBadGateway, CodePlainHTTP},
		{hostDenied, http.StatusForbidden, CodeHostNotAllowed},
	}
	for _, tc := range cases {
		resp, body := h.get(c, "http://"+tc.host+"/path?q=1", http.Header{"Authorization": {"Bearer " + phSecret}})
		if resp.StatusCode != tc.status || resp.Header.Get(ErrorHeader) != tc.code {
			t.Errorf("%s: status = %d, code = %q, body %q", tc.host, resp.StatusCode, resp.Header.Get(ErrorHeader), body)
		}
		rec := h.audit.find(t, func(r Record) bool { return r.Host == tc.host })
		if rec.Kind != KindConnect || rec.Method != http.MethodGet || rec.Path != "/path" || rec.Error != tc.code {
			t.Errorf("%s: record = %+v", tc.host, rec)
		}
	}
	if len(h.dials()) != 0 || len(h.requests()) != 0 {
		t.Error("a plain-HTTP request was forwarded")
	}

	// Plain HTTP needs a token like everything else.
	resp, _ := h.get(&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(h.proxyURL)}}, "http://"+hostAPI+"/", nil)
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Errorf("unauthenticated plain HTTP: status = %d", resp.StatusCode)
	}

	// An origin-form request is not a proxy request.
	resp, _ = h.get(http.DefaultClient, h.proxyURL.String()+"/somewhere", http.Header{
		"Proxy-Authorization": {bearer(h.egressToken())},
	})
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get(ErrorHeader) != CodeBadRequest {
		t.Errorf("origin-form: status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
	}
}

func TestHealthz(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	resp, body := h.get(http.DefaultClient, h.proxyURL.String()+"/healthz", nil)
	if resp.StatusCode != http.StatusOK || body != "ok\n" {
		t.Errorf("healthz = %d %q", resp.StatusCode, body)
	}
	if len(h.audit.all()) != 0 {
		t.Error("health checks are audited")
	}
}

// Known limit, pinned: request bodies pass through unchanged, so a
// placeholder in a body reaches the upstream as a placeholder.
func TestRequestBodyIsNotRewritten(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	payload := `{"api_key":"` + phSecret + `","note":"` + phUnknown + `"}`
	req, err := http.NewRequest(http.MethodPost, "https://"+hostAPI+"/v1/login", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	up := h.lastRequest()
	if up.Body != payload {
		t.Errorf("upstream body = %q, want it byte-for-byte unchanged", up.Body)
	}
	rec := h.audit.find(t, func(r Record) bool { return r.Kind == KindRequest })
	if len(rec.Swapped) != 0 {
		t.Errorf("swapped = %v, want none", rec.Swapped)
	}
}

// Known limit, pinned: after a WebSocket upgrade the proxy pipes bytes both
// ways without looking at them. A placeholder in a frame is not replaced,
// and a real value in a frame from the upstream is not scrubbed. The
// handshake request itself is an ordinary request: its headers are swapped.
func TestWebSocketFramesAreNotRewritten(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	fromClient := make(chan string, 1)
	h.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected an upgrade", http.StatusBadRequest)
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer conn.Close()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = brw.Flush()
		line, err := brw.ReadString('\n')
		if err != nil {
			return
		}
		fromClient <- line
		// A misbehaving upstream sends a real value back in a frame.
		_, _ = brw.WriteString("server frame " + secretValue + "\n")
		_ = brw.Flush()
	})

	tn := h.connect(hostAPI+":443", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d", tn.resp.StatusCode)
	}
	tc, err := h.startTLS(tn, hostAPI)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(tc, "GET /socket HTTP/1.1\r\nHost: "+hostAPI+"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nAuthorization: Bearer "+phSecret+"\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(tc)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade status = %d", resp.StatusCode)
	}
	// The handshake's headers were swapped like any request's.
	if got := h.lastRequest().Header.Get("Authorization"); got != "Bearer "+secretValue {
		t.Errorf("handshake Authorization upstream = %q", got)
	}

	clientFrame := "client frame " + phSecret + "\n"
	if _, err := io.WriteString(tc, clientFrame); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-fromClient:
		if got != clientFrame {
			t.Errorf("upstream got frame %q, want it unchanged (placeholder not replaced)", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream never got the frame")
	}
	serverFrame, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if serverFrame != "server frame "+secretValue+"\n" {
		t.Errorf("client got frame %q; the documented limit is that frames are not scrubbed", serverFrame)
	}
	rec := h.audit.find(t, func(r Record) bool { return r.Kind == KindRequest })
	if !rec.WebSocket || rec.Status != http.StatusSwitchingProtocols {
		t.Errorf("record = %+v", rec)
	}
}

func TestOtherUpgradesRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	resp, _ := h.get(c, "https://"+hostAPI+"/", http.Header{"Connection": {"Upgrade"}, "Upgrade": {"h2c"}})
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeUpgradeNotAllowed {
		t.Errorf("status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
	}
	if len(h.requests()) != 0 {
		t.Error("the upgrade request reached the upstream")
	}
}

func TestPlaceholderRefusals(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	cases := []struct {
		name   string
		url    string
		header http.Header
		code   string
	}{
		{"placeholder in query", "https://" + hostAPI + "/?key=" + phSecret, nil, CodePlaceholderInQuery},
		{"percent-encoded placeholder in query", "https://" + hostAPI + "/?key=fst%5Fph_aaaaaaaaaaaaaaaaaaaaaaaa", nil, CodePlaceholderInQuery},
		{"unknown placeholder", "https://" + hostAPI + "/", http.Header{"Authorization": {"Bearer " + phUnknown}}, CodeUnknownPlaceholder},
		{"unknown placeholder in basic", "https://" + hostAPI + "/", http.Header{"Authorization": {basic("u", phUnknown)}}, CodeUnknownPlaceholder},
		{"secret sent to another allowed host", "https://" + hostOther + "/", http.Header{"Authorization": {"Bearer " + phSecret}}, CodePlaceholderWrongHost},
		{"ruled secret in another header", "https://" + hostAPI + "/", http.Header{"Authorization": {"Bearer " + phRuled}}, CodePlaceholderWrongHeader},
		{"ruled secret in another form", "https://" + hostAPI + "/", http.Header{ruledHeader: {"key " + phRuled}}, CodePlaceholderWrongHeader},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := h.get(c, tc.url, tc.header)
			if resp.StatusCode != http.StatusBadGateway {
				t.Errorf("status = %d, want 502", resp.StatusCode)
			}
			if got := resp.Header.Get(ErrorHeader); got != tc.code {
				t.Errorf("code = %q, want %q", got, tc.code)
			}
			if !strings.Contains(body, "could not reach upstream host") || !strings.Contains(body, "reason: ") {
				t.Errorf("body = %q", body)
			}
			mustNotContain(t, "the refusal", observed(t, resp, body), secretValue, ruledValue)
		})
	}
	if len(h.requests()) != 0 {
		t.Errorf("a refused request reached the upstream: %+v", h.requests())
	}
}

// A placeholder in the path is neither refused nor replaced: only headers
// are swapped. Pinned so a change is deliberate.
func TestPlaceholderInPathIsNotReplaced(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	resp, _ := h.get(c, "https://"+hostAPI+"/bot"+phSecret+"/send", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := h.lastRequest().Path; got != "/bot"+phSecret+"/send" {
		t.Errorf("upstream path = %q", got)
	}
}

func TestHostHeaderMustMatchConnectTarget(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tn := h.connect(hostAPI+":443", bearer(h.egressToken()))
	tc, err := h.startTLS(tn, hostAPI)
	if err != nil {
		t.Fatal(err)
	}
	// Tunnel opened for the secret's host, request addressed to another.
	if _, err := io.WriteString(tc, "GET / HTTP/1.1\r\nHost: "+hostOther+"\r\nAuthorization: Bearer "+phSecret+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusMisdirectedRequest || resp.Header.Get(ErrorHeader) != CodeMisdirected {
		t.Errorf("status = %d, code = %q, want 421 %s", resp.StatusCode, resp.Header.Get(ErrorHeader), CodeMisdirected)
	}
	if len(h.requests()) != 0 {
		t.Error("the misdirected request reached the upstream")
	}
}

func TestSNIMustMatchConnectTarget(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	tn := h.connect(hostAPI+":443", bearer(h.egressToken()))
	if _, err := h.startTLS(tn, hostOther); err == nil {
		t.Fatal("handshake with another SNI succeeded")
	}
	h.audit.find(t, func(r Record) bool { return r.Error == CodeClientTLS })
}

func TestTokenExpiryEndsOpenTunnel(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.sign(h.priv, time.Minute, token.ScopeEgress))
	if resp, _ := h.get(c, "https://"+hostAPI+"/", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	h.advance(2 * time.Minute)
	// Same kept-alive tunnel, token now expired.
	resp, _ := h.get(c, "https://"+hostAPI+"/", http.Header{"Authorization": {"Bearer " + phSecret}})
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeTokenExpired {
		t.Errorf("status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
	}
	if n := len(h.requests()); n != 1 {
		t.Errorf("the upstream saw %d requests, want 1", n)
	}
	if n := len(h.dials()); n != 1 {
		t.Errorf("dials = %d; the second request should have reused the tunnel", n)
	}
}

func TestRevocationEndsOpenTunnel(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	if resp, _ := h.get(c, "https://"+hostAPI+"/", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	// The host leaves the allowlist.
	g := testGrant(t)
	g.CA = h.ca
	g.Secrets = nil
	h.resolver.Set(sandboxID, g)
	resp, _ := h.get(c, "https://"+hostAPI+"/", nil)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeHostNotAllowed {
		t.Errorf("after removal: status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
	}

	// The grant is revoked.
	c2 := h.client(h.egressToken())
	if resp, _ := h.get(c2, "https://"+hostOther+"/", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	h.resolver.Delete(sandboxID)
	resp, _ = h.get(c2, "https://"+hostOther+"/", nil)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeGrantRevoked {
		t.Errorf("after revocation: status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
	}
	tn := h.connect(hostOther+":443", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusForbidden || tn.resp.Header.Get(ErrorHeader) != CodeNoGrant {
		t.Errorf("new CONNECT: status = %d, code = %q", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader))
	}
}

type failingResolver struct{ err error }

func (f failingResolver) Resolve(context.Context, Sandbox) (*Grant, error) { return nil, f.err }

func TestResolverFailureFailsClosed(t *testing.T) {
	h := newHarness(t, harnessOpts{resolver: func(*MemoryResolver) GrantResolver {
		return failingResolver{err: errors.New("database is down")}
	}})
	tn := h.connect(hostAPI+":443", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusServiceUnavailable || tn.resp.Header.Get(ErrorHeader) != CodeResolver {
		t.Errorf("status = %d, code = %q", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader))
	}
	if strings.Contains(tn.body, "database is down") {
		t.Error("the resolver's error text reached the sandbox")
	}
}

func TestInvalidGrantIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	g := testGrant(t)
	g.Secrets[0].Value = "line one\r\nInjected: header"
	h.resolver.Set(sandboxID, g)
	tn := h.connect(hostAPI+":443", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusServiceUnavailable || tn.resp.Header.Get(ErrorHeader) != CodeInvalidGrant {
		t.Errorf("status = %d, code = %q", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader))
	}
	if strings.Contains(h.logs.String(), "Injected") {
		t.Error("the invalid value was logged")
	}
}

func TestAllowedHostOutsideCAIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	g := testGrant(t)
	g.AllowedHosts = append(g.AllowedHosts, hostUncov) // after the CA was made
	h.resolver.Set(sandboxID, g)
	tn := h.connect(hostUncov+":443", bearer(h.egressToken()))
	if tn.resp.StatusCode != http.StatusBadGateway || tn.resp.Header.Get(ErrorHeader) != CodeCAConstraints {
		t.Errorf("status = %d, code = %q", tn.resp.StatusCode, tn.resp.Header.Get(ErrorHeader))
	}
}

func TestUpstreamFailures(t *testing.T) {
	t.Run("blocked address", func(t *testing.T) {
		h := newHarness(t, harnessOpts{dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, fmt.Errorf("10.0.0.1: %w", ErrBlockedAddress)
		}})
		resp, _ := h.get(h.client(h.egressToken()), "https://"+hostAPI+"/", nil)
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeUpstreamBlocked {
			t.Errorf("status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		h := newHarness(t, harnessOpts{dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		}})
		resp, _ := h.get(h.client(h.egressToken()), "https://"+hostAPI+"/", nil)
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeUpstream {
			t.Errorf("status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
		}
	})
	t.Run("untrusted certificate", func(t *testing.T) {
		// An upstream whose certificate the proxy's roots do not cover:
		// the real value must not be sent to it.
		_, cert := testPKI(t, hostAPI)
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		got := make(chan []byte, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			b, _ := io.ReadAll(conn)
			got <- b
		}()
		h := newHarness(t, harnessOpts{dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, ln.Addr().String())
		}})
		resp, _ := h.get(h.client(h.egressToken()), "https://"+hostAPI+"/", http.Header{"Authorization": {"Bearer " + phSecret}})
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeUpstreamTLS {
			t.Errorf("status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
		}
		if b := <-got; bytes.Contains(b, []byte(secretValue)) {
			t.Error("the real value was sent to an untrusted upstream")
		}
	})
}

func TestResponseScrubbing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := h.client(h.egressToken())
	auth := http.Header{"Authorization": {"Bearer " + phSecret}}

	t.Run("gzip body is decoded and scrubbed", func(t *testing.T) {
		h.setHandler(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = io.WriteString(zw, "your key is "+r.Header.Get("Authorization"))
			_ = zw.Close()
		})
		h2 := auth.Clone()
		h2.Set("Accept-Encoding", "gzip, br") // set by hand: the client does not decode
		resp, body := h.get(c, "https://"+hostAPI+"/", h2)
		if got := h.lastRequest().Header.Get("Accept-Encoding"); got != "gzip" {
			t.Errorf("upstream Accept-Encoding = %q, want br removed", got)
		}
		if resp.Header.Get("Content-Encoding") != "" || body != "your key is Bearer "+phSecret {
			t.Errorf("encoding %q, body %q", resp.Header.Get("Content-Encoding"), body)
		}
	})

	t.Run("header names, set-cookie and trailers", func(t *testing.T) {
		h.setHandler(func(w http.ResponseWriter, r *http.Request) {
			key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			w.Header().Set("Trailer", "X-Sum")
			w.Header().Set("Set-Cookie", "session="+key)
			w.Header().Set("X-"+key, "1")
			_, _ = io.WriteString(w, "ok")
			w.Header().Set("X-Sum", key)
		})
		resp, body := h.get(c, "https://"+hostAPI+"/", auth)
		seen := observed(t, resp, body) + fmt.Sprint(resp.Trailer)
		if strings.Contains(strings.ToLower(seen), strings.ToLower(secretValue)) {
			t.Errorf("the response carries the real value: %q", seen)
		}
		if resp.Trailer.Get("X-Sum") != phSecret {
			t.Errorf("trailer = %v", resp.Trailer)
		}
	})

	t.Run("unknown content coding fails closed", func(t *testing.T) {
		h.setHandler(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		})
		resp, body := h.get(c, "https://"+hostAPI+"/", auth)
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeUnscrubbedEncoding {
			t.Errorf("status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
		}
		mustNotContain(t, "the response", body, secretValue)
	})

	t.Run("range requests are not forwarded and 206 is refused", func(t *testing.T) {
		h.setHandler(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, r.Header.Get("Authorization")[:20])
		})
		h2 := auth.Clone()
		h2.Set("Range", "bytes=0-19")
		resp, body := h.get(c, "https://"+hostAPI+"/", h2)
		if h.lastRequest().Header.Get("Range") != "" {
			t.Error("Range was forwarded")
		}
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodePartialContent {
			t.Errorf("status = %d, code = %q", resp.StatusCode, resp.Header.Get(ErrorHeader))
		}
		mustNotContain(t, "the response", body, secretValue[:12])
	})
}

// Known limit, pinned: the scrubber matches literal values. An upstream that
// sends a value back in another encoding (here base64) is not caught.
func TestEncodedEchoIsNotScrubbed(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.setHandler(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, base64.StdEncoding.EncodeToString([]byte(r.Header.Get("Authorization"))))
	})
	_, body := h.get(h.client(h.egressToken()), "https://"+hostAPI+"/", http.Header{"Authorization": {"Bearer " + phSecret}})
	if body != base64.StdEncoding.EncodeToString([]byte("Bearer "+secretValue)) {
		t.Errorf("body = %q; the documented limit is that encoded echoes pass", body)
	}
}

func TestShutdownDrainsAndRefuses(t *testing.T) {
	h := newHarness(t, harnessOpts{tlsListener: true})
	c := h.client(h.egressToken())
	if resp, _ := h.get(c, "https://"+hostAPI+"/", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if h.proxy.OpenTunnels() != 1 {
		t.Errorf("open tunnels = %d, want 1", h.proxy.OpenTunnels())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.proxy.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
	if !h.proxy.Draining() || h.proxy.OpenTunnels() != 0 {
		t.Errorf("draining = %v, open tunnels = %d", h.proxy.Draining(), h.proxy.OpenTunnels())
	}
	if _, err := c.Get("https://" + hostAPI + "/"); err == nil {
		t.Error("a request succeeded after Shutdown")
	}
}

func TestNewPanicsOnInvalidConfig(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]Config{
		"no resolver": {PublicKeys: []ed25519.PublicKey{pub}},
		"no keys":     {Resolver: NewMemoryResolver()},
		"short key":   {Resolver: NewMemoryResolver(), PublicKeys: []ed25519.PublicKey{pub[:8]}},
	} {
		t.Run(name, func(t *testing.T) {
			if cfg.Validate() == nil {
				t.Error("Validate accepted the config")
			}
			defer func() {
				if recover() == nil {
					t.Error("New did not panic")
				}
			}()
			New(cfg)
		})
	}
}

func TestInformationalResponsesAreScrubbed(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</style.css?key="+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+">; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		_, _ = io.WriteString(w, "done")
	})
	var hints []string
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
		if code == http.StatusEarlyHints {
			hints = append(hints, header.Get("Link"))
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
		http.MethodGet, "https://"+hostAPI+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+phSecret)
	resp, err := h.client(h.egressToken()).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if len(hints) != 1 || !strings.Contains(hints[0], phSecret) || strings.Contains(hints[0], secretValue) {
		t.Errorf("early hints = %q, want the placeholder", hints)
	}
}
