package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestCompletedPackRequiresProofEvenWhenCachedAsImported(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	_, _, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	clientRow := seedMockDownloadClientRow(t, st, "qbit")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, clientRow.ID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	addedAt := now.Add(-time.Hour)
	const episodeTitle = "Severance.S01E01.1080p.WEB-DL"
	packDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL")
	seedFakeVideoFile(t, filepath.Join(packDir, episodeTitle+".mkv"), "episode one", now.Add(-time.Minute))
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: clientRow.ID, Name: clientRow.Name, Enabled: true}}
	item := download.DownloadItem{
		DownloadID: "42", Title: episodeTitle, OutputPath: packDir, Category: "tv",
		Protocol: domain.ProtocolTorrent, Status: download.ItemStatusCompleted, AddedAt: &addedAt,
	}
	client.setItems(item)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		RootFolders: []string{tvRoot}, AllowedDownloadDirs: []string{dlDir}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	if poll, err := svc.RefreshMonitoredDownloads(ctx); err != nil || poll.Imported != 1 || len(client.snapshotRemoved()) != 0 {
		t.Fatalf("single-episode poll = %+v, %v; removed = %v", poll, err, client.snapshotRemoved())
	}

	// The client now reports the same item under a pack's title. Its job is
	// imported, and nothing proves the pack the client describes, so the
	// download stays, and the queue says why.
	item.Title, item.CanBeRemoved = filepath.Base(packDir), true
	client.setItems(item)
	if poll, err := svc.RefreshMonitoredDownloads(ctx); err != nil || poll.Imported != 0 {
		t.Fatalf("renamed item poll = %+v, %v; want nothing imported again", poll, err)
	}
	if removed, marked := client.snapshotRemoved(), client.snapshotMarked(); len(removed) != 0 || len(marked) != 1 {
		t.Fatalf("renamed item changed the client: removed = %v, marked = %v", removed, marked)
	}
	if queue := svc.ListTVQueue(); len(queue) != 1 || queue[0].State != domain.TrackedDownloadStateImported {
		t.Fatalf("renamed item queue = %+v; want one imported item", queue)
	}
	assertKeptWarning(t, svc)

	// A file that arrives in an imported download is not imported by its
	// job, and the download stays: an import is not repeated.
	seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.mkv"), "episode two", now.Add(-time.Minute))
	if poll, err := svc.RefreshMonitoredDownloads(ctx); err != nil || poll.Imported != 0 {
		t.Fatalf("poll after a file arrived = %+v, %v; want nothing imported again", poll, err)
	}
	if removed := client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("download removed with a file its import never saw: %v", removed)
	}
	if got, err := st.ReadQueries().GetEpisode(ctx, episodes[1].ID); err != nil || got.EpisodeFileID.Valid {
		t.Fatalf("episode 2 = %+v, %v; want it left for a manual import", got.EpisodeFileID, err)
	}
}

func TestMovieRetryCannotPromoteAnotherClientsLegacyImport(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	movieRoot, dlDir := filepath.Join(tmp, "movies"), filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(movieRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	_, movie := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	ownerRow := seedMockDownloadClientRow(t, st, "first")
	otherRow := seedMockDownloadClientRow(t, st, "second")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1`); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	addedAt := now.Add(-time.Hour)
	const release = "Arrival.2016.1080p.WEB-DL.x264-GROUP"
	ownerDir := filepath.Join(dlDir, "first")
	seedFakeVideoFile(t, filepath.Join(ownerDir, release+".mkv"), "first client's movie", now.Add(-time.Minute))
	owner := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: ownerRow.ID, Name: ownerRow.Name, Enabled: true}}
	other := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: otherRow.ID, Name: otherRow.Name, Enabled: true}}
	item := download.DownloadItem{
		DownloadID: "42", Title: release, OutputPath: ownerDir, Category: "movies", Protocol: domain.ProtocolUsenet,
		Status: download.ItemStatusCompleted, CanBeRemoved: true, AddedAt: &addedAt,
	}
	owner.setItems(item)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			if cfg.ID == ownerRow.ID {
				return owner, nil
			}
			return other, nil
		},
		RootFolders: []string{movieRoot}, AllowedDownloadDirs: []string{dlDir}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if poll, err := svc.RefreshMonitoredDownloads(ctx); err != nil || poll.Imported != 1 || len(owner.snapshotRemoved()) != 1 {
		t.Fatalf("owner poll = %+v, %v; removed = %v", poll, err, owner.snapshotRemoved())
	}

	// Legacy imported history has no owner, but the first client's marker still does.
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE history SET data_json = json_remove(data_json, '$.downloadClientId') WHERE download_id = ? AND event_type = ?`, item.DownloadID, string(domain.HistoryEventImported)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
		MovieID: sql.NullInt64{Int64: movie.ID, Valid: true}, EventType: string(domain.HistoryEventGrabbed),
		DownloadID: item.DownloadID, SourceTitle: release, Date: now.Add(time.Second).Format(time.RFC3339),
		DataJson: fmt.Sprintf(`{"downloadClientId":%d}`, otherRow.ID),
	}); err != nil {
		t.Fatal(err)
	}
	item.OutputPath = filepath.Join(dlDir, "second")
	other.setItems(item)
	if poll, err := svc.RefreshMonitoredDownloads(ctx); err != nil || poll.Imported != 0 || poll.Blocked != 1 {
		t.Fatalf("other client poll = %+v, %v; want blocked and not imported", poll, err)
	}
	if removed, marked := other.snapshotRemoved(), other.snapshotMarked(); len(removed) != 0 || len(marked) != 0 {
		t.Fatalf("unproven import changed the other client: removed = %v, marked = %v", removed, marked)
	}
}

func assertKeptWarning(t *testing.T, svc *scheduler.Service) {
	t.Helper()
	for _, q := range svc.ListTVQueue() {
		for _, msg := range q.StatusMessages {
			if msg.Title == "Download kept in client" && len(msg.Messages) > 0 {
				return
			}
		}
	}
	t.Fatalf("queue does not say why the download was kept: %+v", svc.ListTVQueue())
}

// readdingClient reports the original item until its job is imported, then
// a re-added item under the same ID, as a client would after the user
// re-adds the torrent between the import and the removal.
type readdingClient struct {
	*mockDownloadClient
	st       *store.Store
	replaced download.DownloadItem
}

func (c *readdingClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	var completed int
	if err := c.st.WriterDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM download_jobs WHERE state IN ('imported', 'removal_authorised')`).Scan(&completed); err != nil {
		return nil, err
	}
	if completed > 0 {
		return []download.DownloadItem{c.replaced}, nil
	}
	return c.mockDownloadClient.GetItems(ctx)
}

// seedTVGrab records the grab that fixes which episodes a download must
// import: its download job, as a grab creates it, and its history row.
func seedTVGrab(t *testing.T, st *store.Store, seriesID, clientID int64, downloadID, title string, episodeIDs ...int64) {
	t.Helper()
	ids, err := json.Marshal(episodeIDs)
	if err != nil {
		t.Fatal(err)
	}
	grabbedAt := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	if _, err := st.WriteQueries().CreateSeriesHistory(context.Background(), sqlc.CreateSeriesHistoryParams{
		SeriesID: sql.NullInt64{Int64: seriesID, Valid: true}, SourceTitle: title,
		EventType: string(domain.HistoryEventGrabbed), DownloadID: downloadID,
		DataJson: fmt.Sprintf(`{"downloadClientId":%d,"episodeIds":%s}`, clientID, ids),
		Date:     grabbedAt.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(context.Background(), st.WriteQueries(), jobs.New{
		ClientID: clientID, DownloadID: downloadID, Origin: domain.DownloadJobOriginGrab, MediaType: domain.MediaTypeSeries,
		SeriesID: seriesID, EpisodeIDs: episodeIDs, ReleaseTitle: title, GrabJSON: fmt.Sprintf(`{"title":%q}`, title),
		State: domain.DownloadJobGrabbed, AddedAt: grabbedAt,
	}, grabbedAt); err != nil {
		t.Fatal(err)
	}
}

// Only a live proof against the completed import attempt for this client
// generation removes a TV download.
func TestTVDownloadRemovalRequiresLiveImportProof(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	addedAt := now.Add(-time.Hour)

	type fixture struct {
		st       *store.Store
		series   int64
		episodes []int64
		client   *mockDownloadClient
		svc      *scheduler.Service
		dlDir    string
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		tmp := t.TempDir()
		st := openTestStore(t, tmp)
		tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
		_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
		clientRow := seedMockDownloadClientRow(t, st, "qbit")
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, clientRow.ID); err != nil {
			t.Fatal(err)
		}
		client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: clientRow.ID, Name: clientRow.Name, Enabled: true}}
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
			RootFolders: []string{tvRoot}, AllowedDownloadDirs: []string{dlDir}, Prober: &stubSchedulerProber{},
			ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		return fixture{st, series.ID, []int64{episodes[0].ID, episodes[1].ID}, client, svc, dlDir}
	}
	item := func(f fixture, id string, added *time.Time, removable bool) download.DownloadItem {
		const title = "Severance.S01E01.1080p.WEB-DL"
		dir := filepath.Join(f.dlDir, id)
		seedFakeVideoFile(t, filepath.Join(dir, title+".mkv"), "episode one", now.Add(-time.Minute))
		seedTVGrab(t, f.st, f.series, f.client.cfg.ID, id, title, f.episodes[0])
		return download.DownloadItem{
			DownloadID: id, Title: title, OutputPath: dir, Category: "tv", Protocol: domain.ProtocolTorrent,
			Status: download.ItemStatusCompleted, AddedAt: added, CanBeRemoved: removable,
		}
	}
	poll := func(t *testing.T, f fixture, items ...download.DownloadItem) scheduler.DownloadPollResult {
		t.Helper()
		f.client.setItems(items...)
		res, err := f.svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	t.Run("proven generation is removed", func(t *testing.T) {
		f := setup(t)
		it := item(f, "proven", &addedAt, true)
		if res := poll(t, f, it); res.Imported != 1 || !slices.Equal(f.client.snapshotRemoved(), []string{"proven"}) {
			t.Fatalf("poll = %+v, removed = %v; want the proven download removed", res, f.client.snapshotRemoved())
		}
	})

	t.Run("item re-added in the client before removal", func(t *testing.T) {
		f := setup(t)
		it := item(f, "readded", &addedAt, true)
		later := addedAt.Add(time.Minute)
		replaced := it
		replaced.AddedAt = &later
		readding := &readdingClient{mockDownloadClient: f.client, st: f.st, replaced: replaced}
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store: f.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return readding, nil },
			RootFolders: []string{filepath.Join(filepath.Dir(f.dlDir), "tv")}, AllowedDownloadDirs: []string{f.dlDir}, Prober: &stubSchedulerProber{},
			ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		f.client.setItems(it)
		if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 {
			t.Fatalf("poll = %+v, %v; want imported", res, err)
		}
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("a re-added item was removed on the old item's proof: %v", removed)
		}
		if marked := f.client.snapshotMarked(); len(marked) != 0 {
			t.Fatalf("a re-added item was marked imported on the old item's import: %v", marked)
		}
	})

	t.Run("reused download ID needs its own attempt", func(t *testing.T) {
		f := setup(t)
		it := item(f, "reused", &addedAt, false)
		poll(t, f, it)
		later := addedAt.Add(30 * time.Minute)
		it.AddedAt, it.CanBeRemoved = &later, true
		poll(t, f, it)
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("a new generation was removed on the old attempt's proof: %v", removed)
		}
	})

	t.Run("changed client title needs its own proof", func(t *testing.T) {
		f := setup(t)
		it := item(f, "renamed", &addedAt, false)
		if res := poll(t, f, it); res.Imported != 1 {
			t.Fatalf("first poll = %+v; want imported while seeding", res)
		}
		// Same ID, generation and grab; the client now reports a different release.
		it.Title, it.CanBeRemoved = "Severance.S01.1080p.WEB-DL", true
		poll(t, f, it)
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("download removed after its client title changed: %v", removed)
		}
	})

	t.Run("library video deleted before removal", func(t *testing.T) {
		f := setup(t)
		it := item(f, "seeding", &addedAt, false)
		if res := poll(t, f, it); res.Imported != 1 {
			t.Fatalf("first poll = %+v; want imported while seeding", res)
		}
		ep, err := f.st.ReadQueries().GetEpisode(ctx, f.episodes[0])
		if err != nil || !ep.EpisodeFileID.Valid {
			t.Fatalf("episode not imported: %v", err)
		}
		file, err := f.st.ReadQueries().GetEpisodeFile(ctx, ep.EpisodeFileID.Int64)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(file.Path); err != nil {
			t.Fatal(err)
		}
		it.CanBeRemoved = true
		poll(t, f, it)
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("download removed after its library video was deleted: %v", removed)
		}
		assertKeptWarning(t, f.svc)
		// Once removal is no longer attempted, the old reason is cleared.
		it.CanBeRemoved = false
		poll(t, f, it)
		for _, q := range f.svc.ListTVQueue() {
			for _, msg := range q.StatusMessages {
				if msg.Title == "Download kept in client" {
					t.Fatalf("stale removal warning stayed on the queue: %+v", q)
				}
			}
		}
	})

	t.Run("client moved the download before removal", func(t *testing.T) {
		f := setup(t)
		it := item(f, "relocated", &addedAt, false)
		if res := poll(t, f, it); res.Imported != 1 {
			t.Fatalf("first poll = %+v; want imported while seeding", res)
		}
		moved := filepath.Join(f.dlDir, "relocated-elsewhere")
		if err := os.Rename(it.OutputPath, moved); err != nil {
			t.Fatal(err)
		}
		it.OutputPath, it.CanBeRemoved = moved, true
		poll(t, f, it)
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("download removed from a folder the import never checked: %v", removed)
		}
		assertKeptWarning(t, f.svc)
	})

	t.Run("download video replaced at its recorded path", func(t *testing.T) {
		f := setup(t)
		it := item(f, "replaced", &addedAt, false)
		if res := poll(t, f, it); res.Imported != 1 {
			t.Fatalf("first poll = %+v; want imported while seeding", res)
		}
		video := filepath.Join(it.OutputPath, "Severance.S01E01.1080p.WEB-DL.mkv")
		if err := os.Remove(video); err != nil {
			t.Fatal(err)
		}
		seedFakeVideoFile(t, video, "a different episode one", now.Add(-30*time.Second))
		it.CanBeRemoved = true
		poll(t, f, it)
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("download removed with a replaced video the import never saw: %v", removed)
		}
		assertKeptWarning(t, f.svc)
	})

	t.Run("video added to the download before removal", func(t *testing.T) {
		f := setup(t)
		it := item(f, "inventory", &addedAt, false)
		if res := poll(t, f, it); res.Imported != 1 {
			t.Fatalf("first poll = %+v; want imported while seeding", res)
		}
		seedFakeVideoFile(t, filepath.Join(it.OutputPath, "Severance.S01E02.1080p.WEB-DL.mkv"), "episode two", now.Add(-time.Minute))
		it.CanBeRemoved = true
		poll(t, f, it)
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("download removed with a video the import never saw: %v", removed)
		}
	})

	t.Run("no stable generation is never removed", func(t *testing.T) {
		f := setup(t)
		it := item(f, "ambiguous", nil, true)
		// Without a generation nothing can tell our own move from a new payload
		// under the same ID, so every poll re-checks the import; it is idempotent.
		for i := range 2 {
			if res := poll(t, f, it); res.Blocked != 0 {
				t.Fatalf("poll %d = %+v; want no blocks", i, res)
			}
		}
		if removed := f.client.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("download without a stable generation was removed: %v", removed)
		}
		if queue := f.svc.ListTVQueue(); len(queue) != 1 || queue[0].State != domain.TrackedDownloadStateImported {
			t.Fatalf("queue = %+v; want one imported item", queue)
		}
	})
}

// A completed TV download imported without a grab whose completion is known
// only from its marker is marked imported once; later polls, also after a
// restart, honour the marker without importing it again or removing it.
func TestTVDownloadImportedWithoutProofIsNotReimportedOnLaterPolls(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	clientRow := seedMockDownloadClientRow(t, st, "qbit")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, clientRow.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	addedAt := now.Add(-time.Hour)
	packDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL")
	seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.mkv"), "episode one", now.Add(-time.Minute))
	seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.mkv"), "episode two", now.Add(-time.Minute))
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: clientRow.ID, Name: clientRow.Name, Enabled: true, RemoveCompletedDownloads: true}}
	client.setItems(download.DownloadItem{
		DownloadID: "42", Title: "Severance.S01E01.1080p.WEB-DL", OutputPath: packDir, Category: "tv",
		Protocol: domain.ProtocolTorrent, Status: download.ItemStatusCompleted, AddedAt: &addedAt, CanBeRemoved: true,
	})
	var svc *scheduler.Service
	poll := func() scheduler.DownloadPollResult {
		t.Helper()
		var err error
		svc, err = scheduler.NewService(scheduler.ServiceConfig{
			Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
			RootFolders: []string{tvRoot}, AllowedDownloadDirs: []string{dlDir}, Prober: &stubSchedulerProber{},
			ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		res, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("poll: %v", err)
		}
		return res
	}
	if res := poll(); res.Imported != 1 {
		t.Fatalf("first poll = %+v; want the release imported", res)
	}
	for i := range 2 {
		if res := poll(); res.Imported != 0 || res.Blocked != 0 {
			t.Fatalf("poll %d after the import = %+v; want nothing imported again or blocked", i+2, res)
		}
		if queue := svc.ListTVQueue(); len(queue) != 1 || queue[0].ID != "42" || queue[0].State != domain.TrackedDownloadStateImported {
			t.Fatalf("poll %d: TV queue %+v; want download 42 imported", i+2, queue)
		}
	}
	if removed, marked := client.snapshotRemoved(), client.snapshotMarked(); len(removed) != 0 || len(marked) != 1 {
		t.Fatalf("removed = %v, marked = %v; want the download kept and marked imported once", removed, marked)
	}
}

// Two NZBGet clients report the same numeric download ID ("77") and completion
// time for different movies. Each client's item is its own job: client 1's
// import neither stands in for nor removes client 2's download before client
// 2's movie is imported.
func TestMovieJobsOfTwoUsenetClientsSharingADownloadIDAreScopedToTheirClient(t *testing.T) {
	ctx := context.Background()
	// Each client times its completed job, the job's generation.
	completedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{movieRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	qp, movieA := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	movieBDir := filepath.Join(movieRoot, "Dune (2021)")
	if err := os.MkdirAll(movieBDir, 0o750); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	relDateB := time.Date(2021, 6, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	movieB, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              438631,
		ImdbID:              "tt1160419",
		Title:               "Dune",
		OriginalTitle:       "Dune",
		SortTitle:           "dune",
		CleanTitle:          "dune",
		Year:                2021,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                movieBDir,
		RootFolderPath:      movieRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  int64(domain.LanguageEnglish.ID),
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		InCinemas:           sql.NullString{String: relDateB, Valid: true},
		PhysicalRelease:     sql.NullString{String: relDateB, Valid: true},
		DigitalRelease:      sql.NullString{String: relDateB, Valid: true},
		AddedAt:             now.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("CreateMovie movieB: %v", err)
	}
	clientRow1 := seedMockDownloadClientRow(t, st, "nzbget-mv-1")
	clientRow2 := seedMockDownloadClientRow(t, st, "nzbget-mv-2")
	for _, id := range []int64{clientRow1.ID, clientRow2.ID} {
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET kind = 'nzbget', remove_completed_downloads = 1 WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}

	dirA := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-NZB1")
	dirB := filepath.Join(dlDir, "Dune.2021.1080p.WEB-DL.x264-NZB2")
	seedFakeVideoFile(t, filepath.Join(dirA, "Arrival.2016.1080p.WEB-DL.x264-NZB1.mkv"), "arrival-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, filepath.Join(dirB, "Dune.2021.1080p.WEB-DL.x264-NZB2.mkv"), "dune-bytes", now.Add(-2*time.Minute))

	dl1 := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: clientRow1.ID, Name: clientRow1.Name, Kind: domain.DownloadClientKindNZBGet, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}
	dl2 := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: clientRow2.ID, Name: clientRow2.Name, Kind: domain.DownloadClientKindNZBGet, Enabled: true, Priority: 2, RemoveCompletedDownloads: true},
	}
	dl1.setItems(download.DownloadItem{
		DownloadID:   "77",
		AddedAt:      &completedAt,
		Title:        "Arrival.2016.1080p.WEB-DL.x264-NZB1",
		Category:     "movies",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   dirA,
		CanBeRemoved: true,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			if cfg.ID == clientRow1.ID {
				return dl1, nil
			}
			return dl2, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{movieRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil || poll1.Imported != 1 {
		t.Fatalf("poll1 = %+v err=%v, want Imported=1", poll1, err)
	}
	filesA, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieA.ID)
	if err != nil || len(filesA) != 1 {
		t.Fatalf("expected Movie A imported, got %d files (err=%v)", len(filesA), err)
	}

	// Now client 2 completes Movie B under the SAME numeric DownloadID "77".
	dl2.setItems(download.DownloadItem{
		DownloadID:   "77",
		AddedAt:      &completedAt,
		Title:        "Dune.2021.1080p.WEB-DL.x264-NZB2",
		Category:     "movies",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   dirB,
		CanBeRemoved: true,
	})

	poll2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 for client 2 Movie B", poll2)
	}
	filesB, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieB.ID)
	if err != nil || len(filesB) != 1 {
		t.Fatalf("expected Movie B imported despite colliding DownloadID 77, got %d files (err=%v)", len(filesB), err)
	}
	if removed2 := dl2.snapshotRemoved(); len(removed2) != 1 || removed2[0] != "77" {
		t.Fatalf("expected client 2 item removed after Movie B import, removed=%v", removed2)
	}
}

// When movie ImportDownload commits the movie file and writes HistoryEventImported, then fails
// post-commit source cleanup:
//  1. Notification & EventMovieFile SSE ARE emitted immediately on attempt 1 (not lost on retry).
//  2. Neither full poll nor live refresh short-circuits to Imported or deletes client data while
//     cleanup is pending (even across restart).
//  3. Once unblocked, retry finishes cleanup, persists durable completion, removes client item,
//     and does NOT duplicate notifications or EventMovieFile SSE.
func TestMoviePostCommitCleanupFailureRetainsPendingStateEmitsEffectsAndRecovers(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{movieRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "nzbget-mv-postcommit")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}

	var webhookMu sync.Mutex
	var webhookHits int
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		webhookMu.Lock()
		webhookHits++
		webhookMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSrv.Close()
	seedWebhookNotification(t, st, webhookSrv.URL)

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	relDir := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-POSTCOMMIT")
	srcVid := filepath.Join(relDir, "Arrival.2016.1080p.WEB-DL.x264-POSTCOMMIT.mkv")
	seedFakeVideoFile(t, srcVid, "arrival-postcommit-bytes", baseNow.Add(-2*time.Minute))
	cleanupBlocked := true
	var cleanupAttempts int
	var heldSource string

	var getItemsCalls atomic.Int32
	dlClient := &blockingMockDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
		},
	}
	dlClient.onGetItems = func(ctx context.Context) ([]download.DownloadItem, error) {
		getItemsCalls.Add(1)
		return dlClient.mockDownloadClient.GetItems(ctx)
	}
	addedAt := baseNow.Add(-time.Hour)
	postCommitItem := download.DownloadItem{
		DownloadID:   "MV-POSTCOMMIT-1",
		AddedAt:      &addedAt,
		Title:        "Arrival.2016.1080p.WEB-DL.x264-POSTCOMMIT",
		Category:     "movies",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   relDir,
		CanMoveFiles: true,
		CanBeRemoved: true,
	}
	dlClient.setItems(postCommitItem)

	resolvedRelDir, err := filepath.EvalSymlinks(relDir)
	if err != nil {
		t.Fatal(err)
	}
	newImp := func() *importer.Importer {
		cfg := importer.DefaultConfig()
		cfg.ReadinessAge = 5 * time.Second
		cfg.SampleMinDuration = 1 * time.Second
		cfg.Clock = func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }
		cfg.FS = hookfs.CrossDevice(resolvedRelDir, func(op, from, _ string) error {
			if op == "remove" && filepath.Base(from) == filepath.Base(srcVid) {
				cleanupAttempts++
				if from != srcVid {
					heldSource = from
				}
				if cleanupBlocked {
					return &os.PathError{Op: "remove", Path: from, Err: os.ErrPermission}
				}
			}
			return nil
		})
		return importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg)
	}

	bus := scheduler.NewEventBus()
	eventsCh, unsub := bus.Subscribe(32)
	defer unsub()

	newSvc := func() *scheduler.Service {
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:    st,
			EventBus: bus,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			Importer:            newImp(),
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{movieRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}

	// Attempt 1: Movie commits to DB (writing HistoryEventImported), then source unlink fails!
	svc1 := newSvc()
	poll1, err := svc1.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1 on post-commit cleanup error", poll1)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("client item must NOT be removed while movie post-commit cleanup is pending, removed=%v", removed)
	}

	// Verify movie file IS committed AND EventMovieFile SSE + webhook notification WERE emitted on attempt 1!
	mfRows, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil || len(mfRows) != 1 {
		t.Fatalf("expected 1 committed movie file, got %d (err=%v)", len(mfRows), err)
	}
	movieFileEvents := 0
	for {
		select {
		case ev := <-eventsCh:
			if ev.Type == scheduler.EventMovieFile && ev.Action == scheduler.EventActionCreated {
				movieFileEvents++
			}
		default:
			goto doneDrain1
		}
	}
doneDrain1:
	if movieFileEvents != 1 {
		t.Fatalf("expected 1 EventMovieFile SSE emitted on committed movie despite post-commit error, got %d", movieFileEvents)
	}
	webhookMu.Lock()
	hits1 := webhookHits
	webhookMu.Unlock()
	if hits1 != 1 {
		t.Fatalf("expected 1 movie download notification emitted on attempt 1, got %d", hits1)
	}

	// Restart service while cleanup is STILL blocked: seed an active downloading item so
	// HasActiveDownloads() is true and RefreshActiveDownloadsIfStale actually polls dlClient
	// and inspects MV-POSTCOMMIT-1 without short-circuiting it to Imported.
	activeSeed := download.DownloadItem{
		DownloadID:    "MV-ACTIVE-KEEPALIVE",
		Title:         "Some.Other.Movie.2026.1080p.WEB-DL-KEEPALIVE",
		Category:      "movies",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 500,
	}
	dlClient.setItems(activeSeed)
	nowNano.Store(baseNow.Add(10 * time.Second).UnixNano())
	svcRestartPending := newSvc()
	if _, err := svcRestartPending.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("seed restarted active download: %v", err)
	}

	dlClient.setItems(postCommitItem, activeSeed)
	pollsBeforeLive := getItemsCalls.Load()
	nowNano.Store(baseNow.Add(25 * time.Second).UnixNano())
	svcRestartPending.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	if getItemsCalls.Load() <= pollsBeforeLive {
		t.Fatalf("expected live refresh on restarted service to poll dlClient (before=%d after=%d)", pollsBeforeLive, getItemsCalls.Load())
	}
	foundPostCommit := false
	for _, q := range svcRestartPending.TrackedDownloads() {
		if q.ID == "MV-POSTCOMMIT-1" {
			foundPostCommit = true
			// The movie file is committed, so the job is imported; the
			// queue says the download is kept until its cleanup finishes.
			if q.Status != domain.TrackedDownloadStatusWarning || len(q.StatusMessages) == 0 {
				t.Fatalf("live refresh must show pending movie cleanup as a warning: %+v", q)
			}
			if q.State != domain.TrackedDownloadStateImported {
				t.Fatalf("live refresh state = %s, want imported once the movie file is committed", q.State)
			}
			i := slices.IndexFunc(q.StatusMessages, func(m domain.TrackedDownloadStatusMessage) bool { return m.Title == "Import cleanup unfinished" })
			if i < 0 || len(q.StatusMessages[i].Messages) == 0 ||
				!strings.Contains(q.StatusMessages[i].Messages[0], "file operations left pending") {
				t.Fatalf("live refresh warning = %+v, want the unfinished cleanup", q.StatusMessages)
			}
		}
	}
	if !foundPostCommit {
		t.Fatalf("expected MV-POSTCOMMIT-1 to be present in restarted service TrackedDownloads after live refresh, got %+v", svcRestartPending.TrackedDownloads())
	}

	attemptsBeforeRestartPoll := cleanupAttempts
	pollStillBlocked, err := svcRestartPending.RefreshMonitoredDownloads(ctx)
	if err != nil || pollStillBlocked.Imported != 0 || pollStillBlocked.Blocked != 1 {
		t.Fatalf("full poll after restart with cleanup blocked = %+v, %v", pollStillBlocked, err)
	}
	if cleanupAttempts <= attemptsBeforeRestartPoll {
		t.Fatal("full poll after restart did not retry pending source cleanup")
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("full poll after restart removed a download with pending cleanup: %v", removed)
	}
	// The blocked unlink ran on the source parked in its journal hold.
	if heldSource == "" {
		t.Fatal("the blocked removal never ran on a held source")
	}
	if _, err := os.Lstat(heldSource); err != nil {
		t.Fatalf("held source %q after the blocked poll: %v", heldSource, err)
	}

	dlClient.setItems(postCommitItem)
	cleanupBlocked = false
	nowNano.Store(baseNow.Add(40 * time.Second).UnixNano())
	poll2, err := svcRestartPending.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 after cleanup recovery", poll2)
	}
	if _, err := os.Stat(srcVid); !os.IsNotExist(err) {
		t.Fatalf("expected source video removed on cleanup retry, stat err=%v", err)
	}
	if _, err := os.Lstat(heldSource); !os.IsNotExist(err) {
		t.Fatalf("the held source %q survived the cleanup retry: %v", heldSource, err)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 || removed[0] != "MV-POSTCOMMIT-1" {
		t.Fatalf("expected client item removed after cleanup recovery, removed=%v", removed)
	}

	extraMovieFileEvents := 0
	for {
		select {
		case ev := <-eventsCh:
			if ev.Type == scheduler.EventMovieFile && ev.Action == scheduler.EventActionCreated {
				extraMovieFileEvents++
			}
		default:
			goto doneDrain2
		}
	}
doneDrain2:
	if extraMovieFileEvents != 0 {
		t.Fatalf("expected 0 duplicate EventMovieFile SSE on cleanup retry, got %d", extraMovieFileEvents)
	}
	webhookMu.Lock()
	hits2 := webhookHits
	webhookMu.Unlock()
	if hits2 != 1 {
		t.Fatalf("expected total webhook notifications to stay 1 (no duplicate on retry), got %d", hits2)
	}
}

// A file that arrives in a grabbed download after its import, under an
// unchanged title, keeps the download: the removal proof checks what the
// download holds now, not only the title the client reports.
func TestAFileArrivedAfterTheImportKeepsAGrabbedDownload(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	clientRow := seedMockDownloadClientRow(t, st, "qbit")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, clientRow.ID); err != nil {
		t.Fatal(err)
	}
	const title = "Severance.S01E01.1080p.WEB-DL"
	seedTVGrab(t, st, series.ID, clientRow.ID, "42", title, episodes[0].ID)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	addedAt := now.Add(-time.Hour)
	dir := filepath.Join(dlDir, title)
	seedFakeVideoFile(t, filepath.Join(dir, title+".mkv"), "episode one", now.Add(-time.Minute))
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: clientRow.ID, Name: clientRow.Name, Enabled: true, RemoveCompletedDownloads: true}}
	item := download.DownloadItem{
		DownloadID: "42", Title: title, OutputPath: dir, Category: "tv",
		Protocol: domain.ProtocolTorrent, Status: download.ItemStatusCompleted, AddedAt: &addedAt,
	}
	client.setItems(item)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		RootFolders: []string{tvRoot}, AllowedDownloadDirs: []string{dlDir}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	// Seeding: the client may not remove it yet.
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 {
		t.Fatalf("import poll = %+v, %v", res, err)
	}
	seedFakeVideoFile(t, filepath.Join(dir, "Severance.S01E02.1080p.WEB-DL.mkv"), "episode two", now.Add(-time.Minute))
	item.CanBeRemoved = true
	client.setItems(item)
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 0 {
		t.Fatalf("poll after a file arrived = %+v, %v; want nothing imported again", res, err)
	}
	if removed := client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("download removed with a file its import never saw: %v", removed)
	}
	if got, err := st.ReadQueries().GetEpisode(ctx, episodes[1].ID); err != nil || got.EpisodeFileID.Valid {
		t.Fatalf("episode 2 = %+v, %v; want it left for a manual import", got.EpisodeFileID, err)
	}
	// The late file is why: the queue says so.
	queue := svc.ListTVQueue()
	if len(queue) != 1 || !slices.ContainsFunc(queue[0].StatusMessages, func(m domain.TrackedDownloadStatusMessage) bool {
		return m.Title == "Download kept in client" && slices.ContainsFunc(m.Messages, func(s string) bool {
			return strings.Contains(s, "Severance.S01E02.1080p.WEB-DL.mkv") && strings.Contains(s, "was added after the import")
		})
	}) {
		t.Fatalf("queue %+v, want the download kept for the file added after the import", queue)
	}
}
