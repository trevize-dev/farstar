// Package keyring seals values stored in the database under a set of
// versioned encryption keys, so the key can be rotated without downtime.
//
// One key is the primary and seals every new value; the others only open
// values sealed under them earlier. Every ciphertext names the key that
// sealed it, so an operator can see which keys are still in use and remove
// one once nothing refers to it any more.
//
// # Ciphertext formats
//
// Format 2 (keyed), written for every key that has an ID of its own:
//
//	0x02 | len(id) (1 byte) | id (ASCII) | body
//
// Format 1 (legacy), written before key IDs existed, and still written when
// the only key is the legacy FARSTAR_ENCRYPTION_KEY so an older release can
// read what a newer one wrote:
//
//	0x01 | body
//
// The body is what the key's Cipher produced; for AES-256-GCM that is the
// 12-byte nonce followed by the sealed data and tag. The additional
// authenticated data is the caller's binding (it names the row the value
// belongs to, so a ciphertext copied onto another row does not open). In
// format 2 the header is authenticated too, so a ciphertext whose key ID
// was rewritten does not open under any key.
package keyring

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const (
	formatLegacy byte = 1
	formatKeyed  byte = 2
)

// LegacyID names the single key of FARSTAR_ENCRYPTION_KEY, and every value
// sealed in format 1. It cannot be used as the ID of a keyed entry.
const LegacyID = "legacy"

// Errors returned by Open and KeyID. Messages never contain key material or
// plaintext.
var (
	// ErrFormat means the value is not in a known sealed format.
	ErrFormat = errors.New("keyring: stored value is not in a known encrypted format")
	// ErrUnknownKey means the value names a key that is not configured.
	ErrUnknownKey = errors.New("keyring: stored value was sealed with a key that is not configured")
	// ErrDecrypt means the key is configured but the value does not open:
	// it was tampered with, bound to another row, or the key is wrong.
	ErrDecrypt = errors.New("keyring: stored value does not decrypt with the configured key")
)

// Cipher is one encryption key. AESKey is the local implementation; a key
// held in a KMS would implement the same two calls. Encrypt must produce a
// self-contained body (nonce included) that Decrypt reverses with the same
// aad.
type Cipher interface {
	Encrypt(plaintext, aad []byte) ([]byte, error)
	Decrypt(body, aad []byte) ([]byte, error)
}

// aesKey is AES-256-GCM with a random 96-bit nonce per value.
type aesKey struct{ aead cipher.AEAD }

// NewAESKey returns the AES-256-GCM Cipher for a 32-byte key.
func NewAESKey(raw []byte) (Cipher, error) {
	if len(raw) != 32 {
		return nil, fmt.Errorf("keyring: an encryption key must be 32 bytes, got %d", len(raw))
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return aesKey{aead: aead}, nil
}

func (k aesKey) Encrypt(plaintext, aad []byte) ([]byte, error) {
	n := k.aead.NonceSize()
	out := make([]byte, n, n+len(plaintext)+k.aead.Overhead())
	// crypto/rand.Read never fails (it aborts the program instead).
	_, _ = rand.Read(out)
	return k.aead.Seal(out, out[:n], plaintext, aad), nil
}

func (k aesKey) Decrypt(body, aad []byte) ([]byte, error) {
	n := k.aead.NonceSize()
	if len(body) < n+k.aead.Overhead() {
		return nil, ErrFormat
	}
	return k.aead.Open(nil, body[:n], body[n:], aad)
}

// Key is a Cipher with its ID.
type Key struct {
	ID     string
	Cipher Cipher
}

// Keyring holds the primary key and every key that may still open stored
// values. It is safe for concurrent use and immutable after construction.
type Keyring struct {
	primary Key
	keys    map[string]Cipher // by ID, primary included
	order   []string          // IDs in configuration order, primary first
	legacy  Cipher            // opens format 1; nil when not configured
}

// ValidID reports whether id can name a key: 1-64 characters of A-Z, a-z,
// 0-9, '.', '-' and '_', such as "default" or "k2026". The separators of
// FARSTAR_ENCRYPTION_KEYS (',' and ':') are left out.
func ValidID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// New returns a keyring whose primary is keys[0]; the other keys only open.
// legacy, when not nil, opens format-1 values; when keys is empty it is the
// primary as well, under LegacyID, and new values are then written in
// format 1.
func New(keys []Key, legacy Cipher) (*Keyring, error) {
	r := &Keyring{keys: map[string]Cipher{}, legacy: legacy}
	for i, k := range keys {
		if !ValidID(k.ID) {
			return nil, fmt.Errorf("keyring: key %d: ID %q must be 1-64 characters of A-Z, a-z, 0-9, '.', '-' and '_'", i+1, k.ID)
		}
		if k.ID == LegacyID {
			return nil, fmt.Errorf("keyring: key ID %q is reserved for FARSTAR_ENCRYPTION_KEY", LegacyID)
		}
		if k.Cipher == nil {
			return nil, fmt.Errorf("keyring: key %q has no cipher", k.ID)
		}
		if _, dup := r.keys[k.ID]; dup {
			return nil, fmt.Errorf("keyring: key ID %q is listed twice", k.ID)
		}
		r.keys[k.ID] = k.Cipher
		r.order = append(r.order, k.ID)
	}
	switch {
	case len(keys) > 0:
		r.primary = keys[0]
	case legacy != nil:
		r.primary = Key{ID: LegacyID, Cipher: legacy}
	default:
		return nil, errors.New("keyring: no encryption key is configured")
	}
	if legacy != nil {
		r.keys[LegacyID] = legacy
		r.order = append(r.order, LegacyID)
	}
	return r, nil
}

// Parse builds a keyring from the two settings: keys is
// FARSTAR_ENCRYPTION_KEYS, comma-separated "id:base64key" entries with the
// primary first; legacy is FARSTAR_ENCRYPTION_KEY, one base64 key. Either
// may be empty, not both.
func Parse(keys, legacy string) (*Keyring, error) {
	var list []Key
	for i, entry := range strings.Split(keys, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, b64, ok := strings.Cut(entry, ":")
		if !ok {
			return nil, fmt.Errorf("FARSTAR_ENCRYPTION_KEYS: entry %d must be id:base64key", i+1)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if err != nil {
			return nil, fmt.Errorf("FARSTAR_ENCRYPTION_KEYS: key %q is not valid base64", strings.TrimSpace(id))
		}
		c, err := NewAESKey(raw)
		if err != nil {
			return nil, fmt.Errorf("FARSTAR_ENCRYPTION_KEYS: key %q must be 32 bytes", strings.TrimSpace(id))
		}
		list = append(list, Key{ID: strings.TrimSpace(id), Cipher: c})
	}
	var legacyKey Cipher
	if legacy = strings.TrimSpace(legacy); legacy != "" {
		raw, err := base64.StdEncoding.DecodeString(legacy)
		if err != nil || len(raw) != 32 {
			return nil, errors.New("FARSTAR_ENCRYPTION_KEY must be 32 bytes, base64 encoded")
		}
		if legacyKey, err = NewAESKey(raw); err != nil {
			return nil, err
		}
	}
	if len(list) == 0 && legacyKey == nil {
		return nil, errors.New("FARSTAR_ENCRYPTION_KEYS or FARSTAR_ENCRYPTION_KEY is required")
	}
	return New(list, legacyKey)
}

// Format names the encoding of a stored value, for reports.
func Format(sealed []byte) string {
	switch {
	case len(sealed) > 0 && sealed[0] == formatLegacy:
		return "legacy"
	case len(sealed) > 0 && sealed[0] == formatKeyed:
		return "keyed"
	}
	return "unknown"
}

// FromLegacyKey is a keyring with one key in the legacy role, the
// configuration of every release before keyed formats existed.
func FromLegacyKey(raw []byte) (*Keyring, error) {
	c, err := NewAESKey(raw)
	if err != nil {
		return nil, err
	}
	return New(nil, c)
}

// PrimaryID is the ID of the key that seals new values.
func (r *Keyring) PrimaryID() string { return r.primary.ID }

// IDs lists the configured key IDs, primary first.
func (r *Keyring) IDs() []string { return append([]string(nil), r.order...) }

// PrimaryHeader is the prefix every value sealed by Seal starts with. A
// stored value without this prefix was sealed under another key and is due
// for re-sealing; callers use it to select such rows in SQL.
func (r *Keyring) PrimaryHeader() []byte {
	if r.primary.ID == LegacyID {
		return []byte{formatLegacy}
	}
	return keyedHeader(r.primary.ID)
}

func keyedHeader(id string) []byte {
	h := make([]byte, 0, 2+len(id))
	h = append(h, formatKeyed, byte(len(id)))
	return append(h, id...)
}

// Seal encrypts plaintext under the primary key. bind names the row the
// value belongs to and is authenticated.
func (r *Keyring) Seal(plaintext []byte, bind string) ([]byte, error) {
	header := r.PrimaryHeader()
	aad := []byte(bind)
	if header[0] == formatKeyed {
		aad = append(append([]byte(nil), header...), bind...)
	}
	body, err := r.primary.Cipher.Encrypt(plaintext, aad)
	if err != nil {
		return nil, fmt.Errorf("keyring: seal with key %q: %w", r.primary.ID, err)
	}
	return append(header, body...), nil
}

// Open reverses Seal for a value sealed under any configured key, or in the
// legacy format under the legacy key. A legacy value is also tried against
// every keyed entry when no legacy key is configured, so an operator may
// move the old key into FARSTAR_ENCRYPTION_KEYS under an ID of its choice.
func (r *Keyring) Open(sealed []byte, bind string) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, ErrFormat
	}
	switch sealed[0] {
	case formatLegacy:
		body := sealed[1:]
		if r.legacy != nil {
			if plain, err := r.legacy.Decrypt(body, []byte(bind)); err == nil {
				return plain, nil
			}
			return nil, ErrDecrypt
		}
		for _, id := range r.order {
			if plain, err := r.keys[id].Decrypt(body, []byte(bind)); err == nil {
				return plain, nil
			}
		}
		return nil, ErrDecrypt
	case formatKeyed:
		id, n, err := parseKeyed(sealed)
		if err != nil {
			return nil, err
		}
		c, ok := r.keys[id]
		if !ok {
			return nil, fmt.Errorf("%w (key ID %q)", ErrUnknownKey, id)
		}
		aad := append(append([]byte(nil), sealed[:n]...), bind...)
		plain, err := c.Decrypt(sealed[n:], aad)
		if err != nil {
			return nil, ErrDecrypt
		}
		return plain, nil
	default:
		return nil, ErrFormat
	}
}

// NeedsReseal reports whether a stored value was sealed under a key other
// than the primary, or in another format.
func (r *Keyring) NeedsReseal(sealed []byte) bool {
	id, err := KeyID(sealed)
	return err != nil || id != r.primary.ID || (id == LegacyID && sealed[0] != formatLegacy)
}

// KeyID returns the ID of the key a stored value was sealed under, without
// decrypting it: LegacyID for the legacy format.
func KeyID(sealed []byte) (string, error) {
	if len(sealed) == 0 {
		return "", ErrFormat
	}
	switch sealed[0] {
	case formatLegacy:
		return LegacyID, nil
	case formatKeyed:
		id, _, err := parseKeyed(sealed)
		return id, err
	}
	return "", ErrFormat
}

// parseKeyed returns the key ID of a format-2 value and the header length.
func parseKeyed(sealed []byte) (string, int, error) {
	if len(sealed) < 2 {
		return "", 0, ErrFormat
	}
	n := 2 + int(sealed[1])
	if len(sealed) <= n {
		return "", 0, ErrFormat
	}
	id := string(sealed[2:n])
	if !ValidID(id) {
		return "", 0, ErrFormat
	}
	return id, n, nil
}

// NewRawKey returns 32 random bytes for a new AES-256 key.
func NewRawKey() []byte {
	b := make([]byte, 32)
	// crypto/rand.Read never fails (it aborts the program instead).
	_, _ = rand.Read(b)
	return b
}
