package library_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store"
)

// openOp records an open journal op of movie id 7.
func openOp(t *testing.T, st *store.Store, kind, src, dst string) {
	t.Helper()
	if _, err := st.WriterDB().ExecContext(context.Background(),
		`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at) VALUES ('g', 1, 'movie', 7, ?, ?, ?, 'intent', ?)`,
		kind, src, dst, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
}

func assertOpenUnder(t *testing.T, st *store.Store, path string) {
	t.Helper()
	got, err := library.OpenOpsUnder(context.Background(), st, path, fsjournal.Media{})
	if err != nil || !slices.Equal(got, []fsjournal.Media{fsjournal.Movie(7)}) {
		t.Fatalf("open ops under %q = %v, %v; want movie 7's", path, got, err)
	}
}

// An op recorded under a symlinked root still holds the folder when the
// new entry names it by its real path.
func TestOpenOpsUnderAFolderMatchARecordThroughASymlinkedRoot(t *testing.T) {
	e := newMoveEnv(t, nil)
	link := filepath.Join(filepath.Dir(e.rootA), "movies-link")
	if err := os.Symlink(e.rootA, link); err != nil {
		t.Fatal(err)
	}
	openOp(t, e.st, "remove", filepath.Join(link, "Arrival (2016)", "Arrival (2016).mkv"), "")
	assertOpenUnder(t, e.st, e.src)
}

// On a case-insensitive volume a case alias of the folder is the folder.
func TestOpenOpsUnderAFolderMatchARecordThroughACaseAlias(t *testing.T) {
	e := newMoveEnv(t, nil)
	alias := filepath.Join(e.rootA, strings.ToUpper(filepath.Base(e.src)))
	if _, err := os.Stat(alias); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}
	openOp(t, e.st, "remove", filepath.Join(alias, "Arrival (2016).mkv"), "")
	assertOpenUnder(t, e.st, e.src)
}

// An open folder move whose destination holds the new entry's folder
// moves that folder away if it rolls back.
func TestOpenOpsUnderAFolderMatchAnOpenMoveOfAFolderAboveIt(t *testing.T) {
	e := newMoveEnv(t, nil)
	openOp(t, e.st, "move_dir", filepath.Join(e.rootB, "Arrival (2016)"), e.src)
	assertOpenUnder(t, e.st, filepath.Join(e.src, "Extras"))
}

// A series moved onto a folder another media's unfinished delete still
// removes files from is refused, as a movie's path change is: a rescan
// would catalog files the delete then takes.
func TestSeriesPathChangeOntoAFolderWithAnUnfinishedDeleteIsRefused(t *testing.T) {
	e := newTVEnv(t)
	other := filepath.Join(e.root, "Other")
	if err := os.MkdirAll(other, 0o750); err != nil {
		t.Fatal(err)
	}
	openOp(t, e.st, "remove", filepath.Join(other, "Other.S01E01.mkv"), "")
	current, err := e.svc.Get(e.ctx, e.series.ID)
	if err != nil {
		t.Fatal(err)
	}
	moved := *current
	moved.Path = other
	if _, err := e.svc.Update(e.ctx, moved); !errors.Is(err, library.ErrInvalidRootFolder) {
		t.Fatalf("Update onto a folder with an unfinished delete = %v, want ErrInvalidRootFolder", err)
	}
	if got, err := e.svc.Get(e.ctx, e.series.ID); err != nil || got.Path != current.Path {
		t.Fatalf("series after the refused edit = %+v, %v; want its path unchanged", got, err)
	}
}

// A committed delete whose recycle target is below the folder publishes
// its file there when it is replayed, wherever its source is.
func TestOpenOpsUnderAFolderMatchARecycleTargetBelowIt(t *testing.T) {
	e := newMoveEnv(t, nil)
	if _, err := e.st.WriterDB().ExecContext(context.Background(),
		`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, recycle_to, status, created_at) VALUES ('g', 1, 'movie', 7, 'remove', ?, '', ?, 'applied', ?)`,
		filepath.Join(e.rootB, "Other (2020)", "Other (2020).mkv"), filepath.Join(e.src, "bin", "Other (2020).mkv"),
		time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	assertOpenUnder(t, e.st, e.src)
}
