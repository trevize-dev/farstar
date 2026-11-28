// Package secretstore reads secret values from external secret stores, such
// as HashiCorp Vault, so a Farstar secret can refer to a value that lives
// elsewhere instead of holding it.
//
// A driver is registered per kind ("vault"). The control plane opens a
// store from its stored configuration and credentials and reads values when
// an egress grant is resolved; values are only ever kept in memory.
//
// Store addresses are chosen by tenants, so every driver talks to its store
// through NewHTTPClient: no redirects, and loopback, private and link-local
// addresses refused unless the operator allows private networks. Errors a
// driver returns are shown to the tenant and must be short and sanitized:
// never a store's response body, a token or a value. Use the Error type.
package secretstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Ref names one value in a store.
type Ref struct {
	// Path is the secret's path in the store, such as "app/github".
	Path string
	// Key is the field of the secret that holds the value.
	Key string
	// Version pins a version of the secret; zero means the latest.
	Version int
}

// Value is one value read from a store.
type Value struct {
	// Data is the secret value. Never log it.
	Data string
	// Version is the store's version of the secret, for audit records;
	// empty when the store has none.
	Version string
}

// Store reads values from one configured store. Implementations must be
// safe for concurrent use.
type Store interface {
	// Read returns the value at ref.
	Read(ctx context.Context, ref Ref) (Value, error)
	// Test checks that the store is reachable and the credentials are
	// accepted. With a non-nil ref it also checks that the value can be
	// read; the value itself is discarded.
	Test(ctx context.Context, ref *Ref) error
}

// Options are the operator's settings, the same for every tenant's store.
type Options struct {
	// AllowPrivate permits store addresses on loopback, private and
	// carrier-grade NAT networks, and plain http:// for them. Link-local
	// addresses (cloud metadata) stay blocked. Off by default, because on
	// a shared deployment a tenant could otherwise point a store at the
	// server's own network.
	AllowPrivate bool
}

// Factory opens a store of one kind. config is the kind's non-secret
// configuration and credentials its secret part, both JSON as stored.
type Factory func(config, credentials []byte, opts Options) (Store, error)

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register makes a kind available. Drivers call it from init; registering a
// kind twice replaces the earlier factory (tests use that).
func Register(kind string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	factories[kind] = f
}

// Kinds lists the registered kinds, sorted.
func Kinds() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(factories))
	for k := range factories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Open opens a store of the given kind.
func Open(kind string, config, credentials []byte, opts Options) (Store, error) {
	mu.RLock()
	f := factories[kind]
	mu.RUnlock()
	if f == nil {
		return nil, &Error{Code: CodeConfig, Msg: fmt.Sprintf("unknown secret store kind %q", kind)}
	}
	return f(config, credentials, opts)
}

// Codes of Error.
const (
	// CodeConfig: the store configuration is invalid.
	CodeConfig = "config"
	// CodeUnreachable: the store could not be reached (network, TLS,
	// timeout, blocked address, unexpected status).
	CodeUnreachable = "unreachable"
	// CodeAuth: the store refused the credentials.
	CodeAuth = "auth"
	// CodeDenied: the credentials may not read the path.
	CodeDenied = "denied"
	// CodeNotFound: no secret at the path, no such key or version.
	CodeNotFound = "not_found"
	// CodeInvalid: the value is not a string usable in a request header.
	CodeInvalid = "invalid_value"
)

// Error is a store failure with a sanitized message, safe to show the
// tenant. It never holds a response body, token or value.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// CodeOf returns the code of an *Error in err's chain, or CodeUnreachable.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return CodeUnreachable
}

// Message returns the sanitized message of an *Error in err's chain, or a
// generic one: errors that are not *Error may carry details from the
// network layer that the tenant should not see.
func Message(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Msg
	}
	return "the secret store could not be reached"
}
