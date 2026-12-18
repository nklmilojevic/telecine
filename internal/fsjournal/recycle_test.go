package fsjournal_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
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
// onLink, if set, runs as each refused link is attempted.
type noLinks struct {
	fsjournal.FS
	onLink func()
}

func (f noLinks) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return noLinksDir{Dir: d, onLink: f.onLink}, nil
}

type noLinksDir struct {
	fsjournal.Dir
	onLink func()
}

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
	return noLinksDir{Dir: next, onLink: d.onLink}, nil
}

func (d noLinksDir) Link(oldName string, _ fsjournal.Dir, newName string) error {
	if d.onLink != nil {
		d.onLink()
	}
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

	j := fsjournal.New(e.st, noLinks{FS: e.ffs}, fsjournal.WithRoots("/library"))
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

func recycleTargets(t *testing.T, e *faultEnv) []string {
	t.Helper()
	ops, err := e.st.ReadQueries().ListOpenFileOps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, o := range ops {
		if o.RecycleTo != "" {
			out = append(out, o.RecycleTo)
		}
	}
	return out
}

func commitRemovals(t *testing.T, e *faultEnv, j *fsjournal.Journal, lock *fsjournal.MediaLock, paths ...string) *fsjournal.Group {
	t.Helper()
	ctx := context.Background()
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		g.Remove(p, fsjournal.RecycleTo("/recycle"))
	}
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestRecycleNamesThatDifferOnlyInCaseAreReservedApart(t *testing.T) {
	e := newFaultEnv(t)
	e.ffs.WriteFile("/recycle/.keep", nil)
	e.ffs.WriteFile("/library/Movie/notes.txt", []byte("lower"))
	e.ffs.WriteFile("/library/Movie/NOTES.txt", []byte("upper"))
	j := fsjournal.New(e.st, e.fs, fsjournal.WithRoots("/library", "/recycle"))

	commitRemovals(t, e, j, e.lock, "/library/Movie/notes.txt", "/library/Movie/NOTES.txt")
	got := recycleTargets(t, e)
	if len(got) != 2 || strings.EqualFold(got[0], got[1]) {
		t.Fatalf("recycle targets = %q; want two that differ by more than case", got)
	}
}

func TestRecycleTargetsAreReservedAcrossOpenGroups(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/recycle/.keep", nil)
	e.ffs.WriteFile("/library/Movie/Movie.mkv", []byte("first"))
	e.ffs.WriteFile("/library2/Movie/Movie.mkv", []byte("second"))
	j := fsjournal.New(e.st, e.fs, fsjournal.WithRoots("/library", "/library2", "/recycle"))
	other, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Movie(movieID+1))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Unlock()

	first := commitRemovals(t, e, j, e.lock, "/library/Movie/Movie.mkv")
	second := commitRemovals(t, e, j, other, "/library2/Movie/Movie.mkv")
	if got := recycleTargets(t, e); len(got) != 2 || got[0] == got[1] {
		t.Fatalf("recycle targets = %q; want two different names", got)
	}
	for _, g := range []*fsjournal.Group{second, first} {
		if report, err := g.Finish(ctx); err != nil || len(report.Problems) != 0 {
			t.Fatalf("finish = %v, %v", report.Problems, err)
		}
	}
	var contents []string
	for path, entry := range e.ffs.Tree() {
		if strings.HasPrefix(path, "/recycle/Movie/") && !entry.Dir {
			b, err := e.ffs.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			contents = append(contents, string(b))
		}
	}
	slices.Sort(contents)
	if !slices.Equal(contents, []string{"first", "second"}) {
		t.Fatalf("recycled files = %q; want both", contents)
	}
}

// A replacement stashes the old file before commit, and its rollback needs
// a no-replace rename or a link to put it back. Without either, the group
// refuses before it moves the old file, so the old file stays and nothing
// is left open.
func TestAReplacementOnAFilesystemWithoutNoReplaceRenameOrLinksKeepsTheOldFile(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.NoRenameNoReplace = true
	e.ffs.WriteFile("/library/Movie/Movie.en.srt", []byte("old subtitle"))
	e.ffs.WriteFile("/library/Movie/.Movie.en.srt.tmp", []byte("new subtitle"))

	j := fsjournal.New(e.st, noLinks{FS: e.ffs}, fsjournal.WithRoots("/library"))
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Rename("/library/Movie/.Movie.en.srt.tmp", "/library/Movie/Movie.en.srt")
	g.Retire("/library/Movie/Movie.en.srt", "/library/Movie/Movie.en.srt")
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err == nil {
		t.Fatal("apply replaced a file it could not put back")
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close = %v, %v", report.Problems, err)
	}
	if got, err := e.ffs.ReadFile("/library/Movie/Movie.en.srt"); err != nil || string(got) != "old subtitle" {
		t.Fatalf("subtitle = %q, %v; want the old one kept", got, err)
	}
	if n := len(openOps(t, e)); n != 0 {
		t.Fatalf("%d ops still open", n)
	}
}

// A committed removal whose file changed after it was recorded refuses.
// Where the filesystem has neither a no-replace rename nor hard links, it
// cannot put the file back without risking a replacement of whatever
// appeared at its path since, so the file stays in its hold, which the
// refusal names, and the group closes.
func TestARemovalOfAChangedFileKeepsItHeldWithoutNoReplaceRenameOrLinks(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.NoRenameNoReplace = true
	e.ffs.WriteFile("/library/Movie/notes.txt", []byte("notes"))

	g := beginRemoval(t, e, noLinks{FS: e.ffs}, "/library/Movie/notes.txt")
	e.ffs.WriteFile("/library/Movie/notes.txt", []byte("notes and more"))
	report, err := g.Finish(ctx)
	if err != nil || len(report.Problems) != 1 || report.Problems[0].Retry {
		t.Fatalf("finish = %+v, %v; want the changed file refused", report.Problems, err)
	}
	held := filesHolding(t, e, "/library", "notes and more")
	if len(held) != 1 || held[0] == "/library/Movie/notes.txt" {
		t.Fatalf("changed file at %q; want it kept once, in its hold", held)
	}
	if msg := report.Problems[0].Reason; !strings.Contains(msg, held[0]) {
		t.Fatalf("refusal %q does not name the hold %q", msg, held[0])
	}
	if n := len(openOps(t, e)); n != 0 {
		t.Fatalf("%d ops still open", n)
	}
}

// The hold a refused removal reports survives a power loss: the move of the
// changed file into it is flushed before the op is closed as aborted.
func TestARemovalOfAChangedFileStaysInTheHoldItReportsAfterACrash(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.NoRenameNoReplace = true
	e.ffs.WriteFile("/library/Movie/notes.txt", []byte("notes"))

	g := beginRemoval(t, e, noLinks{FS: e.ffs}, "/library/Movie/notes.txt")
	e.ffs.WriteFile("/library/Movie/notes.txt", []byte("notes and more"))
	report, err := g.Finish(ctx)
	if err != nil || len(report.Problems) != 1 || report.Problems[0].Retry {
		t.Fatalf("finish = %+v, %v; want the changed file refused", report.Problems, err)
	}
	e.ffs.Crash()
	held := filesHolding(t, e, "/library", "notes and more")
	if len(held) != 1 || held[0] == "/library/Movie/notes.txt" {
		t.Fatalf("changed file at %q after a crash; want it kept once, in its hold", held)
	}
	if msg := report.Problems[0].Reason; !strings.Contains(msg, held[0]) {
		t.Fatalf("refusal %q does not name the hold %q the file is in after a crash", msg, held[0])
	}
	if n := len(openOps(t, e)); n != 0 {
		t.Fatalf("%d ops still open", n)
	}
}

// A file another program creates at the path of a held file, after the
// journal found that path free, survives the refused restore: the journal
// never puts a held file back with a rename that replaces.
func TestARefusedRestoreNeverReplacesAFileThatAppearedAtItsPath(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.NoRenameNoReplace = true
	e.ffs.WriteFile("/library/Movie/notes.txt", []byte("notes"))

	fsys := noLinks{FS: e.ffs, onLink: func() {
		if _, err := e.ffs.Lstat("/library/Movie/notes.txt"); errors.Is(err, os.ErrNotExist) {
			e.ffs.WriteFile("/library/Movie/notes.txt", []byte("synced by another program"))
		}
	}}
	g := beginRemoval(t, e, fsys, "/library/Movie/notes.txt")
	e.ffs.WriteFile("/library/Movie/notes.txt", []byte("notes and more"))
	report, err := g.Finish(ctx)
	if err != nil || len(report.Problems) != 1 || report.Problems[0].Retry {
		t.Fatalf("finish = %+v, %v; want the changed file refused", report.Problems, err)
	}
	if got, err := e.ffs.ReadFile("/library/Movie/notes.txt"); err != nil || string(got) != "synced by another program" {
		t.Fatalf("notes = %q, %v; want the other program's file kept", got, err)
	}
	if held := filesHolding(t, e, "/library", "notes and more"); len(held) != 1 {
		t.Fatalf("changed file at %q; want it kept once", held)
	}
	if n := len(openOps(t, e)); n != 0 {
		t.Fatalf("%d ops still open", n)
	}
}

// beginRemoval commits a group that removes path, ready to finish.
func beginRemoval(t *testing.T, e *faultEnv, fsys fsjournal.FS, path string) *fsjournal.Group {
	t.Helper()
	ctx := context.Background()
	j := fsjournal.New(e.st, fsys, fsjournal.WithRoots("/library"))
	g, err := j.Begin(ctx, e.lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(path)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return g
}

// filesHolding lists the files below dir whose content is data.
func filesHolding(t *testing.T, e *faultEnv, dir, data string) []string {
	t.Helper()
	entries, err := e.ffs.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, entry := range entries {
		path := dir + "/" + entry.Name()
		if entry.IsDir() {
			found = append(found, filesHolding(t, e, path, data)...)
			continue
		}
		if got, err := e.ffs.ReadFile(path); err == nil && string(got) == data {
			found = append(found, path)
		}
	}
	return found
}

// Open groups reserve targets apart when their names differ only in the
// case of a non-ASCII letter, which a case-insensitive bin folds too.
func TestRecycleTargetsThatDifferInNonASCIICaseAreReservedAcrossGroups(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/recycle/.keep", nil)
	e.ffs.WriteFile("/library/Show/Épisode.mkv", []byte("first"))
	e.ffs.WriteFile("/library2/Show/épisode.mkv", []byte("second"))
	j := fsjournal.New(e.st, e.fs, fsjournal.WithRoots("/library", "/library2", "/recycle"))
	other, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Movie(movieID+1))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Unlock()

	commitRemovals(t, e, j, e.lock, "/library/Show/Épisode.mkv")
	commitRemovals(t, e, j, other, "/library2/Show/épisode.mkv")
	if got := recycleTargets(t, e); len(got) != 2 || strings.EqualFold(got[0], got[1]) {
		t.Fatalf("recycle targets = %q; want two that differ by more than case", got)
	}
}

// A cross-filesystem recycle that staged its copy and then found its
// target taken removes that copy before it moves on to a fresh name: once
// the target changes, nothing records the staged file.
func TestARetargetedRecycleRemovesTheCopyItStagedForTheTakenTarget(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	g, bin := recycleOld(t, e)
	e.fs.armAlways("exdev-into", "/library/.recycle")
	tmp := fsjournal.OpTempPath(bin, opOfKind(t, e.st, "retire").ID)
	// The copy is staged and recorded, then its read-back check fails and
	// so does its cleanup, as after a crash.
	e.fs.arm("emfile", tmp)
	e.fs.arm("remove", tmp)
	if _, err := g.Finish(ctx); !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("finish = %v, want ErrPending", err)
	}
	if _, ok := e.ffs.Tree()[tmp]; !ok {
		t.Fatalf("no staged copy at %q", tmp)
	}
	// Another file takes the target before the retry.
	e.ffs.WriteFile(bin, []byte("someone else's"))
	// A replay while the service runs, which sweeps no temp files.
	_, _ = g.Close(ctx)
	if report, err := e.j.Settle(ctx, e.lock); err != nil || len(report.Problems) != 0 {
		t.Fatalf("settle: %v %+v", err, report.Problems)
	}
	if _, ok := e.ffs.Tree()[tmp]; ok {
		t.Fatalf("the staged copy %q was left behind", tmp)
	}
	if e.content(bin) != sha("someone else's") {
		t.Fatal("the file that took the target changed")
	}
	recycled := opOfKind(t, e.st, "retire").RecycleTo
	if recycled == bin || e.content(recycled) != sha("old") {
		t.Fatalf("old file recycled to %q; want it under a fresh name", recycled)
	}
}

// Open groups reserve targets apart when their names fold to one under
// Unicode case folding though they lower to different letters, as the
// Greek capital sigma and final sigma do.
func TestRecycleTargetsThatFoldButLowerApartAreReservedAcrossGroups(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/recycle/.keep", nil)
	e.ffs.WriteFile("/library/Show/ΟΔΥΣ.mkv", []byte("first"))
	e.ffs.WriteFile("/library2/Show/οδυς.mkv", []byte("second"))
	j := fsjournal.New(e.st, e.fs, fsjournal.WithRoots("/library", "/library2", "/recycle"))
	other, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Movie(movieID+1))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Unlock()

	commitRemovals(t, e, j, e.lock, "/library/Show/ΟΔΥΣ.mkv")
	commitRemovals(t, e, j, other, "/library2/Show/οδυς.mkv")
	if got := recycleTargets(t, e); len(got) != 2 || strings.EqualFold(got[0], got[1]) {
		t.Fatalf("recycle targets = %q; want two that differ by more than case", got)
	}
}
