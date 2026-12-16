package fsjournal_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

func TestApplyRefusesACaseRenameWhoseEntryWasReplaced(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	from := e.write("library/M/movie.mkv", "release")
	to := e.path("library/M/Movie.mkv")
	if _, err := os.Lstat(to); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}
	g := e.begin()
	g.Rename(from, to)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// Another file now stands under the new spelling.
	if err := os.Remove(from); err != nil {
		t.Fatal(err)
	}
	e.write("library/M/Movie.mkv", "other")
	if err := g.Apply(ctx); err == nil {
		t.Fatal("apply accepted another file as the renamed entry")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertContent(t, to, "other")
}

func TestAMadeDirectoryIsRolledBackWithoutANoReplaceRename(t *testing.T) {
	for n := 1; ; n++ {
		e := newFaultEnv(t)
		e.ffs.NoRenameNoReplace = true
		e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
		e.ffs.FailAt(n)
		g, err := e.j.Begin(context.Background(), e.lock, 0)
		if err != nil {
			t.Fatal(err)
		}
		g.Place("/downloads/movie.mkv", "/library/New/movie.mkv", fsjournal.PlaceCopy)
		err = g.Intend(context.Background())
		if err == nil {
			err = g.Apply(context.Background())
		}
		crashed := e.ffs.Crashed()
		if !crashed {
			if err != nil {
				t.Fatalf("step %d: %v", n, err)
			}
			return
		}
		e.ffs.Crash()
		e.lock.Unlock()
		if _, err := e.j.Recover(context.Background()); err != nil {
			t.Fatalf("crash at step %d: recover: %v", n, err)
		}
		if _, ok := e.ffs.Tree()["/library/New"]; ok {
			t.Fatalf("crash at step %d: rollback left the made directory: %v", n, e.ffs.Tree())
		}
	}
}

func TestARetriedApplyGivesAMadeDirectoryItsMode(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.fs.arm("chmod", "/library/M")
	g := e.begin()
	g.MakeDir("/library/M", fsjournal.DirMode(0o770|fs.ModeSetgid))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err == nil {
		t.Fatal("apply ignored the failed chmod")
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("retried apply: %v", err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	info, err := e.ffs.Lstat("/library/M")
	if err != nil || info.Mode()&(fs.ModePerm|fs.ModeSetgid) != 0o770|fs.ModeSetgid {
		t.Fatalf("made directory after a crash = %v, %v; want mode 0770 with setgid", info, err)
	}
}

func TestRollbackRemovesAMadeDirectoryItsOwnerCannotList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	dir := e.path("library/M")
	g := e.begin()
	g.MakeDir(dir)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	assertMissing(t, dir)
}

func TestRemoveDirRemovesAnEmptyDirectoryTheServiceCannotList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	dir := e.path("library/Empty")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.RemoveDir(dir)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if report, err := g.Finish(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("finish: %v %+v", err, report.Problems)
	}
	assertMissing(t, dir)
}

// recycleWithHoldCleanupFailure recycles old into bin, failing the removal
// of its hold directory once, and returns the hold path.
func recycleWithHoldCleanupFailure(t *testing.T, e *realEnv, f *failOnce, j *fsjournal.Journal, old, bin string) string {
	t.Helper()
	g := beginWith(e, j)
	g.Remove(old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g)
	hold := opOfKind(t, e.st, "remove").HoldPath
	f.arm("remove", filepath.Dir(hold))
	if _, err := g.Finish(context.Background()); err == nil {
		t.Fatal("finish ignored the failed hold cleanup")
	}
	return hold
}

func TestARecycleThatReachedTheBinFinishesWhenItsPathWasReused(t *testing.T) {
	for _, crossDevice := range []bool{false, true} {
		t.Run(map[bool]string{false: "rename", true: "copy"}[crossDevice], func(t *testing.T) {
			e := newRealEnv(t)
			f := &failOnce{FS: fsjournal.OS{}}
			bin := e.path("recycle")
			if err := os.MkdirAll(bin, 0o750); err != nil {
				t.Fatal(err)
			}
			if crossDevice {
				f.armAlways("exdev-into", bin)
			}
			j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
			old := e.write("library/M/old.mkv", "old")
			recycleWithHoldCleanupFailure(t, e, f, j, old, bin)
			e.write("library/M/old.mkv", "another file")
			e.lock.Unlock()
			report, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root)).Recover(context.Background())
			if err != nil || len(report.Problems) != 0 {
				t.Fatalf("recover: %v %+v", err, report.Problems)
			}
			if got := strings.Join(e.statuses(), " "); got != "remove:done" {
				t.Fatalf("ops = %s", got)
			}
			assertContent(t, old, "another file")
			assertContent(t, filepath.Join(bin, "library/M/old.mkv"), "old")
		})
	}
}

func TestARecycleRetryKeepsAHeldFileRewrittenSinceItsCopy(t *testing.T) {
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
	g := beginWith(e, j)
	g.Remove(old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g)
	hold := opOfKind(t, e.st, "remove").HoldPath
	f.arm("remove", hold)
	if _, err := g.Finish(ctx); err == nil {
		t.Fatal("finish ignored the failed unlink of the held file")
	}
	// A writer with the file open rewrites it, restoring size and mtime.
	info, err := os.Lstat(hold)
	if err != nil {
		t.Fatal(err)
	}
	h, err := os.OpenFile(hold, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt([]byte("new"), 0); err != nil {
		t.Fatal(err)
	}
	_ = h.Close()
	if err := os.Chtimes(hold, time.Now(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	e.lock.Unlock()
	report, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root)).Recover(ctx)
	if err != nil || !problemsAt(report, old) {
		t.Fatalf("recover: %v %+v, want the rewritten file kept", err, report.Problems)
	}
	assertContent(t, old, "new")
	assertContent(t, filepath.Join(bin, "library/M/old.mkv"), "old")
}

func TestCloseLeavesAForeignFileAtTheCopysTempName(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	dst := e.path("library/M/movie.mkv")
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	foreign := fsjournal.OpTempPath(dst, opOfKind(t, e.st, "place").ID)
	if err := os.WriteFile(foreign, []byte("not the journal's"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err == nil {
		t.Fatal("apply wrote over an occupied temp name")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertContent(t, foreign, "not the journal's")
	assertMissing(t, dst)
}

func TestACrossDeviceRecycleOfAnUnreadableFileIsRefusedAndRestored(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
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
	g := beginWith(e, j)
	g.Remove(old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g)
	if err := os.Chmod(old, 0o200); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(old, 0o644) })
	report, err := g.Finish(ctx)
	if err != nil || !problemsAt(report, old) {
		t.Fatalf("finish: %v %+v, want the recycle refused", err, report.Problems)
	}
	if got := strings.Join(e.statuses(), " "); got != "remove:aborted" {
		t.Fatalf("ops = %s", got)
	}
	if _, err := os.Lstat(old); err != nil {
		t.Fatalf("the refused file was not restored: %v", err)
	}
}
