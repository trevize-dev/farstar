package relay

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Browser-facing helpers: cookies, origins and query strings.
//
// Preview hosts of different sandboxes share a parent domain, so unless the
// preview domain is on the Public Suffix List they are the same site. The
// relay therefore does not trust what a sibling host can do to a browser:
//   - on HTTPS its cookies carry the __Host- prefix, which a sibling cannot
//     set or shadow (no Domain attribute, Secure, Path=/);
//   - a cookie-authenticated WebSocket or state-changing request needs an
//     Origin of the request's own scheme and host;
//   - its cookies never reach a sandbox application, and a sandbox cannot
//     set them or set a cookie for a domain wider than its own host.

const hostPrefix = "__Host-"

// secureRequest reports whether the browser reached the relay over HTTPS,
// directly or through a TLS-terminating load balancer.
func secureRequest(req *http.Request) bool {
	if req.TLS != nil {
		return true
	}
	proto, _, _ := strings.Cut(req.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// previewCookieName is the preview cookie's name for the request: with the
// __Host- prefix on HTTPS. Only that name is accepted.
func previewCookieName(req *http.Request) string {
	if secureRequest(req) {
		return hostPrefix + previewCookie
	}
	return previewCookie
}

// desktopCookieName is the desktop cookie's name for a sandbox. On HTTPS it
// is a __Host- cookie, whose path must be "/", so the name carries the
// sandbox to keep the desktops of several sandboxes apart.
func desktopCookieName(req *http.Request, sandbox string) string {
	if secureRequest(req) {
		return hostPrefix + desktopCookie + "_" + sandbox
	}
	return desktopCookie
}

// desktopCookiePath is where the browser sends the desktop cookie.
func desktopCookiePath(req *http.Request, sandbox string) string {
	if secureRequest(req) {
		return "/"
	}
	return "/v1/sandboxes/" + sandbox + "/" + desktopStream + "/"
}

// isFarstarCookie reports whether a cookie name is one of the relay's.
func isFarstarCookie(name string) bool {
	name = strings.TrimPrefix(strings.TrimPrefix(name, hostPrefix), "__Secure-")
	return strings.HasPrefix(strings.ToLower(name), "farstar_")
}

// stripFarstarCookies removes the relay's cookies from an outgoing request.
// Every other cookie is kept exactly as the browser sent it, including ones
// Go's cookie parser would drop.
func stripFarstarCookies(h http.Header) {
	lines := h.Values("Cookie")
	if len(lines) == 0 {
		return
	}
	changed := false
	var out []string
	for _, line := range lines {
		var kept []string
		for _, part := range strings.Split(line, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			name, _, _ := strings.Cut(p, "=")
			if isFarstarCookie(strings.TrimSpace(name)) {
				changed = true
				continue
			}
			kept = append(kept, p)
		}
		if len(kept) > 0 {
			out = append(out, strings.Join(kept, "; "))
		}
	}
	if !changed {
		return
	}
	h.Del("Cookie")
	for _, v := range out {
		h.Add("Cookie", v)
	}
}

// filterSetCookie drops Set-Cookie headers of a response from inside the
// sandbox that name a relay cookie or set a Domain other than host itself:
// a parent domain would reach the relay and other sandboxes.
func filterSetCookie(h http.Header, host string) {
	vals := h.Values("Set-Cookie")
	if len(vals) == 0 {
		return
	}
	host = strings.ToLower(stripPort(host))
	var kept []string
	for _, v := range vals {
		if allowedSetCookie(v, host) {
			kept = append(kept, v)
		}
	}
	if len(kept) == len(vals) {
		return
	}
	h.Del("Set-Cookie")
	for _, v := range kept {
		h.Add("Set-Cookie", v)
	}
}

// allowedSetCookie parses a Set-Cookie value the lenient way browsers do.
func allowedSetCookie(v, host string) bool {
	parts := strings.Split(v, ";")
	name, _, hasEq := strings.Cut(parts[0], "=")
	if !hasEq {
		name = "" // a nameless cookie: the whole pair is its value
	}
	if isFarstarCookie(strings.TrimSpace(name)) {
		return false
	}
	for _, attr := range parts[1:] {
		k, val, _ := strings.Cut(attr, "=")
		if !strings.EqualFold(strings.TrimSpace(k), "domain") {
			continue
		}
		d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(val), "."))
		if d != "" && d != host {
			return false
		}
	}
	return true
}

func stripPort(host string) string {
	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.Contains(host[i:], "]") {
		return host[:i]
	}
	return host
}

// origin returns the request's own origin, "scheme://host", with the
// default port left out as browsers do.
func ownOrigin(req *http.Request) string {
	scheme, def := "http", ":80"
	if secureRequest(req) {
		scheme, def = "https", ":443"
	}
	return scheme + "://" + strings.ToLower(strings.TrimSuffix(req.Host, def))
}

// sameOrigin reports whether the request carries an Origin header naming
// the request's own scheme and host.
func sameOrigin(req *http.Request) bool {
	o := req.Header.Get("Origin")
	if o == "" || o == "null" {
		return false
	}
	u, err := url.Parse(o)
	if err != nil || u.Scheme == "" || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	def := ":80"
	if strings.EqualFold(u.Scheme, "https") {
		def = ":443"
	}
	return strings.ToLower(u.Scheme)+"://"+strings.ToLower(strings.TrimSuffix(u.Host, def)) == ownOrigin(req)
}

// sameSandboxOrigin reports whether the request's Origin is a preview host
// of the same sandbox on another port: same scheme, a "<port>-<sandbox>"
// first label, and the rest of the host equal to this request's.
func sameSandboxOrigin(req *http.Request, sandbox string) bool {
	u, err := url.Parse(req.Header.Get("Origin"))
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	own, err := url.Parse(ownOrigin(req))
	if err != nil || !strings.EqualFold(u.Scheme, own.Scheme) {
		return false
	}
	def := ":80"
	if own.Scheme == "https" {
		def = ":443"
	}
	label, rest, ok := strings.Cut(strings.ToLower(strings.TrimSuffix(u.Host, def)), ".")
	_, ownRest, ownOK := strings.Cut(own.Host, ".")
	if !ok || !ownOK || rest != ownRest {
		return false
	}
	port, id, ok := strings.Cut(label, "-")
	if !ok || id != sandbox {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

// isWebSocket reports whether the request asks to upgrade to a WebSocket.
func isWebSocket(req *http.Request) bool {
	for _, v := range req.Header.Values("Upgrade") {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), "websocket") {
				return true
			}
		}
	}
	return false
}

// cookieRequestAllowed decides whether a request authenticated by a cookie
// alone may go on. A browser attaches cookies by itself, also to requests a
// page on a sibling host starts, so a WebSocket and any state-changing
// method need an Origin of this very host; and any Origin present must be
// this one. Top-level navigation and subresource GETs carry no Origin.
func cookieRequestAllowed(req *http.Request) bool {
	if req.Header.Get("Origin") != "" {
		return sameOrigin(req)
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		return !isWebSocket(req)
	}
	return false
}

// dropQueryParam removes every name=value pair called name from a raw query
// and leaves the rest byte for byte, so parameters Go would re-encode or
// drop (bare flags, ";", unusual escapes) reach the target unchanged. A
// target that also splits on ";" never sees the parameter either: a pair
// whose ";"-separated part is called name is dropped whole.
func dropQueryParam(raw, name string) string {
	if raw == "" {
		return raw
	}
	parts := strings.Split(raw, "&")
	kept := parts[:0]
next:
	for _, p := range parts {
		for _, sub := range strings.Split(p, ";") {
			k, _, _ := strings.Cut(sub, "=")
			if uk, err := url.QueryUnescape(k); k == name || (err == nil && uk == name) {
				continue next
			}
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, "&")
}

// hasDotSegment reports whether a path has a "." or ".." segment.
func hasDotSegment(p string) bool {
	for _, s := range strings.Split(p, "/") {
		if s == "." || s == ".." {
			return true
		}
	}
	return false
}
