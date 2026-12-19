package fsjournal_test

import (
	"context"
	"errors"
	"fmt"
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
	retireElsewhere := func(name string, noReplace bool) scenario {
		return scenario{
			name:              name,
			noRenameNoReplace: noReplace,
			files:             map[string]string{dl: "better release", oldLib: "old release"},
			before:            []catalogEntry{{oldLib, "old release"}},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceCopy)
				g.Retire(oldLib, lib)
				g.RemoveSource(dl, lib)
			},
			after: []catalogEntry{{lib, "better release"}},
			final: map[string]string{lib: "better release"},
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
		{
			// A subtitle written to the group's own temp and published over
			// the one it replaces: recovery at any step puts the old one
			// back and leaves no temp. Recover also sweeps temps, so the
			// rollback's own removal is tested by Settle in probe_test.go.
			name:   "publish_a_group_temp_over_a_subtitle",
			files:  map[string]string{lib: "release", srt: "old subs"},
			before: []catalogEntry{{lib, "release"}},
			build: func(g *fsjournal.Group) {
				// A fault writing the temp stops the run before it names
				// any op; a crash there is an abort point like any other.
				f, tmp, err := g.CreateTemp(filepath.Dir(srt), filepath.Base(srt))
				if err != nil {
					return
				}
				_, err = f.Write([]byte("new subs"))
				if errors.Join(err, f.Sync(), f.Close()) != nil {
					return
				}
				g.Rename(tmp, srt)
				g.Retire(srt, srt)
			},
			after: []catalogEntry{{lib, "release"}},
			final: map[string]string{lib: "release", srt: "new subs"},
			gone:  map[string]string{"old subs": srt},
		},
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
			files:  map[string]string{lib: "release", extra: "clip"},
			before: []catalogEntry{{lib, "release"}},
			build: func(g *fsjournal.Group) {
				g.MakeDir(moved)
				g.MakeDir(moved + "/Extras")
				for _, f := range []string{lib, extra} {
					to := moved + strings.TrimPrefix(f, "/library/Movie (2020)")
					g.Place(f, to, fsjournal.PlaceCopy|fsjournal.PreserveMeta)
					g.RemoveSource(f, to)
				}
				g.RemoveDir("/library/Movie (2020)/Extras")
				g.RemoveDir("/library/Movie (2020)")
			},
			after: []catalogEntry{{moved + "/Movie (2020).mkv", "release"}},
			final: map[string]string{
				moved + "/Movie (2020).mkv": "release",
				moved + "/Extras/clip.mkv":  "clip",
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
		retireElsewhere("retire_upgraded_file_at_another_path", false),
		retireElsewhere("retire_and_remove_source_without_noreplace_rename", true),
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

// digests maps each file to its digest, adding the marker file every root
// is seeded with.
func digests(files map[string]string) map[string]string {
	out := make(map[string]string, len(files)+len(roots))
	for _, r := range roots {
		out[r+"/.keep"] = sha("")
	}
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
	// opIDs are the file_ops rows that survived the crash; recovery must
	// close every one of them and drop none.
	opIDs []int64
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
	// Copying the WAL keeps every commit the OS can see, even one SQLite
	// did not sync, so the copy alone cannot tell an unsynced journal
	// commit from a durable one. These triggers reject any file_ops write
	// made without synchronous=FULL instead.
	if _, err := st.WriterDB().ExecContext(context.Background(), `
		CREATE TRIGGER require_durable_file_op_insert
		BEFORE INSERT ON file_ops
		WHEN (SELECT synchronous FROM pragma_synchronous) <> 2
		BEGIN
			SELECT RAISE(ABORT, 'file_ops write requires synchronous=FULL');
		END;
		CREATE TRIGGER require_durable_file_op_update
		BEFORE UPDATE ON file_ops
		WHEN (SELECT synchronous FROM pragma_synchronous) <> 2
		BEGIN
			SELECT RAISE(ABORT, 'file_ops write requires synchronous=FULL');
		END;
	`); err != nil {
		t.Fatalf("install file_ops durability checks: %v", err)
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

// run performs the scenario's group. Its error names the failed stage; it
// is only meaningful when the run did not crash.
func (e *env) run() error {
	st := e.st
	var runErr error
	e.abortable(func(ctx context.Context) {
		runErr = func() error {
			j := fsjournal.New(st, e.ffs, fsjournal.WithRoots(roots...))
			lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(movieID))
			if err != nil {
				return fmt.Errorf("lock: %w", err)
			}
			defer lock.Unlock()
			g, err := j.Begin(ctx, lock, 0)
			if err != nil {
				return fmt.Errorf("begin: %w", err)
			}
			defer func() { _, _ = g.Close(ctx) }()
			e.sc.build(g)
			if err := g.Intend(ctx); err != nil {
				return fmt.Errorf("intend: %w", err)
			}
			if err := g.Apply(ctx); err != nil {
				return fmt.Errorf("apply: %w", err)
			}
			if err := g.Commit(ctx, func(q *sqlc.Queries) error { return setCatalog(ctx, q, e.sc.after) }); err != nil {
				return fmt.Errorf("commit: %w", err)
			}
			report, err := g.Finish(ctx)
			if err != nil {
				return fmt.Errorf("finish: %w", err)
			}
			if len(report.Problems) != 0 {
				return fmt.Errorf("finish kept files: %v", report.Problems)
			}
			return nil
		}()
	})
	if e.ffs.Crashed() {
		return nil
	}
	return runErr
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
		if !e.Dir {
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
		       recycle_to, recycle_identity, src_identity, dst_identity, status, created_at, finished_at
		FROM file_ops ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []sqlc.FileOp
	for rows.Next() {
		var r sqlc.FileOp
		if err := rows.Scan(&r.ID, &r.GroupID, &r.Seq, &r.JobID, &r.MediaType, &r.MediaID, &r.Kind, &r.PlaceMode, &r.Src, &r.Dst,
			&r.HoldPath, &r.RecycleTo, &r.RecycleIdentity, &r.SrcIdentity, &r.DstIdentity, &r.Status, &r.CreatedAt, &r.FinishedAt); err != nil {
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
	e.checkNoLossIn(when, e.ffs.Tree(), fileOps(e.t, e.st), committed)
}

// checkNoLossLive runs the I2 check on the state the crashed process left,
// before unsynced changes are dropped, reading rows through the reader pool
// because a parked transaction may still hold the writer.
func (e *env) checkNoLossLive(when string) {
	e.t.Helper()
	ops := allFileOps(e.t, e.st)
	committed := false
	for _, op := range ops {
		committed = committed || op.Status == "applied" || op.Status == "done"
	}
	e.checkNoLossIn(when, e.ffs.Tree(), ops, committed)
}

func (e *env) checkNoLossIn(when string, tree map[string]faultfs.Entry, ops []sqlc.FileOp, committed bool) {
	e.t.Helper()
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
	for _, op := range ops {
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

// checkRecovered asserts I1 and I4 on the current state after recovery, and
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
	// No fixture refuses, so every op ends done or every op ends aborted.
	wantStatus := "aborted"
	if committed {
		wantStatus = "done"
	}
	var ids []int64
	for _, op := range fileOps(e.t, e.st) {
		ids = append(ids, op.ID)
		if op.Status != wantStatus {
			e.t.Fatalf("%s: I4: op %d (%s) is %s, want %s", when, op.Seq, op.Kind, op.Status, wantStatus)
		}
	}
	if !slices.Equal(ids, e.opIDs) {
		e.t.Fatalf("%s: I4: recovery left ops %v, want every recorded op %v", when, ids, e.opIDs)
	}
	tree := e.ffs.Tree()
	for p := range tree {
		for _, part := range strings.Split(p, "/") {
			if strings.HasSuffix(part, fsjournal.TempFileSuffix) || fsjournal.IsHoldDir(part) {
				e.t.Fatalf("%s: I4: leftover %q", when, p)
			}
		}
	}
	entries, wantFiles, wantDirs := e.sc.before, digests(e.sc.files), e.sc.oldDirs
	if committed {
		entries, wantFiles, wantDirs = e.sc.after, digests(e.sc.final), e.sc.newDirs
	}
	wantCat := catalogOf(entries)
	rows, err := e.st.ReadQueries().ListMovieFilesByMovie(context.Background(), movieID)
	if err != nil {
		e.t.Fatal(err)
	}
	cat := make(map[string]string, len(rows))
	for _, row := range rows {
		cat[row.Path] = row.ReleaseGroup
		if entry, ok := tree[row.Path]; !ok || entry.Dir || entry.Content != row.ReleaseGroup {
			e.t.Fatalf("%s: I1: catalog row %q does not match disk (%+v)", when, row.Path, entry)
		}
		if i := slices.IndexFunc(entries, func(c catalogEntry) bool { return c.Path == row.Path }); i >= 0 && row.Size != int64(len(entries[i].Content)) {
			e.t.Fatalf("%s: I1: catalog row %q records size %d, want %d", when, row.Path, row.Size, len(entries[i].Content))
		}
	}
	if len(rows) != len(cat) {
		e.t.Fatalf("%s: I1: %d catalog rows for %d paths", when, len(rows), len(cat))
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

// checkRecoveredAcrossRestart checks a finished recovery's result as the
// running process sees it, then restarts and checks what it made durable.
func (e *env) checkRecoveredAcrossRestart(when string, report fsjournal.Report, committed bool) {
	e.t.Helper()
	e.checkRecovered(when+" before restart", report, committed)
	e.restart()
	e.checkNoLoss(when+" after recovery", committed)
	e.checkRecovered(when, report, committed)
}

// recoverFully runs a recovery that must not crash and checks its result
// live and after a restart.
func (e *env) recoverFully(when string, committed bool) {
	e.t.Helper()
	e.ffs.FailAt(0)
	report, err := e.recover()
	if err != nil || e.ffs.Crashed() {
		e.t.Fatalf("%s: recovery: %v", when, err)
	}
	e.checkRecoveredAcrossRestart(when, report, committed)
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
	opIDs  []int64
}

func copyDatabase(t *testing.T, src, dir string) string {
	t.Helper()
	dst := filepath.Join(dir, filepath.Base(src))
	for _, suffix := range []string{"", "-wal"} {
		if _, err := os.Stat(src + suffix); err == nil {
			copyFile(t, src+suffix, dst+suffix)
		} else if !os.IsNotExist(err) {
			t.Fatalf("snapshot %q: %v", src+suffix, err)
		}
	}
	return dst
}

// save records e's state after a restart, so recovery can be replayed from
// it any number of times without replaying the run that led to it.
func (e *env) save() saved {
	e.t.Helper()
	return saved{ffs: e.ffs.Clone(), db: copyDatabase(e.t, e.st.Path(), e.t.TempDir()), dirIno: e.dirIno, opIDs: slices.Clone(e.opIDs)}
}

// resume starts from a saved state as a freshly restarted process would.
func resume(t *testing.T, sc scenario, s saved) *env {
	t.Helper()
	e := &env{t: t, sc: sc, ffs: s.ffs.Clone(), st: reopen(t, copyDatabase(t, s.db, t.TempDir())), dirIno: s.dirIno, opIDs: slices.Clone(s.opIDs)}
	t.Cleanup(e.stop)
	return e
}

func abortAt(t *testing.T, sc scenario, n, steps int) (*env, bool) {
	t.Helper()
	e := newEnv(t, sc)
	e.ffs.FailAt(n)
	if err := e.run(); err != nil {
		t.Fatalf("abort at step %d/%d: run without a crash: %v", n, steps, err)
	}
	if crashed := e.ffs.Crashed(); crashed != (n <= steps) {
		t.Fatalf("abort at step %d/%d: crashed=%v", n, steps, crashed)
	}
	e.checkNoLossLive("abort at step " + strconv.Itoa(n) + " before restart")
	e.restart()
	for _, op := range allFileOps(t, e.st) {
		e.opIDs = append(e.opIDs, op.ID)
	}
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
			if err := clean.run(); err != nil {
				t.Fatalf("fault-free run: %v", err)
			}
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
					e.checkRecoveredAcrossRestart(when, report, committed)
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
							e.checkNoLossLive(when + " before restart")
							e.restart()
							e.checkNoLoss(when, committed)
							e.recoverFully(when, committed)
							e.checkIdempotent(when)
						})
					}
				})
			}
		})
	}
}

func TestRecoveryKeepsTheOldFileWhenACommittedKeeperWasReplaced(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/M/old.mkv", []byte("old"))
	e.ffs.WriteFile("/library/M/new.mkv", []byte("new"))
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Retire("/library/M/old.mkv", "/library/M/new.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	// Same bytes, size and mtime on another inode: not the keeper the
	// group committed.
	committed, err := e.ffs.Lstat("/library/M/new.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ffs.Remove("/library/M/new.mkv"); err != nil {
		t.Fatal(err)
	}
	e.ffs.WriteFile("/library/M/new.mkv", []byte("new"))
	e.ffs.SetModTime("/library/M/new.mkv", committed.ModTime())
	replaced, err := e.ffs.Lstat("/library/M/new.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if replaced.Size() != committed.Size() || !replaced.ModTime().Equal(committed.ModTime()) || e.ffs.SysID(replaced) == e.ffs.SysID(committed) {
		t.Fatalf("replacement differs by more than its inode: %v %v", committed, replaced)
	}
	e.ffs.Crash()
	e.lock.Unlock()
	report, err := e.j.Recover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Problems) != 1 || report.Problems[0].Retry || report.Problems[0].Kind != fsjournal.KindRetire {
		t.Fatalf("problems = %+v", report.Problems)
	}
	if e.content("/library/M/old.mkv") != sha("old") || e.content("/library/M/new.mkv") != sha("new") {
		t.Fatalf("tree after recovery = %v", e.ffs.Tree())
	}
	if got := statusesOf(fileOps(t, e.st)); strings.Join(got, " ") != "retire:aborted" {
		t.Fatalf("ops = %v", got)
	}
}

func TestRecoveryKeepsTheOldFileWhenFlushingTheKeeperFails(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	e.ffs.WriteFile("/library/Old/old.mkv", []byte("old"))
	e.ffs.WriteFile("/library/New/keeper.mkv", []byte("new"))
	g, err := e.runGroup(func(g *fsjournal.Group) {
		g.Retire("/library/Old/old.mkv", "/library/New/keeper.mkv")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	hold := fileOps(t, e.st)[0].HoldPath
	e.ffs.Crash()
	e.fs.arm("syncdir", "/library/New")
	e.lock.Unlock()
	report, err := e.j.Recover(ctx)
	if !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("recover = %v, want ErrPending", err)
	}
	if len(report.Problems) != 1 || !report.Problems[0].Retry || report.Problems[0].Kind != fsjournal.KindRetire {
		t.Fatalf("problems = %+v", report.Problems)
	}
	// Checked live: an unlink before the keeper flush would be undone by a crash.
	if tree := e.ffs.Tree(); tree["/library/Old/old.mkv"].Content != sha("old") && tree[hold].Content != sha("old") {
		t.Fatalf("the retired file is gone although its keeper is not durable: %v", tree)
	}
	if got := strings.Join(statusesOf(fileOps(t, e.st)), " "); got != "retire:applied" {
		t.Fatalf("ops = %s", got)
	}
}
