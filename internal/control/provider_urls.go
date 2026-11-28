package control

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/provider"
)

// Tenants choose where some drivers send their API key: a self-hosted
// Daytona, an E2B-compatible service. Left unchecked, such an address could
// point the control plane at its own network (the cloud metadata service, a
// database, an internal admin API) and reflect what it answers back in error
// messages. These checks run where the control plane accepts and opens a
// connection. The drivers' own HTTP clients refuse redirects to another
// origin (provider.NewHTTPClient), so the key never follows a redirect off
// the address checked here.

// providerURLKeys are the credential keys that hold a base URL a driver sends
// credentials to.
var providerURLKeys = map[string][]string{
	"boat":    {"api_url"},
	"daytona": {"api_url"},
	"e2b":     {"api_url"},
}

// providerDomainKeys are the credential keys that hold a bare domain the
// driver builds API and sandbox host names under. For e2b the API is
// api.<domain> unless api_url is set.
var providerDomainKeys = map[string][]string{
	"e2b": {"domain"},
}

// providerAddrPolicy decides which provider addresses are acceptable.
type providerAddrPolicy struct {
	// allowPrivate permits loopback and private addresses and plain http
	// (FARSTAR_PROVIDER_ALLOW_PRIVATE; on in local mode).
	allowPrivate bool
	// lookup resolves names; nil means net.DefaultResolver.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// allowed applies the address policy. Link-local addresses (among them the
// 169.254.169.254 metadata service), multicast and unspecified addresses are
// always refused; loopback and private ranges only with allowPrivate.
func (p providerAddrPolicy) allowed(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsUnspecified() || a.IsMulticast() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() {
		return false
	}
	return p.allowPrivate || egress.PublicAddr(a)
}

// checkHost checks one host name or IP literal. With resolve, a name is
// looked up too and refused when any of its addresses is: the error then
// shows when the connection is saved. A failed lookup is not an error here
// (the provider may simply be unreachable from this replica right now).
func (p providerAddrPolicy) checkHost(ctx context.Context, key, host string, resolve bool) error {
	if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if !p.allowed(ip) {
			return fmt.Errorf("credential %s points at a private, loopback or link-local address, which this server does not allow", key)
		}
		return nil
	}
	if !provider.ValidHostname(host) {
		return fmt.Errorf("credential %s: %q is not a valid host name", key, host)
	}
	if !resolve {
		return nil
	}
	lookup := p.lookup
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := lookup(ctx, host)
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if !p.allowed(a) {
			return fmt.Errorf("credential %s: %s resolves to a private, loopback or link-local address, which this server does not allow", key, host)
		}
	}
	return nil
}

// checkBaseURL checks a base URL credential: https (plain http only when
// private addresses are allowed), a host, and no credentials, query or
// fragment that could change where the request really goes.
func (p providerAddrPolicy) checkBaseURL(ctx context.Context, key, raw string, resolve bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Opaque != "" {
		return fmt.Errorf("credential %s must be a URL such as https://api.example.com", key)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && p.allowPrivate:
	default:
		return fmt.Errorf("credential %s must use https", key)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(u.Path, "\\") {
		return fmt.Errorf("credential %s must not contain user info, a query, a fragment or a backslash", key)
	}
	return p.checkHost(ctx, key, u.Hostname(), resolve)
}

// check validates the address credentials of a connection. resolve is set
// when a tenant saves the connection; when an existing connection is opened
// only the syntax and IP literals are checked.
func (p providerAddrPolicy) check(ctx context.Context, providerName string, creds map[string]string, resolve bool) error {
	for _, key := range providerURLKeys[providerName] {
		if v := strings.TrimSpace(creds[key]); v != "" {
			if err := p.checkBaseURL(ctx, key, v, resolve); err != nil {
				return err
			}
		}
	}
	for _, key := range providerDomainKeys[providerName] {
		v := strings.TrimSpace(creds[key])
		if v == "" {
			continue
		}
		if err := p.checkHost(ctx, key, v, false); err != nil {
			return err
		}
		if _, isIP := netip.ParseAddr(strings.Trim(v, "[]")); isIP == nil {
			return fmt.Errorf("credential %s must be a domain name, not an IP address", key)
		}
		// The API lives at api.<domain> unless api_url says otherwise.
		if strings.TrimSpace(creds["api_url"]) == "" && resolve {
			if err := p.checkHost(ctx, key, "api."+v, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// providerPolicy is the server's provider address policy.
func (s *Server) providerPolicy() providerAddrPolicy {
	return providerAddrPolicy{allowPrivate: s.cfg.AllowPrivateProviderURLs, lookup: s.providerLookup}
}
