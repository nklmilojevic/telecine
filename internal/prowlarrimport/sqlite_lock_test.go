//go:build unix || windows

package prowlarrimport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
)

func TestOpenAndLockSQLiteSourceClosedWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "closed-wal.db")
	createCleanlyClosedWALProwlarrDB(t, dbPath)

	f, err := sqlitesnap.OpenAndLockSource(dbPath)
	if err != nil {
		t.Fatalf("OpenAndLockSource on closed WAL DB: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close locked source: %v", err)
	}

	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("OpenAndLockSource created unexpected -wal sidecar")
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("OpenAndLockSource created unexpected -shm sidecar")
	}
}
