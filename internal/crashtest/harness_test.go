package crashtest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func invariantsOf(vs []invariants.Violation) []invariants.Invariant {
	var out []invariants.Invariant
	for _, v := range vs {
		out = append(out, v.Invariant)
	}
	return out
}

// A stopped process runs nothing after the abort point, not even deferred
// cleanup; the restarted database holds exactly the transactions committed
// before it; recovery runs against the application data directory.
func TestCrashStopsTheProcessAtTheAbortPointWithoutRunningDeferredCleanup(t *testing.T) {
	const content = "media that must survive"
	commit := func(ctx context.Context, w *World, n int) error {
		return w.Store.WithTx(ctx, func(q *sqlc.Queries) error {
			_, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: fmt.Sprintf("self-test:%d", n), ValueJson: "{}", UpdatedAt: ""})
			return err
		})
	}
	sc := Scenario{
		Name: "harness/self-test",
		Seed: func(_ context.Context, w *World) error {
			return w.WriteFile(filepath.Join(w.Movies, "kept.mkv"), content)
		},
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			if err := w.WriteFile(filepath.Join(w.DataDir, "stale.telecine.tmp"), "partial"); err != nil {
				return err
			}
			if err := commit(ctx, w, 1); err != nil {
				return err
			}
			backup := filepath.Join(w.Movies, "kept.mkv.telecine.bak")
			if err := w.WriteFile(backup, content); err != nil {
				return err
			}
			defer func() { _ = os.Remove(backup) }()
			if err := commit(ctx, w, 2); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(w.Movies, "kept.mkv")); err != nil {
				return err
			}
			return commit(ctx, w, 3)
		},
		Keepers: []invariants.Keeper{{Name: "kept", SHA256: ContentSum(content)}},
		Verify: func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
			var problems []Problem
			if _, err := os.Stat(filepath.Join(w.DataDir, "stale.telecine.tmp")); !errors.Is(err, fs.ErrNotExist) {
				problems = append(problems, Problem{"data dir", "startup left the data directory's temp file"})
			}
			var committed []string
			rows, err := st.ReaderDB().QueryContext(ctx, `SELECT key FROM settings WHERE key LIKE 'self-test:%' ORDER BY key`)
			if err != nil {
				return nil, err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var k string
				if err := rows.Scan(&k); err != nil {
					return nil, err
				}
				committed = append(committed, k)
			}
			return append(problems, Problem{"committed rows", fmt.Sprintf("committed %v", committed)}), rows.Err()
		},
	}

	want := map[int]struct {
		invariants []invariants.Invariant
		committed  string
	}{
		0: {[]invariants.Invariant{invariants.I2VerifiedKeeper}, "committed [self-test:1 self-test:2 self-test:3]"},
		1: {nil, "committed []"},
		2: {[]invariants.Invariant{invariants.I4RecoveryComplete}, "committed [self-test:1]"},
		3: {[]invariants.Invariant{invariants.I4RecoveryComplete}, "committed [self-test:1 self-test:2]"},
	}
	for abortAt := 0; abortAt <= 3; abortAt++ {
		out, steps, err := Run(context.Background(), t.TempDir(), sc, abortAt)
		if err != nil {
			t.Fatal(err)
		}
		wantSteps := abortAt
		if abortAt == 0 {
			wantSteps = 3
		}
		if len(steps) != wantSteps {
			t.Fatalf("abort %d: reached %d steps", abortAt, len(steps))
		}
		var found []invariants.Violation
		var post []string
		for _, v := range out.Violations {
			if v.Invariant == Postcondition {
				post = append(post, v.Detail)
			} else {
				found = append(found, v)
			}
		}
		if got := invariantsOf(found); !slices.Equal(got, want[abortAt].invariants) {
			t.Errorf("abort at %d: violations %v, want %v", abortAt, found, want[abortAt].invariants)
		}
		if !slices.Equal(post, []string{want[abortAt].committed}) {
			t.Errorf("abort at %d: %v, want only %q", abortAt, post, want[abortAt].committed)
		}
	}
}

// Stopping at a client removal leaves the client exactly as it was: the item
// is still listed and its files are still there.
func TestAbortAtAClientRemovalLeavesTheItemAndItsFiles(t *testing.T) {
	r := movieRelease("ITEM", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	sc := Scenario{
		Name: "harness/client-remove",
		Seed: func(_ context.Context, w *World) error { return r.offer(w, "movies", false) },
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			return w.Client.RemoveItem(ctx, r.id, true)
		},
		Verify: func(ctx context.Context, w *World, _ *store.Store, crashedAt *Step) ([]Problem, error) {
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			// The payload is the seeded video's bytes, not just its directory.
			payload := "absent"
			b, err := os.ReadFile(filepath.Join(r.dir(w), r.title+".mkv"))
			switch {
			case err == nil && string(b) == r.videos[r.title+".mkv"]:
				payload = "intact"
			case err == nil:
				payload = "changed"
			case !errors.Is(err, fs.ErrNotExist):
				return nil, err
			}
			return []Problem{{"client state", fmt.Sprintf("items=%d payload=%s", len(items), payload)}}, nil
		},
	}
	// Nothing proves this download imported: the finished removal must be
	// reported as I3, the one stopped before it must not.
	for abortAt, want := range map[int]string{1: "items=1 payload=intact", 0: "items=0 payload=absent"} {
		out, _, err := Run(context.Background(), t.TempDir(), sc, abortAt)
		if err != nil {
			t.Fatal(err)
		}
		var post []string
		for _, v := range out.Violations {
			if v.Invariant == Postcondition {
				post = append(post, v.Detail)
			}
		}
		if !slices.Equal(post, []string{want}) {
			t.Errorf("abort at %d: %v, want %q", abortAt, post, want)
		}
		if got, wantI3 := slices.Contains(invariantsOf(out.Violations), invariants.I3RemovalProof), abortAt == 0; got != wantI3 {
			t.Errorf("abort at %d: I3 reported = %v, want %v (%v)", abortAt, got, wantI3, out.Violations)
		}
		if wantRemovals := map[int]int{0: 1, 1: 0}[abortAt]; out.ClientRemovals != wantRemovals {
			t.Errorf("abort at %d: %d finished removals, want %d", abortAt, out.ClientRemovals, wantRemovals)
		}
	}
}

// Removing only the client entry leaves the payload, so it is not a finished
// removal of the download.
func TestRemovingOnlyTheClientEntryIsNotADownloadRemoval(t *testing.T) {
	r := movieRelease("ITEM", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	sc := Scenario{
		Name: "harness/client-remove-entry",
		Seed: func(_ context.Context, w *World) error { return r.offer(w, "movies", false) },
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			return w.Client.RemoveItem(ctx, r.id, false)
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 {
		t.Errorf("%d finished removals, want 0", out.ClientRemovals)
	}
}

func TestRestartFailsWithoutThePrimaryDatabase(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "restarted")
	if _, err := reopenCopy(context.Background(), filepath.Join(dir, "missing", "telecine.db"), dst); err == nil {
		t.Fatal("reopening a missing database succeeded")
	}
	if _, err := os.Stat(filepath.Join(dst, "telecine.db")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("restart created a database: %v", err)
	}
}

// A run that fails before its scenario starts still closes the store it opened.
func TestRunClosesTheStoreWhenSeedOrSetupFails(t *testing.T) {
	fail := errors.New("fixture failure")
	for name, sc := range map[string]func(**store.Store) Scenario{
		"seed": func(held **store.Store) Scenario {
			return Scenario{Seed: func(_ context.Context, w *World) error { *held = w.Store; return fail }}
		},
		"setup": func(held **store.Store) Scenario {
			return Scenario{Setup: func(_ context.Context, w *World, _ *scheduler.Service) error { *held = w.Store; return fail }}
		},
	} {
		var held *store.Store
		if _, _, err := Run(context.Background(), t.TempDir(), sc(&held), 0); !errors.Is(err, fail) {
			t.Fatalf("%s: Run = %v, want the fixture failure", name, err)
		}
		if err := held.WriterDB().PingContext(context.Background()); err == nil {
			t.Errorf("%s: the store is still open after Run returned", name)
		}
	}
}

// Like qBittorrent, the fake client offers a completed torrent for removal
// only once it is stopped, which is also when its files may be moved; a
// completed usenet job is always removable.
func TestOnlyStoppedTorrentsAndCompletedUsenetJobsAreRemovable(t *testing.T) {
	w, err := newWorld(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Store.Close() }()
	seeding := w.CompletedItem("A", "a", "/dl/a", w.Now, "movies", false)
	stopped := w.CompletedItem("B", "b", "/dl/b", w.Now, "movies", true)
	if seeding.CanBeRemoved || seeding.CanMoveFiles || !stopped.CanBeRemoved || !stopped.CanMoveFiles {
		t.Fatalf("seeding %+v, stopped %+v", seeding, stopped)
	}
	if err := w.UseUsenetClient(context.Background()); err != nil {
		t.Fatal(err)
	}
	if job := w.CompletedItem("C", "c", "/dl/c", w.Now, "movies", false); !job.CanBeRemoved {
		t.Fatalf("completed usenet job %+v is not removable", job)
	}
}

func TestStepDetailsAreRelativeToTheWorldIncludingDotDotNames(t *testing.T) {
	c := NewCrasher("/world", 0)
	for in, want := range map[string]string{
		"/world/..extras/a.mkv": "..extras/a.mkv",
		"/world/movies/a.mkv":   "movies/a.mkv",
		"/elsewhere/a.mkv":      "/elsewhere/a.mkv",
		"/world":                ".",
	} {
		if got := c.rel(in); got != want {
			t.Errorf("rel(%q) = %q, want %q", in, got, want)
		}
	}
}

// After a crash, the restart's callbacks change files on the machine, not
// through the crashed process's filesystem, whose changes park forever.
func TestRestartCallbacksChangeFilesOnTheMachine(t *testing.T) {
	mkdir := func(w *World, name string) error {
		done := make(chan error, 1)
		go func() {
			d, err := w.FS.OpenDir(w.Movies, ".")
			if err == nil {
				err = errors.Join(d.Mkdir(name, 0o750), d.Close())
			}
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			return fmt.Errorf("creating %q through the world's filesystem never returned", name)
		}
	}
	sc := Scenario{
		Name: "harness/restart-filesystem",
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			return w.Store.WithTx(ctx, func(q *sqlc.Queries) error {
				_, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "self-test", ValueJson: "{}", UpdatedAt: ""})
				return err
			})
		},
		BeforeRecovery: func(_ context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
			return nil, mkdir(w, "before-recovery")
		},
		Verify: func(_ context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
			return nil, mkdir(w, "verify")
		},
	}
	dir := t.TempDir()
	out, steps, err := Run(context.Background(), dir, sc, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || out.Step == nil || len(out.Violations) != 0 {
		t.Fatalf("steps %v, crashed at %v, violations %v; want a crash at the commit and nothing else", steps, out.Step, out.Violations)
	}
	// Each callback ran, and changed the machine's files.
	for _, name := range []string{"before-recovery", "verify"} {
		if info, err := os.Stat(filepath.Join(dir, "movies", name)); err != nil || !info.IsDir() {
			t.Errorf("%s did not make its folder: %v", name, err)
		}
	}
}

// trackedFS counts the directories opened through one filesystem the
// scenario configured.
type trackedFS struct {
	fsjournal.FS
	mu     sync.Mutex
	opened int
}

func (f *trackedFS) OpenDir(root, rel string) (fsjournal.Dir, error) {
	f.mu.Lock()
	f.opened++
	f.mu.Unlock()
	return f.FS.OpenDir(root, rel)
}

func (f *trackedFS) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened
}

// The filesystem a scenario configures is the machine's: the crashed run,
// the restart's callbacks, recovery and the resumed run all use the one
// instance, so what a stateful fake learned before the crash is there
// after it.
func TestTheConfiguredFilesystemIsTheSameMachineAcrossTheRestart(t *testing.T) {
	var made []*trackedFS
	runs, beforeRecovery := 0, 0
	open := func(w *World) error {
		d, err := w.FS.OpenDir(w.Movies, ".")
		if err != nil {
			return err
		}
		return d.Close()
	}
	sc := Scenario{
		Name:   "harness/restart-same-machine",
		Resume: true,
		Configure: func(_ *World, cfg *importer.Config) {
			f := &trackedFS{FS: fsjournal.OS{}}
			made = append(made, f)
			cfg.FS = f
		},
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			runs++
			// Recovery ran between BeforeRecovery and the resumed run, and
			// opened what it recovers through the machine's filesystem.
			if runs == 2 && made[0].count() <= beforeRecovery {
				return fmt.Errorf("recovery opened nothing through the configured filesystem: %d opens before it and %d after", beforeRecovery, made[0].count())
			}
			if err := open(w); err != nil {
				return err
			}
			return w.Store.WithTx(ctx, func(q *sqlc.Queries) error {
				_, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "self-test", ValueJson: "{}", UpdatedAt: ""})
				return err
			})
		},
		BeforeRecovery: func(_ context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
			err := open(w)
			beforeRecovery = made[0].count()
			return nil, err
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out.Step == nil || len(out.Violations) != 0 {
		t.Fatalf("crashed at %v, violations %v; want a crash at the commit and nothing else", out.Step, out.Violations)
	}
	if len(made) == 0 || made[0].count() < 3 {
		var counts []int
		for _, f := range made {
			counts = append(counts, f.count())
		}
		t.Fatalf("directories opened through each configured filesystem %v, want the crashed run, the restart and the resumed run each to open one through the first", counts)
	}
	for i, f := range made[1:] {
		if n := f.count(); n != 0 {
			t.Errorf("configured filesystem %d of %d was used for %d opens, want only the first", i+2, len(made), n)
		}
	}
}
