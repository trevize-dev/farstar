package egress

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

const (
	leafValidity = 7 * 24 * time.Hour
	leafRenewal  = 24 * time.Hour
	// maxLeavesPerAuthority bounds the leaf cache of one grant. A wildcard
	// host can make the set of names unbounded.
	maxLeavesPerAuthority = 256
)

// CAOrganization is the subject organization of CAs made by GenerateCA.
const CAOrganization = "Farstar egress grant CA"

// ErrNotPermitted is returned by Authority.Leaf for a name outside the CA's
// name constraints.
var ErrNotPermitted = errors.New("egress: host is outside the grant CA's name constraints")

// ErrCAExpired is returned by Authority.Leaf when the CA is not valid now:
// a leaf it signed would not verify.
var ErrCAExpired = errors.New("egress: the grant CA is not currently valid")

// Authority is one grant's certificate authority. The proxy uses it to sign
// the leaf certificates it presents to the sandbox when it terminates TLS;
// the sandbox trusts the CA certificate (and nothing else of the proxy).
//
// The CA must carry critical X.509 name constraints, so even a leaked CA key
// can only vouch for the hosts of its grant. An Authority is safe for
// concurrent use and caches the leaves it issues.
type Authority struct {
	cert    *x509.Certificate
	key     crypto.Signer
	leafKey *ecdsa.PrivateKey
	now     func() time.Time

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
}

// ParseAuthority parses a grant CA from PEM. The certificate must be a
// currently valid CA with the keyCertSign usage and critical, non-empty DNS
// name constraints; the key must be the ECDSA P-256 key of the certificate,
// as PKCS#8 ("PRIVATE KEY") or SEC 1 ("EC PRIVATE KEY"). Errors never
// include key material.
func ParseAuthority(certPEM, keyPEM []byte) (*Authority, error) {
	return parseAuthority(certPEM, keyPEM, time.Now)
}

func parseAuthority(certPEM, keyPEM []byte, now func() time.Time) (*Authority, error) {
	cb, _ := pem.Decode(certPEM)
	if cb == nil || cb.Type != "CERTIFICATE" {
		return nil, errors.New("egress: CA certificate is not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, errors.New("egress: CA certificate does not parse as X.509")
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, errors.New("egress: CA certificate is not a CA")
	}
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, errors.New("egress: CA certificate lacks the keyCertSign key usage")
	}
	if !cert.PermittedDNSDomainsCritical || len(cert.PermittedDNSDomains) == 0 {
		return nil, errors.New("egress: CA certificate lacks critical DNS name constraints")
	}
	for _, d := range cert.PermittedDNSDomains {
		// An empty constraint permits every name.
		if strings.Trim(d, ".") == "" {
			return nil, errors.New("egress: CA certificate has an empty permitted DNS name constraint")
		}
	}
	t := now()
	if t.Before(cert.NotBefore) || t.After(cert.NotAfter) {
		return nil, errors.New("egress: CA certificate is not currently valid")
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, errors.New("egress: CA key is not PEM")
	}
	key, err := parseECKey(kb)
	if err != nil {
		return nil, err
	}
	if key.Curve != elliptic.P256() {
		return nil, errors.New("egress: CA key is not a P-256 key")
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(key.Public()) {
		return nil, errors.New("egress: CA key does not match the CA certificate")
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("egress: generate leaf key: %w", err)
	}
	return &Authority{
		cert:    cert,
		key:     key,
		leafKey: leafKey,
		now:     now,
		leaves:  map[string]*tls.Certificate{},
	}, nil
}

func parseECKey(b *pem.Block) (*ecdsa.PrivateKey, error) {
	switch b.Type {
	case "EC PRIVATE KEY":
		k, err := x509.ParseECPrivateKey(b.Bytes)
		if err != nil {
			return nil, errors.New("egress: CA key is not a valid EC private key")
		}
		return k, nil
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(b.Bytes)
		if err != nil {
			return nil, errors.New("egress: CA key is not a valid PKCS#8 private key")
		}
		k, ok := parsed.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("egress: CA key is not an ECDSA key")
		}
		return k, nil
	default:
		return nil, errors.New("egress: CA key has an unsupported PEM type")
	}
}

// GenerateCA creates a grant CA for the given host patterns and returns its
// certificate and PKCS#8 key as PEM: ECDSA P-256, self-signed, CA:true with
// path length 0, keyCertSign and cRLSign, and critical name constraints
// permitting one DNS subtree per pattern ("*.example.com" and "example.com"
// both become the subtree "example.com", which covers the name and all of
// its subdomains).
//
// The control plane calls it once per grant, stores the key where only the
// proxy's resolver can read it, and installs the certificate in the sandbox.
func GenerateCA(hostPatterns []string, validity time.Duration) (certPEM, keyPEM []byte, err error) {
	var permitted []string
	seen := map[string]bool{}
	for _, h := range hostPatterns {
		if err := ValidateHostPattern(h); err != nil {
			return nil, nil, fmt.Errorf("egress: host %w", err)
		}
		d := strings.TrimPrefix(normalizeHost(h), "*.")
		if !seen[d] {
			seen[d] = true
			permitted = append(permitted, d)
		}
	}
	if len(permitted) == 0 {
		return nil, nil, errors.New("egress: a grant CA needs at least one host")
	}
	if validity <= 0 {
		return nil, nil, errors.New("egress: CA validity must be positive")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:                serial,
		Subject:                     pkix.Name{Organization: []string{CAOrganization}},
		NotBefore:                   now.Add(-time.Hour),
		NotAfter:                    now.Add(validity),
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLen:                  0,
		MaxPathLenZero:              true,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         permitted,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// Certificate returns the CA certificate.
func (a *Authority) Certificate() *x509.Certificate { return a.cert }

// CertPEM returns the CA certificate as PEM: the file a sandbox must trust.
func (a *Authority) CertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.cert.Raw})
}

// Pool returns a certificate pool holding only this CA.
func (a *Authority) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(a.cert)
	return p
}

// Permits reports whether the CA's name constraints allow host, following
// RFC 5280: a constraint "example.com" covers example.com and every
// subdomain, ".example.com" only subdomains.
func (a *Authority) Permits(host string) bool {
	host = normalizeHost(host)
	if host == "" {
		return false
	}
	for _, ex := range a.cert.ExcludedDNSDomains {
		if domainMatches(ex, host) {
			return false
		}
	}
	for _, p := range a.cert.PermittedDNSDomains {
		if domainMatches(p, host) {
			return true
		}
	}
	return false
}

func domainMatches(constraint, host string) bool {
	c := strings.ToLower(constraint)
	if c == "" {
		return true
	}
	if strings.HasPrefix(c, ".") {
		return strings.HasSuffix(host, c)
	}
	return host == c || strings.HasSuffix(host, "."+c)
}

// Leaf returns a server certificate for host signed by this CA, from the
// cache when a fresh one is there. It returns ErrNotPermitted for a name the
// CA's constraints do not cover.
func (a *Authority) Leaf(host string) (*tls.Certificate, error) {
	host = normalizeHost(host)
	// Only concrete names: never a wildcard leaf.
	if !validHostName(host) || !a.Permits(host) {
		return nil, ErrNotPermitted
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if now.Before(a.cert.NotBefore) || !now.Before(a.cert.NotAfter) {
		return nil, ErrCAExpired
	}
	if c, ok := a.leaves[host]; ok && now.Before(c.Leaf.NotAfter) {
		// Renew a day early, unless the leaf already ends with the CA: a
		// new one could not last longer.
		if now.Add(leafRenewal).Before(c.Leaf.NotAfter) || !c.Leaf.NotAfter.Before(a.cert.NotAfter) {
			return c, nil
		}
	}
	notAfter := now.Add(leafValidity)
	if notAfter.After(a.cert.NotAfter) {
		notAfter = a.cert.NotAfter
	}
	notBefore := now.Add(-time.Hour)
	if notBefore.Before(a.cert.NotBefore) {
		notBefore = a.cert.NotBefore
	}
	// RFC 5280 limits the common name to 64 characters; clients use the
	// SAN anyway.
	var subject pkix.Name
	if len(host) <= 64 {
		subject.CommonName = host
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, fmt.Errorf("egress: leaf serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      subject,
		DNSNames:     []string{host},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &a.leafKey.PublicKey, a.key)
	if err != nil {
		return nil, fmt.Errorf("egress: sign leaf: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("egress: parse leaf: %w", err)
	}
	if len(a.leaves) >= maxLeavesPerAuthority {
		for k := range a.leaves {
			delete(a.leaves, k)
			break
		}
	}
	c := &tls.Certificate{Certificate: [][]byte{der, a.cert.Raw}, PrivateKey: a.leafKey, Leaf: leaf}
	a.leaves[host] = c
	return c, nil
}

func randomSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}
