package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// maxRedirects is how many same-origin redirects a driver client follows.
const maxRedirects = 5

// ErrCrossOriginRedirect is returned when a provider answers with a
// redirect to another scheme, host or port.
var ErrCrossOriginRedirect = errors.New("redirect to another origin refused")

// CheckSameOriginRedirect is an http.Client CheckRedirect for driver clients.
// Drivers send credentials in their own headers (API keys, access tokens),
// which net/http copies to every redirect target. So a redirect is only
// followed when it stays on the origin of the first request; anything else
// fails the call, and no credential leaves that origin.
func CheckSameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errors.New("too many redirects")
	}
	if !sameOrigin(req.URL, via[0].URL) {
		return ErrCrossOriginRedirect
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// NewHTTPClient returns a client for provider APIs over transport (nil means
// a clone of http.DefaultTransport) that refuses cross-origin redirects. It
// has no overall timeout: callers bound each call with its context.
//
// With transport nil, every connection is also checked when it is dialled
// (see GuardPrivateAddresses), so a provider host name that resolves to a
// loopback or private address at call time is refused even though it
// passed the checks made when the connection was saved.
func NewHTTPClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		if t, ok := http.DefaultTransport.(*http.Transport); ok {
			t = t.Clone()
			t.DialContext = guardedDialContext(proxyHosts())
			transport = t
		}
	}
	return &http.Client{Transport: transport, CheckRedirect: CheckSameOriginRedirect}
}

// guardPrivate is set by GuardPrivateAddresses.
var guardPrivate atomic.Bool

// GuardPrivateAddresses makes driver HTTP clients from NewHTTPClient refuse
// to connect to loopback, private and unspecified addresses (on) or allow
// them (off, the default, for local setups and tests). Link-local addresses,
// such as a cloud metadata service, are always refused. The server turns the
// guard on unless FARSTAR_PROVIDER_ALLOW_PRIVATE is set.
func GuardPrivateAddresses(on bool) { guardPrivate.Store(on) }

// ErrPrivateAddress is returned when a dial is refused by the guard.
var ErrPrivateAddress = errors.New("provider address is not public")

// checkDialIP applies the guard to the address being dialled.
func checkDialIP(ip net.IP) error {
	if ip == nil {
		return nil
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("%w: %s is link-local", ErrPrivateAddress, ip)
	}
	if guardPrivate.Load() && (ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast()) {
		return fmt.Errorf("%w: %s is loopback or private (set FARSTAR_PROVIDER_ALLOW_PRIVATE to allow)", ErrPrivateAddress, ip)
	}
	return nil
}

// guardedDialContext dials like net.Dialer but checks every resolved
// address before connecting. A configured HTTP(S) proxy is exempt: the
// proxy, not this process, connects to the provider.
func guardedDialContext(exempt map[string]bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	plain := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	guarded := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			return checkDialIP(net.ParseIP(host))
		},
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if exempt[strings.ToLower(addr)] {
			return plain.DialContext(ctx, network, addr)
		}
		return guarded.DialContext(ctx, network, addr)
	}
}

// proxyHosts returns the host:port of the proxies configured in the
// environment, which the dial guard leaves alone.
func proxyHosts() map[string]bool {
	out := map[string]bool{}
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		raw := os.Getenv(name)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			continue
		}
		port := u.Port()
		if port == "" {
			port = "80"
			if u.Scheme == "https" {
				port = "443"
			}
		}
		out[strings.ToLower(net.JoinHostPort(u.Hostname(), port))] = true
	}
	return out
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidHostname reports whether s is a plain DNS host name: dot-separated
// labels of letters, digits and inner hyphens, with no port, userinfo, path
// or other URL syntax. Upper case is accepted.
func ValidHostname(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.ToLower(s), ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}
