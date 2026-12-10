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

func TestWhitespaceAPIKeyEnvIgnored(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "telecine.yaml")
	const fileKey = "deadbeefdeadbeefdeadbeefdeadbeef"
	yamlContent := "host: 127.0.0.1\nport: 7878\ndata_dir: " + dir + "\napi_key: " + fileKey + "\n"
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	cfg, err := config.LoadWithEnv(yamlPath, func(k string) (string, bool) {
		if k == "TELECINE_API_KEY" {
			return "   \t\n ", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadWithEnv with whitespace TELECINE_API_KEY: %v", err)
	}
	if cfg.APIKey != fileKey {
		t.Fatalf("APIKey = %q, want file key %q", cfg.APIKey, fileKey)
	}
	if cfg.APIKeyManagedByEnv() {
		t.Fatalf("expected APIKeyManagedByEnv() == false for whitespace-only TELECINE_API_KEY")
	}
}

func TestSaveAPIKeyPreservesImplicitDBPathWithEnvDataDir(t *testing.T) {
	for _, ext := range []string{".yaml", ".toml"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			envDataDir := filepath.Join(dir, "env-data")
			cfgPath := filepath.Join(dir, "config"+ext)

			lookup := func(k string) (string, bool) {
				if k == "TELECINE_DATA_DIR" {
					return envDataDir, true
				}
				return "", false
			}

			// First-run load with TELECINE_DATA_DIR and no explicit db_path on disk.
			initial, err := config.LoadWithEnv(cfgPath, lookup)
			if err != nil {
				t.Fatalf("initial LoadWithEnv: %v", err)
			}
			wantDB := filepath.Join(envDataDir, "telecine.db")
			if initial.DBPath != wantDB {
				t.Fatalf("initial DBPath = %q, want %q", initial.DBPath, wantDB)
			}

			// Rotate the API key using SaveAPIKey with Default() (as host config & migration do).
			const rotatedKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			if err := config.SaveAPIKey(cfgPath, config.Default(), rotatedKey); err != nil {
				t.Fatalf("SaveAPIKey: %v", err)
			}

			rawAfter, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read config after SaveAPIKey: %v", err)
			}
			if strings.Contains(string(rawAfter), "db_path") {
				t.Fatalf("expected db_path to remain omitted after SaveAPIKey, got:\n%s", string(rawAfter))
			}

			// Reload with the same TELECINE_DATA_DIR override: must still resolve DB under envDataDir.
			reloaded, err := config.LoadWithEnv(cfgPath, lookup)
			if err != nil {
				t.Fatalf("reload LoadWithEnv: %v", err)
			}
			if reloaded.APIKey != rotatedKey {
				t.Fatalf("reloaded APIKey = %q, want %q", reloaded.APIKey, rotatedKey)
			}
			if reloaded.DBPath != wantDB {
				t.Fatalf("reloaded DBPath = %q, want %q (env data dir)", reloaded.DBPath, wantDB)
			}

			// Also verify SaveAPIKey with a baseCfg containing an env-derived DBPath still keeps
			// an existing file's omitted db_path implicit.
			const rotatedKey2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			if err := config.SaveAPIKey(cfgPath, reloaded, rotatedKey2); err != nil {
				t.Fatalf("SaveAPIKey with derived baseCfg: %v", err)
			}
			rawAfter2, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read config after second SaveAPIKey: %v", err)
			}
			if strings.Contains(string(rawAfter2), "db_path") {
				t.Fatalf("expected db_path to stay omitted when updating existing file, got:\n%s", string(rawAfter2))
			}

			// Explicit db_path in the file must still be preserved across rotations.
			explicitDB := filepath.Join(dir, "explicit.db")
			explicitCfg := config.Default()
			explicitCfg.APIKey = rotatedKey2
			explicitCfg.DBPath = explicitDB
			if err := config.Save(cfgPath, explicitCfg); err != nil {
				t.Fatalf("Save explicit config: %v", err)
			}
			const rotatedKey3 = "cccccccccccccccccccccccccccccccc"
			if err := config.SaveAPIKey(cfgPath, config.Default(), rotatedKey3); err != nil {
				t.Fatalf("SaveAPIKey explicit: %v", err)
			}
			reloadedExplicit, err := config.LoadWithEnv(cfgPath, lookup)
			if err != nil {
				t.Fatalf("reload explicit LoadWithEnv: %v", err)
			}
			if reloadedExplicit.APIKey != rotatedKey3 || reloadedExplicit.DBPath != explicitDB {
				t.Fatalf("explicit config mismatch: key=%q db=%q, want key=%q db=%q",
					reloadedExplicit.APIKey, reloadedExplicit.DBPath, rotatedKey3, explicitDB)
			}
		})
	}
}

func TestSaveAPIKeyEmptyFileAndRejectsWhitespaceDBPath(t *testing.T) {
	for _, ext := range []string{".yaml", ".toml"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			envDataDir := filepath.Join(dir, "env-data")
			cfgPath := filepath.Join(dir, "empty"+ext)
			if err := os.WriteFile(cfgPath, []byte("   \n\t\n"), 0o600); err != nil {
				t.Fatalf("write empty config: %v", err)
			}

			// Passing a baseCfg that has an env-derived DBPath must NOT bake db_path into an
			// existing empty config file.
			baseWithDerived := config.Default()
			baseWithDerived.DataDir = envDataDir
			baseWithDerived.DBPath = filepath.Join(envDataDir, "telecine.db")
			baseWithDerived.TMDBAPIKey = "env-only-secret"
			const newKey = "1234567890abcdef1234567890abcdef"
			if err := config.SaveAPIKey(cfgPath, baseWithDerived, newKey); err != nil {
				t.Fatalf("SaveAPIKey on empty file: %v", err)
			}
			raw, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read saved config: %v", err)
			}
			if strings.Contains(string(raw), "db_path") {
				t.Fatalf("expected empty config file to have no explicit db_path, got:\n%s", string(raw))
			}
			if strings.Contains(string(raw), "env-only-secret") {
				t.Fatalf("expected empty config file not to bake baseCfg env secrets, got:\n%s", string(raw))
			}

			lookup := func(k string) (string, bool) {
				if k == "TELECINE_DATA_DIR" {
					return envDataDir, true
				}
				return "", false
			}
			reloaded, err := config.LoadWithEnv(cfgPath, lookup)
			if err != nil {
				t.Fatalf("LoadWithEnv after SaveAPIKey on empty file: %v", err)
			}
			wantDB := filepath.Join(envDataDir, "telecine.db")
			if reloaded.APIKey != newKey || reloaded.DBPath != wantDB {
				t.Fatalf("reloaded mismatch: key=%q db=%q, want key=%q db=%q", reloaded.APIKey, reloaded.DBPath, newKey, wantDB)
			}

			// A whitespace-only db_path is rejected by LoadWithEnv, so SaveAPIKey and
			// SaveAuthCredentials must also reject it instead of persisting an unloadable file.
			wsPath := filepath.Join(dir, "whitespace-db"+ext)
			wsBase := config.Default()
			wsBase.DBPath = "   "
			if err := config.SaveAPIKey(wsPath, wsBase, newKey); err == nil {
				t.Fatalf("expected SaveAPIKey to reject whitespace-only baseCfg.DBPath")
			}
			if _, statErr := os.Stat(wsPath); !os.IsNotExist(statErr) {
				t.Fatalf("expected rejected whitespace-db config not to be written, stat err=%v", statErr)
			}

			var wsContent string
			if ext == ".toml" {
				wsContent = "port = 8080\ndata_dir = \"" + filepath.ToSlash(dir) + "\"\ndb_path = \"   \"\napi_key = \"" + newKey + "\"\n"
			} else {
				wsContent = "port: 8080\ndata_dir: " + dir + "\ndb_path: \"   \"\napi_key: " + newKey + "\n"
			}
			if err := os.WriteFile(wsPath, []byte(wsContent), 0o600); err != nil {
				t.Fatalf("write whitespace db_path file: %v", err)
			}
			if _, err := config.LoadWithEnv(wsPath, nil); err == nil {
				t.Fatalf("expected LoadWithEnv to reject whitespace-only db_path")
			}
			if err := config.SaveAPIKey(wsPath, config.Default(), "fedcba0987654321fedcba0987654321"); err == nil {
				t.Fatalf("expected SaveAPIKey to reject file containing whitespace-only db_path")
			}
			if err := config.SaveAuthCredentials(wsPath, "admin", "hash", config.AuthMethodForms); err == nil {
				t.Fatalf("expected SaveAuthCredentials to reject file containing whitespace-only db_path")
			}
		})
	}
}

func TestLoadWithEnvAndInitDoesNotWriteInvalidEffectiveConfig(t *testing.T) {
	t.Parallel()
	for _, apiKey := range []string{"", "environment-test-key"} {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "telecine.yaml")
		lookup := func(name string) (string, bool) {
			switch name {
			case "TELECINE_PORT":
				return "0", true
			case "TELECINE_API_KEY":
				return apiKey, apiKey != ""
			default:
				return "", false
			}
		}
		if _, err := config.LoadWithEnvAndInit(cfgPath, lookup, config.InitOverrides{DBPath: filepath.Join(dir, "custom.db")}); err == nil {
			t.Fatal("expected validation error for effective port 0")
		}
		if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid first-run configuration wrote a config file: %v", err)
		}
	}
}

func TestLoadWithEnvAndInitExplicitOverrides(t *testing.T) {
	dir := t.TempDir()
	explicitDataDir := filepath.Join(dir, "library")
	cfgPath := filepath.Join(explicitDataDir, "config.yaml")
	envLookup := func(k string) (string, bool) {
		switch k {
		case "TELECINE_TMDB_API_KEY":
			return "env-tmdb-secret", true
		case "TELECINE_DATA_DIR":
			return filepath.Join(dir, "transient-env-dir"), true
		default:
			return "", false
		}
	}

	// First run with explicit InitOverrides.DataDir persists explicitDataDir without baking env vars or db_path.
	cfg, err := config.LoadWithEnvAndInit(cfgPath, envLookup, config.InitOverrides{
		DataDir: explicitDataDir,
	})
	if err != nil {
		t.Fatalf("LoadWithEnvAndInit: %v", err)
	}
	if cfg.TMDBAPIKey != "env-tmdb-secret" {
		t.Fatalf("expected env override in runtime cfg, got %q", cfg.TMDBAPIKey)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read written config: %v", err)
	}
	if strings.Contains(string(raw), "env-tmdb-secret") || strings.Contains(string(raw), "transient-env-dir") {
		t.Fatalf("expected env overrides not baked into config file, got:\n%s", string(raw))
	}
	if strings.Contains(string(raw), "db_path") {
		t.Fatalf("expected implicit db_path omitted when only DataDir was specified, got:\n%s", string(raw))
	}

	// Loading the generated config without env or flags must resolve to explicitDataDir/telecine.db.
	emptyEnv := func(string) (string, bool) { return "", false }
	reloaded, err := config.LoadWithEnv(cfgPath, emptyEnv)
	if err != nil {
		t.Fatalf("reload LoadWithEnv: %v", err)
	}
	wantDB := filepath.Join(explicitDataDir, "telecine.db")
	if reloaded.DataDir != explicitDataDir || reloaded.DBPath != wantDB {
		t.Fatalf("reloaded DataDir=%q DBPath=%q, want DataDir=%q DBPath=%q", reloaded.DataDir, reloaded.DBPath, explicitDataDir, wantDB)
	}

	// Existing config files must not be overwritten by InitOverrides on subsequent loads.
	reloaded2, err := config.LoadWithEnvAndInit(cfgPath, emptyEnv, config.InitOverrides{
		DataDir: filepath.Join(dir, "other"),
		DBPath:  filepath.Join(dir, "other.db"),
	})
	if err != nil {
		t.Fatalf("reload2 LoadWithEnvAndInit: %v", err)
	}
	if reloaded2.DataDir != explicitDataDir || reloaded2.DBPath != wantDB {
		t.Fatalf("existing file was unexpectedly overridden: DataDir=%q DBPath=%q", reloaded2.DataDir, reloaded2.DBPath)
	}

	// First run with explicit DBPath override and TELECINE_API_KEY must still persist the DB override
	// without writing the environment API key to disk.
	envKeyCfgPath := filepath.Join(dir, "env-key-init", "config.yaml")
	explicitDB := filepath.Join(dir, "custom", "imported.db")
	const envAPIKey = "11223344556677889900aabbccddeeff"
	envWithKey := func(k string) (string, bool) {
		if k == "TELECINE_API_KEY" {
			return envAPIKey, true
		}
		return "", false
	}
	initCfg, err := config.LoadWithEnvAndInit(envKeyCfgPath, envWithKey, config.InitOverrides{
		DBPath: explicitDB,
	})
	if err != nil {
		t.Fatalf("LoadWithEnvAndInit with env key: %v", err)
	}
	if initCfg.DBPath != explicitDB || initCfg.APIKey != envAPIKey {
		t.Fatalf("unexpected runtime cfg: DBPath=%q APIKey=%q", initCfg.DBPath, initCfg.APIKey)
	}
	rawEnvInit, err := os.ReadFile(envKeyCfgPath)
	if err != nil {
		t.Fatalf("expected config file persisted for explicit DBPath init override: %v", err)
	}
	if strings.Contains(string(rawEnvInit), envAPIKey) {
		t.Fatalf("environment API key must not be persisted on disk, got:\n%s", string(rawEnvInit))
	}
	reloadedEnvKey, err := config.LoadWithEnv(envKeyCfgPath, envWithKey)
	if err != nil {
		t.Fatalf("reload LoadWithEnv with env key: %v", err)
	}
	if reloadedEnvKey.DBPath != explicitDB {
		t.Fatalf("reloaded DBPath = %q, want %q", reloadedEnvKey.DBPath, explicitDB)
	}
}

func TestNormalizeURLBase(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"/", ""},
		{"///", ""},
		{"media", "/media"},
		{"/media", "/media"},
		{"media/", "/media"},
		{"/media/", "/media"},
		{"//media", "/media"},
		{"///media///", "/media"},
		{"//media/sub/", "/media/sub"},
	}
	for _, tc := range cases {
		if got := config.NormalizeURLBase(tc.in); got != tc.want {
			t.Errorf("NormalizeURLBase(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsSensitiveKey(t *testing.T) {
	sensitive := []string{
		"apikey",
		" api_key ",
		"X-Api-Key",
		"\tpassword\n",
		"client_secret",
		"refresh-token",
		"custom_api_key",
	}
	for _, k := range sensitive {
		if !config.IsSensitiveKey(k) {
			t.Errorf("IsSensitiveKey(%q) = false, want true", k)
		}
	}
	nonsensitive := []string{"", " ", "query", "category", "limit", "offset"}
	for _, k := range nonsensitive {
		if config.IsSensitiveKey(k) {
			t.Errorf("IsSensitiveKey(%q) = true, want false", k)
		}
	}
}
