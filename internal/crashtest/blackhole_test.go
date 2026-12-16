package crashtest

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// A blackhole deletes its items from its watch folder itself, outside the
// journal: when that folder is a library root, the user's removal from the
// queue removes nothing and says why.
func TestABlackholeWatchingTheLibraryRemovesNothing(t *testing.T) {
	sc := Scenario{
		Name: "harness/blackhole-in-library",
		Seed: func(ctx context.Context, w *World) error {
			w.Client.cfg.Kind = domain.DownloadClientKindBlackhole
			w.Client.cfg.Settings = domain.BlackholeSettings{Folder: w.Movies, WatchFolder: w.Movies, Protocol: domain.ProtocolTorrent}
			if _, err := addArrival(ctx, w); err != nil {
				return err
			}
			return offerDownloading(w, arrival1080, "movies")
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true)
		},
		Verify: func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, arrival1080.id) }) {
				return []Problem{{"blackhole", "the item was removed from a watch folder that is a library root"}}, nil
			}
			var messages string
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT status_messages FROM download_jobs WHERE download_id = ?`, strings.ToUpper(arrival1080.id)).Scan(&messages); err != nil {
				return nil, err
			}
			if !strings.Contains(messages, "overlaps library root") {
				return []Problem{{"blackhole", "the job does not say why it was kept: " + messages}}, nil
			}
			return nil, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 || len(out.Violations) != 0 || out.RunErr != nil {
		t.Fatalf("removals %d, violations %v, run %v; want the item kept", out.ClientRemovals, out.Violations, out.RunErr)
	}
}
