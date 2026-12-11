package crashtest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
		Verify: func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) []string {
			var problems []string
			if _, err := os.Stat(filepath.Join(w.DataDir, "stale.telecine.tmp")); !errors.Is(err, fs.ErrNotExist) {
				problems = append(problems, "startup left the data directory's temp file")
			}
			var committed []string
			rows, err := st.ReaderDB().QueryContext(ctx, `SELECT key FROM settings WHERE key LIKE 'self-test:%' ORDER BY key`)
			if err != nil {
				return append(problems, err.Error())
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var k string
				if err := rows.Scan(&k); err != nil {
					return append(problems, err.Error())
				}
				committed = append(committed, k)
			}
			return append(problems, fmt.Sprintf("committed %v", committed))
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
		Verify: func(ctx context.Context, w *World, _ *store.Store, crashedAt *Step) []string {
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return []string{err.Error()}
			}
			_, statErr := os.Stat(r.dir(w))
			return []string{fmt.Sprintf("items=%d payload=%v", len(items), statErr == nil)}
		},
	}
	for abortAt, want := range map[int]string{1: "items=1 payload=true", 0: "items=0 payload=false"} {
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
