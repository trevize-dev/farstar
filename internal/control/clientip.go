package control

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// The client address of a request, for the sign-in rate limit and the audit
// trail. Behind a load balancer the socket address is the balancer's, so an
// operator can name the header the balancer puts the client's address in.
// Such a header is trusted only when configured: anyone can send it, so a
// server that is also reachable without the proxy must not trust it.

// clientIPFunc returns how to find the client address of a request.
//
// With no header, it is the socket address. With X-Forwarded-For (or
// Forwarded-For, X-Real-IP style headers that hold a list), each trusted
// proxy appends the address it received the request from, so the client is
// the entry hops from the right: entries further left were written by the
// client itself and are ignored. Any other header (Fly-Client-IP,
// CF-Connecting-IP, True-Client-IP, X-Real-IP) is expected to hold one
// address set by the proxy, which replaces whatever the client sent. A
// header that is missing or does not hold an address falls back to the
// socket address.
func clientIPFunc(header string, hops int) (func(r *http.Request) string, error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return socketIP, nil
	}
	if strings.ContainsAny(header, " :\t,") {
		return nil, fmt.Errorf("control: the trusted proxy header %q is not a header name", header)
	}
	if hops < 0 || hops > 16 {
		return nil, fmt.Errorf("control: the trusted proxy hop count must be 1-16, got %d", hops)
	}
	if hops == 0 {
		hops = 1
	}
	canonical := http.CanonicalHeaderKey(header)
	if canonical == "X-Forwarded-For" {
		return func(r *http.Request) string {
			var entries []string
			for _, v := range r.Header.Values(canonical) {
				for _, e := range strings.Split(v, ",") {
					entries = append(entries, strings.TrimSpace(e))
				}
			}
			if len(entries) < hops {
				return socketIP(r)
			}
			if ip, ok := parseIP(entries[len(entries)-hops]); ok {
				return ip
			}
			return socketIP(r)
		}, nil
	}
	return func(r *http.Request) string {
		vs := r.Header.Values(canonical)
		if len(vs) != 1 {
			// Missing, or sent twice: not one value the proxy set.
			return socketIP(r)
		}
		if ip, ok := parseIP(strings.TrimSpace(vs[0])); ok {
			return ip
		}
		return socketIP(r)
	}, nil
}

// parseIP accepts an address, optionally with a port or in brackets.
func parseIP(v string) (string, bool) {
	if a, err := netip.ParseAddr(v); err == nil {
		return a.Unmap().String(), true
	}
	if ap, err := netip.ParseAddrPort(v); err == nil {
		return ap.Addr().Unmap().String(), true
	}
	if a, err := netip.ParseAddr(strings.Trim(v, "[]")); err == nil {
		return a.Unmap().String(), true
	}
	return "", false
}

// socketIP is the address the request came from.
func socketIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
