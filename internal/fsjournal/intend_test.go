package fsjournal_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

func TestIntendRefusesADirectoryModeOnAnythingButMakeDir(t *testing.T) {
	e := newRealEnv(t)
	old := e.write("library/M/old.mkv", "old")
	g := e.begin()
	g.Remove(old, fsjournal.DirMode(0o750))
	if err := g.Intend(context.Background()); err == nil || !strings.Contains(err.Error(), "directory mode") {
		t.Fatalf("intend = %v, want the directory mode refused", err)
	}
	_, _ = g.Close(context.Background())
	if got := e.statuses(); len(got) != 0 {
		t.Fatalf("recorded ops: %v", got)
	}
	assertContent(t, old, "old")
}

func TestIntendRefusesABeforeCopyCheckOnAnythingButPlace(t *testing.T) {
	e := newRealEnv(t)
	old := e.write("library/M/old.mkv", "old")
	g := e.begin()
	g.Rename(old, e.path("library/M/new.mkv"), fsjournal.BeforeCopy(func(context.Context, int64) error { return nil }))
	if err := g.Intend(context.Background()); err == nil || !strings.Contains(err.Error(), "before-copy check") {
		t.Fatalf("intend = %v, want the before-copy check refused", err)
	}
	_, _ = g.Close(context.Background())
	if got := e.statuses(); len(got) != 0 {
		t.Fatalf("recorded ops: %v", got)
	}
	assertContent(t, old, "old")
}

func TestCreateTempRefusesABaseThatIsAPath(t *testing.T) {
	e := newRealEnv(t)
	g := e.begin()
	defer func() { _, _ = g.Close(context.Background()) }()
	for _, base := range []string{"", ".", "..", "../downloads/sub", "sub/name"} {
		f, path, err := g.CreateTemp(e.path("library"), base)
		if err == nil {
			_ = f.Close()
			t.Fatalf("CreateTemp(%q) created %q", base, path)
		}
	}
	for _, dir := range []string{"library", "downloads"} {
		if got := names(t, e.path(dir)); len(got) != 0 {
			t.Fatalf("%s holds %v", dir, got)
		}
	}
}

func TestIntendCanBeRetriedOnceAMissingSourceArrives(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src, dst := e.path("downloads/R/movie.mkv"), e.path("library/New/Movie.mkv")
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err == nil {
		t.Fatal("intend accepted a missing source")
	}
	// The source arrives, and so does the destination's parent.
	e.write("downloads/R/movie.mkv", "release")
	if err := os.Mkdir(filepath.Dir(dst), 0o750); err != nil {
		t.Fatal(err)
	}
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, dst, "release")
}

func TestAMakeDirDeclaredAfterItsDependentRunsFirst(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	dir := e.path("library/M")
	dst := filepath.Join(dir, "Movie.mkv")
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	g.MakeDir(dir, fsjournal.DirMode(0o750))
	if err := g.Intend(ctx); err != nil {
		t.Fatalf("intend: %v", err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("apply: %v", err)
	}
	assertContent(t, dst, "release")
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("declared directory = %v, %v", info, err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertMissing(t, dir)
	assertContent(t, src, "release")
}

func TestIntendRefusesToLeaveAFileInsideADirectoryItMoves(t *testing.T) {
	e := newRealEnv(t)
	child := e.write("library/Old/extra.nfo", "extra")
	g := e.begin()
	g.MoveDir(e.path("library/Old"), e.path("library/New"))
	g.Leave(child)
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("intend left a file inside a directory the group moves")
	}
	_, _ = g.Close(context.Background())
	assertContent(t, child, "extra")
}

func TestIntendRefusesToRemoveAConfiguredRoot(t *testing.T) {
	e := newRealEnv(t)
	root := e.path("library/Stage")
	if err := os.Mkdir(root, 0o750); err != nil {
		t.Fatal(err)
	}
	link := e.path("stage-link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root, link))
	for _, spelling := range []string{link, root} {
		g, err := j.Begin(context.Background(), e.lock, 0)
		if err != nil {
			t.Fatal(err)
		}
		g.RemoveDir(spelling)
		if err := g.Intend(context.Background()); err == nil || !strings.Contains(err.Error(), "configured root") {
			t.Fatalf("intend removal of %q = %v, want it refused", spelling, err)
		}
		_, _ = g.Close(context.Background())
	}
	if got := e.statuses(); len(got) != 0 {
		t.Fatalf("recorded ops: %v", got)
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		t.Fatalf("root = %v, %v", info, err)
	}
}

func TestARecycleTargetAvoidsAPathTheGroupWrites(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	old := e.write("library/M/movie.mkv", "old")
	src := e.write("downloads/R/movie.mkv", "new")
	bin := e.path("recycle")
	planned := filepath.Join(bin, "library/M/movie.mkv")
	g := e.begin()
	g.Place(src, planned, fsjournal.PlaceCopy)
	g.Remove(old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g)
	report, err := g.Finish(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("finish: %v %+v", err, report.Problems)
	}
	assertContent(t, planned, "new")
	assertMissing(t, old)
	var recycled []string
	for _, n := range names(t, filepath.Dir(planned)) {
		if n != "movie.mkv" {
			recycled = append(recycled, n)
		}
	}
	if len(recycled) != 1 {
		t.Fatalf("bin holds %v, want the placed file and one stamped original", names(t, filepath.Dir(planned)))
	}
	assertContent(t, filepath.Join(filepath.Dir(planned), recycled[0]), "old")
}

func TestIntendRefusesRemovingTheEntryACaseOnlyRenamePublishes(t *testing.T) {
	e := newRealEnv(t)
	from := e.write("library/M/movie.mkv", "release")
	to := e.path("library/M/Movie.mkv")
	if _, err := os.Lstat(to); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}
	for _, removed := range []string{from, to} {
		g := e.begin()
		g.Rename(from, to)
		g.Remove(removed)
		if err := g.Intend(context.Background()); err == nil {
			t.Fatalf("intend accepted a case-only rename with a removal of %q", removed)
		}
		_, _ = g.Close(context.Background())
	}
	assertContent(t, from, "release")
	if got := e.statuses(); len(got) != 0 {
		t.Fatalf("recorded ops: %v", got)
	}
}

func TestIntendRefusesRemovingACaseOnlyRenamesEntryThroughAnotherSpellingOfItsDirectory(t *testing.T) {
	e := newRealEnv(t)
	from := e.write("library/M/movie.mkv", "release")
	to := e.path("library/M/Movie.mkv")
	if _, err := os.Lstat(to); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}
	removed := e.path("library/m/movie.mkv")
	g := e.begin()
	g.Rename(from, to)
	g.Remove(removed)
	if err := g.Intend(context.Background()); err == nil {
		t.Fatalf("intend accepted a case-only rename with a removal of %q", removed)
	}
	_, _ = g.Close(context.Background())
	assertContent(t, from, "release")
	if got := e.statuses(); len(got) != 0 {
		t.Fatalf("recorded ops: %v", got)
	}
}

func TestIntendRefusesLeavingAFileTheGroupTakesThroughTheOtherSpellingOfItsRoot(t *testing.T) {
	e := newRealEnv(t)
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(e.root, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(e.root)
	if err != nil {
		t.Fatal(err)
	}
	e.write("library/A/movie.mkv", "release")
	extra := e.write("library/A/extra.nfo", "extra")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(link))
	for name, take := range map[string]func(g *fsjournal.Group, path string){
		"remove": func(g *fsjournal.Group, path string) { g.Remove(path) },
		"retire": func(g *fsjournal.Group, path string) {
			g.Retire(path, filepath.Join(link, "library/A/movie.mkv"))
		},
		"rename": func(g *fsjournal.Group, path string) { g.Rename(path, filepath.Join(link, "library/A/other.nfo")) },
	} {
		for _, c := range []struct{ taken, left string }{
			{filepath.Join(link, "library/A/extra.nfo"), filepath.Join(real, "library/A/extra.nfo")},
			{filepath.Join(real, "library/A/extra.nfo"), filepath.Join(link, "library/A/extra.nfo")},
		} {
			g := beginWith(e, j)
			take(g, c.taken)
			g.Leave(c.left)
			if err := g.Intend(context.Background()); err == nil || !strings.Contains(err.Error(), "is left by the group") {
				t.Fatalf("%s: intend = %v for taking %q while leaving %q, want the refusal", name, err, c.taken, c.left)
			}
			_, _ = g.Close(context.Background())
		}
	}
	assertContent(t, extra, "extra")
	if got := e.statuses(); len(got) != 0 {
		t.Fatalf("recorded ops: %v", got)
	}
}

func TestIntendRefusesLeavingAFileAMoveTakesThroughTheOtherSpellingOfItsRoot(t *testing.T) {
	e := newRealEnv(t)
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(e.root, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(e.root)
	if err != nil {
		t.Fatal(err)
	}
	e.write("library/A/movie.mkv", "release")
	extra := e.write("library/A/extra.nfo", "extra")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(link))
	for _, c := range []struct{ moved, left string }{
		{filepath.Join(link, "library/A"), filepath.Join(real, "library/A/extra.nfo")},
		{filepath.Join(real, "library/A"), filepath.Join(link, "library/A/extra.nfo")},
	} {
		g := beginWith(e, j)
		g.MoveDir(c.moved, filepath.Join(link, "library/B"))
		g.Leave(c.left)
		if err := g.Intend(context.Background()); err == nil {
			t.Fatalf("intend accepted moving %q while leaving %q", c.moved, c.left)
		}
		_, _ = g.Close(context.Background())
	}
	assertContent(t, extra, "extra")
	if got := e.statuses(); len(got) != 0 {
		t.Fatalf("recorded ops: %v", got)
	}
}
