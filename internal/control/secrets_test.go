package control

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/token"
)

// upstreamPKI stands in for the public web PKI: a root and a server
// certificate for the given host.
func upstreamPKI(t *testing.T, hosts ...string) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := x509.ParseCertificate(rootDER)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: hosts[0]}, DNSNames: hosts,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, root, &leafKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	return pool, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

func TestSecretsAndEgress(t *testing.T) {
	const (
		openHost   = "open.example.org"
		host       = "api.example.test"
		realValue  = "ghp_REAL-secret-value-0123456789"
		realValue2 = "ghp_ROTATED-secret-value-9876543210"
	)
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)

	// --- Storing a secret -------------------------------------------------
	put, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: "github", Value: realValue, Hosts: []string{host, "*.Example.test"}, Env: "GH_TOKEN",
	}))
	if err != nil {
		t.Fatal(err)
	}
	sec := put.Msg.Secret
	if !egress.ValidPlaceholder(sec.Placeholder) || sec.Env != "GH_TOKEN" || len(sec.Hosts) != 2 || sec.Hosts[1] != "*.example.test" {
		t.Fatalf("secret = %v", sec)
	}
	list, err := tn.secrets.ListSecrets(ctx, connect.NewRequest(&farstarv1.ListSecretsRequest{}))
	if err != nil || len(list.Msg.Secrets) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	for _, msg := range []*farstarv1.Secret{sec, list.Msg.Secrets[0]} {
		if raw, _ := protojson.Marshal(msg); bytes.Contains(raw, []byte(realValue)) {
			t.Fatal("the API returned a secret value")
		}
	}
	var stored []byte
	if err := e.s.store.db.QueryRow(ctx, `SELECT value FROM secrets WHERE tenant_id = $1 AND name = 'github'`, tn.id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) == 0 || bytes.Contains(stored, []byte(realValue)) || bytes.Contains(stored, []byte("REAL")) {
		t.Fatal("the secret value is not encrypted at rest")
	}
	// The ciphertext is bound to its row and to the key.
	if _, err := e.s.box.open(stored, secretBind(tn.id, "other")); err == nil {
		t.Error("a ciphertext decrypted under another secret's name")
	}
	if plain, err := e.s.box.open(stored, secretBind(tn.id, "github")); err != nil || string(plain) != realValue {
		t.Errorf("round trip: %q %v", plain, err)
	}
	other, _ := newSealer(bytes.Repeat([]byte{9}, 32))
	if _, err := other.open(stored, secretBind(tn.id, "github")); err == nil {
		t.Error("a ciphertext decrypted under another key")
	}

	for name, req := range map[string]*farstarv1.PutSecretRequest{
		"no hosts":      {Name: "x", Value: "v"},
		"no value":      {Name: "x", Hosts: []string{host}},
		"host with url": {Name: "x", Value: "v", Hosts: []string{"https://" + host}},
		"ip host":       {Name: "x", Value: "v", Hosts: []string{"10.0.0.1"}},
		"bad env":       {Name: "x", Value: "v", Hosts: []string{host}, Env: "A B"},
		"proxy env":     {Name: "x", Value: "v", Hosts: []string{host}, Env: "HTTPS_PROXY"},
		"newline value": {Name: "x", Value: "a\nb", Hosts: []string{host}},
	} {
		if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}

	// --- A sandbox with the secret ---------------------------------------
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Secrets: []string{"github"}, Env: map[string]string{"GH_TOKEN": "mine"}})
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Secrets: []string{"github"}, Env: map[string]string{"HTTPS_PROXY": "http://elsewhere"}})
	wantCode(t, err, connect.CodeInvalidArgument)

	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Secrets: []string{"github"}, AllowedHosts: []string{"https://" + openHost}})
	wantCode(t, err, connect.CodeInvalidArgument)

	created := tn.mustCreate(&farstarv1.CreateSandboxRequest{
		Image: "x", Secrets: []string{"github"}, Env: map[string]string{"PLAIN": "1"}, Lifetime: durationpb.New(time.Hour),
		AllowedHosts: []string{openHost, " Open.Example.org ", "*.cdn.example.org"},
	})
	sb := created.Sandbox
	wantAllowed := []string{openHost, "*.cdn.example.org"}
	if !slices.Equal(sb.AllowedHosts, wantAllowed) || !slices.Equal(tn.getSandbox(sb.Id).AllowedHosts, wantAllowed) {
		t.Fatalf("allowed_hosts = %v, want %v", sb.AllowedHosts, wantAllowed)
	}
	plain := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	psb := b.get(sb.ProviderSandboxId)
	env := psb.spec.Env
	if env["GH_TOKEN"] != sec.Placeholder || env["PLAIN"] != "1" {
		t.Fatalf("env GH_TOKEN=%q PLAIN=%q", env["GH_TOKEN"], env["PLAIN"])
	}
	proxyURL, err := url.Parse(env["HTTPS_PROXY"])
	if err != nil {
		t.Fatal(err)
	}
	egressToken, _ := proxyURL.User.Password()
	if proxyURL.Scheme != "https" || proxyURL.Host != "egress.test" || proxyURL.User.Username() != "farstar" || proxyURL.Path != "" {
		t.Errorf("HTTPS_PROXY = %s", proxyURL.Redacted())
	}
	if env["https_proxy"] != env["HTTPS_PROXY"] {
		t.Error("https_proxy differs from HTTPS_PROXY")
	}
	if _, set := env["HTTP_PROXY"]; set {
		t.Error("HTTP_PROXY is set; the proxy never forwards plain HTTP")
	}
	if _, set := env["http_proxy"]; set {
		t.Error("http_proxy is set")
	}
	relayHost, _, _ := net.SplitHostPort(strings.TrimPrefix(e.relay.URL, "http://"))
	if !strings.Contains(env["NO_PROXY"], relayHost) || env["no_proxy"] != env["NO_PROXY"] || env["NODE_USE_ENV_PROXY"] != "1" {
		t.Errorf("NO_PROXY=%q NODE_USE_ENV_PROXY=%q", env["NO_PROXY"], env["NODE_USE_ENV_PROXY"])
	}
	for _, k := range []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO", "REQUESTS_CA_BUNDLE"} {
		if env[k] != bundlePath {
			t.Errorf("%s = %q", k, env[k])
		}
	}
	if env["NODE_EXTRA_CA_CERTS"] != caPath {
		t.Errorf("NODE_EXTRA_CA_CERTS = %q", env["NODE_EXTRA_CA_CERTS"])
	}
	claims, err := token.Verify(e.pub, egressToken, time.Now())
	if err != nil || !claims.Has(token.ScopeEgress) || len(claims.Scopes) != 1 || claims.Sandbox != sb.Id || claims.Tenant != tn.id {
		t.Fatalf("egress token claims = %+v, %v", claims, err)
	}
	if got := time.Unix(claims.Expires, 0).Sub(sb.ExpiresAt.AsTime()); got < -time.Second || got > time.Second {
		t.Errorf("egress token expires %s away from the sandbox", got)
	}
	if plainEnv := b.get(plain.ProviderSandboxId).spec.Env; len(plainEnv) != 0 {
		t.Errorf("a sandbox without secrets got env %v", plainEnv)
	}

	// The grant CA is installed in the sandbox; its key is not, and is
	// encrypted in the database.
	caPEM := b.file(psb.id, caPath)
	block, _ := pem.Decode(caPEM)
	if block == nil {
		t.Fatalf("no CA certificate at %s", caPath)
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !caCert.IsCA || !caCert.PermittedDNSDomainsCritical || len(caCert.PermittedDNSDomains) == 0 {
		t.Fatalf("grant CA = %+v, %v", caCert, err)
	}
	// The CA covers the secrets' hosts and the allowed hosts, nothing else.
	for _, d := range []string{"api.example.test", "example.test", openHost, "cdn.example.org"} {
		if !slices.Contains(caCert.PermittedDNSDomains, d) {
			t.Errorf("grant CA does not permit %s: %v", d, caCert.PermittedDNSDomains)
		}
	}
	if len(caCert.PermittedDNSDomains) != 4 {
		t.Errorf("grant CA permits %v", caCert.PermittedDNSDomains)
	}
	if b.sawString("PRIVATE KEY") {
		t.Fatal("a private key was handed to the driver")
	}
	var caKey []byte
	if err := e.s.store.db.QueryRow(ctx, `SELECT ca_key FROM sandbox_grants WHERE sandbox_id = $1`, sb.Id).Scan(&caKey); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(caKey, []byte("PRIVATE KEY")) {
		t.Fatal("the grant CA key is stored in the clear")
	}

	// Replacing the value keeps the placeholder, so running sandboxes pick
	// up the new value without a restart.
	put, err = tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: "github", Value: realValue2, Hosts: []string{host}, Env: "GH_TOKEN"}))
	if err != nil || put.Msg.Secret.Placeholder != sec.Placeholder {
		t.Fatalf("placeholder changed on replace: %v %v", put, err)
	}

	// No driver call ever carried a real value: not the environment, not a
	// command, not a file. So nothing a snapshot captures can contain one.
	if _, err := tn.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	resolver := e.s.EgressResolver()
	who := egress.Sandbox{ID: sb.Id, Tenant: tn.id}
	if _, err := resolver.Resolve(ctx, who); !errors.Is(err, egress.ErrNoGrant) {
		t.Errorf("a stopped sandbox still has a grant: %v", err)
	}
	if _, err := tn.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{realValue, realValue2, "REAL-secret", "ROTATED-secret"} {
		if b.sawString(v) {
			t.Fatalf("the driver was handed the secret value %q", v)
		}
	}
	if !b.sawString(sec.Placeholder) {
		t.Fatal("the driver never saw the placeholder; the leak check checks nothing")
	}

	// --- The resolver ------------------------------------------------------
	grant, err := resolver.Resolve(ctx, who)
	if err != nil {
		t.Fatal(err)
	}
	if err := grant.Validate(); err != nil {
		t.Fatalf("grant does not validate: %v", err)
	}
	if !slices.Equal(grant.AllowedHosts, wantAllowed) {
		t.Fatalf("grant allowed hosts = %v", grant.AllowedHosts)
	}
	if grant.ID == "" || len(grant.Secrets) != 1 || grant.Secrets[0].Value != realValue2 || grant.Secrets[0].Placeholder != sec.Placeholder || grant.Secrets[0].Name != "github" {
		t.Fatalf("grant is wrong (ID %q, %d secrets)", grant.ID, len(grant.Secrets))
	}
	if !bytes.Equal(bytes.TrimSpace(grant.CA.CertPEM()), bytes.TrimSpace(caPEM)) {
		t.Error("the grant CA is not the one installed in the sandbox")
	}
	again, _ := resolver.Resolve(ctx, who)
	if again.CA != grant.CA {
		t.Error("Resolve returned a different *Authority for the same CA")
	}
	for name, sandbox := range map[string]egress.Sandbox{
		"no secrets":    {ID: plain.Id, Tenant: tn.id},
		"unknown":       {ID: "sbxunknown0000"},
		"other tenant":  {ID: sb.Id, Tenant: e.newTenant().id},
		"empty sandbox": {},
	} {
		if _, err := resolver.Resolve(ctx, sandbox); !errors.Is(err, egress.ErrNoGrant) {
			t.Errorf("%s: got %v, want ErrNoGrant", name, err)
		}
	}

	// --- Through a real proxy ---------------------------------------------
	var mu sync.Mutex
	var upstreamAuth, upstreamHosts []string
	roots, cert := upstreamPKI(t, host, openHost)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamAuth = append(upstreamAuth, r.Header.Get("Authorization"))
		upstreamHosts = append(upstreamHosts, r.Host)
		mu.Unlock()
		// Echo the credential back, as a careless API might.
		_, _ = io.WriteString(w, "you sent "+r.Header.Get("Authorization"))
	}))
	upstream.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	proxy := egress.New(egress.Config{
		PublicKeys:    []ed25519.PublicKey{e.pub},
		Resolver:      resolver,
		UpstreamRoots: roots,
		Logger:        testLogger(t),
		Auditor:       egress.NewSlogAuditor(testLogger(t)),
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, upstream.Listener.Addr().String())
		},
	})
	t.Cleanup(func() { _ = proxy.Close() })
	proxySrv := httptest.NewServer(proxy)
	t.Cleanup(proxySrv.Close)

	// The client is what runs in the sandbox: it knows the placeholder, the
	// proxy credentials from HTTPS_PROXY, and trusts only the grant CA.
	sandboxRoots := x509.NewCertPool()
	sandboxRoots.AppendCertsFromPEM(caPEM)
	inSandbox := func(tok string) *http.Client {
		via, _ := url.Parse(proxySrv.URL)
		via.User = url.UserPassword(proxyURL.User.Username(), tok)
		return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			Proxy:           http.ProxyURL(via),
			TLSClientConfig: &tls.Config{RootCAs: sandboxRoots},
		}}
	}
	call := func(c *http.Client, target string) (int, string, error) {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+env["GH_TOKEN"])
		res, err := c.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body), nil
	}
	client := inSandbox(egressToken)
	t.Cleanup(client.CloseIdleConnections)
	status, body, err := call(client, "https://"+host+"/user")
	if err != nil || status != http.StatusOK {
		t.Fatalf("request through the proxy: %d %v", status, err)
	}
	mu.Lock()
	gotAuth := append([]string(nil), upstreamAuth...)
	mu.Unlock()
	if len(gotAuth) != 1 || gotAuth[0] != "Bearer "+realValue2 {
		t.Fatalf("upstream saw Authorization %q, want the real value", gotAuth)
	}
	if strings.Contains(body, realValue2) || !strings.Contains(body, sec.Placeholder) {
		t.Fatalf("the response was not scrubbed back to the placeholder: %q", body)
	}
	// An allowed host is reachable through the proxy, with the grant CA, but
	// no secret is ever sent to it: a placeholder headed there is refused
	// before anything leaves.
	plainCall := func(target string) (int, error) {
		res, err := client.Get(target)
		if err != nil {
			return 0, err
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode, nil
	}
	if status, err := plainCall("https://" + openHost + "/pkg"); err != nil || status != http.StatusOK {
		t.Fatalf("allowed host through the proxy: %d %v", status, err)
	}
	mu.Lock()
	reached := slices.Contains(upstreamHosts, openHost)
	before := len(upstreamAuth)
	mu.Unlock()
	if !reached {
		t.Fatal("the request to the allowed host did not reach the upstream")
	}
	if status, _, err := call(client, "https://"+openHost+"/pkg"); err == nil && status == http.StatusOK {
		t.Error("a placeholder was accepted on a host the secret is not for")
	}
	mu.Lock()
	for _, auth := range upstreamAuth[before:] {
		if strings.Contains(auth, realValue2) || strings.Contains(auth, sec.Placeholder) {
			t.Error("the allowed host received the credential")
		}
	}
	mu.Unlock()
	// A host that is not on the grant is refused by the proxy.
	if _, _, err := call(client, "https://elsewhere.test/"); err == nil {
		t.Error("a host outside the grant was reachable")
	}
	// A user token is not an egress token.
	if _, _, err := call(inSandbox(created.Token), "https://"+host+"/user"); err == nil {
		t.Error("a token without the egress scope was accepted by the proxy")
	}

	// --- Revocation --------------------------------------------------------
	if _, err := tn.secrets.DeleteSecret(ctx, connect.NewRequest(&farstarv1.DeleteSecretRequest{Name: "github"})); err != nil {
		t.Fatal(err)
	}
	grant, err = resolver.Resolve(ctx, who)
	if err != nil || len(grant.Secrets) != 0 {
		t.Fatalf("a deleted secret is still granted: %v", err)
	}
	client.CloseIdleConnections()
	if status, _, err := call(client, "https://"+host+"/user"); err == nil && status == http.StatusOK {
		t.Error("the host stayed reachable after its secret was deleted")
	}
	if status, err := plainCall("https://" + openHost + "/pkg"); err != nil || status != http.StatusOK {
		t.Errorf("the allowed host stopped working when a secret was deleted: %d %v", status, err)
	}
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.Resolve(ctx, who); !errors.Is(err, egress.ErrNoGrant) {
		t.Errorf("a deleted sandbox still has a grant: %v", err)
	}
	_, err = tn.secrets.DeleteSecret(ctx, connect.NewRequest(&farstarv1.DeleteSecretRequest{Name: "github"}))
	wantCode(t, err, connect.CodeNotFound)
}

func TestSecretsNeedEgressProxy(t *testing.T) {
	e := newEnv(t)
	bare := e.newServer(withoutEgress)
	api := httptest.NewServer(bare.Handler())
	t.Cleanup(api.Close)
	key, err := bare.CreateTenant(context.Background(), "no-egress")
	if err != nil {
		t.Fatal(err)
	}
	tn := e.clientsAt(api.URL, key)
	tn.connect("main", newBackend(t), 0)
	if _, err := tn.secrets.PutSecret(context.Background(), connect.NewRequest(&farstarv1.PutSecretRequest{Name: "s", Value: "v", Hosts: []string{"a.example.com"}})); err != nil {
		t.Fatal(err)
	}
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Secrets: []string{"s"}})
	wantCode(t, err, connect.CodeFailedPrecondition)
	// Without secrets the same control plane creates sandboxes fine.
	tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"})

	if _, err := bare.CreateTenant(context.Background(), "no-egress"); err == nil {
		t.Error("a duplicate tenant name was accepted")
	}
}
