package fsjournal_test

import (
	"context"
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
