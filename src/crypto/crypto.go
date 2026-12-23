package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	// KeySize is the required AES-256 master key length in bytes.
	KeySize = 32
	// ManifestTokenBytes is the entropy size for per-user manifest tokens.
	ManifestTokenBytes = 32
	// SessionTokenBytes is the entropy size for admin session tokens.
	SessionTokenBytes = 32

	ciphertextPrefix = "v1:"

	// OWASP-recommended argon2id baseline parameters for self-hosted deployments.
	argonTime    uint32 = 3
	argonMemory  uint32 = 64 * 1024 // 64 MiB
	argonThreads uint8  = 2
	argonKeyLen  uint32 = 32
	argonSaltLen        = 16
)

// Cipher performs AES-256-GCM authenticated encryption and decryption for secrets at rest.
type Cipher struct {
	aead cipher.AEAD
}

// String prevents accidental printing of Cipher internals.
func (c *Cipher) String() string { return "[redacted cipher]" }

// LogValue prevents accidental structured logging of Cipher internals.
func (c *Cipher) LogValue() slog.Value { return slog.StringValue("[redacted cipher]") }

// NewCipher creates an AES-256-GCM Cipher from a 32-byte key.
func NewCipher(key []byte) (*Cipher, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("master key must be %d bytes, got %d", KeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create gcm aead: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// LoadOrCreateMasterKey loads the 32-byte master key from secretKeyEnv (hex or base64)
// or from keyFilePath. If neither is present, it generates a new key and writes it to
// keyFilePath with 0600 permissions.
func LoadOrCreateMasterKey(secretKeyEnv, keyFilePath string) (*Cipher, error) {
	if trimmed := strings.TrimSpace(secretKeyEnv); trimmed != "" {
		key, err := DecodeMasterKey(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid FINRELAY_SECRET_KEY: %w", err)
		}
		return NewCipher(key)
	}

	if keyFilePath == "" {
		return nil, errors.New("master key file path must not be empty when FINRELAY_SECRET_KEY is unset")
	}

	data, err := os.ReadFile(keyFilePath)
	if err == nil {
		key, decErr := DecodeMasterKey(strings.TrimSpace(string(data)))
		if decErr != nil {
			return nil, fmt.Errorf("invalid master key file %s: %w", keyFilePath, decErr)
		}
		if runtime.GOOS != "windows" {
			_ = os.Chmod(keyFilePath, 0o600)
		}
		return NewCipher(key)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read master key file %s: %w", keyFilePath, err)
	}

	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate master key: %w", err)
	}

	if err := writeKeyFileAtomic(keyFilePath, hex.EncodeToString(key)+"\n"); err != nil {
		return nil, fmt.Errorf("persist master key file %s: %w", keyFilePath, err)
	}
	return NewCipher(key)
}

// DecodeMasterKey decodes a 32-byte master key formatted as hex or base64.
func DecodeMasterKey(encoded string) ([]byte, error) {
	if len(encoded) == KeySize*2 {
		if b, err := hex.DecodeString(encoded); err == nil && len(b) == KeySize {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(encoded); err == nil {
			if len(b) != KeySize {
				return nil, fmt.Errorf("decoded key must be %d bytes, got %d", KeySize, len(b))
			}
			return b, nil
		}
	}
	return nil, fmt.Errorf("key must be %d bytes encoded as hex or base64", KeySize)
}

func writeKeyFileAtomic(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".master-key-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp key file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod temp key file: %w", err)
		}
	}
	if _, err := io.WriteString(tmp, content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp key file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp key file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp key file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp key file: %w", err)
	}
	cleanup = false
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, 0o600)
	}
	return nil
}

// Encrypt seals plaintext with AES-256-GCM and a fresh random nonce.
func (c *Cipher) Encrypt(plaintext string) (string, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return ciphertextPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt authenticates and decrypts a versioned AES-256-GCM ciphertext.
func (c *Cipher) Decrypt(encoded string) (string, error) {
	if !strings.HasPrefix(encoded, ciphertextPrefix) {
		return "", errors.New("unsupported ciphertext version prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(encoded, ciphertextPrefix))
	if err != nil {
		return "", fmt.Errorf("decode ciphertext: %w", err)
	}
	nonceSize := c.aead.NonceSize()
	if len(raw) < nonceSize {
		return "", errors.New("ciphertext shorter than nonce size")
	}
	nonce, ciphertext := raw[:nonceSize], raw[nonceSize:]
	plaintext, err := c.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", errors.New("decrypt ciphertext: authentication failed")
	}
	return string(plaintext), nil
}

// GenerateToken returns numBytes of cryptographic randomness encoded as URL-safe base64.
func GenerateToken(numBytes int) (string, error) {
	if numBytes < 16 {
		return "", fmt.Errorf("token size must be at least 16 bytes, got %d", numBytes)
	}
	b := make([]byte, numBytes)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// GenerateManifestToken returns a new 256-bit URL-safe per-user manifest token.
func GenerateManifestToken() (string, error) {
	return GenerateToken(ManifestTokenBytes)
}

// GenerateSessionToken returns a new 256-bit URL-safe admin session token.
func GenerateSessionToken() (string, error) {
	return GenerateToken(SessionTokenBytes)
}

// HashToken computes the lowercase hex SHA-256 digest of a token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeEqualHash compares two hex hashes in constant time.
func ConstantTimeEqualHash(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// RedactToken returns a short non-sensitive prefix for log correlation without exposing tokens.
func RedactToken(token string) string {
	if len(token) < 16 {
		return "[redacted]"
	}
	return token[:4] + "..."
}

// NewUUID generates a random RFC 4122 version 4 UUID string.
func NewUUID() (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", fmt.Errorf("generate uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// HashPassword hashes an admin password with argon2id using a random 16-byte salt
// and returns a self-describing PHC-formatted hash string.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password must not be empty")
	}
	salt := make([]byte, argonSaltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	hash := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		argonMemory,
		argonTime,
		argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// VerifyPassword verifies a plaintext password against a PHC-formatted argon2id hash.
func VerifyPassword(password, encodedHash string) (bool, error) {
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, errors.New("invalid argon2id hash format")
	}
	if !strings.HasPrefix(parts[2], "v=") {
		return false, errors.New("invalid argon2id version field")
	}
	version, err := strconv.Atoi(strings.TrimPrefix(parts[2], "v="))
	if err != nil || version != argon2.Version {
		return false, fmt.Errorf("unsupported argon2id version: %q", parts[2])
	}

	var memory, timeCost uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &timeCost, &threads); err != nil {
		return false, errors.New("invalid argon2id parameter field")
	}
	if memory == 0 || timeCost == 0 || threads == 0 {
		return false, errors.New("invalid argon2id parameters")
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return false, errors.New("invalid argon2id salt")
	}
	expectedHash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expectedHash) == 0 {
		return false, errors.New("invalid argon2id digest")
	}

	computed := argon2.IDKey([]byte(password), salt, timeCost, memory, threads, uint32(len(expectedHash)))
	return subtle.ConstantTimeCompare(computed, expectedHash) == 1, nil
}
