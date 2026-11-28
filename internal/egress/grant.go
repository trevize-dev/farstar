package egress

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// PlaceholderPrefix starts every placeholder. A sandbox holds placeholders
// in place of real secret values.
const PlaceholderPrefix = "fst_ph_"

// placeholderPattern matches one placeholder: the prefix plus 24 lowercase
// base32 characters.
var placeholderPattern = regexp.MustCompile(`fst_ph_[a-z2-7]{24}`)

var placeholderExact = regexp.MustCompile(`^fst_ph_[a-z2-7]{24}$`)

// NewPlaceholder returns a fresh random placeholder: PlaceholderPrefix plus
// 24 lowercase base32 characters (120 bits). The control plane creates one
// per secret per grant and hands it to the sandbox in place of the value.
func NewPlaceholder() string {
	var b [15]byte
	// crypto/rand.Read never fails (it aborts the program instead).
	_, _ = rand.Read(b[:])
	return PlaceholderPrefix + strings.ToLower(base32.StdEncoding.EncodeToString(b[:]))
}

// ValidPlaceholder reports whether ph has the placeholder format.
func ValidPlaceholder(ph string) bool { return placeholderExact.MatchString(ph) }

// Sandbox identifies the authenticated caller of the proxy. It is taken from
// the verified claims of a Farstar token, never from anything the sandbox
// can choose freely.
type Sandbox struct {
	// ID is the Farstar sandbox ID the token is bound to.
	ID string
	// Tenant is the owning tenant ID; empty when the token carries none.
	Tenant string
}

// ErrNoGrant is returned by a GrantResolver when the sandbox has no egress
// grant: it never had one, or it was revoked or has expired.
var ErrNoGrant = errors.New("egress: no grant for this sandbox")

// Refusal is returned by a GrantResolver to refuse a sandbox for a reason
// the sandbox's programs should see, such as a suspended account or a
// traffic allowance that is used up. The proxy answers with Status (on a
// CONNECT) or refuses the request inside a tunnel, and puts Code in the
// audit record and the error header.
type Refusal struct {
	// Code is a short machine-readable reason, such as "account_suspended"
	// or "traffic_limit".
	Code string
	// Status is the HTTP status of a refused CONNECT: 403 or 429.
	Status int
	// Reason is shown to the sandbox. It must not hold a secret.
	Reason string
}

func (r *Refusal) Error() string { return "egress: refused: " + r.Reason }

// GrantResolver turns an authenticated sandbox into its egress grant.
//
// The proxy calls Resolve once for every proxy request (CONNECT or plain
// HTTP) and again for every HTTP request inside an open tunnel, so a revoked
// or changed grant takes effect on the next request without waiting for
// connections to close. Implementations must therefore be fast and safe for
// concurrent use; wrap a slow one (a database) in NewCachedResolver.
//
// Resolve returns ErrNoGrant (possibly wrapped) when the sandbox has no
// grant; the proxy answers 403. Any other error means "could not tell": the
// proxy fails closed with 503 and forwards nothing.
//
// The returned grant is treated as read-only and may be shared between
// calls. Returning the same *Authority for the same CA across calls keeps
// its leaf-certificate cache warm.
type GrantResolver interface {
	Resolve(ctx context.Context, sandbox Sandbox) (*Grant, error)
}

// Grant is what one sandbox may do through the proxy. Secret values are real
// credentials: never log a Grant or put it in an error.
type Grant struct {
	// ID names the grant in audit records. Required.
	ID string
	// AllowedHosts are hosts the sandbox may reach through the proxy
	// without any secret being sent there: exact host names, or "*."
	// plus a domain for its strict subdomains. Hosts listed on a secret
	// are allowed as well and need not be repeated here.
	AllowedHosts []string
	// Secrets are the placeholder-to-secret mappings.
	Secrets []Secret
	// CA signs the leaf certificates the proxy presents to the sandbox.
	// Required. Its name constraints must cover every host of the grant.
	CA *Authority
}

// Secret is one credential of a grant.
type Secret struct {
	// Name labels the secret in audit records, usually its environment
	// variable name. It is not secret.
	Name string
	// Placeholder is the stand-in value the sandbox holds (see
	// NewPlaceholder). Unique within the grant.
	Placeholder string
	// Value is the real credential. It never reaches the sandbox.
	Value string
	// Hosts are the only hosts the value is sent to: exact host names or
	// "*." wildcards. A secret without hosts is never sent anywhere.
	Hosts []string
	// Header, when set, is the only place the placeholder is replaced:
	// one request header in one form, and the placeholder anywhere else
	// is refused. When nil the placeholder is replaced in any request
	// header value, including inside a decoded "Authorization: Basic"
	// credential.
	Header *HeaderRule
	// Version labels the value in audit records, such as "3" for the
	// third stored version. Optional; it is not secret.
	Version string
	// Retired are earlier values of the secret that are still scrubbed
	// from responses but never sent: after a rotation an upstream may
	// echo the old credential for a while. At most MaxRetired.
	Retired []string
	// Unavailable, when not empty, means the value could not be fetched
	// (from an external secret store) and Value is empty. A request that
	// carries the placeholder is refused with CodeSecretUnavailable and
	// this text as the reason; other secrets of the grant keep working.
	// It must not contain the value or anything a store returned.
	Unavailable string
}

// MaxRetired bounds Secret.Retired.
const MaxRetired = 4

// HeaderFormat is the form a secret takes inside its header.
type HeaderFormat string

// Header formats of a HeaderRule.
const (
	// HeaderBearer is "<Name>: Bearer <placeholder>".
	HeaderBearer HeaderFormat = "bearer"
	// HeaderBasic is "<Name>: Basic <placeholder>", or a Basic credential
	// whose decoded user:password holds the placeholder.
	HeaderBasic HeaderFormat = "basic"
	// HeaderRaw is "<Name>: <placeholder>", the whole value.
	HeaderRaw HeaderFormat = "raw"
)

// HeaderRule pins a secret to one request header.
type HeaderRule struct {
	// Name is the header name, compared case-insensitively.
	Name string
	// Format is the form of the value. HeaderBearer and HeaderBasic need
	// the Authorization header.
	Format HeaderFormat
}

// forbiddenRuleHeaders carry framing, routing, cookies or proxy credentials;
// a secret is never swapped into them by rule.
var forbiddenRuleHeaders = map[string]bool{
	"connection": true, "content-length": true, "content-type": true,
	"cookie": true, "host": true, "keep-alive": true,
	"proxy-authenticate": true, "proxy-authorization": true,
	"proxy-connection": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true,
}

// Validate checks a header rule on its own, for control planes that accept
// rules from users. Grant.Validate checks every rule of a grant.
func (r *HeaderRule) Validate() error { return r.validate() }

func (r *HeaderRule) validate() error {
	if r.Name == "" || len(r.Name) > 64 {
		return errors.New("header name must be 1-64 characters")
	}
	for i := 0; i < len(r.Name); i++ {
		c := r.Name[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && (c != '-' || i == 0) {
			return errors.New("header name must be letters, digits and dashes")
		}
	}
	if forbiddenRuleHeaders[strings.ToLower(r.Name)] {
		return errors.New("header name is a framing or proxy header")
	}
	switch r.Format {
	case HeaderRaw:
	case HeaderBearer, HeaderBasic:
		if !strings.EqualFold(r.Name, "Authorization") {
			return errors.New("header formats bearer and basic need the Authorization header")
		}
	default:
		return errors.New("header format must be bearer, basic or raw")
	}
	return nil
}

// Validate checks a grant. The proxy validates every grant a resolver
// returns and refuses to use an invalid one, so resolvers do not have to
// call it; control planes can use it to reject bad input early. Error
// messages name fields and secret names, never values.
func (g *Grant) Validate() error {
	if g.ID == "" {
		return errors.New("egress: grant ID is empty")
	}
	if g.CA == nil {
		return errors.New("egress: grant has no CA")
	}
	for i, h := range g.AllowedHosts {
		if err := ValidateHostPattern(h); err != nil {
			return fmt.Errorf("egress: allowedHosts[%d] %w", i, err)
		}
	}
	seen := map[string]bool{}
	for i := range g.Secrets {
		s := &g.Secrets[i]
		if s.Name == "" || len(s.Name) > 255 {
			return fmt.Errorf("egress: secrets[%d] name must be 1-255 characters", i)
		}
		if !ValidPlaceholder(s.Placeholder) {
			return fmt.Errorf("egress: secret %q: placeholder has the wrong format", s.Name)
		}
		if seen[s.Placeholder] {
			return fmt.Errorf("egress: secret %q: placeholder is not unique in the grant", s.Name)
		}
		seen[s.Placeholder] = true
		switch {
		case s.Unavailable != "":
			if s.Value != "" {
				return fmt.Errorf("egress: secret %q: an unavailable secret has no value", s.Name)
			}
			if len(s.Unavailable) > 256 || strings.ContainsAny(s.Unavailable, "\r\n\x00") {
				return fmt.Errorf("egress: secret %q: the unavailable reason must be one line of at most 256 bytes", s.Name)
			}
		case s.Value == "" || len(s.Value) > 64*1024:
			return fmt.Errorf("egress: secret %q: value must be 1-65536 bytes", s.Name)
		case strings.ContainsAny(s.Value, "\r\n\x00"):
			return fmt.Errorf("egress: secret %q: value must not contain CR, LF or NUL", s.Name)
		}
		if len(s.Retired) > MaxRetired {
			return fmt.Errorf("egress: secret %q: more than %d retired values", s.Name, MaxRetired)
		}
		for _, old := range s.Retired {
			if old == "" || len(old) > 64*1024 {
				return fmt.Errorf("egress: secret %q: a retired value must be 1-65536 bytes", s.Name)
			}
		}
		if len(s.Version) > 64 {
			return fmt.Errorf("egress: secret %q: version label is longer than 64 bytes", s.Name)
		}
		for j, h := range s.Hosts {
			if err := ValidateHostPattern(h); err != nil {
				return fmt.Errorf("egress: secret %q hosts[%d] %w", s.Name, j, err)
			}
		}
		if s.Header != nil {
			if err := s.Header.validate(); err != nil {
				return fmt.Errorf("egress: secret %q: %w", s.Name, err)
			}
		}
	}
	return nil
}

// AllowsHost reports whether the sandbox may reach host through the proxy:
// it matches AllowedHosts or the hosts of some secret.
func (g *Grant) AllowsHost(host string) bool {
	for _, p := range g.AllowedHosts {
		if HostMatches(p, host) {
			return true
		}
	}
	for _, s := range g.Secrets {
		if s.allows(host) {
			return true
		}
	}
	return false
}

// Hosts returns every host pattern of the grant, AllowedHosts first, without
// duplicates. It is the list to hand to GenerateCA and to the sandbox.
func (g *Grant) Hosts() []string {
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		h = normalizeHost(h)
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, h := range g.AllowedHosts {
		add(h)
	}
	for _, s := range g.Secrets {
		for _, h := range s.Hosts {
			add(h)
		}
	}
	return out
}

func (g *Grant) secretByPlaceholder(ph string) (Secret, bool) {
	for _, s := range g.Secrets {
		if s.Placeholder == ph {
			return s, true
		}
	}
	return Secret{}, false
}

func (s Secret) allows(host string) bool {
	for _, p := range s.Hosts {
		if HostMatches(p, host) {
			return true
		}
	}
	return false
}

// normalizeHost lowercases a host name and drops one trailing dot.
func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// HostMatches reports whether host is covered by pattern: an exact host
// name, or "*." plus a domain, which covers strict subdomains only
// ("*.example.com" matches api.example.com, not example.com). Matching is
// case-insensitive and ignores one trailing dot.
func HostMatches(pattern, host string) bool {
	pattern = normalizeHost(pattern)
	host = normalizeHost(host)
	if pattern == "" || host == "" {
		return false
	}
	if base, ok := strings.CutPrefix(pattern, "*."); ok {
		return strings.HasSuffix(host, "."+base) && len(host) > len(base)+1
	}
	return host == pattern
}

// ValidateHostPattern checks one host entry of a grant: a DNS name or "*."
// plus one, without scheme, port or path. IP addresses are refused: the
// proxy only issues certificates for names.
func ValidateHostPattern(pattern string) error {
	name := strings.TrimPrefix(strings.ToLower(pattern), "*.")
	if name == "" || strings.ContainsAny(name, "*/:?#@[] ") {
		return errors.New("must be a host name or *.<domain>, without scheme, port or path")
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return errors.New("must be a host name, not an IP address")
	}
	if len(name) > 253 {
		return errors.New("is longer than 253 characters")
	}
	for _, label := range strings.Split(name, ".") {
		if !validLabel(label) {
			return errors.New("has an invalid DNS label")
		}
	}
	return nil
}

func validLabel(label string) bool {
	if label == "" || len(label) > 63 {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_':
		case c == '-' && i != 0 && i != len(label)-1:
		default:
			return false
		}
	}
	return true
}
