package crashtest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A stopped process runs nothing after the abort point, not even deferred
// cleanup, and the checker sees exactly what it left behind.
func TestCrashStopsTheProcessAtTheAbortPointWithoutRunningDeferredCleanup(t *testing.T) {
	const content = "media that must survive"
	commit := func(ctx context.Context, w *World) error {
		return w.Store.WithTx(ctx, func(*sqlc.Queries) error { return nil })
	}
	sc := Scenario{
		Name: "harness/self-test",
		Seed: func(_ context.Context, w *World) error {
			return w.WriteFile(filepath.Join(w.Movies, "kept.mkv"), content)
		},
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			if err := commit(ctx, w); err != nil {
				return err
			}
			backup := filepath.Join(w.Movies, "kept.mkv.telecine.bak")
			if err := w.WriteFile(backup, content); err != nil {
				return err
			}
			defer func() { _ = os.Remove(backup) }()
			if err := commit(ctx, w); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(w.Movies, "kept.mkv")); err != nil {
				return err
			}
			return commit(ctx, w)
		},
		Keepers: []invariants.Keeper{{Name: "kept", SHA256: ContentSum(content)}},
	}

	want := map[int][]invariants.Invariant{
		0: {invariants.I2VerifiedKeeper},
		1: nil,
		2: {invariants.I4RecoveryComplete},
		3: {invariants.I4RecoveryComplete},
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
		var got []invariants.Invariant
		for _, v := range out.Violations {
			got = append(got, v.Invariant)
		}
		if !slices.Equal(got, want[abortAt]) {
			t.Errorf("abort at %d: violations %v, want %v", abortAt, out.Violations, want[abortAt])
		}
	}
}
