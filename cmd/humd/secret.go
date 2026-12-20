package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
)

// Webhook signing secrets are stored in webhooks.secret_enc encrypted with a
// key derived from HUM_MASTER_KEY (DECISIONS: "signing secrets are stored in the database,
// encrypted with the deployment's master key HUM_MASTER_KEY"). Format: version byte 1, 12-byte nonce, AES-256-GCM
// ciphertext with the tag. Whoever creates webhooks must seal with the same
// function; it lives here until the webhook API lands and can move with it.

const secretBoxV1 = 1

// SecretBox seals and opens webhook secrets.
type SecretBox struct {
	aead cipher.AEAD
	rand io.Reader
}

// NewSecretBox derives the webhook-secret key from the master key.
func NewSecretBox(master []byte) (*SecretBox, error) {
	if len(master) != 32 {
		return nil, errors.New("master key must be 32 bytes")
	}
	block, err := aes.NewCipher(subKey(master, "webhook-secret"))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &SecretBox{aead: aead, rand: rand.Reader}, nil
}

// Seal encrypts a plaintext secret.
func (b *SecretBox) Seal(plain []byte) ([]byte, error) {
	out := make([]byte, 1+b.aead.NonceSize(), 1+b.aead.NonceSize()+len(plain)+b.aead.Overhead())
	out[0] = secretBoxV1
	if _, err := io.ReadFull(b.rand, out[1:]); err != nil {
		return nil, err
	}
	return b.aead.Seal(out, out[1:], plain, []byte("webhooks.secret_enc")), nil
}

// Open decrypts what Seal produced.
func (b *SecretBox) Open(enc []byte) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(enc) < 1+n+b.aead.Overhead() || enc[0] != secretBoxV1 {
		return nil, errors.New("webhook secret: unknown format")
	}
	plain, err := b.aead.Open(nil, enc[1:1+n], enc[1+n:], []byte("webhooks.secret_enc"))
	if err != nil {
		return nil, errors.New("webhook secret: cannot decrypt (wrong HUM_MASTER_KEY?)")
	}
	return plain, nil
}
