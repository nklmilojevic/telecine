package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
)

// An import that does not preserve the API key still initializes the
// database its preflight checked: a db_path changed while the preflight
// runs refuses the import before either database is created.
func TestImportSetupRefusesADatabasePathChangedDuringThePreflight(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	firstDB := filepath.Join(dir, "first.db")
	secondDB := filepath.Join(dir, "second.db")
	tomlPath := filepath.Join(dir, "telecine.toml")
	writeConfig := func(dbPath string) error {
		return os.WriteFile(tomlPath, []byte("data_dir = \""+filepath.ToSlash(dataDir)+"\"\ndb_path = \""+filepath.ToSlash(dbPath)+"\"\n"), 0o600)
	}
	if err := writeConfig(firstDB); err != nil {
		t.Fatal(err)
	}

	var checked string
	_, _, _, unlock, err := prepareTelecineImportConfig(context.Background(), telecineImportPathOpts{
		telecineConfigPath: tomlPath,
		beforeWrite: func(dest config.Config) error {
			checked = dest.DBPath
			return writeConfig(secondDB)
		},
	}, func(string) (string, bool) { return "", false })
	if err == nil {
		unlock()
		t.Fatalf("import setup accepted a database path changed after the preflight checked %q", checked)
	}
	if checked != firstDB {
		t.Fatalf("preflight checked %q; want %q", checked, firstDB)
	}
	for _, p := range []string{firstDB, secondDB} {
		if _, statErr := os.Stat(p); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s after a refused import setup: %v; want it not created", p, statErr)
		}
	}
}

// A keyless destination config whose db_path changes while the preflight
// runs is refused before the import generates and saves a key in it: the
// file keeps exactly the edit made during the preflight, with or without
// --preserve-api-key.
func TestImportSetupLeavesAConfigChangedDuringThePreflightUnwritten(t *testing.T) {
	for _, preserve := range []bool{false, true} {
		t.Run(map[bool]string{false: "new key", true: "preserve key"}[preserve], func(t *testing.T) {
			dir := t.TempDir()
			dataDir := filepath.Join(dir, "data")
			tomlPath := filepath.Join(dir, "telecine.toml")
			body := func(dbPath string) string {
				return "data_dir = \"" + filepath.ToSlash(dataDir) + "\"\ndb_path = \"" + filepath.ToSlash(dbPath) + "\"\n"
			}
			if err := os.WriteFile(tomlPath, []byte(body(filepath.Join(dir, "first.db"))), 0o600); err != nil {
				t.Fatal(err)
			}
			edited := body(filepath.Join(dir, "second.db"))
			_, _, _, unlock, err := prepareTelecineImportConfig(context.Background(), telecineImportPathOpts{
				telecineConfigPath: tomlPath,
				preserveAPIKey:     preserve,
				beforeWrite: func(config.Config) error {
					return os.WriteFile(tomlPath, []byte(edited), 0o600)
				},
			}, func(string) (string, bool) { return "", false })
			if err == nil {
				unlock()
				t.Fatal("import setup accepted a database path changed during the preflight")
			}
			got, readErr := os.ReadFile(tomlPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(got) != edited {
				t.Fatalf("config after the refused setup:\n%s\nwant only the preflight's edit:\n%s", got, edited)
			}
		})
	}
}
