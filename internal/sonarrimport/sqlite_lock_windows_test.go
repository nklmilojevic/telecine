//go:build windows

package sonarrimport

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/store"
)

func TestWindowsSQLiteLockAndClosedWALPreview(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Seed a cleanly closed WAL-mode Telecine target DB.
	targetDB := filepath.Join(dir, "telecine.db")
	st, err := store.Open(ctx, targetDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := st.WriteQueries().CreateTag(ctx, "existing-tag"); err != nil {
		_ = st.Close()
		t.Fatalf("seed existing-tag: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Verify the SQLite lock prevents concurrent acquisition until the holder closes.
	first, err := sqlitesnap.OpenAndLockSource(targetDB)
	if err != nil {
		t.Fatalf("first OpenAndLockSource: %v", err)
	}
	second, err := sqlitesnap.OpenAndLockSource(targetDB)
	if second != nil {
		_ = second.Close()
	}
	if !errors.Is(err, sqlitesnap.ErrLockContended) {
		_ = first.Close()
		t.Fatalf("second OpenAndLockSource: want lock contention, got %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first lock handle: %v", err)
	}

	// Seed a minimal Sonarr source DB and preview against the cleanly closed WAL target.
	sonarrDB := filepath.Join(dir, "sonarr.db")
	sdb, err := sql.Open("sqlite", sonarrDB)
	if err != nil {
		t.Fatalf("open sonarr.db: %v", err)
	}
	if _, err := sdb.Exec(`
		CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL);
		INSERT INTO Tags (Id, Label) VALUES (1, 'existing-tag'), (2, 'new-tag');
	`); err != nil {
		_ = sdb.Close()
		t.Fatalf("seed sonarr.db: %v", err)
	}
	if err := sdb.Close(); err != nil {
		t.Fatalf("close sonarr.db: %v", err)
	}

	rep, err := Run(ctx, Options{
		FromDB:   sonarrDB,
		TargetDB: targetDB,
		DryRun:   true,
	})
	if err != nil {
		t.Fatalf("dry-run against closed WAL target on Windows: %v", err)
	}
	if rep.Counts.Tags.Unchanged != 1 || rep.Counts.Tags.Created != 1 {
		t.Fatalf("expected dry-run tags unchanged=1 created=1, got %+v", rep.Counts.Tags)
	}
	if _, err := os.Stat(targetDB + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("dry-run created unexpected -wal sidecar")
	}
	if _, err := os.Stat(targetDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("dry-run created unexpected -shm sidecar")
	}
}
