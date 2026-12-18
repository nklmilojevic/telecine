package scheduler_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// While the queue shows both the old and the new job of a client's reused
// ID (the client itself lists only the new item), each job has its own
// queue entry, which stays its own. Removing the old job's
// entry, once or again after its job ended, never touches the new item;
// removing the new job's entry removes it.
func TestQueueRemovalOfAReusedIDReachesOnlyTheRowsJob(t *testing.T) {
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
	oldID := scheduler.QueueItemID(w.clientID, goldenHash(title))
	var newID int64
	for _, td := range w.svc.TrackedDownloads() {
		if td.QueueID != oldID {
			newID = td.QueueID
		}
	}
	if newID == 0 {
		t.Fatalf("queue = %+v, want the new job under its own queue ID", w.svc.TrackedDownloads())
	}
	if err := w.svc.RemoveTrackedDownload(w.ctx, oldID, true, false, true); err != nil {
		t.Fatalf("remove the old job's entry = %v", err)
	}
	if removed := w.client.snapshotRemovals(); len(removed) != 0 {
		t.Fatalf("removed %v for the old job, whose item the client no longer has", removed)
	}
	// A repeated request for the old row, whose job has ended, reaches
	// nothing: the old row's ID never passes to the new job.
	if err := w.svc.RemoveTrackedDownload(w.ctx, oldID, true, false, true); !errors.Is(err, scheduler.ErrTrackedDownloadNotFound) {
		t.Fatalf("remove by the old row's entry again = %v, want not found", err)
	}
	if removed := w.client.snapshotRemovals(); len(removed) != 0 {
		t.Fatalf("removed %v for the old row's ended job", removed)
	}
	if queue := w.svc.TrackedDownloads(); len(queue) != 1 || queue[0].QueueID != newID {
		t.Fatalf("queue = %+v, want only the new job, under the ID it was shown with", queue)
	}
	if err := w.svc.RemoveTrackedDownload(w.ctx, newID, true, false, true); err != nil {
		t.Fatalf("remove the new job's entry = %v", err)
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

	if err := w.svc.RemoveTrackedDownload(w.ctx, scheduler.QueueItemID(w.clientID, id), true, false, true); err != nil {
		t.Fatalf("remove = %v", err)
	}
	if removed := w.client.snapshotRemovals(); len(removed) != 0 {
		t.Fatalf("removed another job's item for a job of unknown generation: %v", removed)
	}
	if rows := w.rows(`SELECT state FROM download_jobs WHERE generation = '` + at + `'`); len(rows) != 1 || rows[0]["state"] != "ignored" {
		t.Fatalf("the item's own job = %v, want it untouched", rows)
	}
}

// A client that starts naming a generation before the poll has seen it
// lists an item that neither the old imported job nor the newer failed
// one under the ID is: the failed one cannot bind it and the older one
// came before it. Removing the old job's row leaves that item alone.
func TestRemovingAnOlderRowLeavesAnItemNoJobOwnsYet(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	id := goldenHash(title)
	w.exec(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (?, ?, '', 'external', 'movie', ?, 'imported', 't', 't', 't')`, w.clientID, id, w.movie.ID)
	w.exec(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (?, ?, '', 'external', 'movie', ?, 'failed', 't', 't', 't')`, w.clientID, id, w.movie.ID)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))

	if err := w.svc.RemoveTrackedDownload(w.ctx, scheduler.QueueItemID(w.clientID, id), true, false, true); err != nil {
		t.Fatalf("remove = %v", err)
	}
	if removed := w.client.snapshotRemovals(); len(removed) != 0 {
		t.Fatalf("removed an item no job owns yet for the older row: %v", removed)
	}
	if rows := w.rows(`SELECT state FROM download_jobs WHERE generation <> ''`); len(rows) != 0 {
		t.Fatalf("jobs bound to the listed generation = %v, want none", rows)
	}
}

// A client that still has an item it is not ready to remove keeps it: the
// user's removal is refused and dropped, as a read-only client's is, and
// nothing records the item removed, even once polls stop listing it while
// it is being written to.
func TestAUserRemovalOfAnItemNotReadyRemovesNothing(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.client.mu.Lock()
	w.client.removeErr = fmt.Errorf("blackhole item: %w", download.ErrItemNotReady)
	w.client.mu.Unlock()
	id := scheduler.QueueItemID(w.clientID, goldenHash(title))
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); !errors.Is(err, download.ErrItemNotReady) {
		t.Fatalf("remove = %v, want it refused as not ready", err)
	}
	if rows := w.rows(`SELECT state FROM download_jobs WHERE state IN ('removed', 'gone')`); len(rows) != 0 {
		t.Fatalf("jobs %v recorded as removed for an item the client kept", rows)
	}
	if removed := w.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v, want nothing", removed)
	}
	// The listing leaves the item out while it is written to.
	w.list()
	for range 2 {
		if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	rows := w.rows(`SELECT state, removal, coalesce(removed_at, '') AS removed_at FROM download_jobs`)
	if len(rows) != 1 || rows[0]["state"] == "removed" || rows[0]["removal"] != "" || rows[0]["removed_at"] != "" {
		t.Fatalf("jobs %v after the item went unlisted, want none recorded removed and no removal left authorised", rows)
	}
}

// An import's removal the client refuses as not ready is not left
// authorised: polls that no longer list the item, while it is written to,
// do not take it for removed.
func TestAnImportsRemovalOfAnItemNotReadyIsNotRecordedOnLaterPolls(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	w.client.removeErr = fmt.Errorf("blackhole item: %w", download.ErrItemNotReady)
	w.removals(true, false)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	if err := goldenMovie.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	_, _ = w.svc.RefreshMonitoredDownloads(w.ctx)
	if removed := w.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v, want the item kept", removed)
	}
	w.list()
	for range 2 {
		if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	rows := w.rows(`SELECT state, removal, coalesce(removed_at, '') AS removed_at FROM download_jobs`)
	if len(rows) != 1 || rows[0]["state"] == "removed" || rows[0]["removed_at"] != "" {
		t.Fatalf("jobs %v after the item went unlisted, want none recorded removed", rows)
	}
}
