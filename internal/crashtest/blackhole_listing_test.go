package crashtest

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/download"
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
			Name: "harness/blackhole-removal-listings",
			Seed: func(ctx context.Context, w *World) error {
				return seedBlackholeWatching(ctx, w, filepath.Join(w.Dir, "watch"))
			},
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

// A user's removal of an imported blackhole download refused because the
// watch folder is a library root keeps saying why after the next poll,
// whether or not completed downloads are removed: the poll's own reason
// for leaving the download does not replace it.
func TestTheLibraryRefusalOfARemovalOutlastsThePoll(t *testing.T) {
	for _, removeCompleted := range []bool{false, true} {
		var messages string
		sc := Scenario{
			Name: "harness/blackhole-refusal-after-poll",
			Seed: func(ctx context.Context, w *World) error {
				if err := seedBlackholeWatching(ctx, w, w.Movies); err != nil {
					return err
				}
				w.Client.cfg.RemoveCompletedDownloads = removeCompleted
				_, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = ? WHERE id = ?`, removeCompleted, w.Client.cfg.ID)
				return err
			},
			Setup: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				if err := poll(ctx, svc); err != nil {
					return err
				}
				items, err := w.Client.GetItems(ctx)
				if err != nil {
					return err
				}
				for i := range items {
					items[i].Status, items[i].RemainingSize = download.ItemStatusCompleted, 0
				}
				w.Client.SetItems(items...)
				_, err = w.Store.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET state = 'imported'`)
				return err
			},
			Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				err := svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true)
				if !errors.Is(err, download.ErrWatchFolderInLibrary) {
					return fmt.Errorf("remove = %v, want it refused", err)
				}
				if err := poll(ctx, svc); err != nil {
					return err
				}
				return w.Store.ReaderDB().QueryRowContext(ctx, `SELECT status_messages FROM download_jobs`).Scan(&messages)
			},
			Verify: func(context.Context, *World, *store.Store, *Step) ([]Problem, error) { return nil, nil },
		}
		out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
		if err != nil {
			t.Fatal(err)
		}
		if out.RunErr != nil || out.ClientRemovals != 0 {
			t.Fatalf("remove completed %v: run %v, removals %d", removeCompleted, out.RunErr, out.ClientRemovals)
		}
		if !strings.Contains(messages, "overlaps library root") {
			t.Errorf("remove completed %v: after the poll the job says %s, want why its removal was refused", removeCompleted, messages)
		}
	}
}
