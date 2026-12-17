package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --skip-missing-files belongs to the Radarr and Sonarr imports; the
// Prowlarr import has no files to skip and rejects the flag.
func TestOnlyFileImportsAcceptSkipMissingFiles(t *testing.T) {
	args := []string{"--backup", "fixture.zip", "--skip-missing-files"}
	var stderr bytes.Buffer
	if opts, err := parseImportAppOptions("import-sonarr", "sonarr.db", args, &stderr); err != nil || !opts.skipMissingFiles {
		t.Fatalf("import-sonarr --skip-missing-files: opts=%+v err=%v", opts, err)
	}
	if opts, err := parseImportRadarrOptions(args, &stderr); err != nil || !opts.skipMissingFiles {
		t.Fatalf("import-radarr --skip-missing-files: opts=%+v err=%v", opts, err)
	}
	stderr.Reset()
	if _, err := parseImportAppOptions("import-prowlarr", "prowlarr.db", args, &stderr); err == nil {
		t.Fatalf("import-prowlarr accepted --skip-missing-files; stderr=%s", stderr.String())
	}
}

// A first import into a fresh data directory that missing files refuse
// leaves that directory as it was: no config, no database.
func TestCLIImportRadarrRefusedForMissingFilesLeavesAFreshDestinationUntouched(t *testing.T) {
	dbPath, configXMLPath, _ := createCLITestRadarrFixtures(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE MovieFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, MovieId INTEGER NOT NULL, Quality TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, SceneName TEXT, MediaInfo TEXT, ReleaseGroup TEXT, RelativePath TEXT, Edition TEXT, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL, OriginalFilePath TEXT)`,
		`INSERT INTO MovieFiles (Id, MovieId, Quality, Size, DateAdded, RelativePath, Languages, IndexerFlags) VALUES (1, 1, '{"quality":7,"revision":{"version":1,"real":0,"isRepack":false}}', 1000, '2024-01-01 00:00:00Z', 'Inception.mkv', '[1]', 0)`,
		`UPDATE Movies SET MovieFileId = 1 WHERE Id = 1`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	_ = db.Close()
	dataDir := filepath.Join(t.TempDir(), "telecine-data")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"import-radarr", "--db", dbPath, "--config", configXMLPath, "--data-dir", dataDir,
	}, &stdout, &stderr, func(string) (string, bool) { return "", false })
	if code == 0 {
		t.Fatalf("an import with an unconfirmed missing file succeeded; stdout=%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "missing on disk") {
		t.Fatalf("stderr does not name the missing file:\n%s\nstdout:\n%s", stderr.String(), stdout.String())
	}
	if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data dir after a refused import: %v; want it not created", err)
	}
}

func TestCLIImportSonarrRefusedForMissingFilesLeavesAFreshDestinationUntouched(t *testing.T) {
	dbPath, configXMLPath, _, _ := buildCLITestSonarrFixtures(t, "sonarrkey00112233445566778899aabb")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE EpisodeFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, RelativePath TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, OriginalFilePath TEXT, SceneName TEXT, ReleaseGroup TEXT, Quality TEXT NOT NULL, Language INTEGER NOT NULL, MediaInfo TEXT)`,
		`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, Quality, Language) VALUES (7, 1, 1, 'Season 01/Breaking Bad - S01E01.mkv', 1000, '2024-01-01 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', 1)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	_ = db.Close()
	dataDir := filepath.Join(t.TempDir(), "telecine-data")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"import-sonarr", "--from-db", dbPath, "--config-xml", configXMLPath, "--data-dir", dataDir,
	}, &stdout, &stderr, func(string) (string, bool) { return "", false })
	if code == 0 || !strings.Contains(stderr.String(), "missing on disk") {
		t.Fatalf("import with an unconfirmed missing file: exit %d, stderr=%s", code, stderr.String())
	}
	if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data dir after a refused import: %v; want it not created", err)
	}
}

// radarrFixtureWithMissingFile is a Radarr database that catalogs a movie
// file not on disk.
func radarrFixtureWithMissingFile(t *testing.T) (dbPath, configXMLPath string) {
	t.Helper()
	dbPath, configXMLPath, _ = createCLITestRadarrFixtures(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, stmt := range []string{
		`CREATE TABLE MovieFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, MovieId INTEGER NOT NULL, Quality TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, SceneName TEXT, MediaInfo TEXT, ReleaseGroup TEXT, RelativePath TEXT, Edition TEXT, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL, OriginalFilePath TEXT)`,
		`INSERT INTO MovieFiles (Id, MovieId, Quality, Size, DateAdded, RelativePath, Languages, IndexerFlags) VALUES (1, 1, '{"quality":7,"revision":{"version":1,"real":0,"isRepack":false}}', 1000, '2024-01-01 00:00:00Z', 'Inception.mkv', '[1]', 0)`,
		`UPDATE Movies SET MovieFileId = 1 WHERE Id = 1`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	return dbPath, configXMLPath
}

// sonarrFixtureWithMissingFile is a Sonarr database that catalogs an
// episode file not on disk.
func sonarrFixtureWithMissingFile(t *testing.T) (dbPath, configXMLPath string) {
	t.Helper()
	dbPath, configXMLPath, _, _ = buildCLITestSonarrFixtures(t, "sonarrkey00112233445566778899aabb")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, stmt := range []string{
		`CREATE TABLE EpisodeFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, RelativePath TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, OriginalFilePath TEXT, SceneName TEXT, ReleaseGroup TEXT, Quality TEXT NOT NULL, Language INTEGER NOT NULL, MediaInfo TEXT)`,
		`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, Quality, Language) VALUES (7, 1, 1, 'Season 01/Breaking Bad - S01E01.mkv', 1000, '2024-01-01 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', 1)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	return dbPath, configXMLPath
}

// Preserving the source's API key takes the destination's serving lock,
// whose file stays; into a fresh data directory, missing files refuse the
// import before that lock is taken, so nothing is created.
func TestCLIImportsPreservingTheAPIKeyRefusedForMissingFilesLeaveAFreshDestinationUntouched(t *testing.T) {
	radarrDB, radarrXML := radarrFixtureWithMissingFile(t)
	sonarrDB, sonarrXML := sonarrFixtureWithMissingFile(t)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"radarr", []string{"import-radarr", "--db", radarrDB, "--config", radarrXML, "--preserve-api-key"}},
		{"sonarr", []string{"import-sonarr", "--from-db", sonarrDB, "--config-xml", sonarrXML, "--preserve-api-key"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "telecine-data")
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), append(tc.args, "--data-dir", dataDir), &stdout, &stderr, func(string) (string, bool) { return "", false })
			if code == 0 || !strings.Contains(stderr.String(), "missing on disk") {
				t.Fatalf("import with an unconfirmed missing file: exit %d, stderr=%s", code, stderr.String())
			}
			if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("data dir after a refused import: %v; want it not created", err)
			}
		})
	}
}

// An apply reads its source once and checks its files without a second,
// dry-run migration, which would copy the destination database into
// temporary storage: it needs no temporary space at all.
func TestCLIImportsApplyWithoutTemporarySpace(t *testing.T) {
	radarrDB, radarrXML, _ := createCLITestRadarrFixtures(t)
	sonarrDB, sonarrXML, _, _ := buildCLITestSonarrFixtures(t, "sonarrkey00112233445566778899aabb")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"radarr", []string{"import-radarr", "--db", radarrDB, "--config", radarrXML}},
		{"sonarr", []string{"import-sonarr", "--from-db", sonarrDB, "--config-xml", sonarrXML}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "telecine-data")
			t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "no-such-temp-dir"))
			var stdout, stderr bytes.Buffer
			if code := run(context.Background(), append(tc.args, "--data-dir", dataDir), &stdout, &stderr, func(string) (string, bool) { return "", false }); code != 0 {
				t.Fatalf("import without temporary space: exit %d, stderr=%s", code, stderr.String())
			}
		})
	}
}

// A migration adds no movie or series without a quality profile, from the
// source or the destination, so the files of a source with none are never
// added and never missing: they do not refuse the import of its settings.
// Once the destination has a profile, the same media are added and their
// missing files refuse the import again.
func TestCLIImportsCountMissingFilesOnlyOfMediaTheyAdd(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }
	for _, tc := range []struct {
		name    string
		fixture func(t *testing.T) []string
	}{
		{"radarr", func(t *testing.T) []string {
			dbPath, xml := radarrFixtureWithMissingFile(t)
			return []string{"import-radarr", "--db", dbPath, "--config", xml}
		}},
		{"sonarr", func(t *testing.T) []string {
			dbPath, xml := sonarrFixtureWithMissingFile(t)
			return []string{"import-sonarr", "--from-db", dbPath, "--config-xml", xml}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.fixture(t)
			db, err := sql.Open("sqlite", args[2])
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`DELETE FROM QualityProfiles`); err != nil {
				t.Fatal(err)
			}
			_ = db.Close()
			dataDir := filepath.Join(t.TempDir(), "telecine-data")
			args = append(args, "--data-dir", dataDir)

			var stdout, stderr bytes.Buffer
			if code := run(context.Background(), args, &stdout, &stderr, noEnv); code != 0 {
				t.Fatalf("import without any quality profile: exit %d, stderr=%s", code, stderr.String())
			}

			profileArgs := append(tc.fixture(t), "--data-dir", dataDir, "--skip-missing-files")
			stdout.Reset()
			stderr.Reset()
			if code := run(context.Background(), profileArgs, &stdout, &stderr, noEnv); code != 0 {
				t.Fatalf("import of a quality profile: exit %d, stderr=%s", code, stderr.String())
			}

			stdout.Reset()
			stderr.Reset()
			if code := run(context.Background(), args, &stdout, &stderr, noEnv); code == 0 || !strings.Contains(stderr.String(), "missing on disk") {
				t.Fatalf("import into a destination with a quality profile: exit %d, stderr=%s; want the missing file refused", code, stderr.String())
			}
		})
	}
}

// A source that cannot be read reports why without the destination's
// secrets, which its path may contain, whether or not the import first
// checks its missing files.
func TestCLIImportSonarrSourceErrorsHideDestinationSecrets(t *testing.T) {
	destKey := strings.Repeat("d7", 16)
	lookupEnv := func(name string) (string, bool) {
		if name == "TELECINE_API_KEY" {
			return destKey, true
		}
		return "", false
	}
	source := filepath.Join(t.TempDir(), destKey, "sonarr.db")
	for _, extra := range [][]string{nil, {"--dry-run"}, {"--skip-missing-files"}, {"--preserve-api-key"}} {
		t.Run(strings.Join(append([]string{"import"}, extra...), " "), func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "telecine-data")
			args := append([]string{"import-sonarr", "--from-db", source, "--data-dir", dataDir}, extra...)
			var stdout, stderr bytes.Buffer
			if code := run(context.Background(), args, &stdout, &stderr, lookupEnv); code == 0 {
				t.Fatalf("import of a missing source succeeded; stdout=%s", stdout.String())
			}
			if !strings.Contains(stderr.String(), "sonarr.db") {
				t.Fatalf("stderr does not name the source:\n%s", stderr.String())
			}
			if strings.Contains(stderr.String(), destKey) {
				t.Fatalf("stderr shows the destination's API key:\n%s", stderr.String())
			}
		})
	}
}

// The check for the destination's quality profiles, which an import with
// unconfirmed missing files makes before writing anything, reports a
// failure without the destination's secrets its database path may contain.
func TestCLIImportsProfileProbeErrorsHideDestinationSecrets(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can search a directory without permission")
	}
	destKey := strings.Repeat("d7", 16)
	lookupEnv := func(name string) (string, bool) {
		if name == "TELECINE_API_KEY" {
			return destKey, true
		}
		return "", false
	}
	for _, app := range []struct {
		cmd, dbFlag, configFlag string
		source                  func(t *testing.T) (dbPath, configXMLPath string)
	}{
		{"import-radarr", "--db", "--config", radarrFixtureWithMissingFile},
		{"import-sonarr", "--from-db", "--config-xml", sonarrFixtureWithMissingFile},
	} {
		t.Run(app.cmd, func(t *testing.T) {
			dbPath, configXMLPath := app.source(t)
			// A source whose profiles have no names leaves the import to
			// check the destination's own.
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(`UPDATE QualityProfiles SET Name = ''`)
			_ = db.Close()
			if err != nil {
				t.Fatal(err)
			}
			locked := filepath.Join(t.TempDir(), "locked")
			destDB := filepath.Join(locked, destKey, "telecine.db")
			if err := os.MkdirAll(filepath.Dir(destDB), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

			var stdout, stderr bytes.Buffer
			code := run(context.Background(), []string{
				app.cmd, app.dbFlag, dbPath, app.configFlag, configXMLPath,
				"--data-dir", filepath.Join(t.TempDir(), "telecine-data"), "--db-path", destDB,
			}, &stdout, &stderr, lookupEnv)
			if code == 0 {
				t.Fatalf("import into an unsearchable destination succeeded; stdout=%s", stdout.String())
			}
			if !strings.Contains(stderr.String(), "permission denied") {
				t.Fatalf("stderr does not report the failed check:\n%s", stderr.String())
			}
			if strings.Contains(stderr.String(), destKey) {
				t.Fatalf("stderr shows the destination's API key:\n%s", stderr.String())
			}
		})
	}
}

// A Radarr source that cannot be read reports why without the
// destination's secrets, which its path may contain, as a Sonarr one does.
func TestCLIImportRadarrSourceErrorsHideDestinationSecrets(t *testing.T) {
	destKey := strings.Repeat("d7", 16)
	lookupEnv := func(name string) (string, bool) {
		if name == "TELECINE_API_KEY" {
			return destKey, true
		}
		return "", false
	}
	source := filepath.Join(t.TempDir(), destKey, "radarr.db")
	for _, extra := range [][]string{nil, {"--dry-run"}, {"--skip-missing-files"}, {"--preserve-api-key"}} {
		t.Run(strings.Join(append([]string{"import"}, extra...), " "), func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "telecine-data")
			args := append([]string{"import-radarr", "--db", source, "--data-dir", dataDir}, extra...)
			var stdout, stderr bytes.Buffer
			if code := run(context.Background(), args, &stdout, &stderr, lookupEnv); code == 0 {
				t.Fatalf("import of a missing source succeeded; stdout=%s", stdout.String())
			}
			if !strings.Contains(stderr.String(), "radarr.db") {
				t.Fatalf("stderr does not name the source:\n%s", stderr.String())
			}
			if strings.Contains(stderr.String(), destKey) {
				t.Fatalf("stderr shows the destination's API key:\n%s", stderr.String())
			}
		})
	}
}
