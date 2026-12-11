// Package auth provides helpers for OAuth 2.0 PKCE (RFC 7636).
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

// NewCodeVerifier generates a new PKCE code verifier (RFC 7636, Section 4.1).
// It generates 64 random bytes from crypto/rand and encodes them as
// unpadded URL-safe base64, yielding an 86-character verifier. It returns
// an error if crypto/rand fails.
func NewCodeVerifier() (string, error) {
	return randomBase64URL(64)
}

// CodeChallengeS256 returns the S256 code challenge for verifier
// (RFC 7636, Section 4.2): unpadded URL-safe base64 encoding of
// SHA-256(verifier).
func CodeChallengeS256(verifier string) string {
	hash := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(hash[:])
}

// NewState generates a new OAuth 2.0 state value. It generates 32 random
// bytes from crypto/rand and encodes them as unpadded URL-safe base64,
// yielding a 43-character string. It returns an error if crypto/rand fails.
func NewState() (string, error) {
	return randomBase64URL(32)
}

func randomBase64URL(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate %d random bytes: %w", n, err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
