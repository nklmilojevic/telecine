package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
)

// History keeps the index of its exact download ID, and no longer the
// expression index of a normalised one, which no query reads: on a fresh
// database, and on one from before migration 017, which made the index.
func TestHistoryHasNoNormalizedDownloadIDIndex(t *testing.T) {
	st, _ := openTestStore(t)
	checkHistoryIndexes(t, st.ReaderDB())

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v0.3.0.db")
	raw := openAt(ctx, t, dbPath, "010_file_ops.sql")
	if have := historyIndexes(t, raw); !have["idx_history_normalized_download_id"] {
		t.Fatalf("history indexes before the upgrade = %v, want idx_history_normalized_download_id", have)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	checkHistoryIndexes(t, upgraded.ReaderDB())
}

func checkHistoryIndexes(t *testing.T, db *sql.DB) {
	t.Helper()
	have := historyIndexes(t, db)
	if have["idx_history_normalized_download_id"] {
		t.Fatal("history still has idx_history_normalized_download_id")
	}
	if !have["idx_history_download_id"] {
		t.Fatalf("history indexes = %v, want idx_history_download_id kept", have)
	}
}

func historyIndexes(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'history'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return have
}
