package fsjournal_test

import (
	"context"
	"errors"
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

// reusedInodeFS reports the inode of one file as another's, as a
// filesystem that reuses a freed inode number does.
type reusedInodeFS struct {
	fsjournal.FS
	from, to string
}

func (r reusedInodeFS) SysID(info fs.FileInfo) string {
	if id := r.FS.SysID(info); id != r.from {
		return id
	}
	return r.to
}

func TestARecycleCopiedToTheBinFinishesWhenItsPathReusedTheInodeNumber(t *testing.T) {
	e := newRealEnv(t)
	f := &failOnce{FS: fsjournal.OS{}}
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	f.armAlways("exdev-into", bin)
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	old := e.write("library/M/old.mkv", "old")
	before, err := os.Lstat(old)
	if err != nil {
		t.Fatal(err)
	}
	recycleWithHoldCleanupFailure(t, e, f, j, old, bin)
	e.write("library/M/old.mkv", "another file")
	after, err := os.Lstat(old)
	if err != nil {
		t.Fatal(err)
	}
	reused := reusedInodeFS{FS: fsjournal.OS{}, from: fsjournal.OS{}.SysID(after), to: fsjournal.OS{}.SysID(before)}
	e.lock.Unlock()
	report, err := fsjournal.New(e.st, reused, fsjournal.WithRoots(e.root)).Recover(context.Background())
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if got := strings.Join(e.statuses(), " "); got != "remove:done" {
		t.Fatalf("ops = %s", got)
	}
	assertContent(t, old, "another file")
	assertContent(t, filepath.Join(bin, "library/M/old.mkv"), "old")
}

func TestWithoutANoReplaceRenameAMadeDirectoryNeverReplacesOneMadeMeanwhile(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.NoRenameNoReplace = true
	g := e.begin()
	g.MakeDir("/library/M")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	e.fs.armAlways("squat", "/library/M")
	if err := g.Apply(ctx); !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("apply = %v, want ErrDestinationExists", err)
	}
	if !e.fs.squatted {
		t.Fatal("no other directory took the name")
	}
	squatter := e.ffs.Tree()["/library/M"]
	if !squatter.Dir {
		t.Fatal("the other directory is gone")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := e.ffs.Tree()["/library/M"]; got != squatter {
		t.Fatalf("the other directory was replaced or removed: %+v, want %+v", got, squatter)
	}
}

// A recycle copy cut short between creating its staging file and recording
// its inode leaves an empty file at the name it recorded. When the held
// file changed before recovery, recovery keeps the file, and removes that
// empty staging file: the op is closed, and the sweep of stale temp files
// does not reach a bin outside the roots recovery starts with.
func TestARefusedRecycleRemovesTheEmptyStagingFileItRecorded(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/M/old.mkv", []byte("old"))
	e.ffs.WriteFile("/recycle/.keep", nil)
	j := fsjournal.New(e.st, e.fs, fsjournal.WithRoots("/library", "/downloads", "/recycle"))
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove("/library/M/old.mkv", fsjournal.RecycleTo("/recycle"))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	// The bin is on another mount, so the old file is copied there.
	e.fs.armAlways("exdev-into", "/recycle")
	op := opOfKind(t, e.st, "remove")
	tmp := fsjournal.OpTempPath(op.RecycleTo, op.ID)
	// The copy records its staging name, then cannot open the held file.
	e.fs.arm("emfile", op.HoldPath)
	if _, err := g.Finish(ctx); err == nil {
		t.Fatal("finish copied a held file it could not open")
	}
	var rec string
	if err := e.st.ReaderDB().QueryRowContext(ctx, `SELECT recycle_identity FROM file_ops WHERE id = ?`, op.ID).Scan(&rec); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec, filepath.Base(tmp)) {
		t.Fatalf("recorded recycle copy %q, want its staging name %q", rec, tmp)
	}
	// A crash after the staging file was made, before its inode was
	// recorded, and the held file is rewritten before the restart.
	e.ffs.WriteFile(tmp, nil)
	e.ffs.WriteFile(op.HoldPath, []byte("rewritten"))
	e.lock.Unlock()
	report, err := e.j.Recover(ctx)
	if err != nil || !problemsAt(report, "/library/M/old.mkv") {
		t.Fatalf("recover: %v %+v, want the rewritten file kept", err, report.Problems)
	}
	if e.content("/library/M/old.mkv") != sha("rewritten") {
		t.Fatal("the rewritten file is not back at its path")
	}
	if _, ok := e.ffs.Tree()[tmp]; ok {
		t.Fatalf("the empty staging file %q was left in the bin", tmp)
	}
	if got := opOfKind(t, e.st, "remove").Status; got != "aborted" {
		t.Fatalf("remove op %s, want aborted", got)
	}
}

// A recycle refused before it ever staged a copy, because a folder of its
// bin turned into a symbolic link, recorded no staging file: closing the
// refusal does not look for one there, so recovery keeps the file and the
// group closes rather than staying pending on the link.
func TestARecycleRefusedBeforeStagingClosesWithoutLookingForAStage(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	if err := os.MkdirAll(filepath.Join(bin, "library"), 0o750); err != nil {
		t.Fatal(err)
	}
	old := e.write("library/M/old.mkv", "old")
	g := beginWith(e, e.j)
	g.Remove(old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g)
	// The mirrored folder of the bin becomes a link elsewhere.
	swapForSymlink(t, filepath.Join(bin, "library"), t.TempDir())
	report, err := g.Finish(ctx)
	if err != nil || !problemsAt(report, old) {
		t.Fatalf("finish: %v %+v, want the file kept and the group closed", err, report.Problems)
	}
	assertContent(t, old, "old")
	if got := opOfKind(t, e.st, "remove").Status; got != "aborted" {
		t.Fatalf("remove op %s, want aborted", got)
	}
}

// A refused recycle that removed its recorded staging file but could not
// flush the bin's folder stays open. The retry finds the file gone and
// flushes the folder before it closes the op, so a power loss cannot bring
// the staging file back once nothing records it.
func TestARefusedRecycleFlushesTheRemovalOfItsStageBeforeClosing(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/M/old.mkv", []byte("old"))
	e.ffs.WriteFile("/recycle/.keep", nil)
	j := fsjournal.New(e.st, e.fs, fsjournal.WithRoots("/library", "/downloads", "/recycle"))
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove("/library/M/old.mkv", fsjournal.RecycleTo("/recycle"))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	e.fs.armAlways("exdev-into", "/recycle")
	op := opOfKind(t, e.st, "remove")
	tmp := fsjournal.OpTempPath(op.RecycleTo, op.ID)
	e.fs.arm("emfile", op.HoldPath)
	if _, err := g.Finish(ctx); err == nil {
		t.Fatal("finish copied a held file it could not open")
	}
	e.ffs.WriteFile(tmp, nil)
	e.ffs.WriteFile(op.HoldPath, []byte("rewritten"))
	e.lock.Unlock()
	// The staging file goes, but the bin's folder cannot be flushed.
	e.fs.arm("syncdir", filepath.Dir(tmp))
	if _, err := e.j.Recover(ctx); err == nil {
		t.Fatal("recover closed the op with the stage's removal unflushed")
	}
	if got := opOfKind(t, e.st, "remove").Status; got == "aborted" {
		t.Fatalf("remove op %s, want it open for a retry", got)
	}
	if _, err := e.j.Recover(ctx); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := opOfKind(t, e.st, "remove").Status; got != "aborted" {
		t.Fatalf("remove op %s, want aborted", got)
	}
	e.ffs.Crash()
	if _, ok := e.ffs.Tree()[tmp]; ok {
		t.Fatalf("the staging file %q came back after a power loss", tmp)
	}
	if e.content("/library/M/old.mkv") != sha("rewritten") {
		t.Fatal("the rewritten file is not back at its path")
	}
}

// A recycle refused after it recorded a staging name, because a folder of
// its bin turned into a symbolic link, leaves that name alone rather than
// follow the link, says so, and closes: recovery does not stay pending on
// a link the user must remove first, and the kept file is back.
func TestARecycleRefusedAfterStagingClosesWithoutFollowingABinLink(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	bin := e.path("recycle")
	if err := os.MkdirAll(filepath.Join(bin, "library", "M"), 0o750); err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	old := e.write("library/M/old.mkv", "old")
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	// The bin is on another mount; the copy records its staging name, then
	// cannot open the held file.
	f.armAlways("exdev-into", bin)
	op := opOfKind(t, e.st, "remove")
	f.arm("emfile", op.HoldPath)
	if _, err := g.Finish(ctx); err == nil {
		t.Fatal("finish copied a held file it could not open")
	}
	var rec string
	if err := e.st.ReaderDB().QueryRowContext(ctx, `SELECT recycle_identity FROM file_ops WHERE id = ?`, op.ID).Scan(&rec); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec, ".telecine.tmp") {
		t.Fatalf("recorded recycle copy %q, want a staging name", rec)
	}
	elsewhere := t.TempDir()
	swapForSymlink(t, filepath.Join(bin, "library"), elsewhere)
	e.lock.Unlock()
	report, err := j.Recover(ctx)
	if err != nil || !problemsAt(report, old) {
		t.Fatalf("recover: %v %+v, want the file kept and the group closed", err, report.Problems)
	}
	assertContent(t, old, "old")
	if got := opOfKind(t, e.st, "remove").Status; got != "aborted" {
		t.Fatalf("remove op %s, want aborted", got)
	}
	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
		t.Fatalf("the link's target holds %v (%v), want it untouched", entries, err)
	}
	if r := report.Problems[len(report.Problems)-1].Reason; !strings.Contains(r, "staging file was left") {
		t.Fatalf("refusal %q does not say the staging file was left", r)
	}
}
