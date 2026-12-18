package fsjournal_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
)

func TestAPathUsesTheRootWhoseSpellingMatchesMostOfIt(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	// The broad root is configured by a long alias of x; the nested root
	// is configured as x/s, a symlink to y.
	if err := os.MkdirAll(e.path("x"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.path("y"), 0o750); err != nil {
		t.Fatal(err)
	}
	alias := e.path("a-very-long-alias-of-the-broad-root")
	if err := os.Symlink(e.path("x"), alias); err != nil {
		t.Fatal(err)
	}
	nested := e.path("x/s")
	if err := os.Symlink(e.path("y"), nested); err != nil {
		t.Fatal(err)
	}
	src := e.write("x/movie.mkv", "release")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(alias, nested))
	g := beginWith(e, j)
	g.Place(src, filepath.Join(nested, "movie.mkv"), fsjournal.PlaceCopy)
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, e.path("y/movie.mkv"), "release")
}

func TestAFakeFilesystemRootIsNotResolvedThroughTheHost(t *testing.T) {
	if real, err := filepath.EvalSymlinks("/tmp"); err != nil || real == "/tmp" {
		t.Skip("the host has no symlink at /tmp")
	}
	ctx := context.Background()
	st := openStore(t)
	ffs := faultfs.New()
	ffs.WriteFile("/tmp/lib/movie.mkv", []byte("release"))
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(movieID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	g, err := fsjournal.New(st, ffs, fsjournal.WithRoots("/tmp/lib")).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place("/tmp/lib/movie.mkv", "/tmp/lib/M/movie.mkv", fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatalf("intend: %v", err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryNeedsOnlyTheRootsItsOpenOpsUse(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	a, b := e.path("dlA"), e.path("dlB")
	x := e.write("dlA/x.mkv", "x")
	y := e.write("dlB/y.mkv", "y")
	f := &failOnce{FS: fsjournal.OS{}}
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.path("library"), a, b))
	g := beginWith(e, j)
	g.Remove(x)
	g.Remove(y)
	e.applyAndCommit(g)
	var hold string
	for _, op := range fileOps(t, e.st) {
		if op.Src == y {
			hold = op.HoldPath
		}
	}
	f.arm("remove", hold)
	if _, err := g.Finish(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("finish = %v, want ErrPending", err)
	}
	assertMissing(t, x)
	// The root only the finished removal used now resolves elsewhere.
	if err := os.Rename(a, a+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(e.path("elsewhere"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.path("elsewhere"), a); err != nil {
		t.Fatal(err)
	}
	e.lock.Unlock()
	report, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"), a, b)).Recover(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if got := strings.Join(e.statuses(), " "); got != "remove:done remove:done" {
		t.Fatalf("ops = %s", got)
	}
	assertMissing(t, y)
}

func TestUnremovableChecksTheDirectoryAParentSymlinkLeadsTo(t *testing.T) {
	real, err := filepath.EvalSymlinks("/tmp")
	if err != nil || real == "/tmp" {
		t.Skip("the host has no symlink at /tmp")
	}
	f, err := os.CreateTemp("/tmp", "i24-unremovable-*.srt")
	if err != nil {
		t.Skipf("cannot write in /tmp: %v", err)
	}
	_ = f.Close()
	t.Cleanup(func() { _ = os.Remove(f.Name()) })
	reason, err := fsjournal.Unremovable(f.Name(), fsjournal.SameMount)
	if err != nil || reason != "" {
		t.Fatalf("Unremovable(%q) = %q, %v; want it removable", f.Name(), reason, err)
	}
}

func TestAPlacementPassesADirectoryItMaySearchButNotList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	if err := os.MkdirAll(e.path("library/locked/M"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.path("library/locked"), 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.path("library/locked"), 0o750) })
	dst := e.path("library/locked/M/movie.mkv")
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, dst, "release")
}

func TestARetriedRecycleRefusesItsCopyEditedInPlace(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	f.armAlways("exdev-into", bin)
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	old := e.write("library/M/old.mkv", "old")
	recycleWithHoldCleanupFailure(t, e, f, j, old, bin)
	copied := opOfKind(t, e.st, "remove").RecycleTo
	info, err := os.Lstat(copied)
	if err != nil {
		t.Fatal(err)
	}
	w, err := os.OpenFile(copied, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteAt([]byte("OLD"), 0); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := os.Chtimes(copied, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(copied)
	if err != nil || !os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		t.Fatalf("the edit changed more than the bytes: %v %v", info, after)
	}
	e.lock.Unlock()
	report, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root)).Recover(ctx)
	if err != nil || len(report.Problems) == 0 || opOfKind(t, e.st, "remove").Status != "aborted" {
		t.Fatalf("recover: %v %+v; want the edited copy refused", err, report.Problems)
	}
}

func TestRecoveryIgnoresARetargetedBroadRootThatOnlyFinishedOpsUsed(t *testing.T) {
	ctx := context.Background()
	e := newRealEnv(t)
	real, err := filepath.EvalSymlinks(e.root)
	if err != nil {
		t.Fatal(err)
	}
	broad := filepath.Join(t.TempDir(), "broad")
	if err := os.Symlink(real, broad); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(real, "inner")
	if err := os.MkdirAll(inner, 0o750); err != nil {
		t.Fatal(err)
	}
	gone := e.write("library/M/gone.mkv", "gone")
	pending := e.write("inner/M/pending.mkv", "pending")
	f := &failOnce{FS: fsjournal.OS{}}
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(broad, inner))
	g := beginWith(e, j)
	g.Remove(filepath.Join(broad, "library/M/gone.mkv"))
	g.Remove(pending)
	e.applyAndCommit(g)
	var hold string
	for _, op := range fileOps(t, e.st) {
		if op.Src == pending {
			hold = op.HoldPath
		}
	}
	f.arm("remove", filepath.Dir(hold))
	if _, err := g.Finish(ctx); err == nil {
		t.Fatal("finish ignored the failed hold cleanup")
	}
	if got := strings.Join(e.statuses(), " "); got != "remove:done remove:applied" {
		t.Fatalf("ops = %s, want the broad root's op finished and the inner one open", got)
	}
	assertMissing(t, gone)
	// The broad root now points elsewhere; the open op is under the inner
	// root, which still resolves as it did.
	if err := os.Remove(broad); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), broad); err != nil {
		t.Fatal(err)
	}
	e.lock.Unlock()
	report, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(broad, inner)).Recover(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if got := strings.Join(e.statuses(), " "); got != "remove:done remove:done" {
		t.Fatalf("ops = %s", got)
	}
	assertMissing(t, pending)
}

func TestAFakeFilesystemsRootTakesItsParentStepsInItsOwnNamespace(t *testing.T) {
	ctx := context.Background()
	host, err := os.MkdirTemp("", "host-only-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(host) })
	for _, c := range []struct {
		root string
		ok   bool
	}{
		// A directory only the fake filesystem has.
		{"/fake/only/../../library", true},
		// A directory only the host has.
		{host + "/../../library", false},
	} {
		st := openStore(t)
		ffs := faultfs.New()
		ffs.WriteFile("/fake/only/.keep", nil)
		ffs.WriteFile("/library/.keep", nil)
		report, err := fsjournal.New(st, ffs, fsjournal.WithRoots(c.root)).Recover(ctx)
		if err == nil {
			err = report.TempCleanupErr
		}
		if c.ok && err != nil {
			t.Fatalf("root %q: recover = %v, want the root used", c.root, err)
		}
		if !c.ok && (err == nil || !strings.Contains(err.Error(), c.root)) {
			t.Fatalf("root %q: recover = %v, want the root refused", c.root, err)
		}
	}
}
