package scheduler_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// refusingClient refuses every removal with err.
type refusingClient struct {
	*mockDownloadClient
	err      error
	attempts int
}

func (c *refusingClient) RemoveItem(context.Context, string, bool) error {
	c.attempts++
	return c.err
}

// refusingWorld is a golden movie world whose client refuses removals.
func refusingWorld(t *testing.T, refusal error) (*goldenWorld, *scheduler.Service, *refusingClient, int64) {
	t.Helper()
	w := newGoldenWorld(t, goldenMovie)
	c := &refusingClient{mockDownloadClient: w.client.mockDownloadClient, err: refusal}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: w.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return c, nil },
		RootFolders: []string{w.base + "/movies"}, AllowedDownloadDirs: []string{w.dl}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: w.time,
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
	if _, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	return w, svc, c, scheduler.QueueItemID(w.clientID, goldenHash(title))
}

// A user's removal the client keeps refusing can be dismissed from the
// queue: the job is ignored, its item stays, and no poll retries it.
func TestAStuckRemovalCanBeDismissedFromTheQueue(t *testing.T) {
	w, svc, c, queueID := refusingWorld(t, errors.New("client unavailable"))
	if err := svc.RemoveTrackedDownload(w.ctx, queueID, true, false, true); err == nil {
		t.Fatal("removal reported done while the client refused it")
	}
	// The stuck removal stays in the queue under its ID, shown as failed:
	// it never imported anything.
	if td, ok := svc.TrackedDownloadByQueueID(queueID); !ok || td.State != domain.TrackedDownloadStateFailed {
		t.Fatalf("queue entry %d = %+v (found %v); want it shown as failed", queueID, td, ok)
	}
	if err := svc.RemoveTrackedDownload(w.ctx, queueID, false, false, true); err != nil {
		t.Fatalf("dismissing the stuck removal = %v", err)
	}
	attempts := c.attempts
	if _, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if c.attempts != attempts {
		t.Fatalf("the poll retried a dismissed removal (%d attempts, was %d)", c.attempts, attempts)
	}
	if rows := w.rows(`SELECT state, removal FROM download_jobs`); len(rows) != 1 || rows[0]["state"] != "ignored" || rows[0]["removal"] != "" {
		t.Fatalf("jobs = %v, want the job ignored with no removal", rows)
	}
}

// A client that refuses removal as read-only ends the user's removal: the
// job leaves the queue as a queue-only removal does, and nothing retries.
func TestAReadOnlyRefusalEndsTheRemoval(t *testing.T) {
	w, svc, c, queueID := refusingWorld(t, download.ErrReadOnly)
	if err := svc.RemoveTrackedDownload(w.ctx, queueID, true, false, true); err != nil {
		t.Fatalf("remove = %v", err)
	}
	if rows := w.rows(`SELECT state, removal FROM download_jobs`); len(rows) != 1 || rows[0]["state"] != "ignored" || rows[0]["removal"] != "" {
		t.Fatalf("jobs = %v, want the job ignored with no removal", rows)
	}
	attempts := c.attempts
	if _, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if c.attempts != attempts || len(svc.TrackedDownloads()) != 0 {
		t.Fatalf("after a read-only refusal: %d removal attempts (was %d), queue %v", c.attempts, attempts, svc.TrackedDownloads())
	}
}
