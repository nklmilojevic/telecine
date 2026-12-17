package fsjournal_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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
	// moved lists the paths renamed or linked elsewhere, in order.
	moved []string
	// squatted is set once a "squat" directory was made.
	squatted bool
}

func (f *failOnce) record(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moved = append(f.moved, path)
}

func (f *failOnce) movedPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.moved...)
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

func (d *failOnceDir) RemoveDir(name string) error {
	if err := d.f.hit("remove", filepath.Join(d.Name(), name)); err != nil {
		return err
	}
	return d.Dir.RemoveDir(name)
}

// crossDevice reports whether renames and links of path are armed to fail
// with EXDEV, as across mounts of one device.
func (f *failOnce) crossDevice(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.always["exdev "+path]
}

// crossDeviceInto reports whether a rename or link from fromDir into dir
// is armed to fail with EXDEV: dir is below an armed directory and fromDir
// is not, as if that directory were another mount.
func (f *failOnce) crossDeviceInto(fromDir, dir string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	below := func(p, d string) bool { return p == d || strings.HasPrefix(p, d+"/") }
	for key := range f.always {
		if into, ok := strings.CutPrefix(key, "exdev-into "); ok && below(dir, into) && !below(fromDir, into) {
			return true
		}
	}
	return false
}

func (d *failOnceDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	d.f.record(filepath.Join(d.Name(), oldName))
	if err := d.f.hit("rename", filepath.Join(d.Name(), oldName)); err != nil {
		return err
	}
	if d.f.hit("erofs", newDir.Name()) != nil {
		return &os.LinkError{Op: "rename", Old: oldName, New: newName, Err: syscall.EROFS}
	}
	if d.f.crossDevice(filepath.Join(d.Name(), oldName)) || d.f.crossDeviceInto(d.Name(), newDir.Name()) {
		return &os.LinkError{Op: "rename", Old: oldName, New: newName, Err: syscall.EXDEV}
	}
	if d.f.hit("lose", filepath.Join(d.Name(), oldName)) != nil {
		// A rename that reports success but leaves the file nowhere.
		return d.Dir.Remove(oldName)
	}
	return d.Dir.RenameNoReplace(oldName, unwrap(newDir), newName)
}

func (d *failOnceDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	d.f.squat(newDir, newName)
	return d.Dir.Rename(oldName, unwrap(newDir), newName)
}

// Mkdir and Rename let another process make an empty directory at their
// target first, when armed with "squat".
func (d *failOnceDir) Mkdir(name string, perm fs.FileMode) error {
	d.f.squat(d, name)
	return d.Dir.Mkdir(name, perm)
}

func (f *failOnce) squat(dir fsjournal.Dir, name string) {
	if f.hit("squat", filepath.Join(dir.Name(), name)) == nil {
		return
	}
	f.mu.Lock()
	f.squatted = true
	f.mu.Unlock()
	_ = unwrap(dir).Mkdir(name, 0o750)
}

func (d *failOnceDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	d.f.record(filepath.Join(d.Name(), oldName))
	if d.f.hit("erofs", newDir.Name()) != nil {
		return &os.LinkError{Op: "link", Old: oldName, New: newName, Err: syscall.EROFS}
	}
	if d.f.crossDevice(filepath.Join(d.Name(), oldName)) || d.f.crossDeviceInto(d.Name(), newDir.Name()) {
		return &os.LinkError{Op: "link", Old: oldName, New: newName, Err: syscall.EXDEV}
	}
	return d.Dir.Link(oldName, unwrap(newDir), newName)
}

// Open fails with EMFILE when armed with "emfile"; "emfile-after-open" lets
// one open through and fails the next.
func (d *failOnceDir) Open(name string) (fsjournal.File, error) {
	path := filepath.Join(d.Name(), name)
	if d.f.hit("emfile-after-open", path) != nil {
		d.f.arm("emfile", path)
	} else if d.f.hit("emfile", path) != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EMFILE}
	}
	f, err := d.Dir.Open(name)
	if err == nil && d.f.hit("revoke", path) != nil {
		// The file's owner loses read access once it is open, as with a
		// source only the service's group may read.
		err = os.Chmod(path, 0o244)
	}
	return f, err
}

func (d *failOnceDir) ChmodDir(name string, mode fs.FileMode) error {
	if err := d.f.hit("chmod", filepath.Join(d.Name(), name)); err != nil {
		return err
	}
	return d.Dir.ChmodDir(name, mode)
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

func newFaultEnv(t *testing.T, mounts ...string) *faultEnv {
	t.Helper()
	st := openStore(t)
	ffs := faultfs.New(mounts...)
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
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	e.ffs.WriteFile("/library/M/.keep", nil)
	// An existing keeper on its own inode, whose name is durable but whose
	// bytes are not: only destructive cleanup can flush them.
	unsyncedFile(t, e.ffs, "/library/M/M.mkv", "release")
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.RemoveSource("/downloads/movie.mkv", "/library/M/M.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	if _, ok := e.ffs.Tree()["/downloads/movie.mkv"]; ok {
		t.Fatal("source survived a finished removal")
	}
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
	// The directory appeared with the foreign file; the group never made
	// it, so it is not the group's to keep or remove.
	if !problemsAt(report, "/library/M/M.mkv") {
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

func TestCopyRollbackKeepsAForeignHardLinkOfTheSource(t *testing.T) {
	for _, via := range []string{"close", "recover"} {
		t.Run(via, func(t *testing.T) {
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
			if via == "close" {
				if _, err := g.Close(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				e.lock.Unlock()
				if _, err := e.j.Recover(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if e.content("/library/M/M.mkv") != sha("release") {
				t.Fatalf("rollback via %s deleted a hard link it never made", via)
			}
			if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:aborted" {
				t.Fatalf("ops after %s = %s", via, got)
			}
		})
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
	if len(report.RemovedTemp) != 0 || e.content("/downloads/stale"+fsjournal.TempFileSuffix) != sha("x") {
		t.Fatal("temp files were swept while a group was still open")
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:intent retire:intent remove:done" {
		t.Fatalf("ops = %s", got)
	}
}

// unsyncedFile creates path with data that is not durable until synced.
func unsyncedFile(t *testing.T, ffs *faultfs.FS, path, content string) {
	t.Helper()
	w, err := ffs.CreateExcl(path, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := ffs.SyncDir(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
}

func (e *faultEnv) runGroup(build func(g *fsjournal.Group)) (*fsjournal.Group, error) {
	ctx := context.Background()
	g := e.begin()
	build(g)
	if err := g.Intend(ctx); err != nil {
		return g, err
	}
	return g, g.Apply(ctx)
}

func TestPlaceOnlyLinkMakesTheLinkedDataDurableBeforeCommit(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	unsyncedFile(t, e.ffs, "/downloads/movie.mkv", "release")
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	if data, err := e.ffs.ReadFile("/library/M/M.mkv"); err != nil || string(data) != "release" {
		t.Fatalf("committed placement after crash = %q, %v", data, err)
	}
}

func TestRetriedRollbackMakesTheRemovalDurable(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	})
	if err != nil {
		t.Fatal(err)
	}
	e.fs.arm("syncdir", "/library/M")
	if _, err := g.Close(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("close = %v, want ErrPending", err)
	}
	e.lock.Unlock()
	if _, err := e.j.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	if _, ok := e.ffs.Tree()["/library/M/M.mkv"]; ok {
		t.Fatal("a rolled-back placement came back after a crash")
	}
}

func TestRollbackKeepsAPlacedLinkWhoseSourceIsGone(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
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
		t.Fatal("rollback deleted the last name of the file")
	}
	// The directory the group made keeps the file too, so it is reported
	// alongside it; neither is left for a retry.
	if !problemsAt(report, "/library/M/M.mkv", "/library/M") {
		t.Fatalf("problems = %+v", report.Problems)
	}
}

func TestRetriedFallbackRenameRollbackKeepsTheRestoredName(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.NoRenameNoReplace = true
	e.ffs.WriteFile("/library/A/x.mkv", []byte("x"))
	e.ffs.WriteFile("/library/B/.keep", nil)
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Rename("/library/A/x.mkv", "/library/B/x.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	e.fs.arm("syncdir", "/library/A")
	if _, err := g.Close(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("close = %v, want ErrPending", err)
	}
	e.lock.Unlock()
	if _, err := e.j.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	tree := e.ffs.Tree()
	if tree["/library/A/x.mkv"].Content != sha("x") {
		t.Fatalf("source not restored after a retried fallback rollback: %v", tree)
	}
	if _, ok := tree["/library/B/x.mkv"]; ok {
		t.Fatalf("destination survived a retried fallback rollback: %v", tree)
	}
}

func TestTempSweepSkipsHoldDirectories(t *testing.T) {
	e := newFaultEnv(t)
	held := "/downloads/" + fsjournal.HoldDirPrefix + "0123456789abcdef/kept" + fsjournal.TempFileSuffix
	e.ffs.WriteFile(held, []byte("kept by the journal"))
	e.lock.Unlock()
	if _, err := e.j.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.content(held) != sha("kept by the journal") {
		t.Fatal("the temp sweep deleted a file inside a hold")
	}
}

func TestRecoverDoesNotSweepTheLexicalParentOfASymlinkedRoot(t *testing.T) {
	e := newRealEnv(t)
	e.write("real/sub/.keep", "")
	inReal := e.write("real/a"+fsjournal.TempFileSuffix, "x")
	inBase := e.write("b"+fsjournal.TempFileSuffix, "x")
	if err := os.Symlink(e.path("real/sub"), e.path("link")); err != nil {
		t.Fatal(err)
	}
	root := e.path("link") + "/.."
	report, err := fsjournal.Recover(context.Background(), e.st, []string{root})
	if err != nil || report.TempCleanupErr == nil {
		t.Fatalf("recover = %v, temp cleanup error %v; want the root refused and reported", err, report.TempCleanupErr)
	}
	if !strings.Contains(report.TempCleanupErr.Error(), strconv.Quote(root)) {
		t.Fatalf("root %q was not reported: %v", root, report.TempCleanupErr)
	}
	assertContent(t, inBase, "x")
	assertContent(t, inReal, "x")
}

func TestAddingAnOpAfterIntendStopsTheGroup(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/a.mkv", []byte("a"))
	g := e.begin()
	g.Place("/downloads/a.mkv", "/library/M/a.mkv", fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	g.Remove("/downloads/a.mkv")
	if err := g.Apply(ctx); err == nil {
		t.Fatal("applied a group with an op added after Intend")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntendRejectsAKeeperTheGroupDeletes(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/library/M/old.mkv", []byte("old"))
	e.ffs.WriteFile("/library/M/new.mkv", []byte("new"))
	g := e.begin()
	g.Retire("/library/M/old.mkv", "/library/M/new.mkv")
	g.Remove("/library/M/new.mkv")
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("accepted a keeper the same group deletes")
	}
}

func TestResumedApplyRefusesAPlacementEditedInPlace(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/M/M.mkv")
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, dst, fsjournal.PlaceCopy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	f.arm("syncdir", filepath.Dir(dst))
	if err := g.Apply(ctx); err == nil {
		t.Fatal("apply hid a sync failure")
	}
	out, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := out.WriteAt([]byte("EDITED!"), 0); err != nil {
		t.Fatal(err)
	}
	_ = out.Close()
	if err := g.Apply(ctx); err == nil {
		t.Fatal("resumed apply accepted an edited copy")
	}
	_, _ = g.Close(ctx)
	assertContent(t, dst, "EDITED!")
}

func TestCommittedRemovalFinishesWhenItsDirectoryIsGone(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/M/x.mkv", []byte("x"))
	g, err := e.runGroup(func(g *fsjournal.Group) { g.Remove("/library/M/x.mkv") })
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.ffs.Remove("/library/M/x.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := e.ffs.Remove("/library/M"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatalf("finish = %v", err)
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "remove:done" {
		t.Fatalf("ops = %s", got)
	}
}

func TestRecoverCountsOnlyGroupsItCloses(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	})
	if err != nil {
		t.Fatal(err)
	}
	e.fs.armAlways("remove", "/library/M/M.mkv")
	_, _ = g.Close(ctx)
	e.lock.Unlock()
	report, err := e.j.Recover(ctx)
	if !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("recover = %v", err)
	}
	if report.RolledBack+report.RolledForward != 0 {
		t.Fatalf("counted a group that stayed open: %+v", report)
	}
}

func TestRollbackKeepsALinkWhoseSourceNameIsNotDurable(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	w, err := e.ffs.CreateExcl("/downloads/movie.mkv", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("release")); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	tree := e.ffs.Tree()
	if tree["/downloads/movie.mkv"].Content != sha("release") && tree["/library/M/M.mkv"].Content != sha("release") {
		t.Fatalf("file lost after rolling back its link: %v", tree)
	}
}

func TestRetriedRenameRollbackMakesTheDestinationUnlinkDurable(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.NoRenameNoReplace = true
	e.ffs.WriteFile("/library/A/x.mkv", []byte("x"))
	e.ffs.WriteFile("/library/B/.keep", nil)
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Rename("/library/A/x.mkv", "/library/B/x.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	e.fs.arm("syncdir", "/library/B")
	if _, err := g.Close(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("close = %v, want ErrPending", err)
	}
	e.lock.Unlock()
	if _, err := e.j.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	tree := e.ffs.Tree()
	if _, ok := tree["/library/B/x.mkv"]; ok || tree["/library/A/x.mkv"].Content != sha("x") {
		t.Fatalf("after a retried rename rollback and a crash: %v", tree)
	}
}

func TestRenameOnlyGroupMakesTheFilesDataDurableBeforeCommit(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/A/.keep", nil)
	e.ffs.WriteFile("/library/B/.keep", nil)
	unsyncedFile(t, e.ffs, "/library/A/x.mkv", "x")
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Rename("/library/A/x.mkv", "/library/B/x.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	if data, err := e.ffs.ReadFile("/library/B/x.mkv"); err != nil || string(data) != "x" {
		t.Fatalf("committed rename after crash = %q, %v", data, err)
	}
}

func TestRetireMakesAnExistingKeepersDirectoryPathDurable(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/Old/old.mkv", []byte("old"))
	for _, d := range []string{"/library/New", "/library/New/Sub"} {
		if err := e.ffs.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	w, err := e.ffs.CreateExcl("/library/New/Sub/keeper.mkv", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := e.ffs.SyncDir("/library/New/Sub"); err != nil {
		t.Fatal(err)
	}
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Retire("/library/Old/old.mkv", "/library/New/Sub/keeper.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	tree := e.ffs.Tree()
	if tree["/library/New/Sub/keeper.mkv"].Content != sha("new") && tree["/library/Old/old.mkv"].Content != sha("old") {
		t.Fatalf("both the keeper and the retired file are gone: %v", tree)
	}
}

func TestCopyRollbackMakesTheSourcesDirectoryPathDurable(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/M/.keep", nil)
	for _, d := range []string{"/downloads/New", "/downloads/New/Sub"} {
		if err := e.ffs.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	unsyncedFile(t, e.ffs, "/downloads/New/Sub/movie.mkv", "release")
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/New/Sub/movie.mkv", "/library/M/M.mkv", fsjournal.PlaceCopy)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	tree := e.ffs.Tree()
	if tree["/downloads/New/Sub/movie.mkv"].Content != sha("release") && tree["/library/M/M.mkv"].Content != sha("release") {
		t.Fatalf("rollback lost both the source and its copy: %v", tree)
	}
}

func TestBeginReportsARefusalFromARecoveryThatStaysPending(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	for _, f := range []string{"olda", "a", "oldb", "b"} {
		e.ffs.WriteFile("/library/M/"+f+".mkv", []byte(f))
	}
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Retire("/library/M/olda.mkv", "/library/M/a.mkv")
		g.Retire("/library/M/oldb.mkv", "/library/M/b.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	// The first keeper is replaced, so its retire is refused; the second
	// retire cannot unlink its hold, so the group stays pending.
	if err := e.ffs.Remove("/library/M/a.mkv"); err != nil {
		t.Fatal(err)
	}
	e.ffs.WriteFile("/library/M/a.mkv", []byte("a"))
	e.fs.armAlways("remove", fileOps(t, e.st)[1].HoldPath)
	e.lock.Unlock()

	lock2, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Movie(movieID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock2.Unlock()
	_, err = e.j.Begin(ctx, lock2, 0)
	if !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("begin = %v, want ErrPending", err)
	}
	var rerr *fsjournal.RecoveryError
	if !errors.As(err, &rerr) {
		t.Fatalf("begin error %T carries no recovery report", err)
	}
	var refused bool
	for _, p := range rerr.Report.Problems {
		refused = refused || (p.Seq == 1 && !p.Retry && p.Kind == fsjournal.KindRetire)
	}
	if !refused {
		t.Fatalf("report problems = %+v, want the refused retire of olda.mkv", rerr.Report.Problems)
	}
	if e.content("/library/M/olda.mkv") != sha("olda") {
		t.Fatalf("the refused retire lost olda.mkv: %v", e.ffs.Tree())
	}
}

func TestApplyRefusesARenamedKeeperEditedInPlace(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	old := e.write("library/M/old.mkv", "old")
	src := e.write("downloads/new.mkv", "release")
	keeper := e.path("library/M/new.mkv")
	g := e.begin()
	g.Rename(src, keeper)
	g.Retire(old, keeper)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// Same inode, size and mtime; only the bytes differ.
	before, err := os.Lstat(src)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(src, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("RELEASE"), 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := os.Chtimes(src, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err == nil {
		t.Fatal("apply accepted a renamed keeper whose bytes changed after Intend")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, old, "old")
}

func TestMoveDirMakesTheMovedFilesDurableBeforeCommit(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/A/.keep", nil)
	unsyncedFile(t, e.ffs, "/library/A/new.mkv", "new")
	if err := e.ffs.Mkdir("/library/A/Sub", 0o750); err != nil {
		t.Fatal(err)
	}
	unsyncedFile(t, e.ffs, "/library/A/Sub/extra.mkv", "extra")
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.MoveDir("/library/A", "/library/B")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	e.ffs.Crash()
	if e.content("/library/B/new.mkv") != sha("new") || e.content("/library/B/Sub/extra.mkv") != sha("extra") {
		t.Fatalf("committed move lost the moved files: %v", e.ffs.Tree())
	}
}

func TestACommittedUpgradeThatLostItsKeeperKeepsTheOldFileInItsHold(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/new.mkv", []byte("new"))
	e.ffs.WriteFile("/library/M/M.mkv", []byte("old"))
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Place("/downloads/new.mkv", "/library/M/M.mkv", fsjournal.PlaceLink)
		g.Retire("/library/M/M.mkv", "/library/M/M.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	hold := fileOps(t, e.st)[1].HoldPath
	if err := e.ffs.Remove("/library/M/M.mkv"); err != nil {
		t.Fatal(err)
	}
	e.fs.arm("syncdir", "/library/M")
	report, err := g.Finish(ctx)
	problems := report.Problems
	if errors.Is(err, fsjournal.ErrPending) {
		e.lock.Unlock()
		r, err := e.j.Recover(ctx)
		if err != nil {
			t.Fatal(err)
		}
		problems = append(problems, r.Problems...)
	} else if err != nil {
		t.Fatal(err)
	}
	var refused bool
	for _, p := range problems {
		refused = refused || (p.Kind == fsjournal.KindRetire && !p.Retry)
	}
	if !refused {
		t.Fatalf("problems = %+v, want the lost keeper reported", problems)
	}
	if e.content("/library/M/M.mkv") == sha("old") {
		t.Fatal("the old file was restored to the path the catalog gave its replacement")
	}
	if e.content(hold) != sha("old") {
		t.Fatalf("old file not kept in its hold: %v", e.ffs.Tree())
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "place:done retire:aborted" {
		t.Fatalf("ops = %s", got)
	}
}

func TestRollbackKeepsAnUnstashedDestinationThatIsAHardLinkOfTheRenameSource(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(map[bool]string{false: "unapplied", true: "retried_after_restore"}[applied], func(t *testing.T) {
			e := newFaultEnv(t)
			ctx := context.Background()
			e.ffs.WriteFile("/library/M/M.mkv", []byte("old"))
			if err := e.ffs.Link("/library/M/M.mkv", "/downloads/new.mkv"); err != nil {
				t.Fatal(err)
			}
			g := e.begin()
			g.Rename("/downloads/new.mkv", "/library/M/M.mkv")
			g.Retire("/library/M/M.mkv", "/library/M/M.mkv")
			if err := g.Intend(ctx); err != nil {
				t.Fatal(err)
			}
			if applied {
				if err := g.Apply(ctx); err != nil {
					t.Fatal(err)
				}
				// The stash is restored, then its hold cleanup fails.
				e.fs.arm("syncdir", "/library/M")
				if _, err := g.Close(ctx); !errors.Is(err, fsjournal.ErrPending) {
					t.Fatalf("close = %v, want ErrPending", err)
				}
				e.lock.Unlock()
				if _, err := e.j.Recover(ctx); err != nil {
					t.Fatal(err)
				}
			} else if _, err := g.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if e.content("/library/M/M.mkv") != sha("old") || e.content("/downloads/new.mkv") != sha("old") {
				t.Fatalf("rollback dropped a name: %v", e.ffs.Tree())
			}
		})
	}
}

func TestRecoverReportsARootReachedThroughADirectoryItCannotSearch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches every directory")
	}
	e := newRealEnv(t)
	e.write("locked/sub/.keep", "")
	e.write("data/.keep", "")
	if err := os.Chmod(e.path("locked"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.path("locked"), 0o700) })
	root := e.path("locked") + "/../data"
	report, err := fsjournal.Recover(context.Background(), e.st, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if report.TempCleanupErr == nil || !strings.Contains(report.TempCleanupErr.Error(), strconv.Quote(root)) {
		t.Fatalf("root %q was not reported: %v", root, report.TempCleanupErr)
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

// recycleOld commits a group that replaces /library/M/old.mkv and recycles
// it into /library/.recycle, and returns the retire op's bin entry.
func recycleOld(t *testing.T, e *faultEnv) (*fsjournal.Group, string) {
	t.Helper()
	ctx := context.Background()
	e.ffs.WriteFile("/downloads/new.mkv", []byte("new"))
	e.ffs.WriteFile("/library/M/old.mkv", []byte("old"))
	e.ffs.WriteFile("/library/.recycle/.keep", nil)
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
	return g, opOfKind(t, e.st, "retire").RecycleTo
}

func TestASameDeviceRecycleMakesTheFilesDataDurable(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/.recycle/.keep", nil)
	e.ffs.WriteFile("/library/M/.keep", nil)
	// The file's name is durable, but its latest bytes are not.
	h, err := e.ffs.CreateExcl("/library/M/old.mkv", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := e.ffs.SyncDir("/library/M"); err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.Remove("/library/M/old.mkv", fsjournal.RecycleTo("/library/.recycle"))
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
	bin := opOfKind(t, e.st, "remove").RecycleTo
	e.ffs.Crash()
	if e.content(bin) != sha("old") {
		t.Fatalf("after a crash the recycled file does not hold its bytes: %v", e.ffs.Tree())
	}
}

func TestARetriedRecyclingRefusesABinEntryThatReplacedTheFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mounts []string
	}{
		{name: "renamed into the bin"},
		{name: "copied into the bin", mounts: []string{"/library/.recycle"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFaultEnv(t, tc.mounts...)
			ctx := context.Background()
			g, bin := recycleOld(t, e)
			// The file reaches the bin, but the step stops before it is done.
			e.fs.arm("remove", filepath.Dir(opOfKind(t, e.st, "retire").HoldPath))
			if _, err := g.Finish(ctx); !errors.Is(err, fsjournal.ErrPending) {
				t.Fatalf("finish = %v, want ErrPending", err)
			}
			if e.content(bin) != sha("old") {
				t.Fatalf("bin entry %q does not hold the recycled file", bin)
			}
			// Something else takes the bin entry before the retry.
			if err := e.ffs.Remove(bin); err != nil {
				t.Fatal(err)
			}
			e.ffs.WriteFile(bin, []byte("olD"))
			e.lock.Unlock()
			report, err := e.j.Recover(ctx)
			if err != nil {
				t.Fatalf("recover: %v", err)
			}
			if len(report.Problems) == 0 {
				t.Fatal("the retry accepted a bin entry that is not the recycled file")
			}
			if got := opOfKind(t, e.st, "retire").Status; got != "aborted" {
				t.Fatalf("retire op %s, want aborted", got)
			}
			if e.content(bin) != sha("olD") {
				t.Fatal("the retry changed the foreign bin entry")
			}
		})
	}
}

func TestARetriedRecyclingStaysPendingUntilTheBinIsSynced(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	g, bin := recycleOld(t, e)
	e.fs.armAlways("syncdir", filepath.Dir(bin))
	if _, err := g.Finish(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("finish = %v, want ErrPending", err)
	}
	e.lock.Unlock()
	if _, err := e.j.Recover(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("recover = %v, want ErrPending while the bin cannot be synced", err)
	}
	if got := opOfKind(t, e.st, "retire").Status; got != "applied" {
		t.Fatalf("retire op %s, want applied until its bin entry is durable", got)
	}
}

// recycleCopiedOnOneDevice commits a retire whose recycle rename fails
// with EXDEV although bin and source share a device, as across two bind
// mounts, and stops it after the copy reached the bin and the hold is gone.
func recycleCopiedOnOneDevice(t *testing.T, e *faultEnv) string {
	t.Helper()
	g, bin := recycleOld(t, e)
	hold := opOfKind(t, e.st, "retire").HoldPath
	e.fs.armAlways("exdev", hold)
	e.fs.arm("remove", filepath.Dir(hold))
	if _, err := g.Finish(context.Background()); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("finish = %v, want ErrPending", err)
	}
	if e.content(bin) != sha("old") {
		t.Fatalf("bin entry %q does not hold the recycled copy", bin)
	}
	return bin
}

func TestARetriedRecyclingAcceptsItsCopyAcrossMountsOfOneDevice(t *testing.T) {
	e := newFaultEnv(t)
	bin := recycleCopiedOnOneDevice(t, e)
	e.lock.Unlock()
	report, err := e.j.Recover(context.Background())
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if got := opOfKind(t, e.st, "retire").Status; got != "done" {
		t.Fatalf("retire op %s, want done: its copy is in the bin", got)
	}
	if e.content(bin) != sha("old") {
		t.Fatal("the recycled copy changed")
	}
}

func TestARetriedRecyclingRefusesAReplacementWithTheCopysSizeAndTime(t *testing.T) {
	e := newFaultEnv(t, "/library/.recycle")
	ctx := context.Background()
	g, bin := recycleOld(t, e)
	e.fs.arm("remove", filepath.Dir(opOfKind(t, e.st, "retire").HoldPath))
	if _, err := g.Finish(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("finish = %v, want ErrPending", err)
	}
	copied, err := e.ffs.Lstat(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ffs.Remove(bin); err != nil {
		t.Fatal(err)
	}
	w, err := e.ffs.CreateExcl(bin, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("OLD")); err != nil {
		t.Fatal(err)
	}
	if err := w.SetModTime(copied.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	e.lock.Unlock()
	report, err := e.j.Recover(ctx)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if len(report.Problems) == 0 || opOfKind(t, e.st, "retire").Status != "aborted" {
		t.Fatalf("the retry accepted a replacement with the copy's size and time: %+v", report.Problems)
	}
}

func TestARetriedRecyclingAcceptsACopyOfANonMicrosecondMtime(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	bin := e.path("recycle")
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	src := e.write("downloads/new.mkv", "new")
	old := e.write("library/M/old.mkv", "old")
	odd := time.Unix(1_700_000_000, 123_456_789)
	if err := os.Chtimes(old, odd, odd); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, e.path("library/M/new.mkv"), fsjournal.PlaceCopy)
	g.Retire(old, e.path("library/M/new.mkv"), fsjournal.RecycleTo(bin))
	e.applyAndCommit(g)
	hold := opOfKind(t, e.st, "retire").HoldPath
	f.armAlways("exdev", hold)
	f.arm("remove", filepath.Dir(hold))
	if _, err := g.Finish(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("finish = %v, want ErrPending", err)
	}
	e.lock.Unlock()
	report, err := j.Recover(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if got := opOfKind(t, e.st, "retire").Status; got != "done" {
		t.Fatalf("retire op %s, want done", got)
	}
}

func TestAPreservingCopyOfASourceItsOwnerCannotReadIsVerified(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/M/M.mkv")
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, dst, fsjournal.PlaceCopy|fsjournal.PreserveMeta)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// The copy gets the source's group-readable mode, which its owner, the
	// service, cannot read through.
	f.arm("revoke", src)
	t.Cleanup(func() { _ = os.Chmod(src, 0o644) })
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dst)
	if err != nil || info.Mode().Perm() != 0o244 {
		t.Fatalf("copy mode = %v, %v; want the source's 0244", info, err)
	}
}

func TestFinishKeepsAMovedSourceRewrittenAfterItWasCopied(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/M/M.mkv")
	// The library is on another filesystem, so the move copies.
	f.armAlways("exdev-into", e.path("library"))
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, dst, fsjournal.PlaceLink)
	g.RemoveSource(src, dst)
	e.applyAndCommit(g)
	// The source is rewritten in place with new bytes of the same size,
	// and its mtime is put back.
	before, err := os.Lstat(src)
	if err != nil {
		t.Fatal(err)
	}
	w, err := os.OpenFile(src, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("RELEASE")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(src, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !problemsAt(report, src) {
		t.Fatalf("problems = %+v, want the rewritten source kept", report.Problems)
	}
	assertContent(t, src, "RELEASE")
	assertContent(t, dst, "release")
}

func TestRollingBackACopyLeavesAnotherOpsStagedCopyAlone(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/M/M.mkv")
	e.write("library/M/.keep", "")
	first := e.begin()
	first.Place(src, dst, fsjournal.PlaceCopy)
	if err := first.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// The first group, for this movie, is staging its copy.
	staging := fsjournal.OpTempPath(dst, opOfKind(t, e.st, "place").ID)
	writeOS(t, staging, "partial")
	// A group for another movie copies to the same path, then rolls back.
	lock, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Movie(movieID+1))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	second, err := e.j.Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	second.Place(src, dst, fsjournal.PlaceCopy)
	if err := second.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, staging, "partial")
	_, _ = first.Close(ctx)
}

func TestRollingBackAPreservingCopyItsOwnerCannotReadKeepsAndReportsIt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/M/M.mkv")
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, dst, fsjournal.PlaceCopy|fsjournal.PreserveMeta)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	f.arm("revoke", src)
	t.Cleanup(func() { _ = os.Chmod(src, 0o644); _ = os.Chmod(dst, 0o644) })
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// The process stops before Commit; rollback cannot read the copy to
	// prove it holds the source's bytes.
	report, err := g.Close(ctx)
	if err != nil {
		t.Fatalf("close = %v; a copy that cannot be read must not keep the group pending", err)
	}
	if !problemsAt(report, dst, filepath.Dir(dst)) {
		t.Fatalf("problems = %+v, want the kept copy and its directory", report.Problems)
	}
	if _, err := os.Lstat(dst); err != nil {
		t.Fatalf("the copy: %v", err)
	}
	if ops := fileOps(t, e.st); ops[len(ops)-1].Status != "aborted" {
		t.Fatalf("ops = %+v, want the group closed", ops)
	}
}

func TestARecycleCopyThatCannotBeReopenedForNowIsRetried(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	g, bin := recycleOld(t, e)
	// The bin is on another mount, so the old file is copied there.
	e.fs.armAlways("exdev-into", "/library/.recycle")
	// The check that the service can open the staged copy with its final
	// mode runs out of descriptors.
	e.fs.arm("emfile", fsjournal.OpTempPath(bin, opOfKind(t, e.st, "retire").ID))
	if _, err := g.Finish(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("finish = %v, want ErrPending", err)
	}
	e.lock.Unlock()
	report, err := e.j.Recover(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if e.content(bin) != sha("old") {
		t.Fatalf("bin entry %q does not hold the old file", bin)
	}
	if _, ok := e.ffs.Tree()["/library/M/old.mkv"]; ok {
		t.Fatal("the retired file was put back")
	}
}

func TestARetriedRecycleKeepsTheIdentityOfItsPublishedCopy(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	g, bin := recycleOld(t, e)
	hold := opOfKind(t, e.st, "retire").HoldPath
	// Every rename out of the hold fails with EXDEV, even onto an occupied
	// target, as Linux checks mounts first.
	e.fs.armAlways("exdev", hold)
	// The copy is published, but the hold is not removed.
	e.fs.arm("remove", hold)
	if _, err := g.Finish(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("finish = %v, want ErrPending", err)
	}
	if e.content(bin) != sha("old") {
		t.Fatalf("bin entry %q does not hold the copy", bin)
	}
	// The retry removes the hold, then its directory cleanup fails.
	e.fs.arm("remove", filepath.Dir(hold))
	e.lock.Unlock()
	if _, err := e.j.Recover(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("recover = %v, want ErrPending", err)
	}
	report, err := e.j.Recover(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("final recover: %v %+v", err, report.Problems)
	}
	if got := opOfKind(t, e.st, "retire").Status; got != "done" {
		t.Fatalf("retire op %s, want done: its first copy is intact in the bin", got)
	}
	if e.content(bin) != sha("old") {
		t.Fatal("the recycled copy changed")
	}
}

func TestARecycleCopyRecoveryCouldNotReadIsRefusedAndTheFileRestored(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	bin := e.path("recycle")
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	src := e.write("downloads/new.mkv", "new")
	old := e.write("library/M/old.mkv", "old")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, e.path("library/M/new.mkv"), fsjournal.PlaceCopy)
	g.Retire(old, e.path("library/M/new.mkv"), fsjournal.RecycleTo(bin))
	e.applyAndCommit(g)
	hold := opOfKind(t, e.st, "retire").HoldPath
	f.armAlways("exdev-into", bin)
	// Once open for copying, the held file's mode leaves its owner, the
	// service, unable to read it: a copy with that mode could not be
	// verified by a later recovery.
	f.arm("revoke", hold)
	t.Cleanup(func() { _ = os.Chmod(old, 0o644); _ = os.Chmod(hold, 0o644) })
	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !problemsAt(report, old) || opOfKind(t, e.st, "retire").Status != "aborted" {
		t.Fatalf("problems %+v, op %s: want the recycle refused", report.Problems, opOfKind(t, e.st, "retire").Status)
	}
	// The revoke reaches the open the copy reads from. Linux then checks
	// the copy's metadata through the open descriptors and refuses at the
	// read-back; Darwin already refuses to list the source's extended
	// attributes once its mode denies reading.
	want := "could not be read back"
	if runtime.GOOS == "darwin" {
		want = "list source extended attributes"
	}
	if reason := report.Problems[0].Reason; !strings.Contains(reason, want) {
		t.Fatalf("refusal %q: want it to contain %q", reason, want)
	}
	if _, err := os.Lstat(old); err != nil {
		t.Fatalf("the refused file was not restored: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(bin, "library", "M")); len(entries) != 0 {
		t.Fatalf("an unreadable copy was published in the bin: %v", entries)
	}
	assertMissing(t, opOfKind(t, e.st, "retire").RecycleTo)
}

func TestFinishKeepsAMovedSourceItCannotReadAfterItWasCopied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	src := e.write("downloads/movie.mkv", "release")
	dst := e.path("library/M/M.mkv")
	// The library is on another filesystem, so the move copies.
	f.armAlways("exdev-into", e.path("library"))
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, dst, fsjournal.PlaceLink)
	g.RemoveSource(src, dst)
	e.applyAndCommit(g)
	if err := os.Chmod(src, 0); err != nil {
		t.Fatal(err)
	}
	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !problemsAt(report, src) {
		t.Fatalf("problems = %+v, want the unreadable source kept", report.Problems)
	}
	if err := os.Chmod(src, 0o644); err != nil {
		t.Fatal(err)
	}
	assertContent(t, src, "release")
	assertContent(t, dst, "release")
}

// intendMakeDirThenStage records a make_dir of library/M, then puts a
// directory at its staging name as a crash after the op's Mkdir and before
// the record of its identity leaves it, and returns the staging name.
func intendMakeDirThenStage(t *testing.T, e *realEnv) (dst, stage string) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(e.path("library"), 0o750); err != nil {
		t.Fatal(err)
	}
	dst = e.path("library/M")
	g := e.begin()
	g.MakeDir(dst)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	stage = fsjournal.OpTempPath(dst, opOfKind(t, e.st, "make_dir").ID)
	if err := os.Mkdir(stage, 0o750); err != nil {
		t.Fatal(err)
	}
	e.lock.Unlock()
	return dst, stage
}

func TestRecoveryRemovesAnEmptyStagingDirectoryAbsentAtIntend(t *testing.T) {
	e := newRealEnv(t)
	dst, stage := intendMakeDirThenStage(t, e)
	report, err := e.j.Recover(context.Background())
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if len(report.Problems) != 0 {
		t.Fatalf("problems = %+v", report.Problems)
	}
	assertMissing(t, stage)
	assertMissing(t, dst)
}

func TestRecoveryKeepsANonEmptyStagingDirectoryAbsentAtIntend(t *testing.T) {
	e := newRealEnv(t)
	dst, stage := intendMakeDirThenStage(t, e)
	inside := filepath.Join(stage, "someone.mkv")
	if err := os.WriteFile(inside, []byte("someone"), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err := e.j.Recover(context.Background())
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if !problemsAt(report, dst) {
		t.Fatalf("problems = %+v, want the staging directory kept", report.Problems)
	}
	assertContent(t, inside, "someone")
	assertMissing(t, dst)
}

func TestIntendRefusesAMakeDirWhoseStagingNameIsTaken(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	if err := os.MkdirAll(e.path("library"), 0o750); err != nil {
		t.Fatal(err)
	}
	dst := e.path("library/M")
	var next int64
	if err := e.st.ReaderDB().QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) + 1 FROM file_ops`).Scan(&next); err != nil {
		t.Fatal(err)
	}
	stage := fsjournal.OpTempPath(dst, next)
	if err := os.Mkdir(stage, 0o750); err != nil {
		t.Fatal(err)
	}
	g := e.begin()
	g.MakeDir(dst)
	if err := g.Intend(ctx); err == nil {
		t.Fatal("recorded a make_dir whose staging name was already taken")
	}
	_, _ = g.Close(ctx)
	if ops := fileOps(t, e.st); len(ops) != 0 {
		t.Fatalf("recorded %d ops", len(ops))
	}
	if info, err := os.Stat(stage); err != nil || !info.IsDir() {
		t.Fatalf("directory at the staging name: %v", err)
	}
	assertMissing(t, dst)
}

func TestApplyDoesNotAdoptADirectoryAtAMakeDirsStagingNameItNeverMade(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	if err := os.MkdirAll(e.path("library"), 0o750); err != nil {
		t.Fatal(err)
	}
	dst := e.path("library/M")
	g := e.begin()
	g.MakeDir(dst)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	stage := fsjournal.OpTempPath(dst, opOfKind(t, e.st, "make_dir").ID)
	if err := os.Mkdir(stage, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err == nil {
		t.Fatal("applied by publishing a directory the op did not make")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// It was not there at Intend and holds nothing: rolling back removes it.
	assertMissing(t, stage)
	assertMissing(t, dst)
}

// A file at the name a recycle copy across filesystems stages under that
// the op never recorded, such as the empty temp a crash between creating
// it and recording its identity leaves, or one someone else put there, is
// not the op's own: the retire stages its copy under a fresh name, leaves
// that file as it is and still recycles the old file.
func TestARecycleCopyStagesBesideAFileAlreadyAtItsStagingName(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"left by a crash before it was recorded", ""},
		{"someone else's", "someone else's"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFaultEnv(t)
			ctx := context.Background()
			g, bin := recycleOld(t, e)
			e.fs.armAlways("exdev-into", "/library/.recycle")
			tmp := fsjournal.OpTempPath(bin, opOfKind(t, e.st, "retire").ID)
			if err := e.ffs.Mkdir(filepath.Dir(bin), 0o755); err != nil {
				t.Fatal(err)
			}
			w, err := e.ffs.CreateExcl(tmp, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(tc.content)); err != nil {
				t.Fatal(err)
			}
			_ = w.Close()
			if _, err := g.Finish(ctx); err != nil {
				t.Fatalf("finish: %v", err)
			}
			if f, ok := e.ffs.Tree()[tmp]; !ok || f.Content != sha(tc.content) {
				t.Fatalf("the file at the staging name %q was removed or changed", tmp)
			}
			if e.content(bin) != sha("old") {
				t.Fatalf("bin entry %q does not hold the old file", bin)
			}
			if _, ok := e.ffs.Tree()["/library/M/old.mkv"]; ok {
				t.Fatal("the retired file was put back")
			}
			e.lock.Unlock()
			if report, err := e.j.Recover(ctx); err != nil || len(report.Problems) != 0 {
				t.Fatalf("recover: %v %+v", err, report.Problems)
			}
		})
	}
}
