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
