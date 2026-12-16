package scheduler_test

import (
	"errors"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// While a client's reused ID shows both its old and its new item, the
// queue item names both: removing it touches neither. Once the old item
// is gone, the removal removes the new one.
func TestQueueRemovalOfAReusedIDWaitsForTheOlderItemToGo(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.list(w.item(title, download.ItemStatusDownloading, w.at(time.Hour)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(w.rows(`SELECT id FROM download_jobs WHERE state = 'downloading'`)); n != 2 {
		t.Fatalf("live jobs = %d, want the old and the new generation", n)
	}
	queueID := scheduler.QueueItemID(w.clientID, goldenHash(title))
	if err := w.svc.RemoveTrackedDownload(w.ctx, queueID, true, false, true); !errors.Is(err, scheduler.ErrTrackedDownloadAmbiguous) {
		t.Fatalf("remove = %v, want it refused as ambiguous", err)
	}
	if removed := w.client.snapshotRemovals(); len(removed) != 0 {
		t.Fatalf("removed %v while the queue item named two downloads", removed)
	}
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.RemoveTrackedDownload(w.ctx, queueID, true, false, true); err != nil {
		t.Fatalf("remove once the old item is gone = %v", err)
	}
	if removed := w.client.snapshotRemovals(); len(removed) != 1 {
		t.Fatalf("removed = %v, want the new item", removed)
	}
	newer := w.rows(`SELECT state FROM download_jobs WHERE generation = '` + w.at(time.Hour).Format(time.RFC3339Nano) + `'`)
	if len(newer) != 1 || newer[0]["state"] != "removed" {
		t.Fatalf("new generation's job = %v, want removed", newer)
	}
}

// A job of unknown generation does not remove an item another job already
// knows as its own, even when the user asks.
func TestAUserRemovalOfAnUnknownGenerationLeavesAnotherJobsItem(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	id, at := goldenHash(title), w.at(0).Format(time.RFC3339Nano)
	w.exec(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (?, ?, '', 'external', 'movie', ?, 'imported', 't', 't', 't')`, w.clientID, id, w.movie.ID)
	w.exec(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (?, ?, ?, 'external', 'movie', ?, 'ignored', 't', 't', 't')`, w.clientID, id, at, w.movie.ID)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))

	if err := w.svc.RemoveTrackedDownload(w.ctx, scheduler.QueueItemID(w.clientID, id), true, false, true); err == nil {
		t.Fatal("removed another job's item for a job of unknown generation")
	}
	if removed := w.client.snapshotRemovals(); len(removed) != 0 {
		t.Fatalf("removed %v", removed)
	}
}
