package fsjournal_test

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var roots = []string{"/library", "/library2", "/downloads", "/recycle"}

// staleTemp is an unowned temp file every scenario starts with, so the
// recovery sweep always has something to remove and to crash on.
const staleTemp = "/downloads/abandoned.mkv" + fsjournal.TempFileSuffix

type scenario struct {
	name   string
	mounts []string
	// noRenameNoReplace makes every rename take the link-then-unlink path.
	noRenameNoReplace bool
	files             map[string]string
	before            []catalogEntry
	build             func(g *fsjournal.Group)
	after             []catalogEntry
	// final is the complete file layout once the group has finished.
	final map[string]string
	// gone lists contents the group may delete: each maps to the path that
	// must hold its superseding file, or "" when nothing supersedes it.
	gone map[string]string
	// linked names two paths that must share an inode once finished.
	linked [2]string
	// movedDir names a directory and where the group moves it; the same
	// directory inode must end up at exactly one of the two.
	movedDir [2]string
	// absent lists paths that must not exist once finished.
	absent []string
	// oldDirs and newDirs are the directories before the group and after a
	// fault-free run; recovery must leave exactly one of them.
	oldDirs, newDirs map[string]bool
}

func scenarios() []scenario {
	const (
		dl      = "/downloads/Movie.2020.1080p/movie.mkv"
		lib     = "/library/Movie (2020)/Movie (2020).mkv"
		oldLib  = "/library/Movie (2020)/Movie (2020) SD.mkv"
		renamed = "/library/Movie (2020)/Extras/Renamed.mkv"
		srt     = "/library/Movie (2020)/Movie (2020).en.srt"
	)
	sameDirUpgrade := func(name string, mode fsjournal.PlaceMode, noReplace bool) scenario {
		return scenario{
			name:              name,
			noRenameNoReplace: noReplace,
			files:             map[string]string{dl: "better release", lib: "old release"},
			before:            []catalogEntry{{lib, "old release"}},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, mode)
				g.Retire(lib, lib)
			},
			after: []catalogEntry{{lib, "better release"}},
			final: map[string]string{dl: "better release", lib: "better release"},
			gone:  map[string]string{"old release": lib},
		}
	}
	rename := func(name string, noReplace bool) scenario {
		return scenario{
			name:              name,
			noRenameNoReplace: noReplace,
			files:             map[string]string{oldLib: "release"},
			before:            []catalogEntry{{oldLib, "release"}},
			build: func(g *fsjournal.Group) {
				g.Rename(oldLib, renamed)
			},
			after: []catalogEntry{{renamed, "release"}},
			final: map[string]string{renamed: "release"},
		}
	}
	const (
		extra    = "/library/Movie (2020)/Extras/clip.mkv"
		moved    = "/library2/Movie (2020)"
		recycled = "/recycle/Movie (2020)"
	)
	recycleUpgrade := func(name string, mounts []string, retired string) scenario {
		return scenario{
			name:   name,
			mounts: mounts,
			files:  map[string]string{dl: "better release", retired: "old release"},
			before: []catalogEntry{{retired, "old release"}},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
				g.Retire(retired, lib, fsjournal.RecycleTo("/recycle"))
			},
			after: []catalogEntry{{lib, "better release"}},
			final: map[string]string{
				dl: "better release", lib: "better release",
				recycled + "/" + filepath.Base(retired): "old release",
			},
		}
	}
	return []scenario{
		recycleUpgrade("retire_into_recycle_bin", nil, oldLib),
		recycleUpgrade("retire_at_the_same_path_into_recycle_bin_across_devices", []string{"/recycle"}, lib),
		{
			name:   "remove_into_recycle_bin_across_devices",
			mounts: []string{"/recycle"},
			files:  map[string]string{lib: "release", "/library/Movie (2020)/keep.nfo": "nfo"},
			before: []catalogEntry{{lib, "release"}},
			build: func(g *fsjournal.Group) {
				g.Remove(lib, fsjournal.RecycleTo("/recycle"))
			},
			final: map[string]string{"/library/Movie (2020)/keep.nfo": "nfo", recycled + "/Movie (2020).mkv": "release"},
		},
		{
			name:   "move_tree_across_devices",
			mounts: []string{"/library2"},
			files:  map[string]string{lib: "release", srt: "subs", extra: "clip"},
			before: []catalogEntry{{lib, "release"}},
			build: func(g *fsjournal.Group) {
				g.MakeDir(moved)
				g.MakeDir(moved + "/Extras")
				for _, f := range []string{lib, srt, extra} {
					to := moved + strings.TrimPrefix(f, "/library/Movie (2020)")
					g.Place(f, to, fsjournal.PlaceCopy|fsjournal.PreserveMeta)
					g.RemoveSource(f, to)
				}
				g.RemoveDir("/library/Movie (2020)/Extras")
				g.RemoveDir("/library/Movie (2020)")
			},
			after: []catalogEntry{{moved + "/Movie (2020).mkv", "release"}},
			final: map[string]string{
				moved + "/Movie (2020).mkv":    "release",
				moved + "/Movie (2020).en.srt": "subs",
				moved + "/Extras/clip.mkv":     "clip",
			},
			absent: []string{"/library/Movie (2020)"},
		},
		{
			name:   "place_copy_across_devices_then_remove_source",
			mounts: []string{"/downloads"},
			files:  map[string]string{dl: "new release"},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
				g.RemoveSource(dl, lib)
			},
			after: []catalogEntry{{lib, "new release"}},
			final: map[string]string{lib: "new release"},
		},
		{
			name:  "place_hardlink_keeps_source",
			files: map[string]string{dl: "new release"},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
			},
			after:  []catalogEntry{{lib, "new release"}},
			final:  map[string]string{dl: "new release", lib: "new release"},
			linked: [2]string{dl, lib},
		},
		{
			name:   "retire_upgraded_file_at_another_path",
			files:  map[string]string{dl: "better release", oldLib: "old release"},
			before: []catalogEntry{{oldLib, "old release"}},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceCopy)
				g.Retire(oldLib, lib)
				g.RemoveSource(dl, lib)
			},
			after: []catalogEntry{{lib, "better release"}},
			final: map[string]string{lib: "better release"},
			gone:  map[string]string{"old release": lib},
		},
		sameDirUpgrade("retire_upgraded_file_at_the_same_path", fsjournal.PlaceLink, false),
		sameDirUpgrade("retire_at_the_same_path_by_copy_without_noreplace_rename", fsjournal.PlaceCopy, true),
		rename("rename_into_new_directory", false),
		rename("rename_without_noreplace_rename", true),
		{
			name:   "move_dir_to_another_root",
			files:  map[string]string{lib: "release", srt: "subs"},
			before: []catalogEntry{{lib, "release"}},
			build: func(g *fsjournal.Group) {
				g.MoveDir("/library/Movie (2020)", "/library2/Movie (2020)")
			},
			after:    []catalogEntry{{"/library2/Movie (2020)/Movie (2020).mkv", "release"}},
			movedDir: [2]string{"/library/Movie (2020)", "/library2/Movie (2020)"},
			final: map[string]string{
				"/library2/Movie (2020)/Movie (2020).mkv":    "release",
				"/library2/Movie (2020)/Movie (2020).en.srt": "subs",
			},
		},
		{
			name:   "remove_deleted_file",
			files:  map[string]string{lib: "release", "/library/Movie (2020)/keep.nfo": "nfo"},
			before: []catalogEntry{{lib, "release"}},
			build: func(g *fsjournal.Group) {
				g.Remove(lib)
			},
			final: map[string]string{"/library/Movie (2020)/keep.nfo": "nfo"},
			gone:  map[string]string{"release": ""},
		},
	}
}

func catalogOf(entries []catalogEntry) map[string]string {
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		out[e.Path] = sha(e.Content)
	}
	return out
}

func digests(files map[string]string) map[string]string {
	out := make(map[string]string, len(files))
	for p, c := range files {
		out[p] = sha(c)
	}
	return out
}

// attempt is one run of journal code that may have stopped at a crash.
type attempt struct {
	cancel  context.CancelFunc
	release chan struct{}
	done    chan struct{}
}

type env struct {
	t   *testing.T
	sc  scenario
	ffs *faultfs.FS
	st  *store.Store
	cur *attempt
	// dirIno is the inode of sc.movedDir[0] before the group ran.
	dirIno uint64
}

func newEnv(t *testing.T, sc scenario) *env {
	t.Helper()
	ffs := faultfs.New(sc.mounts...)
	ffs.NoRenameNoReplace = sc.noRenameNoReplace
	for _, r := range roots {
		ffs.WriteFile(r+"/.keep", nil)
	}
	for p, c := range sc.files {
		ffs.WriteFile(p, []byte(c))
	}
	ffs.WriteFile(staleTemp, []byte("partial"))
	st := openStore(t)
	if err := st.WithTx(context.Background(), func(q *sqlc.Queries) error {
		return setCatalog(context.Background(), q, sc.before)
	}); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	e := &env{t: t, sc: sc, ffs: ffs, st: st}
	if sc.movedDir[0] != "" {
		e.dirIno = ffs.Tree()[sc.movedDir[0]].Ino
	}
	t.Cleanup(e.stop)
	return e
}

// abortable runs fn with each faultfs mutation or sync, and each journal
// transaction commit, counted as a step. A commit at or after the crash step parks its
// goroutine until restart, so nothing after the crash reaches the database.
// The caller checks ffs.Crashed to learn whether the run stopped.
func (e *env) abortable(fn func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	a := &attempt{cancel: cancel, release: make(chan struct{}), done: make(chan struct{})}
	parked := make(chan struct{}, 1)
	e.st.SetCommitHook(func() {
		if e.ffs.Step() != nil {
			select {
			case parked <- struct{}{}:
			default:
			}
			<-a.release
		}
	})
	go func() {
		defer close(a.done)
		fn(ctx)
	}()
	select {
	case <-a.done:
	case <-parked:
	}
	e.cur = a
}

// stop lets a parked attempt run on with a cancelled context, so it cannot
// commit, and waits for it to return.
func (e *env) stop() {
	if e.cur == nil {
		return
	}
	e.cur.cancel()
	close(e.cur.release)
	<-e.cur.done
	e.cur = nil
}

func (e *env) run() {
	st := e.st
	e.abortable(func(ctx context.Context) {
		j := fsjournal.New(st, e.ffs, fsjournal.WithRoots(roots...))
		lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(movieID))
		if err != nil {
			return
		}
		defer lock.Unlock()
		g, err := j.Begin(ctx, lock, 0)
		if err != nil {
			return
		}
		defer func() { _, _ = g.Close(ctx) }()
		e.sc.build(g)
		if g.Intend(ctx) != nil || g.Apply(ctx) != nil {
			return
		}
		if g.Commit(ctx, func(q *sqlc.Queries) error { return setCatalog(ctx, q, e.sc.after) }) != nil {
			return
		}
		_, _ = g.Finish(ctx)
	})
}

func (e *env) recover() (report fsjournal.Report, err error) {
	st := e.st
	e.abortable(func(ctx context.Context) {
		report, err = fsjournal.New(st, e.ffs, fsjournal.WithRoots(roots...)).Recover(ctx)
	})
	return report, err
}

// restart simulates power loss: the database as committed is copied while
// any parked attempt still holds its transaction, the attempt is stopped
// and its store closed, faultfs drops unsynced state, and the copy opens.
func (e *env) restart() {
	e.t.Helper()
	if !e.ffs.Crashed() {
		// Nothing is parked mid-transaction, so the database already holds
		// exactly what was committed: only the filesystem loses state.
		e.stop()
		e.ffs.Crash()
		return
	}
	dst := copyDatabase(e.t, e.st.Path(), e.t.TempDir())
	e.stop()
	_ = e.st.Close()
	e.ffs.Crash()
	e.st = reopen(e.t, dst)
}

func (e *env) committed() bool {
	for _, op := range fileOps(e.t, e.st) {
		if op.Status == "applied" || op.Status == "done" {
			return true
		}
	}
	return false
}

func dirs(tree map[string]faultfs.Entry) map[string]bool {
	out := make(map[string]bool)
	for p, e := range tree {
		if e.Dir {
			out[p] = true
		}
	}
	return out
}

func files(tree map[string]faultfs.Entry) map[string]string {
	out := make(map[string]string)
	for p, e := range tree {
		if !e.Dir && filepath.Base(p) != ".keep" {
			out[p] = e.Content
		}
	}
	return out
}

// allFileOps reads every column of every file_ops row, in id order.
func allFileOps(t *testing.T, st *store.Store) []sqlc.FileOp {
	t.Helper()
	rows, err := st.ReaderDB().QueryContext(context.Background(), `
		SELECT id, group_id, seq, job_id, media_type, media_id, kind, place_mode, src, dst, hold_path,
		       recycle_to, src_identity, dst_identity, status, created_at, finished_at
		FROM file_ops ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []sqlc.FileOp
	for rows.Next() {
		var r sqlc.FileOp
		if err := rows.Scan(&r.ID, &r.GroupID, &r.Seq, &r.JobID, &r.MediaType, &r.MediaID, &r.Kind, &r.PlaceMode, &r.Src, &r.Dst,
			&r.HoldPath, &r.RecycleTo, &r.SrcIdentity, &r.DstIdentity, &r.Status, &r.CreatedAt, &r.FinishedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// checkNoLoss asserts I2 on a durable state. Every original file still
// exists somewhere unless the group committed and its superseding file is at
// its final path; and every file a destructive op no longer holds at its
// path or in its hold was deleted only after commit with its keeper in place.
func (e *env) checkNoLoss(when string, committed bool) {
	e.t.Helper()
	tree := e.ffs.Tree()
	have := make(map[string]bool)
	for _, entry := range tree {
		have[entry.Content] = true
	}
	want := digests(e.sc.final)
	for _, c := range e.sc.files {
		if have[sha(c)] {
			continue
		}
		keeper, mayGo := e.sc.gone[c]
		if !mayGo || !committed {
			e.t.Fatalf("%s: I2: content %q lost (committed=%v)", when, c, committed)
		}
		if keeper != "" && tree[keeper].Content != want[keeper] {
			e.t.Fatalf("%s: I2: content %q deleted but keeper %q holds %q", when, c, keeper, tree[keeper].Content)
		}
	}
	for _, op := range fileOps(e.t, e.st) {
		if op.Kind != "retire" && op.Kind != "remove_source" && op.Kind != "remove" {
			continue
		}
		original := sha(e.sc.files[op.Src])
		if tree[op.Src].Content == original || tree[op.HoldPath].Content == original {
			continue
		}
		if !committed {
			e.t.Fatalf("%s: I2: %s deleted %q before the group committed", when, op.Kind, op.Src)
		}
		if op.Kind != "remove" && tree[op.Dst].Content != want[op.Dst] {
			e.t.Fatalf("%s: I2: %s deleted %q while keeper %q holds %q", when, op.Kind, op.Src, op.Dst, tree[op.Dst].Content)
		}
	}
}

// checkRecovered asserts I1 and I4 on the durable state after recovery, and
// that the outcome is exactly the old or the new layout, chosen by whether
// the group had committed before recovery ran.
func (e *env) checkRecovered(when string, report fsjournal.Report, committed bool) {
	e.t.Helper()
	if len(report.Problems) != 0 {
		e.t.Fatalf("%s: recovery kept files: %v", when, report.Problems)
	}
	if report.TempCleanupErr != nil {
		e.t.Fatalf("%s: recovery temp-file sweep: %v", when, report.TempCleanupErr)
	}
	for _, op := range fileOps(e.t, e.st) {
		if op.Status == "intent" || op.Status == "applied" {
			e.t.Fatalf("%s: I4: op %d (%s) still %s", when, op.Seq, op.Kind, op.Status)
		}
	}
	tree := e.ffs.Tree()
	for p := range tree {
		for _, part := range strings.Split(p, "/") {
			if strings.HasSuffix(part, fsjournal.TempFileSuffix) || fsjournal.IsHoldDir(part) {
				e.t.Fatalf("%s: I4: leftover %q", when, p)
			}
		}
	}
	cat := catalog(e.t, e.st)
	for p, digest := range cat {
		if entry, ok := tree[p]; !ok || entry.Dir || entry.Content != digest {
			e.t.Fatalf("%s: I1: catalog row %q does not match disk (%+v)", when, p, entry)
		}
	}
	wantCat, wantFiles, wantDirs := catalogOf(e.sc.before), digests(e.sc.files), e.sc.oldDirs
	if committed {
		wantCat, wantFiles, wantDirs = catalogOf(e.sc.after), digests(e.sc.final), e.sc.newDirs
	}
	if got := files(tree); !maps.Equal(cat, wantCat) || !maps.Equal(got, wantFiles) {
		e.t.Fatalf("%s: committed=%v but recovery left\ncatalog %v\nfiles %v\nwant %v", when, committed, cat, got, wantFiles)
	}
	if got := dirs(tree); !maps.Equal(got, wantDirs) {
		e.t.Fatalf("%s: committed=%v but recovery left directories\n%v\nwant %v", when, committed, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(wantDirs)))
	}
	e.checkShape(when, tree, committed)
}

// checkShape asserts what paths and digests cannot show: a hard-linked
// result shares one inode, and a moved directory is the same directory at
// exactly one of its two paths.
func (e *env) checkShape(when string, tree map[string]faultfs.Entry, committed bool) {
	e.t.Helper()
	if a, b := e.sc.linked[0], e.sc.linked[1]; a != "" && committed && (tree[a].Ino == 0 || tree[a].Ino != tree[b].Ino) {
		e.t.Fatalf("%s: %q and %q are not one hard-linked file", when, a, b)
	}
	if from, to := e.sc.movedDir[0], e.sc.movedDir[1]; from != "" {
		at, gone := from, to
		if committed {
			at, gone = to, from
		}
		if entry := tree[at]; !entry.Dir || entry.Ino != e.dirIno {
			e.t.Fatalf("%s: %q is not the original directory (%+v)", when, at, entry)
		}
		if _, ok := tree[gone]; ok {
			e.t.Fatalf("%s: %q still exists", when, gone)
		}
	}
}

type snapshot struct {
	tree    map[string]faultfs.Entry
	ops     []sqlc.FileOp
	catalog []sqlc.MovieFile
}

func (e *env) snapshot() snapshot {
	rows, err := e.st.ReadQueries().ListMovieFilesByMovie(context.Background(), movieID)
	if err != nil {
		e.t.Fatal(err)
	}
	return snapshot{tree: e.ffs.Tree(), ops: allFileOps(e.t, e.st), catalog: rows}
}

// recoverFully runs a recovery that must not crash, then restarts so only
// what it made durable is checked.
func (e *env) recoverFully(when string) fsjournal.Report {
	e.t.Helper()
	e.ffs.FailAt(0)
	report, err := e.recover()
	if err != nil || e.ffs.Crashed() {
		e.t.Fatalf("%s: recovery: %v", when, err)
	}
	e.restart()
	return report
}

// checkIdempotent asserts I5: a second recovery changes nothing, neither
// in what the running process sees nor in what survives a restart.
func (e *env) checkIdempotent(when string) {
	e.t.Helper()
	before := e.snapshot()
	e.ffs.FailAt(0)
	report, err := e.recover()
	if err != nil || e.ffs.Crashed() {
		e.t.Fatalf("%s: second recovery: %v", when, err)
	}
	if report.RolledBack+report.RolledForward+len(report.Problems)+len(report.RemovedTemp) != 0 || report.TempCleanupErr != nil {
		e.t.Fatalf("%s: I5: second recovery did work: %+v", when, report)
	}
	if live := e.snapshot(); !reflect.DeepEqual(before, live) {
		e.t.Fatalf("%s: I5: second recovery changed the live state", when)
	}
	e.restart()
	if durable := e.snapshot(); !reflect.DeepEqual(before, durable) {
		e.t.Fatalf("%s: I5: second recovery changed the durable state", when)
	}
}

// abortAt runs the scenario crashing at step n, restarts, checks I2 on what
// survived and returns whether the group had committed.
// saved is the durable state an abort left behind.
type saved struct {
	ffs    *faultfs.FS
	db     string
	dirIno uint64
}

func copyDatabase(t *testing.T, src, dir string) string {
	t.Helper()
	dst := filepath.Join(dir, filepath.Base(src))
	for _, suffix := range []string{"", "-wal"} {
		if _, err := os.Stat(src + suffix); err == nil {
			copyFile(t, src+suffix, dst+suffix)
		}
	}
	return dst
}

// save records e's state after a restart, so recovery can be replayed from
// it any number of times without replaying the run that led to it.
func (e *env) save() saved {
	e.t.Helper()
	return saved{ffs: e.ffs.Clone(), db: copyDatabase(e.t, e.st.Path(), e.t.TempDir()), dirIno: e.dirIno}
}

// resume starts from a saved state as a freshly restarted process would.
func resume(t *testing.T, sc scenario, s saved) *env {
	t.Helper()
	e := &env{t: t, sc: sc, ffs: s.ffs.Clone(), st: reopen(t, copyDatabase(t, s.db, t.TempDir())), dirIno: s.dirIno}
	t.Cleanup(e.stop)
	return e
}

func abortAt(t *testing.T, sc scenario, n, steps int) (*env, bool) {
	t.Helper()
	e := newEnv(t, sc)
	e.ffs.FailAt(n)
	e.run()
	if crashed := e.ffs.Crashed(); crashed != (n <= steps) {
		t.Fatalf("abort at step %d/%d: crashed=%v", n, steps, crashed)
	}
	e.restart()
	committed := e.committed()
	e.checkNoLoss("abort at step "+strconv.Itoa(n)+" before recovery", committed)
	return e, committed
}

func TestEveryAbortPointRecoversToOldOrNewState(t *testing.T) {
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			clean := newEnv(t, sc)
			sc.oldDirs = dirs(clean.ffs.Tree())
			clean.run()
			if clean.ffs.Crashed() {
				t.Fatal("fault-free run crashed")
			}
			steps := clean.ffs.Steps()
			clean.restart()
			ops := fileOps(t, clean.st)
			if len(ops) == 0 {
				t.Fatal("fault-free run recorded no operations")
			}
			for _, op := range ops {
				if op.Status != "done" {
					t.Fatalf("fault-free run left %s op %d %s", op.Kind, op.Seq, op.Status)
				}
			}
			tree := clean.ffs.Tree()
			got := files(tree)
			if got[staleTemp] == "" {
				t.Fatal("the stale temp vanished without recovery")
			}
			delete(got, staleTemp)
			if !maps.Equal(got, digests(sc.final)) {
				t.Fatalf("fault-free run left %v, want %v", got, digests(sc.final))
			}
			if !maps.Equal(catalog(t, clean.st), catalogOf(sc.after)) {
				t.Fatalf("fault-free run catalog = %v", catalog(t, clean.st))
			}
			clean.checkShape("fault-free run", tree, true)
			for _, p := range sc.absent {
				if _, ok := tree[p]; ok {
					t.Fatalf("fault-free run left %q", p)
				}
			}
			sc.newDirs = dirs(tree)

			// steps+1 crashes after the last step: only unsynced state is lost.
			// Each operation abort is paired with every step of its first
			// recovery; the recovery after a recovery crash runs to the end.
			for n := 1; n <= steps+1; n++ {
				t.Run("abort_"+strconv.Itoa(n), func(t *testing.T) {
					t.Parallel()
					when := "abort at step " + strconv.Itoa(n)
					e, committed := abortAt(t, sc, n, steps)
					post := e.save()
					report, err := e.recover()
					if err != nil || e.ffs.Crashed() {
						t.Fatalf("%s: recovery: %v", when, err)
					}
					recoverySteps := e.ffs.Steps()
					e.restart()
					e.checkNoLoss(when+" after recovery", committed)
					e.checkRecovered(when, report, committed)
					e.checkIdempotent(when)

					for m := 1; m <= recoverySteps; m++ {
						t.Run("recovery_abort_"+strconv.Itoa(m), func(t *testing.T) {
							t.Parallel()
							when := when + ", recovery abort at step " + strconv.Itoa(m)
							e := resume(t, sc, post)
							e.ffs.FailAt(m)
							if _, _ = e.recover(); !e.ffs.Crashed() {
								t.Fatalf("%s: recovery did not reach the step", when)
							}
							e.restart()
							e.checkNoLoss(when, committed)
							e.checkRecovered(when, e.recoverFully(when), committed)
							e.checkIdempotent(when)
						})
					}
				})
			}
		})
	}
}
