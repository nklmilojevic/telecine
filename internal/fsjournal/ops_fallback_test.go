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
