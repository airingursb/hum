// Package auth holds the pure helpers for access keys shared by internal/api
// and internal/core (13.1, 13.3, DECISIONS D4, D6): secret generation and
// format checks, the stored hash, Bearer parsing, key ids, and the step ③
// scope checks (path prefixes and ops) including the "narrower than the
// issuing key" rule.
//
// The package does not import internal/core, so core's implementation can use
// it without an import cycle. Ops are plain strings here (core.Op values);
// failures come back as *Denied carrying an apierr code and the fields of
// core.PathForbiddenDetails, which the caller turns into a *core.Error.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

const (
	// SecretPrefix starts every plaintext key so secret scanners can find it.
	SecretPrefix = "hum_"
	// secretRandomBytes is the entropy of a key (D4).
	secretRandomBytes = 32
	// secretBodyLen is len(base64url(32 bytes)) without padding.
	secretBodyLen = 43
	// SecretLen is the full plaintext length.
	SecretLen = len(SecretPrefix) + secretBodyLen
)

// GenerateSecret returns a new plaintext key: "hum_" + 43 base64url chars
// encoding 32 random bytes. r is the randomness source; nil means
// crypto/rand.Reader.
func GenerateSecret(r io.Reader) (string, error) {
	if r == nil {
		r = rand.Reader
	}
	var b [secretRandomBytes]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return "", err
	}
	return SecretPrefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// ValidSecret reports whether s has the exact shape GenerateSecret produces.
// It decodes strictly, so the unused low bits of the last character must be
// zero and every valid secret has exactly one spelling.
func ValidSecret(s string) bool {
	if len(s) != SecretLen || !strings.HasPrefix(s, SecretPrefix) {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s[len(SecretPrefix):])
	return err == nil && len(b) == secretRandomBytes
}

// SecretHash is sha256 of the full plaintext including the "hum_" prefix,
// as stored in access_keys.secret_sha256.
func SecretHash(secret string) [32]byte {
	return sha256.Sum256([]byte(secret))
}

// Errors returned by ParseBearer. Both map to UNAUTHENTICATED.
var (
	ErrNoCredentials  = errors.New("missing Authorization header")
	ErrBadCredentials = errors.New("Authorization header is not \"Bearer hum_...\"")
)

// ParseBearer extracts the secret from an Authorization header value. The
// scheme is matched case-insensitively (RFC 9110 11.1); the secret format is
// not checked here, use ValidSecret.
func ParseBearer(header string) (string, error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return "", ErrNoCredentials
	}
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", ErrBadCredentials
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t") {
		return "", ErrBadCredentials
	}
	return token, nil
}
