package store_test

import (
	"context"
	"testing"
)

// History keeps the index of its exact download ID, and no longer the
// expression index of a normalised one, which no query reads.
func TestHistoryHasNoNormalizedDownloadIDIndex(t *testing.T) {
	st, _ := openTestStore(t)
	rows, err := st.ReaderDB().QueryContext(context.Background(), `SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'history'`)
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
	if have["idx_history_normalized_download_id"] {
		t.Fatal("history still has idx_history_normalized_download_id")
	}
	if !have["idx_history_download_id"] {
		t.Fatalf("history indexes = %v, want idx_history_download_id kept", have)
	}
}
