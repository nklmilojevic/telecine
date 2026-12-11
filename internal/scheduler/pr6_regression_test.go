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
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// PR #6 P0 (service.go:535): A partial season-pack import (E01 imported, E02 failed) must NOT be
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

// PR #6 P1 (commands.go:531 & commands.go:1181):
//   - Path-targeted scans deduplicate/conflict by cleaned path regardless of downloadClientId or custom dedup key.
//   - Client-poll scans (empty path) ignore importMode so different importMode values do not falsely conflict.
func TestScanCommandDeduplicationAndImportModeConflictUseActualTarget(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, t.TempDir())
	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(1))
	for _, name := range []string{"DownloadedMoviesScan", "DownloadedEpisodesScan"} {
		runner.RegisterHandler(name, func(context.Context, domain.Command) (string, error) {
			return "ok", nil
		})
	}

	for _, cmdName := range []string{"DownloadedMoviesScan", "DownloadedEpisodesScan"} {
		t.Run(cmdName, func(t *testing.T) {
			// Verify BuildDeduplicationKey uses cleaned path (ignoring downloadClientId) for path scans,
			// and uses downloadClientId for client-poll scans.
			kPath1, err := scheduler.BuildDeduplicationKey(cmdName, `{"path":"/downloads/media/.","downloadClientId":1,"importMode":"copy"}`)
			if err != nil {
				t.Fatalf("BuildDeduplicationKey kPath1: %v", err)
			}
			kPath2, err := scheduler.BuildDeduplicationKey(cmdName, `{"path":"/downloads/media","downloadClientId":99,"importMode":"move"}`)
			if err != nil {
				t.Fatalf("BuildDeduplicationKey kPath2: %v", err)
			}
			if kPath1 != kPath2 {
				t.Fatalf("BuildDeduplicationKey path scans diverged across downloadClientId: %q vs %q", kPath1, kPath2)
			}
			kPoll1, err := scheduler.BuildDeduplicationKey(cmdName, `{"downloadClientId":1}`)
			if err != nil {
				t.Fatalf("BuildDeduplicationKey kPoll1: %v", err)
			}
			kPoll2, err := scheduler.BuildDeduplicationKey(cmdName, `{"downloadClientId":2}`)
			if err != nil {
				t.Fatalf("BuildDeduplicationKey kPoll2: %v", err)
			}
			if kPoll1 == kPoll2 {
				t.Fatalf("BuildDeduplicationKey client-poll scans should differ by downloadClientId: %q", kPoll1)
			}

			// 1. Same cleaned path + same importMode + DIFFERENT downloadClientId -> deduplicates to same command.
			first, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": "/downloads/" + cmdName + "/item/.", "downloadClientId": 1, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("Enqueue first path scan: %v", err)
			}
			dupDiffClient, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": "/downloads/" + cmdName + "/item", "downloadClientId": 2, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("Enqueue duplicate path scan with different client ID: %v", err)
			}
			if dupDiffClient.ID != first.ID {
				t.Fatalf("expected same-path scan with different client ID to deduplicate: got %d, want %d", dupDiffClient.ID, first.ID)
			}

			// 2. Same cleaned path + DIFFERENT importMode + custom dedup key -> ErrCommandConflict.
			_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:             cmdName,
				DeduplicationKey: "custom-override-" + cmdName,
				Body:             map[string]any{"path": "/downloads/" + cmdName + "/item", "downloadClientId": 3, "importMode": "move"},
				Trigger:          domain.CommandTriggerManual,
			})
			if !errors.Is(err, scheduler.ErrCommandConflict) {
				t.Fatalf("expected ErrCommandConflict for conflicting importMode on same path with custom dedup key, got %v", err)
			}

			// 3. Client-poll scans (empty path) ignore importMode: copy vs move must deduplicate, NOT conflict.
			poll1, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"downloadClientId": 7, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("Enqueue client-poll scan 1: %v", err)
			}
			poll2, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"downloadClientId": 7, "importMode": "move"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("Enqueue client-poll scan 2 with different importMode should not conflict: %v", err)
			}
			if poll2.ID != poll1.ID {
				t.Fatalf("expected client-poll scans to deduplicate to %d, got %d", poll1.ID, poll2.ID)
			}
		})
	}
}

// PR #6 P1 (service.go:490): RefreshActiveDownloadsIfStale must update tracked TV download progress
// without rebuilding the full TV decision state (quality profiles, custom formats, blocklist).
func TestRefreshActiveDownloadsIfStaleRefreshesTVWithoutRebuildingDecisionState(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	qp, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	var nowNano atomic.Int64
	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowNano.Store(baseNow.UnixNano())

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "TV-LIVE-PROG-1",
		Title:         "Severance.S01E01.1080p.WEB-DL.x264-LIVE",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 600,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{tvRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Seed the active download via an initial full poll so HasActiveDownloads() is true.
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("initial RefreshMonitoredDownloads: %v", err)
	}

	// Now corrupt quality_profiles.items_json so loadTVDecisionState would fail if called,
	// proving refreshActiveDownloadStatus does not rebuild the full TV decision state.
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE quality_profiles SET items_json = '{corrupt' WHERE id = ?`, qp.ID); err != nil {
		t.Fatalf("corrupt quality_profiles: %v", err)
	}

	// Update existing download progress and introduce a second untracked TV download.
	dlClient.setItems(
		download.DownloadItem{
			DownloadID:    "TV-LIVE-PROG-1",
			Title:         "Severance.S01E01.1080p.WEB-DL.x264-LIVE",
			Category:      "tv",
			Protocol:      domain.ProtocolTorrent,
			Status:        download.ItemStatusDownloading,
			TotalSize:     1000,
			RemainingSize: 250,
		},
		download.DownloadItem{
			DownloadID:    "TV-LIVE-PROG-2",
			Title:         "Severance.S01E02.1080p.WEB-DL.x264-LIVE2",
			Category:      "tv",
			Protocol:      domain.ProtocolTorrent,
			Status:        download.ItemStatusDownloading,
			TotalSize:     2000,
			RemainingSize: 1500,
		},
	)
	nowNano.Store(baseNow.Add(5 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 2 {
		t.Fatalf("expected 2 tracked TV queue items after lightweight refresh, got %d (%+v)", len(tvQueue), tvQueue)
	}
	byID := make(map[string]scheduler.TrackedTVDownload, len(tvQueue))
	for _, item := range tvQueue {
		byID[item.ID] = item
	}
	if got := byID["TV-LIVE-PROG-1"]; got.SizeLeft != 250 {
		t.Fatalf("TV-LIVE-PROG-1 SizeLeft = %d, want 250", got.SizeLeft)
	}
	if got := byID["TV-LIVE-PROG-2"]; got.SeriesID != seriesRow.ID || len(got.EpisodeIDs) != 1 || got.EpisodeIDs[0] != epRows[1].ID || got.SizeLeft != 1500 {
		t.Fatalf("unexpected TV-LIVE-PROG-2 linkage/progress: %+v (want series=%d ep=%d sizeLeft=1500)", got, seriesRow.ID, epRows[1].ID)
	}
}

// PR #6 P1 (service.go:3051): TV import paths (both RefreshMonitoredDownloads and DownloadedEpisodesScan)
// must enforce skipFreeSpaceCheckWhenImporting and minimumFreeSpaceWhenImporting.
func TestTVFreeSpaceSettingEnforcedDuringCompletedImportAndEpisodeScan(t *testing.T) {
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
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Configure TV import free-space check enabled with 100 MiB reserve while only 20 MiB is free.
	enforceCfg, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenImporting": false,
		"minimumFreeSpaceWhenImporting":   100,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(enforceCfg),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	ep1File := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-SPACE.mkv")
	ep2File := filepath.Join(dlDir, "Severance.S01E02.1080p.WEB-DL.x264-SPACE.mkv")
	seedFakeVideoFile(t, ep1File, "ep1-space", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep2File, "ep2-space", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-LOWSPACE-1",
		Title:      "Severance.S01E01.1080p.WEB-DL.x264-SPACE",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  1024,
		OutputPath: ep1File,
	})

	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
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
		scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			return 20 * 1024 * 1024, nil // 20 MiB < 100 MiB reserve
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. RefreshMonitoredDownloads must block the import due to insufficient free space.
	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1", pollRes)
	}
	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 || tvQueue[0].State != domain.TrackedDownloadStateImportBlocked || len(tvQueue[0].StatusMessages) == 0 || !strings.Contains(strings.ToLower(strings.Join(tvQueue[0].StatusMessages[0].Messages, " ")), "insufficient disk space") {
		t.Fatalf("expected ImportBlocked with insufficient disk space message, got %+v", tvQueue)
	}

	// 2. DownloadedEpisodesScan must also fail with ErrInsufficientDiskSpace.
	if _, err := svc.DownloadedEpisodesScan(ctx, ep2File, 0); !errors.Is(err, scheduler.ErrInsufficientDiskSpace) {
		t.Fatalf("DownloadedEpisodesScan err = %v, want ErrInsufficientDiskSpace", err)
	}

	// 3. Setting skipFreeSpaceCheckWhenImporting=true allows both imports with the same 20 MiB free.
	skipCfg, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenImporting": true,
		"minimumFreeSpaceWhenImporting":   100,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(skipCfg),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	if importedCount, err := svc.DownloadedEpisodesScan(ctx, ep2File, 0); err != nil || importedCount != 1 {
		t.Fatalf("DownloadedEpisodesScan with skip=true: (%d, %v), want (1, nil)", importedCount, err)
	}
	pollRes2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads with skip=true: %v", err)
	}
	if pollRes2.Imported != 1 || pollRes2.Blocked != 0 {
		t.Fatalf("pollRes2 = %+v, want Imported=1 Blocked=0", pollRes2)
	}
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 2 {
		t.Fatalf("expected 2 imported episode files after skipping free space check, got %d", len(efRows))
	}
}

// PR #6 P1 (tracked.go:519): RefreshActiveDownloadsIfStale must NOT transition a failed client item
// to terminal TrackedDownloadStateFailed; terminal failure handling (state transition, blocklist,
// failed history) belongs to the full RefreshMonitoredDownloads poll.
func TestRefreshActiveDownloadsIfStaleLeavesTerminalFailureToFullPoll(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(movieRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	var nowNano atomic.Int64
	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowNano.Store(baseNow.UnixNano())

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "MOVIE-FAIL-DEFER-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-FAIL",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     2000,
		RemainingSize: 1000,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{movieRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("initial RefreshMonitoredDownloads: %v", err)
	}

	// Client reports failure before the next full poll.
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "MOVIE-FAIL-DEFER-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-FAIL",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusFailed,
		Message:       "CRC check failed",
		TotalSize:     2000,
		RemainingSize: 1000,
	})
	nowNano.Store(baseNow.Add(5 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	if !svc.HasActiveDownloads() {
		t.Fatalf("expected HasActiveDownloads() == true before full poll handles failure")
	}
	tracked := svc.TrackedDownloads()
	if len(tracked) != 1 {
		t.Fatalf("tracked len = %d, want 1", len(tracked))
	}
	if tracked[0].State.IsTerminal() {
		t.Fatalf("lightweight refresh must not transition to terminal state %q", tracked[0].State)
	}
	if tracked[0].ClientStatus != string(download.ItemStatusFailed) {
		t.Fatalf("expected ClientStatus=%q propagated on lightweight refresh, got %q", download.ItemStatusFailed, tracked[0].ClientStatus)
	}

	// Verify no failed history or blocklist written yet.
	histBefore, err := st.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: movieRow.ID, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(histBefore) != 0 {
		t.Fatalf("expected 0 history events before full poll, got %d", len(histBefore))
	}
	blBefore, err := st.ReadQueries().ListBlocklistByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(blBefore) != 0 {
		t.Fatalf("expected 0 blocklist entries before full poll, got %+v", blBefore)
	}

	// Full poll now executes terminal failure handling: Failed state + failed history + blocklist.
	nowNano.Store(baseNow.Add(10 * time.Second).UnixNano())
	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("full RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Failed != 1 {
		t.Fatalf("pollRes.Failed = %d, want 1", pollRes.Failed)
	}
	trackedAfter := svc.TrackedDownloads()
	if len(trackedAfter) != 1 || trackedAfter[0].State != domain.TrackedDownloadStateFailed {
		t.Fatalf("expected TrackedDownloadStateFailed after full poll, got %+v", trackedAfter)
	}
	histAfter, err := st.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: movieRow.ID, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	foundFailed := false
	for _, h := range histAfter {
		if h.EventType == string(domain.HistoryEventFailed) {
			foundFailed = true
		}
	}
	if !foundFailed {
		t.Fatalf("expected HistoryEventFailed recorded by full poll, got %+v", histAfter)
	}
	blAfter, err := st.ReadQueries().ListBlocklistByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	matchedBlocklist := 0
	for _, b := range blAfter {
		if b.SourceTitle == "Arrival.2016.1080p.WEB-DL.x264-FAIL" {
			matchedBlocklist++
		}
	}
	if matchedBlocklist != 1 {
		t.Fatalf("expected 1 matching blocklist entry after full poll, got %d (%+v)", matchedBlocklist, blAfter)
	}
}

// PR #6 P1 (tv_service.go:1655): An external completed TV download whose source file is hard-linked
// to the already-imported library episode file must complete idempotently rather than blocking as
// "Not an upgrade".
func TestExternalTVDownloadPreservesSameFileIdempotencyDuringUpgradeValidation(t *testing.T) {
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
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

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
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Import E01 at Bluray-1080p (profile cutoff) from a release directory matching the client title.
	initialDir := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-SAME")
	initialPath := filepath.Join(initialDir, "Severance.S01E01.1080p.BluRay.x264-SAME.mkv")
	seedFakeVideoFile(t, initialPath, "same-inode-bytes", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, initialDir, 0); err != nil {
		t.Fatalf("seed import: %v", err)
	}

	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efRows) != 1 {
		t.Fatalf("ListEpisodeFilesBySeries: len=%d err=%v", len(efRows), err)
	}
	libPath := efRows[0].Path

	// Create an external download hardlink pointing to the exact same library inode (no grab history).
	hardlinkDir := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-EXTERNAL")
	if err := os.MkdirAll(hardlinkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hardlinkPath := filepath.Join(hardlinkDir, "Severance.S01E01.1080p.BluRay.x264-SAME.mkv")
	if err := os.Link(libPath, hardlinkPath); err != nil {
		t.Fatalf("os.Link(%q, %q): %v", libPath, hardlinkPath, err)
	}

	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-SAME-INODE-EXT",
		Title:      "Severance.S01E01.1080p.BluRay.x264-SAME",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  int64(len("same-inode-bytes")),
		OutputPath: hardlinkDir,
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 1 || pollRes.Blocked != 0 {
		t.Fatalf("pollRes = %+v, want Imported=1 Blocked=0 for same-inode external download (queue=%+v)", pollRes, svc.ListTVQueue())
	}

	efRowsAfter, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efRowsAfter) != 1 || efRowsAfter[0].ID != efRows[0].ID {
		t.Fatalf("expected existing episode file ID=%d preserved idempotently, got %+v (err=%v)", efRows[0].ID, efRowsAfter, err)
	}
}

// PR #6 P1 (tv_service.go:1716 & tv_service.go:1759):
//   - When downloadPropersAndRepacks="doNotUpgrade", revision-only PROPER replacements are rejected
//     for both single-episode and season-pack external downloads, while genuine CF upgrades are allowed.
//   - When profile.UpgradeAllowed=false, higher-quality external downloads are rejected even when
//     the existing file's quality is below FirstAllowedQuality.
func TestExternalTVUpgradePropersDisabledAndUpgradesDisabled(t *testing.T) {
	t.Run("rejects revision-only PROPER when propers disabled but allows CF upgrade", func(t *testing.T) {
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
		qp, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
		dlRow := seedMockDownloadClientRow(t, st, "qbit")

		// Seed a Custom Format "ATVP" with score +100 and cutoffFormatScore 200 on the series profile.
		specsJSON, err := json.Marshal([]domain.CustomFormatSpecification{
			{Spec: domain.ReleaseTitleSpecification{Name: "ATVP", Required: true, Pattern: `\bATVP\b`}},
		})
		if err != nil {
			t.Fatal(err)
		}
		cfRow, err := st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
			Name:                            "ATVP",
			MediaType:                       string(domain.MediaTypeSeries),
			IncludeCustomFormatWhenRenaming: 0,
			SpecificationsJson:              string(specsJSON),
		})
		if err != nil {
			t.Fatalf("CreateCustomFormatWithMediaType: %v", err)
		}
		itemsJSON, _ := json.Marshal(qp.Items)
		formatItemsJSON, _ := json.Marshal([]domain.ProfileFormatItem{
			{FormatID: cfRow.ID, FormatName: cfRow.Name, Score: 100},
		})
		if _, err := st.WriteQueries().UpdateQualityProfile(ctx, sqlc.UpdateQualityProfileParams{
			ID:                    qp.ID,
			Name:                  qp.Name,
			UpgradeAllowed:        1,
			Cutoff:                int64(qp.Cutoff),
			ItemsJson:             string(itemsJSON),
			FormatItemsJson:       string(formatItemsJSON),
			MinFormatScore:        0,
			CutoffFormatScore:     200,
			MinUpgradeFormatScore: 1,
			LanguageID:            1,
		}); err != nil {
			t.Fatalf("UpdateQualityProfile: %v", err)
		}

		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		nowStr := now.Format(time.RFC3339)
		tvMM, _ := json.Marshal(map[string]any{
			"downloadPropersAndRepacks": "doNotUpgrade",
			"seasonPackUpgrade":         "all",
		})
		if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
			Key:       "tv_mediamanagement",
			ValueJson: string(tvMM),
			UpdatedAt: nowStr,
		}); err != nil {
			t.Fatal(err)
		}

		dlClient := &mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		}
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
			Clock:               func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}

		// Seed E01 with 1080p WEB-DL v1 (no ATVP CF).
		baseFile := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
		seedFakeVideoFile(t, baseFile, "base-v1", now.Add(-2*time.Minute))
		if _, err := svc.DownloadedEpisodesScan(ctx, baseFile, 0); err != nil {
			t.Fatalf("seed baseFile: %v", err)
		}

		// 1. Single-episode and season-pack PROPER (revision-only, no CF improvement) must both be blocked.
		properSingle := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.PROPER.x264-GRP.mkv")
		seedFakeVideoFile(t, properSingle, "proper-single", now.Add(-2*time.Minute))

		properPackDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL.PROPER-GRP")
		properPackFile := filepath.Join(properPackDir, "Severance.S01E01.1080p.WEB-DL.PROPER.x264-GRP.mkv")
		seedFakeVideoFile(t, properPackFile, "proper-pack", now.Add(-2*time.Minute))

		dlClient.setItems(
			download.DownloadItem{
				DownloadID: "TV-PROPER-SINGLE",
				Title:      "Severance.S01E01.1080p.WEB-DL.PROPER.x264-GRP",
				Category:   "tv",
				Protocol:   domain.ProtocolTorrent,
				Status:     download.ItemStatusCompleted,
				TotalSize:  1200,
				OutputPath: properSingle,
			},
			download.DownloadItem{
				DownloadID: "TV-PROPER-PACK",
				Title:      "Severance.S01.1080p.WEB-DL.PROPER-GRP",
				Category:   "tv",
				Protocol:   domain.ProtocolTorrent,
				Status:     download.ItemStatusCompleted,
				TotalSize:  1200,
				OutputPath: properPackDir,
			},
		)

		pollRes, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("RefreshMonitoredDownloads propers disabled: %v", err)
		}
		if pollRes.Imported != 0 || pollRes.Blocked != 2 {
			t.Fatalf("pollRes = %+v, want Imported=0 Blocked=2 when propers disabled", pollRes)
		}

		// 2. PROPER that ALSO carries the +100 ATVP Custom Format upgrade must be accepted.
		properCF := filepath.Join(dlDir, "Severance.S01E01.1080p.ATVP.WEB-DL.PROPER.x264-GRP.mkv")
		seedFakeVideoFile(t, properCF, "proper-atvp-cf", now.Add(-2*time.Minute))
		dlClient.setItems(download.DownloadItem{
			DownloadID: "TV-PROPER-CF-UPG",
			Title:      "Severance.S01E01.1080p.ATVP.WEB-DL.PROPER.x264-GRP",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1300,
			OutputPath: properCF,
		})
		pollRes2, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("RefreshMonitoredDownloads proper+CF: %v", err)
		}
		if pollRes2.Imported != 1 || pollRes2.Blocked != 0 {
			t.Fatalf("pollRes2 = %+v, want Imported=1 Blocked=0 for PROPER+CF upgrade (queue=%+v)", pollRes2, svc.ListTVQueue())
		}
		efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
		if err != nil || len(efRows) != 1 || !strings.Contains(efRows[0].SceneName, "ATVP") {
			t.Fatalf("expected ATVP file imported, got %+v (err=%v)", efRows, err)
		}
	})

	t.Run("honors disabled upgrades even when existing file is below FirstAllowedQuality", func(t *testing.T) {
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
		qp, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
		dlRow := seedMockDownloadClientRow(t, st, "qbit")

		// Profile with UpgradeAllowed=false and SDTV disallowed (below FirstAllowedQuality=WEBDL-720p).
		itemsJSON, _ := json.Marshal([]domain.QualityProfileItem{
			{Quality: &domain.QualitySDTV, Allowed: false},
			{Quality: &domain.QualityWEBDL720p, Allowed: true},
			{Quality: &domain.QualityWEBDL1080p, Allowed: true},
		})
		if _, err := st.WriteQueries().UpdateQualityProfile(ctx, sqlc.UpdateQualityProfileParams{
			ID:                    qp.ID,
			Name:                  qp.Name,
			UpgradeAllowed:        0,
			Cutoff:                int64(domain.QualityWEBDL1080p.ID),
			ItemsJson:             string(itemsJSON),
			FormatItemsJson:       "[]",
			MinFormatScore:        0,
			CutoffFormatScore:     0,
			MinUpgradeFormatScore: 1,
			LanguageID:            1,
		}); err != nil {
			t.Fatalf("UpdateQualityProfile: %v", err)
		}

		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		dlClient := &mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		}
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
			Clock:               func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}

		// Seed E01 with SDTV (below FirstAllowedQuality).
		sdtvFile := filepath.Join(dlDir, "Severance.S01E01.SDTV.x264-OLD.mkv")
		seedFakeVideoFile(t, sdtvFile, "sdtv-existing", now.Add(-2*time.Minute))
		if _, err := svc.DownloadedEpisodesScan(ctx, sdtvFile, 0); err != nil {
			t.Fatalf("seed sdtvFile: %v", err)
		}

		// External single-episode and season-pack 1080p WEB-DL downloads must BOTH be rejected
		// because UpgradeAllowed is false.
		hiSingle := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-UPG.mkv")
		seedFakeVideoFile(t, hiSingle, "hi-single", now.Add(-2*time.Minute))

		hiPackDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL-UPG")
		hiPackFile := filepath.Join(hiPackDir, "Severance.S01E01.1080p.WEB-DL.x264-UPG.mkv")
		seedFakeVideoFile(t, hiPackFile, "hi-pack", now.Add(-2*time.Minute))

		dlClient.setItems(
			download.DownloadItem{
				DownloadID: "TV-NOUPG-SINGLE",
				Title:      "Severance.S01E01.1080p.WEB-DL.x264-UPG",
				Category:   "tv",
				Protocol:   domain.ProtocolTorrent,
				Status:     download.ItemStatusCompleted,
				TotalSize:  1500,
				OutputPath: hiSingle,
			},
			download.DownloadItem{
				DownloadID: "TV-NOUPG-PACK",
				Title:      "Severance.S01.1080p.WEB-DL-UPG",
				Category:   "tv",
				Protocol:   domain.ProtocolTorrent,
				Status:     download.ItemStatusCompleted,
				TotalSize:  1500,
				OutputPath: hiPackDir,
			},
		)

		pollRes, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("RefreshMonitoredDownloads: %v", err)
		}
		if pollRes.Imported != 0 || pollRes.Blocked != 2 {
			t.Fatalf("pollRes = %+v, want Imported=0 Blocked=2 when UpgradeAllowed=false", pollRes)
		}
		efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
		if err != nil || len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "SDTV") {
			t.Fatalf("expected original SDTV file untouched when upgrades disabled, got %+v (err=%v)", efRows, err)
		}
	})
}
