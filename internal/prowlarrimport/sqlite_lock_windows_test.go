//go:build windows

package prowlarrimport

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
)

func TestWindowsSQLiteLockAndClosedWALStaging(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "closed-wal.db")
	createCleanlyClosedWALProwlarrDB(t, dbPath)

	// The SQLite lock must block a second handle until the first handle closes.
	first, err := sqlitesnap.OpenAndLockSource(dbPath)
	if err != nil {
		t.Fatalf("first OpenAndLockSource: %v", err)
	}
	if second, err := sqlitesnap.OpenAndLockSource(dbPath); err == nil {
		_ = second.Close()
		_ = first.Close()
		t.Fatal("expected second OpenAndLockSource to fail while first lock is held")
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first lock handle: %v", err)
	}

	// After releasing the lock, ReadSQLiteDB stages the closed WAL DB cleanly without sidecars.
	snap, err := ReadSQLiteDB(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("ReadSQLiteDB on closed WAL DB on Windows: %v", err)
	}
	if len(snap.Tags) != 1 || snap.Tags[0].Label != "wal-backup-tag" {
		t.Fatalf("unexpected tags: %+v", snap.Tags)
	}
	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("ReadSQLiteDB created unexpected -wal sidecar")
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("ReadSQLiteDB created unexpected -shm sidecar")
	}
}
