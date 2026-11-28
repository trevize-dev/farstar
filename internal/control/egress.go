package control

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/secretstore"
)

// egressUser is the user name of the proxy credentials. The proxy ignores
// it; the token is the password.
const egressUser = "farstar"

// egressProxyURL is the proxy URL a sandbox uses: the configured egress
// address with the egress-scope token as Basic proxy credentials. This is the
// one place that knows how a sandbox authenticates to the proxy.
func (s *Server) egressProxyURL(egressToken string) string {
	u := url.URL{Scheme: s.egressURL.Scheme, Host: s.egressURL.Host, User: url.UserPassword(egressUser, egressToken)}
	return u.String()
}

// egressEnvNames are the variables egressEnv sets. A create request with
// secrets may not set them itself.
var egressEnvNames = []string{
	"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY",
	"SSL_CERT_FILE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO", "REQUESTS_CA_BUNDLE", "AWS_CA_BUNDLE", "PIP_CERT",
	"NODE_EXTRA_CA_CERTS", "DENO_CERT",
}

// egressEnv is the environment that sends a sandbox's HTTPS through the
// egress proxy and makes its clients trust the grant CA.
//
// Proxy. Only HTTPS is proxied (the proxy never forwards plain HTTP), so only
// HTTPS_PROXY is set, in both spellings because curl reads the lowercase one.
// The relay is excluded so the agent's tunnel does not go through the proxy.
// NODE_USE_ENV_PROXY makes Node's fetch and https honour the variables.
//
// Trust. The proxy presents certificates from the grant CA, and clients fall
// in two groups:
//
//   - Clients whose setting replaces their roots get bundlePath, which is the
//     image's system roots plus the grant CA: OpenSSL, Go, Ruby and Python's
//     ssl module, and with it httpx (SSL_CERT_FILE); curl (CURL_CA_BUNDLE);
//     git (GIT_SSL_CAINFO); Python requests (REQUESTS_CA_BUNDLE); the AWS CLI
//     and SDKs (AWS_CA_BUNDLE); pip (PIP_CERT).
//   - Clients whose setting adds to their built-in roots get caPath, the
//     grant CA alone: Node (NODE_EXTRA_CA_CERTS) and Deno (DENO_CERT).
//
// With these variables every HTTPS request of a well-behaved client goes to
// the proxy, which refuses hosts that are not on the grant. Only the hosts in
// NO_PROXY are reached directly.
func (s *Server) egressEnv(egressToken string) map[string]string {
	proxy := s.egressProxyURL(egressToken)
	noProxy := "localhost,127.0.0.1,::1," + s.relayURL.Hostname()
	return map[string]string{
		"HTTPS_PROXY":         proxy,
		"https_proxy":         proxy,
		"NO_PROXY":            noProxy,
		"no_proxy":            noProxy,
		"NODE_USE_ENV_PROXY":  "1",
		"SSL_CERT_FILE":       bundlePath,
		"CURL_CA_BUNDLE":      bundlePath,
		"GIT_SSL_CAINFO":      bundlePath,
		"REQUESTS_CA_BUNDLE":  bundlePath,
		"AWS_CA_BUNDLE":       bundlePath,
		"PIP_CERT":            bundlePath,
		"NODE_EXTRA_CA_CERTS": caPath,
		"DENO_CERT":           caPath,
	}
}

// grantCABind binds a sealed grant CA key to its sandbox.
func grantCABind(sandboxID string) string { return "grant-ca:" + sandboxID }

// secretBind binds a sealed secret value to its secret.
func secretBind(tenant, name string) string { return "secret:" + tenant + ":" + name }

// authorityCache keeps the parsed CA of recently resolved grants, so the
// proxy gets the same *egress.Authority (and its leaf-certificate cache) on
// every request of a sandbox. It is only a cache.
type authorityCache struct {
	mu      sync.Mutex
	entries map[string]cachedAuthority
}

type cachedAuthority struct {
	cert      string
	authority *egress.Authority
}

const maxCachedAuthorities = 4096

func (c *authorityCache) get(sandboxID, cert string) *egress.Authority {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[sandboxID]; ok && e.cert == cert {
		return e.authority
	}
	return nil
}

func (c *authorityCache) put(sandboxID, cert string, a *egress.Authority) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= maxCachedAuthorities {
		clear(c.entries)
	}
	c.entries[sandboxID] = cachedAuthority{cert: cert, authority: a}
}

// EgressResolver returns the egress proxy's view of the control plane's
// grants. Resolve returns egress.ErrNoGrant for a sandbox that was created
// without secrets and allowed hosts, does not exist, or is stopped, failed or
// deleted; any other error means the grant could not be read and the proxy
// fails closed. That check is what ends an egress token's usefulness: the
// token itself is issued for the whole life of its sandbox.
//
// Every Resolve reads the database, so revoking (deleting the sandbox or a
// secret) takes effect at once; wrap it in egress.NewCachedResolver to trade
// that for fewer queries.
func (s *Server) EgressResolver() egress.GrantResolver { return grantResolver{s} }

type grantResolver struct{ s *Server }

// Resolve implements egress.GrantResolver.
func (r grantResolver) Resolve(ctx context.Context, sandbox egress.Sandbox) (*egress.Grant, error) {
	s := r.s
	row, err := s.store.sandboxGrant(ctx, sandbox.ID)
	if errors.Is(err, errNotFound) {
		return nil, egress.ErrNoGrant
	}
	if err != nil {
		return nil, fmt.Errorf("control: read egress grant: %w", err)
	}
	// A token names its tenant; one that names another tenant is not for
	// this sandbox.
	if sandbox.Tenant != "" && sandbox.Tenant != row.TenantID {
		return nil, egress.ErrNoGrant
	}
	// A suspended tenant, one being deleted, or one over its egress
	// traffic allowance is refused with a reason the sandbox sees.
	if s.gate != nil {
		if rf := s.gate.check(ctx, row.TenantID, TrafficEgress); rf != nil {
			return nil, egressRefusal(rf)
		}
	}

	ca := s.authorities.get(sandbox.ID, row.CACert)
	if ca == nil {
		key, err := s.box.open(row.CAKey, grantCABind(sandbox.ID))
		if err != nil {
			return nil, err
		}
		if ca, err = egress.ParseAuthority([]byte(row.CACert), key); err != nil {
			return nil, fmt.Errorf("control: egress grant CA of sandbox %s: %w", sandbox.ID, err)
		}
		s.authorities.put(sandbox.ID, row.CACert, ca)
	}

	g := &egress.Grant{ID: sandbox.ID, CA: ca, AllowedHosts: row.AllowedHosts}
	var stores map[string]storeRow
	for i := range row.Secrets {
		sec := &row.Secrets[i]
		es := egress.Secret{Name: sec.Name, Placeholder: sec.Placeholder, Hosts: sec.Hosts, Header: headerRule(sec)}
		if sec.isRef() {
			if stores == nil {
				if stores, err = s.grantStores(ctx, row); err != nil {
					return nil, err
				}
			}
			s.resolveRef(ctx, &es, sec, stores)
			g.Secrets = append(g.Secrets, es)
			continue
		}
		bind := secretBind(sec.TenantID, sec.Name)
		value, err := s.box.open(sec.Value, bind)
		if err != nil {
			return nil, err
		}
		es.Value, es.Version = string(value), strconv.Itoa(int(sec.Version))
		// The previous version, during the grace period after a rotation:
		// scrubbed from responses, never sent.
		if len(sec.PreviousValue) > 0 {
			if prev, err := s.box.open(sec.PreviousValue, bind); err == nil && string(prev) != es.Value {
				es.Retired = []string{string(prev)}
			}
		}
		g.Secrets = append(g.Secrets, es)
	}
	return g, nil
}

// grantStores reads the secret stores the grant's references use.
func (s *Server) grantStores(ctx context.Context, row grantRow) (map[string]storeRow, error) {
	var ids []string
	for _, sec := range row.Secrets {
		if sec.isRef() && !slices.Contains(ids, sec.StoreID) {
			ids = append(ids, sec.StoreID)
		}
	}
	stores, err := s.store.storesByID(ctx, row.TenantID, ids)
	if err != nil {
		return nil, fmt.Errorf("control: read secret stores: %w", err)
	}
	return stores, nil
}

// resolveRef fills in a referenced secret's value from its store. It fails
// closed for this secret alone: when the store cannot be read and no fresh
// cached value is left, the secret is marked unavailable, the proxy refuses
// requests that carry its placeholder, and the grant's other secrets keep
// working. The reason shown is the driver's sanitized message.
func (s *Server) resolveRef(ctx context.Context, es *egress.Secret, sec *secretRow, stores map[string]storeRow) {
	st, ok := stores[sec.StoreID]
	if !ok {
		es.Unavailable = "its secret store was deleted"
		return
	}
	v, err := s.refs.get(ctx, st, secretstore.Ref{Path: sec.RefPath, Key: sec.RefKey, Version: int(sec.RefVersion)},
		func() ([]byte, error) { return s.box.open(st.Credentials, storeBind(st.ID)) })
	if err != nil {
		reason := "secret store " + st.Name + ": " + secretstore.Message(err)
		if len(reason) > 200 {
			reason = reason[:200]
		}
		es.Unavailable = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return ' '
			}
			return r
		}, reason)
		s.log.Warn("secret store read failed", "store", st.Name, "secret", sec.Name, "code", secretstore.CodeOf(err))
		return
	}
	es.Value, es.Retired = v.value, v.retired
	es.Version = "store:" + v.version
}
