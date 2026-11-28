package token

import (
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	now := time.Unix(1_800_000_000, 0)
	claims := Claims{Sandbox: "sbx123456", Tenant: "t1", Scopes: []string{ScopeExec, ScopeFiles}, Expires: now.Add(time.Hour).Unix()}
	tok, err := Sign(priv, claims)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Verify(pub, tok, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Sandbox != claims.Sandbox || got.Tenant != "t1" || !got.Has(ScopeExec) || got.Has(ScopeAgent) {
		t.Errorf("claims = %+v", got)
	}

	if _, err := Verify(pub, tok, now.Add(time.Hour)); !errors.Is(err, ErrExpired) {
		t.Errorf("at expiry: %v, want ErrExpired", err)
	}
	otherPub, _, _ := ed25519.GenerateKey(nil)
	if _, err := Verify(otherPub, tok, now); !errors.Is(err, ErrSignature) {
		t.Errorf("wrong key: %v, want ErrSignature", err)
	}

	// Changing the payload without re-signing must fail: swap in a payload
	// that grants the agent scope.
	parts := strings.Split(tok, ".")
	forgedClaims := claims
	forgedClaims.Scopes = []string{ScopeAgent}
	forged, _ := Sign(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), forgedClaims)
	tampered := parts[0] + "." + strings.Split(forged, ".")[1] + "." + parts[2]
	if _, err := Verify(pub, tampered, now); !errors.Is(err, ErrSignature) {
		t.Errorf("tampered payload: %v, want ErrSignature", err)
	}

	for _, bad := range []string{"", "fst1", "fst1.a.b.c", "fst2." + parts[1] + "." + parts[2], "fst1.!!!." + parts[2]} {
		if _, err := Verify(pub, bad, now); err == nil {
			t.Errorf("Verify(%q) succeeded", bad)
		}
	}
}

func TestSignRequiresSandboxAndExpiry(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	if _, err := Sign(priv, Claims{Expires: 1}); err == nil {
		t.Error("missing sandbox accepted")
	}
	if _, err := Sign(priv, Claims{Sandbox: "sbx123456"}); err == nil {
		t.Error("missing expiry accepted")
	}
}

func TestKeyEncoding(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	p2, err := ParsePublicKey(EncodeKey(pub))
	if err != nil || !p2.Equal(pub) {
		t.Errorf("public key round trip: %v", err)
	}
	k2, err := ParsePrivateKey(EncodeKey(priv.Seed()) + "\n")
	if err != nil || !k2.Equal(priv) {
		t.Errorf("private key round trip: %v", err)
	}
	if _, err := ParsePublicKey("short"); err == nil {
		t.Error("bad public key accepted")
	}
}
