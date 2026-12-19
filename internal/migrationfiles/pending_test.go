package migrationfiles_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// countingDB counts the reads of the journal's file_ops table.
type countingDB struct {
	*sql.DB
	reads int
}

func (c *countingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "file_ops") {
		c.reads++
	}
	return c.DB.QueryContext(ctx, query, args...)
}

// A migration checks every changed or new file against the journal's open
// ops. It reads them once for the whole migration, not once per file, and
// still tells each file apart: a pending delete, an uncommitted placement
// and an uncommitted folder move refuse their files, while a distinct hard
// link of a deleted file and files elsewhere migrate.
func TestPendingRemovalsReadsTheJournalOncePerMigration(t *testing.T) {
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := func(parts ...string) string {
		p := filepath.Join(append([]string{dir}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	deleted := file("a", "deleted.mkv")
	link := filepath.Join(dir, "a", "link.mkv")
	if err := os.Link(deleted, link); err != nil {
		t.Fatal(err)
	}
	placed := file("b", "placed.mkv")
	moved := file("moved", "inside.mkv")
	other := file("c", "other.mkv")
	for i := range 50 {
		file("unrelated", strings.Repeat("u", i+1)+".mkv")
	}

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	insert := func(group, kind, src, dst string, commit bool) {
		t.Helper()
		q := st.WriteQueries()
		if _, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
			GroupID: group, Seq: 1, MediaType: "movie", MediaID: 1, Kind: kind,
			Src: src, Dst: dst, Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-18T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		if commit {
			if _, err := q.CommitFileOpGroup(ctx, group); err != nil {
				t.Fatal(err)
			}
		}
	}
	insert("delete", "remove", deleted, "", true)
	insert("place", "place", "/downloads/placed.mkv", placed, false)
	insert("move", "move_dir", "/elsewhere", filepath.Join(dir, "moved"), false)
	for i := range 50 {
		name := strings.Repeat("u", i+1) + ".mkv"
		insert("unrelated-"+name, "remove", filepath.Join(dir, "unrelated", name), "", true)
	}

	db := &countingDB{DB: st.WriterDB()}
	pending := migrationfiles.NewPendingRemovals(sqlc.New(db))
	for _, tc := range []struct {
		path    string
		refused bool
	}{
		{deleted, true},
		{link, false},
		{placed, true},
		{moved, true},
		{other, false},
		{filepath.Join(dir, "c", "new.mkv"), false},
	} {
		err := pending.Refuse(ctx, tc.path)
		if got := errors.Is(err, migrationfiles.ErrRemovalPending); got != tc.refused {
			t.Errorf("Refuse(%q) = %v, want refused %v", tc.path, err, tc.refused)
		}
	}
	if db.reads != 1 {
		t.Fatalf("the journal's open ops were read %d times for one migration, want once", db.reads)
	}
}
