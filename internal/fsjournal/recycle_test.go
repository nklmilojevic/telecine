package fsjournal_test

import (
	"context"
	"os"
	"syscall"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestReplayFlushesARecycledFileThatTheRunRenamedButDidNotFlush(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/recycle/.keep", nil)
	e.ffs.WriteFile("/library/Movie/.keep", nil)
	d, err := e.ffs.OpenDir("/library", "Movie")
	if err != nil {
		t.Fatal(err)
	}
	f, err := d.CreateExcl("notes.txt", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("fresh notes")); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := d.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	j := fsjournal.New(e.st, e.fs, fsjournal.WithRoots("/library", "/recycle"))
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove("/library/Movie/notes.txt", fsjournal.RecycleTo("/recycle"))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// The run renames the file into the bin, then stops before flushing it.
	e.fs.arm("emfile", "/recycle/Movie/notes.txt")
	if report, err := g.Finish(ctx); err == nil && len(report.Problems) == 0 {
		t.Fatal("finish flushed the recycled file although its open failed")
	}
	_, _ = g.Close(ctx)
	if report, err := j.Settle(ctx, e.lock); err != nil || len(report.Problems) != 0 {
		t.Fatalf("settle = %v, %v", report.Problems, err)
	}
	if n := len(openOps(t, e)); n != 0 {
		t.Fatalf("%d ops still open after settling", n)
	}

	e.ffs.Crash()
	if got, err := e.ffs.ReadFile("/recycle/Movie/notes.txt"); err != nil || string(got) != "fresh notes" {
		t.Fatalf("recycled file after power loss = %q, %v; want its data", got, err)
	}
}

func openOps(t *testing.T, e *faultEnv) []sqlc.FileOp {
	t.Helper()
	ops, err := e.st.ReadQueries().ListOpenFileOps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ops
}

// noLinks is a filesystem with neither a no-replace rename nor hard links.
type noLinks struct{ fsjournal.FS }

func (f noLinks) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return noLinksDir{d}, nil
}

type noLinksDir struct{ fsjournal.Dir }

func unwrapNoLinks(d fsjournal.Dir) fsjournal.Dir {
	if n, ok := d.(noLinksDir); ok {
		return n.Dir
	}
	return d
}

func (d noLinksDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return noLinksDir{next}, nil
}

func (d noLinksDir) Link(oldName string, _ fsjournal.Dir, newName string) error {
	return &os.LinkError{Op: "link", Old: oldName, New: newName, Err: syscall.EPERM}
}

func (d noLinksDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.RenameNoReplace(oldName, unwrapNoLinks(newDir), newName)
}

func (d noLinksDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, unwrapNoLinks(newDir), newName)
}

func TestRemoveWorksOnAFilesystemWithoutNoReplaceRenameOrLinks(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.NoRenameNoReplace = true
	e.ffs.WriteFile("/library/Movie/Movie.mkv", []byte("video"))
	e.ffs.WriteFile("/library/Movie/notes.txt", []byte("notes"))

	j := fsjournal.New(e.st, noLinks{e.ffs}, fsjournal.WithRoots("/library"))
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove("/library/Movie/Movie.mkv")
	g.Remove("/library/Movie/notes.txt")
	g.RemoveDir("/library/Movie")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if report, err := g.Finish(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("finish = %v, %v", report.Problems, err)
	}
	if _, ok := e.ffs.Tree()["/library/Movie"]; ok {
		t.Fatal("the folder is still there")
	}
	if n := len(openOps(t, e)); n != 0 {
		t.Fatalf("%d ops still open", n)
	}
}
