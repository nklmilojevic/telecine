package config_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
)

func TestHashAndVerifyPassword(t *testing.T) {
	if _, err := config.HashPassword(""); err == nil {
		t.Fatalf("expected empty password to error")
	}
	if _, err := config.HashPassword("   "); err == nil {
		t.Fatalf("expected whitespace-only password to error")
	}
	if _, err := config.HashPassword(strings.Repeat("a", 1025)); err == nil {
		t.Fatalf("expected oversized password to error")
	}

	h1, err := config.HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	h2, err := config.HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword 2: %v", err)
	}
	if h1 == h2 {
		t.Fatalf("expected unique salts per hash call")
	}
	if !strings.HasPrefix(h1, "pbkdf2-sha256$600000$") {
		t.Fatalf("unexpected hash format: %q", h1)
	}
	if len(strings.Split(h1, "$")) != 4 {
		t.Fatalf("expected 4 $-separated fields in %q", h1)
	}

	if !config.VerifyPassword("correct-horse-battery-staple", h1) {
		t.Fatalf("expected valid password to verify")
	}
	if config.VerifyPassword("wrong-password", h1) {
		t.Fatalf("expected wrong password to fail verification")
	}
	if config.VerifyPassword("", h1) || config.VerifyPassword("correct-horse-battery-staple", "") {
		t.Fatalf("expected empty password or hash to fail verification")
	}
	for _, badHash := range []string{
		"invalid",
		"bcrypt$10$abc$def",
		"pbkdf2-sha256$0$abc$def",
		"pbkdf2-sha256$99999999$abc$def",
		"pbkdf2-sha256$600000$!!!$def",
	} {
		if config.VerifyPassword("password", badHash) {
			t.Fatalf("expected malformed hash %q to fail verification", badHash)
		}
	}
}

func TestSignAndVerifySessionToken(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	exp := now.Add(7 * 24 * time.Hour)
	secret := config.SessionSecret("api-key-1", "pbkdf2-sha256$600000$salt$dk")

	token := config.SignSessionToken("alice", secret, exp)
	if token == "" {
		t.Fatalf("expected non-empty session token")
	}

	if !config.VerifySessionToken(token, "alice", secret, now) {
		t.Fatalf("expected fresh token to verify")
	}
	if !config.VerifySessionToken(token, "alice", secret, exp.Add(-time.Second)) {
		t.Fatalf("expected token 1s before expiry to verify")
	}
	if config.VerifySessionToken(token, "alice", secret, exp) {
		t.Fatalf("expected token at exact expiry to fail")
	}
	if config.VerifySessionToken(token, "alice", secret, exp.Add(time.Minute)) {
		t.Fatalf("expected expired token to fail")
	}
	if config.VerifySessionToken(token, "bob", secret, now) {
		t.Fatalf("expected wrong username to fail")
	}

	// Tamper token
	tampered := token[:len(token)-2] + "aa"
	if tampered == token {
		tampered = token[:len(token)-2] + "bb"
	}
	if config.VerifySessionToken(tampered, "alice", secret, now) {
		t.Fatalf("expected tampered token to fail")
	}

	// Changing password hash or API key invalidates prior tokens
	rotatedPassSecret := config.SessionSecret("api-key-1", "pbkdf2-sha256$600000$salt2$dk2")
	if config.VerifySessionToken(token, "alice", rotatedPassSecret, now) {
		t.Fatalf("expected token to fail after password hash change")
	}
	rotatedKeySecret := config.SessionSecret("api-key-2", "pbkdf2-sha256$600000$salt$dk")
	if config.VerifySessionToken(token, "alice", rotatedKeySecret, now) {
		t.Fatalf("expected token to fail after API key rotation")
	}
	if config.SessionSecret("", "hash") != "" || config.SessionSecret("key", "") != "" {
		t.Fatalf("expected SessionSecret with empty input to return empty")
	}
}

func TestEnvPasswordLoadingAndRedaction(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	plainPass := "super-secret-kubernetes-pass-9876"

	env := map[string]string{
		"TELECINE_DATA_DIR":      dir,
		"TELECINE_AUTH_USERNAME": "k8sadmin",
		"TELECINE_AUTH_PASSWORD": plainPass,
	}
	cfg, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}

	if cfg.AuthMethod != config.AuthMethodForms {
		t.Fatalf("expected default auth_method forms, got %q", cfg.AuthMethod)
	}
	if cfg.AuthUsername != "k8sadmin" {
		t.Fatalf("expected auth_username k8sadmin, got %q", cfg.AuthUsername)
	}
	if !config.VerifyPassword(plainPass, cfg.AuthPasswordHash) {
		t.Fatalf("expected TELECINE_AUTH_PASSWORD to hash into AuthPasswordHash")
	}

	// Plaintext password must NEVER be written to config.yaml.
	rawDisk, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if strings.Contains(string(rawDisk), plainPass) {
		t.Fatalf("config.yaml must never contain plaintext password")
	}

	// Plaintext password must be registered in Secrets() and scrubbed by Redactor.
	redactor := config.NewRedactor(cfg.Secrets()...)
	var logBuf bytes.Buffer
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&logBuf, nil), redactor))
	logger.Info("booting with env", slog.String("detail", "pass="+plainPass+" hash="+cfg.AuthPasswordHash))
	logged := logBuf.String()
	if strings.Contains(logged, plainPass) || strings.Contains(logged, cfg.AuthPasswordHash) {
		t.Fatalf("logs leaked plaintext password or hash: %s", logged)
	}

	// Explicit AuthPasswordHash takes precedence over TELECINE_AUTH_PASSWORD.
	preHash, err := config.HashPassword("precomputed-hash-pw")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	env2 := map[string]string{
		"TELECINE_DATA_DIR":           dir,
		"TELECINE_AUTH_METHOD":        "external",
		"TELECINE_AUTH_USERNAME":      "proxyuser",
		"TELECINE_AUTH_PASSWORD_HASH": preHash,
		"TELECINE_AUTH_PASSWORD":      "ignored-plaintext",
	}
	cfg2, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		v, ok := env2[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadWithEnv 2: %v", err)
	}
	if cfg2.AuthMethod != config.AuthMethodExternal {
		t.Fatalf("expected auth_method external, got %q", cfg2.AuthMethod)
	}
	if cfg2.AuthPasswordHash != preHash {
		t.Fatalf("expected explicit hash to take precedence over TELECINE_AUTH_PASSWORD")
	}

	// TELECINE_AUTH_PASSWORD overrides a file-persisted auth_password_hash.
	fileHash, err := config.HashPassword("stale-file-password")
	if err != nil {
		t.Fatalf("HashPassword file: %v", err)
	}
	if err := config.SaveAuthCredentials(cfgPath, "fileadmin", fileHash, config.AuthMethodForms); err != nil {
		t.Fatalf("SaveAuthCredentials: %v", err)
	}
	// Retaining the persisted file hash when TELECINE_AUTH_PASSWORD matches it
	// keeps existing signed browser sessions valid across restarts.
	envMatching := map[string]string{
		"TELECINE_DATA_DIR":      dir,
		"TELECINE_AUTH_PASSWORD": "stale-file-password",
	}
	cfgSame, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		v, ok := envMatching[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadWithEnv matching password: %v", err)
	}
	if cfgSame.AuthPasswordHash != fileHash {
		t.Fatalf("expected matching TELECINE_AUTH_PASSWORD to preserve persisted AuthPasswordHash %q, got %q", fileHash, cfgSame.AuthPasswordHash)
	}

	// TELECINE_AUTH_PASSWORD overrides a file-persisted auth_password_hash when it differs.
	envOverride := map[string]string{
		"TELECINE_DATA_DIR":      dir,
		"TELECINE_AUTH_PASSWORD": "rotated-env-password",
	}
	cfg3, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		v, ok := envOverride[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadWithEnv 3: %v", err)
	}
	if !config.VerifyPassword("rotated-env-password", cfg3.AuthPasswordHash) {
		t.Fatalf("expected TELECINE_AUTH_PASSWORD to override file-persisted auth_password_hash")
	}
	if config.VerifyPassword("stale-file-password", cfg3.AuthPasswordHash) {
		t.Fatalf("expected stale file password to no longer verify when TELECINE_AUTH_PASSWORD is set")
	}

	// Explicit TELECINE_AUTH_PASSWORD_HASH still wins over TELECINE_AUTH_PASSWORD when file hash exists.
	envBoth := map[string]string{
		"TELECINE_DATA_DIR":           dir,
		"TELECINE_AUTH_PASSWORD_HASH": preHash,
		"TELECINE_AUTH_PASSWORD":      "ignored-env-password",
	}
	cfg4, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		v, ok := envBoth[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadWithEnv 4: %v", err)
	}
	if cfg4.AuthPasswordHash != preHash {
		t.Fatalf("expected TELECINE_AUTH_PASSWORD_HASH to take precedence over TELECINE_AUTH_PASSWORD even with file hash")
	}
}

func TestSaveAuthCredentials(t *testing.T) {
	for _, ext := range []string{".yaml", ".toml"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config"+ext)

			initial, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
				if k == "TELECINE_DATA_DIR" {
					return dir, true
				}
				return "", false
			})
			if err != nil {
				t.Fatalf("initial LoadWithEnv: %v", err)
			}

			hash, err := config.HashPassword("my-secret-pw")
			if err != nil {
				t.Fatalf("HashPassword: %v", err)
			}

			if err := config.SaveAuthCredentials(cfgPath, "alice", hash, config.AuthMethodForms); err != nil {
				t.Fatalf("SaveAuthCredentials: %v", err)
			}

			info, err := os.Stat(cfgPath)
			if err != nil {
				t.Fatalf("stat config: %v", err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
			}

			reloaded, err := config.LoadWithEnv(cfgPath, nil)
			if err != nil {
				t.Fatalf("reload config: %v", err)
			}
			if reloaded.APIKey != initial.APIKey {
				t.Fatalf("api_key changed: %q != %q", reloaded.APIKey, initial.APIKey)
			}
			if reloaded.AuthUsername != "alice" || reloaded.AuthPasswordHash != hash || reloaded.AuthMethod != config.AuthMethodForms {
				t.Fatalf("unexpected auth fields after reload: %+v", reloaded)
			}
		})
	}

	dir := t.TempDir()
	if err := config.SaveAuthCredentials(filepath.Join(dir, "bad.yaml"), "alice", "hash", "bogus"); err == nil {
		t.Fatalf("expected invalid auth_method to error")
	}
}
