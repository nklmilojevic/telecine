package migrationfiles_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func pendingWorld(t *testing.T) (string, *store.Store, func(path string), func(kind, src, dst string)) {
	t.Helper()
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	intent := func(kind, src, dst string) {
		t.Helper()
		if _, err := st.WriteQueries().InsertFileOp(ctx, sqlc.InsertFileOpParams{
			GroupID: "move", Seq: 1, MediaType: "movie", MediaID: 1, Kind: kind,
			Src: src, Dst: dst, Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-18T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
	}
	return dir, st, write, intent
}

// A dry run reads outside the migration's writer transaction, so a move
// can start while it runs. A file the move published after the preview
// checked an earlier one is still refused, as the apply would refuse it.
func TestPendingRemovalsPreviewSeesAnOpStartedDuringIt(t *testing.T) {
	ctx := context.Background()
	dir, st, write, intent := pendingWorld(t)
	earlier := filepath.Join(dir, "earlier", "earlier.mkv")
	write(earlier)
	pending := migrationfiles.NewPreviewPendingRemovals(st.ReadQueries())
	if err := pending.Refuse(ctx, earlier); err != nil {
		t.Fatalf("Refuse(%q) = %v before any op started", earlier, err)
	}

	moved := filepath.Join(dir, "moved")
	later := filepath.Join(moved, "later.mkv")
	intent("move_dir", filepath.Join(dir, "source"), moved)
	write(later)
	if err := pending.Refuse(ctx, later); !errors.Is(err, migrationfiles.ErrRemovalPending) {
		t.Fatalf("Refuse(%q) = %v; want the move that started during the preview to refuse it", later, err)
	}
}
