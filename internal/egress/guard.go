package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// DialFunc dials an upstream address ("host:port").
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// ErrBlockedAddress is returned (wrapped) by the default dialer when every
// address of an upstream is non-public.
var ErrBlockedAddress = errors.New("egress: upstream address is not public")

// blockedPrefixes complement netip.Addr's own classification.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, incl. broadcast
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64, may embed private IPv4
	netip.MustParsePrefix("64:ff9b:1::/48"),  // local-use NAT64
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("2002::/16"),       // 6to4, may embed private IPv4
	netip.MustParsePrefix("100::/64"),        // discard-only
	netip.MustParsePrefix("2001::/23"),       // IETF protocol assignments (Teredo etc.)
	netip.MustParsePrefix("::/96"),           // IPv4-compatible (deprecated), embeds IPv4
	netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated (SIIT), embeds IPv4
	netip.MustParsePrefix("192.88.99.0/24"),  // 6to4 relay anycast (deprecated)
	netip.MustParsePrefix("fec0::/10"),       // site-local (deprecated)
	netip.MustParsePrefix("3fff::/20"),       // documentation
	netip.MustParsePrefix("5f00::/16"),       // SRv6 SIDs
}

// maxDialAddrs bounds how many addresses of one name the guarded dialer
// tries, so a name with many records cannot hold a request for long.
const maxDialAddrs = 4

// blockedAddr reports whether addr must not be dialed: loopback, private
// (RFC 1918 and fc00::/7), link-local (including the 169.254.169.254
// metadata address), multicast, unspecified and reserved ranges.
func blockedAddr(addr netip.Addr) bool {
	// A zone names an interface: only link-local addresses have one, and
	// netip.Prefix.Contains never matches a zoned address.
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// PublicAddr reports whether addr is a public unicast address, the only
// kind the proxy dials. Other packages that dial tenant-chosen addresses
// (external secret stores) use it for the same guard.
func PublicAddr(addr netip.Addr) bool { return !blockedAddr(addr) }

// lookupFunc resolves a host name to addresses.
type lookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)

// guardedDialer dials upstreams while refusing non-public addresses, so a
// grant host that points at the proxy's own network (by mistake or by DNS
// rebinding) cannot be used to reach it.
type guardedDialer struct {
	// lookup resolves names; nil means net.DefaultResolver.
	lookup lookupFunc
	// timeout bounds each connection attempt; zero means 15 seconds.
	timeout time.Duration
}

// DialContext dials addr ("host:port"). Names are resolved first and only
// public addresses are dialed; the socket's final address is checked again
// just before connecting.
func (d *guardedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	timeout := d.timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	// The timeout bounds the whole dial, lookup and every attempt.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	nd := &net.Dialer{KeepAlive: 30 * time.Second, Control: guardControl}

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
		addrs, err = lookup(ctx, host)
		if err != nil {
			return nil, err
		}
	}
	var allowed []netip.Addr
	for _, a := range addrs {
		if !blockedAddr(a) {
			allowed = append(allowed, a.Unmap())
		}
	}
	if len(allowed) == 0 {
		return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("%s: %w", host, ErrBlockedAddress)}
	}
	if len(allowed) > maxDialAddrs {
		allowed = allowed[:maxDialAddrs]
	}
	var lastErr error
	for _, a := range allowed {
		c, err := nd.DialContext(ctx, network, net.JoinHostPort(a.String(), port))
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

// guardControl refuses a socket about to connect to a blocked address.
func guardControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%s: %w", address, ErrBlockedAddress)
	}
	if blockedAddr(ap.Addr()) {
		return fmt.Errorf("%s: %w", ap.Addr(), ErrBlockedAddress)
	}
	return nil
}
