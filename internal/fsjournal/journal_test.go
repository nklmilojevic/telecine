package fsjournal_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type realEnv struct {
	t    *testing.T
	st   *store.Store
	j    *fsjournal.Journal
	lock *fsjournal.MediaLock
	root string
}

func newRealEnv(t *testing.T) *realEnv {
	t.Helper()
	st := openStore(t)
	lock, err := fsjournal.LockMedia(context.Background(), st, fsjournal.Movie(movieID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Unlock)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"library", "downloads"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return &realEnv{t: t, st: st, j: fsjournal.New(st, fsjournal.OS{}, fsjournal.WithRoots(root)), lock: lock, root: root}
}

func (e *realEnv) path(rel string) string { return filepath.Join(e.root, rel) }

func (e *realEnv) write(rel, content string) string {
	e.t.Helper()
	p := e.path(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *realEnv) begin() *fsjournal.Group {
	e.t.Helper()
	g, err := e.j.Begin(context.Background(), e.lock, 0)
	if err != nil {
		e.t.Fatalf("begin: %v", err)
	}
	return g
}

// applyAndCommit runs the first three steps, recording entries in the catalog.
func (e *realEnv) applyAndCommit(g *fsjournal.Group, entries ...catalogEntry) {
	e.t.Helper()
	ctx := context.Background()
	if err := g.Intend(ctx); err != nil {
		e.t.Fatalf("intend: %v", err)
	}
	if err := g.Apply(ctx); err != nil {
		e.t.Fatalf("apply: %v", err)
	}
	if err := g.Commit(ctx, func(q *sqlc.Queries) error { return setCatalog(ctx, q, entries) }); err != nil {
		e.t.Fatalf("commit: %v", err)
	}
}

func (e *realEnv) statuses() []string {
	var out []string
	for _, op := range fileOps(e.t, e.st) {
		out = append(out, op.Kind+":"+op.Status)
	}
	return out
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("%q = %q, want %q", path, got, want)
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%q exists (err %v)", path, err)
	}
}

func assertNoJournalLeftovers(t *testing.T, root string) {
	t.Helper()
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(d.Name(), fsjournal.TempFileSuffix) || fsjournal.IsHoldDir(d.Name()) {
			t.Fatalf("journal leftover %q", p)
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect journal leftovers under %q: %v", root, err)
	}
}

func TestMoveImportHardlinksThenRemovesSource(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/rel/movie.mkv", "release")
	dst := e.path("library/Movie (2020)/Movie (2020).mkv")

	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceLink)
	g.RemoveSource(src, dst)
	e.applyAndCommit(g, catalogEntry{dst, "release"})
	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	dstInfo, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(srcInfo, dstInfo) {
		t.Fatal("PlaceLink did not hard-link the file")
	}
	if placed := g.Placed(); len(placed) != 1 || placed[0].Dst != dst || placed[0].Identity.Size != int64(len("release")) {
		t.Fatalf("placed = %+v", placed)
	}
	report, err := g.Finish(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("finish: %v %+v", err, report)
	}

	assertContent(t, dst, "release")
	assertMissing(t, src)
	assertNoJournalLeftovers(t, e.root)
	if got := strings.Join(e.statuses(), " "); got != "make_dir:done place:done remove_source:done" {
		t.Fatalf("ops = %s", got)
	}
	if cat := catalog(t, e.st); cat[dst] != sha("release") {
		t.Fatalf("catalog = %v", cat)
	}
}

func TestCopyImportKeepsSourceAndWritesSeparateFile(t *testing.T) {
	e := newRealEnv(t)
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/Movie/Movie.mkv")

	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	e.applyAndCommit(g, catalogEntry{dst, "release"})
	if _, err := g.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}

	assertContent(t, src, "release")
	assertContent(t, dst, "release")
	a, _ := os.Stat(src)
	b, _ := os.Stat(dst)
	if os.SameFile(a, b) {
		t.Fatal("copy produced a hard link")
	}
	assertNoJournalLeftovers(t, e.root)
}

func TestIntendRefusesOccupiedDestination(t *testing.T) {
	e := newRealEnv(t)
	src := e.write("downloads/movie.mkv", "release")
	dst := e.write("library/Movie/Movie.mkv", "someone else's file")

	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceLink)
	if err := g.Intend(context.Background()); !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("intend = %v, want ErrDestinationExists", err)
	}
	if ops := fileOps(t, e.st); len(ops) != 0 {
		t.Fatalf("recorded ops for a refused group: %v", ops)
	}
	assertContent(t, dst, "someone else's file")
}

func TestApplyLeavesForeignFileThatAppearsAfterIntend(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/Movie/Movie.mkv")

	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	e.write("library/Movie/Movie.mkv", "appeared meanwhile")
	if err := g.Apply(ctx); !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("apply = %v, want ErrDestinationExists", err)
	}
	report, err := g.Close(ctx)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	// The directory appeared with the foreign file; the group never made
	// it, so it is not the group's to keep or remove.
	if !problemsAt(report, dst) {
		t.Fatalf("problems = %v, want the foreign file reported", report.Problems)
	}
	assertContent(t, dst, "appeared meanwhile")
	assertContent(t, src, "release")
	assertNoJournalLeftovers(t, e.root)
	if got := strings.Join(e.statuses(), " "); got != "make_dir:aborted place:aborted" {
		t.Fatalf("ops = %s", got)
	}
}

func TestRollbackLeavesAnEmptyDirectoryThatAppearedAfterIntend(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	g := e.begin()
	g.Place(src, e.path("library/Movie/Movie.mkv"), fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// Another group makes the directory first, empty.
	if err := os.Mkdir(e.path("library/Movie"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("apply = %v, want ErrDestinationExists", err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if info, err := os.Lstat(e.path("library/Movie")); err != nil || !info.IsDir() {
		t.Fatalf("rollback removed a directory the group never made: %v", err)
	}
	assertNoJournalLeftovers(t, e.root)
}

func TestFailedCommitRollsBackPlacedFiles(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	old := e.write("library/Movie/Movie.mkv", "old release")
	if err := e.st.WithTx(ctx, func(q *sqlc.Queries) error {
		return setCatalog(ctx, q, []catalogEntry{{old, "old release"}})
	}); err != nil {
		t.Fatal(err)
	}

	g := e.begin()
	g.Place(src, old, fsjournal.PlaceLink)
	g.Retire(old, old)
	g.RemoveSource(src, old)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, old, "release")
	boom := errors.New("catalog write failed")
	err := g.Commit(ctx, func(q *sqlc.Queries) error {
		if err := setCatalog(ctx, q, []catalogEntry{{old, "release"}}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("commit = %v", err)
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report)
	}

	assertContent(t, old, "old release")
	assertContent(t, src, "release")
	assertNoJournalLeftovers(t, e.root)
	if cat := catalog(t, e.st); cat[old] != sha("old release") || len(cat) != 1 {
		t.Fatalf("catalog = %v", cat)
	}
	if got := strings.Join(e.statuses(), " "); got != "place:aborted retire:aborted remove_source:aborted" {
		t.Fatalf("ops = %s", got)
	}
}

func TestRemoveSourceKeepsSourceThatChangedAfterCommit(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/Movie/Movie.mkv")

	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	g.RemoveSource(src, dst)
	e.applyAndCommit(g, catalogEntry{dst, "release"})
	e.write("downloads/movie.mkv", "RELEASE")
	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Problems) != 1 || report.Problems[0].Kind != fsjournal.KindRemoveSource {
		t.Fatalf("problems = %+v", report.Problems)
	}
	assertContent(t, src, "RELEASE")
	assertContent(t, dst, "release")
	assertNoJournalLeftovers(t, e.root)
	if got := strings.Join(e.statuses(), " "); got != "make_dir:done place:done remove_source:aborted" {
		t.Fatalf("ops = %s", got)
	}
}

func TestRetireKeepsOldFileWhenKeeperNoLongerMatches(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	old := e.write("library/Movie/Old.mkv", "old release")
	dst := e.path("library/Movie/New.mkv")

	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	g.Retire(old, dst)
	e.applyAndCommit(g, catalogEntry{dst, "release"})
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Problems) != 1 || report.Problems[0].Kind != fsjournal.KindRetire {
		t.Fatalf("problems = %+v", report.Problems)
	}
	assertContent(t, old, "old release")
	assertNoJournalLeftovers(t, e.root)
}

func TestBeginFinishesCommittedGroupOfSameMedia(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/Movie/Movie.mkv")

	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceLink)
	g.RemoveSource(src, dst)
	e.applyAndCommit(g, catalogEntry{dst, "release"})
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, src, "release")

	next, err := e.j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _, _ = next.Close(ctx) }()
	assertMissing(t, src)
	assertContent(t, dst, "release")
	if got := strings.Join(e.statuses(), " "); got != "make_dir:done place:done remove_source:done" {
		t.Fatalf("ops = %s", got)
	}
}

func TestBeginRefusesReleasedLock(t *testing.T) {
	e := newRealEnv(t)
	e.lock.Unlock()
	if _, err := e.j.Begin(context.Background(), e.lock, 0); !errors.Is(err, fsjournal.ErrLockReleased) {
		t.Fatalf("begin = %v, want ErrLockReleased", err)
	}
}

func TestRecoverWithEmptyJournalOnlyRemovesTempFiles(t *testing.T) {
	e := newRealEnv(t)
	tmp := e.write("library/Movie/Movie.mkv"+fsjournal.TempFileSuffix, "partial")
	nested := e.write("library/a/b/c.nfo"+fsjournal.TempFileSuffix, "partial")
	media := e.write("library/Movie/Movie.mkv", "release")
	backup := e.write("library/Movie/Movie.mkv.telecine.bak", "backup")
	held := e.write("downloads/"+fsjournal.HoldDirPrefix+"0123456789abcdef/movie.mkv", "held by importer")
	outside := e.write("elsewhere/x"+fsjournal.TempFileSuffix, "not a root")

	report, err := fsjournal.Recover(context.Background(), e.st, []string{e.path("library"), e.path("downloads"), e.path("missing"), ""})
	if err != nil {
		t.Fatal(err)
	}
	if report.RolledBack+report.RolledForward != 0 || len(report.Problems) != 0 || report.TempCleanupErr != nil {
		t.Fatalf("report = %+v", report)
	}
	if len(report.RemovedTemp) != 2 {
		t.Fatalf("removed = %v", report.RemovedTemp)
	}
	assertMissing(t, tmp)
	assertMissing(t, nested)
	for _, p := range []string{media, backup, held, outside} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("%q was removed: %v", p, err)
		}
	}
}

func TestRecoverRemovesTheTempFilesThePreJournalSubtitleWriterLeft(t *testing.T) {
	e := newRealEnv(t)
	left := e.write("library/Movie/.telecine-sub-123456789.tmp", "partial subtitle")
	nested := e.write("library/Show/Season 1/.telecine-sub-42.tmp", "partial subtitle")
	keep := []string{
		e.write("library/Movie/Movie.en.srt", "subtitle"),
		e.write("library/Movie/.telecine-sub-abc.tmp", "not the writer's name"),
		e.write("library/Movie/telecine-sub-1.tmp", "not the writer's name"),
		e.write("library/Movie/.telecine-sub-1.tmp.srt", "not the writer's name"),
	}
	dir := e.path("library/Movie/.telecine-sub-7.tmp")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	keep = append(keep, dir)

	report, err := fsjournal.Recover(context.Background(), e.st, []string{e.path("library")})
	if err != nil || report.TempCleanupErr != nil {
		t.Fatalf("recover = %+v, %v", report, err)
	}
	assertMissing(t, left)
	assertMissing(t, nested)
	for _, p := range keep {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("%q was removed: %v", p, err)
		}
	}
}

func TestAGroupRecordsTheFilesItLeavesAsTheyWereAtIntend(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	extra := e.write("downloads/R/extra.mkv", "extra")
	g := e.begin()
	g.Place(src, e.path("library/M/movie.mkv"), fsjournal.PlaceLink)
	g.RemoveSource(src, e.path("library/M/movie.mkv"))
	g.Leave(extra)
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, extra, "extra")
	placed, err := fsjournal.ImportedSources(ctx, e.st.ReadQueries(), fsjournal.Movie(movieID))
	if err != nil || len(placed) != 1 || len(placed[0].Left) != 1 {
		t.Fatalf("imported sources = %+v, %v; want the placement with its left file", placed, err)
	}
	info, err := os.Lstat(extra)
	if err != nil {
		t.Fatal(err)
	}
	left := placed[0].Left[0]
	if ok, err := left.ID.HoldsContent(ctx, extra, info); left.Path != extra || !left.ID.Describes(info) || err != nil || !ok {
		t.Fatalf("left file = %+v (holds content %v, %v), want %q as it is", left, ok, err, extra)
	}
}

func TestAGroupCannotLeaveAFileItChanges(t *testing.T) {
	e := newRealEnv(t)
	old := e.write("library/M/old.mkv", "old")
	keeper := e.write("library/M/new.mkv", "new")
	g := e.begin()
	g.Retire(old, keeper)
	g.Leave(old)
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("intend accepted a group that leaves a file it retires")
	}
	assertContent(t, old, "old")
}

func TestImportedSourcesFollowEachPlacementThroughItsUpgrades(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	run := func(build func(g *fsjournal.Group)) {
		t.Helper()
		g := e.begin()
		build(g)
		e.applyAndCommit(g)
		if _, err := g.Finish(ctx); err != nil {
			t.Fatal(err)
		}
	}
	a, b := e.write("downloads/A/a.mkv", "a"), e.write("downloads/A/b.mkv", "b")
	extra := e.write("downloads/A/extra.nfo", "extra")
	libA, libB := e.path("library/M/a.mkv"), e.path("library/M/b.mkv")
	run(func(g *fsjournal.Group) {
		g.Place(a, libA, fsjournal.PlaceLink)
		g.Place(b, libB, fsjournal.PlaceLink)
		g.Leave(extra)
	})
	up1 := e.write("downloads/U1/u.mkv", "upgrade one")
	libU1 := e.path("library/M/u1.mkv")
	run(func(g *fsjournal.Group) {
		g.Place(up1, libU1, fsjournal.PlaceCopy)
		g.Retire(libA, libU1)
	})
	up2 := e.write("downloads/U2/u.mkv", "upgrade two")
	libU2 := e.path("library/M/u2.mkv")
	run(func(g *fsjournal.Group) {
		g.Place(up2, libU2, fsjournal.PlaceCopy)
		g.Retire(libU1, libU2)
	})
	placed, err := fsjournal.ImportedSources(ctx, e.st.ReadQueries(), fsjournal.Movie(movieID))
	if err != nil || len(placed) != 4 {
		t.Fatalf("imported sources = %+v, %v; want four placements", placed, err)
	}
	describes := func(id fsjournal.Identity, path string) bool {
		info, err := os.Lstat(path)
		return err == nil && id.Describes(info)
	}
	first, second := placed[0], placed[1]
	if first.Src != a || len(first.Successors) != 2 || !describes(first.Successors[1], libU2) {
		t.Fatalf("first placement = %+v, want two successors ending at %q", first, libU2)
	}
	if second.Src != b || len(second.Successors) != 0 {
		t.Fatalf("second placement = %+v, want no successors", second)
	}
	for _, p := range placed[:2] {
		if len(p.Left) != 1 || p.Left[0].Path != extra {
			t.Fatalf("placement of %q left %+v, want %q", p.Src, p.Left, extra)
		}
	}
	if placed[2].Src != up1 || len(placed[2].Successors) != 1 || !describes(placed[2].Successors[0], libU2) || len(placed[2].Left) != 0 {
		t.Fatalf("upgrade placement = %+v, want one successor at %q and nothing left", placed[2], libU2)
	}
}

func TestALeftFileIsPinnedAsItWasAtIntend(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	extra := e.write("downloads/R/extra.nfo", "original")
	original, err := os.Lstat(extra)
	if err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.Place(src, e.path("library/M/movie.mkv"), fsjournal.PlaceLink)
	g.Leave(extra)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// The left file is replaced after Intend.
	if err := os.Rename(extra, extra+".orig"); err != nil {
		t.Fatal(err)
	}
	e.write("downloads/R/extra.nfo", "replacement")
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, extra, "replacement")
	placed, err := fsjournal.ImportedSources(ctx, e.st.ReadQueries(), fsjournal.Movie(movieID))
	if err != nil || len(placed) != 1 || len(placed[0].Left) != 1 {
		t.Fatalf("imported sources = %+v, %v", placed, err)
	}
	left := placed[0].Left[0].ID
	now, err := os.Lstat(extra)
	if err != nil {
		t.Fatal(err)
	}
	if !left.Describes(original) || left.Describes(now) {
		t.Fatalf("left identity %+v describes the original %v and the replacement %v; want only the original", left, left.Describes(original), left.Describes(now))
	}
	if ok, err := left.HoldsContent(ctx, extra, now); err != nil || ok {
		t.Fatalf("left identity holds the replacement's content: %v, %v", ok, err)
	}
}

// A group that rolls back records nothing it left: only a committed
// group's leftovers are read, and each failed retry would add rows.
func TestAGroupThatRollsBackRecordsNoLeftFiles(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	extra := e.write("downloads/R/extra.mkv", "extra")
	g := e.begin()
	g.Place(src, e.path("library/M/movie.mkv"), fsjournal.PlaceLink)
	g.RemoveSource(src, e.path("library/M/movie.mkv"))
	g.Leave(extra)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM file_op_leftovers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("a rolled-back group recorded %d left files", n)
	}
	assertContent(t, src, "release")
	assertContent(t, extra, "extra")
}

// The left files are recorded in the commit's own transaction: a commit
// whose catalog write fails records none, and the group rolls back.
func TestACommitWhoseCatalogWriteFailsRecordsNoLeftFiles(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	extra := e.write("downloads/R/extra.mkv", "extra")
	g := e.begin()
	g.Place(src, e.path("library/M/movie.mkv"), fsjournal.PlaceLink)
	g.RemoveSource(src, e.path("library/M/movie.mkv"))
	g.Leave(extra)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("catalog write failed")
	if err := g.Commit(ctx, func(*sqlc.Queries) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("commit: %v, want the catalog write's failure", err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM file_op_leftovers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("a commit that failed recorded %d left files", n)
	}
	assertContent(t, src, "release")
	assertContent(t, extra, "extra")
}
