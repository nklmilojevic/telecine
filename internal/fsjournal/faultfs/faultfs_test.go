package faultfs_test

import (
	"errors"
	"io/fs"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
)

func has(f *faultfs.FS, path string) bool {
	_, ok := f.Tree()[path]
	return ok
}

func TestCrashDropsEntriesOfUnsyncedDirectories(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/.keep", nil)
	f.WriteFile("/b/.keep", nil)
	for _, p := range []string{"/a/kept", "/b/lost"} {
		h, err := f.CreateExcl(p, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := h.Sync(); err != nil {
			t.Fatal(err)
		}
		_ = h.Close()
	}
	if err := f.SyncDir("/a"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if !has(f, "/a/kept") || has(f, "/b/lost") {
		t.Fatalf("tree after crash = %v", f.Tree())
	}
	if data, err := f.ReadFile("/a/kept"); err != nil || string(data) != "x" {
		t.Fatalf("synced bytes after crash = %q, %v", data, err)
	}
}

func TestCrashDropsUnsyncedFileData(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	h, err := f.CreateExcl("/d/f", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/d"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	data, err := f.ReadFile("/d/f")
	if err != nil || len(data) != 0 {
		t.Fatalf("unsynced data survived: %q %v", data, err)
	}
}

func TestAModeChangeIsDurableOnlyOnceTheFileIsSynced(t *testing.T) {
	for _, synced := range []bool{false, true} {
		f := faultfs.New()
		f.WriteFile("/d/f", []byte("data"))
		h, err := f.Open("/d/f")
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Chmod(0o600); err != nil {
			t.Fatal(err)
		}
		if synced {
			if err := h.Sync(); err != nil {
				t.Fatal(err)
			}
		}
		f.Crash()
		info, err := f.Lstat("/d/f")
		if err != nil {
			t.Fatal(err)
		}
		want := fs.FileMode(0o644)
		if synced {
			want = 0o600
		}
		if info.Mode().Perm() != want {
			t.Fatalf("synced=%v: mode after crash = %v, want %v", synced, info.Mode().Perm(), want)
		}
	}
}

func TestRenameIsDurableOnceEitherDirectoryIsSynced(t *testing.T) {
	for _, tc := range []struct {
		name string
		sync string
		want string
	}{
		{"source synced", "/a", "/b/x"},
		{"destination synced", "/b", "/b/x"},
		{"nothing synced", "", "/a/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := faultfs.New()
			f.WriteFile("/a/x", []byte("x"))
			f.WriteFile("/b/.keep", nil)
			if err := f.RenameNoReplace("/a/x", "/b/x"); err != nil {
				t.Fatal(err)
			}
			if tc.sync != "" {
				if err := f.SyncDir(tc.sync); err != nil {
					t.Fatal(err)
				}
			}
			f.Crash()
			for _, p := range []string{"/a/x", "/b/x"} {
				if has(f, p) != (p == tc.want) {
					t.Fatalf("after crash %s exists=%v, want only %s: %v", p, has(f, p), tc.want, f.Tree())
				}
			}
		})
	}
}

func TestSyncingTheLastHopOfTwoRenamesKeepsOnlyTheFinalName(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/x/file", []byte("x"))
	f.WriteFile("/b/.keep", nil)
	f.WriteFile("/c/.keep", nil)
	if err := f.RenameNoReplace("/a/x", "/b/x"); err != nil {
		t.Fatal(err)
	}
	if err := f.RenameNoReplace("/b/x", "/c/x"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/c"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if has(f, "/a/x") || has(f, "/b/x") || !has(f, "/c/x/file") {
		t.Fatalf("tree after crash = %v", f.Tree())
	}
}

func TestRenameRefusesRootAndMovesIntoItsOwnSubtree(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/b/file", []byte("x"))
	before := f.Tree()
	if err := f.RenameNoReplace("/", "/z"); err == nil {
		t.Fatal("renamed the root")
	}
	if err := f.RenameNoReplace("/a", "/a/c"); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("rename into own subtree = %v", err)
	}
	if err := f.RenameNoReplace("/a", "/a/b/c"); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("rename into own descendant = %v", err)
	}
	if after := f.Tree(); len(after) != len(before) || !has(f, "/a/b/file") {
		t.Fatalf("refused renames changed the tree: %v", after)
	}
}

func TestClosedAndPreCrashHandlesAreUnusable(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	w, err := f.CreateExcl("/d/f", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/d"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := w.Sync(); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("sync of a closed handle = %v", err)
	}
	if _, err := w.Stat(); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("stat of a closed handle = %v", err)
	}
	r, err := f.Open("/d/f")
	if err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if _, err := r.Read(make([]byte, 4)); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("read through a pre-crash handle = %v, want fs.ErrClosed", err)
	}
	fresh, err := f.Open("/d/f")
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := fresh.Read(make([]byte, 4)); n != 0 {
		t.Fatalf("unsynced bytes survived: read %d", n)
	}
}

func TestLinksAndRenamesAcrossMountsFailWithEXDEV(t *testing.T) {
	f := faultfs.New("/downloads")
	f.WriteFile("/downloads/x", []byte("x"))
	f.WriteFile("/library/.keep", nil)
	if err := f.Link("/downloads/x", "/library/x"); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("link = %v", err)
	}
	if err := f.RenameNoReplace("/downloads/x", "/library/x"); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("rename = %v", err)
	}
	if err := f.Link("/downloads/x", "/downloads/y"); err != nil {
		t.Fatal(err)
	}
	if err := f.RenameNoReplace("/downloads/y", "/downloads/x"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("rename onto existing = %v", err)
	}
	ix, _ := f.Lstat("/downloads/x")
	iy, _ := f.Lstat("/downloads/y")
	if f.SysID(ix) == "" || f.SysID(ix) != f.SysID(iy) {
		t.Fatal("hard links do not share an identity")
	}
}

func TestFailAtCrashesAtTheChosenStepAndAfter(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	f.FailAt(2)
	if err := f.Mkdir("/d/one", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Mkdir("/d/two", 0o755); !errors.Is(err, faultfs.ErrCrashed) {
		t.Fatalf("step 2 = %v", err)
	}
	if _, err := f.Lstat("/d"); !errors.Is(err, faultfs.ErrCrashed) {
		t.Fatalf("read after crash = %v", err)
	}
	if err := f.Step(); !errors.Is(err, faultfs.ErrCrashed) || !f.Crashed() || f.Steps() != 2 {
		t.Fatalf("after crash: %v crashed=%v steps=%d", err, f.Crashed(), f.Steps())
	}
	// The crashing step stops before it changes anything.
	if !has(f, "/d/one") || has(f, "/d/two") {
		t.Fatalf("live tree at the crash = %v", f.Tree())
	}
	f.Crash()
	if f.Crashed() || has(f, "/d/one") || has(f, "/d/two") {
		t.Fatalf("after restart: crashed=%v tree=%v", f.Crashed(), f.Tree())
	}
	if err := f.Remove("/d"); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("remove non-empty dir = %v", err)
	}
	entries, err := f.ReadDir("/d")
	if err != nil || len(entries) != 1 || entries[0].Name() != ".keep" {
		t.Fatalf("readdir = %v %v", entries, err)
	}
}

func TestARootMountCoversEveryPath(t *testing.T) {
	f := faultfs.New("/")
	f.WriteFile("/a/x", []byte("x"))
	root, err := f.Lstat("/")
	if err != nil {
		t.Fatal(err)
	}
	file, err := f.Lstat("/a/x")
	if err != nil {
		t.Fatal(err)
	}
	plain := faultfs.New()
	unmounted, err := plain.Lstat("/")
	if err != nil {
		t.Fatal(err)
	}
	if f.SysID(root) == "" || f.SysID(file) == "" || plain.SysID(unmounted) == "" {
		t.Fatalf("empty identities: %q %q %q", f.SysID(root), f.SysID(file), plain.SysID(unmounted))
	}
	dev := func(id string) string { return strings.SplitN(id, ":", 2)[0] }
	if dev(f.SysID(root)) == dev(plain.SysID(unmounted)) {
		t.Fatalf("a mount at / left the root on the default device %s", f.SysID(root))
	}
	if dev(f.SysID(root)) != dev(f.SysID(file)) {
		t.Fatalf("/ is device %s but /a/x is device %s", f.SysID(root), f.SysID(file))
	}
}

func TestOpenHandlesReadTheInodesCurrentData(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	w, err := f.CreateExcl("/d/f", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("ab")); err != nil {
		t.Fatal(err)
	}
	r, err := f.Open("/d/f")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("cd")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 8)
	n, _ := r.Read(got)
	if string(got[:n]) != "abcd" {
		t.Fatalf("read %q through a handle opened before the append", got[:n])
	}
}

func TestRenamingADirectoryOntoItselfReportsExist(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/x", []byte("x"))
	if err := f.RenameNoReplace("/a", "/a"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("rename onto itself = %v", err)
	}
}

func TestADurableRemovalKeepsTheMovesThatEmptiedTheDirectory(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/x", []byte("x"))
	f.WriteFile("/b/.keep", nil)
	if err := f.RenameNoReplace("/a/x", "/b/x"); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("/a"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if has(f, "/a") || !has(f, "/b/x") {
		t.Fatalf("file lost: %v", f.Tree())
	}
}

func TestCloseRefusesCrashedAndPreRestartHandles(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/f", []byte("x"))
	a, err := f.Open("/d/f")
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Open("/d/f")
	if err != nil {
		t.Fatal(err)
	}
	f.FailAt(1)
	_ = f.Step()
	if err := a.Close(); err == nil {
		t.Fatal("closed a handle on a crashed FS")
	}
	f.Crash()
	if err := b.Close(); err == nil {
		t.Fatal("closed a handle from before the restart")
	}
}

func TestWriteFileStaysDurableOverAPendingCreation(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	w, err := f.CreateExcl("/d/f", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	f.WriteFile("/d/f", []byte("fixture"))
	f.Crash()
	if data, err := f.ReadFile("/d/f"); err != nil || string(data) != "fixture" {
		t.Fatalf("fixture after crash = %q, %v", data, err)
	}
}

func TestSyncingAMovedDirectoryDoesNotPersistItsMove(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/sub/x", []byte("x"))
	f.WriteFile("/b/.keep", nil)
	if err := f.RenameNoReplace("/a/sub", "/b/sub"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/b/sub"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if has(f, "/b/sub") || !has(f, "/a/sub/x") {
		t.Fatalf("a move survived without syncing either parent: %v", f.Tree())
	}
}

func TestAMountStaysOneDeviceWhenItsAncestorMoves(t *testing.T) {
	f := faultfs.New("/a/mount")
	f.WriteFile("/a/mount/x", []byte("x"))
	if err := f.RenameNoReplace("/a", "/b"); err != nil {
		t.Fatal(err)
	}
	if err := f.Link("/b/mount/x", "/b/mount/y"); err != nil {
		t.Fatalf("link inside a moved mount = %v", err)
	}
	if err := f.Link("/b/mount/x", "/b/z"); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("link out of a moved mount = %v, want EXDEV", err)
	}
	// A directory made at the mount's old path is not that mount.
	if err := f.Mkdir("/a", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Mkdir("/a/mount", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Link("/b/mount/x", "/a/mount/x"); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("link from the moved mount into a new directory at its old path = %v, want EXDEV", err)
	}
}

func TestDirHandlesFollowTheirDirectoryAndDieWithACrash(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/x", []byte("x"))
	f.WriteFile("/b/.keep", nil)
	d, err := f.OpenDir("/", "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RenameNoReplace("/a", "/b/a"); err != nil {
		t.Fatal(err)
	}
	b, err := f.OpenDir("/b", ".")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.RenameNoReplace("x", b, "y"); err != nil {
		t.Fatalf("rename through a handle of a moved directory: %v", err)
	}
	if err := b.Sync(); err != nil {
		t.Fatal(err)
	}
	if !has(f, "/b/y") || has(f, "/b/a/x") {
		t.Fatalf("tree = %v", f.Tree())
	}
	if _, err := d.Lstat("x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("lstat of a moved entry = %v", err)
	}
	if err := d.Remove("../y"); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("remove with a path = %v", err)
	}
	f.Crash()
	if !has(f, "/b/y") || !has(f, "/b/a") || has(f, "/a") || has(f, "/b/a/x") {
		t.Fatalf("tree after crash = %v", f.Tree())
	}
	if _, err := d.Lstat("."); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("handle from before the crash = %v", err)
	}
	if err := d.Close(); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closing a handle from before the restart = %v", err)
	}
}

func TestRenameIntoItsOwnSubtreeIsRefusedThroughAMovedHandle(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/inner/x", []byte("x"))
	f.WriteFile("/b/.keep", nil)
	inner, err := f.OpenDir("/", "a/inner")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RenameNoReplace("/a", "/b/a"); err != nil {
		t.Fatal(err)
	}
	b, err := f.OpenDir("/", "b")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.RenameNoReplace("a", inner, "loop"); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("rename into its own subtree = %v", err)
	}
	if !has(f, "/b/a/inner/x") {
		t.Fatalf("tree = %v", f.Tree())
	}
}

func TestPlainRenameReplacesLikeTheOS(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/src/x", []byte("x"))
	f.WriteFile("/d/full/y", []byte("y"))
	if err := f.Mkdir("/d/empty", 0o755); err != nil {
		t.Fatal(err)
	}
	f.WriteFile("/d/a", []byte("a"))
	if err := f.Link("/d/a", "/d/b"); err != nil {
		t.Fatal(err)
	}
	d, err := f.OpenDir("/", "d")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Rename("src", d, "full"); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("rename onto a full directory = %v", err)
	}
	if err := d.Rename("a", d, "empty"); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("rename of a file onto a directory = %v", err)
	}
	if err := d.Rename("src", d, "empty"); err != nil {
		t.Fatalf("rename onto an empty directory: %v", err)
	}
	if err := d.Rename("a", d, "b"); err != nil {
		t.Fatalf("rename between two names of one file: %v", err)
	}
	if !has(f, "/d/empty/x") || has(f, "/d/src") || !has(f, "/d/a") || !has(f, "/d/b") {
		t.Fatalf("tree = %v", f.Tree())
	}
}

func TestPathCallsReportTheSameFailureAsBefore(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/file", nil)
	if err := f.Link("/d/missing", "/d/file/x"); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("link of a missing source = %v, want ENOENT", err)
	}
	// Rename resolves both parents before it looks for the source.
	if err := f.RenameNoReplace("/d/missing", "/d/file/x"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("rename of a missing source through a file = %v, want ENOTDIR", err)
	}
	if err := f.RenameNoReplace("/d/missing", "/d/x"); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("rename of a missing source = %v, want ENOENT", err)
	}
	f.NoRenameNoReplace = true
	f.WriteFile("/d/a", nil)
	if err := f.RenameNoReplace("/d/a", "/nowhere/a"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("unsupported rename = %v, want ErrUnsupported", err)
	}
}

func TestOpenDirStaysBelowItsRoot(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/root/in/.keep", nil)
	f.WriteFile("/sibling/.keep", nil)
	for _, rel := range []string{"../sibling", "in/../../sibling"} {
		if _, err := f.OpenDir("/root", rel); err == nil {
			t.Fatalf("opened %q below /root", rel)
		}
	}
	if _, err := f.OpenDir("/root", "in"); err != nil {
		t.Fatal(err)
	}
}

func TestDevicesFollowWhereAMovedDirectoryIsNow(t *testing.T) {
	f := faultfs.New("/a/m")
	f.WriteFile("/a/x", []byte("x"))
	a, err := f.OpenDir("/", "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RenameNoReplace("/a", "/b"); err != nil {
		t.Fatal(err)
	}
	if err := a.Mkdir("m", 0o755); err != nil {
		t.Fatal(err)
	}
	// The new directory is /b/m, not the mount configured at /a/m, so it
	// moves within its device.
	if err := f.RenameNoReplace("/b/m", "/b/n"); err != nil {
		t.Fatalf("rename within one device = %v", err)
	}
}

func TestNothingIsCreatedInAnUnlinkedDirectory(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	if err := f.Mkdir("/d/gone", 0o755); err != nil {
		t.Fatal(err)
	}
	g, err := f.OpenDir("/d", "gone")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("/d/gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.CreateExcl("f", 0o644); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("create in an unlinked directory = %v", err)
	}
	if _, err := g.Lstat("."); err != nil {
		t.Fatalf("the handle no longer describes its directory: %v", err)
	}
}

func TestCloneIsIndependentAndKeepsHardLinks(t *testing.T) {
	f := faultfs.New("/m")
	f.WriteFile("/m/a", []byte("a"))
	if err := f.Link("/m/a", "/m/b"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/m"); err != nil {
		t.Fatal(err)
	}
	c := f.Clone()
	h, err := c.Open("/m/a")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Chmod(0o600); err != nil {
		t.Fatal(err)
	}
	_ = h.Close()
	for fsys, want := range map[*faultfs.FS]fs.FileMode{c: 0o600, f: 0o644} {
		if info, err := fsys.Lstat("/m/b"); err != nil || info.Mode().Perm() != want {
			t.Fatalf("/m/b after a chmod of /m/a in the clone = %v, %v; want %s", info, err, want)
		}
	}
	if err := c.Remove("/m/a"); err != nil {
		t.Fatal(err)
	}
	if !has(f, "/m/a") {
		t.Fatal("removing in the clone changed the original")
	}
	ia, ib := f.Tree()["/m/a"], c.Tree()["/m/b"]
	if ia.Ino != ib.Ino || ia.Content != ib.Content {
		t.Fatalf("clone lost the inode or content: %+v %+v", ia, ib)
	}
	if err := c.Link("/m/b", "/other"); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("clone lost its mounts: %v", err)
	}
	c.FailAt(1)
	if err := c.Mkdir("/m/d", 0o755); !errors.Is(err, faultfs.ErrCrashed) || f.Crashed() {
		t.Fatalf("clone and original share crash state: %v", err)
	}
}

func TestCrashUndoesADirectoryModeChangeUntilTheDirectoryIsSynced(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/synced/unsynced/.keep", nil)
	before, err := f.Lstat("/synced/unsynced")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"/synced", "/synced/unsynced"} {
		if err := f.ChmodDir(d, 0o770|fs.ModeSetgid); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.SyncDir("/synced"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	for d, want := range map[string]fs.FileMode{"/synced": 0o770 | fs.ModeSetgid, "/synced/unsynced": before.Mode() &^ fs.ModeDir} {
		info, err := f.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode() &^ fs.ModeDir; got != want {
			t.Errorf("%s mode after crash = %s, want %s", d, got, want)
		}
	}
}

func TestSyncingAMovedDirectorysNewParentKeepsItsUnsyncedEntriesOut(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/sub/.keep", nil)
	f.WriteFile("/b/.keep", nil)
	h, err := f.CreateExcl("/a/sub/child", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = h.Close()
	if err := f.RenameNoReplace("/a/sub", "/b/sub"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/b"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if !has(f, "/b/sub/.keep") || has(f, "/a/sub") || has(f, "/b/sub/child") {
		t.Fatalf("tree after crash = %v, want the move without the unsynced child", f.Tree())
	}
}

func TestUnreachableFilesAreDroppedAtRestart(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/a", []byte("a"))
	if err := f.Remove("/d/a"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/d"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if n := f.FileCount(); n != 0 {
		t.Fatalf("%d files tracked after restart, want none", n)
	}
	f.WriteFile("/d/b", []byte("b"))
	if err := f.Link("/d/b", "/d/c"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/d"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if n := f.FileCount(); n != 1 {
		t.Fatalf("%d files tracked for one hard-linked file", n)
	}
}

func TestLookupResolvesEachComponentBeforeParentSteps(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/file", nil)
	if _, err := f.CreateExcl("/d/file/../new", 0o644); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("create through a file = %v, want ENOTDIR", err)
	}
	if has(f, "/d/new") {
		t.Fatal("created /d/new through a regular file")
	}
	if _, err := f.Lstat("/d/./x/../file"); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("lstat through a missing directory = %v, want ENOENT", err)
	}
	if info, err := f.Lstat("/d/../d/file"); err != nil || info.Name() != "file" {
		t.Fatalf("lstat through a real parent step = %v, %v", info, err)
	}
}

func TestACreatedFileKeepsItsCreationTimeAcrossACrash(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	h, err := f.CreateExcl("/d/f", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	created, err := h.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Write([]byte("unsynced")); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/d"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	info, err := f.Lstat("/d/f")
	if err != nil || info.Size() != 0 || !info.ModTime().Equal(created.ModTime()) {
		t.Fatalf("file after crash = %v, %v; want empty with mtime %v", info, err, created.ModTime())
	}
}

func TestMountRootsCannotBeRemoved(t *testing.T) {
	f := faultfs.New("/root/mount")
	f.WriteFile("/root/mount/inner/x", nil)
	if err := f.Remove("/root/mount/inner/x"); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveDir("/root/mount/inner"); err != nil {
		t.Fatalf("remove a directory inside a mount = %v", err)
	}
	if err := f.Remove("/root/mount"); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("remove an empty mount root = %v, want EBUSY", err)
	}
	d, err := f.OpenDir("/root", ".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if err := d.RemoveDir("mount"); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("rmdir an empty mount root = %v, want EBUSY", err)
	}
	if !has(f, "/root/mount") {
		t.Fatal("the mount root was removed")
	}
}

func TestUnusableHandlesSpendNoStep(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	h, err := f.CreateExcl("/d/f", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = h.Close()
	f.FailAt(1)
	if _, err := h.Write([]byte("x")); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("write of a closed handle = %v, want fs.ErrClosed", err)
	}
	if err := h.Sync(); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("sync of a closed handle = %v, want fs.ErrClosed", err)
	}
	r, err := f.Open("/d/f")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write([]byte("x")); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("write of a read-only handle = %v, want EBADF", err)
	}
	if f.Steps() != 0 || f.Crashed() {
		t.Fatalf("unusable handles spent steps: %d crashed=%v", f.Steps(), f.Crashed())
	}
	if err := f.Mkdir("/d/x", 0o755); !errors.Is(err, faultfs.ErrCrashed) {
		t.Fatalf("first real mutation = %v, want the crash", err)
	}
}

func TestAnEmptyWriteKeepsTheModificationTime(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	h, err := f.CreateExcl("/d/f", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	before, err := h.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := h.Write(nil); n != 0 || err != nil {
		t.Fatalf("empty write = %d, %v", n, err)
	}
	after, err := h.Stat()
	if err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("mtime after an empty write = %v (%v), want %v", after.ModTime(), err, before.ModTime())
	}
	// It changes nothing, so it is no crash point either: the next real
	// write is.
	f.FailAt(1)
	if n, err := h.Write(nil); n != 0 || err != nil {
		t.Fatalf("empty write with a crash armed = %d, %v; want no step", n, err)
	}
	if _, err := h.Write([]byte("x")); !errors.Is(err, faultfs.ErrCrashed) {
		t.Fatalf("first nonempty write = %v, want the armed crash", err)
	}
}

func TestWriteFileRefusesPathsItCannotCreate(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/file", nil)
	for _, p := range []string{"/", "relative", "/d/file/child", "/d"} {
		func() {
			defer func() {
				r := recover()
				if msg, _ := r.(string); !strings.Contains(msg, "faultfs: fixture path") {
					t.Fatalf("WriteFile(%q) panicked with %v, want a fixture diagnostic", p, r)
				}
			}()
			f.WriteFile(p, nil)
		}()
	}
}

func TestWriteFileKeepsAFixtureReachableThroughAPendingParent(t *testing.T) {
	f := faultfs.New()
	if err := f.Mkdir("/a", 0o755); err != nil {
		t.Fatal(err)
	}
	f.WriteFile("/a/fixture", []byte("payload"))
	f.Crash()
	if data, err := f.ReadFile("/a/fixture"); err != nil || string(data) != "payload" {
		t.Fatalf("fixture after crash = %q, %v", data, err)
	}
}

func TestADurableRenameStaysReachableThroughItsNewParent(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/x", []byte("x"))
	if err := f.Mkdir("/b", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.RenameNoReplace("/a/x", "/b/x"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/a"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if !has(f, "/b/x") || has(f, "/a/x") {
		t.Fatalf("tree after crash = %v, want only /b/x", f.Tree())
	}
}

func TestSyncingANewDirectoryDoesNotPersistItsOwnEntry(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/x", []byte("x"))
	if err := f.Mkdir("/b", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.RenameNoReplace("/a/x", "/b/x"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/b"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if has(f, "/b") {
		t.Fatalf("syncing /b made its own entry durable: %v", f.Tree())
	}
}

func TestChmodDirOfDotChangesTheOpenDirectory(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	d, err := f.OpenDir("/d", ".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if err := d.ChmodDir(".", 0o700); err != nil {
		t.Fatal(err)
	}
	if info, err := f.Lstat("/d"); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("/d after chmod of . = %v, %v", info, err)
	}
	if err := d.ChmodDir("a/b", 0o700); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("chmod of a malformed name = %v, want EINVAL", err)
	}
}

func TestReadAtRefusesANegativeOffset(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/f", []byte("data"))
	h, err := f.Open("/d/f")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := h.ReadAt(make([]byte, 1), -1); n != 0 || !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("ReadAt(-1) = %d, %v; want EINVAL", n, err)
	}
}

func TestSetModTimeKeepsNanosecondsAcrossACrash(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/d/.keep", nil)
	h, err := f.CreateExcl("/d/f", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Unix(1_700_000_123, 456_789_123)
	if err := h.SetModTime(want); err != nil {
		t.Fatal(err)
	}
	if err := h.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/d"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if info, err := f.Lstat("/d/f"); err != nil || !info.ModTime().Equal(want) {
		t.Fatalf("mtime after crash = %v, %v; want %v", info.ModTime(), err, want)
	}
}

func TestAFixtureUnderARecreatedDirectoryWhoseRemovalIsPendingSurvivesACrash(t *testing.T) {
	f := faultfs.New()
	f.WriteFile("/a/x", nil)
	if err := f.Remove("/a/x"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/a"); err != nil {
		t.Fatal(err)
	}
	// /a is durable and empty; its removal is not.
	if err := f.RemoveDir("/a"); err != nil {
		t.Fatal(err)
	}
	f.WriteFile("/a/fixture", []byte("fixture"))
	f.Crash()
	if got, err := f.ReadFile("/a/fixture"); err != nil || string(got) != "fixture" {
		t.Fatalf("fixture after a crash = %q, %v; tree %v", got, err, f.Tree())
	}
}
