package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestRunServeRefusesLockedDatabaseBeforeOpeningStore(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "telecine.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	const keyless = "# config not initialized yet\n"
	if err := os.WriteFile(cfgPath, []byte(keyless), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := lockServingDatabase(dbPath)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("platform does not support the database serving lock")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	opts := serveOptions{configPath: cfgPath, configSet: true, dataDir: dir, dataDirSet: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // A broken lock must not leave this test serving indefinitely.
	err = runServe(ctx, opts, io.Discard, func(string) (string, bool) { return "", false })
	if err == nil || !strings.Contains(err.Error(), "acquire serving lock") {
		t.Fatalf("serve with locked database: %v, want lock refusal before opening store", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second serve touched database: %v", err)
	}
	if got, err := os.ReadFile(cfgPath); err != nil || string(got) != keyless {
		t.Fatalf("second serve initialized the keyless config without the lock: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := lockServingDatabase(dbPath)
	if err != nil {
		t.Fatalf("acquire after server released the lock: %v", err)
	}
	_ = reopened.Close()
}

func TestLockServingDatabaseRejectsDanglingDatabaseSymlink(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "telecine.db")
	if err := os.Symlink(filepath.Join(dir, "not-yet-created.db"), dbPath); err != nil {
		t.Skipf("cannot create test symlink: %v", err)
	}
	lock, err := lockServingDatabase(dbPath)
	if lock != nil {
		_ = lock.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock for dangling database symlink: %v, want unresolved target", err)
	}
	if _, err := os.Stat(dbPath + ".serve.lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling symlink got its own lock file: %v", err)
	}
}

func TestKeyPreservingCLIImportsRefuseServingLockAndPendingRotation(t *testing.T) {
	for _, state := range []string{"serving", "pending rotation"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			dbPath, cfgPath := filepath.Join(dir, "telecine.db"), filepath.Join(dir, "config.yaml")
			const keyless = "# config not initialized yet\n"
			if err := os.WriteFile(cfgPath, []byte(keyless), 0o600); err != nil {
				t.Fatal(err)
			}
			lock, err := lockServingDatabase(dbPath)
			if errors.Is(err, errors.ErrUnsupported) {
				t.Skip("platform does not support the database serving lock")
			}
			if err != nil {
				t.Fatal(err)
			}
			want := "acquire serving lock"
			if state == "serving" {
				t.Cleanup(func() { _ = lock.Close() })
			} else {
				st, err := store.Open(ctx, dbPath)
				if err != nil {
					_ = lock.Close()
					t.Fatal(err)
				}
				_, err = st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
					Key: store.PendingAPIKeyRotationSetting, ValueJson: `{}`, UpdatedAt: "2026-01-01T00:00:00Z",
				})
				_ = st.Close()
				_ = lock.Close()
				if err != nil {
					t.Fatal(err)
				}
				want = store.ErrAPIKeyRotationPending.Error()
			}

			for _, importer := range []struct{ command, sourceFlag string }{
				{"import-radarr", "--db"}, {"import-sonarr", "--from-db"}, {"import-prowlarr", "--from-db"},
			} {
				t.Run(importer.command, func(t *testing.T) {
					var stderr strings.Builder
					args := []string{importer.command, importer.sourceFlag, filepath.Join(dir, "unused.db"), "--data-dir", dir, "--preserve-api-key"}
					code := run(ctx, args, io.Discard, &stderr, func(string) (string, bool) { return "", false })
					if code != 1 || !strings.Contains(stderr.String(), want) {
						t.Fatalf("exit %d: %s, want %q", code, stderr.String(), want)
					}
					if got, err := os.ReadFile(cfgPath); err != nil || string(got) != keyless {
						t.Fatalf("refused import changed the config: %v", err)
					}
				})
			}
		})
	}
}

// A destination whose database is a symlink keeps its serving lock beside
// the file the link names; an import finds that lock there and refuses a
// served destination before it reads the source.
func TestImportsRefuseAServedDestinationWhoseDatabaseIsASymlink(t *testing.T) {
	ctx := context.Background()
	dir, realDir := t.TempDir(), t.TempDir()
	realDB, dbPath := filepath.Join(realDir, "telecine.db"), filepath.Join(dir, "telecine.db")
	st, err := store.Open(ctx, realDB)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if err := os.Symlink(realDB, dbPath); err != nil {
		t.Fatal(err)
	}
	lock, err := lockServingDatabase(dbPath)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("platform does not support the database serving lock")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	for _, importer := range []struct{ command, sourceFlag string }{
		{"import-radarr", "--db"}, {"import-sonarr", "--from-db"},
	} {
		t.Run(importer.command, func(t *testing.T) {
			var stderr strings.Builder
			args := []string{importer.command, importer.sourceFlag, filepath.Join(dir, "unused.db"), "--data-dir", dir, "--preserve-api-key"}
			code := run(ctx, args, io.Discard, &stderr, func(string) (string, bool) { return "", false })
			if code != 1 || !strings.Contains(stderr.String(), "acquire serving lock") {
				t.Fatalf("exit %d: %s, want the serving lock refusal", code, stderr.String())
			}
		})
	}
}

// The serving lock is shared across a database's spellings: a lock taken
// through the file itself refuses an import that names it through a
// symlink, so a lock kept beside the link would not pass.
func TestImportsThroughADatabaseSymlinkRefuseALockTakenOnTheRealFile(t *testing.T) {
	ctx := context.Background()
	dir, realDir := t.TempDir(), t.TempDir()
	realDB, dbPath := filepath.Join(realDir, "telecine.db"), filepath.Join(dir, "telecine.db")
	st, err := store.Open(ctx, realDB)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if err := os.Symlink(realDB, dbPath); err != nil {
		t.Fatal(err)
	}
	lock, err := lockServingDatabase(realDB)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("platform does not support the database serving lock")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	for _, importer := range []struct{ command, sourceFlag string }{
		{"import-radarr", "--db"}, {"import-sonarr", "--from-db"},
	} {
		t.Run(importer.command, func(t *testing.T) {
			var stderr strings.Builder
			args := []string{importer.command, importer.sourceFlag, filepath.Join(dir, "unused.db"), "--data-dir", dir, "--preserve-api-key"}
			code := run(ctx, args, io.Discard, &stderr, func(string) (string, bool) { return "", false })
			if code != 1 || !strings.Contains(stderr.String(), "acquire serving lock") {
				t.Fatalf("exit %d: %s, want the serving lock refusal", code, stderr.String())
			}
		})
	}
}
