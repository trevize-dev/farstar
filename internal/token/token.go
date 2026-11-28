// Package token implements Farstar's signed sandbox tokens.
//
// A token is "fst1.<payload>.<signature>", where payload is base64url JSON
// claims and signature is an Ed25519 signature over "fst1.<payload>". The
// control plane signs tokens; relays and the egress proxy verify them with
// only the public key, so they keep working when the control plane is down.
package token

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const prefix = "fst1"

// Scopes a token can carry.
const (
	// ScopeAgent lets the in-sandbox agent register its tunnel with a relay.
	ScopeAgent = "agent"
	// ScopeExec allows running commands and terminals in the sandbox.
	ScopeExec = "exec"
	// ScopeFiles allows reading and writing files in the sandbox.
	ScopeFiles = "files"
	// ScopePorts allows reaching TCP ports and preview URLs of the sandbox.
	ScopePorts = "ports"
	// ScopeEgress identifies a sandbox to the egress secret proxy.
	ScopeEgress = "egress"
	// ScopeDesktop allows starting, stopping, watching and controlling the
	// sandbox's desktop.
	ScopeDesktop = "desktop"
	// ScopeDesktopView allows watching the sandbox's desktop without sending
	// it any input.
	ScopeDesktopView = "desktop:view"
)

// Claims is the signed content of a token.
type Claims struct {
	// Sandbox is the Farstar sandbox ID the token is bound to.
	Sandbox string `json:"sub"`
	// Tenant is the owning tenant ID.
	Tenant string `json:"tnt,omitempty"`
	// Scopes lists what the bearer may do.
	Scopes []string `json:"scp"`
	// Expires is a Unix timestamp in seconds.
	Expires int64 `json:"exp"`
}

// Has reports whether the claims include scope.
func (c Claims) Has(scope string) bool { return slices.Contains(c.Scopes, scope) }

var (
	// ErrMalformed means the token is not a well-formed Farstar token.
	ErrMalformed = errors.New("token: malformed")
	// ErrSignature means the signature does not match.
	ErrSignature = errors.New("token: bad signature")
	// ErrExpired means the token's expiry has passed.
	ErrExpired = errors.New("token: expired")
)

var b64 = base64.RawURLEncoding

// Sign returns a token for the claims.
func Sign(key ed25519.PrivateKey, c Claims) (string, error) {
	if c.Sandbox == "" {
		return "", errors.New("token: sandbox is required")
	}
	if c.Expires == 0 {
		return "", errors.New("token: expiry is required")
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	signed := prefix + "." + b64.EncodeToString(payload)
	return signed + "." + b64.EncodeToString(ed25519.Sign(key, []byte(signed))), nil
}

// Verify checks the signature and expiry and returns the claims.
func Verify(key ed25519.PublicKey, tok string, now time.Time) (Claims, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != prefix {
		return Claims{}, ErrMalformed
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	if !ed25519.Verify(key, []byte(parts[0]+"."+parts[1]), sig) {
		return Claims{}, ErrSignature
	}
	payload, err := b64.DecodeString(parts[1])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	var c Claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return Claims{}, ErrMalformed
	}
	if now.Unix() >= c.Expires {
		return Claims{}, ErrExpired
	}
	return c, nil
}

// EncodeKey returns the base64 form used for keys in configuration.
func EncodeKey(key []byte) string { return base64.StdEncoding.EncodeToString(key) }

// ParsePublicKey parses a base64 Ed25519 public key.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("token: public key must be 32 bytes, base64 encoded")
	}
	return ed25519.PublicKey(b), nil
}

// ParsePrivateKey parses a base64 Ed25519 private key seed.
func ParsePrivateKey(s string) (ed25519.PrivateKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != ed25519.SeedSize {
		return nil, errors.New("token: private key must be a 32-byte seed, base64 encoded")
	}
	return ed25519.NewKeyFromSeed(b), nil
}
