package main

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/prowlarrimport"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	_ "modernc.org/sqlite"
)

func TestVersionAndUnknownSubcommand(t *testing.T) {
	t.Run("version", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"version"}, &stdout, &stderr, nil)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{version, commit, buildDate, runtime.Version()} {
			if !strings.Contains(out, want) {
				t.Fatalf("version output %q missing %q", out, want)
			}
		}
	})

	t.Run("unknown subcommand", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"bogus"}, &stdout, &stderr, nil)
		if code == 0 {
			t.Fatalf("expected non-zero exit code for unknown subcommand")
		}
		if !strings.Contains(stderr.String(), "Usage: telecine") {
			t.Fatalf("expected usage message in stderr, got %q", stderr.String())
		}
	})

	t.Run("no subcommand", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), nil, &stdout, &stderr, nil)
		if code == 0 {
			t.Fatalf("expected non-zero exit code when no subcommand is provided")
		}
		if !strings.Contains(stderr.String(), "Usage: telecine") {
			t.Fatalf("expected usage message in stderr, got %q", stderr.String())
		}
	})
}

func TestConfigLoadingAndOverrides(t *testing.T) {
	t.Run("defaults to data-dir config.yaml and recomputes default DBPath", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "custom-data")
		opts, err := parseServeOptions([]string{"--data-dir", dataDir, "--host", "127.0.0.1", "--port", "9090"}, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("parseServeOptions: %v", err)
		}

		cfg, cfgPath, err := loadAndOverrideConfig(opts, func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatalf("loadAndOverrideConfig: %v", err)
		}

		wantCfgPath := filepath.Join(dataDir, "config.yaml")
		if cfgPath != wantCfgPath {
			t.Fatalf("configPath = %q, want %q", cfgPath, wantCfgPath)
		}
		if cfg.Host != "127.0.0.1" || cfg.Port != 9090 || cfg.DataDir != dataDir {
			t.Fatalf("unexpected overrides: %+v", cfg)
		}
		wantDBPath := filepath.Join(dataDir, "telecine.db")
		if cfg.DBPath != wantDBPath {
			t.Fatalf("DBPath = %q, want %q", cfg.DBPath, wantDBPath)
		}
		if len(cfg.APIKey) != 32 {
			t.Fatalf("expected generated 32-char APIKey, got %q", cfg.APIKey)
		}
		if _, err := os.Stat(wantCfgPath); err != nil {
			t.Fatalf("expected config file at %q: %v", wantCfgPath, err)
		}
	})

	t.Run("respects TELECINE_CONFIG and preserves explicit DBPath", func(t *testing.T) {
		dir := t.TempDir()
		envCfgPath := filepath.Join(dir, "env-config.yaml")
		explicitDB := filepath.Join(dir, "explicit.db")
		newDataDir := filepath.Join(dir, "other-data")

		opts, err := parseServeOptions([]string{"--data-dir", newDataDir}, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("parseServeOptions: %v", err)
		}
		env := map[string]string{
			"TELECINE_CONFIG":  envCfgPath,
			"TELECINE_DB_PATH": explicitDB,
		}
		cfg, cfgPath, err := loadAndOverrideConfig(opts, func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		})
		if err != nil {
			t.Fatalf("loadAndOverrideConfig: %v", err)
		}
		if cfgPath != envCfgPath {
			t.Fatalf("configPath = %q, want %q", cfgPath, envCfgPath)
		}
		if cfg.DBPath != explicitDB {
			t.Fatalf("DBPath = %q, want explicit %q", cfg.DBPath, explicitDB)
		}
	})
}

func TestSeedDefaultsIdempotent(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := seedDefaults(ctx, st); err != nil {
		t.Fatalf("seedDefaults first run: %v", err)
	}
	if err := seedDefaults(ctx, st); err != nil {
		t.Fatalf("seedDefaults second run: %v", err)
	}

	qDefs, err := st.ReadQueries().ListQualityDefinitions(ctx)
	if err != nil {
		t.Fatalf("ListQualityDefinitions: %v", err)
	}
	if len(qDefs) != len(domain.DefaultQualityDefinitions()) {
		t.Fatalf("quality_definitions count = %d, want %d", len(qDefs), len(domain.DefaultQualityDefinitions()))
	}

	profiles, err := st.ReadQueries().ListQualityProfiles(ctx)
	if err != nil {
		t.Fatalf("ListQualityProfiles: %v", err)
	}
	if len(profiles) != 2 {
		t.Fatalf("quality_profiles count = %d, want 2 (movie + series)", len(profiles))
	}
	if profiles[0].MediaType != string(domain.MediaTypeMovie) || profiles[1].MediaType != string(domain.MediaTypeSeries) {
		t.Fatalf("unexpected default profile media types: %q, %q", profiles[0].MediaType, profiles[1].MediaType)
	}
	p := profiles[0]
	if p.Name != "HD-1080p" {
		t.Fatalf("default profile name = %q, want HD-1080p", p.Name)
	}
	if p.MinUpgradeFormatScore != 1 {
		t.Fatalf("MinUpgradeFormatScore = %d, want 1", p.MinUpgradeFormatScore)
	}
	if p.LanguageID != int64(domain.LanguageOriginal.ID) {
		t.Fatalf("LanguageID = %d, want %d", p.LanguageID, domain.LanguageOriginal.ID)
	}

	var items []domain.QualityProfileItem
	if err := json.Unmarshal([]byte(p.ItemsJson), &items); err != nil {
		t.Fatalf("unmarshal profile items: %v", err)
	}
	if len(items) == 0 {
		t.Fatalf("expected non-empty profile items")
	}
}

func TestServeLifecycleAndTempCleanup(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	rootDir := filepath.Join(dir, "movies")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	if err := os.MkdirAll(rootDir, 0o750); err != nil {
		t.Fatalf("mkdir rootDir: %v", err)
	}

	// Pre-populate stale temp files in dataDir and in a seeded DB root folder.
	staleDataTmp := filepath.Join(dataDir, "stale.telecine.tmp")
	staleRootTmp := filepath.Join(rootDir, "partial.telecine.tmp")
	if err := os.WriteFile(staleDataTmp, []byte("tmp"), 0o600); err != nil {
		t.Fatalf("write stale data tmp: %v", err)
	}
	if err := os.WriteFile(staleRootTmp, []byte("tmp"), 0o600); err != nil {
		t.Fatalf("write stale root tmp: %v", err)
	}

	dbPath := filepath.Join(dataDir, "telecine.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("pre-open store: %v", err)
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(context.Background(), sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close pre-open store: %v", err)
	}

	port := allocateFreePort(t)
	opts, err := parseServeOptions([]string{
		"--data-dir", dataDir,
		"--host", "127.0.0.1",
		"--port", fmt.Sprintf("%d", port),
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parseServeOptions: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logBuf syncBuffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(ctx, opts, &logBuf, func(string) (string, bool) { return "", false })
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(10 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/ping", nil)
		resp, gerr := client.Do(req)
		if gerr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		cancel()
		t.Fatalf("server did not become ready on %s; logs:\n%s", baseURL, logBuf.String())
	}

	// Verify stale temp files were cleaned up on startup.
	if _, err := os.Stat(staleDataTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp file %q to be deleted", staleDataTmp)
	}
	if _, err := os.Stat(staleRootTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp file %q to be deleted", staleRootTmp)
	}

	// Verify API key was persisted and protects /api without appearing in logs.
	cfg, err := config.Load(filepath.Join(dataDir, "config.yaml"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	reqUnauth, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/api", nil)
	respUnauth, err := client.Do(reqUnauth)
	if err != nil {
		t.Fatalf("GET /api unauth: %v", err)
	}
	_ = respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api unauth status = %d, want 401", respUnauth.StatusCode)
	}

	reqAuth, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/api", nil)
	reqAuth.Header.Set("X-Api-Key", cfg.APIKey)
	respAuth, err := client.Do(reqAuth)
	if err != nil {
		t.Fatalf("GET /api auth: %v", err)
	}
	_ = respAuth.Body.Close()
	if respAuth.StatusCode != http.StatusOK {
		t.Fatalf("GET /api auth status = %d, want 200", respAuth.StatusCode)
	}

	cancel()
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("runServe returned error: %v", serveErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for runServe shutdown")
	}

	if strings.Contains(logBuf.String(), cfg.APIKey) {
		t.Fatalf("logs leaked raw API key")
	}
}

func allocateFreePort(t *testing.T) int {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected addr type %T", ln.Addr())
	}
	return addr.Port
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func buildCLITestSonarrFixtures(t *testing.T, apiKey string) (dbPath, configXMLPath, zipPath string, zipBytes []byte) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "sonarr.db")
	configXMLPath = filepath.Join(dir, "config.xml")
	zipPath = filepath.Join(dir, "sonarr_backup.zip")

	cfgXML := `<Config><ApiKey>` + apiKey + `</ApiKey><Port>8989</Port><UrlBase>/sonarr</UrlBase></Config>`
	if err := os.WriteFile(configXMLPath, []byte(cfgXML), 0o600); err != nil {
		t.Fatalf("write sonarr config.xml: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open sonarr.db: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, FormatItems TEXT NOT NULL, UpgradeAllowed INTEGER, MinFormatScore INTEGER NOT NULL, CutoffFormatScore INTEGER NOT NULL, MinUpgradeFormatScore INTEGER NOT NULL DEFAULT 1);
CREATE TABLE Series (Id INTEGER PRIMARY KEY AUTOINCREMENT, TvdbId INTEGER NOT NULL, ImdbId TEXT, Title TEXT NOT NULL, TitleSlug TEXT, CleanTitle TEXT, SortTitle TEXT, Status INTEGER NOT NULL, Overview TEXT, Monitored INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL, SeasonFolder INTEGER NOT NULL, SeriesType INTEGER NOT NULL, Network TEXT, Path TEXT NOT NULL, RootFolderPath TEXT, Year INTEGER NOT NULL, Runtime INTEGER NOT NULL, Images TEXT NOT NULL, Genres TEXT, Tags TEXT, Added DATETIME, Ratings TEXT, Certification TEXT, UseSceneNumbering INTEGER NOT NULL, OriginalLanguage INTEGER NOT NULL DEFAULT 1, Seasons TEXT NOT NULL, AlternateTitles TEXT);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("exec sonarr ddl: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO RootFolders (Id, Path) VALUES (1, '/tv')`,
		`INSERT INTO Tags (Id, Label) VALUES (1, 'sci-fi')`,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore) VALUES (1, 'WEB-1080p', 3, '[{"quality":3,"items":[],"allowed":true}]', 1, '[]', 1, 0, 0, 1)`,
		`INSERT INTO Series (Id, TvdbId, ImdbId, Title, TitleSlug, CleanTitle, SortTitle, Status, Overview, Monitored, QualityProfileId, SeasonFolder, SeriesType, Network, Path, RootFolderPath, Year, Runtime, Images, Genres, Tags, Added, Ratings, Certification, UseSceneNumbering, OriginalLanguage, Seasons, AlternateTitles) VALUES (1, 81189, 'tt0903747', 'Breaking Bad', 'breaking-bad', 'breakingbad', 'breaking bad', 1, 'Overview', 1, 1, 1, 0, 'AMC', '/tv/Breaking Bad', '/tv', 2008, 45, '[]', '["Drama"]', '[1]', '2024-01-01 00:00:00Z', '{"votes":10,"value":9.5}', 'TV-MA', 0, 1, '[{"seasonNumber":1,"monitored":true}]', '[]')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec sonarr stmt: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sonarr db: %v", err)
	}

	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read sonarr.db: %v", err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{
		"sonarr.db":  rawDB,
		"config.xml": []byte(cfgXML),
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	zipBytes = buf.Bytes()
	if err := os.WriteFile(zipPath, zipBytes, 0o600); err != nil {
		t.Fatalf("write sonarr_backup.zip: %v", err)
	}
	return dbPath, configXMLPath, zipPath, zipBytes
}

func buildCLITestProwlarrFixtures(t *testing.T, apiKey string) (dbPath, configXMLPath, zipPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "prowlarr.db")
	configXMLPath = filepath.Join(dir, "config.xml")
	zipPath = filepath.Join(dir, "prowlarr_backup.zip")

	cfgXML := `<Config><ApiKey>` + apiKey + `</ApiKey><Port>9696</Port><UrlBase></UrlBase></Config>`
	if err := os.WriteFile(configXMLPath, []byte(cfgXML), 0o600); err != nil {
		t.Fatalf("write prowlarr config.xml: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open prowlarr.db: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE Indexers (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, Enable INTEGER NOT NULL, Priority INTEGER NOT NULL DEFAULT 25, Tags TEXT);
CREATE TABLE IndexerProxies (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, Tags TEXT);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("exec prowlarr ddl: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO Tags (Id, Label) VALUES (1, 'public')`,
		`INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, Enable, Priority, Tags) VALUES (1, 'CLITorznab', 'Torznab', '{"baseUrl":"https://tracker.example","apiPath":"/api","apiKey":"cli-idx-secret"}', 'TorznabSettings', 1, 15, '[1]')`,
		`INSERT INTO IndexerProxies (Id, Name, Implementation, Settings, ConfigContract, Tags) VALUES (1, 'CLIFlare', 'FlareSolverr', '{"host":"http://flaresolverr:8191","requestTimeout":60}', 'FlareSolverrSettings', '[1]')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec prowlarr stmt: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close prowlarr db: %v", err)
	}

	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read prowlarr.db: %v", err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{
		"prowlarr.db": rawDB,
		"config.xml":  []byte(cfgXML),
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := os.WriteFile(zipPath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write prowlarr_backup.zip: %v", err)
	}
	return dbPath, configXMLPath, zipPath
}

func TestImportSonarrAndProwlarrCLI(t *testing.T) {
	t.Run("import-sonarr dry-run and live preserve-api-key", func(t *testing.T) {
		const sonarrKey = "sonarrclikey00112233445566778899"
		dbPath, cfgXMLPath, zipPath, _ := buildCLITestSonarrFixtures(t, sonarrKey)
		dataDir := filepath.Join(t.TempDir(), "telecine-data")
		cfgPath := filepath.Join(dataDir, "config.yaml")

		var stdout, stderr bytes.Buffer
		dryCode := run(context.Background(), []string{
			"import-sonarr",
			"--from-db", zipPath,
			"--data-dir", dataDir,
			"--config", cfgPath,
			"--dry-run",
			"--preserve-api-key",
			"--json",
		}, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if dryCode != 0 {
			t.Fatalf("import-sonarr dry-run code=%d stderr=%s", dryCode, stderr.String())
		}
		var dryRep sonarrimport.Report
		if err := json.Unmarshal(stdout.Bytes(), &dryRep); err != nil {
			t.Fatalf("decode sonarr dry-run report: %v\nout=%s", err, stdout.String())
		}
		if !dryRep.DryRun || dryRep.Counts.Series.Created != 1 || dryRep.APIKeyPreserved {
			t.Fatalf("unexpected sonarr dry-run report: %+v", dryRep)
		}
		if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
			t.Fatalf("dry-run must not create config.yaml, stat err=%v", err)
		}

		stdout.Reset()
		stderr.Reset()
		liveCode := run(context.Background(), []string{
			"import-sonarr",
			"--from-db", dbPath,
			"--config-xml", cfgXMLPath,
			"--data-dir", dataDir,
			"--config", cfgPath,
			"--preserve-api-key",
			"--json",
		}, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if liveCode != 0 {
			t.Fatalf("import-sonarr live code=%d stderr=%s", liveCode, stderr.String())
		}
		var liveRep sonarrimport.Report
		if err := json.Unmarshal(stdout.Bytes(), &liveRep); err != nil {
			t.Fatalf("decode sonarr live report: %v", err)
		}
		if liveRep.DryRun || liveRep.Counts.Series.Created != 1 || !liveRep.APIKeyPreserved {
			t.Fatalf("unexpected sonarr live report: %+v", liveRep)
		}
		persisted, err := config.LoadWithEnv(cfgPath, func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatalf("load config.yaml: %v", err)
		}
		if persisted.APIKey != sonarrKey {
			t.Fatalf("persisted APIKey = %q, want %q", persisted.APIKey, sonarrKey)
		}
	})

	t.Run("import-prowlarr dry-run and live", func(t *testing.T) {
		const prowlarrKey = "prowlarrclikey001122334455667788"
		dbPath, cfgXMLPath, zipPath := buildCLITestProwlarrFixtures(t, prowlarrKey)
		dataDir := filepath.Join(t.TempDir(), "telecine-data")
		cfgPath := filepath.Join(dataDir, "config.yaml")

		var stdout, stderr bytes.Buffer
		dryCode := run(context.Background(), []string{
			"import-prowlarr",
			"--from-db", zipPath,
			"--data-dir", dataDir,
			"--config", cfgPath,
			"--dry-run",
			"--json",
		}, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if dryCode != 0 {
			t.Fatalf("import-prowlarr dry-run code=%d stderr=%s", dryCode, stderr.String())
		}
		var dryRep prowlarrimport.Report
		if err := json.Unmarshal(stdout.Bytes(), &dryRep); err != nil {
			t.Fatalf("decode prowlarr dry-run report: %v", err)
		}
		if !dryRep.DryRun || dryRep.Counts.Indexers.Created != 1 || dryRep.Counts.IndexerProxies.Created != 1 {
			t.Fatalf("unexpected prowlarr dry-run report: %+v", dryRep)
		}

		stdout.Reset()
		stderr.Reset()
		liveCode := run(context.Background(), []string{
			"import-prowlarr",
			"--from-db", dbPath,
			"--config-xml", cfgXMLPath,
			"--data-dir", dataDir,
			"--config", cfgPath,
			"--preserve-api-key",
		}, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if liveCode != 0 {
			t.Fatalf("import-prowlarr live code=%d stderr=%s", liveCode, stderr.String())
		}
		if !strings.Contains(stdout.String(), "Prowlarr import complete") {
			t.Fatalf("expected human-readable summary, got:\n%s", stdout.String())
		}
		persisted, err := config.LoadWithEnv(cfgPath, func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatalf("load config.yaml: %v", err)
		}
		if persisted.APIKey != prowlarrKey {
			t.Fatalf("persisted APIKey = %q, want %q", persisted.APIKey, prowlarrKey)
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), []string{"import-sonarr"}, &stdout, &stderr, nil); code != 2 {
			t.Fatalf("missing source code = %d, want 2", code)
		}
		stderr.Reset()
		if code := run(context.Background(), []string{"import-prowlarr", "--from-url", "http://localhost:9696"}, &stdout, &stderr, nil); code != 2 {
			t.Fatalf("missing from-api-key code = %d, want 2", code)
		}
	})
}

func TestServeUnifiedRoutingAndSonarrPort(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}

	mainPort := allocateFreePort(t)
	sonarrPort := allocateFreePort(t)
	for sonarrPort == mainPort {
		sonarrPort = allocateFreePort(t)
	}

	opts, err := parseServeOptions([]string{
		"--data-dir", dataDir,
		"--host", "127.0.0.1",
		"--port", fmt.Sprintf("%d", mainPort),
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parseServeOptions: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logBuf syncBuffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(ctx, opts, &logBuf, func(k string) (string, bool) {
			if k == "TELECINE_SONARR_PORT" {
				return fmt.Sprintf("%d", sonarrPort), true
			}
			return "", false
		})
	}()

	mainBase := fmt.Sprintf("http://127.0.0.1:%d", mainPort)
	sonarrBase := fmt.Sprintf("http://127.0.0.1:%d", sonarrPort)
	client := &http.Client{Timeout: 3 * time.Second}

	waitReady := func(url string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
			resp, gerr := client.Do(req)
			if gerr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		cancel()
		t.Fatalf("server did not become ready at %s; logs:\n%s", url, logBuf.String())
	}

	waitReady(mainBase + "/ping")
	waitReady(sonarrBase + "/ping")

	cfg, err := config.Load(filepath.Join(dataDir, "config.yaml"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	apiKey := cfg.APIKey

	doGet := func(url string, key string) (int, string, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", url, err)
		}
		if key != "" {
			req.Header.Set("X-Api-Key", key)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), body
	}

	// 1. Verify Radarr root & /radarr prefix
	for _, path := range []string{"/api/v3/system/status", "/radarr/api/v3/system/status"} {
		if code, _, _ := doGet(mainBase+path, ""); code != http.StatusUnauthorized {
			t.Fatalf("unauth GET %s = %d, want 401", path, code)
		}
		code, _, body := doGet(mainBase+path, apiKey)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d, body=%s", path, code, string(body))
		}
		var sys struct {
			AppName string `json:"appName"`
		}
		if err := json.Unmarshal(body, &sys); err != nil || sys.AppName != "Radarr" {
			t.Fatalf("GET %s appName=%q (err=%v)", path, sys.AppName, err)
		}
	}

	// 2. Verify Sonarr under /sonarr on main port AND root on sonarr_port
	for _, tc := range []struct {
		url         string
		wantURLBase string
	}{
		{url: mainBase + "/sonarr/api/v3/system/status", wantURLBase: "/sonarr"},
		{url: sonarrBase + "/api/v3/system/status", wantURLBase: ""},
	} {
		if code, _, _ := doGet(tc.url, ""); code != http.StatusUnauthorized {
			t.Fatalf("unauth GET %s = %d, want 401", tc.url, code)
		}
		code, _, body := doGet(tc.url, apiKey)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d, body=%s", tc.url, code, string(body))
		}
		var sys struct {
			AppName string `json:"appName"`
			URLBase string `json:"urlBase"`
		}
		if err := json.Unmarshal(body, &sys); err != nil || sys.AppName != "Sonarr" || sys.URLBase != tc.wantURLBase {
			t.Fatalf("GET %s got=%+v (err=%v), want AppName=Sonarr URLBase=%q", tc.url, sys, err, tc.wantURLBase)
		}
	}

	// 3. Verify Prowlarr under /prowlarr and Torznab /prowlarr/all/api?t=caps
	if code, _, _ := doGet(mainBase+"/prowlarr/api/v1/system/status", ""); code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /prowlarr/api/v1/system/status = %d, want 401", code)
	}
	code, _, body := doGet(mainBase+"/prowlarr/api/v1/system/status", apiKey)
	if code != http.StatusOK {
		t.Fatalf("GET /prowlarr/api/v1/system/status = %d, body=%s", code, string(body))
	}
	var pSys struct {
		AppName string `json:"appName"`
		URLBase string `json:"urlBase"`
	}
	if err := json.Unmarshal(body, &pSys); err != nil || pSys.AppName != "Prowlarr" || pSys.URLBase != "/prowlarr" {
		t.Fatalf("GET /prowlarr/api/v1/system/status got=%+v (err=%v)", pSys, err)
	}

	capsCode, capsCT, capsBody := doGet(mainBase+"/prowlarr/all/api?t=caps&apikey="+apiKey, "")
	if capsCode != http.StatusOK || !strings.Contains(capsCT, "application/xml") || !strings.Contains(string(capsBody), "<caps>") {
		t.Fatalf("GET /prowlarr/all/api?t=caps code=%d ct=%q body=%s", capsCode, capsCT, string(capsBody))
	}

	// 4. Verify SPA routes are not hijacked and return HTML 200
	for _, spaPath := range []string{"/", "/series", "/calendar", "/migration"} {
		spaCode, spaCT, _ := doGet(mainBase+spaPath, "")
		if spaCode != http.StatusOK || !strings.Contains(spaCT, "text/html") {
			t.Fatalf("GET SPA %s code=%d ct=%q, want 200 text/html", spaPath, spaCode, spaCT)
		}
	}

	// 5. Verify Sonarr migration with preserveApiKey rotates live key across Radarr, Sonarr, and Prowlarr!
	const rotatedKey = "rotatedkey00112233445566778899aa"
	_, _, _, zipBytes := buildCLITestSonarrFixtures(t, rotatedKey)
	var mpBody bytes.Buffer
	mw := multipart.NewWriter(&mpBody)
	_ = mw.WriteField("dryRun", "false")
	_ = mw.WriteField("preserveApiKey", "true")
	fw, err := mw.CreateFormFile("file", "sonarr_backup.zip")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write(zipBytes)
	_ = mw.Close()

	migReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, mainBase+"/api/v3/migration/sonarr", &mpBody)
	migReq.Header.Set("Content-Type", mw.FormDataContentType())
	migReq.Header.Set("X-Api-Key", apiKey)
	migResp, err := client.Do(migReq)
	if err != nil {
		t.Fatalf("POST /api/v3/migration/sonarr: %v", err)
	}
	migBody, _ := io.ReadAll(migResp.Body)
	_ = migResp.Body.Close()
	if migResp.StatusCode != http.StatusOK || !strings.Contains(string(migBody), rotatedKey) {
		t.Fatalf("POST /api/v3/migration/sonarr status=%d body=%s", migResp.StatusCode, string(migBody))
	}

	for _, checkURL := range []string{
		mainBase + "/api/v3/system/status",
		mainBase + "/radarr/api/v3/system/status",
		mainBase + "/sonarr/api/v3/system/status",
		mainBase + "/prowlarr/api/v1/system/status",
		sonarrBase + "/api/v3/system/status",
	} {
		if oldC, _, _ := doGet(checkURL, apiKey); oldC != http.StatusUnauthorized {
			t.Fatalf("old key still accepted on %s: code=%d", checkURL, oldC)
		}
		if newC, _, _ := doGet(checkURL, rotatedKey); newC != http.StatusOK {
			t.Fatalf("rotated key rejected on %s: code=%d", checkURL, newC)
		}
	}

	cancel()
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("runServe returned error: %v", serveErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for dual-listener runServe shutdown")
	}

	if strings.Contains(logBuf.String(), apiKey) || strings.Contains(logBuf.String(), rotatedKey) {
		t.Fatalf("logs leaked API key")
	}
}

func TestSeedDefaultQualityProfilePerMediaType(t *testing.T) {
	ctx := context.Background()

	openFresh := func(t *testing.T) *store.Store {
		t.Helper()
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}

	t.Run("empty store seeds both movie and series profiles idempotently", func(t *testing.T) {
		st := openFresh(t)
		if err := seedDefaultQualityProfile(ctx, st); err != nil {
			t.Fatalf("first seedDefaultQualityProfile: %v", err)
		}
		if err := seedDefaultQualityProfile(ctx, st); err != nil {
			t.Fatalf("second seedDefaultQualityProfile: %v", err)
		}

		movies, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeMovie))
		if err != nil {
			t.Fatalf("ListQualityProfilesByMediaType(movie): %v", err)
		}
		series, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeSeries))
		if err != nil {
			t.Fatalf("ListQualityProfilesByMediaType(series): %v", err)
		}
		if len(movies) != 1 || movies[0].Name != "HD-1080p" {
			t.Fatalf("expected 1 movie HD-1080p profile, got %+v", movies)
		}
		if len(series) != 1 || series[0].Name != "HD-1080p" {
			t.Fatalf("expected 1 series HD-1080p profile, got %+v", series)
		}
	})

	t.Run("existing movie profile still seeds missing series profile", func(t *testing.T) {
		st := openFresh(t)
		if _, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
			Name:                  "Imported-4K",
			MediaType:             string(domain.MediaTypeMovie),
			UpgradeAllowed:        1,
			Cutoff:                int64(domain.QualityBluray2160p.ID),
			ItemsJson:             "[]",
			MinFormatScore:        0,
			CutoffFormatScore:     0,
			MinUpgradeFormatScore: 1,
			FormatItemsJson:       "[]",
			LanguageID:            int64(domain.LanguageOriginal.ID),
		}); err != nil {
			t.Fatalf("create movie profile: %v", err)
		}

		if err := seedDefaultQualityProfile(ctx, st); err != nil {
			t.Fatalf("seedDefaultQualityProfile: %v", err)
		}

		movies, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeMovie))
		if err != nil {
			t.Fatalf("ListQualityProfilesByMediaType(movie): %v", err)
		}
		series, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeSeries))
		if err != nil {
			t.Fatalf("ListQualityProfilesByMediaType(series): %v", err)
		}
		if len(movies) != 1 || movies[0].Name != "Imported-4K" {
			t.Fatalf("expected existing movie profile untouched, got %+v", movies)
		}
		if len(series) != 1 || series[0].Name != "HD-1080p" {
			t.Fatalf("expected missing series HD-1080p profile seeded, got %+v", series)
		}
	})

	t.Run("existing series profile still seeds missing movie profile", func(t *testing.T) {
		st := openFresh(t)
		if _, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
			Name:                  "Imported-TV",
			MediaType:             string(domain.MediaTypeSeries),
			UpgradeAllowed:        1,
			Cutoff:                int64(domain.QualityWEBDL1080p.ID),
			ItemsJson:             "[]",
			MinFormatScore:        0,
			CutoffFormatScore:     0,
			MinUpgradeFormatScore: 1,
			FormatItemsJson:       "[]",
			LanguageID:            int64(domain.LanguageOriginal.ID),
		}); err != nil {
			t.Fatalf("create series profile: %v", err)
		}

		if err := seedDefaultQualityProfile(ctx, st); err != nil {
			t.Fatalf("seedDefaultQualityProfile: %v", err)
		}

		movies, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeMovie))
		if err != nil {
			t.Fatalf("ListQualityProfilesByMediaType(movie): %v", err)
		}
		series, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeSeries))
		if err != nil {
			t.Fatalf("ListQualityProfilesByMediaType(series): %v", err)
		}
		if len(movies) != 1 || movies[0].Name != "HD-1080p" {
			t.Fatalf("expected missing movie HD-1080p profile seeded, got %+v", movies)
		}
		if len(series) != 1 || series[0].Name != "Imported-TV" {
			t.Fatalf("expected existing series profile untouched, got %+v", series)
		}
	})
}

func TestTVCommandAdapterTranslatesCommandConflict(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tv-cmd-conflict.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus())
	runner.RegisterHandler(scheduler.CommandDownloadedEpisodesScan, func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})
	adapter := &tvCommandAdapter{runner: runner}

	scanPath := filepath.Join(t.TempDir(), "downloads", "show")
	if _, err := adapter.EnqueueCommand(ctx, "DownloadedEpisodesScan", map[string]any{
		"path":       scanPath,
		"importMode": "Copy",
	}); err != nil {
		t.Fatalf("first EnqueueCommand: %v", err)
	}

	_, err = adapter.EnqueueCommand(ctx, "DownloadedEpisodesScan", map[string]any{
		"path":       scanPath,
		"importMode": "Move",
	})
	if !errors.Is(err, sonarr.ErrCommandConflict) {
		t.Fatalf("conflicting EnqueueCommand err = %v, want errors.Is(sonarr.ErrCommandConflict)", err)
	}
	if !errors.Is(err, scheduler.ErrCommandConflict) {
		t.Fatalf("conflicting EnqueueCommand err = %v, want errors.Is(scheduler.ErrCommandConflict)", err)
	}
	if count := strings.Count(err.Error(), "conflicting active command"); count != 1 {
		t.Fatalf("conflicting EnqueueCommand err = %q, want prefix once (got %d)", err.Error(), count)
	}
	if !strings.Contains(err.Error(), "importMode") {
		t.Fatalf("conflicting EnqueueCommand err = %q, want importMode details preserved", err.Error())
	}
}

func TestServeRefusesToStartOverAPendingJournalGroup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory that keeps the group pending")
	}
	ctx := context.Background()
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Startup recovery may change only its roots, the data directory
	// among them, so the interrupted import lives there.
	lib := filepath.Join(dataDir, "lib")
	src := filepath.Join(dataDir, "movie.mkv")
	if err := os.WriteFile(src, []byte("release"), 0o644); err != nil {
		t.Fatal(err)
	}

	// An interrupted import: its intent is recorded and its link published,
	// but the process never closed the group.
	st, err := store.Open(ctx, filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(st, fsjournal.OS{}, fsjournal.WithRoots(dataDir)).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, filepath.Join(lib, "movie.mkv"), fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// Rollback cannot unlink the published file, so the group stays pending.
	if err := os.Chmod(lib, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lib, 0o750) })

	opts, err := parseServeOptions([]string{
		"--data-dir", dataDir,
		"--host", "127.0.0.1",
		"--port", fmt.Sprintf("%d", allocateFreePort(t)),
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var logBuf syncBuffer
	err = runServe(runCtx, opts, &logBuf, func(string) (string, bool) { return "", false })
	if !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("runServe = %v, want fsjournal.ErrPending; logs:\n%s", err, logBuf.String())
	}
}
