package crashtest

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// A removal from a blackhole that writes no blocklist entry has nothing to
// check before it but the removal itself: the watch folder is listed and
// inspected once, not once more ahead of a write that never comes.
func TestABlackholeRemovalWithoutABlocklistListsTheClientOnce(t *testing.T) {
	for _, blocklist := range []bool{false, true} {
		var listings atomic.Int32
		sc := Scenario{
			Name:  "harness/blackhole-removal-listings",
			Seed:  func(ctx context.Context, w *World) error { return seedBlackholeWatching(ctx, w, filepath.Join(w.Dir, "watch")) },
			Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
			Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				w.Client.setListed(func() { listings.Add(1) })
				defer w.Client.setListed(nil)
				return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, blocklist, true)
			},
			Verify: func(context.Context, *World, *store.Store, *Step) ([]Problem, error) { return nil, nil },
		}
		out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
		if err != nil {
			t.Fatal(err)
		}
		if out.RunErr != nil || out.ClientRemovals != 1 {
			t.Fatalf("blocklist %v: run %v, removals %d; want the item removed", blocklist, out.RunErr, out.ClientRemovals)
		}
		want := int32(1)
		if blocklist {
			want = 2 // checked before the blocklist entry, then again before the removal
		}
		if got := listings.Load(); got != want {
			t.Errorf("blocklist %v: the client was listed %d times for one removal, want %d", blocklist, got, want)
		}
	}
}
