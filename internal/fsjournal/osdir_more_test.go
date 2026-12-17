package fsjournal_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

func TestACopyReadsASourceInADirectoryItMaySearchButNotList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists any directory")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	parent := filepath.Dir(src)
	if err := os.Chmod(parent, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o750) })
	dst := e.path("library/M/movie.mkv")
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, dst, "release")
}

func TestADirectoryHandleTakesOnlyOneEntryName(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o750); err != nil {
		t.Fatal(err)
	}
	d, err := fsjournal.OS{}.OpenDir(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.Lstat("."); err != nil {
		t.Fatalf("lstat of the directory itself: %v", err)
	}
	for name, call := range map[string]func() error{
		"lstat":  func() error { _, err := d.Lstat("a/b"); return err },
		"open":   func() error { _, err := d.Open("a/../a"); return err },
		"mkdir":  func() error { return d.Mkdir("a/c", 0o750) },
		"remove": func() error { return d.Remove("..") },
		"rmdir":  func() error { return d.RemoveDir("a/b") },
		"rename": func() error { return d.RenameNoReplace("a/b", d, "c") },
		"link":   func() error { return d.Link("a", d, "x/y") },
		"chmod":  func() error { return d.ChmodDir("a/b", 0o700) },
		"empty":  func() error { _, err := d.Lstat(""); return err },
	} {
		if err := call(); !errors.Is(err, syscall.EINVAL) {
			t.Errorf("%s with a path-shaped name = %v, want EINVAL", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "a", "b")); err != nil {
		t.Fatalf("a/b: %v", err)
	}
}

func TestChmodDirAppliesAndReportsTheExactMode(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "d"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := fsjournal.OS{}.OpenDir(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if err := d.ChmodDir("d", 0o711); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(root, "d")); err != nil || info.Mode().Perm() != 0o711 {
		t.Fatalf("d = %v, %v", info, err)
	}
	if err := d.ChmodDir("f", 0o700); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("chmod of a file = %v, want ENOTDIR", err)
	}
	if info, _ := os.Lstat(filepath.Join(root, "f")); info.Mode().Perm() != 0o644 {
		t.Fatalf("the file's mode changed to %s", info.Mode().Perm())
	}
}
