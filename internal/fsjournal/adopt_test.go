package fsjournal_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestAdoptedRemovalsFinishAtRecoveryAndRefusedOnesAreKept(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	keeper := e.write("library/Movie/Movie.mkv", "release")
	held := e.write("downloads/Release/.telecine-source-0123456789abcdef/movie.mkv", "release")
	kept := e.write("downloads/Other/other.mkv", "other")
	keepID, _, err := fsjournal.CaptureIdentity(ctx, fsjournal.Rooted(fsjournal.OS{}, e.root), keeper)
	if err != nil {
		t.Fatal(err)
	}
	heldID, _, err := fsjournal.CaptureIdentity(ctx, fsjournal.Rooted(fsjournal.OS{}, e.root), held)
	if err != nil {
		t.Fatal(err)
	}
	const legacyKey = "legacy:cleanup"
	saveLegacy := func() {
		t.Helper()
		if _, err := e.st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: legacyKey, ValueJson: "[]", UpdatedAt: "now"}); err != nil {
			t.Fatal(err)
		}
	}
	legacyKept := func() bool {
		t.Helper()
		_, err := e.st.ReadQueries().GetSetting(ctx, legacyKey)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return err == nil
	}
	forget := func(q *sqlc.Queries) error { return q.DeleteSetting(ctx, legacyKey) }
	saveLegacy()
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library")))
	report, err := j.Adopt(ctx, fsjournal.Movie(movieID), []string{e.path("downloads/Release"), e.path("downloads/Other")}, []fsjournal.LegacyOp{
		{Kind: fsjournal.KindRemoveSource, Src: e.path("downloads/Release/movie.mkv"), Dst: keeper, Hold: held, SrcID: heldID, DstID: keepID},
		{Kind: fsjournal.KindRemoveSource, Src: kept, Dst: keeper, Refuse: "content does not match its keeper"},
	}, forget)
	if err != nil || legacyKept() {
		t.Fatalf("adopt: %v; legacy record kept = %v", err, legacyKept())
	}
	if len(report.Problems) != 1 || report.Problems[0].Path != kept {
		t.Fatalf("problems = %+v", report.Problems)
	}
	if got := strings.Join(e.statuses(), " "); got != "remove_source:applied remove_source:aborted" {
		t.Fatalf("ops = %s", got)
	}
	e.lock.Unlock()
	if r, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"))).Recover(ctx); err != nil || len(r.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, r.Problems)
	}
	assertMissing(t, held)
	assertContent(t, keeper, "release")
	assertContent(t, kept, "other")

	// The legacy record is deleted, then the adoption fails: both roll back.
	saveLegacy()
	boom := errors.New("adoption failed")
	if _, err := j.Adopt(ctx, fsjournal.Movie(movieID), nil, []fsjournal.LegacyOp{
		{Kind: fsjournal.KindRetire, Src: keeper, Dst: keeper},
	}, func(q *sqlc.Queries) error {
		if err := forget(q); err != nil {
			return err
		}
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("adopt = %v", err)
	}
	if got := strings.Join(e.statuses(), " "); got != "remove_source:done remove_source:aborted" {
		t.Fatalf("a failed adoption left ops: %s", got)
	}
	if !legacyKept() {
		t.Fatal("a failed adoption deleted the legacy record")
	}
}

func TestAdoptRefusesARootItCannotUseAndNamesIt(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	held := e.write("downloads/Release/movie.mkv", "release")
	// A ".." after a symlink names a directory only the kernel can resolve.
	if err := os.Symlink(e.path("downloads/Release"), e.path("link")); err != nil {
		t.Fatal(err)
	}
	root := e.path("link") + "/../Release"
	// Cleaning the spelling lexically names a configured root.
	if err := os.Mkdir(e.path("Release"), 0o750); err != nil {
		t.Fatal(err)
	}
	forgotten := false
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"), e.path("Release")))
	_, err := j.Adopt(ctx, fsjournal.Movie(movieID), []string{root}, []fsjournal.LegacyOp{
		{Kind: fsjournal.KindRemove, Src: held},
	}, func(*sqlc.Queries) error { forgotten = true; return nil })
	if err == nil || !strings.Contains(err.Error(), root) {
		t.Fatalf("adopt = %v, want an error naming %q", err, root)
	}
	if forgotten || len(e.statuses()) != 0 {
		t.Fatalf("adopted through an unusable root: forgotten=%v ops=%v", forgotten, e.statuses())
	}
	assertContent(t, held, "release")
}
