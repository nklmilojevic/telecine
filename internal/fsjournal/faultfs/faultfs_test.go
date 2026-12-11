package faultfs_test

import (
	"errors"
	"io/fs"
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
	f := faultfs.New()
	f.WriteFile("/a/x", []byte("x"))
	f.WriteFile("/b/.keep", nil)
	if err := f.RenameNoReplace("/a/x", "/b/x"); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncDir("/b"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if has(f, "/a/x") || !has(f, "/b/x") {
		t.Fatalf("tree after crash = %v", f.Tree())
	}

	if err := f.RenameNoReplace("/b/x", "/a/x"); err != nil {
		t.Fatal(err)
	}
	f.Crash()
	if has(f, "/a/x") || !has(f, "/b/x") {
		t.Fatalf("unsynced rename survived: %v", f.Tree())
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
