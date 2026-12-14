package fsjournal_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

func TestIntendRejectsAParentStepInAPath(t *testing.T) {
	e := newRealEnv(t)
	e.write("other/sub/.keep", "")
	elsewhere := e.write("other/film.mkv", "elsewhere")
	pinned := e.write("library/film.mkv", "library")
	if err := os.Symlink(e.path("other/sub"), e.path("library/link")); err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.Remove(e.path("library/link") + "/../film.mkv")
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted a path whose \"..\" follows a symlink")
	}
	_, _ = g.Close(context.Background())
	assertContent(t, elsewhere, "elsewhere")
	assertContent(t, pinned, "library")
}

func TestIntendRejectsAParentStepInARecycleBin(t *testing.T) {
	e := newRealEnv(t)
	e.write("other/sub/.keep", "")
	old := e.write("library/old.mkv", "old")
	if err := os.Symlink(e.path("other/sub"), e.path("library/link")); err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.Remove(old, fsjournal.RecycleTo(e.path("library/link")+"/../bin"))
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted a recycle bin whose \"..\" follows a symlink")
	}
	_, _ = g.Close(context.Background())
	assertContent(t, old, "old")
}

func TestIntendRejectsAPlacementInsideADirectoryTheGroupMoves(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/downloads/new.mkv", []byte("new"))
	e.ffs.WriteFile("/library/A/.keep", nil)
	g := e.begin()
	g.Place("/downloads/new.mkv", "/library/A/new.mkv", fsjournal.PlaceLink)
	g.MoveDir("/library/A", "/library/B")
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted a placement that the group's directory move relocates")
	}
	if ops := fileOps(t, e.st); len(ops) != 0 {
		t.Fatalf("recorded %d ops", len(ops))
	}
}

func TestAGroupPlacesIntoADirectoryItMovedEarlier(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/new.mkv", []byte("new"))
	e.ffs.WriteFile("/downloads/extra.srt", []byte("srt"))
	e.ffs.WriteFile("/library/A/a.mkv", []byte("a"))
	e.ffs.WriteFile("/library/A/Subs/.keep", nil)
	g := e.begin()
	g.MoveDir("/library/A", "/library/B")
	g.Place("/downloads/new.mkv", "/library/B/new.mkv", fsjournal.PlaceLink)
	g.Place("/downloads/extra.srt", "/library/B/Subs/extra.srt", fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatalf("intend: %v", err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/library/B/a.mkv": "a", "/library/B/new.mkv": "new", "/library/B/Subs/extra.srt": "srt"} {
		if e.content(path) != sha(want) {
			t.Fatalf("%s does not hold %q: %v", path, want, e.ffs.Tree())
		}
	}
}

func TestIntendRejectsAMoveDestinationInsideADirectoryTheGroupMoves(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/library/C/c.mkv", []byte("c"))
	e.ffs.WriteFile("/library/A/a.mkv", []byte("a"))
	g := e.begin()
	g.MoveDir("/library/C", "/library/A/C")
	g.MoveDir("/library/A", "/library/B")
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted a directory move into a directory the group moves")
	}
	if ops := fileOps(t, e.st); len(ops) != 0 {
		t.Fatalf("recorded %d ops", len(ops))
	}
}

func TestIntendRejectsDeletingAFileInsideADirectoryTheGroupMoves(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/library/A/old.mkv", []byte("old"))
	g := e.begin()
	g.MoveDir("/library/A", "/library/B")
	g.Remove("/library/A/old.mkv")
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted deleting a file that the group's directory move relocates")
	}
	if ops := fileOps(t, e.st); len(ops) != 0 {
		t.Fatalf("recorded %d ops", len(ops))
	}
}

func TestIntendRejectsDeletingAKeeperThroughAnAlias(t *testing.T) {
	e := newRealEnv(t)
	old := e.write("library/M/old.mkv", "old")
	keeper := e.write("library/M/keeper.mkv", "new")
	if err := os.Symlink(e.path("library/M"), e.path("library/alias")); err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.Retire(old, keeper)
	g.Remove(e.path("library/alias/keeper.mkv"))
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted deleting a keeper through a symlinked directory")
	}
	_, _ = g.Close(context.Background())
	assertContent(t, keeper, "new")
}

func TestIntendRejectsAFinalNameStartupWouldSweep(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/library/M/a.mkv", []byte("a"))
	e.ffs.WriteFile("/downloads/b.mkv", []byte("b"))
	for _, build := range []func(g *fsjournal.Group){
		func(g *fsjournal.Group) { g.Rename("/library/M/a.mkv", "/library/M/a.mkv"+fsjournal.TempFileSuffix) },
		func(g *fsjournal.Group) {
			g.Place("/downloads/b.mkv", "/library/M/b.mkv"+fsjournal.TempFileSuffix, fsjournal.PlaceCopy)
		},
	} {
		g := e.begin()
		build(g)
		if err := g.Intend(context.Background()); err == nil {
			t.Fatal("accepted a final name ending in the temp suffix")
		}
		_, _ = g.Close(context.Background())
	}
	if ops := fileOps(t, e.st); len(ops) != 0 {
		t.Fatalf("recorded %d ops", len(ops))
	}
	if e.content("/library/M/a.mkv") != sha("a") {
		t.Fatal("source moved")
	}
}

func TestRemoveSourceNeedsAKeeperWithTheDownloadsBytes(t *testing.T) {
	ctx := context.Background()
	t.Run("existing keeper", func(t *testing.T) {
		e := newRealEnv(t)
		src := e.write("downloads/movie.mkv", "release")
		// Same size, different bytes: only the digest tells them apart.
		keeper := e.write("library/M/M.mkv", "RELEASE")
		g := e.begin()
		g.RemoveSource(src, keeper)
		if err := g.Intend(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.Apply(ctx); err == nil || !strings.Contains(err.Error(), "does not hold the bytes") {
			t.Fatalf("apply = %v, want the keeper refused for its bytes", err)
		}
		if _, err := g.Close(ctx); err != nil {
			t.Fatal(err)
		}
		assertContent(t, src, "release")
	})
	t.Run("placed keeper", func(t *testing.T) {
		e := newRealEnv(t)
		src := e.write("downloads/movie.mkv", "release")
		other := e.write("downloads/other.mkv", "RELEASE")
		keeper := e.path("library/M/M.mkv")
		g := e.begin()
		g.Place(other, keeper, fsjournal.PlaceCopy)
		g.RemoveSource(src, keeper)
		if err := g.Intend(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.Apply(ctx); err == nil || !strings.Contains(err.Error(), "does not hold the bytes") {
			t.Fatalf("apply = %v, want the placed keeper refused for its bytes", err)
		}
		if _, err := g.Close(ctx); err != nil {
			t.Fatal(err)
		}
		assertContent(t, src, "release")
		assertMissing(t, keeper)
	})
	t.Run("identical keeper placed from another file", func(t *testing.T) {
		e := newRealEnv(t)
		src := e.write("downloads/movie.mkv", "release")
		other := e.write("downloads/copy/movie.mkv", "release")
		keeper := e.path("library/M/M.mkv")
		g := e.begin()
		g.Place(other, keeper, fsjournal.PlaceCopy)
		g.RemoveSource(src, keeper)
		if err := g.Intend(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.Apply(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.Commit(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := g.Finish(ctx); err != nil {
			t.Fatal(err)
		}
		assertMissing(t, src)
		assertContent(t, other, "release")
		assertContent(t, keeper, "release")
	})
}

func TestFirstLinkPlacementRefusesASourceChangedAfterIntend(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/M/M.mkv")
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// A plain link records its source by stat (tiered identity), so a
	// change that keeps the size and restores the mtime is not seen here;
	// a keeper is still verified in full before anything is removed.
	before := lstat(t, src)
	e.write("downloads/movie.mkv", "RELEASE")
	later := before.ModTime().Add(time.Second)
	if err := os.Chtimes(src, later, later); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err == nil {
		t.Fatal("linked a source whose bytes changed after Intend")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, dst)
	assertContent(t, src, "RELEASE")
}

func TestCopyRollbackKeepsTheCopyWhenTheSourceIsGone(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceCopy)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ffs.Remove("/downloads/movie.mkv"); err != nil {
		t.Fatal(err)
	}
	report, err := g.Close(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e.content("/library/M/M.mkv") != sha("release") {
		t.Fatal("rollback deleted the only copy of the bytes")
	}
	// The directory the group made keeps the copy too, so it is reported
	// alongside it; neither is left for a retry.
	if !problemsAt(report, "/library/M/M.mkv", "/library/M") {
		t.Fatalf("problems = %+v", report.Problems)
	}
}

func TestIntendRejectsAnUnknownPlaceMode(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g := e.begin()
	g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceMode(7))
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted an unknown place mode")
	}
	if ops := fileOps(t, e.st); len(ops) != 0 {
		t.Fatalf("recorded %d ops", len(ops))
	}
}

func TestClosedGroupReportsNoPlacements(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := g.Placed(); len(got) != 0 {
		t.Fatalf("closed group reports %+v", got)
	}
	unapplied := e.begin()
	unapplied.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	if _, err := unapplied.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := unapplied.Placed(); len(got) != 0 {
		t.Fatalf("closed unapplied group reports %+v", got)
	}
}

func TestRecoverSweepsARootWithAnOrdinaryParentStep(t *testing.T) {
	e := newRealEnv(t)
	e.write("instance/.keep", "")
	stale := e.write("data/a"+fsjournal.TempFileSuffix, "x")
	root := e.path("instance") + string(filepath.Separator) + ".." + string(filepath.Separator) + "data"
	if _, err := fsjournal.Recover(context.Background(), e.st, []string{root}); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, stale)
}

func TestRecoverSweepsARelativeRootWithAnOrdinaryParentStep(t *testing.T) {
	e := newRealEnv(t)
	e.write("instance/.keep", "")
	stale := e.write("data/a"+fsjournal.TempFileSuffix, "x")
	t.Chdir(e.root)
	report, err := fsjournal.Recover(context.Background(), e.st, []string{"instance/../data"})
	if err != nil || report.TempCleanupErr != nil {
		t.Fatalf("recover = %v, temp cleanup error %v", err, report.TempCleanupErr)
	}
	assertMissing(t, stale)
}

func TestRecoverSweepsASymlinkedRootNamedWithATrailingSeparator(t *testing.T) {
	for _, suffix := range []string{"/", "/."} {
		t.Run(suffix, func(t *testing.T) {
			e := newRealEnv(t)
			stale := e.write("real/a"+fsjournal.TempFileSuffix, "x")
			if err := os.Symlink(e.path("real"), e.path("link")); err != nil {
				t.Fatal(err)
			}
			report, err := fsjournal.Recover(context.Background(), e.st, []string{e.path("link") + suffix})
			if err != nil || report.TempCleanupErr != nil {
				t.Fatalf("recover = %v, temp cleanup error %v", err, report.TempCleanupErr)
			}
			assertMissing(t, stale)
		})
	}
}

func TestIntendRejectsAnEmptyRecycleBin(t *testing.T) {
	e := newRealEnv(t)
	old := e.write("library/old.mkv", "old")
	g := e.begin()
	g.Remove(old, fsjournal.RecycleTo(""))
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted a recycle bin with no path")
	}
	_, _ = g.Close(context.Background())
	assertContent(t, old, "old")
}

func TestApplyDoesNotRecreateAParentThatVanishedAfterIntend(t *testing.T) {
	e := newRealEnv(t)
	src := e.write("downloads/new.mkv", "new")
	if err := os.MkdirAll(e.path("library/A"), 0o750); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	g := e.begin()
	g.Place(src, e.path("library/A/new.mkv"), fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.path("library/A")); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err == nil {
		t.Fatal("applied into a parent the group never recorded making")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, e.path("library/A"))
	assertContent(t, src, "new")
}
