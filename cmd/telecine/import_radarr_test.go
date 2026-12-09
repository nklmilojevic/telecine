package main

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
	_ "modernc.org/sqlite"
)

func createCLITestRadarrFixtures(t *testing.T) (dbPath, configXMLPath, zipPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "radarr.db")
	configXMLPath = filepath.Join(dir, "config.xml")
	zipPath = filepath.Join(dir, "radarr_backup_test.zip")

	if err := os.WriteFile(configXMLPath, []byte(`<Config><ApiKey>cafebabecafebabecafebabecafebabe</ApiKey></Config>`), 0o600); err != nil {
		t.Fatalf("write config.xml: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE CustomFormats (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Specifications TEXT NOT NULL, IncludeCustomFormatWhenRenaming INTEGER NOT NULL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, FormatItems TEXT NOT NULL, UpgradeAllowed INTEGER, MinFormatScore INTEGER NOT NULL, CutoffFormatScore INTEGER NOT NULL, MinUpgradeFormatScore INTEGER NOT NULL DEFAULT 1);
CREATE TABLE MovieMetadata (Id INTEGER PRIMARY KEY AUTOINCREMENT, TmdbId INTEGER NOT NULL, ImdbId TEXT, Images TEXT NOT NULL, Genres TEXT, Title TEXT NOT NULL, SortTitle TEXT, CleanTitle TEXT, OriginalTitle TEXT, CleanOriginalTitle TEXT, OriginalLanguage INTEGER NOT NULL, Status INTEGER NOT NULL, LastInfoSync DATETIME, Runtime INTEGER NOT NULL, InCinemas DATETIME, PhysicalRelease DATETIME, DigitalRelease DATETIME, Year INTEGER, SecondaryYear INTEGER, Ratings TEXT, Recommendations TEXT NOT NULL, Certification TEXT, YouTubeTrailerId TEXT, Studio TEXT, Overview TEXT, Website TEXT, Popularity NUMERIC, CollectionTmdbId INTEGER, CollectionTitle TEXT, Keywords TEXT);
CREATE TABLE Movies (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL, Monitored INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL, Added DATETIME, Tags TEXT, AddOptions TEXT, MovieFileId INTEGER NOT NULL, MinimumAvailability INTEGER NOT NULL, MovieMetadataId INTEGER NOT NULL, LastSearchTime DATETIME);
CREATE TABLE DownloadClients (Id INTEGER PRIMARY KEY AUTOINCREMENT, Enable INTEGER NOT NULL, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT NOT NULL, Priority INTEGER NOT NULL DEFAULT 1, RemoveCompletedDownloads INTEGER NOT NULL DEFAULT 1, RemoveFailedDownloads INTEGER NOT NULL DEFAULT 1, Tags TEXT);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("ddl: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO RootFolders (Id, Path) VALUES (1, '/movies')`,
		`INSERT INTO Tags (Id, Label) VALUES (1, 'uhd')`,
		`INSERT INTO CustomFormats (Id, Name, Specifications, IncludeCustomFormatWhenRenaming) VALUES (1, 'HDR10', '[{"type":"ReleaseTitleSpecification","body":{"name":"HDR10","value":"HDR10","negate":false,"required":true}}]', 0)`,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore) VALUES (1, 'UHD', 19, '[{"quality":19,"items":[],"allowed":true}]', 1, '[{"format":1,"score":100}]', 1, 0, 100, 1)`,
		`INSERT INTO MovieMetadata (Id, TmdbId, ImdbId, Images, Genres, Title, OriginalLanguage, Status, Runtime, Year, Recommendations) VALUES (1, 27205, 'tt1375666', '[]', '["Sci-Fi"]', 'Inception', 1, 3, 148, 2010, '[]')`,
		`INSERT INTO Movies (Id, Path, Monitored, QualityProfileId, Added, Tags, MovieFileId, MinimumAvailability, MovieMetadataId) VALUES (1, '/movies/Inception (2010)', 1, 1, '2024-01-01 00:00:00Z', '[1]', 0, 3, 1)`,
		`INSERT INTO DownloadClients (Id, Enable, Name, Implementation, Settings, ConfigContract, Priority, RemoveCompletedDownloads, RemoveFailedDownloads, Tags) VALUES (1, 1, 'Deluge', 'Deluge', '{}', 'DelugeSettings', 1, 1, 1, '[]')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("stmt %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(zf)
	for _, f := range []struct {
		name, src string
	}{
		{"radarr.db", dbPath},
		{"config.xml", configXMLPath},
	} {
		raw, rerr := os.ReadFile(f.src)
		if rerr != nil {
			t.Fatalf("read %s: %v", f.src, rerr)
		}
		w, cerr := zw.Create(f.name)
		if cerr != nil {
			t.Fatalf("zip create %s: %v", f.name, cerr)
		}
		if _, werr := w.Write(raw); werr != nil {
			t.Fatalf("zip write %s: %v", f.name, werr)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zw: %v", err)
	}
	if err := zf.Close(); err != nil {
		t.Fatalf("close zf: %v", err)
	}
	return dbPath, configXMLPath, zipPath
}

func TestCLIImportRadarrBackupDryRunAndPreserveKey(t *testing.T) {
	_, _, zipPath := createCLITestRadarrFixtures(t)
	dataDir := filepath.Join(t.TempDir(), "telecine-data")
	emptyEnv := func(string) (string, bool) { return "", false }

	// 1. Dry-run must succeed without creating any files in dataDir.
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"import-radarr",
		"--backup", zipPath,
		"--data-dir", dataDir,
		"--preserve-api-key",
		"--dry-run",
		"--json",
	}, &stdout, &stderr, emptyEnv)
	if code != 0 {
		t.Fatalf("dry-run exit code = %d, stderr=%s", code, stderr.String())
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("expected data-dir %q not created on dry-run", dataDir)
	}
	var dryRep radarrimport.Report
	if err := json.Unmarshal(stdout.Bytes(), &dryRep); err != nil {
		t.Fatalf("unmarshal dry-run report: %v\nout=%s", err, stdout.String())
	}
	if !dryRep.DryRun || dryRep.Movies.Created != 1 || len(dryRep.SkippedProviders) != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}

	// 2. Real run creates DB, preserves Radarr API key in config.yaml, and skips Deluge.
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{
		"import-radarr",
		"--backup", zipPath,
		"--data-dir", dataDir,
		"--preserve-api-key",
		"--json",
	}, &stdout, &stderr, emptyEnv)
	if code != 0 {
		t.Fatalf("real run exit code = %d, stderr=%s", code, stderr.String())
	}
	var rep radarrimport.Report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if !rep.PreservedAPIKey || rep.Movies.Created != 1 || rep.SkippedProviders[0].Implementation != "Deluge" {
		t.Fatalf("unexpected report: %+v", rep)
	}

	cfg, err := config.LoadWithEnv(filepath.Join(dataDir, "config.yaml"), emptyEnv)
	if err != nil {
		t.Fatalf("load generated config.yaml: %v", err)
	}
	if cfg.APIKey != "cafebabecafebabecafebabecafebabe" {
		t.Fatalf("APIKey = %q, want preserved cafebabecafebabecafebabecafebabe", cfg.APIKey)
	}
}

func TestCLIImportRadarrDBWithXMLAndTOMLConfigs(t *testing.T) {
	dbPath, configXMLPath, _ := createCLITestRadarrFixtures(t)
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "telecine.toml")
	telecineDB := filepath.Join(dir, "telecine.db")
	if err := os.WriteFile(tomlPath, []byte("host = \"127.0.0.1\"\nport = 7878\ndata_dir = \""+filepath.ToSlash(dir)+"\"\ndb_path = \""+filepath.ToSlash(telecineDB)+"\"\napi_key = \"oldkeyoldkeyoldkeyoldkeyoldkey12\"\n"), 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"import-radarr",
		"--db", dbPath,
		"--config", configXMLPath,
		"--telecine-config", tomlPath,
		"--preserve-api-key",
	}, &stdout, &stderr, func(string) (string, bool) { return "", false })
	if code != 0 {
		t.Fatalf("exit code = %d, stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "API key: preserved from Radarr") {
		t.Fatalf("expected text summary with preserved api key, got:\n%s", stdout.String())
	}
	cfg, err := config.LoadWithEnv(tomlPath, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("reload toml: %v", err)
	}
	if cfg.APIKey != "cafebabecafebabecafebabecafebabe" {
		t.Fatalf("toml APIKey = %q, want preserved key", cfg.APIKey)
	}
}

func TestCLIImportRadarrFlagValidation(t *testing.T) {
	cases := [][]string{
		{"import-radarr"},
		{"import-radarr", "--backup", "a.zip", "--db", "b.db"},
		{"import-radarr", "--url", "http://radarr:7878"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, &stdout, &stderr, nil)
		if code != 2 {
			t.Fatalf("args %v: code = %d, want 2 (stderr=%s)", args, code, stderr.String())
		}
	}
}
