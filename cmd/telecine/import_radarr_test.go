package main

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/store"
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
	wantDBPath := filepath.Join(dataDir, "telecine.db")
	if cfg.DataDir != dataDir {
		t.Fatalf("DataDir = %q, want %q", cfg.DataDir, dataDir)
	}
	if cfg.DBPath != wantDBPath {
		t.Fatalf("DBPath = %q, want %q when loading config.yaml without flags", cfg.DBPath, wantDBPath)
	}
	if _, err := os.Stat(cfg.DBPath); err != nil {
		t.Fatalf("expected imported DB at %q: %v", cfg.DBPath, err)
	}
	st, err := store.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", cfg.DBPath, err)
	}
	defer func() { _ = st.Close() }()
	movies, err := st.ReadQueries().ListMovies(context.Background())
	if err != nil {
		t.Fatalf("ListMovies: %v", err)
	}
	if len(movies) != 1 {
		t.Fatalf("expected 1 imported movie in %q, got %d", cfg.DBPath, len(movies))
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

func TestParseImportOptionsPositionalArgsNeverLeakAPIKey(t *testing.T) {
	const secret = "supersecret"

	t.Run("import-radarr", func(t *testing.T) {
		var stderr bytes.Buffer
		_, err := parseImportRadarrOptions([]string{"--backup", "fixture.zip", "stray-pos", "--api-key", secret}, &stderr)
		if err == nil || !strings.Contains(err.Error(), "unexpected positional arguments") {
			t.Fatalf("expected positional-argument rejection, got %v", err)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(stderr.String(), secret) {
			t.Fatalf("API key leaked in error=%q stderr=%q", err.Error(), stderr.String())
		}
	})

	t.Run("import-sonarr", func(t *testing.T) {
		for _, flagName := range []string{"--api-key", "--from-api-key"} {
			var stderr bytes.Buffer
			_, err := parseImportAppOptions("import-sonarr", "sonarr.db", []string{"--backup", "fixture.zip", "stray-pos", flagName, secret}, &stderr)
			if err == nil || !strings.Contains(err.Error(), "unexpected positional arguments") {
				t.Fatalf("expected positional-argument rejection with %s, got %v", flagName, err)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(stderr.String(), secret) {
				t.Fatalf("API key leaked with %s in error=%q stderr=%q", flagName, err.Error(), stderr.String())
			}
		}
	})
}

func TestCLIImportRadarrDryRunLeavesExistingTargetDBUntouched(t *testing.T) {
	_, _, zipPath := createCLITestRadarrFixtures(t)
	dir := t.TempDir()
	existingDB := filepath.Join(dir, "telecine.db")

	// Create an existing unmigrated SQLite DB without WAL mode.
	db, err := sql.Open("sqlite", existingDB)
	if err != nil {
		t.Fatalf("create existing db: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE sentinel (id INTEGER PRIMARY KEY); INSERT INTO sentinel VALUES (1);`); err != nil {
		t.Fatalf("seed existing db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close existing db: %v", err)
	}

	beforeBytes, err := os.ReadFile(existingDB)
	if err != nil {
		t.Fatalf("read existing db bytes: %v", err)
	}
	beforeInfo, err := os.Stat(existingDB)
	if err != nil {
		t.Fatalf("stat existing db: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"import-radarr",
		"--backup", zipPath,
		"--db-path", existingDB,
		"--data-dir", filepath.Join(dir, "absent-data"),
		"--dry-run",
		"--json",
	}, &stdout, &stderr, func(string) (string, bool) { return "", false })
	if code != 0 {
		t.Fatalf("dry-run exit code = %d, stderr=%s", code, stderr.String())
	}

	var rep radarrimport.Report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal dry-run report: %v\nout=%s", err, stdout.String())
	}
	if !rep.DryRun || rep.Movies.Created != 1 {
		t.Fatalf("unexpected dry-run report: %+v", rep)
	}

	afterBytes, err := os.ReadFile(existingDB)
	if err != nil {
		t.Fatalf("read existing db after dry-run: %v", err)
	}
	afterInfo, err := os.Stat(existingDB)
	if err != nil {
		t.Fatalf("stat existing db after dry-run: %v", err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("import-radarr --dry-run modified existing target DB bytes (before=%d bytes, after=%d bytes)", len(beforeBytes), len(afterBytes))
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("import-radarr --dry-run changed existing target DB mtime: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
	if _, err := os.Stat(existingDB + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("import-radarr --dry-run created unexpected -wal file on existing target DB")
	}
	if _, err := os.Stat(existingDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("import-radarr --dry-run created unexpected -shm file on existing target DB")
	}
}

func TestCLIImportRadarrDryRunReadsPopulatedLiveWALTarget(t *testing.T) {
	ctx := context.Background()
	_, _, zipPath := createCLITestRadarrFixtures(t)
	dir := t.TempDir()
	liveDB := filepath.Join(dir, "live-telecine.db")

	liveStore, err := store.Open(ctx, liveDB)
	if err != nil {
		t.Fatalf("open live store: %v", err)
	}
	defer func() { _ = liveStore.Close() }()

	// Prevent automatic checkpointing so the seeded movie remains committed only in the WAL.
	if _, err := liveStore.WriterDB().ExecContext(ctx, `PRAGMA wal_autocheckpoint=0; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatalf("configure wal_autocheckpoint=0: %v", err)
	}
	seedRep, err := radarrimport.Import(ctx, liveStore, radarrimport.Options{
		BackupZipPath: zipPath,
	})
	if err != nil {
		t.Fatalf("seed live store via radarrimport: %v", err)
	}
	if seedRep.Movies.Created != 1 {
		t.Fatalf("expected seeded movie created=1, got %+v", seedRep.Movies)
	}

	walInfo, err := os.Stat(liveDB + "-wal")
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("expected non-empty -wal file for uncheckpointed movie (size=%v err=%v)", walInfo, err)
	}

	// Keep liveStore writer open and run dry-run CLI preview against liveDB.
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{
		"import-radarr",
		"--backup", zipPath,
		"--db-path", liveDB,
		"--data-dir", filepath.Join(dir, "absent-data"),
		"--dry-run",
		"--json",
	}, &stdout, &stderr, func(string) (string, bool) { return "", false })
	if code != 0 {
		t.Fatalf("dry-run exit code = %d, stderr=%s", code, stderr.String())
	}

	var rep radarrimport.Report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal dry-run report: %v\nout=%s", err, stdout.String())
	}
	if !rep.DryRun || rep.Movies.Created != 0 || rep.Movies.Unchanged != 1 {
		t.Fatalf("expected preview to match existing WAL movie (created=0 unchanged=1), got %+v", rep.Movies)
	}
	if rep.Tags.Created != 0 || rep.Tags.Unchanged != 1 {
		t.Fatalf("expected preview to match existing WAL tag (created=0 unchanged=1), got %+v", rep.Tags)
	}

	// Also verify preview still works cleanly when the WAL is truncated empty while the writer stays open.
	if _, err := liveStore.WriterDB().ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatalf("truncate wal: %v", err)
	}
	truncWALInfo, err := os.Stat(liveDB + "-wal")
	if err != nil {
		t.Fatalf("expected truncated -wal file to exist: %v", err)
	}
	if truncWALInfo.Size() != 0 {
		t.Fatalf("expected truncated -wal file to be empty, got size=%d", truncWALInfo.Size())
	}
	stdout.Reset()
	stderr.Reset()
	code = run(ctx, []string{
		"import-radarr",
		"--backup", zipPath,
		"--db-path", liveDB,
		"--data-dir", filepath.Join(dir, "absent-data"),
		"--dry-run",
		"--json",
	}, &stdout, &stderr, func(string) (string, bool) { return "", false })
	if code != 0 {
		t.Fatalf("dry-run (empty WAL, open writer) exit code = %d, stderr=%s", code, stderr.String())
	}
	var repEmptyWAL radarrimport.Report
	if err := json.Unmarshal(stdout.Bytes(), &repEmptyWAL); err != nil {
		t.Fatalf("unmarshal dry-run report (empty WAL): %v\nout=%s", err, stdout.String())
	}
	if !repEmptyWAL.DryRun || repEmptyWAL.Movies.Created != 0 || repEmptyWAL.Movies.Unchanged != 1 {
		t.Fatalf("expected empty-WAL open-writer preview to match existing movie, got %+v", repEmptyWAL.Movies)
	}
}

func TestCLIImportRadarrDryRunClosedWALTargetOnReadOnlyAndWritableDirs(t *testing.T) {
	ctx := context.Background()
	_, _, zipPath := createCLITestRadarrFixtures(t)

	seedClosedWALTarget := func(t *testing.T, dbPath string) {
		t.Helper()
		st, err := store.Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("open target store: %v", err)
		}
		if _, err := radarrimport.Import(ctx, st, radarrimport.Options{
			BackupZipPath: zipPath,
		}); err != nil {
			_ = st.Close()
			t.Fatalf("seed target store: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close target store: %v", err)
		}
		if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("expected cleanly closed WAL target to have no -wal sidecar, got err=%v", err)
		}
		if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("expected cleanly closed WAL target to have no -shm sidecar, got err=%v", err)
		}
	}

	t.Run("read-only mount without sidecars", func(t *testing.T) {
		roDir := filepath.Join(t.TempDir(), "ro-target")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatalf("mkdir roDir: %v", err)
		}
		roDB := filepath.Join(roDir, "telecine.db")
		seedClosedWALTarget(t, roDB)

		if err := os.Chmod(roDB, 0o444); err != nil {
			t.Fatalf("chmod roDB 0444: %v", err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatalf("chmod roDir 0555: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(roDir, 0o755)
			_ = os.Chmod(roDB, 0o644)
		})

		before, err := os.ReadFile(roDB)
		if err != nil {
			t.Fatal(err)
		}
		if f, err := os.OpenFile(roDB, os.O_RDWR, 0); err == nil {
			_ = f.Close()
			t.Skip("test process can write to the read-only fixture")
		}
		var stdout, stderr bytes.Buffer
		code := run(ctx, []string{
			"import-radarr",
			"--backup", zipPath,
			"--db-path", roDB,
			"--data-dir", filepath.Join(t.TempDir(), "absent-data"),
			"--dry-run",
			"--json",
		}, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if code == 0 || !strings.Contains(stderr.String(), "private writable directory") {
			t.Fatalf("dry-run exit code = %d, want safe refusal with recovery advice: %s", code, stderr.String())
		}
		if after, err := os.ReadFile(roDB); err != nil || !bytes.Equal(before, after) {
			t.Fatalf("preview changed the read-only source: %v", err)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(roDB + suffix); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("preview left unexpected %s sidecar: %v", suffix, err)
			}
		}
	})

	t.Run("writable directory receives no sidecars and preserves bytes and mtime", func(t *testing.T) {
		wDir := t.TempDir()
		wDB := filepath.Join(wDir, "telecine.db")
		seedClosedWALTarget(t, wDB)

		beforeBytes, err := os.ReadFile(wDB)
		if err != nil {
			t.Fatalf("read wDB bytes: %v", err)
		}
		beforeInfo, err := os.Stat(wDB)
		if err != nil {
			t.Fatalf("stat wDB: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := run(ctx, []string{
			"import-radarr",
			"--backup", zipPath,
			"--db-path", wDB,
			"--data-dir", filepath.Join(t.TempDir(), "absent-data"),
			"--dry-run",
			"--json",
		}, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if code != 0 {
			t.Fatalf("dry-run on writable closed WAL target exit code = %d, stderr=%s", code, stderr.String())
		}
		var rep radarrimport.Report
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal report: %v\nout=%s", err, stdout.String())
		}
		if !rep.DryRun || rep.Movies.Created != 0 || rep.Movies.Unchanged != 1 {
			t.Fatalf("expected closed WAL preview to match existing movie, got %+v", rep.Movies)
		}

		afterBytes, err := os.ReadFile(wDB)
		if err != nil {
			t.Fatalf("read wDB after dry-run: %v", err)
		}
		afterInfo, err := os.Stat(wDB)
		if err != nil {
			t.Fatalf("stat wDB after dry-run: %v", err)
		}
		if !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatalf("dry-run modified closed WAL target DB bytes")
		}
		if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
			t.Fatalf("dry-run changed closed WAL target DB mtime: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
		}
		if _, err := os.Stat(wDB + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("dry-run created unexpected -wal sidecar on closed WAL target")
		}
		if _, err := os.Stat(wDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("dry-run created unexpected -shm sidecar on closed WAL target")
		}
	})

	t.Run("offline nonempty WAL without shm preserves fixture and previews WAL data", func(t *testing.T) {
		srcDir := t.TempDir()
		srcDB := filepath.Join(srcDir, "telecine.db")
		st, err := store.Open(ctx, srcDB)
		if err != nil {
			t.Fatalf("open source store: %v", err)
		}
		if _, err := st.WriterDB().ExecContext(ctx, `PRAGMA wal_autocheckpoint = 0;`); err != nil {
			_ = st.Close()
			t.Fatalf("disable wal_autocheckpoint: %v", err)
		}
		if _, err := radarrimport.Import(ctx, st, radarrimport.Options{
			BackupZipPath: zipPath,
		}); err != nil {
			_ = st.Close()
			t.Fatalf("seed source store: %v", err)
		}

		srcDBBytes, err := os.ReadFile(srcDB)
		if err != nil {
			_ = st.Close()
			t.Fatalf("read srcDB bytes: %v", err)
		}
		srcWALBytes, err := os.ReadFile(srcDB + "-wal")
		if err != nil || len(srcWALBytes) == 0 {
			_ = st.Close()
			t.Fatalf("expected nonempty srcDB -wal (len=%d err=%v)", len(srcWALBytes), err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close source store: %v", err)
		}

		offlineDir := t.TempDir()
		offlineDB := filepath.Join(offlineDir, "telecine.db")
		if err := os.WriteFile(offlineDB, srcDBBytes, 0o600); err != nil {
			t.Fatalf("write offlineDB: %v", err)
		}
		if err := os.WriteFile(offlineDB+"-wal", srcWALBytes, 0o600); err != nil {
			t.Fatalf("write offlineDB -wal: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := run(ctx, []string{
			"import-radarr",
			"--backup", zipPath,
			"--db-path", offlineDB,
			"--data-dir", filepath.Join(t.TempDir(), "absent-data"),
			"--dry-run",
			"--json",
		}, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if code != 0 {
			t.Fatalf("dry-run on offline nonempty WAL target exit code = %d, stderr=%s", code, stderr.String())
		}
		var rep radarrimport.Report
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal report: %v\nout=%s", err, stdout.String())
		}
		if !rep.DryRun || rep.Movies.Created != 0 || rep.Movies.Unchanged != 1 {
			t.Fatalf("expected offline WAL preview to see uncheckpointed movie (created=0 unchanged=1), got %+v", rep.Movies)
		}
		if rep.Tags.Created != 0 || rep.Tags.Unchanged != 1 {
			t.Fatalf("expected offline WAL preview to see uncheckpointed tag (created=0 unchanged=1), got %+v", rep.Tags)
		}

		afterDBBytes, err := os.ReadFile(offlineDB)
		if err != nil {
			t.Fatalf("read offlineDB after dry-run: %v", err)
		}
		afterWALBytes, err := os.ReadFile(offlineDB + "-wal")
		if err != nil {
			t.Fatalf("read offlineDB -wal after dry-run: %v", err)
		}
		if !bytes.Equal(srcDBBytes, afterDBBytes) {
			t.Fatalf("dry-run modified offline WAL target DB bytes")
		}
		if !bytes.Equal(srcWALBytes, afterWALBytes) {
			t.Fatalf("dry-run modified offline WAL target -wal bytes")
		}
		if _, err := os.Stat(offlineDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("dry-run created unexpected -shm sidecar on offline WAL target")
		}
	})
}
