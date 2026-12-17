package fsjournal_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const movieID = 1

var (
	templateOnce sync.Once
	templateDir  string
	templateDB   string
	templateErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if templateDir != "" {
		_ = os.RemoveAll(templateDir)
	}
	os.Exit(code)
}

// openStore returns a migrated store with one movie, copied from a template
// so each abort point starts from a fresh database quickly.
func openStore(t *testing.T) *store.Store {
	t.Helper()
	templateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fsjournal-template-")
		if err != nil {
			templateErr = err
			return
		}
		templateDir = dir
		templateDB = filepath.Join(dir, "template.db")
		ctx := context.Background()
		st, err := store.Open(ctx, templateDB)
		if err != nil {
			templateErr = err
			return
		}
		_, templateErr = st.WriterDB().ExecContext(ctx, `
			INSERT INTO quality_profiles (id, name, cutoff, items_json) VALUES (1, 'Any', 1, '[]');
			INSERT INTO movies (id, tmdb_id, title, quality_profile_id, added_at) VALUES (1, 1, 'Movie', 1, '2026-01-01T00:00:00Z');
		`)
		if cerr := st.Close(); templateErr == nil {
			templateErr = cerr
		}
	})
	if templateErr != nil {
		t.Fatalf("template store: %v", templateErr)
	}
	path := filepath.Join(t.TempDir(), "telecine.db")
	copyFile(t, templateDB, path)
	return reopen(t, path)
}

func reopen(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		t.Fatal(copyErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
}

// catalogEntry is a movie_files row. The content digest is kept in
// release_group so the checker can compare the row with the disk.
type catalogEntry struct {
	Path    string
	Content string
}

func setCatalog(ctx context.Context, q *sqlc.Queries, entries []catalogEntry) error {
	rows, err := q.ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := q.DeleteMovieFile(ctx, r.ID); err != nil {
			return err
		}
	}
	for _, e := range entries {
		if _, err := q.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID:      movieID,
			RelativePath: filepath.Base(e.Path),
			Path:         e.Path,
			Size:         int64(len(e.Content)),
			DateAdded:    "2026-01-01T00:00:00Z",
			ReleaseGroup: sha(e.Content),
			QualityJson:  "{}",
		}); err != nil {
			return err
		}
	}
	return nil
}

func catalog(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.ReadQueries().ListMovieFilesByMovie(context.Background(), movieID)
	if err != nil {
		t.Fatalf("list movie files: %v", err)
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.Path] = r.ReleaseGroup
	}
	return out
}

func fileOps(t *testing.T, st *store.Store) []sqlc.FileOp {
	t.Helper()
	rows, err := st.WriterDB().QueryContext(context.Background(),
		`SELECT id, group_id, seq, kind, src, dst, hold_path, recycle_to, status FROM file_ops ORDER BY id`)
	if err != nil {
		t.Fatalf("list file_ops: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []sqlc.FileOp
	for rows.Next() {
		var r sqlc.FileOp
		if err := rows.Scan(&r.ID, &r.GroupID, &r.Seq, &r.Kind, &r.Src, &r.Dst, &r.HoldPath, &r.RecycleTo, &r.Status); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// opOfKind returns the only file op of kind.
func opOfKind(t *testing.T, st *store.Store, kind string) sqlc.FileOp {
	t.Helper()
	var found []sqlc.FileOp
	for _, op := range fileOps(t, st) {
		if op.Kind == kind {
			found = append(found, op)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d %s ops, want 1", len(found), kind)
	}
	return found[0]
}

// problemsAt reports whether report lists exactly one kept file at each path.
func problemsAt(report fsjournal.Report, paths ...string) bool {
	if len(report.Problems) != len(paths) {
		return false
	}
	for _, p := range paths {
		n := 0
		for _, problem := range report.Problems {
			if problem.Path == p && !problem.Retry {
				n++
			}
		}
		if n != 1 {
			return false
		}
	}
	return true
}
