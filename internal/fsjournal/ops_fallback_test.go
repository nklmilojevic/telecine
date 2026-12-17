package fsjournal_test

import (
	"context"
	"os"
	"syscall"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
)

func TestALinkTheFilesystemRefusesCopiesNoMoreReadableThanItsSource(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}
	fsys := hookfs.New(func(op, from, to string) error {
		if op == "link" && from == src {
			return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EPERM}
		}
		return nil
	})
	j := fsjournal.New(e.st, fsys, fsjournal.WithRoots(e.root))
	dst := e.path("library/M/movie.mkv")
	g := beginWith(e, j)
	g.Place(src, dst, fsjournal.PlaceLink)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		t.Fatalf("fallback copy has mode %s; the source gave others nothing", info.Mode().Perm())
	}
	if s, _ := os.Lstat(src); os.SameFile(s, info) {
		t.Fatal("the hook did not force a copy")
	}
	assertContent(t, dst, "release")
}

func TestALinkFallbackCopyGivesAnotherGroupNoAccess(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Lstat(src)
	if err != nil {
		t.Fatal(err)
	}
	srcStat, ok := srcInfo.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no stat_t")
	}
	srcGID := srcStat.Gid
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	other := -1
	for _, gid := range groups {
		if uint32(gid) != srcGID {
			other = gid
			break
		}
	}
	if other < 0 {
		t.Skip("the user is in no second group")
	}
	dir := e.path("library/M")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	// New files in dir take its group, as below a setgid directory.
	if err := os.Chown(dir, -1, other); err != nil {
		t.Skipf("cannot give the directory another group: %v", err)
	}
	if err := os.Chmod(dir, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	fsys := hookfs.New(func(op, from, to string) error {
		if op == "link" && from == src {
			return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EPERM}
		}
		return nil
	})
	j := fsjournal.New(e.st, fsys, fsjournal.WithRoots(e.root))
	dst := e.path("library/M/movie.mkv")
	g := beginWith(e, j)
	g.Place(src, dst, fsjournal.PlaceLink)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	dstStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no stat_t for the copy")
	}
	if gid := dstStat.Gid; gid != uint32(other) {
		t.Skipf("the copy took group %d, not the directory's %d", gid, other)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("fallback copy in group %d has mode %s; the source gave only its own group %d access", other, info.Mode().Perm(), srcGID)
	}
	assertContent(t, dst, "release")
}
