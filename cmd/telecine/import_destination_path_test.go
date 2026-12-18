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
