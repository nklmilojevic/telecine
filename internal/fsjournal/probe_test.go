package fsjournal_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
)

// intendRecycle records a group that retires /library/M/old.mkv into the
// bin at /library/.recycle, making dirs first, and returns the group and
// the retire op's id and recycle target.
func intendRecycle(t *testing.T, e *faultEnv, dirs ...string) (*fsjournal.Group, int64, string) {
	t.Helper()
	e.ffs.WriteFile("/downloads/new.mkv", []byte("new"))
	e.ffs.WriteFile("/library/M/old.mkv", []byte("old"))
	e.ffs.WriteFile("/library/.recycle/.keep", nil)
	g := e.begin()
	for _, d := range dirs {
		g.MakeDir(d)
	}
	g.Place("/downloads/new.mkv", "/library/M/new.mkv", fsjournal.PlaceCopy)
	g.Retire("/library/M/old.mkv", "/library/M/new.mkv", fsjournal.RecycleTo("/library/.recycle"))
	if err := g.Intend(context.Background()); err != nil {
		t.Fatal(err)
	}
	op := opOfKind(t, e.st, "retire")
	return g, op.ID, op.RecycleTo
}

func noProbes(t *testing.T, e *faultEnv) {
	t.Helper()
	for path := range e.ffs.Tree() {
		if strings.Contains(path, ".telecine-recycle-probe-") {
			t.Fatalf("probe %q was left behind", path)
		}
	}
}

func TestTheRecycleProbeNeverMovesTheFileIntoTheBin(t *testing.T) {
	for _, crossDevice := range []bool{false, true} {
		t.Run(map[bool]string{false: "rename", true: "copy"}[crossDevice], func(t *testing.T) {
			e := newFaultEnv(t)
			ctx := context.Background()
			if crossDevice {
				e.fs.armAlways("exdev-into", "/library/.recycle")
			}
			g, _, _ := intendRecycle(t, e)
			if err := g.Apply(ctx); err != nil {
				t.Fatal(err)
			}
			for _, p := range e.fs.movedPaths() {
				if p == "/library/M/old.mkv" {
					t.Fatalf("Apply linked or renamed the file to recycle before the commit: %v", e.fs.movedPaths())
				}
			}
			noProbes(t, e)
			if _, err := g.Close(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestApplyFailsWhenTheRecycleBinIsReadOnly(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	g, _, _ := intendRecycle(t, e)
	e.fs.armAlways("erofs", "/library/.recycle")
	if err := g.Apply(ctx); err == nil {
		t.Fatal("Apply accepted a recycle into a read-only bin")
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	if e.content("/library/M/old.mkv") != sha("old") {
		t.Fatal("the file to recycle was not left in place")
	}
	noProbes(t, e)
}

func TestApplyFailsWhenTheRecycleBinCannotBeWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	old := e.write("library/M/old.mkv", "old")
	g := e.begin()
	g.Remove(old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o550); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bin, 0o750) })
	if err := g.Apply(ctx); err == nil {
		t.Fatal("Apply accepted a recycle into a bin the service cannot write")
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	assertContent(t, old, "old")
	if entries, err := os.ReadDir(filepath.Dir(old)); err != nil || len(entries) != 1 {
		t.Fatalf("library entries %v (%v), want only the file", entries, err)
	}
}

func TestRollbackRemovesAProbeBeforeTheBinDirectoryItsGroupMade(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	made := "/library/.recycle/M"
	g, id, target := intendRecycle(t, e, made)
	if filepath.Dir(target) != made {
		t.Fatalf("recycle target %q is not in %q", target, made)
	}
	e.fs.arm("remove", fsjournal.RecycleProbePath(made, id))
	if err := g.Apply(ctx); err == nil {
		t.Fatal("Apply ignored the failed probe removal")
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	if _, ok := e.ffs.Tree()[made]; ok {
		t.Fatalf("rollback kept %q", made)
	}
	noProbes(t, e)
}

func TestAProbeRemovalWhoseSyncFailedIsMadeDurableBeforeTheGroupCloses(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	g, id, target := intendRecycle(t, e)
	dir := filepath.Dir(target)
	for dir != "/library/.recycle" {
		dir = filepath.Dir(dir)
	}
	e.fs.arm("remove", fsjournal.RecycleProbePath(dir, id))
	if err := g.Apply(ctx); err == nil {
		t.Fatal("Apply ignored the failed probe removal")
	}
	// The leftover probe is durable, as after a crash once its directory
	// was synced.
	if err := e.ffs.SyncDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.ffs.Tree()[fsjournal.RecycleProbePath(dir, id)]; !ok {
		t.Fatal("no probe was left to remove")
	}
	e.fs.arm("syncdir", dir)
	if _, err := g.Close(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("close = %v, want ErrPending", err)
	}
	e.lock.Unlock()
	if report, err := e.j.Recover(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover: %v %+v", err, report.Problems)
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); strings.Contains(got, "intent") {
		t.Fatalf("ops = %s, want the group closed", got)
	}
	e.ffs.Crash()
	noProbes(t, e)
}

func TestAFileAtTheProbeNameIsLeftAlone(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	g, id, _ := intendRecycle(t, e)
	taken := fsjournal.RecycleProbePath("/library/.recycle", id)
	e.ffs.WriteFile(taken, []byte("someone else's"))
	if err := g.Apply(ctx); err == nil {
		t.Fatal("Apply accepted a probe name it could not take")
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if e.content(taken) != sha("someone else's") {
		t.Fatalf("the file at %q was removed", taken)
	}
	if e.content("/library/M/old.mkv") != sha("old") {
		t.Fatal("the file to recycle was not left in place")
	}
}

func TestRollbackDoesNotFlushABinDirectoryTheProbeNeverEntered(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	old := e.write("library/M/old.mkv", "old")
	g := e.begin()
	g.Remove(old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	target := opOfKind(t, e.st, "remove").RecycleTo
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		t.Fatal(err)
	}
	// The bin can be searched and written but not listed or opened; the
	// directory the probe enters is readable.
	if err := os.Chmod(bin, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bin, 0o750) })
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	assertContent(t, old, "old")
	if entries, err := os.ReadDir(filepath.Dir(target)); err != nil || len(entries) != 0 {
		t.Fatalf("bin entries %v (%v), want none", entries, err)
	}
}

func TestRollbackDoesNotFlushASourceDirectoryTheProbeNeverEntered(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	old := e.write("library/M/old.mkv", "old")
	g := e.begin()
	g.Remove(old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	// The file's directory can be searched and written but not opened, and
	// the group stops before any probe is made.
	if err := os.Chmod(filepath.Dir(old), 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(old), 0o750) })
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	if err := os.Chmod(filepath.Dir(old), 0o750); err != nil {
		t.Fatal(err)
	}
	assertContent(t, old, "old")
}

// A recycle within one filesystem flushes the file it renamed into the bin,
// which needs it opened: one the service may rename but not read fails
// Apply, rather than stranding the op after the commit.
func TestApplyRefusesARecycleWithinTheFilesystemOfAFileItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	old := e.write("library/M/old.mkv", "old")
	g := e.begin()
	g.Remove(old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(old, 0o200); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(old, 0o640) })
	if err := g.Apply(ctx); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("Apply = %v, want a refusal naming the unreadable file", err)
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	if err := os.Chmod(old, 0o640); err != nil {
		t.Fatal(err)
	}
	assertContent(t, old, "old")
}

// A group that closes before Apply made any probe tolerates a bin it cannot
// open: the flush of the directory a probe would have entered fails, and
// would otherwise hold the rollback open.
func TestRollbackBeforeAnyProbeToleratesABinItCannotOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	old := e.write("library/M/old.mkv", "old")
	g := e.begin()
	g.Remove(old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bin, 0o750) })
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	assertContent(t, old, "old")
}

// A bin directory the service cannot flush would leave a probe made there,
// and the recycle itself, without a durable entry: Apply refuses before
// making one, and the group closes.
func TestApplyRefusesARecycleIntoABinItCannotFlush(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	old := e.write("library/M/old.mkv", "old")
	var probes []string
	fsys := hookfs.New(func(op, from, to string) error {
		if strings.Contains(from, ".telecine-recycle-probe-") || strings.Contains(to, ".telecine-recycle-probe-") {
			probes = append(probes, op+" "+from)
		}
		return nil
	})
	g := beginWith(e, fsjournal.New(e.st, fsys, fsjournal.WithRoots(e.root)))
	g.Remove(old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bin, 0o750) })
	if err := g.Apply(ctx); err == nil || !strings.Contains(err.Error(), "cannot be flushed") {
		t.Fatalf("Apply = %v, want a refusal of a bin it cannot flush", err)
	}
	for _, p := range probes {
		if strings.HasPrefix(p, "create ") || strings.HasPrefix(p, "rename ") || strings.HasPrefix(p, "link ") {
			t.Fatalf("Apply made a probe before refusing the bin: %v", probes)
		}
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	if err := os.Chmod(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	assertContent(t, old, "old")
	if entries, err := os.ReadDir(bin); err != nil || len(entries) != 0 {
		t.Fatalf("bin entries %v (%v), want none", entries, err)
	}
}

var errFileSync = errors.New("injected file sync failure")

// fileSyncFails fails Sync of the open files named path.
type fileSyncFails struct {
	fsjournal.FS
	path string
}

type fileSyncFailsDir struct {
	fsjournal.Dir
	path string
}

type fileSyncFailsFile struct{ fsjournal.File }

func (f fileSyncFails) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return fileSyncFailsDir{Dir: d, path: f.path}, nil
}

func unwrapSyncFails(d fsjournal.Dir) fsjournal.Dir {
	if w, ok := d.(fileSyncFailsDir); ok {
		return w.Dir
	}
	return d
}

func (d fileSyncFailsDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return fileSyncFailsDir{Dir: next, path: d.path}, nil
}

func (d fileSyncFailsDir) Open(name string) (fsjournal.File, error) {
	f, err := d.Dir.Open(name)
	if err != nil || filepath.Join(d.Name(), name) != d.path {
		return f, err
	}
	return fileSyncFailsFile{File: f}, nil
}

func (d fileSyncFailsDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Link(oldName, unwrapSyncFails(newDir), newName)
}

func (d fileSyncFailsDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, unwrapSyncFails(newDir), newName)
}

func (d fileSyncFailsDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.RenameNoReplace(oldName, unwrapSyncFails(newDir), newName)
}

func (fileSyncFailsFile) Sync() error { return errFileSync }

// A recycle within one filesystem flushes the file it renamed into the
// bin. One whose flush fails fails Apply, so the group rolls back rather
// than stranding the op after the commit.
func TestApplyRefusesARecycleWithinTheFilesystemOfAFileItCannotFlush(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	old := e.write("library/M/old.mkv", "old")
	j := fsjournal.New(e.st, fileSyncFails{FS: fsjournal.OS{}, path: old}, fsjournal.WithRoots(e.root))
	g := beginWith(e, j)
	g.Remove(old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); !errors.Is(err, errFileSync) {
		t.Fatalf("Apply = %v, want the failed flush of the file to recycle", err)
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	assertContent(t, old, "old")
	if got := statusesOf(fileOps(t, e.st)); len(got) != 1 || got[0] != "remove:aborted" {
		t.Fatalf("ops = %v, want the remove aborted", got)
	}
}

// A rollback of a group's temp publication cut short after the rename back
// or at the temp's unlink is finished by a later Settle, which sweeps no
// temps itself: the replayed undo removes the temp, and the removal is
// durable.
func TestASettleFinishesTheRemovalOfAnUnpublishedGroupTemp(t *testing.T) {
	for _, fault := range []string{"syncdir", "remove"} {
		t.Run(fault, func(t *testing.T) {
			e := newFaultEnv(t)
			ctx := context.Background()
			dir := "/library/M"
			e.ffs.WriteFile(dir+"/M.en.srt", []byte("old"))
			g := e.begin()
			f, tmp, err := g.CreateTemp(dir, "M.en.srt")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write([]byte("new")); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(f.Sync(), f.Close()); err != nil {
				t.Fatal(err)
			}
			if err := e.ffs.SyncDir(dir); err != nil {
				t.Fatal(err)
			}
			g.Rename(tmp, dir+"/M.en.srt")
			g.Retire(dir+"/M.en.srt", dir+"/M.en.srt")
			if err := g.Intend(ctx); err != nil {
				t.Fatal(err)
			}
			if err := g.Apply(ctx); err != nil {
				t.Fatal(err)
			}
			target := dir
			if fault == "remove" {
				target = tmp
			}
			e.fs.arm(fault, target)
			if _, err := g.Close(ctx); !errors.Is(err, fsjournal.ErrPending) {
				t.Fatalf("close = %v, want the rollback left pending", err)
			}
			if report, err := e.j.Settle(ctx, e.lock); err != nil || len(report.Problems) != 0 {
				t.Fatalf("settle: %v %+v", err, report.Problems)
			}
			if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); strings.Contains(got, "intent") || strings.Contains(got, "applied") {
				t.Fatalf("ops = %s, want the group closed", got)
			}
			e.ffs.Crash()
			if _, ok := e.ffs.Tree()[tmp]; ok {
				t.Fatalf("the temp %q survived the settled rollback", tmp)
			}
			if e.content(dir+"/M.en.srt") != sha("old") {
				t.Fatal("the old subtitle is not back")
			}
		})
	}
}
