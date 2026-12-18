package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestTVPollRequiresCommittedEpisodesAndUnambiguousSidecarsBeforeCompletion(t *testing.T) {
	for _, scenario := range []string{"incomplete pack", "history episode array only", "history episode list string only", "colliding subtitles"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
			st := openTestStore(t, tmp)
			_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
			client := seedMockDownloadClientRow(t, st, "qbit")
			if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, client.ID); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dlDir, 0o750); err != nil {
				t.Fatal(err)
			}

			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			addedAt := now.Add(-time.Hour)
			const episodeTitle = "Severance.S01E01.1080p.WEB-DL"
			item := download.DownloadItem{
				DownloadID: "TV-COMPLETION", Title: episodeTitle, OutputPath: filepath.Join(dlDir, episodeTitle),
				Category: "tv", Protocol: domain.ProtocolTorrent, Status: download.ItemStatusCompleted, CanBeRemoved: true, AddedAt: &addedAt,
			}
			var restoreEpisode string
			switch scenario {
			case "incomplete pack":
				item.Title = "Severance.S01.1080p.WEB-DL"
				item.OutputPath = filepath.Join(dlDir, item.Title)
				item.Protocol, item.CanMoveFiles = domain.ProtocolUsenet, true
				seedFakeVideoFile(t, filepath.Join(item.OutputPath, episodeTitle+".mkv"), "episode one", now.Add(-time.Minute))
				restoreEpisode = filepath.Join(item.OutputPath, "Severance.S01E02.1080p.WEB-DL.mkv")
				seedTVGrab(t, st, series.ID, client.ID, item.DownloadID, item.Title, episodes[0].ID, episodes[1].ID)
			case "history episode array only", "history episode list string only":
				ids := fmt.Sprintf(`[%d]`, episodes[0].ID)
				if scenario == "history episode list string only" {
					ids = fmt.Sprintf("%q", ids)
				}
				if _, err := st.WriteQueries().CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
					SeriesID: sql.NullInt64{Int64: series.ID, Valid: true}, SourceTitle: episodeTitle,
					EventType: string(domain.HistoryEventImported), DownloadID: item.DownloadID,
					DataJson: fmt.Sprintf(`{"episodeIds":%s}`, ids), Date: now.Format(time.RFC3339),
				}); err != nil {
					t.Fatal(err)
				}
			case "colliding subtitles":
				seedFakeVideoFile(t, filepath.Join(item.OutputPath, episodeTitle+".mkv"), "episode one", now.Add(-time.Minute))
				seedFakeVideoFile(t, filepath.Join(item.OutputPath, "English.en.srt"), "English one", now.Add(-time.Minute))
				seedFakeVideoFile(t, filepath.Join(item.OutputPath, "Alternate.en.srt"), "English two", now.Add(-time.Minute))
			}
			dlClient := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: client.ID, Name: client.Name, Enabled: true, RemoveCompletedDownloads: true}}
			dlClient.setItems(item)
			poll := func() scheduler.DownloadPollResult {
				t.Helper()
				svc, err := scheduler.NewService(scheduler.ServiceConfig{
					Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return dlClient, nil },
					RootFolders: []string{tvRoot}, AllowedDownloadDirs: []string{dlDir}, Prober: &stubSchedulerProber{},
					ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
				}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
				if err != nil {
					t.Fatal(err)
				}
				result, err := svc.RefreshMonitoredDownloads(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			if result := poll(); result.Imported != 0 || result.Blocked != 1 {
				t.Fatalf("poll = %+v, want blocked and not imported", result)
			}
			if len(dlClient.snapshotMarked()) != 0 || len(dlClient.snapshotRemoved()) != 0 {
				t.Fatal("blocked download was marked imported or removed")
			}
			marker := fmt.Sprintf("tv:download_import_complete:%d:%s", client.ID, item.DownloadID)
			if _, err := st.ReadQueries().GetMetadataCache(ctx, marker); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("completion marker for blocked download: %v", err)
			}
			files, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, series.ID)
			wantFiles := 0
			if restoreEpisode != "" {
				wantFiles = 1
			}
			if err != nil || len(files) != wantFiles {
				t.Fatalf("library episode files = %d, want %d: %v", len(files), wantFiles, err)
			}
			if restoreEpisode != "" {
				if _, err := os.Lstat(filepath.Join(item.OutputPath, episodeTitle+".mkv")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("first episode should have moved before retry, lstat = %v", err)
				}
				seedFakeVideoFile(t, restoreEpisode, "episode two", now.Add(-time.Minute))
				result := poll()
				marked, removed := dlClient.snapshotMarked(), dlClient.snapshotRemoved()
				if result.Imported != 1 || result.Blocked != 0 || len(marked) != 0 || len(removed) != 1 {
					t.Fatalf("poll after remaining episode arrived = %+v, marked = %v, removed = %v", result, marked, removed)
				}
				var completed int
				if err := st.WriterDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM download_jobs WHERE download_id = ? AND state IN ('imported', 'removal_authorised', 'removed')`, strings.ToUpper(item.DownloadID)).Scan(&completed); err != nil || completed != 1 {
					t.Fatalf("imported pack jobs = %d: %v", completed, err)
				}
				wantNames := []string{episodeTitle + ".mkv", filepath.Base(restoreEpisode)}
				wantContents := []string{"episode one", "episode two"}
				for i, ep := range episodes {
					linked, err := st.ReadQueries().GetEpisode(ctx, ep.ID)
					if err != nil || !linked.EpisodeFileID.Valid {
						t.Fatalf("episode %d has no committed file: %v", ep.ID, err)
					}
					file, err := st.ReadQueries().GetEpisodeFile(ctx, linked.EpisodeFileID.Int64)
					if err != nil || filepath.Base(file.Path) != wantNames[i] {
						t.Fatalf("episode %d file = %q, want %q: %v", ep.ID, file.Path, wantNames[i], err)
					}
					if got, err := os.ReadFile(file.Path); err != nil || string(got) != wantContents[i] {
						t.Fatalf("episode %d contents = %q, want %q: %v", ep.ID, got, wantContents[i], err)
					}
				}
			}
		})
	}
}

// A failed subtitle transfer prevents the episode from committing and keeps the
// download blocked and on the client during live refresh and after a restart.
// Clearing the obstacle lets a full poll install the subtitle, complete the
// import, and remove the client item.
func TestTVSidecarFailureRetainsClientDataAcrossRestartAndRetries(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")
	seedTVGrab(t, st, seriesRow.ID, dlRow.ID, "TV-SUB-FAIL-1", "Severance.S01E01.1080p.WEB-DL.x264-SUBFAIL", epRows[0].ID)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1, remove_failed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatalf("enable remove_completed_downloads: %v", err)
	}

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())
	clock := func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }

	tvNamingJSON, _ := json.Marshal(map[string]any{
		"renameEpisodes":        true,
		"standardEpisodeFormat": "{Series Title} - S{season:00}E{episode:00} - {Episode Title}",
		"seasonFolderFormat":    "Season {season:00}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(tvNamingJSON),
		UpdatedAt: baseNow.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("UpsertSetting tv_naming: %v", err)
	}

	relDir := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-SUBFAIL")
	videoSrc := filepath.Join(relDir, "Severance.S01E01.1080p.WEB-DL.x264-SUBFAIL.mkv")
	subSrc := filepath.Join(relDir, "Severance.S01E01.1080p.WEB-DL.x264-SUBFAIL.en.srt")
	seedFakeVideoFile(t, videoSrc, "ep1-video-bytes", baseNow.Add(-2*time.Minute))
	const subPayload = "1\n00:00:01,000 --> 00:00:02,000\nHello Severance\n"
	seedFakeVideoFile(t, subSrc, subPayload, baseNow.Add(-2*time.Minute))

	// Pre-create a non-empty directory at the exact organized destination subtitle path so
	// the subtitle cannot be installed; the video commits only with it.
	expectedSeasonDir := filepath.Join(tvRoot, "Severance", "Season 01")
	expectedSubDest := filepath.Join(expectedSeasonDir, "Severance - S01E01 - Episode 1.en.srt")
	if err := os.MkdirAll(filepath.Join(expectedSubDest, "nested-blocker"), 0o755); err != nil {
		t.Fatalf("create subtitle obstacle dir: %v", err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                       dlRow.ID,
			Name:                     dlRow.Name,
			Enabled:                  true,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
		},
	}
	addedAt := baseNow.Add(-time.Hour)
	item := download.DownloadItem{
		DownloadID:   "TV-SUB-FAIL-1",
		AddedAt:      &addedAt,
		Title:        "Severance.S01E01.1080p.WEB-DL.x264-SUBFAIL",
		Category:     "tv",
		Protocol:     domain.ProtocolTorrent,
		Status:       download.ItemStatusCompleted,
		TotalSize:    4000,
		OutputPath:   relDir,
		CanBeRemoved: true,
	}
	dlClient.setItems(item)

	newSvc := func() *scheduler.Service {
		t.Helper()
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               clock,
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		return svc
	}

	// Poll 1: .en.srt cannot be installed, so its video does not commit either.
	svc := newSvc()
	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads 1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1", poll1)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("client item must NOT be removed when sidecar failed: removed=%v", removed)
	}
	if _, err := os.Stat(subSrc); err != nil {
		t.Fatalf("source subtitle %q must still exist after failed transfer: %v", subSrc, err)
	}

	hist1, err := st.ReadQueries().ListHistoryByDownloadID(ctx, "TV-SUB-FAIL-1")
	if err != nil {
		t.Fatalf("ListHistoryByDownloadID: %v", err)
	}
	for _, h := range hist1 {
		if h.EventType == string(domain.HistoryEventImported) {
			t.Fatalf("the video committed without its subtitle; hist=%+v", hist1)
		}
	}
	if files, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID); err != nil || len(files) != 0 {
		t.Fatalf("episode file catalogued without its subtitle: %+v, %v", files, err)
	}
	if ep, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID); err != nil || ep.EpisodeFileID.Valid {
		t.Fatalf("episode linked without its subtitle: %+v, %v", ep, err)
	}

	// Live refresh must NOT declare the download Imported.
	nowNano.Store(baseNow.Add(10 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	if q := svc.ListTVQueue(); len(q) != 1 || q[0].State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("expected import_blocked after live refresh, got %+v", q)
	}

	// Simulate process restart while the sidecar obstacle is STILL present.
	svcRestarted := newSvc()
	nowNano.Store(baseNow.Add(20 * time.Second).UnixNano())
	pollRestart, err := svcRestarted.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads after restart: %v", err)
	}
	if pollRestart.Imported != 0 || pollRestart.Blocked != 1 {
		t.Fatalf("pollRestart = %+v, want Imported=0 Blocked=1 while sidecar still blocked", pollRestart)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("client item must NOT be removed after restart before sidecar transfers: removed=%v", removed)
	}
	failed := item
	failed.Status = download.ItemStatusFailed
	dlClient.setItems(failed)
	if poll, err := svcRestarted.RefreshMonitoredDownloads(ctx); err != nil || poll.Failed != 0 {
		t.Fatalf("failed client status during an unfinished import = %+v, %v; want no failure handling", poll, err)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("failed client status removed the download of an unfinished import: %v", removed)
	}
	dlClient.setItems(item)
	nowNano.Store(baseNow.Add(25 * time.Second).UnixNano())
	svcRestarted.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	if q := svcRestarted.ListTVQueue(); len(q) != 1 || q[0].State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("restarted live refresh must keep import_blocked while sidecar pending, got %+v", q)
	}

	// Remove the obstacle directory at expectedSubDest and retry full poll.
	if err := os.RemoveAll(expectedSubDest); err != nil {
		t.Fatalf("remove obstacle: %v", err)
	}
	nowNano.Store(baseNow.Add(35 * time.Second).UnixNano())
	poll2, err := svcRestarted.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads retry: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 after sidecar retry (queue=%+v)", poll2, svcRestarted.ListTVQueue())
	}

	// Subtitle must now be transferred to the library and client item removed.
	gotSub, err := os.ReadFile(expectedSubDest)
	if err != nil {
		t.Fatalf("expected transferred subtitle at %q: %v", expectedSubDest, err)
	}
	if string(gotSub) != subPayload {
		t.Fatalf("subtitle content = %q, want %q", string(gotSub), subPayload)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 || removed[0] != "TV-SUB-FAIL-1" {
		t.Fatalf("expected client item removed after full transfer including sidecar, removed=%v", removed)
	}
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efRows) != 1 {
		t.Fatalf("expected 1 episode file in library, got %d (err=%v)", len(efRows), err)
	}

	// The client listing the removed item again, after a restart, neither
	// imports it again nor brings it back to the queue: its job was removed.
	svcAfterComplete := newSvc()
	completedItem := download.DownloadItem{
		DownloadID:   "TV-SUB-FAIL-1",
		AddedAt:      &addedAt,
		Title:        "Severance.S01E01.1080p.WEB-DL.x264-SUBFAIL",
		Category:     "tv",
		Protocol:     domain.ProtocolTorrent,
		Status:       download.ItemStatusCompleted,
		TotalSize:    4000,
		OutputPath:   relDir,
		CanBeRemoved: false,
	}
	activeItem := download.DownloadItem{
		DownloadID:    "TV-KEEP-ACTIVE",
		Title:         "Severance.S01E01.720p.WEB-DL.x264-ACTIVE",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     4000,
		RemainingSize: 2000,
	}
	dlClient.setItems(completedItem, activeItem)
	nowNano.Store(baseNow.Add(45 * time.Second).UnixNano())
	poll3, err := svcAfterComplete.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads after complete: %v", err)
	}
	if poll3.Imported != 0 || poll3.Blocked != 0 {
		t.Fatalf("poll3 = %+v, want Imported=0 Blocked=0 (the removed job is not imported again)", poll3)
	}
	for _, q := range svcAfterComplete.ListTVQueue() {
		if q.ID == "TV-SUB-FAIL-1" {
			t.Fatalf("the removed download came back to the queue after a full poll: %+v", q)
		}
	}

	// ...and on live refresh by a fresh service.
	svcLive := newSvc()
	dlClient.setItems(activeItem)
	nowNano.Store(baseNow.Add(50 * time.Second).UnixNano())
	if _, err := svcLive.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads seed active item for live refresh: %v", err)
	}
	// The active item's progress changes in the same listing, so the
	// refresh is seen to process what it listed.
	activeItem.RemainingSize = 1234
	dlClient.setItems(completedItem, activeItem)
	nowNano.Store(baseNow.Add(55 * time.Second).UnixNano())
	listedBefore := dlClient.snapshotListCalls()
	svcLive.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	if dlClient.snapshotListCalls() == listedBefore {
		t.Fatal("live refresh never listed the client while it showed the removed download")
	}
	activeSeen := false
	for _, q := range svcLive.ListTVQueue() {
		if q.ID == "TV-SUB-FAIL-1" {
			t.Fatalf("the removed download came back to the queue on live refresh: %+v", q)
		}
		if q.ID == activeItem.DownloadID {
			activeSeen = true
			if q.SizeLeft != 1234 {
				t.Fatalf("active item after live refresh: size left %d, want the listing's 1234", q.SizeLeft)
			}
		}
	}
	if !activeSeen {
		t.Fatal("live refresh dropped the active item from the queue")
	}

	replacementAt := baseNow.Add(50 * time.Second)
	completedItem.AddedAt = &replacementAt
	completedItem.OutputPath = filepath.Join(dlDir, "new-download")
	completedItem.CanBeRemoved = true
	dlClient.setItems(completedItem, activeItem)
	nowNano.Store(baseNow.Add(60 * time.Second).UnixNano())
	svcLive.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	for _, q := range svcLive.ListTVQueue() {
		if q.ID == completedItem.DownloadID && q.State == domain.TrackedDownloadStateImported {
			t.Fatalf("live refresh reused the previous item's completion: %+v", q)
		}
	}
	if poll, err := svcLive.RefreshMonitoredDownloads(ctx); err != nil || poll.Imported != 0 || poll.Blocked != 1 {
		t.Fatalf("replacement download poll = %+v, %v; want blocked without importing", poll, err)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removed = %v; want only the previously completed item removed", removed)
	}
}

// When E01 commits and E02 fails in a season pack, E01 must emit its import event/callback
// immediately during the partial poll and must NOT emit a duplicate on the successful retry.
func TestTVPartialSeasonPackEmitsImportEffectsOncePerCommittedEpisodeAcrossRetry(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, _, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	packDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL.x264-EFFECTS")
	seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-EFFECTS.mkv"), "ep1-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-EFFECTS.mkv"), "ep2-bytes", now.Add(-2*time.Minute))

	if _, err := st.WriterDB().ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_ep2_effects BEFORE INSERT ON history
		WHEN NEW.episode_id = %d
		BEGIN
			SELECT RAISE(ABORT, 'simulated ep2 failure');
		END;
	`, epRows[1].ID)); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	addedAt := now.Add(-time.Hour)
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-PARTIAL-EFFECTS-1",
		AddedAt:    &addedAt,
		Title:      "Severance.S01.1080p.WEB-DL.x264-EFFECTS",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  2000,
		OutputPath: packDir,
	})

	bus := scheduler.NewEventBus()
	eventsCh, unsubscribe := bus.Subscribe(64)
	defer unsubscribe()

	var cbMu sync.Mutex
	cbCounts := make(map[int64]int)
	cbDone := make(chan int64, 4)

	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store:    st,
			EventBus: bus,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider),
		scheduler.WithOnEpisodesImported(func(_ context.Context, ids []int64) {
			cbMu.Lock()
			for _, id := range ids {
				cbCounts[id]++
			}
			cbMu.Unlock()
			for _, id := range ids {
				cbDone <- id
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	drainImportedEvents := func() map[int64]int {
		out := make(map[int64]int)
		for {
			select {
			case ev := <-eventsCh:
				if ev.Type != scheduler.EventEpisodeImported {
					continue
				}
				if impFile, ok := ev.Resource.(importer.ImportedEpisodeFile); ok {
					for _, ep := range impFile.Episodes {
						out[ep.ID]++
					}
				}
			default:
				return out
			}
		}
	}

	// Poll 1: E01 commits, E02 fails -> E01 effects MUST fire once now.
	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads 1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1", poll1)
	}

	select {
	case id := <-cbDone:
		if id != epRows[0].ID {
			t.Fatalf("expected callback for E01 (%d) on partial poll, got %d", epRows[0].ID, id)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for E01 onEpisodesImported callback during partial poll")
	}

	ev1 := drainImportedEvents()
	if ev1[epRows[0].ID] != 1 || ev1[epRows[1].ID] != 0 {
		t.Fatalf("after poll1 EventEpisodeImported counts = %v, want E01=1 E02=0", ev1)
	}

	// Drop trigger and run Poll 2: E02 commits, E01 is skipped idempotently -> ONLY E02 emits.
	if _, err := st.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_ep2_effects`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	poll2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads 2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0", poll2)
	}

	select {
	case id := <-cbDone:
		if id != epRows[1].ID {
			t.Fatalf("expected callback for E02 (%d) on retry poll, got %d", epRows[1].ID, id)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for E02 onEpisodesImported callback during retry poll")
	}
	svc.Stop()

	ev2 := drainImportedEvents()
	if ev2[epRows[0].ID] != 0 || ev2[epRows[1].ID] != 1 {
		t.Fatalf("after poll2 EventEpisodeImported counts = %v, want E01=0 E02=1 (no duplicate E01)", ev2)
	}

	cbMu.Lock()
	defer cbMu.Unlock()
	if cbCounts[epRows[0].ID] != 1 || cbCounts[epRows[1].ID] != 1 {
		t.Fatalf("total onEpisodesImported counts = %v, want E01=1 E02=1", cbCounts)
	}
}

// A blocked subtitle in a move-mode season pack stops the import at its
// episode: that episode and the ones after it keep their sources and leave
// nothing in the library, the ones before it are installed and linked, and
// the client item stays. After the blocker is cleared, a fresh service
// imports the rest with their subtitles and removes the client item.
func TestTVMovePackRetryInstallsEveryEpisodeWithItsSubtitle(t *testing.T) {
	for _, blocked := range []int{1, 2} {
		t.Run(fmt.Sprintf("E%02d blocked", blocked), func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			tvRoot := filepath.Join(tmp, "tv")
			dlDir := filepath.Join(tmp, "downloads")
			for _, d := range []string{tvRoot, dlDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			st := openTestStore(t, tmp)
			_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
			dlRow := seedMockDownloadClientRow(t, st, "nzbget-move")
			seedTVGrab(t, st, seriesRow.ID, dlRow.ID, "TV-MOVE-PACK-1", "Severance.S01.1080p.WEB-DL.x264-MOVEPACK", epRows[0].ID, epRows[1].ID)
			if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
				t.Fatalf("enable remove_completed_downloads: %v", err)
			}

			baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			seedSimpleTVNaming(t, st, baseNow)
			var nowNano atomic.Int64
			nowNano.Store(baseNow.UnixNano())

			packDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL.x264-MOVEPACK")
			ep1Vid := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-MOVEPACK.mkv")
			ep1Sub := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-MOVEPACK.en.srt")
			ep2Vid := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-MOVEPACK.mkv")
			ep2Sub := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-MOVEPACK.en.srt")
			seedFakeVideoFile(t, ep1Vid, "ep1-move-bytes", baseNow.Add(-2*time.Minute))
			seedFakeVideoFile(t, ep2Vid, "ep2-move-bytes", baseNow.Add(-2*time.Minute))
			if err := os.WriteFile(ep1Sub, []byte("1\n00:00:01,000 --> 00:00:02,000\nE01 sub\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ep2Sub, []byte("1\n00:00:01,000 --> 00:00:02,000\nE02 sub\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			// Block one episode's subtitle destination with a directory so that
			// episode cannot be installed with its subtitle; an episode before
			// it in the pack may still commit, and the download stays blocked.
			seasonDir := filepath.Join(seriesRow.Path, "Season 01")
			ep1SubDest := filepath.Join(seasonDir, "Severance - S01E01 - Episode 1.en.srt")
			ep2SubDest := filepath.Join(seasonDir, "Severance - S01E02 - Episode 2.en.srt")
			blockedSubDest := ep1SubDest
			if blocked == 2 {
				blockedSubDest = ep2SubDest
			}
			if err := os.MkdirAll(filepath.Join(blockedSubDest, "nested-blocker"), 0o755); err != nil {
				t.Fatal(err)
			}

			dlClient := &mockDownloadClient{
				cfg: domain.DownloadClientConfig{
					ID:                       dlRow.ID,
					Name:                     dlRow.Name,
					Enabled:                  true,
					Priority:                 1,
					RemoveCompletedDownloads: true,
				},
			}
			addedAt := baseNow.Add(-time.Hour)
			dlClient.setItems(download.DownloadItem{
				DownloadID:   "TV-MOVE-PACK-1",
				AddedAt:      &addedAt,
				Title:        "Severance.S01.1080p.WEB-DL.x264-MOVEPACK",
				Category:     "tv",
				Protocol:     domain.ProtocolUsenet,
				Status:       download.ItemStatusCompleted,
				TotalSize:    4000,
				OutputPath:   packDir,
				CanMoveFiles: true,
				CanBeRemoved: true,
			})

			newSvc := func() *scheduler.Service {
				svc, err := scheduler.NewService(scheduler.ServiceConfig{
					Store: st,
					DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
						return dlClient, nil
					},
					Prober:              &stubSchedulerProber{},
					AllowedDownloadDirs: []string{dlDir},
					RootFolders:         []string{tvRoot},
					ReadinessAge:        5 * time.Second,
					SampleMinDuration:   1 * time.Second,
					Clock:               func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
				}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
				if err != nil {
					t.Fatalf("NewService: %v", err)
				}
				return svc
			}

			// Attempt 1 leaves the download blocked and in its client, even if an
			// earlier episode committed with its subtitle.
			svc1 := newSvc()
			poll1, err := svc1.RefreshMonitoredDownloads(ctx)
			if err != nil {
				t.Fatalf("poll1: %v", err)
			}
			if poll1.Imported != 0 || poll1.Blocked != 1 {
				t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1", poll1)
			}
			if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
				t.Fatalf("client item must NOT be removed after a sidecar failure, removed=%v", removed)
			}
			// The blocked episode keeps both its sources and leaves nothing in
			// the library. An episode before it in the pack is installed with its
			// subtitle and linked; the pack's later episodes are not reached.
			type episodeFiles struct{ vid, sub, subDest string }
			eps := []episodeFiles{{ep1Vid, ep1Sub, ep1SubDest}, {ep2Vid, ep2Sub, ep2SubDest}}
			for i, ep := range eps {
				videoDest := strings.TrimSuffix(ep.subDest, ".en.srt") + ".mkv"
				linked, err := st.ReadQueries().GetEpisode(ctx, epRows[i].ID)
				if err != nil {
					t.Fatal(err)
				}
				if i+1 < blocked {
					if _, err := os.Lstat(videoDest); err != nil {
						t.Fatalf("E%02d video before the blocked episode: %v", i+1, err)
					}
					if _, err := os.Lstat(ep.subDest); err != nil {
						t.Fatalf("E%02d subtitle before the blocked episode: %v", i+1, err)
					}
					if !linked.EpisodeFileID.Valid {
						t.Fatalf("E%02d before the blocked episode is not linked", i+1)
					}
					// Its sources were moved, so the retry starts from a
					// partly moved pack.
					for _, src := range []string{ep.vid, ep.sub} {
						if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("E%02d source %s before the blocked episode = %v, want moved", i+1, src, err)
						}
					}
					continue
				}
				if _, err := os.Stat(ep.vid); err != nil {
					t.Fatalf("E%02d source video after the subtitle failure: %v", i+1, err)
				}
				if _, err := os.Stat(ep.sub); err != nil {
					t.Fatalf("E%02d source subtitle after the subtitle failure: %v", i+1, err)
				}
				if _, err := os.Lstat(videoDest); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("E%02d video destination after the subtitle failure = %v, want not exist", i+1, err)
				}
				if ep.subDest != blockedSubDest {
					if _, err := os.Lstat(ep.subDest); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("E%02d subtitle destination after the subtitle failure = %v, want not exist", i+1, err)
					}
				}
				if linked.EpisodeFileID.Valid {
					t.Fatalf("E%02d linked although its pack's subtitle failed", i+1)
				}
			}

			// Unblock the subtitle destination and retry on a restarted service instance.
			if err := os.RemoveAll(blockedSubDest); err != nil {
				t.Fatalf("remove subtitle blocker dir: %v", err)
			}
			nowNano.Store(baseNow.Add(30 * time.Second).UnixNano())
			svc2 := newSvc()
			poll2, err := svc2.RefreshMonitoredDownloads(ctx)
			if err != nil {
				t.Fatalf("poll2: %v", err)
			}
			if poll2.Imported != 1 || poll2.Blocked != 0 {
				t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 (queue=%+v)", poll2, svc2.ListTVQueue())
			}

			// Both E01 and E02 subtitles must now be present in the library, and the download removed.
			gotSub1, err := os.ReadFile(ep1SubDest)
			if err != nil || !strings.Contains(string(gotSub1), "E01 sub") {
				t.Fatalf("expected E01 subtitle recovered at %q, content=%q err=%v", ep1SubDest, string(gotSub1), err)
			}
			gotSub2, err := os.ReadFile(ep2SubDest)
			if err != nil || !strings.Contains(string(gotSub2), "E02 sub") {
				t.Fatalf("expected E02 subtitle transferred at %q, content=%q err=%v", ep2SubDest, string(gotSub2), err)
			}
			if removed := dlClient.snapshotRemoved(); len(removed) != 1 || removed[0] != "TV-MOVE-PACK-1" {
				t.Fatalf("expected client item removed only after E01 & E02 sidecars succeeded, removed=%v", removed)
			}
			for i, epRow := range epRows {
				gotEp, err := st.ReadQueries().GetEpisode(ctx, epRow.ID)
				if err != nil || !gotEp.EpisodeFileID.Valid {
					t.Fatalf("expected E0%d linked in DB, got %+v (err=%v)", i+1, gotEp, err)
				}
				// The linked row is the episode's own video, with the
				// download's bytes, beside its subtitle.
				file, err := st.ReadQueries().GetEpisodeFile(ctx, gotEp.EpisodeFileID.Int64)
				if err != nil {
					t.Fatalf("E0%d's episode file %d: %v", i+1, gotEp.EpisodeFileID.Int64, err)
				}
				wantPath := strings.TrimSuffix([]string{ep1SubDest, ep2SubDest}[i], ".en.srt") + ".mkv"
				if resolved, err := filepath.EvalSymlinks(wantPath); err != nil || file.Path != resolved {
					t.Fatalf("E0%d's episode file is %q, want %q", i+1, file.Path, wantPath)
				}
				if got, err := os.ReadFile(file.Path); err != nil || string(got) != fmt.Sprintf("ep%d-move-bytes", i+1) {
					t.Fatalf("E0%d's video = %q, %v; want the download's bytes", i+1, got, err)
				}
			}
		})
	}
}

// Two NZBGet clients report the same numeric download ID ("42") for different
// episodes of one series. Each client's item is its own job: client 1's
// import neither stands in for nor removes client 2's download before client
// 2's episode is imported.
func TestTVJobsOfTwoUsenetClientsSharingADownloadIDAreScopedToTheirClient(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, _, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	clientRow1 := seedMockDownloadClientRow(t, st, "nzbget-1")
	clientRow2 := seedMockDownloadClientRow(t, st, "nzbget-2")
	for _, id := range []int64{clientRow1.ID, clientRow2.ID} {
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET kind = 'nzbget', remove_completed_downloads = 1 WHERE id = ?`, id); err != nil {
			t.Fatalf("enable remove_completed_downloads for %d: %v", id, err)
		}
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ep1Dir := filepath.Join(dlDir, "nzb1-ep1")
	ep2Dir := filepath.Join(dlDir, "nzb2-ep2")
	seedFakeVideoFile(t, filepath.Join(ep1Dir, "Severance.S01E01.1080p.WEB-DL.x264-NZB1.mkv"), "ep1-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, filepath.Join(ep2Dir, "Severance.S01E02.1080p.WEB-DL.x264-NZB2.mkv"), "ep2-bytes", now.Add(-2*time.Minute))

	dl1 := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: clientRow1.ID, Name: clientRow1.Name, Kind: domain.DownloadClientKindNZBGet, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}
	dl2 := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: clientRow2.ID, Name: clientRow2.Name, Kind: domain.DownloadClientKindNZBGet, Enabled: true, Priority: 2, RemoveCompletedDownloads: true},
	}
	// Both clients report the same completion time, so the download ID and
	// the generation collide, and only the client tells their jobs apart;
	// removal needs that client's import record.
	addedAt := now.Add(-time.Hour)
	seedTVGrab(t, st, epRows[0].SeriesID, clientRow1.ID, "42", "Severance.S01E01.1080p.WEB-DL.x264-NZB1", epRows[0].ID)
	seedTVGrab(t, st, epRows[1].SeriesID, clientRow2.ID, "42", "Severance.S01E02.1080p.WEB-DL.x264-NZB2", epRows[1].ID)
	dl1.setItems(download.DownloadItem{
		DownloadID:   "42",
		AddedAt:      &addedAt,
		Title:        "Severance.S01E01.1080p.WEB-DL.x264-NZB1",
		Category:     "tv",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   ep1Dir,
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
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: client 1 imports E01 with numeric ID "42".
	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 1 {
		t.Fatalf("poll1.Imported = %d, want 1", poll1.Imported)
	}

	// Now client 2 finishes E02 under the SAME numeric ID "42".
	dl2.setItems(download.DownloadItem{
		DownloadID:   "42",
		AddedAt:      &addedAt,
		Title:        "Severance.S01E02.1080p.WEB-DL.x264-NZB2",
		Category:     "tv",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   ep2Dir,
		CanBeRemoved: true,
	})

	poll2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 (client 2 must import E02 instead of colliding with client 1)", poll2)
	}

	ep2, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
	if err != nil || !ep2.EpisodeFileID.Valid {
		t.Fatalf("expected E02 imported and linked in DB, got %+v (err=%v)", ep2, err)
	}
	if removed2 := dl2.snapshotRemoved(); len(removed2) != 1 || removed2[0] != "42" {
		t.Fatalf("expected client 2 item removed only after E02 import, removed=%v", removed2)
	}
}

// Two clients may report the same download ID, generation and title. One
// client's completed import record must not remove the other's download.
func TestTVRemovalProofIsScopedToTheClient(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	_, series, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	rows := []sqlc.DownloadClient{seedMockDownloadClientRow(t, st, "qbit-1"), seedMockDownloadClientRow(t, st, "qbit-2")}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	addedAt := now.Add(-time.Hour)
	const title = "Severance.S01E01.1080p.WEB-DL"
	clients := make(map[int64]*mockDownloadClient, len(rows))
	for i, row := range rows {
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, row.ID); err != nil {
			t.Fatal(err)
		}
		seedTVGrab(t, st, series.ID, row.ID, "77", title, epRows[0].ID)
		dir := filepath.Join(dlDir, row.Name)
		if i == 0 {
			seedFakeVideoFile(t, filepath.Join(dir, title+".mkv"), "episode one", now.Add(-time.Minute))
		} else if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		clients[row.ID] = &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Name: row.Name, Enabled: true, Priority: i + 1, RemoveCompletedDownloads: true}}
		clients[row.ID].setItems(download.DownloadItem{
			DownloadID: "77", Title: title, OutputPath: dir, Category: "tv", Protocol: domain.ProtocolTorrent,
			Status: download.ItemStatusCompleted, AddedAt: &addedAt, CanBeRemoved: true,
		})
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) { return clients[cfg.ID], nil },
		RootFolders: []string{tvRoot}, AllowedDownloadDirs: []string{dlDir}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if removed := clients[rows[0].ID].snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("first client's proven download removed = %v, want it removed", removed)
	}
	if removed := clients[rows[1].ID].snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("second client's unproven download was removed: %v", removed)
	}
}

// A partial season-pack import (E01 imported, E02 failed) must NOT be
// treated as a completed download by RefreshActiveDownloadsIfStale or RefreshMonitoredDownloads,
// must NOT be deleted from the download client, and must retry and complete E02 once unblocked.
func TestPartialSeasonPackImportDoesNotMarkDownloadCompleteOrDeleteClientItem(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")
	seedTVGrab(t, st, seriesRow.ID, dlRow.ID, "TV-PACK-PARTIAL-1", "Severance.S01.1080p.BluRay-PACK", epRows[0].ID, epRows[1].ID)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatalf("enable remove_completed_downloads: %v", err)
	}

	var nowNano atomic.Int64
	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowNano.Store(baseNow.UnixNano())
	clock := func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }

	packDir := filepath.Join(dlDir, "Severance.S01.1080p.BluRay-PACK")
	ep1Path := filepath.Join(packDir, "Severance.S01E01.1080p.BluRay.x264-PACK.mkv")
	ep2Path := filepath.Join(packDir, "Severance.S01E02.1080p.BluRay.x264-PACK.mkv")
	seedFakeVideoFile(t, ep1Path, "ep1-pack", baseNow.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep2Path, "ep2-pack", baseNow.Add(-2*time.Minute))

	// Fail DB history insert ONLY for E02 so E01 commits its HistoryEventImported row while E02 fails.
	if _, err := st.WriterDB().ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_ep2_pr6_partial BEFORE INSERT ON history
		WHEN NEW.episode_id = %d
		BEGIN
			SELECT RAISE(ABORT, 'simulated ep2 import failure');
		END;
	`, epRows[1].ID)); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                       dlRow.ID,
			Name:                     dlRow.Name,
			Enabled:                  true,
			Priority:                 1,
			RemoveCompletedDownloads: true,
		},
	}
	addedAt := baseNow.Add(-time.Hour)
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "TV-PACK-PARTIAL-1",
		AddedAt:      &addedAt,
		Title:        "Severance.S01.1080p.BluRay-PACK",
		Category:     "tv",
		Protocol:     domain.ProtocolTorrent,
		Status:       download.ItemStatusCompleted,
		TotalSize:    4000,
		OutputPath:   packDir,
		CanBeRemoved: true,
	})

	newSvc := func() *scheduler.Service {
		t.Helper()
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               clock,
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		return svc
	}

	svc := newSvc()

	// Poll 1: E01 imports, E02 fails -> pack must be ImportBlocked and NOT removed from client.
	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads 1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1", poll1)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("expected partial pack NOT removed from download client, removed=%v", removed)
	}

	// Verify the partial commit actually wrote E01's imported history row (and NOT E02's)
	// before exercising live refresh and restart recovery.
	histAfterPoll1, err := st.ReadQueries().ListHistoryByDownloadID(ctx, "TV-PACK-PARTIAL-1")
	if err != nil {
		t.Fatalf("ListHistoryByDownloadID after poll1: %v", err)
	}
	var e01Imported, e02Imported bool
	for _, h := range histAfterPoll1 {
		if h.EventType != string(domain.HistoryEventImported) || !h.EpisodeID.Valid {
			continue
		}
		switch h.EpisodeID.Int64 {
		case epRows[0].ID:
			e01Imported = true
		case epRows[1].ID:
			e02Imported = true
		}
	}
	if !e01Imported || e02Imported {
		t.Fatalf("after partial poll1: e01Imported=%v e02Imported=%v (want true, false); history=%+v", e01Imported, e02Imported, histAfterPoll1)
	}

	// Lightweight queue refresh must NOT fast-forward the partial pack to Imported.
	nowNano.Store(baseNow.Add(10 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	tvTracked := svc.ListTVQueue()
	if len(tvTracked) != 1 || tvTracked[0].State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("expected pack to remain import_blocked after lightweight refresh, got %+v", tvTracked)
	}

	// Simulate process restart with empty tracked store while E02 trigger is still active:
	// neither RefreshMonitoredDownloads nor RefreshActiveDownloadsIfStale may treat E01's
	// HistoryEventImported row as a completed download or remove the client item.
	svcAfterRestart := newSvc()
	nowNano.Store(baseNow.Add(15 * time.Second).UnixNano())
	pollAfterRestart, err := svcAfterRestart.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads after restart: %v", err)
	}
	if pollAfterRestart.Imported != 0 || pollAfterRestart.Blocked != 1 {
		t.Fatalf("pollAfterRestart = %+v, want Imported=0 Blocked=1", pollAfterRestart)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("expected partial pack NOT removed after restart, removed=%v", removed)
	}
	nowNano.Store(baseNow.Add(20 * time.Second).UnixNano())
	svcAfterRestart.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	tvRestarted := svcAfterRestart.ListTVQueue()
	if len(tvRestarted) != 1 || tvRestarted[0].State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("restarted lightweight refresh must not treat single imported episode as completed download, got %+v", tvRestarted)
	}

	// Remove the failure trigger and run full poll: E01 skips idempotently, E02 imports,
	// pack transitions to Imported, and client item is removed.
	if _, err := st.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_ep2_pr6_partial`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	nowNano.Store(baseNow.Add(30 * time.Second).UnixNano())
	poll2, err := svcAfterRestart.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads 2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0", poll2)
	}
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 2 {
		t.Fatalf("expected both E01 and E02 imported after retry, got %d files", len(efRows))
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 || removed[0] != "TV-PACK-PARTIAL-1" {
		t.Fatalf("expected completed pack removed after all episodes imported, removed=%v", removed)
	}
}
