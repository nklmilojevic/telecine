package scheduler_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// replacingClient lists its item for the first swapAt listings of a poll,
// then a replacement under the same ID, as a client does when the user
// re-adds the download between the poll's listing and the removal.
type replacingClient struct {
	*mockDownloadClient
	mu          sync.Mutex
	listed      int
	swapAt      int
	replacement *download.DownloadItem
	removeErr   error
}

func (c *replacingClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	c.mu.Lock()
	c.listed++
	swap := c.replacement != nil && c.listed > c.swapAt
	replacement := c.replacement
	c.mu.Unlock()
	if swap {
		return []download.DownloadItem{*replacement}, nil
	}
	return c.mockDownloadClient.GetItems(ctx)
}

func (c *replacingClient) RemoveItem(ctx context.Context, downloadID string, deleteData bool) error {
	c.mu.Lock()
	err := c.removeErr
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return c.mockDownloadClient.RemoveItem(ctx, downloadID, deleteData)
}

// nextPoll starts counting listings again, for a poll that lists the
// original item and then the replacement.
func (c *replacingClient) nextPoll(swapAt int, replacement *download.DownloadItem, removeErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listed, c.swapAt, c.replacement, c.removeErr = 0, swapAt, replacement, removeErr
}

type movieGuardFixture struct {
	st     *store.Store
	movie  sqlc.Movie
	client *replacingClient
	svc    *scheduler.Service
	cfgID  int64
}

const guardID = "GUARDDOWNLOADID"

func newMovieGuardFixture(t *testing.T, kind domain.DownloadClientKind) movieGuardFixture {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	_, movie := seedTestProfileAndMovie(t, st, filepath.Join(tmp, "movies"), "Dune", 2021, 438631, "tt1160419")
	row := seedMockDownloadClientRow(t, st, "client")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET kind = ?, remove_failed_downloads = 1, remove_completed_downloads = 1 WHERE id = ?`, string(kind), row.ID); err != nil {
		t.Fatal(err)
	}
	client := &replacingClient{mockDownloadClient: &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: kind, Name: row.Name, Enabled: true}}}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return movieGuardFixture{st: st, movie: movie, client: client, svc: svc, cfgID: row.ID}
}

func (f movieGuardFixture) grab(t *testing.T) {
	t.Helper()
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	if _, err := jobs.Create(context.Background(), f.st.WriteQueries(), jobs.New{
		ClientID: f.cfgID, DownloadID: guardID, Origin: domain.DownloadJobOriginGrab, MediaType: domain.MediaTypeMovie,
		MovieID: f.movie.ID, ReleaseTitle: "Dune.2021.1080p.BluRay.x264-GRP", Protocol: domain.ProtocolTorrent,
		GrabJSON: `{"title":"Dune.2021.1080p.BluRay.x264-GRP"}`, State: domain.DownloadJobGrabbed, AddedAt: now,
	}, now); err != nil {
		t.Fatal(err)
	}
}

func guardItem(added time.Time, status download.ItemStatus) download.DownloadItem {
	return download.DownloadItem{
		AddedAt: &added, DownloadID: guardID, Title: "Dune.2021.1080p.BluRay.x264-GRP", Protocol: domain.ProtocolTorrent,
		TotalSize: 1 << 30, Status: status, CanBeRemoved: true, Message: "tracker error",
	}
}

func (f movieGuardFixture) jobStates(t *testing.T) []string {
	t.Helper()
	rows, err := f.st.ReaderDB().QueryContext(context.Background(), `SELECT state, generation, removal FROM download_jobs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var state, gen, removal string
		if err := rows.Scan(&state, &gen, &removal); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s gen=%q removal=%q", state, gen, removal))
	}
	return out
}

var (
	firstAdded  = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	secondAdded = time.Date(2026, 12, 15, 11, 30, 0, 0, time.UTC)
)

// The client deletes by ID. A failed download's cleanup asks the client
// again, just before it removes, that the ID still names the failed item of
// the generation it authorised; a replacement under the ID is kept.
func TestAFailedDownloadReplacedBeforeItsRemovalIsKept(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusFailed))
	replacement := guardItem(secondAdded, download.ItemStatusDownloading)
	f.client.nextPoll(1, &replacement, nil)

	_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: the client lists a replacement under the failed download's ID", removed)
	}
}

// A failed cleanup cut short is retried on a later poll; the retry asks the
// client again too.
func TestARetriedFailedRemovalOfAReplacedDownloadIsKept(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusFailed))
	f.client.nextPoll(1<<30, nil, fmt.Errorf("client unavailable"))
	_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
	if got := f.jobStates(t); len(got) != 1 || !strings.HasPrefix(got[0], `removal_authorised`) {
		t.Fatalf("after a failed removal: %v, want the cleanup authorised", got)
	}

	replacement := guardItem(secondAdded, download.ItemStatusDownloading)
	f.client.nextPoll(1, &replacement, nil)
	_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: the retry deleted the replacement", removed)
	}
}

// A legacy cleanup of the movie (no job recorded it) keeps a failed
// download, as it did before download jobs, on the first try and on a retry.
func TestAFailedDownloadIsKeptWhileItsMoviesLegacyCleanupIsPending(t *testing.T) {
	pending := func(t *testing.T, f movieGuardFixture) {
		t.Helper()
		if _, err := f.st.WriteQueries().UpsertSetting(context.Background(), sqlc.UpsertSettingParams{
			Key:       fmt.Sprintf("importer:pending_cleanup:movie:%d", f.movie.ID),
			ValueJson: `[{"id":"pending-move-source","kind":"source"}]`, UpdatedAt: "t",
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("first", func(t *testing.T) {
		f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
		f.grab(t)
		pending(t, f)
		f.client.setItems(guardItem(firstAdded, download.ItemStatusFailed))
		_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("removed %v while the movie's legacy cleanup is pending", removed)
		}
		if got := f.jobStates(t); len(got) != 1 || !strings.HasPrefix(got[0], "failed ") {
			t.Fatalf("jobs %v, want the failed job not authorised", got)
		}
	})
	t.Run("retry", func(t *testing.T) {
		f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
		f.grab(t)
		f.client.setItems(guardItem(firstAdded, download.ItemStatusFailed))
		f.client.nextPoll(1<<30, nil, fmt.Errorf("client unavailable"))
		_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
		pending(t, f)
		f.client.nextPoll(1<<30, nil, nil)
		_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("removed %v while the movie's legacy cleanup is pending", removed)
		}
	})
}

// A job converted from a pending import before the upgrade has no
// generation. The client resuming the download does not reopen it to bind
// one, so its download is never removed on an import's proof (I6).
func TestAConvertedPendingImportNeverBindsAGeneration(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	ctx := context.Background()
	if _, err := f.st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs
		(client_id, download_id, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (?, ?, 'grab', 'movie', ?, 'import_blocked', 't', 't', 't')`, f.cfgID, guardID, f.movie.ID); err != nil {
		t.Fatal(err)
	}
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("poll of the resumed download: %v", err)
	}
	f.client.setItems(guardItem(firstAdded, download.ItemStatusCompleted))
	_, _ = f.svc.RefreshMonitoredDownloads(ctx)
	for _, got := range f.jobStates(t) {
		if !strings.Contains(got, `gen=""`) {
			t.Fatalf("jobs %v: the converted job took a generation", f.jobStates(t))
		}
	}
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: a converted job is never removed on an import's proof", removed)
	}
}

// Removing a download from the queue only ignores its job. An item with no
// generation (a queued Usenet job) stays ignored on the next polls, also
// once it completes and has one; it does not come back as a new job.
func TestAnIgnoredUnboundDownloadStaysIgnored(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindSABnzbd)
	ctx := context.Background()
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	queue := f.svc.TrackedDownloads()
	if len(queue) != 1 {
		t.Fatalf("queue %+v, want the external download", queue)
	}
	if err := f.svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(queue[0].DownloadClientID, queue[0].ID), false, false, true); err != nil {
		t.Fatal(err)
	}
	for _, status := range []download.ItemStatus{download.ItemStatusDownloading, download.ItemStatusCompleted} {
		f.client.setItems(guardItem(firstAdded, status))
		if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if queue := f.svc.TrackedDownloads(); len(queue) != 0 {
			t.Fatalf("%s: queue %+v, want the ignored download to stay out", status, queue)
		}
		if got := f.jobStates(t); len(got) != 1 {
			t.Fatalf("%s: jobs %v, want only the ignored one", status, got)
		}
	}
}

// removeFromQueueAndClient is the user removing the fixture's only queued
// download from its client.
func (f movieGuardFixture) removeFromQueueAndClient(t *testing.T) error {
	t.Helper()
	queue := f.svc.TrackedDownloads()
	if len(queue) != 1 {
		t.Fatalf("queue %+v, want one download", queue)
	}
	return f.svc.RemoveTrackedDownload(context.Background(), scheduler.QueueItemID(queue[0].DownloadClientID, queue[0].ID), true, false, true)
}

// The user's removal is for the item the user's request saw: its
// generation is recorded with the authorisation, so a retry after a failed
// delete never reaches a replacement under the same ID.
func TestAUserRemovalRecordsTheGenerationItWasFor(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	f.client.nextPoll(1<<30, nil, fmt.Errorf("client unavailable"))
	if err := f.removeFromQueueAndClient(t); err == nil {
		t.Fatal("the delete failed, want the error")
	}
	if got := f.jobStates(t); len(got) != 1 || got[0] != fmt.Sprintf("removal_authorised gen=%q removal=\"user\"", firstAdded.Format(time.RFC3339Nano)) {
		t.Fatalf("jobs %v, want the user's removal bound to the generation it saw", got)
	}
	f.client.setItems(guardItem(secondAdded, download.ItemStatusDownloading))
	f.client.nextPoll(1<<30, nil, nil)
	_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: the retry reached the replacement", removed)
	}
}

// A retried user removal lists the client again just before it deletes,
// and deletes only the generation the user asked for.
func TestARetriedUserRemovalOfAReplacedDownloadIsKept(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	if _, err := f.svc.RefreshMonitoredDownloads(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.client.nextPoll(1<<30, nil, fmt.Errorf("client unavailable"))
	_ = f.removeFromQueueAndClient(t)

	replacement := guardItem(secondAdded, download.ItemStatusDownloading)
	f.client.nextPoll(1, &replacement, nil)
	_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: the retry deleted the replacement", removed)
	}
}

// A download whose client named no generation cannot be told from a later
// one under its ID. A user removal of it that did not happen is never
// replayed: it ends refused, the job back in the queue as it was left, and
// the download stays in the client until the user asks again.
func TestAUserRemovalOfUnknownGenerationIsNeverReplayed(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindSABnzbd)
	f.grab(t)
	f.client.setItems(guardItem(firstAdded, download.ItemStatusDownloading))
	if _, err := f.svc.RefreshMonitoredDownloads(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.client.nextPoll(1<<30, nil, fmt.Errorf("client unavailable"))
	_ = f.removeFromQueueAndClient(t)

	f.client.nextPoll(1<<30, nil, nil)
	_, _ = f.svc.RefreshMonitoredDownloads(context.Background())
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: a user removal of unknown generation was replayed", removed)
	}
	if got := f.jobStates(t); len(got) != 1 || got[0] != `failed gen="" removal=""` {
		t.Fatalf("jobs %v, want the unconfirmed removal refused, the job failed with no removal", got)
	}
}

// SABnzbd IDs are case-sensitive. The user's removal deletes only the item
// the job's own spelling names, never one whose ID differs only in case.
func TestAUserRemovalOnSABnzbdMatchesTheExactID(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindSABnzbd)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	if _, err := jobs.Create(ctx, f.st.WriteQueries(), jobs.New{
		ClientID: f.cfgID, DownloadID: "SABnzbd_nzo_abc", Origin: domain.DownloadJobOriginGrab, MediaType: domain.MediaTypeMovie,
		MovieID: f.movie.ID, ReleaseTitle: "Dune.2021.1080p.BluRay.x264-GRP", Protocol: domain.ProtocolUsenet,
		State: domain.DownloadJobGrabbed, AddedAt: now,
	}, now); err != nil {
		t.Fatal(err)
	}
	other := guardItem(firstAdded, download.ItemStatusDownloading)
	other.DownloadID = "SABnzbd_nzo_ABC"
	f.client.setItems(other)
	f.client.nextPoll(1<<30, nil, nil)
	_ = f.removeFromQueueAndClient(t)
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: another item whose ID differs only in case", removed)
	}
}

// A failed download no movie was matched to may hold files a manual
// import of some movie still needs: nothing tells which, so it is kept.
func TestAFailedDownloadOfNoMovieIsKept(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	ctx := context.Background()
	if _, err := f.st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs
		(client_id, download_id, client_download_id, generation, origin, media_type, state, added_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'external', 'movie', 'downloading', 't', 't', 't')`,
		f.cfgID, guardID, guardID, firstAdded.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	item := guardItem(firstAdded, download.ItemStatusFailed)
	item.Title = "Unparseable.Release"
	f.client.setItems(item)
	_, _ = f.svc.RefreshMonitoredDownloads(ctx)
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v: a failed download of no movie", removed)
	}
}
