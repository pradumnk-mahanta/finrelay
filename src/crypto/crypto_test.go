package crypto

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	c, err := NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	secret := "jf-access-token-example-12345"
	ct1, err := c.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt #1: %v", err)
	}
	ct2, err := c.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt #2: %v", err)
	}
	if ct1 == ct2 {
		t.Fatalf("expected distinct ciphertexts due to random nonce")
	}
	if strings.Contains(ct1, secret) {
		t.Fatalf("ciphertext leaked plaintext")
	}

	pt, err := c.Decrypt(ct1)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if pt != secret {
		t.Fatalf("Decrypt = %q, want %q", pt, secret)
	}

	// Tampering must fail authentication.
	tampered := ct1[:len(ct1)-1] + map[bool]string{true: "A", false: "B"}[ct1[len(ct1)-1] != 'A']
	if _, err := c.Decrypt(tampered); err == nil {
		t.Fatalf("expected Decrypt error on tampered ciphertext")
	}

	// Wrong key must fail authentication.
	otherKey := make([]byte, KeySize)
	otherKey[0] = 0x42
	other, _ := NewCipher(otherKey)
	if _, err := other.Decrypt(ct1); err == nil {
		t.Fatalf("expected Decrypt error with wrong key")
	}
}

func TestEncryptDecryptEmptyAndBadInputs(t *testing.T) {
	key := make([]byte, KeySize)
	c, err := NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	ct, err := c.Encrypt("")
	if err != nil {
		t.Fatalf("Encrypt empty: %v", err)
	}
	pt, err := c.Decrypt(ct)
	if err != nil || pt != "" {
		t.Fatalf("Decrypt empty = (%q, %v), want (\"\", nil)", pt, err)
	}
	if _, err := c.Decrypt("invalid"); err == nil {
		t.Fatalf("expected error on missing version prefix")
	}
	if _, err := c.Decrypt("v1:not-long-enough"); err == nil {
		t.Fatalf("expected error on truncated ciphertext")
	}
}

func TestLoadOrCreateMasterKey(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "nested", "master.key")

	// Auto-generate key file on first boot.
	c1, err := LoadOrCreateMasterKey("", keyPath)
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey create: %v", err)
	}
	ct, err := c1.Encrypt("persisted-secret")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	// Reload from persisted file and decrypt.
	c2, err := LoadOrCreateMasterKey("", keyPath)
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey reload: %v", err)
	}
	pt, err := c2.Decrypt(ct)
	if err != nil || pt != "persisted-secret" {
		t.Fatalf("Decrypt after reload = (%q, %v)", pt, err)
	}

	rawBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}
	rawHex := strings.TrimSpace(string(rawBytes))
	if len(rawHex) != KeySize*2 {
		t.Fatalf("key file hex length = %d, want %d", len(rawHex), KeySize*2)
	}

	// Env key in hex and base64 formats must work and override file.
	rawKey := make([]byte, KeySize)
	for i := range rawKey {
		rawKey[i] = byte(i + 1)
	}
	for _, encoded := range []string{
		hex.EncodeToString(rawKey),
		base64.StdEncoding.EncodeToString(rawKey),
		base64.RawURLEncoding.EncodeToString(rawKey),
	} {
		ce, err := LoadOrCreateMasterKey(encoded, "")
		if err != nil {
			t.Fatalf("LoadOrCreateMasterKey env failed: %v", err)
		}
		if _, err := ce.Decrypt(ct); err == nil {
			t.Fatalf("env key should differ from generated file key")
		}
	}

	// Invalid key length must fail loudly.
	if _, err := LoadOrCreateMasterKey("deadbeef", ""); err == nil {
		t.Fatalf("expected error on short key")
	}
}

func TestTokensAndUUID(t *testing.T) {
	tok1, err := GenerateManifestToken()
	if err != nil {
		t.Fatalf("GenerateManifestToken: %v", err)
	}
	tok2, err := GenerateManifestToken()
	if err != nil {
		t.Fatalf("GenerateManifestToken #2: %v", err)
	}
	if tok1 == tok2 {
		t.Fatalf("expected unique tokens")
	}
	h1 := HashToken(tok1)
	if len(h1) != 64 {
		t.Fatalf("sha256 hex len = %d, want 64", len(h1))
	}
	if !ConstantTimeEqualHash(h1, HashToken(tok1)) {
		t.Fatalf("expected equal hash comparison")
	}
	if ConstantTimeEqualHash(h1, HashToken(tok2)) {
		t.Fatalf("expected unequal hash comparison")
	}
	if got := RedactToken(tok1); strings.Contains(got, tok1) || len(got) > 8 {
		t.Fatalf("unexpected RedactToken(%q) = %q", tok1, got)
	}
	if got := RedactToken("short"); got != "[redacted]" {
		t.Fatalf("unexpected RedactToken(short) = %q", got)
	}

	uuidRe := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	id, err := NewUUID()
	if err != nil {
		t.Fatalf("NewUUID: %v", err)
	}
	if !uuidRe.MatchString(id) {
		t.Fatalf("NewUUID() = %q does not match UUIDv4", id)
	}
}

func TestHashAndVerifyPassword(t *testing.T) {
	hash, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$") {
		t.Fatalf("unexpected PHC hash prefix: %s", hash)
	}
	ok, err := VerifyPassword("correct-horse-battery-staple", hash)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = VerifyPassword("wrong-password", hash)
	if err != nil || ok {
		t.Fatalf("VerifyPassword invalid = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := HashPassword(""); err == nil {
		t.Fatalf("expected error hashing empty password")
	}
	if _, err := VerifyPassword("x", "not-a-phc-hash"); err == nil {
		t.Fatalf("expected error verifying malformed hash")
	}
}
