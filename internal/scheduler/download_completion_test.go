package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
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

	// Make only the episode commit durable, leaving Imported cached in this scheduler.
	if err := st.WriteQueries().DeleteMetadataCache(ctx, fmt.Sprintf("tv:download_import_complete:%d:%s", clientRow.ID, item.DownloadID)); err != nil {
		t.Fatal(err)
	}
	item.Title, item.CanBeRemoved = filepath.Base(packDir), true
	client.setItems(item)
	if poll, err := svc.RefreshMonitoredDownloads(ctx); err != nil || poll.Imported != 0 || poll.Blocked != 1 {
		t.Fatalf("partial pack poll = %+v, %v; want blocked and not imported", poll, err)
	}
	if removed, marked := client.snapshotRemoved(), client.snapshotMarked(); len(removed) != 0 || len(marked) != 1 {
		t.Fatalf("partial pack changed the client: removed = %v, marked = %v", removed, marked)
	}
	if queue := svc.ListTVQueue(); len(queue) != 1 || queue[0].State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("partial pack queue = %+v; want one blocked item", queue)
	}

	seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.mkv"), "episode two", now.Add(-time.Minute))
	if poll, err := svc.RefreshMonitoredDownloads(ctx); err != nil || poll.Imported != 1 || poll.Blocked != 0 {
		t.Fatalf("pack retry = %+v, %v; want imported without blocks", poll, err)
	}
	// The pack title replaced the release the attempt's targets were frozen from,
	// so the import finishes but no record proves the whole download: keep it.
	if removed, marked := client.snapshotRemoved(), client.snapshotMarked(); len(removed) != 0 || len(marked) != 2 {
		t.Fatalf("changed release inventory: removed = %v, marked = %v", removed, marked)
	}
	for _, ep := range episodes {
		got, err := st.ReadQueries().GetEpisode(ctx, ep.ID)
		if err != nil || !got.EpisodeFileID.Valid {
			t.Fatalf("episode %d has no committed file: %v", ep.ID, err)
		}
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

func TestLegacyTVHistoryMustDescribeTheWholeRelease(t *testing.T) {
	const packTitle = "Severance.S01.1080p.WEB-DL"
	for _, tc := range []struct {
		name, currentTitle, importedTitle string
		wantImported                      bool
	}{
		// Legacy history can show a download as imported, but it never
		// authorizes removal; only a completed import attempt does.
		{"whole pack history", packTitle, packTitle, true},
		{"single episode history", packTitle, "Severance.S01E01.1080p.WEB-DL", false},
		{"no parseable current title", "", packTitle, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			st := openTestStore(t, tmp)
			tvRoot := filepath.Join(tmp, "tv")
			_, series, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
			clientRow := seedMockDownloadClientRow(t, st, "qbit")
			if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, clientRow.ID); err != nil {
				t.Fatal(err)
			}
			addedAt := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
			item := download.DownloadItem{
				DownloadID: "42", Title: tc.currentTitle, Category: "tv", Protocol: domain.ProtocolTorrent,
				Status: download.ItemStatusCompleted, CanBeRemoved: true, AddedAt: &addedAt,
			}
			if _, err := st.WriteQueries().CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
				SeriesID: sql.NullInt64{Int64: series.ID, Valid: true}, SourceTitle: tc.importedTitle,
				EventType: string(domain.HistoryEventImported), DownloadID: item.DownloadID,
				DataJson: fmt.Sprintf(`{"downloadClientId":%d}`, clientRow.ID), Date: addedAt.Add(time.Minute).Format(time.RFC3339),
			}); err != nil {
				t.Fatal(err)
			}
			client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: clientRow.ID, Name: clientRow.Name, Enabled: true}}
			client.setItems(item)
			svc, err := scheduler.NewService(scheduler.ServiceConfig{
				Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
				RootFolders: []string{tvRoot},
			})
			if err != nil {
				t.Fatal(err)
			}
			poll, err := svc.RefreshMonitoredDownloads(ctx)
			if err != nil || poll.Polled != 1 {
				t.Fatalf("poll = %+v, %v; want one checked download", poll, err)
			}
			removed := client.snapshotRemoved()
			if tc.wantImported {
				if len(removed) != 0 || poll.Blocked != 0 {
					t.Fatalf("legacy completion: removed = %v, poll = %+v; want imported and retained", removed, poll)
				}
				if queue := svc.ListTVQueue(); len(queue) != 1 || queue[0].State != domain.TrackedDownloadStateImported {
					t.Fatalf("legacy completion queue = %+v; want one imported item", queue)
				}
			} else if len(removed) != 0 || poll.Blocked != 1 {
				t.Fatalf("mismatched legacy history: removed = %v, poll = %+v; want blocked and retained", removed, poll)
			}
		})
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

// readdingClient reports the original item until its import is recorded
// complete, then a re-added item under the same ID, as a client would after
// the user re-adds the torrent between the poll and the removal.
type readdingClient struct {
	*mockDownloadClient
	st       *store.Store
	replaced download.DownloadItem
}

func (c *readdingClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	var completed int
	if err := c.st.WriterDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM episode_import_attempts WHERE completed_at IS NOT NULL`).Scan(&completed); err != nil {
		return nil, err
	}
	if completed > 0 {
		return []download.DownloadItem{c.replaced}, nil
	}
	return c.mockDownloadClient.GetItems(ctx)
}

// seedTVGrab records the grab that fixes which episodes a download must import.
func seedTVGrab(t *testing.T, st *store.Store, seriesID, clientID int64, downloadID, title string, episodeIDs ...int64) {
	t.Helper()
	ids, err := json.Marshal(episodeIDs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().CreateSeriesHistory(context.Background(), sqlc.CreateSeriesHistoryParams{
		SeriesID: sql.NullInt64{Int64: seriesID, Valid: true}, SourceTitle: title,
		EventType: string(domain.HistoryEventGrabbed), DownloadID: downloadID,
		DataJson: fmt.Sprintf(`{"downloadClientId":%d,"episodeIds":%s}`, clientID, ids),
		Date:     time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).Format(time.RFC3339),
	}); err != nil {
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
	poll := func() scheduler.DownloadPollResult {
		t.Helper()
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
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
		if res := poll(); res.Imported != 0 {
			t.Fatalf("poll %d after the import = %+v; want nothing imported again", i+2, res)
		}
	}
	if removed, marked := client.snapshotRemoved(), client.snapshotMarked(); len(removed) != 0 || len(marked) != 1 {
		t.Fatalf("removed = %v, marked = %v; want the download kept and marked imported once", removed, marked)
	}
}
