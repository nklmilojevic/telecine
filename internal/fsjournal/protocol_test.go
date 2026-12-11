package fsjournal_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// failOnce wraps an FS and fails the next call of an operation on a path,
// or every call when armed with armAlways.
type failOnce struct {
	fsjournal.FS
	mu     sync.Mutex
	fail   map[string]bool
	always map[string]bool
}

func (f *failOnce) armAlways(op, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.always == nil {
		f.always = make(map[string]bool)
	}
	f.always[op+" "+path] = true
}

func (f *failOnce) arm(op, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail == nil {
		f.fail = make(map[string]bool)
	}
	f.fail[op+" "+path] = true
}

func (f *failOnce) hit(op, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.always[op+" "+path] {
		return errors.New("injected persistent " + op + " failure on " + path)
	}
	if f.fail[op+" "+path] {
		delete(f.fail, op+" "+path)
		return errors.New("injected " + op + " failure on " + path)
	}
	return nil
}

func (f *failOnce) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return &failOnceDir{Dir: d, f: f}, nil
}

// failOnceDir lets failOnce fail calls made through a directory handle.
type failOnceDir struct {
	fsjournal.Dir
	f *failOnce
}

func unwrap(d fsjournal.Dir) fsjournal.Dir {
	if w, ok := d.(*failOnceDir); ok {
		return w.Dir
	}
	return d
}

func (d *failOnceDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &failOnceDir{Dir: next, f: d.f}, nil
}

func (d *failOnceDir) Remove(name string) error {
	if err := d.f.hit("remove", filepath.Join(d.Name(), name)); err != nil {
		return err
	}
	return d.Dir.Remove(name)
}

func (d *failOnceDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	if err := d.f.hit("rename", filepath.Join(d.Name(), oldName)); err != nil {
		return err
	}
	if d.f.hit("lose", filepath.Join(d.Name(), oldName)) != nil {
		// A rename that reports success but leaves the file nowhere.
		return d.Dir.Remove(oldName)
	}
	return d.Dir.RenameNoReplace(oldName, unwrap(newDir), newName)
}

func (d *failOnceDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, unwrap(newDir), newName)
}

func (d *failOnceDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Link(oldName, unwrap(newDir), newName)
}

func (d *failOnceDir) Sync() error {
	if err := d.f.hit("syncdir", d.Name()); err != nil {
		return err
	}
	return d.Dir.Sync()
}

type faultEnv struct {
	t    *testing.T
	st   *store.Store
	ffs  *faultfs.FS
	fs   *failOnce
	j    *fsjournal.Journal
	lock *fsjournal.MediaLock
}

func newFaultEnv(t *testing.T) *faultEnv {
	t.Helper()
	st := openStore(t)
	ffs := faultfs.New()
	ffs.WriteFile("/library/.keep", nil)
	ffs.WriteFile("/downloads/.keep", nil)
	f := &failOnce{FS: ffs}
	lock, err := fsjournal.LockMedia(context.Background(), st, fsjournal.Movie(movieID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Unlock)
	return &faultEnv{t: t, st: st, ffs: ffs, fs: f, j: fsjournal.New(st, f, fsjournal.WithRoots("/library", "/downloads")), lock: lock}
}

func (e *faultEnv) begin() *fsjournal.Group {
	e.t.Helper()
	g, err := e.j.Begin(context.Background(), e.lock, 0)
	if err != nil {
		e.t.Fatalf("begin: %v", err)
	}
	return g
}

func (e *faultEnv) content(path string) string {
	return e.ffs.Tree()[path].Content
}

func TestSecondBeginOnTheSameLockLeavesTheActiveGroupAlone(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g := e.begin()
	g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.j.Begin(ctx, e.lock, 0); err == nil {
		t.Fatal("a second group began while the first was active")
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatalf("first group could not commit: %v", err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	next, err := e.j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatalf("begin after the first group finished: %v", err)
	}
	_, _ = next.Close(ctx)
}

func TestIntendRejectsSamePathRetireWithoutReplacement(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/library/M/M.mkv", []byte("release"))
	g := e.begin()
	g.Retire("/library/M/M.mkv", "/library/M/M.mkv")
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("same-path retire without a replacement was accepted")
	}
	if ops := fileOps(t, e.st); len(ops) != 0 {
		t.Fatalf("recorded %d ops", len(ops))
	}
}

func TestApplyRefusesAKeeperReplacedAfterIntend(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/M/Old.mkv", []byte("old"))
	e.ffs.WriteFile("/library/M/New.mkv", []byte("new"))
	g := e.begin()
	g.Retire("/library/M/Old.mkv", "/library/M/New.mkv")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.WriteFile("/library/M/New.mkv", []byte("NEW"))
	if err := g.Apply(ctx); err == nil {
		t.Fatal("applied against a keeper replaced after Intend")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if e.content("/library/M/Old.mkv") != sha("old") {
		t.Fatal("old file lost")
	}
}

func TestRetireFinishesWhenARenameProducesTheKeeper(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/M/Old.mkv", []byte("old"))
	e.ffs.WriteFile("/library/M/incoming.mkv", []byte("new"))
	g := e.begin()
	g.Rename("/library/M/incoming.mkv", "/library/M/M.mkv")
	g.Retire("/library/M/Old.mkv", "/library/M/M.mkv")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	report, err := g.Finish(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("finish: %v %+v", err, report.Problems)
	}
	if _, ok := e.ffs.Tree()["/library/M/Old.mkv"]; ok || e.content("/library/M/M.mkv") != sha("new") {
		t.Fatalf("tree = %v", e.ffs.Tree())
	}
}

func TestIntendRejectsADirectoryMoveAsAKeeper(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/library/A/M.mkv", []byte("m"))
	e.ffs.WriteFile("/library/Old.mkv", []byte("old"))
	g := e.begin()
	g.MoveDir("/library/A", "/library/B")
	g.Retire("/library/Old.mkv", "/library/B")
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("a moved directory was accepted as a keeper")
	}
}

func TestRenameLeavesASourceReplacedAfterIntend(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/M/a.mkv", []byte("a"))
	g := e.begin()
	g.Rename("/library/M/a.mkv", "/library/M/b.mkv")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.WriteFile("/library/M/a.mkv", []byte("replacement"))
	if err := g.Apply(ctx); err == nil {
		t.Fatal("renamed a source replaced after Intend")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if e.content("/library/M/a.mkv") != sha("replacement") {
		t.Fatalf("replacement moved: %v", e.ffs.Tree())
	}
	if _, ok := e.ffs.Tree()["/library/M/b.mkv"]; ok {
		t.Fatal("replacement published at the destination")
	}
}

func TestRemoveSourceWaitsForTheKeepersDataToBeDurable(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	w, err := e.ffs.CreateExcl("/downloads/movie.mkv", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("release")); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := e.ffs.SyncDir("/downloads"); err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	g.RemoveSource("/downloads/movie.mkv", "/library/M/M.mkv")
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
	e.ffs.Crash()
	data, err := e.ffs.ReadFile("/library/M/M.mkv")
	if err != nil || string(data) != "release" {
		t.Fatalf("keeper after crash = %q, %v; source already deleted", data, err)
	}
}

func TestRollbackKeepsAByteIdenticalForeignFileAtTheDestination(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g := e.begin()
	g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.WriteFile("/library/M/M.mkv", []byte("release"))
	if err := g.Apply(ctx); !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("apply = %v", err)
	}
	report, err := g.Close(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e.content("/library/M/M.mkv") != sha("release") {
		t.Fatal("rollback deleted a file it never published")
	}
	if !problemsAt(report, "/library/M/M.mkv", "/library/M") {
		t.Fatalf("problems = %+v", report.Problems)
	}
}

func TestRollbackBeforeStashingKeepsAnIdenticalOldFile(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("same bytes"))
	e.ffs.WriteFile("/library/M/M.mkv", []byte("same bytes"))
	g := e.begin()
	g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceCopy)
	g.Retire("/library/M/M.mkv", "/library/M/M.mkv")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if e.content("/library/M/M.mkv") != sha("same bytes") {
		t.Fatalf("old library file deleted by rollback: %v", e.ffs.Tree())
	}
}

func TestDeletionWhoseCleanupFailsStaysPendingUntilRecovered(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g := e.begin()
	g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	g.RemoveSource("/downloads/movie.mkv", "/library/M/M.mkv")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	hold := opOfKind(t, e.st, "remove_source").HoldPath
	e.fs.arm("remove", filepath.Dir(hold))
	_, _ = g.Finish(ctx)
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "make_dir:done place:done remove_source:applied" {
		t.Fatalf("after a failed cleanup ops = %s", got)
	}
	_, _ = g.Close(ctx)
	e.lock.Unlock()
	report, err := e.j.Recover(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "make_dir:done place:done remove_source:done" {
		t.Fatalf("after recovery ops = %s", got)
	}
	if _, ok := e.ffs.Tree()[filepath.Dir(hold)]; ok {
		t.Fatal("hold directory left behind")
	}
}

func TestRollbackWhoseRestoreFailsStaysPendingUntilRecovered(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("new"))
	e.ffs.WriteFile("/library/M/M.mkv", []byte("old"))
	g := e.begin()
	g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	g.Retire("/library/M/M.mkv", "/library/M/M.mkv")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	hold := opOfKind(t, e.st, "retire").HoldPath
	e.fs.arm("rename", hold)
	_, _ = g.Close(ctx)
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:intent retire:intent" {
		t.Fatalf("after a failed restore ops = %s", got)
	}
	e.lock.Unlock()
	report, err := e.j.Recover(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if e.content("/library/M/M.mkv") != sha("old") {
		t.Fatalf("old file not restored: %v", e.ffs.Tree())
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:aborted retire:aborted" {
		t.Fatalf("after recovery ops = %s", got)
	}
}

func TestApplyResumesAfterAFailedStep(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/a.mkv", []byte("a"))
	e.ffs.WriteFile("/downloads/b.mkv", []byte("b"))
	g := e.begin()
	g.Place("/downloads/a.mkv", "/library/M/a.mkv", fsjournal.PlaceCopy)
	g.Place("/downloads/b.mkv", "/library/M/b.mkv", fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	e.fs.arm("syncdir", "/library/M")
	e.fs.arm("syncdir", "/library/M")
	if err := g.Apply(ctx); err == nil {
		t.Fatal("apply hid a sync failure")
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("resumed apply: %v", err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if e.content("/library/M/a.mkv") != sha("a") || e.content("/library/M/b.mkv") != sha("b") {
		t.Fatalf("tree = %v", e.ffs.Tree())
	}
}

func TestRecoverSweepsTheConfiguredRootLiterally(t *testing.T) {
	e := newRealEnv(t)
	spaced := e.path("data ")
	plain := e.path("data")
	writeOS(t, filepath.Join(spaced, "a"+fsjournal.TempFileSuffix), "x")
	writeOS(t, filepath.Join(plain, "b"+fsjournal.TempFileSuffix), "x")
	if _, err := fsjournal.Recover(context.Background(), e.st, []string{spaced}); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, filepath.Join(spaced, "a"+fsjournal.TempFileSuffix))
	if _, err := os.Stat(filepath.Join(plain, "b"+fsjournal.TempFileSuffix)); err != nil {
		t.Fatalf("swept a directory that was not configured: %v", err)
	}
}

func TestRecoverKeepsSweepingAfterARootFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	e := newRealEnv(t)
	locked := e.path("first/locked")
	if err := os.MkdirAll(locked, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) })
	stale := e.write("second/x"+fsjournal.TempFileSuffix, "x")
	report, err := fsjournal.Recover(context.Background(), e.st, []string{e.path("first"), e.path("second")})
	if err != nil {
		t.Fatal(err)
	}
	if report.TempCleanupErr == nil {
		t.Fatal("unreadable root not reported")
	}
	assertMissing(t, stale)
}

func statusesOf(ops []sqlc.FileOp) []string {
	var out []string
	for _, op := range ops {
		out = append(out, op.Kind+":"+op.Status)
	}
	return out
}

func TestSweptTempFilesStayGoneAfterACrash(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/downloads/movie.mkv"+fsjournal.TempFileSuffix, []byte("partial"))
	e.lock.Unlock()
	report, err := e.j.Recover(context.Background())
	if err != nil || len(report.RemovedTemp) != 1 {
		t.Fatalf("recover: %v %+v", err, report)
	}
	e.ffs.Crash()
	if _, ok := e.ffs.Tree()["/downloads/movie.mkv"+fsjournal.TempFileSuffix]; ok {
		t.Fatal("a swept temp file came back after a crash")
	}
}

func TestClosingAFinishedGroupLeavesTheNextGroupsReservation(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/a.mkv", []byte("a"))
	e.ffs.WriteFile("/downloads/b.mkv", []byte("b"))
	a := e.begin()
	a.Place("/downloads/a.mkv", "/library/M/a.mkv", fsjournal.PlaceLink)
	if err := a.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	b := e.begin()
	b.Place("/downloads/b.mkv", "/library/M/b.mkv", fsjournal.PlaceLink)
	if err := b.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.j.Begin(ctx, e.lock, 0); !errors.Is(err, fsjournal.ErrGroupActive) {
		t.Fatalf("third begin = %v, want ErrGroupActive", err)
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "make_dir:done place:done place:intent" {
		t.Fatalf("ops = %s", got)
	}
}

func TestCopyApplyRefusesAHardLinkOfTheSourceAtItsDestination(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	e.ffs.WriteFile("/library/M/.keep", nil)
	g := e.begin()
	g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.ffs.Link("/downloads/movie.mkv", "/library/M/M.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("apply = %v, want ErrDestinationExists", err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if e.content("/library/M/M.mkv") != sha("release") {
		t.Fatal("rollback of a copy deleted a hard link it never made")
	}
	e.lock.Unlock()
	if _, err := e.j.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if e.content("/library/M/M.mkv") != sha("release") {
		t.Fatal("recovery of a copy deleted a hard link it never made")
	}
}

func TestRollbackKeepsAPublishedCopyEditedInPlace(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/M/M.mkv")
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("EDITED!"), 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	report, err := g.Close(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertContent(t, dst, "EDITED!")
	if !problemsAt(report, dst, filepath.Dir(dst)) {
		t.Fatalf("problems = %+v, want the edited copy and the directory holding it reported as kept", report.Problems)
	}
}

func TestRecoverFailsWhileAGroupStaysPendingButFinishesTheOthers(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/new.mkv", []byte("new"))
	e.ffs.WriteFile("/library/M/M.mkv", []byte("old"))
	e.ffs.WriteFile("/downloads/other.mkv", []byte("other"))
	e.ffs.WriteFile("/downloads/stale"+fsjournal.TempFileSuffix, []byte("x"))

	stuck := e.begin()
	stuck.Place("/downloads/new.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	stuck.Retire("/library/M/M.mkv", "/library/M/M.mkv")
	if err := stuck.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := stuck.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	hold := fileOps(t, e.st)[1].HoldPath
	e.fs.armAlways("rename", hold)
	if _, err := stuck.Close(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("close = %v, want ErrPending", err)
	}
	e.lock.Unlock()

	lock2, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Movie(2))
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.j.Begin(ctx, lock2, 0)
	if err != nil {
		t.Fatal(err)
	}
	other.Remove("/downloads/other.mkv")
	if err := other.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := other.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := other.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	_, _ = other.Close(ctx)
	lock2.Unlock()

	report, err := e.j.Recover(ctx)
	if !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("recover = %v, want ErrPending so serving does not start", err)
	}
	if _, ok := e.ffs.Tree()["/downloads/other.mkv"]; ok {
		t.Fatal("the independent committed group was not finished")
	}
	if len(report.RemovedTemp) != 0 {
		t.Fatal("temp files were swept while a group was still open")
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:intent retire:intent remove:done" {
		t.Fatalf("ops = %s", got)
	}
}

func TestRecyclingIsDoneOnlyWhenTheFileReachedTheBin(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/new.mkv", []byte("new"))
	e.ffs.WriteFile("/library/M/old.mkv", []byte("old"))
	g := e.begin()
	g.Place("/downloads/new.mkv", "/library/M/new.mkv", fsjournal.PlaceCopy)
	g.Retire("/library/M/old.mkv", "/library/M/new.mkv", fsjournal.RecycleTo("/library/.recycle"))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	e.fs.arm("lose", opOfKind(t, e.st, "retire").HoldPath)
	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !problemsAt(report, "/library/M/old.mkv") {
		t.Fatalf("problems = %+v, want the lost file reported", report.Problems)
	}
	if got := opOfKind(t, e.st, "retire").Status; got != "aborted" {
		t.Fatalf("retire op %s, want aborted: the file never reached the bin", got)
	}
}
