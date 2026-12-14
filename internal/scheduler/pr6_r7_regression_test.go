package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"github.com/nklmilojevic/telecine/internal/indexer"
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
				if result.Imported != 1 || result.Blocked != 0 || len(marked) != 1 || len(removed) != 1 {
					t.Fatalf("poll after remaining episode arrived = %+v, marked = %v, removed = %v", result, marked, removed)
				}
				var completed int
				if err := st.WriterDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM episode_import_attempts WHERE download_id = ? AND completed_at IS NOT NULL`, strings.ToUpper(item.DownloadID)).Scan(&completed); err != nil || completed != 1 {
					t.Fatalf("completed pack attempts = %d: %v", completed, err)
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

// PR #6 Round-7 P0 (service.go:570 & processPolledTVItem):
// When the final episode commits (writing HistoryEventImported) but its subtitle sidecar
// transfer fails, neither live refresh nor full poll (including after a restart) may declare
// the download imported or call RemoveItem(..., true). Once the obstacle is cleared, retry
// transfers the unfinished sidecar, persists the download-level completion marker, marks
// Imported, and removes the client item.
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

	// Verify durable completion marker survives another restart on full poll...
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
		t.Fatalf("poll3 = %+v, want Imported=0 Blocked=0 (durable completion marker skips re-import)", poll3)
	}
	foundAfterFullPoll := false
	for _, q := range svcAfterComplete.ListTVQueue() {
		if q.ID == "TV-SUB-FAIL-1" {
			if q.State != domain.TrackedDownloadStateImported {
				t.Fatalf("expected full poll to recognize durable completion marker as Imported, got %+v", q)
			}
			foundAfterFullPoll = true
		}
	}
	if !foundAfterFullPoll {
		t.Fatalf("expected TV-SUB-FAIL-1 in TV queue after full poll, got %+v", svcAfterComplete.ListTVQueue())
	}

	// ...and independently on live refresh using a fresh service that never saw TV-SUB-FAIL-1 in a full poll.
	svcLive := newSvc()
	dlClient.setItems(activeItem)
	nowNano.Store(baseNow.Add(50 * time.Second).UnixNano())
	if _, err := svcLive.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads seed active item for live refresh: %v", err)
	}
	dlClient.setItems(completedItem, activeItem)
	nowNano.Store(baseNow.Add(55 * time.Second).UnixNano())
	svcLive.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	foundCompletedLive := false
	for _, q := range svcLive.ListTVQueue() {
		if q.ID == "TV-SUB-FAIL-1" {
			if q.State != domain.TrackedDownloadStateImported {
				t.Fatalf("expected live refresh to recognize durable completion marker as Imported without preceding full poll, got %+v", q)
			}
			foundCompletedLive = true
		}
	}
	if !foundCompletedLive {
		t.Fatalf("expected TV-SUB-FAIL-1 discovered by live refresh in TV queue, got %+v", svcLive.ListTVQueue())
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

// PR #6 Round-7 P1 (commands.go:550):
// Active scan conflict fallback must use an indexed lookup by (name, scan_target) instead of
// scanning all active commands, must populate the target index for custom-dedup-key scans,
// and must handle pre-existing active rows written before command_scan_targets existed.
func TestScanCommandTargetIndexNarrowsFallbackAndBackfillsPreExistingRows(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)

	preExistingDir := filepath.Join(tmp, "dl", "preexisting")
	customKeyDir := filepath.Join(tmp, "dl", "customkey")
	for _, d := range []string{preExistingDir, customKeyDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	nowStr := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	preBody, _ := json.Marshal(map[string]any{"path": preExistingDir, "importMode": "copy"})
	// Insert a pre-existing active scan directly into commands (before command_scan_targets exists),
	// plus unrelated active commands.
	if _, err := st.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
		Name:             "DownloadedMoviesScan",
		BodyJson:         string(preBody),
		Status:           string(domain.CommandStatusQueued),
		Priority:         0,
		TriggerSource:    string(domain.CommandTriggerManual),
		QueuedAt:         nowStr,
		DeduplicationKey: "legacy-custom-key-preexisting",
	}); err != nil {
		t.Fatalf("seed pre-existing scan command: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := st.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
			Name:             "RefreshMovie",
			BodyJson:         fmt.Sprintf(`{"movieId":%d}`, i+1),
			Status:           string(domain.CommandStatusQueued),
			Priority:         0,
			TriggerSource:    string(domain.CommandTriggerManual),
			QueuedAt:         nowStr,
			DeduplicationKey: fmt.Sprintf("RefreshMovie:%d", i+1),
		}); err != nil {
			t.Fatalf("seed unrelated command %d: %v", i, err)
		}
	}

	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(1))
	runner.RegisterHandler("DownloadedMoviesScan", func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})

	// 1. Pre-existing row backfilled: conflicting mode on the same path must return ErrCommandConflict.
	_, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": preExistingDir, "importMode": "move"},
		Trigger: domain.CommandTriggerManual,
	})
	if !errors.Is(err, scheduler.ErrCommandConflict) {
		t.Fatalf("expected ErrCommandConflict against pre-existing active scan, got %v", err)
	}

	// 2. Custom-dedup-key scan populates command_scan_targets and rejects conflicting mode under default key.
	customCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:             "DownloadedMoviesScan",
		Body:             map[string]any{"path": customKeyDir, "importMode": "copy"},
		Trigger:          domain.CommandTriggerManual,
		DeduplicationKey: "caller-custom-key-1",
	})
	if err != nil {
		t.Fatalf("enqueue custom-key scan: %v", err)
	}
	_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": customKeyDir, "importMode": "move"},
		Trigger: domain.CommandTriggerManual,
	})
	if !errors.Is(err, scheduler.ErrCommandConflict) {
		t.Fatalf("expected ErrCommandConflict against custom-key scan, got %v", err)
	}

	// 3. Aborting customCmd removes its target index entry so a conflicting mode can now enqueue cleanly.
	// (EXPLAIN QUERY PLAN coverage for the exact production SQL constants lives in commands_internal_test.go.)
	if _, err := runner.AbortCommand(ctx, customCmd.ID); err != nil {
		t.Fatalf("AbortCommand: %v", err)
	}
	var targetRowCount int
	if err := st.WriterDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM command_scan_targets WHERE command_id = ?`, customCmd.ID).Scan(&targetRowCount); err != nil {
		t.Fatalf("count command_scan_targets after abort: %v", err)
	}
	if targetRowCount != 0 {
		t.Fatalf("command_scan_targets rows for aborted command %d = %d, want 0", customCmd.ID, targetRowCount)
	}
	afterAbort, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": customKeyDir, "importMode": "move"},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("enqueue after abort should succeed, got %v", err)
	}
	if afterAbort.ID == customCmd.ID {
		t.Fatalf("expected new command ID after abort, got same ID %d", afterAbort.ID)
	}
}

// PR #6 Round-7 P1 (commands.go:1224):
// Scan target normalization must resolve symlinks and absolute paths so a real directory and an
// in-root symlink to it produce the same dedup identity and reject conflicting copy/move modes,
// while preserving original command bodies and missing-path behavior.
func TestScanCommandTargetCanonicalizesSymlinksAndPreservesBodyAndMissingPaths(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "downloads", "real-release")
	linkDir := filepath.Join(tmp, "downloads", "symlink-release")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkErr := os.Symlink(realDir, linkDir)

	st := openTestStore(t, tmp)
	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(1))
	for _, name := range []string{"DownloadedMoviesScan", "DownloadedEpisodesScan"} {
		runner.RegisterHandler(name, func(context.Context, domain.Command) (string, error) {
			return "ok", nil
		})
	}

	for _, cmdName := range []string{"DownloadedMoviesScan", "DownloadedEpisodesScan"} {
		t.Run(cmdName+"/symlink", func(t *testing.T) {
			if symlinkErr != nil {
				t.Skipf("symlinks unavailable: %v", symlinkErr)
			}
			// BuildDeduplicationKey must yield identical keys for real path and symlink.
			realBody, _ := json.Marshal(map[string]any{"path": realDir, "importMode": "copy"})
			linkBody, _ := json.Marshal(map[string]any{"path": linkDir, "importMode": "move"})
			kReal, err := scheduler.BuildDeduplicationKey(cmdName, string(realBody))
			if err != nil {
				t.Fatalf("BuildDeduplicationKey real: %v", err)
			}
			kLink, err := scheduler.BuildDeduplicationKey(cmdName, string(linkBody))
			if err != nil {
				t.Fatalf("BuildDeduplicationKey link: %v", err)
			}
			if kReal != kLink {
				t.Fatalf("expected identical dedup keys for real path and symlink: %q vs %q", kReal, kLink)
			}

			// Enqueue copy via linkDir first, then move via realDir -> ErrCommandConflict.
			first, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": linkDir, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("enqueue copy via linkDir: %v", err)
			}
			// Original command body must remain intact (preserving the submitted symlink spelling).
			var decodedFirst struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal([]byte(first.BodyJSON), &decodedFirst); err != nil {
				t.Fatalf("unmarshal first.BodyJSON: %v", err)
			}
			if decodedFirst.Path != linkDir {
				t.Fatalf("expected original BodyJSON path %q, got %q (raw=%s)", linkDir, decodedFirst.Path, first.BodyJSON)
			}

			_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": realDir, "importMode": "move"},
				Trigger: domain.CommandTriggerManual,
			})
			if !errors.Is(err, scheduler.ErrCommandConflict) {
				t.Fatalf("expected ErrCommandConflict for copy(linkDir) vs move(realDir), got %v", err)
			}

			// Same mode (copy) via realDir deduplicates to the original command.
			dup, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": realDir, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("enqueue copy via realDir: %v", err)
			}
			if dup.ID != first.ID {
				t.Fatalf("expected same-mode realDir scan to deduplicate to ID %d, got %d", first.ID, dup.ID)
			}

		})
		t.Run(cmdName+"/missing_path", func(t *testing.T) {
			// Missing paths without traversal segments still normalize cleanly and detect conflicts.
			missingA := filepath.Join(tmp, "downloads", "not-yet-created") + filepath.FromSlash("/./leaf/")
			missingB := filepath.Join(tmp, "downloads", "not-yet-created", "leaf")
			missCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": missingA, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("enqueue missing path copy: %v", err)
			}
			var decodedMiss struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal([]byte(missCmd.BodyJSON), &decodedMiss); err != nil {
				t.Fatalf("unmarshal missCmd.BodyJSON: %v", err)
			}
			if decodedMiss.Path != missingA {
				t.Fatalf("expected missing path %q preserved in BodyJSON, got %q", missingA, decodedMiss.Path)
			}
			_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": missingB, "importMode": "move"},
				Trigger: domain.CommandTriggerManual,
			})
			if !errors.Is(err, scheduler.ErrCommandConflict) {
				t.Fatalf("expected ErrCommandConflict for missing path mode conflict, got %v", err)
			}

			// Traversal '..' segments must be rejected before binding/normalization.
			traversalPath := filepath.Join(tmp, "downloads", "not-yet-created") + filepath.FromSlash("/sub/../leaf")
			_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": traversalPath, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if !errors.Is(err, importer.ErrPathTraversal) {
				t.Fatalf("expected ErrPathTraversal for '..' scan path, got %v", err)
			}
		})
	}
}

// PR #6 Round-7 P1 (service.go:486):
// RefreshActiveDownloadsIfStale must poll clients first and update already-linked tracked items
// without loading unrelated movie_files rows (a corrupted movie_files row must not break progress updates).
func TestRefreshActiveDownloadsIfStaleSkipsUnrelatedMovieFileReads(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	movieRoot := filepath.Join(tmp, "movies")
	for _, d := range []string{tvRoot, movieRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "TV-LIVE-FASTPATH-1",
		Title:         "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 800,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{tvRoot, movieRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Full poll links the TV download.
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("initial RefreshMonitoredDownloads: %v", err)
	}

	// Insert an unrelated movie_files row with corrupt quality_json; loadAllMovies would fail on it.
	if _, err := st.WriterDB().ExecContext(ctx, `
		INSERT INTO movie_files (movie_id, relative_path, path, size, date_added, quality_json, media_info_json, languages_json)
		VALUES (?, 'Arrival.mkv', ?, 100, ?, '{not-valid-json', '{}', '[]')
	`, movieRow.ID, filepath.Join(movieRoot, "Arrival (2016)", "Arrival.mkv"), baseNow.Format(time.RFC3339)); err != nil {
		t.Fatalf("insert corrupt movie_files row: %v", err)
	}

	// Advance client download progress and invoke lightweight refresh.
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "TV-LIVE-FASTPATH-1",
		Title:         "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 200,
	})
	nowNano.Store(baseNow.Add(10 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 {
		t.Fatalf("tvQueue len = %d, want 1", len(tvQueue))
	}
	if tvQueue[0].SizeLeft != 200 {
		t.Fatalf("expected live progress updated to SizeLeft=200 despite corrupt movie_files row, got %d", tvQueue[0].SizeLeft)
	}
}

// PR #6 Round-7 P1 (service.go:507):
// If ListEpisodesBySeries fails for a newly discovered external TV download during live refresh,
// refresh must NOT commit incomplete linkage (positive SeriesID with empty EpisodeIDs) and must
// NOT cache the failed read; once episodes can be read again, linkage completes cleanly.
func TestRefreshActiveDownloadsIfStaleDoesNotCommitIncompleteEpisodeLinkageOnQueryFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	movieRoot := filepath.Join(tmp, "movies")
	for _, d := range []string{tvRoot, movieRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	_, _ = seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	activeMovieItem := download.DownloadItem{
		DownloadID:    "MOVIE-KEEP-ACTIVE-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-GRP",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 700,
	}
	newTVItem := download.DownloadItem{
		DownloadID:    "TV-EP-ERR-1",
		Title:         "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 500,
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(activeMovieItem)

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{tvRoot, movieRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Track activeMovieItem so HasActiveDownloads() is true and RefreshActiveDownloadsIfStale runs.
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("initial RefreshMonitoredDownloads: %v", err)
	}

	// Now a new external TV download appears while ListEpisodesBySeries fails.
	dlClient.setItems(activeMovieItem, newTVItem)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET season_number = 'corrupt' WHERE id = ?`, epRows[0].ID); err != nil {
		t.Fatalf("corrupt episodes.season_number: %v", err)
	}

	nowNano.Store(baseNow.Add(5 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	// Must NOT have committed a tracked entry with SeriesID > 0 and empty EpisodeIDs.
	for _, q := range svc.ListTVQueue() {
		if q.ID == "TV-EP-ERR-1" {
			t.Fatalf("must not commit incomplete episode linkage after ListEpisodesBySeries failure: %+v", q)
		}
	}

	// Restore valid season_number and retry live refresh: linkage must now succeed with both SeriesID and EpisodeIDs.
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET season_number = 1 WHERE id = ?`, epRows[0].ID); err != nil {
		t.Fatalf("restore episodes.season_number: %v", err)
	}
	nowNano.Store(baseNow.Add(15 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 {
		t.Fatalf("expected 1 linked TV queue item after recovery, got %+v", tvQueue)
	}
	if tvQueue[0].SeriesID != seriesRow.ID || len(tvQueue[0].EpisodeIDs) != 1 || tvQueue[0].EpisodeIDs[0] != epRows[0].ID {
		t.Fatalf("expected SeriesID=%d EpisodeIDs=[%d], got %+v", seriesRow.ID, epRows[0].ID, tvQueue[0])
	}
}

// PR #6 Round-7 P1 (service.go:3086 & service.go:3090):
//   - TV import space check is enforced independently of skipFreeSpaceCheckWhenGrabbing.
//   - A disk-space measurement error fails closed with ErrInsufficientDiskSpace instead of
//     silently bypassing the reserve.
func TestTVImportFreeSpaceFailsClosedOnMeasurementErrorAndEnforcesReserveWhenGrabChecksDisabled(t *testing.T) {
	t.Run("enforces import reserve when grab checks are disabled", func(t *testing.T) {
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
		_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
		dlRow := seedMockDownloadClientRow(t, st, "qbit")

		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		tvMM, _ := json.Marshal(map[string]any{
			"copyUsingHardlinks":              false,
			"skipFreeSpaceCheckWhenGrabbing":  true,
			"skipFreeSpaceCheckWhenImporting": false,
			"minimumFreeSpaceWhenImporting":   100, // 100 MiB reserve
		})
		if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
			Key:       "tv_mediamanagement",
			ValueJson: string(tvMM),
			UpdatedAt: now.Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}

		epSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-LOWSPACE.mkv")
		seedFakeVideoFile(t, epSrc, "video-bytes", now.Add(-2*time.Minute))

		dlClient := &mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		}
		dlClient.setItems(download.DownloadItem{
			DownloadID: "TV-LOWSPACE-1",
			Title:      "Severance.S01E01.1080p.WEB-DL.x264-LOWSPACE",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1000,
			OutputPath: epSrc,
		})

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
		}, scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			return 50 << 20, nil // 50 MiB < 100 MiB reserve
		}))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := svc.DownloadedEpisodesScan(ctx, epSrc, 0); !errors.Is(err, scheduler.ErrInsufficientDiskSpace) {
			t.Fatalf("DownloadedEpisodesScan err = %v, want ErrInsufficientDiskSpace", err)
		}
		pollRes, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("RefreshMonitoredDownloads: %v", err)
		}
		if pollRes.Imported != 0 || pollRes.Blocked != 1 {
			t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1", pollRes)
		}
	})

	t.Run("fails closed when free-space measurement returns an error", func(t *testing.T) {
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
		_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
		dlRow := seedMockDownloadClientRow(t, st, "qbit")

		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		epSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-STATERR.mkv")
		seedFakeVideoFile(t, epSrc, "video-bytes", now.Add(-2*time.Minute))

		dlClient := &mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		}
		dlClient.setItems(download.DownloadItem{
			DownloadID: "TV-STATERR-1",
			Title:      "Severance.S01E01.1080p.WEB-DL.x264-STATERR",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1000,
			OutputPath: epSrc,
		})

		probeErr := errors.New("statfs permission denied")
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
		}, scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			return 0, probeErr
		}))
		if err != nil {
			t.Fatal(err)
		}

		_, scanErr := svc.DownloadedEpisodesScan(ctx, epSrc, 0)
		if !errors.Is(scanErr, scheduler.ErrInsufficientDiskSpace) || !errors.Is(scanErr, probeErr) {
			t.Fatalf("DownloadedEpisodesScan err = %v, want wrapping ErrInsufficientDiskSpace and probeErr", scanErr)
		}

		pollRes, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("RefreshMonitoredDownloads: %v", err)
		}
		if pollRes.Imported != 0 || pollRes.Blocked != 1 {
			t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1 on free-space probe error", pollRes)
		}
	})
}

// PR #6 Round-7 P1 (tv_service.go:1533):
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

// PR #6 Round-7 P1 (tv_service.go:1729):
// After a hardlink import, changing TV naming settings changes the organized destination path
// while the old hardlink still shares the source inode. Validators must compare against the
// NEW organized destination path rather than exempting the candidate as a same-file no-op.
func TestTVImportNoOpCheckUsesActualOrganizedDestinationAfterNamingChange(t *testing.T) {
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

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Step 1: Hardlink-import E01 under default naming with ample space.
	srcPath := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-LINK.mkv")
	seedFakeVideoFile(t, srcPath, strings.Repeat("x", 64*1024), now.Add(-2*time.Minute))

	var reportedFree atomic.Int64
	reportedFree.Store(100 << 30) // 100 GiB initially

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
		return reportedFree.Load(), nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.DownloadedEpisodesScan(ctx, srcPath, 0); err != nil {
		t.Fatalf("initial hardlink import: %v", err)
	}
	efBefore, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efBefore) != 1 {
		t.Fatalf("expected 1 episode file after initial import, got %d (err=%v)", len(efBefore), err)
	}
	sameInode, err := importer.SameFile(srcPath, efBefore[0].Path)
	if err != nil || !sameInode {
		t.Fatalf("expected initial import to hardlink %q <-> %q (same=%v err=%v)", srcPath, efBefore[0].Path, sameInode, err)
	}

	// Step 2: Change tv_naming so organized destination path changes, switch to copy mode,
	// and set reportedFree == reserve (1 MiB) so ANY non-zero copy charge fails free-space check.
	newNaming, _ := json.Marshal(map[string]any{
		"renameEpisodes":        true,
		"standardEpisodeFormat": "{Series Title} - S{season:00}E{episode:00} - RENAMED - {Episode Title}",
		"seasonFolderFormat":    "Season {season:00}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(newNaming),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	tvMMCopy, _ := json.Marshal(map[string]any{
		"copyUsingHardlinks":              false,
		"skipFreeSpaceCheckWhenImporting": false,
		"minimumFreeSpaceWhenImporting":   1, // 1 MiB reserve
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvMMCopy),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	reportedFree.Store(1 << 20) // Exactly 1 MiB free -> 1 MiB - 64 KiB < 1 MiB reserve!
	_, err = svc.DownloadedEpisodesScan(ctx, srcPath, 0)
	if !errors.Is(err, scheduler.ErrInsufficientDiskSpace) {
		t.Fatalf("changed naming + copy mode must NOT exempt old hardlink as no-op; err = %v, want ErrInsufficientDiskSpace", err)
	}

	// With ample space, re-import succeeds at the newly named destination path.
	reportedFree.Store(100 << 30)
	if _, err := svc.DownloadedEpisodesScan(ctx, srcPath, 0); err != nil {
		t.Fatalf("re-import with ample space failed: %v", err)
	}
	efAfter, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efAfter) != 1 || !strings.Contains(efAfter[0].Path, "RENAMED") {
		t.Fatalf("expected file moved to RENAMED path, got %+v (err=%v)", efAfter, err)
	}
}

// PR #6 Round-7 P1 (tv_service.go:1756):
// validateTVImportFreeSpace must charge video bytes for copies (explicit copy mode or cross-device
// EXDEV fallback), not for same-filesystem hardlinks/renames, while retaining the reserve for all modes.
func TestTVImportFreeSpaceChargesCopiesNotSameFilesystemHardlinksOrRenames(t *testing.T) {
	const (
		fileSizeBytes = 4 << 20   // 4 MiB media file
		availBytes    = 2 << 20   // 2 MiB free (< 4 MiB file, > 1 MiB reserve)
		lowAvailBytes = 512 << 10 // 512 KiB free (< 1 MiB reserve)
		reserveMB     = 1         // 1 MiB reserve
	)
	payload := strings.Repeat("A", fileSizeBytes)

	cases := []struct {
		name            string
		hardlinkEnabled bool
		canMoveFiles    bool
		sameFS          bool
		avail           int64
		wantImported    int
		wantBlocked     int
	}{
		{
			name:            "same-filesystem hardlink charges 0 media bytes and succeeds",
			hardlinkEnabled: true,
			canMoveFiles:    false,
			sameFS:          true,
			avail:           availBytes,
			wantImported:    1,
			wantBlocked:     0,
		},
		{
			name:            "same-filesystem move charges 0 media bytes and succeeds",
			hardlinkEnabled: false,
			canMoveFiles:    true,
			sameFS:          true,
			avail:           availBytes,
			wantImported:    1,
			wantBlocked:     0,
		},
		{
			name:            "cross-filesystem hardlink EXDEV fallback charges copy bytes and blocks",
			hardlinkEnabled: true,
			canMoveFiles:    false,
			sameFS:          false,
			avail:           availBytes,
			wantImported:    0,
			wantBlocked:     1,
		},
		{
			name:            "explicit copy mode on same filesystem charges copy bytes and blocks",
			hardlinkEnabled: false,
			canMoveFiles:    false,
			sameFS:          true,
			avail:           availBytes,
			wantImported:    0,
			wantBlocked:     1,
		},
		{
			name:            "same-filesystem hardlink still enforces reserve when avail < reserve",
			hardlinkEnabled: true,
			canMoveFiles:    false,
			sameFS:          true,
			avail:           lowAvailBytes,
			wantImported:    0,
			wantBlocked:     1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
			dlRow := seedMockDownloadClientRow(t, st, "qbit")

			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			tvMM, _ := json.Marshal(map[string]any{
				"copyUsingHardlinks":              tc.hardlinkEnabled,
				"skipFreeSpaceCheckWhenImporting": false,
				"minimumFreeSpaceWhenImporting":   reserveMB,
			})
			if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
				Key:       "tv_mediamanagement",
				ValueJson: string(tvMM),
				UpdatedAt: now.Format(time.RFC3339),
			}); err != nil {
				t.Fatal(err)
			}

			epSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-FSPLAN.mkv")
			seedFakeVideoFile(t, epSrc, payload, now.Add(-2*time.Minute))

			dlClient := &mockDownloadClient{
				cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
			}
			dlClient.setItems(download.DownloadItem{
				DownloadID:   "TV-FSPLAN-1",
				Title:        "Severance.S01E01.1080p.WEB-DL.x264-FSPLAN",
				Category:     "tv",
				Protocol:     domain.ProtocolTorrent,
				Status:       download.ItemStatusCompleted,
				TotalSize:    fileSizeBytes,
				OutputPath:   epSrc,
				CanMoveFiles: tc.canMoveFiles,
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
					return tc.avail, nil
				}),
				scheduler.WithSameFilesystemProvider(func(_, _ string) (bool, error) {
					return tc.sameFS, nil
				}),
			)
			if err != nil {
				t.Fatal(err)
			}

			pollRes, err := svc.RefreshMonitoredDownloads(ctx)
			if err != nil {
				t.Fatalf("RefreshMonitoredDownloads: %v", err)
			}
			if pollRes.Imported != tc.wantImported || pollRes.Blocked != tc.wantBlocked {
				t.Fatalf("pollRes = %+v, want Imported=%d Blocked=%d (queue=%+v)", pollRes, tc.wantImported, tc.wantBlocked, svc.ListTVQueue())
			}
		})
	}
}

// PR #6 Round-7 P1 (tv_service.go:1868):
// When UpgradeAllowed=false and seasonPackUpgrade=any, an external season pack containing a
// missing episode alongside a prohibited higher-quality replacement must be REJECTED.
func TestTVSeasonPackAnyModeHonorsDisabledUpgrades(t *testing.T) {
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
	qp, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	itemsJSON, _ := json.Marshal(qp.Items)
	if _, err := st.WriteQueries().UpdateQualityProfile(ctx, sqlc.UpdateQualityProfileParams{
		ID:                    qp.ID,
		Name:                  qp.Name,
		UpgradeAllowed:        0, // Upgrades disabled
		Cutoff:                int64(qp.Cutoff),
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
	tvMM, _ := json.Marshal(map[string]any{"seasonPackUpgrade": "any"})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvMM),
		UpdatedAt: now.Format(time.RFC3339),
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

	// Seed E01 with 720p WEB-DL; E02 remains missing.
	ep1Orig := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-ORIG.mkv")
	seedFakeVideoFile(t, ep1Orig, "ep1-720p", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, ep1Orig, 0); err != nil {
		t.Fatalf("seed ep1Orig: %v", err)
	}

	// External season pack: E01 is a prohibited 1080p upgrade, E02 fills the missing episode.
	packDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL.x264-NOUPG")
	seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-NOUPG.mkv"), "ep1-1080p", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-NOUPG.mkv"), "ep2-1080p", now.Add(-2*time.Minute))

	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-PACK-UPG-DISABLED",
		Title:      "Severance.S01.1080p.WEB-DL.x264-NOUPG",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  2000,
		OutputPath: packDir,
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1 (disabled upgrades must be binding for season packs under any)", pollRes)
	}

	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "WEBDL-720p") {
		t.Fatalf("expected original WEBDL-720p untouched, got %+v", efRows)
	}
	ep2, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ep2.EpisodeFileID.Valid {
		t.Fatalf("expected E02 unlinked when season pack rejected for disabled upgrade")
	}
}

// PR #6 Round-7 P1 (tv_service.go:1922):
// When an existing renamed library episode file has empty SceneName, calculateEpisodeFileCFs
// must fall back to OriginalFilePath (matching decision.newCustomFormatInputFromEpisodeFile)
// so preserved release tags are scored accurately and prevent non-upgrade replacements.
func TestTVExternalUpgradeScoresOriginalFilePathWhenSceneNameEmpty(t *testing.T) {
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

	atvpSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{
		{Spec: domain.ReleaseTitleSpecification{Name: "ATVP", Required: true, Pattern: `\bATVP\b`}},
	})
	atvpRow, err := st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "ATVP",
		MediaType:          string(domain.MediaTypeSeries),
		SpecificationsJson: string(atvpSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormat ATVP: %v", err)
	}
	nfSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{
		{Spec: domain.ReleaseTitleSpecification{Name: "NF", Required: true, Pattern: `\bNF\b`}},
	})
	nfRow, err := st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "NF",
		MediaType:          string(domain.MediaTypeSeries),
		SpecificationsJson: string(nfSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormat NF: %v", err)
	}

	itemsJSON, _ := json.Marshal(qp.Items)
	formatItemsJSON, _ := json.Marshal([]domain.ProfileFormatItem{
		{FormatID: atvpRow.ID, FormatName: atvpRow.Name, Score: 100},
		{FormatID: nfRow.ID, FormatName: nfRow.Name, Score: 50},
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
	tvNamingJSON, _ := json.Marshal(map[string]any{
		"renameEpisodes":        true,
		"standardEpisodeFormat": "{Series Title} - S{season:00}E{episode:00} - {Episode Title}",
		"seasonFolderFormat":    "Season {season:00}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(tvNamingJSON),
		UpdatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("UpsertSetting tv_naming: %v", err)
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

	// Import E01 carrying ATVP (+100). Organized Path/RelativePath drops the ATVP tag.
	origFile := filepath.Join(dlDir, "Severance.S01E01.1080p.ATVP.WEB-DL.x264-ORIG.mkv")
	seedFakeVideoFile(t, origFile, "ep1-atvp", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, origFile, 0); err != nil {
		t.Fatalf("seed origFile: %v", err)
	}

	// Clear scene_name on the stored episode_files row while preserving original_file_path (containing ATVP).
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episode_files SET scene_name = '' WHERE series_id = ?`, seriesRow.ID); err != nil {
		t.Fatalf("clear scene_name: %v", err)
	}
	efBefore, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efBefore) != 1 {
		t.Fatalf("ListEpisodeFilesBySeries: %d err=%v", len(efBefore), err)
	}
	if strings.Contains(filepath.Base(efBefore[0].Path), "ATVP") || !strings.Contains(filepath.Base(efBefore[0].OriginalFilePath), "ATVP") {
		t.Fatalf("unexpected fixture paths: path=%q orig=%q", efBefore[0].Path, efBefore[0].OriginalFilePath)
	}

	// Candidate with NF (+50 < existing ATVP +100): if OriginalFilePath were ignored (existing scored 0),
	// NF (+50) would falsely be treated as an upgrade!
	nfCand := filepath.Join(dlDir, "Severance.S01E01.1080p.NF.WEB-DL.x264-LOWERCF.mkv")
	seedFakeVideoFile(t, nfCand, "ep1-nf", now.Add(-2*time.Minute))
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-CF-LOWER-1",
		Title:      "Severance.S01E01.1080p.NF.WEB-DL.x264-LOWERCF",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  1200,
		OutputPath: nfCand,
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads lower CF: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1 (NF +50 must NOT replace ATVP +100 preserved in OriginalFilePath)", pollRes)
	}

	// Control: candidate with ATVP+NF (+150 > +100) IS accepted as a genuine CF upgrade.
	bothCand := filepath.Join(dlDir, "Severance.S01E01.1080p.ATVP.NF.WEB-DL.x264-HIGHERCF.mkv")
	seedFakeVideoFile(t, bothCand, "ep1-atvp-nf", now.Add(-2*time.Minute))
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-CF-HIGHER-2",
		Title:      "Severance.S01E01.1080p.ATVP.NF.WEB-DL.x264-HIGHERCF",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  1300,
		OutputPath: bothCand,
	})
	pollRes2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads higher CF: %v", err)
	}
	if pollRes2.Imported != 1 || pollRes2.Blocked != 0 {
		t.Fatalf("pollRes2 = %+v, want Imported=1 Blocked=0 for genuine +150 CF upgrade (queue=%+v)", pollRes2, svc.ListTVQueue())
	}
}

// PR #6 Round-7 P2 (tv_service.go:2572):
// Targeted SearchSeries must probe free space only ONCE per series (relying on the per-series
// cache in evaluateAndGrabTVReleases rather than probing again in buildTVEvalContext).
func TestTVSearchSeriesProbesFreeSpaceOncePerSeries(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET air_date_utc = ? WHERE series_id = ?`, now.AddDate(0, 0, -1).Format(time.RFC3339), seriesRow.ID); err != nil {
		t.Fatal(err)
	}

	var backendURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			payload, err := indexer.BuildTorrent(filepath.Base(r.URL.Path), []byte("probe fixture"), "http://test/ann")
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(payload)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-PROBE1</title>
  <guid>guid-probe-1</guid>
  <enclosure url="%s/download/probe-1.torrent" length="10485760" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="1"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="1111111111111111111111111111111111111111"/>
</item>
<item>
  <title>Severance.S01E02.1080p.WEB-DL.x264-PROBE2</title>
  <guid>guid-probe-2</guid>
  <enclosure url="%s/download/probe-2.torrent" length="10485760" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="2"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="2222222222222222222222222222222222222222"/>
</item>
</channel></rss>`, backendURL, backendURL)
	}))
	defer backend.Close()
	backendURL = backend.URL
	seedTorznabIndexer(t, st, "probe-once-idx", backendURL, 25)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	var probeCalls atomic.Int32
	probeFailure := errors.New("disk probe unavailable")
	probeErr := probeFailure
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			RootFolders: []string{tvRoot},
			Clock:       func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			probeCalls.Add(1)
			return 100 << 30, probeErr
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if grabbed, err := svc.SearchEpisodes(ctx, []int64{episodes[0].ID}); grabbed != 0 || !errors.Is(err, probeFailure) {
		t.Fatalf("SearchEpisodes with failed disk probe: grabbed=%d, err=%v", grabbed, err)
	}
	if grabbed, err := svc.MissingEpisodeSearch(ctx, seriesRow.ID); grabbed != 0 || !errors.Is(err, probeFailure) {
		t.Fatalf("MissingEpisodeSearch with failed disk probe: grabbed=%d, err=%v", grabbed, err)
	}
	probeErr = nil
	probeCalls.Store(0)

	grabbed, err := svc.SearchSeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatalf("SearchSeries: %v", err)
	}
	if grabbed != 2 || len(dlClient.snapshotAdded()) != 2 {
		t.Fatalf("expected both episode releases to be grabbed, got %d grabs and %d client submissions", grabbed, len(dlClient.snapshotAdded()))
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("freeSpaceProvider called %d times during targeted SearchSeries, want 1", got)
	}
}
