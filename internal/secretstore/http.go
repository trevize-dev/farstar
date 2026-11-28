package secretstore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"farstar.sh/farstar/internal/egress"
)

// ErrBlockedAddress is returned (wrapped) when a store address resolves only
// to addresses the operator's policy refuses.
var ErrBlockedAddress = errors.New("secretstore: address is not allowed")

// allowedAddr applies the address policy. Link-local (including the
// 169.254.169.254 metadata service), multicast and unspecified addresses
// are always refused; loopback and private ranges only with AllowPrivate.
func allowedAddr(a netip.Addr, allowPrivate bool) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsUnspecified() || a.IsMulticast() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() {
		return false
	}
	if allowPrivate {
		return true
	}
	return egress.PublicAddr(a)
}

// ValidateURL checks a tenant-supplied store address: http(s), a host, no
// credentials, query or fragment. Plain http is only accepted with
// AllowPrivate, since it sends the store token in the clear. An IP literal
// is checked against the address policy here so the tenant gets the error
// when saving the store, not on first use; names are checked when dialing,
// on every connection, so DNS changes cannot bypass the policy.
func ValidateURL(raw string, opts Options) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, &Error{Code: CodeConfig, Msg: "the store address must be a URL such as https://vault.example.com:8200"}
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && opts.AllowPrivate:
	case u.Scheme == "http":
		return nil, &Error{Code: CodeConfig, Msg: "the store address must use https"}
	default:
		return nil, &Error{Code: CodeConfig, Msg: "the store address must use https"}
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return nil, &Error{Code: CodeConfig, Msg: "the store address must not contain credentials, a query or a fragment"}
	}
	if ip, err := netip.ParseAddr(strings.Trim(u.Hostname(), "[]")); err == nil && !allowedAddr(ip, opts.AllowPrivate) {
		return nil, &Error{Code: CodeConfig, Msg: "the store address is on a private or internal network, which this server does not allow"}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// HTTPOptions configure NewHTTPClient.
type HTTPOptions struct {
	Options
	// CACert, when set, is a PEM bundle of extra roots for the store's
	// certificate, added to the system roots.
	CACert string
	// Timeout bounds each request; zero means 10 seconds.
	Timeout time.Duration
	// lookup replaces DNS in tests.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// NewHTTPClient returns the client a driver must use to talk to a store:
// redirects are not followed, every connection is checked against the
// address policy (after DNS, and again on the socket), and the response
// header size is capped.
func NewHTTPClient(o HTTPOptions) (*http.Client, error) {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if o.CACert != "" && !roots.AppendCertsFromPEM([]byte(o.CACert)) {
		return nil, &Error{Code: CodeConfig, Msg: "the CA certificate is not valid PEM"}
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	d := &guardDialer{allowPrivate: o.AllowPrivate, lookup: o.lookup, timeout: timeout}
	tr := &http.Transport{
		DialContext:            d.DialContext,
		TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    timeout,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: 64 << 10,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        90 * time.Second,
		ForceAttemptHTTP2:      true,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		// A redirect could send the token to another host, or point at
		// an address the dial guard would refuse by name but not by the
		// redirect's own check. Stores are not expected to redirect.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// guardDialer resolves names itself and dials only allowed addresses.
type guardDialer struct {
	allowPrivate bool
	lookup       func(ctx context.Context, host string) ([]netip.Addr, error)
	timeout      time.Duration
}

func (d *guardDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip}
	} else {
		lookup := d.lookup
		if lookup == nil {
			lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			}
		}
		if addrs, err = lookup(ctx, host); err != nil {
			return nil, err
		}
	}
	nd := &net.Dialer{Timeout: d.timeout, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !allowedAddr(ap.Addr(), d.allowPrivate) {
			return fmt.Errorf("%s: %w", address, ErrBlockedAddress)
		}
		return nil
	}}
	var lastErr error = fmt.Errorf("%s: %w", host, ErrBlockedAddress)
	for _, a := range addrs {
		if !allowedAddr(a, d.allowPrivate) {
			continue
		}
		c, err := nd.DialContext(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// TransportError turns a client error into a sanitized *Error. The network
// layer's own message may name internal addresses; only its class is kept.
func TransportError(store string, err error) error {
	var cverr *tls.CertificateVerificationError
	var uerr x509.UnknownAuthorityError
	var herr x509.HostnameError
	switch {
	case errors.Is(err, ErrBlockedAddress):
		return &Error{Code: CodeUnreachable, Msg: store + ": the address is on a private or internal network, which this server does not allow"}
	case errors.As(err, &cverr), errors.As(err, &uerr), errors.As(err, &herr):
		return &Error{Code: CodeUnreachable, Msg: store + ": the TLS certificate is not trusted (set a CA certificate?)"}
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		return &Error{Code: CodeUnreachable, Msg: store + ": timed out"}
	}
	return &Error{Code: CodeUnreachable, Msg: store + ": could not be reached"}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
