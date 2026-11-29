package identity

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"aidanwoods.dev/go-paseto"
)

// SigningKey is an Ed25519 key pair used to sign PASETO v4.public tokens.
type SigningKey struct {
	secret paseto.V4AsymmetricSecretKey
}

// PublicKey is a verification key and its identifier.
type PublicKey struct {
	ID  string `json:"kid"`
	Hex string `json:"public_key_hex"`

	key paseto.V4AsymmetricPublicKey
}

// GenerateSigningKey returns a new random key.
func GenerateSigningKey() SigningKey {
	return SigningKey{secret: paseto.NewV4AsymmetricSecretKey()}
}

// ParseSigningKey reads a hex-encoded secret key.
func ParseSigningKey(s string) (SigningKey, error) {
	k, err := paseto.NewV4AsymmetricSecretKeyFromHex(strings.TrimSpace(s))
	if err != nil {
		// The cause is dropped on purpose: it must never echo key material.
		return SigningKey{}, errors.New("identity: invalid signing key")
	}
	return SigningKey{secret: k}, nil
}

// LoadSigningKey reads a signing key file.
func LoadSigningKey(path string) (SigningKey, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path is the operator's own configuration
	if err != nil {
		return SigningKey{}, fmt.Errorf("identity: read signing key: %w", err)
	}
	return ParseSigningKey(string(b))
}

// WriteFile stores the secret key in a new file readable by its owner only.
// It refuses to replace an existing file, since that would silently
// invalidate every token the old key signed.
func (k SigningKey) WriteFile(path string) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(0o600)) //nolint:gosec // path is chosen by the operator
	if err != nil {
		return fmt.Errorf("identity: create signing key file: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := fmt.Fprintln(f, k.secret.ExportHex()); err != nil {
		return fmt.Errorf("identity: write signing key: %w", err)
	}
	return nil
}

// Public returns the verification half of the key.
func (k SigningKey) Public() PublicKey {
	return newPublicKey(k.secret.Public())
}

// ParsePublicKey reads a hex-encoded public key.
func ParsePublicKey(s string) (PublicKey, error) {
	k, err := paseto.NewV4AsymmetricPublicKeyFromHex(strings.TrimSpace(s))
	if err != nil {
		return PublicKey{}, fmt.Errorf("identity: invalid public key: %w", err)
	}
	return newPublicKey(k), nil
}

// newPublicKey derives the key ID from the key itself, so the same key has the
// same ID everywhere without any configuration.
func newPublicKey(k paseto.V4AsymmetricPublicKey) PublicKey {
	sum := sha256.Sum256(k.ExportBytes())
	return PublicKey{ID: "k-" + hex.EncodeToString(sum[:8]), Hex: k.ExportHex(), key: k}
}

// LoadPublicKeys reads one hex public key per line. Blank lines and lines
// starting with '#' are ignored.
func LoadPublicKeys(path string) (keys []PublicKey, err error) {
	f, err := os.Open(path) //nolint:gosec // path is the operator's own configuration
	if err != nil {
		return nil, fmt.Errorf("identity: open trusted keys: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		k, err := ParsePublicKey(s)
		if err != nil {
			return nil, fmt.Errorf("identity: trusted keys line %d: %w", line, err)
		}
		keys = append(keys, k)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("identity: read trusted keys: %w", err)
	}
	return keys, nil
}
