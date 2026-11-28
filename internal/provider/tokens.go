package provider

import "context"

// TokenSource returns a current access token for a provider account whose
// credential is short-lived, such as an OAuth access token. The driver calls
// it before each request (it must be cheap when the token is still good) and
// again with the token the provider just rejected with 401, so the source
// can tell a stale token from a revoked grant. With rejected == "" it
// returns the token it holds.
//
// A source returns an *Error of KindAuth when the grant is gone and the
// account has to be connected again.
type TokenSource func(ctx context.Context, rejected string) (string, error)

// TokenFactory builds a driver that takes its access token from a source
// instead of from creds. The other keys of creds are read as usual.
type TokenFactory func(creds Credentials, tokens TokenSource) (Driver, error)

var tokenFactories = map[string]TokenFactory{}

// RegisterTokenFactory makes the named driver available with a TokenSource.
// A driver registers it next to Register when its provider issues
// short-lived tokens.
func RegisterTokenFactory(name string, f TokenFactory) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := tokenFactories[name]; dup {
		panic("provider: duplicate token factory " + name)
	}
	tokenFactories[name] = f
}

// SupportsTokenSource reports whether NewWithTokenSource works for name.
func SupportsTokenSource(name string) bool {
	mu.RLock()
	defer mu.RUnlock()
	_, ok := tokenFactories[name]
	return ok
}

// NewWithTokenSource builds the named driver with a TokenSource.
func NewWithTokenSource(name string, creds Credentials, tokens TokenSource) (Driver, error) {
	mu.RLock()
	f, ok := tokenFactories[name]
	mu.RUnlock()
	if !ok {
		return nil, Errorf(name, "new", KindUnsupported, "the provider does not take a token source")
	}
	if tokens == nil {
		return nil, Errorf(name, "new", KindInvalid, "a token source is required")
	}
	return f(creds, tokens)
}
