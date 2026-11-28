package keyring

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// legacySeal is the exact format of the sealer every release before keyed
// formats used: 0x01 | nonce | AES-256-GCM(plaintext, aad=bind).
func legacySeal(t *testing.T, raw, plaintext []byte, bind string) []byte {
	t.Helper()
	block, _ := aes.NewCipher(raw)
	aead, _ := cipher.NewGCM(block)
	nonce := make([]byte, aead.NonceSize())
	_, _ = rand.Read(nonce)
	out := append([]byte{1}, nonce...)
	return aead.Seal(out, nonce, plaintext, []byte(bind))
}

func TestLegacyValuesStillOpen(t *testing.T) {
	old := legacySeal(t, key(1), []byte("hunter2-value"), "secret:t:a")
	for name, r := range map[string]*Keyring{
		"legacy only":           must(Parse("", b64(key(1)))),
		"legacy beside keys":    must(Parse("new:"+b64(key(2)), b64(key(1)))),
		"old key moved to keys": must(Parse("new:"+b64(key(2))+",old:"+b64(key(1)), "")),
	} {
		plain, err := r.Open(old, "secret:t:a")
		if err != nil || string(plain) != "hunter2-value" {
			t.Errorf("%s: %q %v", name, plain, err)
		}
		if _, err := r.Open(old, "secret:t:b"); !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s: a legacy value opened under another binding: %v", name, err)
		}
	}
	if _, err := must(Parse("new:"+b64(key(2)), "")).Open(old, "secret:t:a"); !errors.Is(err, ErrDecrypt) {
		t.Errorf("a legacy value opened without its key: %v", err)
	}
}

func TestLegacyOnlyKeepsWritingLegacyFormat(t *testing.T) {
	r := must(Parse("", b64(key(1))))
	sealed, err := r.Seal([]byte("v"), "b")
	if err != nil {
		t.Fatal(err)
	}
	if sealed[0] != formatLegacy || r.PrimaryID() != LegacyID || r.NeedsReseal(sealed) {
		t.Fatalf("legacy-only keyring wrote format %d (primary %q)", sealed[0], r.PrimaryID())
	}
	// An older release opens it: same layout as legacySeal.
	block, _ := aes.NewCipher(key(1))
	aead, _ := cipher.NewGCM(block)
	if plain, err := aead.Open(nil, sealed[1:13], sealed[13:], []byte("b")); err != nil || string(plain) != "v" {
		t.Fatalf("an older release could not open it: %v", err)
	}
}

func TestRotation(t *testing.T) {
	before := must(Parse("k1:"+b64(key(1)), ""))
	sealed, _ := before.Seal([]byte("value-one"), "row:1")
	if id, _ := KeyID(sealed); id != "k1" {
		t.Fatalf("KeyID = %q", id)
	}
	after := must(Parse("k2:"+b64(key(2))+",k1:"+b64(key(1)), ""))
	if !after.NeedsReseal(sealed) {
		t.Fatal("a value under the old key does not need re-sealing")
	}
	plain, err := after.Open(sealed, "row:1")
	if err != nil || string(plain) != "value-one" {
		t.Fatalf("old value after rotation: %q %v", plain, err)
	}
	resealed, _ := after.Seal(plain, "row:1")
	if id, _ := KeyID(resealed); id != "k2" || after.NeedsReseal(resealed) {
		t.Fatalf("re-sealed under %q", id)
	}
	if !bytes.HasPrefix(resealed, after.PrimaryHeader()) || bytes.HasPrefix(sealed, after.PrimaryHeader()) {
		t.Fatal("PrimaryHeader does not tell the keys apart")
	}
	// Once the old key is removed, its values no longer open, with an
	// error that says why.
	dropped := must(Parse("k2:"+b64(key(2)), ""))
	if _, err := dropped.Open(sealed, "row:1"); !errors.Is(err, ErrUnknownKey) || !strings.Contains(err.Error(), `"k1"`) {
		t.Fatalf("removed key: %v", err)
	}
	if got, _ := dropped.Open(resealed, "row:1"); string(got) != "value-one" {
		t.Fatal("re-sealed value does not open with the new key alone")
	}
}

func TestWrongKey(t *testing.T) {
	sealed, _ := must(Parse("k1:"+b64(key(1)), "")).Seal([]byte("v"), "b")
	impostor := must(Parse("k1:"+b64(key(9)), ""))
	if _, err := impostor.Open(sealed, "b"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("opened with the wrong key under the same ID: %v", err)
	}
}

func TestTamperedHeader(t *testing.T) {
	r := must(Parse("k1:"+b64(key(1))+",k2:"+b64(key(1)), ""))
	sealed, _ := r.Seal([]byte("v"), "b")
	// Same key bytes under another ID: the header is authenticated, so
	// rewriting the ID breaks the value even though the key would fit.
	tampered := append([]byte(nil), sealed...)
	copy(tampered[2:4], "k2")
	if _, err := r.Open(tampered, "b"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("rewritten key ID still opened: %v", err)
	}
	// Downgrading to the legacy format does not open either.
	down := append([]byte{formatLegacy}, sealed[4:]...)
	if _, err := r.Open(down, "b"); err == nil {
		t.Fatal("format downgrade opened")
	}
	for name, v := range map[string][]byte{
		"empty":          {},
		"unknown format": {9, 1, 2, 3},
		"short header":   {formatKeyed, 40, 'a'},
		"bad id":         append([]byte{formatKeyed, 2, 'A', '!'}, make([]byte, 40)...),
		"flipped body":   append(append([]byte(nil), sealed[:len(sealed)-1]...), sealed[len(sealed)-1]^1),
	} {
		if _, err := r.Open(v, "b"); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for name, keys := range map[string]string{
		"no colon":     "abc",
		"bad base64":   "k1:***",
		"short key":    "k1:" + b64(make([]byte, 16)),
		"bad id":       "k$1:" + b64(key(1)),
		"reserved id":  "legacy:" + b64(key(1)),
		"duplicate id": "k1:" + b64(key(1)) + ",k1:" + b64(key(2)),
	} {
		if _, err := Parse(keys, ""); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), b64(key(1))) {
			t.Errorf("%s: error contains key material", name)
		}
	}
	if _, err := Parse("", ""); err == nil {
		t.Error("no keys accepted")
	}
	if _, err := Parse("", "short"); err == nil {
		t.Error("bad legacy key accepted")
	}
	r := must(Parse(" k2:"+b64(key(2))+" , k1:"+b64(key(1))+" ", b64(key(3))))
	if r.PrimaryID() != "k2" || strings.Join(r.IDs(), ",") != "k2,k1,legacy" {
		t.Fatalf("primary %q ids %v", r.PrimaryID(), r.IDs())
	}
}

func must(r *Keyring, err error) *Keyring {
	if err != nil {
		panic(err)
	}
	return r
}
