package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A migration checks every file it writes against the journal's open ops;
// on a long journal that lookup reads the open-ops index, never the
// finished history.
func TestOpenFileOpsLookupReadsOnlyTheOpenOpsIndex(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("queries", "file_ops.sql"))
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := strings.Cut(string(src), "-- name: ListOpenFileOpsUnordered :many\n")
	if !ok {
		t.Fatal("query ListOpenFileOpsUnordered not found")
	}
	block, _, _ = strings.Cut(block, "\n-- name:")
	var query []string
	for line := range strings.SplitSeq(block, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			query = append(query, line)
		}
	}
	s, _ := openTestStore(t)
	rows, err := s.WriterDB().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+strings.Join(query, "\n"))
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "idx_file_ops_open") {
		t.Fatalf("open ops lookup does not read the open-ops index:\n%s", strings.Join(plan, "\n"))
	}
}
