//go:build windows

package sqlitesnap_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/sqliteuri"
	"github.com/nklmilojevic/telecine/internal/store"
)

func TestWindowsSQLiteLockAndClosedWALSnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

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

	dstDB := filepath.Join(dir, "snapshot.db")
	if err := sqlitesnap.SnapshotConsistent(ctx, targetDB, dstDB); err != nil {
		t.Fatalf("SnapshotConsistent on closed WAL target on Windows: %v", err)
	}
	if _, err := os.Stat(targetDB + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("snapshot created unexpected -wal sidecar")
	}
	if _, err := os.Stat(targetDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("snapshot created unexpected -shm sidecar")
	}

	q := url.Values{}
	q.Set("mode", "ro")
	snapDB, err := sql.Open("sqlite", sqliteuri.File(dstDB, q))
	if err != nil {
		t.Fatalf("open snapshot DB: %v", err)
	}
	defer func() { _ = snapDB.Close() }()

	var label string
	if err := snapDB.QueryRowContext(ctx, `SELECT label FROM tags WHERE label = ?`, "existing-tag").Scan(&label); err != nil {
		t.Fatalf("query existing-tag from snapshot DB: %v", err)
	}
	if label != "existing-tag" {
		t.Fatalf("snapshot tag label = %q, want %q", label, "existing-tag")
	}
}
