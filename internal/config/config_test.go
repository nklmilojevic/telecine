package config_test

import (
	"bytes"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
)

func TestLoadYAMLAndEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "telecine.yaml")
	yamlContent := `
host: 127.0.0.1
port: 8989
url_base: telecine/
data_dir: /var/lib/telecine
api_key: deadbeefdeadbeefdeadbeefdeadbeef
log_level: debug
tmdb_api_key: tmdb-secret-123
ffprobe_path: /usr/local/bin/ffprobe
`
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	env := map[string]string{
		"TELECINE_PORT":          "9090",
		"TELECINE_LOG_LEVEL":     "warn",
		"TELECINE_DB_PATH":       filepath.Join(dir, "override.db"),
		"TELECINE_TMDB_BASE_URL": "https://tmdb-proxy.internal/3",
	}
	cfg, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}

	if cfg.Host != "127.0.0.1" {
		t.Fatalf("unexpected host: %s", cfg.Host)
	}
	if cfg.Port != 9090 {
		t.Fatalf("expected env override port 9090, got %d", cfg.Port)
	}
	if cfg.URLBase != "/telecine" {
		t.Fatalf("expected normalized URLBase /telecine, got %q", cfg.URLBase)
	}
	if cfg.LogLevel != "warn" {
		t.Fatalf("expected env override log_level warn, got %q", cfg.LogLevel)
	}
	if cfg.DBPath != filepath.Join(dir, "override.db") {
		t.Fatalf("expected env override db_path, got %q", cfg.DBPath)
	}
	if cfg.TMDBBaseURL != "https://tmdb-proxy.internal/3" {
		t.Fatalf("expected env override tmdb_base_url, got %q", cfg.TMDBBaseURL)
	}
	if cfg.APIKey != "deadbeefdeadbeefdeadbeefdeadbeef" {
		t.Fatalf("unexpected api key: %q", cfg.APIKey)
	}
}

func TestLoadTOML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "telecine.toml")
	tomlContent := `
host = "127.0.0.1"
port = 7879
data_dir = "/tmp/telecine-data"
api_key = "0123456789abcdef0123456789abcdef"
`
	if err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}

	cfg, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("LoadWithEnv TOML: %v", err)
	}
	if cfg.Port != 7879 || cfg.DBPath != filepath.Join("/tmp/telecine-data", "telecine.db") {
		t.Fatalf("unexpected TOML config: %+v", cfg)
	}
}

func TestFirstRunAPIKeyGenerationAndPersistence(t *testing.T) {
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)

	for _, ext := range []string{".yaml", ".toml"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config"+ext)

			// First run: file does not exist yet; env overrides port transiently.
			cfg1, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
				if k == "TELECINE_PORT" {
					return "7999", true
				}
				return "", false
			})
			if err != nil {
				t.Fatalf("first LoadWithEnv: %v", err)
			}
			if !hex32.MatchString(cfg1.APIKey) {
				t.Fatalf("generated API key %q is not 32 lowercase hex chars", cfg1.APIKey)
			}

			info, err := os.Stat(cfgPath)
			if err != nil {
				t.Fatalf("stat persisted config: %v", err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("expected 0600 perms on config file, got %o", info.Mode().Perm())
			}
			if _, err := os.Stat(cfgPath + ".telecine.tmp"); !os.IsNotExist(err) {
				t.Fatalf("temp file should not remain after atomic write")
			}

			// Reload without env override: key must persist, transient port must not be baked in.
			cfg2, err := config.LoadWithEnv(cfgPath, nil)
			if err != nil {
				t.Fatalf("second LoadWithEnv: %v", err)
			}
			if cfg2.APIKey != cfg1.APIKey {
				t.Fatalf("persisted API key changed: %q != %q", cfg2.APIKey, cfg1.APIKey)
			}
			if cfg2.Port != 8080 {
				t.Fatalf("expected persisted default port 8080 (not transient env 7999), got %d", cfg2.Port)
			}
		})
	}
}

func TestVerifyAPIKey(t *testing.T) {
	expected := "0123456789abcdef0123456789abcdef"
	if !config.VerifyAPIKey(expected, expected) {
		t.Fatalf("expected matching keys to verify")
	}
	if config.VerifyAPIKey("0123456789abcdef0123456789abcdee", expected) {
		t.Fatalf("expected mismatched key to fail")
	}
	if config.VerifyAPIKey("short", expected) {
		t.Fatalf("expected different-length key to fail")
	}
	if config.VerifyAPIKey("", "") {
		t.Fatalf("expected empty keys to be rejected")
	}
	if config.VerifyAPIKey("", expected) || config.VerifyAPIKey(expected, "") {
		t.Fatalf("expected empty provided or expected key to be rejected")
	}
}

func TestRedactionAcrossLogsURLsAndErrors(t *testing.T) {
	apiKey := "supersecretapikey1234567890abcdef"
	tmdbKey := "tmdb_read_token_xyz"
	redactor := config.NewRedactor(apiKey, tmdbKey)

	// URL query params and Bearer tokens in strings.
	rawURL := "https://indexer.example/api?t=search&apikey=abc123&api_key=def456&token=tok999&password=pw1&q=matrix"
	scrubbedURL := redactor.RedactString(rawURL)
	for _, leaked := range []string{"abc123", "def456", "tok999", "pw1"} {
		if strings.Contains(scrubbedURL, leaked) {
			t.Fatalf("URL still leaked %q: %s", leaked, scrubbedURL)
		}
	}
	if !strings.Contains(scrubbedURL, "&q=matrix") {
		t.Fatalf("non-sensitive query param was removed: %s", scrubbedURL)
	}

	rawErr := errors.New("GET https://api.themoviedb.org/3/movie/1?api_key=" + tmdbKey + " failed with Authorization: Bearer eyJhbGciOi.payload.sig and key " + apiKey)
	scrubbedErr := redactor.RedactError(rawErr)
	for _, leaked := range []string{tmdbKey, "eyJhbGciOi.payload.sig", apiKey} {
		if strings.Contains(scrubbedErr.Error(), leaked) {
			t.Fatalf("error still leaked %q: %s", leaked, scrubbedErr.Error())
		}
	}

	// Structured slog RedactingHandler.
	var buf bytes.Buffer
	base := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	logger := slog.New(config.NewRedactingHandler(base, redactor)).With("x-api-key", apiKey)

	logger.Error("request failed for Bearer secretBearer123",
		slog.String("url", "http://localhost:9696/1/api?apikey=prowlarrsecret"),
		slog.String("password", "hunter2"),
		slog.String("token", "tokval"),
		slog.String("secret", "secval"),
		slog.String("authorization", "Bearer rawtoken"),
		slog.Any("err", rawErr),
		slog.Group("nested",
			slog.String("api_key", "nestedkey"),
			slog.String("safe", "ok-value"),
		),
	)

	logged := buf.String()
	for _, leaked := range []string{apiKey, tmdbKey, "secretBearer123", "prowlarrsecret", "hunter2", "tokval", "secval", "rawtoken", "eyJhbGciOi", "nestedkey"} {
		if strings.Contains(logged, leaked) {
			t.Fatalf("log output leaked %q:\n%s", leaked, logged)
		}
	}
	if !strings.Contains(logged, "ok-value") {
		t.Fatalf("expected non-sensitive attribute to remain in log output:\n%s", logged)
	}
}

type secretStringValuer struct {
	val string
}

func (s secretStringValuer) LogValue() slog.Value {
	return slog.StringValue(s.val)
}

type secretGroupValuer struct {
	apiKey string
	rawURL string
	safe   string
}

func (s secretGroupValuer) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("api_key", s.apiKey),
		slog.String("endpoint", s.rawURL),
		slog.String("safe", s.safe),
	)
}

type customStringer struct {
	text string
}

func (c customStringer) String() string {
	return c.text
}

func TestRedactingHandlerLogValuerAndStringer(t *testing.T) {
	secret := "super-secret-value-42"
	redactor := config.NewRedactor(secret)

	parsedURL, err := url.Parse("https://alice:unregisteredUserinfoPass99@indexer.example/api?t=search&apikey=urlsecret123&q=dune")
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}

	var buf bytes.Buffer
	base := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	logger := slog.New(config.NewRedactingHandler(base, redactor)).With(
		slog.Any("with_url", parsedURL),
		slog.Any("with_valuer", secretStringValuer{val: "Bearer withbearer999 " + secret}),
	)

	var nilURL *url.URL
	logger.Info("testing valuer and stringer",
		slog.Any("endpoint_url", parsedURL),
		slog.Any("nil_url", nilURL),
		slog.Any("custom_str", customStringer{text: "Authorization: Bearer custombearer888 " + secret}),
		slog.Any("valuer_str", secretStringValuer{val: "https://host/api?token=valtok777&secret=" + secret}),
		slog.Any("valuer_group", secretGroupValuer{
			apiKey: "groupedkey666",
			rawURL: "https://host/api?api_key=groupedurl555&q=ok",
			safe:   "keep-this",
		}),
	)

	logged := buf.String()
	for _, leaked := range []string{
		secret,
		"unregisteredUserinfoPass99",
		"urlsecret123",
		"withbearer999",
		"custombearer888",
		"valtok777",
		"groupedkey666",
		"groupedurl555",
	} {
		if strings.Contains(logged, leaked) {
			t.Fatalf("log output leaked %q:\n%s", leaked, logged)
		}
	}
	if !strings.Contains(logged, `"nil_url":null`) {
		t.Fatalf("expected nil *url.URL to serialize as null:\n%s", logged)
	}
	if !strings.Contains(logged, "keep-this") || !strings.Contains(logged, "q=dune") {
		t.Fatalf("expected non-sensitive fields to remain:\n%s", logged)
	}
}

func TestSonarrPortAndSkyHookConfig(t *testing.T) {
	def := config.Default()
	if def.SonarrPort != 0 {
		t.Fatalf("expected default SonarrPort 0 (disabled), got %d", def.SonarrPort)
	}
	if def.SkyHookBaseURL != "https://skyhook.sonarr.tv/v1/tvdb" {
		t.Fatalf("unexpected default SkyHookBaseURL: %q", def.SkyHookBaseURL)
	}

	// YAML file + env overrides
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "telecine.yaml")
	yamlContent := `
host: 127.0.0.1
port: 7878
sonarr_port: 8989
skyhook_base_url: http://skyhook.local/v1/tvdb
data_dir: ` + dir + `
api_key: deadbeefdeadbeefdeadbeefdeadbeef
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	cfg, err := config.LoadWithEnv(yamlPath, nil)
	if err != nil {
		t.Fatalf("LoadWithEnv yaml: %v", err)
	}
	if cfg.SonarrPort != 8989 || cfg.SkyHookBaseURL != "http://skyhook.local/v1/tvdb" {
		t.Fatalf("unexpected yaml sonarr/skyhook values: %+v", cfg)
	}

	env := map[string]string{
		"TELECINE_SONARR_PORT":      "9898",
		"TELECINE_SKYHOOK_BASE_URL": "https://mirror.example/tvdb",
	}
	cfgEnv, err := config.LoadWithEnv(yamlPath, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadWithEnv env override: %v", err)
	}
	if cfgEnv.SonarrPort != 9898 || cfgEnv.SkyHookBaseURL != "https://mirror.example/tvdb" {
		t.Fatalf("expected env overrides, got %+v", cfgEnv)
	}

	// TOML loading
	tomlPath := filepath.Join(dir, "telecine.toml")
	tomlContent := `
port = 7878
sonarr_port = 8990
skyhook_base_url = "https://toml-skyhook.local/v1/tvdb"
data_dir = "` + filepath.ToSlash(dir) + `"
api_key = "0123456789abcdef0123456789abcdef"
`
	if err := os.WriteFile(tomlPath, []byte(tomlContent), 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	cfgToml, err := config.LoadWithEnv(tomlPath, nil)
	if err != nil {
		t.Fatalf("LoadWithEnv toml: %v", err)
	}
	if cfgToml.SonarrPort != 8990 || cfgToml.SkyHookBaseURL != "https://toml-skyhook.local/v1/tvdb" {
		t.Fatalf("unexpected toml sonarr/skyhook values: %+v", cfgToml)
	}

	// Validation: collision with Port, out-of-range, invalid env value
	for _, badPort := range []int{-1, 65536, 8080} {
		c := config.Default()
		c.DBPath = filepath.Join(dir, "x.db")
		c.APIKey = "0123456789abcdef0123456789abcdef"
		c.SonarrPort = badPort
		if err := c.Validate(); err == nil {
			t.Fatalf("expected Validate error for SonarrPort=%d (Port=%d)", badPort, c.Port)
		}
	}

	if _, err := config.LoadWithEnv(yamlPath, func(k string) (string, bool) {
		if k == "TELECINE_SONARR_PORT" {
			return "not-a-port", true
		}
		return "", false
	}); err == nil {
		t.Fatalf("expected error for non-integer TELECINE_SONARR_PORT")
	}

	if _, err := config.LoadWithEnv(yamlPath, func(k string) (string, bool) {
		if k == "TELECINE_SONARR_PORT" {
			return "7878", true
		}
		return "", false
	}); err == nil {
		t.Fatalf("expected error when TELECINE_SONARR_PORT collides with Port")
	}
}
