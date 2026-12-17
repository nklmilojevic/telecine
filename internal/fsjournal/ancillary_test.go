package fsjournal_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// renameWithSubtitle applies, without committing, a group renaming a
// video and its subtitle, then puts another file at the subtitle's old name.
func renameWithSubtitle(t *testing.T, e *realEnv, opts ...fsjournal.OpOption) *fsjournal.Group {
	t.Helper()
	ctx := context.Background()
	video := e.write("library/M/old.mkv", "video")
	sub := e.write("library/M/old.en.srt", "subtitle")
	g := e.begin()
	g.Rename(video, e.path("library/M/new.mkv"))
	g.Rename(sub, e.path("library/M/new.en.srt"), opts...)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	e.write("library/M/old.en.srt", "another subtitle")
	return g
}

func TestRollbackRestoresTheVideoWhenAnAncillarySubtitleCannotGoBack(t *testing.T) {
	e := newRealEnv(t)
	g := renameWithSubtitle(t, e, fsjournal.Ancillary())
	report, err := g.Close(context.Background())
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if !problemsAt(report, e.path("library/M/new.en.srt")) {
		t.Fatalf("problems = %+v, want the subtitle reported as kept", report.Problems)
	}
	assertContent(t, e.path("library/M/old.mkv"), "video")
	assertMissing(t, e.path("library/M/new.mkv"))
	assertContent(t, e.path("library/M/new.en.srt"), "subtitle")
	assertContent(t, e.path("library/M/old.en.srt"), "another subtitle")
	for _, st := range e.statuses() {
		if st != "rename:aborted" {
			t.Fatalf("ops = %v, want every op closed", e.statuses())
		}
	}
}

func TestRollbackKeepsACataloguedRenameOpenWhileItsNameIsTaken(t *testing.T) {
	e := newRealEnv(t)
	g := renameWithSubtitle(t, e)
	if _, err := g.Close(context.Background()); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("close = %v, want ErrPending", err)
	}
}

func TestOnlyARenameCanBeAncillary(t *testing.T) {
	e := newRealEnv(t)
	old := e.write("library/M/old.mkv", "video")
	g := e.begin()
	g.Remove(old, fsjournal.Ancillary())
	if err := g.Intend(context.Background()); err == nil {
		t.Fatal("intend accepted an ancillary remove")
	}
	_, _ = g.Close(context.Background())
}

func TestStartupRecoveryRestoresTheVideoWhenAnAncillarySubtitleCannotGoBack(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	renameWithSubtitle(t, e, fsjournal.Ancillary())
	// The process stops before the commit: no Close, and startup recovery
	// finds the group through its scan of open operations.
	e.lock.Unlock()
	report, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root)).Recover(ctx)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if !problemsAt(report, e.path("library/M/new.en.srt")) {
		t.Fatalf("problems = %+v, want the subtitle reported as kept", report.Problems)
	}
	assertContent(t, e.path("library/M/old.mkv"), "video")
	assertMissing(t, e.path("library/M/new.mkv"))
	assertContent(t, e.path("library/M/new.en.srt"), "subtitle")
	assertContent(t, e.path("library/M/old.en.srt"), "another subtitle")
	for _, st := range e.statuses() {
		if st != "rename:aborted" {
			t.Fatalf("ops = %v, want every op closed", e.statuses())
		}
	}
}
