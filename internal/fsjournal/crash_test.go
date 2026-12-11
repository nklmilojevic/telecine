package fsjournal_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var roots = []string{"/library", "/library2", "/downloads"}

type scenario struct {
	name   string
	mounts []string
	files  map[string]string
	before []catalogEntry
	build  func(g *fsjournal.Group)
	after  []catalogEntry
	// gone lists contents the group may delete: each maps to the path that
	// must hold its superseding file, or "" when nothing supersedes it.
	gone map[string]string
}

func scenarios() []scenario {
	const (
		dl     = "/downloads/Movie.2020.1080p/movie.mkv"
		lib    = "/library/Movie (2020)/Movie (2020).mkv"
		oldLib = "/library/Movie (2020)/Movie (2020) SD.mkv"
	)
	return []scenario{
		{
			name:   "place_copy_across_devices_then_remove_source",
			mounts: []string{"/downloads"},
			files:  map[string]string{dl: "new release"},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
				g.RemoveSource(dl, lib)
			},
			after: []catalogEntry{{lib, "new release"}},
		},
		{
			name:  "place_hardlink_keeps_source",
			files: map[string]string{dl: "new release"},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
			},
			after: []catalogEntry{{lib, "new release"}},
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
			gone:  map[string]string{"old release": lib},
		},
		{
			name:   "retire_upgraded_file_at_the_same_path",
			files:  map[string]string{dl: "better release", lib: "old release"},
			before: []catalogEntry{{lib, "old release"}},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
				g.Retire(lib, lib)
			},
			after: []catalogEntry{{lib, "better release"}},
			gone:  map[string]string{"old release": lib},
		},
		{
			name:   "rename_into_new_directory",
			files:  map[string]string{oldLib: "release"},
			before: []catalogEntry{{oldLib, "release"}},
			build: func(g *fsjournal.Group) {
				g.Rename(oldLib, "/library/Movie (2020)/Extras/Renamed.mkv")
			},
			after: []catalogEntry{{"/library/Movie (2020)/Extras/Renamed.mkv", "release"}},
		},
		{
			name:   "move_dir_to_another_root",
			files:  map[string]string{lib: "release", "/library/Movie (2020)/Movie (2020).en.srt": "subs"},
			before: []catalogEntry{{lib, "release"}},
			build: func(g *fsjournal.Group) {
				g.MoveDir("/library/Movie (2020)", "/library2/Movie (2020)")
			},
			after: []catalogEntry{{"/library2/Movie (2020)/Movie (2020).mkv", "release"}},
		},
		{
			name:   "remove_deleted_file",
			files:  map[string]string{lib: "release", "/library/Movie (2020)/keep.nfo": "nfo"},
			before: []catalogEntry{{lib, "release"}},
			build: func(g *fsjournal.Group) {
				g.Remove(lib)
			},
			gone: map[string]string{"release": ""},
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

type env struct {
	t   *testing.T
	sc  scenario
	ffs *faultfs.FS
	st  *store.Store
	// parked is true when a goroutine stopped inside a transaction of st.
	parked bool
	// release lets parked goroutines run on once the test is over.
	release chan struct{}
}

func newEnv(t *testing.T, sc scenario) *env {
	t.Helper()
	ffs := faultfs.New(sc.mounts...)
	for _, r := range roots {
		ffs.WriteFile(r+"/.keep", nil)
	}
	for p, c := range sc.files {
		ffs.WriteFile(p, []byte(c))
	}
	st := openStore(t)
	if err := st.WithTx(context.Background(), func(q *sqlc.Queries) error {
		return setCatalog(context.Background(), q, sc.before)
	}); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return &env{t: t, sc: sc, ffs: ffs, st: st, release: release}
}

// abortable runs fn with every filesystem call and every transaction commit
// counted as a faultfs step. A commit at or after the crash step parks its
// goroutine until the test ends, so nothing after the crash reaches the
// database the test goes on to use.
func (e *env) abortable(fn func() (fsjournal.Report, error)) (fsjournal.Report, error) {
	parked := make(chan struct{}, 1)
	e.st.SetCommitHook(func() {
		if e.ffs.Step() != nil {
			parked <- struct{}{}
			<-e.release
		}
	})
	type result struct {
		report fsjournal.Report
		err    error
	}
	done := make(chan result, 1)
	go func() {
		r, err := fn()
		done <- result{r, err}
	}()
	select {
	case r := <-done:
		e.st.SetCommitHook(nil)
		return r.report, r.err
	case <-parked:
		e.parked = true
		return fsjournal.Report{}, faultfs.ErrCrashed
	}
}

// run performs the whole protocol for the scenario.
func (e *env) run(ctx context.Context) (fsjournal.Report, error) {
	st := e.st
	return e.abortable(func() (fsjournal.Report, error) {
		j := fsjournal.New(st, e.ffs)
		lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(movieID))
		if err != nil {
			return fsjournal.Report{}, err
		}
		defer lock.Unlock()
		g, err := j.Begin(ctx, lock, 0)
		if err != nil {
			return fsjournal.Report{}, err
		}
		defer func() { _, _ = g.Close(ctx) }()
		e.sc.build(g)
		if err := g.Intend(ctx); err != nil {
			return fsjournal.Report{}, err
		}
		if err := g.Apply(ctx); err != nil {
			return fsjournal.Report{}, err
		}
		if err := g.Commit(ctx, func(q *sqlc.Queries) error { return setCatalog(ctx, q, e.sc.after) }); err != nil {
			return fsjournal.Report{}, err
		}
		return g.Finish(ctx)
	})
}

// restart simulates the process dying: unsynced filesystem state is lost and
// a copy of the database files is opened, as the crash harness does, since a
// parked goroutine may still hold the old store.
func (e *env) restart() {
	e.t.Helper()
	e.ffs.Crash()
	src := e.st.Path()
	if !e.parked {
		if err := e.st.Close(); err != nil {
			e.t.Fatalf("close store: %v", err)
		}
	}
	dst := filepath.Join(e.t.TempDir(), filepath.Base(src))
	for _, suffix := range []string{"", "-wal"} {
		if _, err := os.Stat(src + suffix); err == nil {
			copyFile(e.t, src+suffix, dst+suffix)
		}
	}
	e.st, e.parked = reopen(e.t, dst), false
}

func (e *env) recover(ctx context.Context, failAt int) (fsjournal.Report, error) {
	e.ffs.FailAt(failAt)
	st := e.st
	return e.abortable(func() (fsjournal.Report, error) {
		return fsjournal.New(st, e.ffs).Recover(ctx, roots)
	})
}

func (e *env) committed() bool {
	for _, op := range fileOps(e.t, e.st) {
		if op.Status == "applied" || op.Status == "done" {
			return true
		}
	}
	return false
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

func contents(tree map[string]faultfs.Entry) map[string]bool {
	out := make(map[string]bool)
	for _, e := range tree {
		if !e.Dir {
			out[e.Content] = true
		}
	}
	return out
}

// checkNoLoss asserts I2 on a durable state: every original file still
// exists somewhere unless the group committed and its superseding file is
// at its final path.
func (e *env) checkNoLoss(when string) {
	e.t.Helper()
	tree := e.ffs.Tree()
	have := contents(tree)
	committed := e.committed()
	want := catalogOf(e.sc.after)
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
}

// checkRecovered asserts I1 and I4 after recovery, and that the outcome is
// exactly the old or the new state.
func (e *env) checkRecovered(when string, report fsjournal.Report, finalFiles map[string]string) {
	e.t.Helper()
	if len(report.Problems) != 0 {
		e.t.Fatalf("%s: recovery kept files: %v", when, report.Problems)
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
	initial := make(map[string]string)
	for p, c := range e.sc.files {
		initial[p] = sha(c)
	}
	got := files(tree)
	if e.committed() {
		if !maps.Equal(cat, catalogOf(e.sc.after)) || !maps.Equal(got, finalFiles) {
			e.t.Fatalf("%s: committed group not rolled forward:\ncatalog %v\nfiles %v\nwant %v", when, cat, got, finalFiles)
		}
	} else if !maps.Equal(cat, catalogOf(e.sc.before)) || !maps.Equal(got, initial) {
		e.t.Fatalf("%s: uncommitted group not rolled back:\ncatalog %v\nfiles %v\nwant %v", when, cat, got, initial)
	}
}

type snapshot struct {
	tree    map[string]faultfs.Entry
	ops     []sqlc.FileOp
	catalog map[string]string
}

func (e *env) snapshot() snapshot {
	return snapshot{tree: e.ffs.Tree(), ops: fileOps(e.t, e.st), catalog: catalog(e.t, e.st)}
}

// checkIdempotent asserts I5: a second recovery changes nothing.
func (e *env) checkIdempotent(ctx context.Context, when string) {
	e.t.Helper()
	before := e.snapshot()
	report, err := e.recover(ctx, 0)
	if err != nil {
		e.t.Fatalf("%s: second recovery: %v", when, err)
	}
	if report.RolledBack+report.RolledForward+len(report.Problems)+len(report.RemovedTemp) != 0 {
		e.t.Fatalf("%s: I5: second recovery did work: %+v", when, report)
	}
	if after := e.snapshot(); !reflect.DeepEqual(before, after) {
		e.t.Fatalf("%s: I5: second recovery changed state", when)
	}
}

func TestEveryAbortPointRecoversToOldOrNewState(t *testing.T) {
	ctx := context.Background()
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			clean := newEnv(t, sc)
			report, err := clean.run(ctx)
			if err != nil {
				t.Fatalf("fault-free run: %v", err)
			}
			if len(report.Problems) != 0 {
				t.Fatalf("fault-free run kept files: %v", report.Problems)
			}
			steps := clean.ffs.Steps()
			clean.restart()
			finalFiles := files(clean.ffs.Tree())
			if !maps.Equal(catalog(t, clean.st), catalogOf(sc.after)) {
				t.Fatalf("fault-free run catalog = %v", catalog(t, clean.st))
			}
			for _, e := range sc.after {
				if finalFiles[e.Path] != sha(e.Content) {
					t.Fatalf("fault-free run did not leave %q durable: %v", e.Path, finalFiles)
				}
			}

			// steps+1 crashes after the last step: only unsynced state is lost.
			for n := 1; n <= steps+1; n++ {
				e := newEnv(t, sc)
				e.ffs.FailAt(n)
				_, err := e.run(ctx)
				if n <= steps && !errors.Is(err, faultfs.ErrCrashed) {
					t.Fatalf("abort at step %d/%d: run returned %v, want crash", n, steps, err)
				}
				e.restart()
				when := "abort at step " + strconv.Itoa(n)
				e.checkNoLoss(when + " before recovery")

				// Recovery itself may crash: each retry crashes one step
				// later than the last, so every recovery step is hit once.
				for m := 1; ; m++ {
					report, err := e.recover(ctx, m)
					if err == nil {
						e.ffs.FailAt(0)
						e.checkRecovered(when, report, finalFiles)
						break
					}
					if !errors.Is(err, faultfs.ErrCrashed) {
						t.Fatalf("%s: recovery: %v", when, err)
					}
					e.restart()
					e.checkNoLoss(when + ", recovery abort at step " + strconv.Itoa(m))
				}
				e.checkNoLoss(when + " after recovery")
				e.checkIdempotent(ctx, when)
			}
		})
	}
}
