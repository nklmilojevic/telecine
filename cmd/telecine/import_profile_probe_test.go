package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// When the source has no quality profile, an import checks whether the
// destination has one. A destination left in WAL mode, with or without an
// uncheckpointed WAL, is read for that without creating its shared-memory
// sidecar, even when the import is then refused for a missing file.
func TestCLIImportsRefusedAfterProbingDestinationProfilesCreateNoSidecar(t *testing.T) {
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
		for _, withWAL := range []bool{false, true} {
			name := tc.name + "/checkpointed"
			if withWAL {
				name = tc.name + "/uncheckpointed WAL"
			}
			t.Run(name, func(t *testing.T) {
				args := tc.fixture(t)
				seedDir := filepath.Join(t.TempDir(), "seed")
				var stdout, stderr bytes.Buffer
				if code := run(context.Background(), append(append([]string{}, args...), "--data-dir", seedDir, "--skip-missing-files"), &stdout, &stderr, noEnv); code != 0 {
					t.Fatalf("seed import: exit %d, stderr=%s", code, stderr.String())
				}
				src, err := sql.Open("sqlite", args[2])
				if err != nil {
					t.Fatal(err)
				}
				if _, err := src.Exec(`DELETE FROM QualityProfiles`); err != nil {
					t.Fatal(err)
				}
				_ = src.Close()

				dataDir := filepath.Join(t.TempDir(), "telecine-data")
				if err := os.MkdirAll(dataDir, 0o755); err != nil {
					t.Fatal(err)
				}
				copyWALDestination(t, filepath.Join(seedDir, "telecine.db"), filepath.Join(dataDir, "telecine.db"), withWAL)
				if _, err := os.Stat(filepath.Join(dataDir, "telecine.db-shm")); !os.IsNotExist(err) {
					t.Fatalf("destination already has a -shm: %v", err)
				}

				stdout.Reset()
				stderr.Reset()
				code := run(context.Background(), append(args, "--data-dir", dataDir), &stdout, &stderr, noEnv)
				if code == 0 || !strings.Contains(stderr.String(), "missing on disk") {
					t.Fatalf("import into a destination with a quality profile: exit %d, stderr=%s; want the missing file refused", code, stderr.String())
				}
				if _, err := os.Stat(filepath.Join(dataDir, "telecine.db-shm")); !os.IsNotExist(err) {
					t.Fatalf("a refused import created the destination's -shm: %v", err)
				}
				if withWAL {
					if _, err := os.Stat(filepath.Join(dataDir, "telecine.db-wal")); err != nil {
						t.Fatalf("destination WAL after a refused import: %v", err)
					}
				}
			})
		}
	}
}

// copyWALDestination copies the WAL-mode database at from to to. With
// withWAL, it copies it while a connection holds its last write in the WAL,
// as a crash would leave it; without, after a clean close. Neither copy has
// a -shm.
func copyWALDestination(t *testing.T, from, to string, withWAL bool) {
	t.Helper()
	db, err := sql.Open("sqlite", from)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA wal_autocheckpoint = 0`); err != nil {
		t.Fatal(err)
	}
	if withWAL {
		if _, err := db.Exec(`CREATE TABLE probe_wal_marker (id INTEGER)`); err != nil {
			t.Fatal(err)
		}
	}
	copyFile := func(src, dst string) {
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if withWAL {
		copyFile(from, to)
		copyFile(from+"-wal", to+"-wal")
		return
	}
	_ = db.Close()
	copyFile(from, to)
}

// The destination's quality profiles are read from the database the Sonarr
// import then opens, whose path it trims: with only that database having a
// series profile, a missing file refuses the import before its data
// directory is written.
func TestCLIImportSonarrProbesTheTrimmedDestinationPath(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }
	dbPath, xml := sonarrFixtureWithMissingFile(t)
	seedDir := filepath.Join(t.TempDir(), "seed")
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"import-sonarr", "--from-db", dbPath, "--config-xml", xml, "--data-dir", seedDir, "--skip-missing-files"}, &stdout, &stderr, noEnv); code != 0 {
		t.Fatalf("seed import: exit %d, stderr=%s", code, stderr.String())
	}
	src, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec(`DELETE FROM QualityProfiles`); err != nil {
		t.Fatal(err)
	}
	_ = src.Close()

	paddedDB := "  " + filepath.Join(seedDir, "telecine.db") + "  "
	lookupEnv := func(name string) (string, bool) {
		if name == "TELECINE_DB_PATH" {
			return paddedDB, true
		}
		return "", false
	}
	dataDir := filepath.Join(t.TempDir(), "telecine-data")
	stdout.Reset()
	stderr.Reset()
	code := run(context.Background(), []string{"import-sonarr", "--from-db", dbPath, "--config-xml", xml, "--data-dir", dataDir}, &stdout, &stderr, lookupEnv)
	if code == 0 || !strings.Contains(stderr.String(), "missing on disk") {
		t.Fatalf("import into a destination with a series profile: exit %d, stderr=%s; want the missing file refused", code, stderr.String())
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("data dir after a refused import: %v; want it not created", err)
	}
}

// An apply from an offline SQLite source into an existing destination
// needs no temporary space either, including when it checks the
// destination's quality profiles because the source has none.
func TestCLIImportsApplyIntoAnExistingDatabaseWithoutTemporarySpace(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }
	for _, tc := range []struct {
		name    string
		fixture func(t *testing.T) []string
	}{
		{"radarr", func(t *testing.T) []string {
			dbPath, xml, _ := createCLITestRadarrFixtures(t)
			return []string{"import-radarr", "--db", dbPath, "--config", xml}
		}},
		{"sonarr", func(t *testing.T) []string {
			dbPath, xml, _, _ := buildCLITestSonarrFixtures(t, "sonarrkey00112233445566778899aabb")
			return []string{"import-sonarr", "--from-db", dbPath, "--config-xml", xml}
		}},
	} {
		for _, sourceProfiles := range []bool{true, false} {
			name := tc.name + "/source profiles"
			if !sourceProfiles {
				name = tc.name + "/destination profiles"
			}
			t.Run(name, func(t *testing.T) {
				args := tc.fixture(t)
				dataDir := filepath.Join(t.TempDir(), "telecine-data")
				var stdout, stderr bytes.Buffer
				if code := run(context.Background(), append(append([]string{}, args...), "--data-dir", dataDir), &stdout, &stderr, noEnv); code != 0 {
					t.Fatalf("seed import: exit %d, stderr=%s", code, stderr.String())
				}
				if !sourceProfiles {
					src, err := sql.Open("sqlite", args[2])
					if err != nil {
						t.Fatal(err)
					}
					if _, err := src.Exec(`DELETE FROM QualityProfiles`); err != nil {
						t.Fatal(err)
					}
					_ = src.Close()
				}
				if _, err := os.Stat(filepath.Join(dataDir, "telecine.db")); err != nil {
					t.Fatalf("existing destination database: %v", err)
				}

				t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "no-such-temp-dir"))
				stdout.Reset()
				stderr.Reset()
				if code := run(context.Background(), append(args, "--data-dir", dataDir), &stdout, &stderr, noEnv); code != 0 {
					t.Fatalf("import into an existing database without temporary space: exit %d, stderr=%s", code, stderr.String())
				}
			})
		}
	}
}
