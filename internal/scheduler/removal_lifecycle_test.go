package scheduler_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// notReady is the refusal of a blackhole item a downloader writes to again.
var notReady = fmt.Errorf("blackhole item: %w", download.ErrItemNotReady)

// A user's removal of an item of unknown generation (a blackhole's) that the
// client refuses as not ready leaves the job in the queue, never ignored.
// Polls that leave the item out while it is written to end the job as gone,
// not removed, as for any item a blackhole stops listing; the ready item
// listed again is tracked again, as a new queue entry, which nothing
// removes until the user asks again.
func TestARefusedRemovalOfAnItemListedAgainCanBeRemovedAgain(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	id := scheduler.QueueItemID(w.clientID, goldenHash(title))
	w.client.mu.Lock()
	w.client.removeErr = notReady
	w.client.mu.Unlock()
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); !errors.Is(err, download.ErrItemNotReady) {
		t.Fatalf("remove = %v, want it refused as not ready", err)
	}
	w.list()
	for range 2 {
		if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if removed := w.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v before the user asked again", removed)
	}
	queue := w.svc.TrackedDownloads()
	if len(queue) != 1 {
		t.Fatalf("queue = %+v, want the ready item tracked again", queue)
	}
	if err := w.svc.RemoveTrackedDownload(w.ctx, queue[0].QueueID, true, false, true); err != nil {
		t.Fatalf("remove the ready item again = %v", err)
	}
	if removed := w.client.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removed %v, want the ready item", removed)
	}
}
