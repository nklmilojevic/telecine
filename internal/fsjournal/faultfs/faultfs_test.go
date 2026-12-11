package faultfs_test

import (
	"errors"
	"io/fs"
	"strings"
	"syscall"
	"testing"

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
	root, _ := f.Lstat("/")
	file, _ := f.Lstat("/a/x")
	dev := func(id string) string { return strings.SplitN(id, ":", 2)[0] }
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
	if _, err := d.Lstat("."); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("handle from before the crash = %v", err)
	}
}
