// Package egress is Farstar's egress secret proxy.
//
// Sandbox workloads send their outbound HTTPS through the proxy (HTTPS_PROXY
// and CONNECT) and only ever hold placeholders. For every tunnel the proxy
// authenticates the sandbox by its Farstar token, looks up the sandbox's
// grant, refuses hosts that are not on the grant's allowlist, terminates TLS
// with a leaf certificate signed by the grant's own CA, replaces
// placeholders with the real secrets in request headers, replaces real
// values with placeholders in what comes back, and writes an audit record.
// Real secrets never enter the sandbox.
//
// # Authentication
//
// A sandbox authenticates every proxy request with a Farstar token (package
// farstar.sh/farstar/internal/token) that carries token.ScopeEgress. The
// proxy verifies it with the Ed25519 public key alone. The token travels in
// the Proxy-Authorization header in either form:
//
//	Proxy-Authorization: Bearer <token>
//	Proxy-Authorization: Basic base64("<anything>:<token>")
//
// The Basic form is what every HTTP client sends for a proxy URL with
// credentials, so a sandbox needs no helper process:
//
//	HTTPS_PROXY=https://farstar:<token>@egress.example.com
//
// # Wiring
//
//	p := egress.New(egress.Config{
//		PublicKeys: []ed25519.PublicKey{verifyKey},
//		Resolver:   egress.NewCachedResolver(myResolver, 10*time.Second),
//	})
//	defer p.Close()
//	err := p.Serve(tls.NewListener(ln, tlsConfig))
//
// See README.md in this directory for the design, the threat model and its
// limits.
package egress
