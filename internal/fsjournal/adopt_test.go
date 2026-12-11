package fsjournal_test

import (
	"context"
	"errors"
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
	forgotten := false
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library")))
	report, err := j.Adopt(ctx, fsjournal.Movie(movieID), []string{e.path("downloads/Release"), e.path("downloads/Other")}, []fsjournal.LegacyOp{
		{Kind: fsjournal.KindRemoveSource, Src: e.path("downloads/Release/movie.mkv"), Dst: keeper, Hold: held, SrcID: heldID, DstID: keepID},
		{Kind: fsjournal.KindRemoveSource, Src: kept, Dst: keeper, Refuse: "content does not match its keeper"},
	}, func(*sqlc.Queries) error { forgotten = true; return nil })
	if err != nil || !forgotten {
		t.Fatalf("adopt: %v forgotten=%v", err, forgotten)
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

	boom := errors.New("key not deleted")
	if _, err := j.Adopt(ctx, fsjournal.Movie(movieID), nil, []fsjournal.LegacyOp{
		{Kind: fsjournal.KindRetire, Src: keeper, Dst: keeper},
	}, func(*sqlc.Queries) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("adopt = %v", err)
	}
	if got := strings.Join(e.statuses(), " "); got != "remove_source:done remove_source:aborted" {
		t.Fatalf("a failed adoption left ops: %s", got)
	}
}
