package egress

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// problem is a reason not to forward a request.
type problem struct {
	code   string
	reason string
}

// swapResult describes what swapHeaders did. It never holds values.
type swapResult struct {
	// Swapped lists the names of secrets substituted, sorted.
	Swapped []string
	// Versions are the version labels of Swapped, in the same order.
	Versions []string
	// Basic is true when a substitution happened inside a decoded
	// "Authorization: Basic" credential.
	Basic bool
}

// checkHeaders finds placeholders in request headers that cannot be swapped
// for host: placeholders of this grant whose hosts do not cover host,
// placeholders of a secret with a header rule outside its one header and form, and
// placeholders the grant does not know (made up, or another grant's).
func checkHeaders(h http.Header, host string, g *Grant) *problem {
	var wrongHost, wrongHeader, unavailable []string
	unknown := false
	for name, values := range h {
		for _, v := range values {
			for _, text := range headerTexts(v) {
				for _, ph := range placeholderPattern.FindAllString(text, -1) {
					s, ok := g.secretByPlaceholder(ph)
					switch {
					case !ok:
						unknown = true
					case !s.allows(host):
						wrongHost = append(wrongHost, s.Name)
					case s.Unavailable != "":
						unavailable = append(unavailable, s.Name)
					case s.Header != nil && !ruleMatches(s.Header, name, v, ph):
						wrongHeader = append(wrongHeader, s.Name)
					}
				}
			}
		}
	}
	if unknown {
		return &problem{CodeUnknownPlaceholder, "the request carries a fst_ph_ placeholder that was not issued to this sandbox"}
	}
	if len(wrongHost) > 0 {
		sort.Strings(wrongHost)
		return &problem{CodePlaceholderWrongHost, "the placeholder for " + strings.Join(dedupe(wrongHost), ", ") + " may not be sent to " + host}
	}
	if len(unavailable) > 0 {
		sort.Strings(unavailable)
		names := dedupe(unavailable)
		return &problem{CodeSecretUnavailable, "the value of " + strings.Join(names, ", ") + " is unavailable: " + unavailableReason(names, g)}
	}
	if len(wrongHeader) > 0 {
		sort.Strings(wrongHeader)
		names := dedupe(wrongHeader)
		return &problem{CodePlaceholderWrongHeader, "the placeholder for " + strings.Join(names, ", ") + " is only replaced in " + describeRules(names, g)}
	}
	return nil
}

// unavailableReason joins the Unavailable texts of the named secrets.
func unavailableReason(names []string, g *Grant) string {
	var parts []string
	for _, s := range g.Secrets {
		if s.Unavailable != "" && slices.Contains(names, s.Name) {
			parts = append(parts, s.Unavailable)
		}
	}
	sort.Strings(parts)
	return strings.Join(dedupe(parts), "; ")
}

// describeRules names the configured header form of each secret, e.g.
// "Authorization: Bearer <placeholder>".
func describeRules(names []string, g *Grant) string {
	var parts []string
	for _, s := range g.Secrets {
		if s.Header == nil || !slices.Contains(names, s.Name) {
			continue
		}
		switch s.Header.Format {
		case HeaderBearer:
			parts = append(parts, s.Header.Name+": Bearer <placeholder>")
		case HeaderBasic:
			parts = append(parts, s.Header.Name+": Basic <placeholder>")
		default:
			parts = append(parts, s.Header.Name+": <placeholder>")
		}
	}
	sort.Strings(parts)
	return strings.Join(dedupe(parts), ", ")
}

// ruleMatches reports whether header name carrying value v is the rule's
// one header and form for placeholder ph:
//   - bearer: "Bearer <ph>" (scheme case-insensitive), nothing else;
//   - basic: "Basic <ph>", or a Basic credential whose decoded
//     user:password holds ph;
//   - raw: exactly "<ph>" (surrounding spaces allowed).
func ruleMatches(rule *HeaderRule, name, v, ph string) bool {
	if !strings.EqualFold(name, rule.Name) {
		return false
	}
	value := strings.TrimSpace(v)
	switch rule.Format {
	case HeaderRaw:
		return value == ph
	case HeaderBearer:
		scheme, token, ok := strings.Cut(value, " ")
		return ok && strings.EqualFold(scheme, "Bearer") && strings.TrimSpace(token) == ph
	case HeaderBasic:
		scheme, token, ok := strings.Cut(value, " ")
		if !ok || !strings.EqualFold(scheme, "Basic") {
			return false
		}
		if strings.TrimSpace(token) == ph {
			return true
		}
		decoded, ok := decodeBasic(value)
		return ok && strings.Contains(decoded, ph)
	}
	return false
}

// checkQuery refuses a placeholder in the URL query, where it is never
// swapped: query strings end up in upstream logs.
func checkQuery(u *url.URL) *problem {
	texts := []string{u.RawQuery}
	if dec, err := url.QueryUnescape(u.RawQuery); err == nil {
		texts = append(texts, dec)
	}
	for _, t := range texts {
		if strings.Contains(t, PlaceholderPrefix) && placeholderPattern.MatchString(t) {
			return &problem{CodePlaceholderInQuery, "placeholders are only replaced in request headers, not in the URL query"}
		}
	}
	return nil
}

// swapHeaders replaces, in place, every placeholder of a secret whose hosts
// cover host with the real value. A secret without a header rule is a
// literal substring replace in every header value, and also inside decoded
// "Authorization: Basic" (and Proxy-Authorization) credentials. A ruled
// secret is only replaced in its one header and form (see ruleMatches);
// checkHeaders has already refused it anywhere else. Names, request line
// and body are never touched.
func swapHeaders(h http.Header, host string, g *Grant) swapResult {
	var applicable, ruled []Secret
	for _, s := range g.Secrets {
		switch {
		case !s.allows(host), s.Unavailable != "":
		case s.Header != nil:
			ruled = append(ruled, s)
		default:
			applicable = append(applicable, s)
		}
	}
	swapped := map[string]bool{}
	basic := false
	for name, values := range h {
		isAuth := strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Proxy-Authorization")
		for i, v := range values {
			if isAuth {
				if nv, names, ok := swapBasic(v, applicable); ok {
					values[i] = nv
					for _, n := range names {
						swapped[n] = true
					}
					basic = true
					continue
				}
			}
			for _, s := range applicable {
				if strings.Contains(v, s.Placeholder) {
					v = strings.ReplaceAll(v, s.Placeholder, s.Value)
					swapped[s.Name] = true
				}
			}
			values[i] = v
		}
	}
	for name, values := range h {
		for i, v := range values {
			for _, s := range ruled {
				if nv, ok := swapRule(s, name, v); ok {
					v = nv
					values[i] = nv
					swapped[s.Name] = true
					if s.Header.Format == HeaderBasic {
						basic = true
					}
				}
			}
		}
	}
	res := swapResult{Basic: basic, Swapped: []string{}}
	for n := range swapped {
		res.Swapped = append(res.Swapped, n)
	}
	sort.Strings(res.Swapped)
	for _, n := range res.Swapped {
		v := ""
		for _, s := range g.Secrets {
			if s.Name == n {
				v = s.Version
				break
			}
		}
		res.Versions = append(res.Versions, v)
	}
	return res
}

// swapRule replaces a secret with a header rule's placeholder in v when header name and
// v are its configured form; ok=false leaves v alone.
func swapRule(s Secret, name, v string) (string, bool) {
	if !ruleMatches(s.Header, name, v, s.Placeholder) {
		return "", false
	}
	value := strings.TrimSpace(v)
	switch s.Header.Format {
	case HeaderRaw:
		return s.Value, true
	case HeaderBearer:
		scheme, _, _ := strings.Cut(value, " ")
		return scheme + " " + s.Value, true
	default: // basic
		scheme, token, _ := strings.Cut(value, " ")
		if strings.TrimSpace(token) == s.Placeholder {
			return scheme + " " + s.Value, true
		}
		decoded, _ := decodeBasic(value)
		decoded = strings.ReplaceAll(decoded, s.Placeholder, s.Value)
		return scheme + " " + base64.StdEncoding.EncodeToString([]byte(decoded)), true
	}
}

func dedupe(sorted []string) []string {
	out := sorted[:0]
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// headerTexts returns the header value plus, when it is a Basic credential,
// its decoded form.
func headerTexts(v string) []string {
	if decoded, ok := decodeBasic(v); ok {
		return []string{v, decoded}
	}
	return []string{v}
}

func decodeBasic(v string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(v), " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return "", false
	}
	return string(raw), true
}

// swapBasic substitutes placeholders inside a decoded Basic credential. It
// returns ok=false when v is not a Basic credential or carries none of the
// applicable placeholders, so the caller falls back to literal replacement.
func swapBasic(v string, applicable []Secret) (string, []string, bool) {
	decoded, ok := decodeBasic(v)
	if !ok {
		return "", nil, false
	}
	var names []string
	for _, s := range applicable {
		if strings.Contains(decoded, s.Placeholder) {
			decoded = strings.ReplaceAll(decoded, s.Placeholder, s.Value)
			names = append(names, s.Name)
		}
	}
	if len(names) == 0 {
		return "", nil, false
	}
	scheme, _, _ := strings.Cut(strings.TrimSpace(v), " ")
	return scheme + " " + base64.StdEncoding.EncodeToString([]byte(decoded)), names, true
}

// scrubHeaders replaces real values with their placeholders in response
// header names and values, in place.
func scrubHeaders(h http.Header, secrets []Secret) {
	var renamed []string
	for name, values := range h {
		for i, v := range values {
			values[i] = scrubString(v, secrets)
		}
		if scrubName(name, secrets) != name {
			renamed = append(renamed, name)
		}
	}
	for _, name := range renamed {
		values := h[name]
		delete(h, name)
		// Append: another header may already have the scrubbed name.
		to := scrubName(name, secrets)
		h[to] = append(h[to], values...)
	}
}

// scrubName scrubs a header name. Names are canonicalized (or lowercased
// over HTTP/2) on the way in, so values are matched without case.
func scrubName(name string, secrets []Secret) string {
	lower := strings.ToLower(name)
	out := scrubText(lower, scrubValues(secrets, true))
	if out == lower {
		return name
	}
	return http.CanonicalHeaderKey(out)
}

// scrubTrailer scrubs a response trailer map (names and values); nil is
// fine.
func scrubTrailer(t http.Header, secrets []Secret) {
	if t != nil {
		scrubHeaders(t, secrets)
	}
}

// scrubString replaces every value (current and retired) of secrets in v.
// Longer values win over values they contain, and overlapping values are
// replaced together, so no part of a longer value survives.
func scrubString(v string, secrets []Secret) string {
	return scrubText(v, scrubValues(secrets, false))
}

// decodableEncodings are the response codings the proxy can decode to scrub.
var decodableEncodings = map[string]bool{"gzip": true, "x-gzip": true, "deflate": true, "identity": true}

// qZero reports whether coding parameters carry q=0 ("not acceptable").
func qZero(params string) bool {
	for _, p := range strings.Split(params, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err == nil && q == 0
	}
	return false
}

// filterAcceptEncoding restricts Accept-Encoding to codings the proxy can
// decode (gzip, deflate, identity), so response bodies stay scrubbable.
func filterAcceptEncoding(h http.Header) {
	values := h.Values("Accept-Encoding")
	if len(values) == 0 {
		return
	}
	var kept []string
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			coding, params, _ := strings.Cut(part, ";")
			if decodableEncodings[strings.ToLower(strings.TrimSpace(coding))] && !qZero(params) {
				kept = append(kept, part)
			}
		}
	}
	if len(kept) == 0 {
		h.Set("Accept-Encoding", "identity")
		return
	}
	h.Set("Accept-Encoding", strings.Join(kept, ", "))
}
