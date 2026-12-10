package scheduler_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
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
	if removed, marked := client.snapshotRemoved(), client.snapshotMarked(); len(removed) != 1 || removed[0] != item.DownloadID || len(marked) != 2 {
		t.Fatalf("successful retry: removed = %v, marked = %v", removed, marked)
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
		wantRemoval                       bool
	}{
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
			if tc.wantRemoval {
				if len(removed) != 1 || removed[0] != item.DownloadID {
					t.Fatalf("legacy completion should remove %s; removed = %v", item.DownloadID, removed)
				}
			} else if len(removed) != 0 || poll.Blocked != 1 {
				t.Fatalf("mismatched legacy history: removed = %v, poll = %+v; want blocked and retained", removed, poll)
			}
		})
	}
}
