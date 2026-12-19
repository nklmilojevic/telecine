package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// queueIDOf is the queue ID of the fixture's queued download titled title.
func (f movieGuardFixture) queueIDOf(t *testing.T, title string) int64 {
	t.Helper()
	for _, td := range f.svc.TrackedDownloads() {
		if td.Title == title {
			return td.QueueID
		}
	}
	t.Fatalf("queue %+v has no %q", f.svc.TrackedDownloads(), title)
	return 0
}

// A read-only client refuses to remove anything. The user's removal is
// then dropped: the job leaves the queue and the download stays, rather
// than the request reporting success while the job stays authorised.
func TestAUserRemovalTheClientRefusesLeavesTheQueue(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	if _, err := f.svc.RefreshMonitoredDownloads(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.client.nextPoll(1<<30, nil, download.ErrReadOnly)
	if err := f.removeFromQueueAndClient(t); err != nil {
		t.Fatalf("remove: %v, want the request dropped", err)
	}
	if got := f.jobStates(t); len(got) != 1 || got[0] != fmt.Sprintf(`ignored gen=%q removal=""`, firstAdded.Format(time.RFC3339Nano)) {
		t.Fatalf("jobs %v, want the refused removal dropped", got)
	}
	if queue := f.svc.TrackedDownloads(); len(queue) != 0 {
		t.Fatalf("queue %+v, want it empty", queue)
	}
	f.client.nextPoll(1<<30, nil, nil)
	if _, err := f.svc.RefreshMonitoredDownloads(context.Background()); err != nil {
		t.Fatal(err)
	}
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v from a read-only client", removed)
	}
}

// A user removal whose delete failed leaves the job authorised and in the
// queue. The user can ask again, or take it back with a queue-only removal.
func TestAUserCanRetryOrTakeBackARemovalWhoseDeleteFailed(t *testing.T) {
	for _, retry := range []bool{true, false} {
		t.Run(fmt.Sprintf("retry=%v", retry), func(t *testing.T) {
			f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
			f.grab(t)
			f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
			if _, err := f.svc.RefreshMonitoredDownloads(context.Background()); err != nil {
				t.Fatal(err)
			}
			f.client.nextPoll(1<<30, nil, errors.New("client unavailable"))
			if err := f.removeFromQueueAndClient(t); err == nil {
				t.Fatal("the delete failed, want the error")
			}
			f.client.nextPoll(1<<30, nil, nil)
			queueID := f.queueIDOf(t, guardItem(firstAdded, download.ItemStatusDownloading).Title)
			if err := f.svc.RemoveTrackedDownload(context.Background(), queueID, retry, false, true); err != nil {
				t.Fatalf("second request: %v", err)
			}
			wantState, wantRemoved := "ignored", 0
			if retry {
				wantState, wantRemoved = "removed", 1
			}
			if got := f.jobStates(t); len(got) != 1 || got[0][:len(wantState)] != wantState {
				t.Fatalf("jobs %v, want %s", got, wantState)
			}
			if removed := f.client.snapshotRemoved(); len(removed) != wantRemoved {
				t.Fatalf("removed %v, want %d removal", removed, wantRemoved)
			}
		})
	}
}

// blockingClient holds a poll's listing until released, or until the
// listing's context ends. entered is buffered, so the first listing is
// held however soon it comes; a listing that finds it full is not.
type blockingClient struct {
	*replacingClient
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

// unblock releases the listing; it may be called more than once.
func (c *blockingClient) unblock() { c.once.Do(func() { close(c.release) }) }

func (c *blockingClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	select {
	case c.entered <- struct{}{}:
		select {
		case <-c.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	default:
	}
	return c.replacingClient.GetItems(ctx)
}

// A queue removal waits for a poll in progress, so the poll never acts on
// the job between the user's authorisation and the client's delete.
func TestAQueueRemovalWaitsForThePollInProgress(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	ctx := context.Background()
	if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	queueID := f.queueIDOf(t, guardItem(firstAdded, download.ItemStatusDownloading).Title)
	blocking := &blockingClient{replacingClient: f.client, entered: make(chan struct{}, 1), release: make(chan struct{})}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: f.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return blocking, nil },
		Clock: func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	polled := make(chan error, 1)
	go func() { _, err := svc.RefreshMonitoredDownloads(bounded); polled <- err }()
	// However the test ends, the listing is released and the poll joined.
	pollDone := false
	t.Cleanup(func() {
		blocking.unblock()
		if !pollDone {
			// The test has already failed; the poll's own error adds nothing.
			if err := <-polled; err != nil {
				t.Logf("poll after the failure: %v", err)
			}
		}
	})
	select {
	case <-blocking.entered:
	case err := <-polled:
		pollDone = true
		t.Fatalf("the poll finished without listing the client: %v", err)
	case <-bounded.Done():
		t.Fatal("timed out waiting for the poll to list the client")
	}
	removed := make(chan error, 1)
	go func() { removed <- svc.RemoveTrackedDownload(bounded, queueID, true, false, true) }()
	select {
	case err := <-removed:
		t.Fatalf("the removal ran during the poll: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	blocking.unblock()
	pollDone = true
	if err := <-polled; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatal(err)
		}
	case <-bounded.Done():
		t.Fatal("timed out waiting for the removal after the poll")
	}
	if got := f.jobStates(t); len(got) != 1 || got[0][:len("removed")] != "removed" {
		t.Fatalf("jobs %v, want the download removed", got)
	}
}

// Authorisation is permission, not proof the client removed anything: a
// single listing that misses the item does not record it removed.
func TestAnAuthorisedRemovalIsRecordedOnlyOnceListingsKeepMissingTheItem(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	ctx := context.Background()
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET state = 'removal_authorised', removal = 'import', generation = ?`,
		firstAdded.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	f.client.setItems()
	for i, want := range []string{"removal_authorised", "removed"} {
		if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if got := f.jobStates(t); len(got) != 1 || got[0][:len(want)] != want {
			t.Fatalf("after %d listings without the item: jobs %v, want %s", i+1, got, want)
		}
	}
}

// A failed download's cleanup authorised while failed-download removal
// was on waits once it is turned off: the download stays.
func TestAnAuthorisedFailedCleanupWaitsWhileTheSettingIsOff(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	ctx := context.Background()
	f.client.setItems(guardItem(firstAdded, download.ItemStatusFailed))
	f.client.nextPoll(1<<30, nil, errors.New("client unavailable"))
	_, _ = f.svc.RefreshMonitoredDownloads(ctx)
	if got := f.jobStates(t); len(got) != 1 || got[0] != fmt.Sprintf(`removal_authorised gen=%q removal="failed"`, firstAdded.Format(time.RFC3339Nano)) {
		t.Fatalf("jobs %v, want the cleanup authorised", got)
	}
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_failed_downloads = 0`); err != nil {
		t.Fatal(err)
	}
	f.client.nextPoll(1<<30, nil, nil)
	if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v with failed-download removal off", removed)
	}
}

// A job of unknown generation (an import recorded before generations
// were) matches whatever the client lists under its ID. When another job
// tracks that item, removing the old job from the queue does not delete
// the other job's download.
func TestRemovingAnUnboundJobLeavesAnotherJobsItem(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	ctx := context.Background()
	if _, err := f.st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs
		(client_id, download_id, client_download_id, generation, origin, media_type, movie_id, release_title, state, added_at, created_at, updated_at)
		VALUES (?, ?, ?, '', 'external', 'movie', ?, 'Dune.Legacy', 'imported', '2026-12-01T00:00:00Z', 't', 't')`,
		f.cfgID, guardID, guardID, f.movie.ID); err != nil {
		t.Fatal(err)
	}
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	legacy := f.queueIDOf(t, "Dune.Legacy")
	if err := f.svc.RemoveTrackedDownload(ctx, legacy, true, false, true); err != nil {
		t.Fatal(err)
	}
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: the other job's download", removed)
	}
	grabbed, err := jobs.Find(ctx, f.st.ReadQueries(), f.cfgID, guardID, firstAdded.Format(time.RFC3339Nano))
	if err != nil || grabbed.State != string(domain.DownloadJobDownloading) {
		t.Fatalf("the grab's job = %+v, %v; want it still downloading", grabbed, err)
	}
	if got := f.jobStates(t); len(got) != 2 || got[0][:len("gone")] != "gone" {
		t.Fatalf("jobs %v, want the unbound job gone", got)
	}
}

// A user's removal of a download whose failed-download cleanup was already
// authorised takes the cleanup over before the client is asked: when the
// delete fails, the next poll retries it as the user's, though
// failed-download removal is off, and the user can still take it back.
func TestAUserRemovalTakesOverAnAuthorisedFailedCleanup(t *testing.T) {
	for _, retry := range []bool{true, false} {
		t.Run(fmt.Sprintf("retry=%v", retry), func(t *testing.T) {
			f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
			f.grab(t)
			ctx := context.Background()
			f.client.setItems(guardItem(firstAdded, download.ItemStatusFailed))
			f.client.nextPoll(1<<30, nil, errors.New("client unavailable"))
			_, _ = f.svc.RefreshMonitoredDownloads(ctx)
			if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_failed_downloads = 0`); err != nil {
				t.Fatal(err)
			}
			if err := f.removeFromQueueAndClient(t); err == nil {
				t.Fatal("the delete failed, want the error")
			}
			if got := f.jobStates(t); len(got) != 1 || got[0] != fmt.Sprintf(`removal_authorised gen=%q removal="user"`, firstAdded.Format(time.RFC3339Nano)) {
				t.Fatalf("jobs %v, want the removal the user's", got)
			}
			f.client.nextPoll(1<<30, nil, nil)
			wantState, wantRemoved := "ignored", 0
			if retry {
				if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
					t.Fatal(err)
				}
				wantState, wantRemoved = "removed", 1
			} else {
				queueID := f.queueIDOf(t, guardItem(firstAdded, download.ItemStatusFailed).Title)
				if err := f.svc.RemoveTrackedDownload(ctx, queueID, false, false, true); err != nil {
					t.Fatalf("taking the removal back: %v", err)
				}
			}
			if got := f.jobStates(t); len(got) != 1 || got[0][:len(wantState)] != wantState {
				t.Fatalf("jobs %v, want %s", got, wantState)
			}
			if removed := f.client.snapshotRemoved(); len(removed) != wantRemoved {
				t.Fatalf("removed %v, want %d removal", removed, wantRemoved)
			}
		})
	}
}

// The client is listed for a user's removal after its blocklist entry is
// written: a torrent re-added under the same hash while that write runs is
// the replacement the listing finds, and it is left alone.
func TestARemoveAndBlocklistLeavesAReplacementAddedDuringTheBlocklistWrite(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	if _, err := f.svc.RefreshMonitoredDownloads(context.Background()); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	f.st.SetCommitHook(func() {
		once.Do(func() { f.client.setItems(guardItem(secondAdded, download.ItemStatusDownloading)) })
	})
	defer f.st.SetCommitHook(nil)
	queue := f.svc.TrackedDownloads()
	if len(queue) != 1 {
		t.Fatalf("queue %+v, want one download", queue)
	}
	if err := f.svc.RemoveTrackedDownload(context.Background(), scheduler.QueueItemID(queue[0].DownloadClientID, queue[0].ID), true, true, true); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: the replacement under the same ID was deleted", removed)
	}
	var blocked int
	if err := f.st.ReaderDB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM blocklist`).Scan(&blocked); err != nil {
		t.Fatal(err)
	}
	if blocked != 1 {
		t.Fatalf("%d blocklist entries, want the user's one", blocked)
	}
}
