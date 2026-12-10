package config

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"
)

const tempFileSuffix = ".telecine.tmp"

// Config holds runtime configuration for telecine.
type Config struct {
	Host               string `yaml:"host" toml:"host"`
	Port               int    `yaml:"port" toml:"port"`
	SonarrPort         int    `yaml:"sonarr_port" toml:"sonarr_port"`
	URLBase            string `yaml:"url_base" toml:"url_base"`
	ApplicationURL     string `yaml:"application_url,omitempty" toml:"application_url,omitempty"`
	DataDir            string `yaml:"data_dir" toml:"data_dir"`
	DBPath             string `yaml:"db_path" toml:"db_path"`
	APIKey             string `yaml:"api_key" toml:"api_key"`
	AuthMethod         string `yaml:"auth_method,omitempty" toml:"auth_method,omitempty"`
	AuthUsername       string `yaml:"auth_username,omitempty" toml:"auth_username,omitempty"`
	AuthPasswordHash   string `yaml:"auth_password_hash,omitempty" toml:"auth_password_hash,omitempty"`
	LogLevel           string `yaml:"log_level" toml:"log_level"`
	TMDBAPIKey         string `yaml:"tmdb_api_key" toml:"tmdb_api_key"`
	TMDBBaseURL        string `yaml:"tmdb_base_url" toml:"tmdb_base_url"`
	SkyHookBaseURL     string `yaml:"skyhook_base_url" toml:"skyhook_base_url"`
	FFprobePath        string `yaml:"ffprobe_path" toml:"ffprobe_path"`
	authPasswordSecret string `yaml:"-" toml:"-"`
}

// Default returns a Config populated with safe defaults.
func Default() Config {
	return Config{
		Host:           "0.0.0.0",
		Port:           8080,
		SonarrPort:     0,
		DataDir:        "./data",
		AuthMethod:     AuthMethodForms,
		LogLevel:       "info",
		TMDBBaseURL:    "https://api.themoviedb.org/3",
		SkyHookBaseURL: "https://skyhook.sonarr.tv/v1/tvdb",
		FFprobePath:    "ffprobe",
	}
}

// Load reads configuration from path (YAML or .toml), applies TELECINE_* environment overrides,
// generates and atomically persists a 32-char hex API key on first run when missing, and validates fields.
func Load(path string) (Config, error) {
	return LoadWithEnv(path, os.LookupEnv)
}

// LoadWithEnv behaves like Load using the provided environment lookup function.
func LoadWithEnv(path string, lookupEnv func(string) (string, bool)) (Config, error) {
	cfg := Default()
	fileExists := false

	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return Config{}, fmt.Errorf("read config %q: %w", path, err)
			}
		} else {
			fileExists = true
			if err := decodeConfigFile(path, raw, &cfg); err != nil {
				return Config{}, fmt.Errorf("parse config %q: %w", path, err)
			}
		}
	}

	// Keep a copy of file-sourced config before applying env overrides so persisting
	// a generated API key does not bake transient env overrides into disk.
	fileCfg := cfg

	if err := applyEnvOverrides(&cfg, lookupEnv); err != nil {
		return Config{}, err
	}

	if strings.TrimSpace(cfg.APIKey) == "" {
		key, err := GenerateAPIKey()
		if err != nil {
			return Config{}, fmt.Errorf("generate api key: %w", err)
		}
		cfg.APIKey = key
		fileCfg.APIKey = key
		if path != "" {
			if err := writeConfigAtomic(path, fileCfg); err != nil {
				return Config{}, fmt.Errorf("persist generated api key: %w", err)
			}
		}
	} else if !fileExists && path != "" && fileCfg.APIKey != "" {
		// unreachable since fileExists=false means fileCfg.APIKey == ""
		_ = fileExists
	}

	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(cfg.DataDir, "telecine.db")
	}
	cfg.URLBase = normalizeURLBase(cfg.URLBase)
	if norm, ok := NormalizeAuthMethod(cfg.AuthMethod); ok {
		cfg.AuthMethod = norm
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Save validates cfg and writes it atomically to path (YAML or .toml).
func Save(path string, cfg Config) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return errors.New("config path must not be empty")
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	return writeConfigAtomic(trimmed, cfg)
}

// SaveAPIKey loads any existing config file at path on top of baseCfg, updates APIKey, and saves atomically.
func SaveAPIKey(path string, baseCfg Config, newAPIKey string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return errors.New("config path must not be empty")
	}
	cfg := baseCfg
	if raw, err := os.ReadFile(trimmed); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if derr := decodeConfigFile(trimmed, raw, &cfg); derr != nil {
			return fmt.Errorf("decode %q: %w", trimmed, derr)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cfg.APIKey = strings.TrimSpace(newAPIKey)
	if strings.TrimSpace(cfg.DBPath) == "" {
		if strings.TrimSpace(baseCfg.DBPath) != "" {
			cfg.DBPath = baseCfg.DBPath
		} else if strings.TrimSpace(cfg.DataDir) != "" {
			cfg.DBPath = filepath.Join(cfg.DataDir, "telecine.db")
		}
	}
	return Save(trimmed, cfg)
}

// SaveAuthCredentials atomically updates auth_username, auth_password_hash, and auth_method
// in configPath (YAML or .toml) while preserving api_key and all other settings.
func SaveAuthCredentials(configPath, username, passwordHash, authMethod string) error {
	trimmed := strings.TrimSpace(configPath)
	if trimmed == "" {
		return errors.New("config path must not be empty")
	}
	normMethod, ok := NormalizeAuthMethod(authMethod)
	if !ok {
		return fmt.Errorf("invalid auth_method %q: must be one of forms, none, external", authMethod)
	}

	cfg := Default()
	if raw, err := os.ReadFile(trimmed); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if derr := decodeConfigFile(trimmed, raw, &cfg); derr != nil {
			return fmt.Errorf("decode %q: %w", trimmed, derr)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	cfg.AuthUsername = strings.TrimSpace(username)
	cfg.AuthPasswordHash = strings.TrimSpace(passwordHash)
	cfg.AuthMethod = normMethod

	if strings.TrimSpace(cfg.APIKey) == "" {
		key, err := GenerateAPIKey()
		if err != nil {
			return fmt.Errorf("generate api key: %w", err)
		}
		cfg.APIKey = key
	}
	if strings.TrimSpace(cfg.DBPath) == "" && strings.TrimSpace(cfg.DataDir) != "" {
		cfg.DBPath = filepath.Join(cfg.DataDir, "telecine.db")
	}
	cfg.URLBase = normalizeURLBase(cfg.URLBase)
	return Save(trimmed, cfg)
}

// Validate checks configuration invariants.
func (c Config) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid port %d: must be between 1 and 65535", c.Port)
	}
	if c.SonarrPort < 0 || c.SonarrPort > 65535 {
		return fmt.Errorf("invalid sonarr_port %d: must be 0 or between 1 and 65535", c.SonarrPort)
	}
	if c.SonarrPort != 0 && c.SonarrPort == c.Port {
		return fmt.Errorf("sonarr_port %d must not match port %d", c.SonarrPort, c.Port)
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("data_dir must not be empty")
	}
	if strings.TrimSpace(c.DBPath) == "" {
		return errors.New("db_path must not be empty")
	}
	if strings.TrimSpace(c.APIKey) == "" {
		return errors.New("api_key must not be empty")
	}
	if _, ok := NormalizeAuthMethod(c.AuthMethod); !ok {
		return fmt.Errorf("invalid auth_method %q: must be one of forms, none, external", c.AuthMethod)
	}
	return nil
}

// Secrets returns all non-empty secret strings configured in Config for log/error redaction.
func (c Config) Secrets() []string {
	var out []string
	if c.APIKey != "" {
		out = append(out, c.APIKey)
	}
	if c.TMDBAPIKey != "" {
		out = append(out, c.TMDBAPIKey)
	}
	if c.AuthPasswordHash != "" {
		out = append(out, c.AuthPasswordHash)
	}
	if c.authPasswordSecret != "" {
		out = append(out, c.authPasswordSecret)
	}
	return out
}

// GenerateAPIKey generates a cryptographically random 32-character lowercase hex API key.
func GenerateAPIKey() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// VerifyAPIKey compares provided and expected API keys in constant time.
// Empty keys are always rejected.
func VerifyAPIKey(provided, expected string) bool {
	if provided == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

func decodeConfigFile(path string, raw []byte, cfg *Config) error {
	if strings.EqualFold(filepath.Ext(path), ".toml") {
		_, err := toml.Decode(string(raw), cfg)
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return yaml.Unmarshal(raw, cfg)
}

func encodeConfigFile(path string, cfg Config) ([]byte, error) {
	if strings.EqualFold(filepath.Ext(path), ".toml") {
		var sb strings.Builder
		if err := toml.NewEncoder(&sb).Encode(cfg); err != nil {
			return nil, err
		}
		return []byte(sb.String()), nil
	}
	return yaml.Marshal(cfg)
}

func writeConfigAtomic(path string, cfg Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}

	data, err := encodeConfigFile(path, cfg)
	if err != nil {
		return err
	}

	tmpPath := path + tempFileSuffix
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func applyEnvOverrides(cfg *Config, lookupEnv func(string) (string, bool)) error {
	if lookupEnv == nil {
		return nil
	}

	if v, ok := lookupEnv("TELECINE_HOST"); ok && v != "" {
		cfg.Host = v
	}
	if v, ok := lookupEnv("TELECINE_PORT"); ok && v != "" {
		p, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid TELECINE_PORT %q: %w", v, err)
		}
		cfg.Port = p
	}
	if v, ok := lookupEnv("TELECINE_SONARR_PORT"); ok && v != "" {
		p, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid TELECINE_SONARR_PORT %q: %w", v, err)
		}
		cfg.SonarrPort = p
	}
	if v, ok := lookupEnv("TELECINE_URL_BASE"); ok {
		cfg.URLBase = v
	}
	if v, ok := lookupEnv("TELECINE_APPLICATION_URL"); ok && strings.TrimSpace(v) != "" {
		cfg.ApplicationURL = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	if v, ok := lookupEnv("TELECINE_DATA_DIR"); ok && v != "" {
		cfg.DataDir = v
	}
	if v, ok := lookupEnv("TELECINE_DB_PATH"); ok && v != "" {
		cfg.DBPath = v
	}
	if v, ok := lookupEnv("TELECINE_API_KEY"); ok && v != "" {
		cfg.APIKey = v
	}
	if v, ok := lookupEnv("TELECINE_AUTH_METHOD"); ok && strings.TrimSpace(v) != "" {
		cfg.AuthMethod = strings.TrimSpace(v)
	}
	if v, ok := lookupEnv("TELECINE_AUTH_USERNAME"); ok && strings.TrimSpace(v) != "" {
		cfg.AuthUsername = strings.TrimSpace(v)
	}
	hasEnvPasswordHash := false
	if v, ok := lookupEnv("TELECINE_AUTH_PASSWORD_HASH"); ok && strings.TrimSpace(v) != "" {
		cfg.AuthPasswordHash = strings.TrimSpace(v)
		hasEnvPasswordHash = true
	}
	if v, ok := lookupEnv("TELECINE_AUTH_PASSWORD"); ok && strings.TrimSpace(v) != "" {
		cfg.authPasswordSecret = v
		if !hasEnvPasswordHash && !VerifyPassword(v, cfg.AuthPasswordHash) {
			hash, err := HashPassword(v)
			if err != nil {
				return fmt.Errorf("hash TELECINE_AUTH_PASSWORD: %w", err)
			}
			cfg.AuthPasswordHash = hash
		}
	}
	if v, ok := lookupEnv("TELECINE_LOG_LEVEL"); ok && v != "" {
		cfg.LogLevel = v
	}
	if v, ok := lookupEnv("TELECINE_TMDB_API_KEY"); ok && v != "" {
		cfg.TMDBAPIKey = v
	}
	if v, ok := lookupEnv("TELECINE_TMDB_BASE_URL"); ok && v != "" {
		cfg.TMDBBaseURL = v
	}
	if v, ok := lookupEnv("TELECINE_SKYHOOK_BASE_URL"); ok && v != "" {
		cfg.SkyHookBaseURL = v
	}
	if v, ok := lookupEnv("TELECINE_FFPROBE_PATH"); ok && v != "" {
		cfg.FFprobePath = v
	}
	return nil
}

func normalizeURLBase(base string) string {
	base = strings.TrimSpace(base)
	if base == "" || base == "/" {
		return ""
	}
	if !strings.HasPrefix(base, "/") {
		base = "/" + base
	}
	return strings.TrimRight(base, "/")
}
