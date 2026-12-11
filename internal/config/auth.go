package config

import (
	"bytes"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// SessionCookieName is the HTTP-only cookie used for browser forms authentication.
	SessionCookieName = "telecine_session"

	// AuthMethodForms enables username/password login with signed HTTP-only session cookies.
	AuthMethodForms = "forms"
	// AuthMethodNone disables browser authentication checks while keeping API key auth intact.
	AuthMethodNone = "none"
	// AuthMethodExternal delegates browser authentication to a trusted reverse proxy.
	AuthMethodExternal = "external"

	pbkdf2Scheme        = "pbkdf2-sha256"
	pbkdf2Iterations    = 600000
	maxPBKDF2Iterations = 5000000
	pbkdf2SaltBytes     = 16
	pbkdf2KeyBytes      = 32
	maxPasswordBytes    = 1024
)

// NormalizeAuthMethod canonicalizes an authentication method name.
// An empty string defaults to AuthMethodForms.
func NormalizeAuthMethod(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", AuthMethodForms:
		return AuthMethodForms, true
	case AuthMethodNone:
		return AuthMethodNone, true
	case AuthMethodExternal:
		return AuthMethodExternal, true
	default:
		return "", false
	}
}

// HashPassword derives a salted PBKDF2-SHA256 password hash formatted as
// pbkdf2-sha256$600000$<base64-salt>$<base64-dk>.
func HashPassword(password string) (string, error) {
	if strings.TrimSpace(password) == "" {
		return "", errors.New("password must not be empty")
	}
	if len(password) > maxPasswordBytes {
		return "", fmt.Errorf("password exceeds %d bytes", maxPasswordBytes)
	}

	salt := make([]byte, pbkdf2SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}

	dk, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, pbkdf2KeyBytes)
	if err != nil {
		return "", fmt.Errorf("derive password key: %w", err)
	}

	return fmt.Sprintf(
		"%s$%d$%s$%s",
		pbkdf2Scheme,
		pbkdf2Iterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk),
	), nil
}

// VerifyPassword verifies a plaintext password against a PBKDF2-SHA256 encoded hash in constant time.
func VerifyPassword(password, encodedHash string) bool {
	if password == "" || encodedHash == "" || len(password) > maxPasswordBytes {
		return false
	}
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 4 || parts[0] != pbkdf2Scheme {
		return false
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters < 1 || iters > maxPBKDF2Iterations {
		return false
	}
	salt, err := decodeBase64Flexible(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	expectedDK, err := decodeBase64Flexible(parts[3])
	if err != nil || len(expectedDK) == 0 {
		return false
	}

	derived, err := pbkdf2.Key(sha256.New, password, salt, iters, len(expectedDK))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(derived, expectedDK) == 1
}

// SessionSecret derives the HMAC signing secret from the API key and password hash so
// rotating either immediately invalidates prior browser sessions.
func SessionSecret(apiKey, passwordHash string) string {
	if apiKey == "" || passwordHash == "" {
		return ""
	}
	return apiKey + ":" + passwordHash
}

// SignSessionToken signs a stateless browser session token for username expiring at expiresAt.
func SignSessionToken(username, secret string, expiresAt time.Time) string {
	if username == "" || secret == "" {
		return ""
	}
	payload := fmt.Sprintf("%s|%d", username, expiresAt.Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payload))
	sig := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// VerifySessionToken checks token signature, expectedUsername, and expiration against now.
func VerifySessionToken(token, expectedUsername, secret string, now time.Time) bool {
	_, ok := VerifySessionTokenExpiry(token, expectedUsername, secret, now)
	return ok
}

// VerifySessionTokenExpiry verifies token signature, expectedUsername, and expiration against now,
// returning the token's signed UTC expiration timestamp when valid.
func VerifySessionTokenExpiry(token, expectedUsername, secret string, now time.Time) (time.Time, bool) {
	if token == "" || expectedUsername == "" || secret == "" {
		return time.Time{}, false
	}
	dot := strings.IndexByte(token, '.')
	if dot <= 0 || dot >= len(token)-1 || strings.IndexByte(token[dot+1:], '.') != -1 {
		return time.Time{}, false
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(token[:dot])
	if err != nil || len(payloadBytes) == 0 {
		return time.Time{}, false
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(token[dot+1:])
	if err != nil || len(sigBytes) == 0 {
		return time.Time{}, false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payloadBytes)
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(sigBytes, expectedSig) {
		return time.Time{}, false
	}

	sep := bytes.LastIndexByte(payloadBytes, '|')
	if sep <= 0 || sep >= len(payloadBytes)-1 {
		return time.Time{}, false
	}
	userBytes := payloadBytes[:sep]
	expUnix, err := strconv.ParseInt(string(payloadBytes[sep+1:]), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	if subtle.ConstantTimeCompare(userBytes, []byte(expectedUsername)) != 1 {
		return time.Time{}, false
	}
	if expUnix <= now.Unix() {
		return time.Time{}, false
	}
	return time.Unix(expUnix, 0).UTC(), true
}

func decodeBase64Flexible(s string) ([]byte, error) {
	if strings.ContainsRune(s, '=') {
		return base64.StdEncoding.DecodeString(s)
	}
	return base64.RawStdEncoding.DecodeString(s)
}
