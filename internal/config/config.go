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
	DBPath             string `yaml:"db_path,omitempty" toml:"db_path,omitempty"`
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
	apiKeyFromEnv      bool   `yaml:"-" toml:"-"`
}

// APIKeyManagedByEnv reports whether the effective API key was supplied by TELECINE_API_KEY.
func (c Config) APIKeyManagedByEnv() bool {
	return c.apiKeyFromEnv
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

// InitOverrides holds explicit destination overrides to seed into a newly created
// config file when no config file exists yet, without baking environment overrides.
type InitOverrides struct {
	DataDir string
	DBPath  string
}

// Load reads configuration from path (YAML or .toml), applies TELECINE_* environment overrides,
// generates and atomically persists a 32-char hex API key on first run when missing, and validates fields.
func Load(path string) (Config, error) {
	return LoadWithEnv(path, os.LookupEnv)
}

// LoadWithEnv behaves like Load using the provided environment lookup function.
func LoadWithEnv(path string, lookupEnv func(string) (string, bool)) (Config, error) {
	return LoadWithEnvAndInit(path, lookupEnv, InitOverrides{})
}

// LoadWithEnvAndInit behaves like LoadWithEnv, seeding explicit destination overrides into a
// newly created config file when path does not yet exist. Existing config files and environment
// overrides are never overwritten on disk.
func LoadWithEnvAndInit(path string, lookupEnv func(string) (string, bool), init InitOverrides) (Config, error) {
	return loadWithEnv(path, lookupEnv, init, true, nil)
}

// LoadWithEnvAndInitChecked behaves like LoadWithEnvAndInit, calling check
// with the effective config before the file is written: an error from
// check is returned and the file is left as it was.
func LoadWithEnvAndInitChecked(path string, lookupEnv func(string) (string, bool), init InitOverrides, check func(Config) error) (Config, error) {
	return loadWithEnv(path, lookupEnv, init, true, check)
}

// ReadWithEnv resolves the effective config without generating a key or writing the file.
// A missing API key is allowed until initialization.
func ReadWithEnv(path string, lookupEnv func(string) (string, bool), init InitOverrides) (Config, error) {
	return loadWithEnv(path, lookupEnv, init, false, nil)
}

func loadWithEnv(path string, lookupEnv func(string) (string, bool), init InitOverrides, initialize bool, check func(Config) error) (Config, error) {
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

	hasInitOverrides := false
	if !fileExists {
		if d := strings.TrimSpace(init.DataDir); d != "" {
			cfg.DataDir = d
			hasInitOverrides = true
		}
		if db := strings.TrimSpace(init.DBPath); db != "" {
			cfg.DBPath = db
			hasInitOverrides = true
		}
	}

	// Keep a copy of file-sourced config before applying env overrides so persisting
	// a generated API key or explicit init overrides does not bake transient env overrides into disk.
	fileCfg := cfg

	if err := applyEnvOverrides(&cfg, lookupEnv); err != nil {
		return Config{}, err
	}

	persistReason := ""
	if initialize {
		if strings.TrimSpace(cfg.APIKey) == "" {
			key, err := GenerateAPIKey()
			if err != nil {
				return Config{}, fmt.Errorf("generate api key: %w", err)
			}
			cfg.APIKey = key
			fileCfg.APIKey = key
			persistReason = "generated api key"
		} else if !fileExists && hasInitOverrides {
			persistReason = "initialized config"
		}
	}

	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(cfg.DataDir, "telecine.db")
	}
	cfg.URLBase = NormalizeURLBase(cfg.URLBase)
	if norm, ok := NormalizeAuthMethod(cfg.AuthMethod); ok {
		cfg.AuthMethod = norm
	}

	if err := cfg.validate(initialize); err != nil {
		return Config{}, err
	}
	if check != nil {
		if err := check(cfg); err != nil {
			return Config{}, err
		}
	}
	if path != "" && persistReason != "" {
		if err := writeConfigAtomic(path, fileCfg); err != nil {
			return Config{}, fmt.Errorf("persist %s: %w", persistReason, err)
		}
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

// ReadFileAPIKey reads the persisted API key without applying environment overrides or initializing the file.
func ReadFileAPIKey(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var cfg Config
	if err := decodeConfigFile(path, raw, &cfg); err != nil {
		return "", err
	}
	return cfg.APIKey, nil
}

// SaveAPIKey loads any existing config file at path (falling back to baseCfg when no file exists),
// updates APIKey, and saves atomically while preserving an explicit or omitted db_path on disk.
func SaveAPIKey(path string, baseCfg Config, newAPIKey string) error {
	return saveAPIKey(path, baseCfg, nil, newAPIKey)
}

// ReplaceFileAPIKey updates an existing config only if its key matches expectedKey.
func ReplaceFileAPIKey(path, expectedKey, newAPIKey string) error {
	return saveAPIKey(path, Default(), &expectedKey, newAPIKey)
}

func saveAPIKey(path string, baseCfg Config, expectedKey *string, newAPIKey string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return errors.New("config path must not be empty")
	}
	cfg := baseCfg
	if raw, err := os.ReadFile(trimmed); err == nil {
		cfg = Default()
		if len(strings.TrimSpace(string(raw))) > 0 {
			if derr := decodeConfigFile(trimmed, raw, &cfg); derr != nil {
				return fmt.Errorf("decode %q: %w", trimmed, derr)
			}
		}
	} else if expectedKey != nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if expectedKey != nil && !VerifyAPIKey(cfg.APIKey, *expectedKey) {
		return errors.New("config file API key no longer matches the expected key")
	}
	cfg.APIKey = strings.TrimSpace(newAPIKey)
	return savePreservingImplicitDBPath(trimmed, cfg)
}

// SyncConfigDirectory makes a rename of path durable before a caller commits related state.
func SyncConfigDirectory(path string) error {
	dir, err := os.Open(filepath.Dir(strings.TrimSpace(path)))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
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
	cfg.URLBase = NormalizeURLBase(cfg.URLBase)
	return savePreservingImplicitDBPath(trimmed, cfg)
}

func savePreservingImplicitDBPath(path string, cfg Config) error {
	checkCfg := cfg
	if checkCfg.DBPath == "" && strings.TrimSpace(checkCfg.DataDir) != "" {
		checkCfg.DBPath = filepath.Join(checkCfg.DataDir, "telecine.db")
	}
	if err := checkCfg.Validate(); err != nil {
		return err
	}
	return writeConfigAtomic(path, cfg)
}

// Validate checks configuration invariants.
func (c Config) Validate() error {
	return c.validate(true)
}

func (c Config) validate(requireAPIKey bool) error {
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
	if requireAPIKey && strings.TrimSpace(c.APIKey) == "" {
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
	if v, ok := lookupEnv("TELECINE_API_KEY"); ok && strings.TrimSpace(v) != "" {
		cfg.APIKey = v
		cfg.apiKeyFromEnv = true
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

// NormalizeURLBase normalizes a configured URL base path (e.g. "/telecine" or "").
func NormalizeURLBase(base string) string {
	base = strings.Trim(strings.TrimSpace(base), "/")
	if base == "" {
		return ""
	}
	return "/" + base
}
