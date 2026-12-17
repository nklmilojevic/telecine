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
