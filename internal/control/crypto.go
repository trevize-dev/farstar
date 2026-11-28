package control

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"strings"

	"farstar.sh/farstar/internal/keyring"
)

// sealer seals the values stored in the database (provider credentials,
// secret values, grant CA keys, secret store credentials) with the keyring:
// new values under the primary key, old ones opened under whichever key
// sealed them. See internal/keyring for the format.
type sealer struct{ ring *keyring.Keyring }

// newSealer is a sealer with one key in the legacy role, the configuration
// of a single FARSTAR_ENCRYPTION_KEY.
func newSealer(key []byte) (*sealer, error) {
	ring, err := keyring.FromLegacyKey(key)
	if err != nil {
		return nil, fmt.Errorf("control: encryption key must be 32 bytes, got %d", len(key))
	}
	return &sealer{ring: ring}, nil
}

// seal encrypts plaintext. bind names the row the ciphertext belongs to and
// is authenticated, so a ciphertext copied onto another row does not open.
func (s *sealer) seal(plaintext []byte, bind string) ([]byte, error) {
	return s.ring.Seal(plaintext, bind)
}

// open reverses seal.
func (s *sealer) open(sealed []byte, bind string) ([]byte, error) {
	plain, err := s.ring.Open(sealed, bind)
	if err != nil {
		return nil, fmt.Errorf("control: %w", err)
	}
	return plain, nil
}

// randomText returns n random characters from the lowercase base32 alphabet
// (a-z, 2-7), five bits each. n is at most 26.
func randomText(n int) string {
	return strings.ToLower(rand.Text())[:n]
}

// newID returns a random identifier: prefix plus 20 lowercase alphanumeric
// characters (100 bits). Sandbox IDs made this way satisfy
// relay.ValidSandboxID.
func newID(prefix string) string { return prefix + randomText(20) }

const (
	apiKeyPrefix      = "fsk_"
	placeholderPrefix = "fst_ph_"
)

// newAPIKey returns a fresh API key with 260 bits of entropy.
func newAPIKey() string { return apiKeyPrefix + randomText(26) + randomText(26) }

// hashAPIKey is what the database stores for an API key.
func hashAPIKey(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// newPlaceholder returns the stand-in a sandbox holds for a secret value. The
// format ("fst_ph_" plus 24 base32 characters) is the one the egress proxy
// scans for.
func newPlaceholder() string { return placeholderPrefix + randomText(24) }
