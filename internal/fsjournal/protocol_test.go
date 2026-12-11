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

// failOnce wraps an FS and fails the next call of an operation on a path.
type failOnce struct {
	fsjournal.FS
	mu   sync.Mutex
	fail map[string]bool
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
	if f.fail[op+" "+path] {
		delete(f.fail, op+" "+path)
		return errors.New("injected " + op + " failure on " + path)
	}
	return nil
}

func (f *failOnce) Remove(name string) error {
	if err := f.hit("remove", name); err != nil {
		return err
	}
	return f.FS.Remove(name)
}

func (f *failOnce) RenameNoReplace(oldpath, newpath string) error {
	if err := f.hit("rename", oldpath); err != nil {
		return err
	}
	return f.FS.RenameNoReplace(oldpath, newpath)
}

func (f *failOnce) SyncDir(name string) error {
	if err := f.hit("syncdir", name); err != nil {
		return err
	}
	return f.FS.SyncDir(name)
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
	return &faultEnv{t: t, st: st, ffs: ffs, fs: f, j: fsjournal.New(st, f), lock: lock}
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
	if len(report.Problems) != 1 {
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
	hold := fileOps(t, e.st)[1].HoldPath
	e.fs.arm("remove", filepath.Dir(hold))
	_, _ = g.Finish(ctx)
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:done remove_source:applied" {
		t.Fatalf("after a failed cleanup ops = %s", got)
	}
	_, _ = g.Close(ctx)
	e.lock.Unlock()
	report, err := e.j.Recover(ctx, nil)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:done remove_source:done" {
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
	hold := fileOps(t, e.st)[1].HoldPath
	e.fs.arm("rename", hold)
	_, _ = g.Close(ctx)
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:intent retire:intent" {
		t.Fatalf("after a failed restore ops = %s", got)
	}
	e.lock.Unlock()
	report, err := e.j.Recover(ctx, nil)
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
	report, err := e.j.Recover(context.Background(), []string{"/downloads"})
	if err != nil || len(report.RemovedTemp) != 1 {
		t.Fatalf("recover: %v %+v", err, report)
	}
	e.ffs.Crash()
	if _, ok := e.ffs.Tree()["/downloads/movie.mkv"+fsjournal.TempFileSuffix]; ok {
		t.Fatal("a swept temp file came back after a crash")
	}
}
