package fsjournal_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// confinedJournal is a journal over the real filesystem that may change only
// <root>/library and <root>/downloads.
func confinedJournal(e *realEnv) *fsjournal.Journal {
	for _, dir := range []string{"library", "downloads", "outside"} {
		if err := os.MkdirAll(e.path(dir), 0o750); err != nil {
			e.t.Fatal(err)
		}
	}
	return fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"), e.path("downloads")))
}

func beginWith(e *realEnv, j *fsjournal.Journal) *fsjournal.Group {
	e.t.Helper()
	g, err := j.Begin(context.Background(), e.lock, 0)
	if err != nil {
		e.t.Fatalf("begin: %v", err)
	}
	return g
}

// swapForSymlink moves dir aside and puts a symlink to target in its place.
func swapForSymlink(t *testing.T, dir, target string) {
	t.Helper()
	if err := os.Rename(dir, dir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(from, to); err != nil {
		t.Fatal(err)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func hasProblem(report fsjournal.Report, reason string) bool {
	return slices.ContainsFunc(report.Problems, func(p fsjournal.Problem) bool {
		return !p.Retry && strings.Contains(p.Reason, reason)
	})
}

func TestGroupRefusesPathsOutsideItsRoots(t *testing.T) {
	e := newRealEnv(t)
	j := confinedJournal(e)
	src := e.write("downloads/movie.mkv", "release")
	for _, dst := range []string{e.path("outside/movie.mkv"), e.path("library2/movie.mkv")} {
		g := beginWith(e, j)
		g.Place(src, dst, fsjournal.PlaceCopy)
		if err := g.Intend(context.Background()); !errors.Is(err, fsjournal.ErrOutsideRoots) {
			t.Fatalf("intend with destination %q = %v, want ErrOutsideRoots", dst, err)
		}
		if _, err := g.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	// Unclean, the path names a directory under a root until ".." is
	// resolved; the group refuses it before it is cleaned.
	traversal := e.path("library") + "/../outside/movie.mkv"
	g := beginWith(e, j)
	g.Place(src, traversal, fsjournal.PlaceCopy)
	if err := g.Intend(context.Background()); err == nil || errors.Is(err, fsjournal.ErrOutsideRoots) || !strings.Contains(err.Error(), `contains ".."`) {
		t.Fatalf("intend with destination %q = %v, want the \"..\" refusal", traversal, err)
	}
	if _, err := g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := names(t, e.path("outside")); len(got) != 0 {
		t.Fatalf("wrote outside the roots: %v", got)
	}
	if got := e.statuses(); len(got) != 0 {
		t.Fatalf("recorded ops for a refused group: %v", got)
	}
}

func TestPlaceNeverWritesThroughASymlinkedDirectory(t *testing.T) {
	e := newRealEnv(t)
	j := confinedJournal(e)
	src := e.write("downloads/movie.mkv", "release")
	if err := os.Symlink(e.path("outside"), e.path("library/Movie")); err != nil {
		t.Fatal(err)
	}
	g := beginWith(e, j)
	g.Place(src, e.path("library/Movie/Movie.mkv"), fsjournal.PlaceCopy)
	if err := g.Intend(context.Background()); !errors.Is(err, fsjournal.ErrSymlinkInPath) {
		t.Fatalf("intend = %v, want ErrSymlinkInPath", err)
	}
	_, _ = g.Close(context.Background())
	if got := names(t, e.path("outside")); len(got) != 0 {
		t.Fatalf("wrote through the symlink: %v", got)
	}
}

func TestPlaceRefusesADestinationParentSwappedForASymlinkAfterIntend(t *testing.T) {
	e := newRealEnv(t)
	j := confinedJournal(e)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	if err := os.Mkdir(e.path("library/Movie"), 0o750); err != nil {
		t.Fatal(err)
	}
	g := beginWith(e, j)
	g.Place(src, e.path("library/Movie/Movie.mkv"), fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatalf("intend: %v", err)
	}
	swapForSymlink(t, e.path("library/Movie"), e.path("outside"))
	if err := g.Apply(ctx); !errors.Is(err, fsjournal.ErrSymlinkInPath) {
		t.Fatalf("apply = %v, want ErrSymlinkInPath", err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := names(t, e.path("outside")); len(got) != 0 {
		t.Fatalf("wrote through the symlink: %v", got)
	}
	assertContent(t, src, "release")
}

func TestFinishKeepsASourceWhoseParentWasSwappedForASymlink(t *testing.T) {
	e := newRealEnv(t)
	j := confinedJournal(e)
	ctx := context.Background()
	src := e.write("downloads/Release/movie.mkv", "release")
	dst := e.path("library/Movie/Movie.mkv")
	g := beginWith(e, j)
	g.Place(src, dst, fsjournal.PlaceLink)
	g.RemoveSource(src, dst)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})

	// Another name for the same inode outside the roots, reached through a
	// symlink where the release directory was.
	decoy := e.path("outside/Release/movie.mkv")
	link(t, src, decoy)
	swapForSymlink(t, e.path("downloads/Release"), e.path("outside/Release"))

	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	assertContent(t, decoy, "release")
	assertContent(t, dst, "release")
	if !hasProblem(report, fsjournal.ErrSymlinkInPath.Error()) {
		t.Fatalf("problems = %+v, want a refusal naming the symlink", report.Problems)
	}
	if got := strings.Join(e.statuses(), " "); got != "make_dir:done place:done remove_source:aborted" {
		t.Fatalf("ops = %s", got)
	}
	if got := names(t, e.path("outside/Release")); !slices.Equal(got, []string{"movie.mkv"}) {
		t.Fatalf("journal wrote into the symlink target: %v", got)
	}
}

func TestRetireKeepsALibraryFileWhoseParentWasSwappedForASymlink(t *testing.T) {
	e := newRealEnv(t)
	j := confinedJournal(e)
	ctx := context.Background()
	old := e.write("library/Movie/Movie.720p.mkv", "old")
	src := e.write("downloads/movie.mkv", "new")
	dst := e.path("library/Other/Movie.1080p.mkv")
	g := beginWith(e, j)
	g.Place(src, dst, fsjournal.PlaceCopy)
	g.Retire(old, dst)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "new"})

	decoy := e.path("outside/Movie/Movie.720p.mkv")
	link(t, old, decoy)
	swapForSymlink(t, e.path("library/Movie"), e.path("outside/Movie"))

	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	assertContent(t, decoy, "old")
	if !hasProblem(report, fsjournal.ErrSymlinkInPath.Error()) {
		t.Fatalf("problems = %+v, want a refusal naming the symlink", report.Problems)
	}
	if got := strings.Join(e.statuses(), " "); got != "make_dir:done place:done retire:aborted" {
		t.Fatalf("ops = %s", got)
	}
}

func TestRollbackNeverRemovesThroughASymlinkedParent(t *testing.T) {
	e := newRealEnv(t)
	j := confinedJournal(e)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/Movie/movie.mkv")
	g := beginWith(e, j)
	g.Place(src, dst, fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	// The placed name now resolves to the download itself, the same inode
	// the rollback would remove.
	swapForSymlink(t, e.path("library/Movie"), e.path("downloads"))

	report, err := g.Close(ctx)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	assertContent(t, src, "release")
	if !hasProblem(report, fsjournal.ErrSymlinkInPath.Error()) {
		t.Fatalf("problems = %+v, want a refusal naming the symlink", report.Problems)
	}
	if got := strings.Join(e.statuses(), " "); got != "make_dir:aborted place:aborted" {
		t.Fatalf("ops = %s", got)
	}
}

func TestRecoverStaysWithinTheRootsAGroupRecordedAtIntend(t *testing.T) {
	for _, swapped := range []bool{false, true} {
		e := newRealEnv(t)
		j := confinedJournal(e)
		ctx := context.Background()
		src := e.write("downloads/Release/movie.mkv", "release")
		dst := e.path("library/Movie/Movie.mkv")
		g := beginWith(e, j)
		g.Place(src, dst, fsjournal.PlaceLink)
		g.RemoveSource(src, dst)
		e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
		_, _ = g.Close(ctx)
		e.lock.Unlock()
		decoy := e.path("outside/Release/movie.mkv")
		if swapped {
			link(t, src, decoy)
			swapForSymlink(t, e.path("downloads/Release"), e.path("outside/Release"))
		}

		// The download directory is no longer configured when recovery runs;
		// the group recorded it when it was intended.
		report, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"))).Recover(ctx)
		if err != nil {
			t.Fatalf("recover: %v", err)
		}
		assertContent(t, dst, "release")
		if !swapped {
			assertMissing(t, src)
			if len(report.Problems) != 0 {
				t.Fatalf("problems = %+v", report.Problems)
			}
			continue
		}
		assertContent(t, decoy, "release")
		if !hasProblem(report, fsjournal.ErrSymlinkInPath.Error()) {
			t.Fatalf("problems = %+v, want a refusal naming the symlink", report.Problems)
		}
		if got := strings.Join(e.statuses(), " "); got != "make_dir:done place:done remove_source:aborted" {
			t.Fatalf("ops = %s", got)
		}
	}
}

func TestOpenDirRefusesASymlinkedComponent(t *testing.T) {
	root := tempRoot(t)
	if err := os.MkdirAll(filepath.Join(root, "real/inner"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	d, err := fsjournal.OS{}.OpenDir(root, "real/inner")
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	for _, rel := range []string{"alias", "alias/inner"} {
		if _, err := (fsjournal.OS{}).OpenDir(root, rel); !errors.Is(err, fsjournal.ErrSymlinkInPath) {
			t.Fatalf("open %q = %v, want ErrSymlinkInPath", rel, err)
		}
	}
}

func TestCaseOnlyRenamesKeepTheEntry(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	e.write("library/the matrix (1999)/the matrix (1999).mkv", "movie")

	g := e.begin()
	g.MoveDir(e.path("library/the matrix (1999)"), e.path("library/The Matrix (1999)"))
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if got := names(t, e.path("library")); !slices.Equal(got, []string{"The Matrix (1999)"}) {
		t.Fatalf("library = %v", got)
	}

	g = e.begin()
	g.Rename(e.path("library/The Matrix (1999)/the matrix (1999).mkv"), e.path("library/The Matrix (1999)/The Matrix (1999).mkv"))
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if got := names(t, e.path("library/The Matrix (1999)")); !slices.Equal(got, []string{"The Matrix (1999).mkv"}) {
		t.Fatalf("movie dir = %v", got)
	}
	assertContent(t, e.path("library/The Matrix (1999)/The Matrix (1999).mkv"), "movie")
}

func TestRolledBackCaseOnlyRenameRestoresTheOriginalSpelling(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	e.write("library/movie (2020)/movie.mkv", "movie")
	g := e.begin()
	g.MoveDir(e.path("library/movie (2020)"), e.path("library/Movie (2020)"))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if got := names(t, e.path("library")); !slices.Equal(got, []string{"Movie (2020)"}) {
		t.Fatalf("after apply library = %v", got)
	}
	report, err := g.Close(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	if got := names(t, e.path("library")); !slices.Equal(got, []string{"movie (2020)"}) {
		t.Fatalf("after rollback library = %v", got)
	}
	assertContent(t, e.path("library/movie (2020)/movie.mkv"), "movie")
}

func TestCreateTempIsPublishedByARenameOrSweptByRecovery(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	dir := filepath.Dir(e.write("library/Movie/Movie.mkv", "movie"))
	writeTemp := func(g *fsjournal.Group, content string) string {
		t.Helper()
		f, tmp, err := g.CreateTemp(dir, "Movie.en.srt")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(tmp, fsjournal.TempFileSuffix) || filepath.Dir(tmp) != dir {
			t.Fatalf("temp path %q", tmp)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return tmp
	}

	dst := filepath.Join(dir, "Movie.en.srt")
	g := e.begin()
	g.Rename(writeTemp(g, "first"), dst)
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, dst, "first")

	// Replacing it retires the old subtitle once the new one is in place.
	g = e.begin()
	g.Rename(writeTemp(g, "second"), dst)
	g.Retire(dst, dst)
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, dst, "second")

	// A write a rolled-back group was to publish goes with the rollback.
	g = e.begin()
	tmp := writeTemp(g, "third")
	g.Rename(tmp, dst)
	g.Retire(dst, dst)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, dst, "second")
	assertMissing(t, tmp)

	// A write no group named is swept.
	g = e.begin()
	unnamed := writeTemp(g, "fourth")
	if _, _, err := g.CreateTemp(filepath.Dir(e.root), "x"); !errors.Is(err, fsjournal.ErrOutsideRoots) {
		t.Fatalf("temp outside the roots = %v", err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, unnamed, "fourth")
	e.lock.Unlock()
	if _, err := e.j.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, unnamed)
	if got := names(t, dir); !slices.Equal(got, []string{"Movie.en.srt", "Movie.mkv"}) {
		t.Fatalf("movie dir = %v", got)
	}

}

func TestSettleFinishesAGroupACrashLeftCommitted(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/Movie/Movie.mkv")
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceLink)
	g.RemoveSource(src, dst)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	_, _ = g.Close(ctx)

	report, err := e.j.Settle(ctx, e.lock)
	if err != nil || report.RolledForward != 1 || len(report.Problems) != 0 {
		t.Fatalf("settle: %v %+v", err, report)
	}
	assertMissing(t, src)
	assertContent(t, dst, "release")
	if got := strings.Join(e.statuses(), " "); got != "make_dir:done place:done remove_source:done" {
		t.Fatalf("ops = %s", got)
	}
}

func TestARootReplacedByASymlinkIsNotFollowed(t *testing.T) {
	e := newRealEnv(t)
	j := confinedJournal(e)
	src := e.write("downloads/movie.mkv", "release")
	// The library root is swapped for a symlink after the journal resolved it.
	swapForSymlink(t, e.path("library"), e.path("outside"))
	g := beginWith(e, j)
	g.Place(src, e.path("library/Movie/Movie.mkv"), fsjournal.PlaceCopy)
	if err := g.Intend(context.Background()); !errors.Is(err, fsjournal.ErrSymlinkInPath) {
		t.Fatalf("intend = %v, want ErrSymlinkInPath", err)
	}
	_, _ = g.Close(context.Background())
	if got := names(t, e.path("outside")); len(got) != 0 {
		t.Fatalf("wrote through the replaced root: %v", got)
	}
}

func TestAnAncestorOfARootReplacedByASymlinkIsNotFollowed(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	for _, dir := range []string{"media/library", "downloads", "elsewhere/library"} {
		if err := os.MkdirAll(e.path(dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("media/library"), e.path("downloads")))
	src := e.write("downloads/movie.mkv", "release")
	// An ancestor of the library root is swapped for a symlink after the
	// journal resolved the root.
	swapForSymlink(t, e.path("media"), e.path("elsewhere"))
	g := beginWith(e, j)
	g.Place(src, e.path("media/library/Movie/Movie.mkv"), fsjournal.PlaceCopy)
	if err := g.Intend(ctx); !errors.Is(err, fsjournal.ErrSymlinkInPath) {
		t.Fatalf("intend = %v, want ErrSymlinkInPath", err)
	}
	_, _ = g.Close(ctx)
	if got := names(t, e.path("elsewhere/library")); len(got) != 0 {
		t.Fatalf("wrote through the replaced ancestor: %v", got)
	}
}

func TestARootCreatedAfterTheJournalUnderASymlinkedAncestorIsUsable(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	if err := os.MkdirAll(e.path("real"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.path("real"), e.path("link")); err != nil {
		t.Fatal(err)
	}
	src := e.write("downloads/movie.mkv", "release")
	bin := e.path("link/recycle")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(bin, e.path("downloads")))
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	g := beginWith(e, j)
	g.Place(src, filepath.Join(bin, "Movie", "movie.mkv"), fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatalf("intend under a root made after the journal: %v", err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	_, _ = g.Close(ctx)
}

func TestARootUnderASearchOnlyAncestorIsUsable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	lib := e.path("locked/library")
	if err := os.MkdirAll(lib, 0o750); err != nil {
		t.Fatal(err)
	}
	src := e.write("downloads/movie.mkv", "release")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(lib, e.path("downloads")))
	// The ancestor may be searched but not read.
	if err := os.Chmod(e.path("locked"), 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.path("locked"), 0o750) })
	g := beginWith(e, j)
	g.Place(src, filepath.Join(lib, "Movie", "Movie.mkv"), fsjournal.PlaceCopy)
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(lib, "Movie", "Movie.mkv"), "release")
}

func TestRecoveryRefusesARecordedRootThatNowResolvesElsewhere(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	e.write("real/M/old.mkv", "old")
	e.write("real/M/new.mkv", "new")
	twin := e.write("other/M/old.mkv", "old")
	e.write("other/M/new.mkv", "new")
	link := e.path("link")
	if err := os.Symlink(e.path("real"), link); err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(link))
	g := beginWith(e, j)
	g.Retire(filepath.Join(link, "M/old.mkv"), filepath.Join(link, "M/new.mkv"))
	e.applyAndCommit(g)
	// The process stops before the retirement is finished, and the root's
	// symlink is then pointed at another directory.
	e.lock.Unlock()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.path("other"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := fsjournal.Recover(ctx, e.st, []string{link}); err == nil || !strings.Contains(err.Error(), strconv.Quote(link)) {
		t.Fatalf("recover = %v, want the moved root %q named", err, link)
	}
	if got := strings.Join(e.statuses(), " "); got != "retire:applied" {
		t.Fatalf("ops = %s, want the retirement still pending", got)
	}
	assertContent(t, twin, "old")
}

func TestRecoveryReplaysOtherGroupsWhenOnesRecordedRootResolvesElsewhere(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	e.write("real/M/old.mkv", "old")
	e.write("real/M/new.mkv", "new")
	e.write("other/M/old.mkv", "old")
	e.write("other/M/new.mkv", "new")
	otherOld := e.write("library/N/old.mkv", "old")
	e.write("library/N/new.mkv", "new")
	link := e.path("link")
	if err := os.Symlink(e.path("real"), link); err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(link, e.path("library")))
	g := beginWith(e, j)
	g.Retire(filepath.Join(link, "M/old.mkv"), filepath.Join(link, "M/new.mkv"))
	e.applyAndCommit(g)
	other, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Movie(movieID+1))
	if err != nil {
		t.Fatal(err)
	}
	g2, err := j.Begin(ctx, other, 0)
	if err != nil {
		t.Fatal(err)
	}
	g2.Retire(otherOld, e.path("library/N/new.mkv"))
	e.applyAndCommit(g2)
	// The process stops before either retirement is finished, and the first
	// group's root is then pointed at another directory.
	e.lock.Unlock()
	other.Unlock()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.path("other"), link); err != nil {
		t.Fatal(err)
	}
	report, err := fsjournal.Recover(ctx, e.st, []string{link, e.path("library")})
	if !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("recover = %v, want the moved root's group pending", err)
	}
	if len(report.Problems) != 1 || !report.Problems[0].Retry || !strings.Contains(report.Problems[0].Reason, strconv.Quote(link)) {
		t.Fatalf("problems = %+v, want one retry naming %q", report.Problems, link)
	}
	if got := strings.Join(e.statuses(), " "); got != "retire:applied retire:done" && got != "retire:done retire:applied" {
		t.Fatalf("ops = %s, want only the moved root's retirement pending", got)
	}
	assertMissing(t, otherOld)
}

// A file whose own name ends in the temp suffix, renamed by an ordinary
// rename, is not a temp the group made: a rollback puts it back and keeps
// it. Only a temp the group created for that rename goes with the rollback.
func TestARolledBackRenameKeepsASourceNamedLikeATemp(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("library/Movie/Movie"+fsjournal.TempFileSuffix, "catalogued")
	g := e.begin()
	g.Rename(src, e.path("library/Movie/Movie.mkv"))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, src, "catalogued")
	assertMissing(t, e.path("library/Movie/Movie.mkv"))
}

// A rollback removes the temp it was to publish only while that file is
// the one it recorded: another file at the name is left as it is.
func TestARolledBackPublicationKeepsAnotherFileAtItsTempName(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	dir := filepath.Dir(e.write("library/Movie/Movie.mkv", "movie"))
	dst := filepath.Join(dir, "Movie.en.srt")
	g := e.begin()
	f, tmp, err := g.CreateTemp(dir, "Movie.en.srt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("downloaded")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	g.Rename(tmp, dst)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// Another file takes the temp's name before anything is applied.
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("someone else's, longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, tmp, "someone else's, longer")
	assertMissing(t, dst)
}
