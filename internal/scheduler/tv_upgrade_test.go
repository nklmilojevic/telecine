package scheduler_test

import (
	"context"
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
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

//   - Downgrade protection blocks untracked completed TV downloads that do not upgrade existing files.
//   - Updating tvState.episodesBySeries / episodeFilesByID within a poll cycle ensures a second
//     completed download for the same episode in the SAME poll sees the newly imported file.
func TestTVDowngradeProtectionAndIntraPollStateRefresh(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// Two untracked completed downloads for S01E01 in the SAME poll cycle:
	// First is higher-quality Bluray-1080p, second is lower-quality WEBDL-720p.
	bluraySrc := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-HIGH.mkv")
	web720Src := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-LOW.mkv")
	seedFakeVideoFile(t, bluraySrc, "bluray-1080p-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, web720Src, "webdl-720p-bytes", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(
		download.DownloadItem{
			DownloadID:   "TV-SAME-POLL-1",
			Title:        "Severance.S01E01.1080p.BluRay.x264-HIGH",
			Category:     "tv",
			Protocol:     domain.ProtocolTorrent,
			Status:       download.ItemStatusCompleted,
			TotalSize:    2000,
			OutputPath:   bluraySrc,
			CanMoveFiles: true,
		},
		download.DownloadItem{
			DownloadID:   "TV-SAME-POLL-2",
			Title:        "Severance.S01E01.720p.WEB-DL.x264-LOW",
			Category:     "tv",
			Protocol:     domain.ProtocolTorrent,
			Status:       download.ItemStatusCompleted,
			TotalSize:    1000,
			OutputPath:   web720Src,
			CanMoveFiles: true,
		},
	)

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
		t.Fatalf("NewService: %v", err)
	}

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 1 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=1 Blocked=1", pollRes)
	}

	// Verify episode 1 points to the Bluray-1080p file and was NOT downgraded by the 720p item.
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "Bluray-1080p") {
		t.Fatalf("expected single Bluray-1080p episode file, got %+v", efRows)
	}
	ep1, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil {
		t.Fatalf("GetEpisode ep1: %v", err)
	}
	if !ep1.EpisodeFileID.Valid || ep1.EpisodeFileID.Int64 != efRows[0].ID {
		t.Fatalf("ep1.EpisodeFileID = %+v, want %d", ep1.EpisodeFileID, efRows[0].ID)
	}

	// Verify TV queue item 2 is ImportBlocked with "Not an upgrade".
	foundBlocked := false
	for _, q := range svc.ListTVQueue() {
		if q.ID == "TV-SAME-POLL-2" {
			if q.State != domain.TrackedDownloadStateImportBlocked {
				t.Fatalf("second item state = %q, want import_blocked", q.State)
			}
			if len(q.StatusMessages) == 0 || q.StatusMessages[0].Title != "Not an upgrade" {
				t.Fatalf("second item status messages = %+v, want Not an upgrade", q.StatusMessages)
			}
			foundBlocked = true
		}
	}
	if !foundBlocked {
		t.Fatalf("expected TV-SAME-POLL-2 in TV queue")
	}
}

//   - Misleading download client title (1080p BluRay) whose actual episode filename is 720p WEB-DL
//     must be rejected against existing 1080p BluRay before transfer.
//   - Ordinary multi-episode file (S01E01E02) under seasonPackUpgrade=any must NOT replace
//     higher-quality E01 even when E02 is missing.
func TestTVExternalUpgradeEvaluatesActualEpisodeFilesAndRejectsMultiEpisodePackException(t *testing.T) {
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
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)
	tvMM, _ := json.Marshal(map[string]any{"seasonPackUpgrade": "any"})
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

	// Seed E01 with 1080p WEB-DL (below the Bluray-1080p profile cutoff) so the advertised
	// 1080p BluRay client title would qualify as an upgrade while the actual 720p WEB-DL file
	// on disk is a downgrade. E02 remains missing.
	ep1Existing := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-EXISTING.mkv")
	seedFakeVideoFile(t, ep1Existing, "ep1-webdl-1080p", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, ep1Existing, 0); err != nil {
		t.Fatalf("seed ep1Existing: %v", err)
	}

	// Case 1 (#17): Client title advertises 1080p BluRay (an upgrade over WEBDL-1080p),
	// while the actual filename inside is 720p WEB-DL (a downgrade).
	misleadingDir := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-FAKE")
	actualLowFile := filepath.Join(misleadingDir, "Severance.S01E01.720p.WEB-DL.x264-ACTUAL.mkv")
	seedFakeVideoFile(t, actualLowFile, "actual-720p", now.Add(-2*time.Minute))

	// Case 2 (#19): Double episode S01E01E02 (not FullSeason) in 720p WEB-DL while E02 is missing.
	doubleEpFile := filepath.Join(dlDir, "Severance.S01E01E02.720p.WEB-DL.x264-DBL.mkv")
	seedFakeVideoFile(t, doubleEpFile, "double-720p", now.Add(-2*time.Minute))

	dlClient.setItems(
		download.DownloadItem{
			DownloadID: "TV-MISLEADING-1",
			Title:      "Severance.S01E01.1080p.BluRay.x264-FAKE",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1500,
			OutputPath: misleadingDir,
		},
		download.DownloadItem{
			DownloadID: "TV-DOUBLE-EP-2",
			Title:      "Severance.S01E01E02.720p.WEB-DL.x264-DBL",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1500,
			OutputPath: doubleEpFile,
		},
	)

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 2 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=2", pollRes)
	}

	gotNotUpgrade := map[string]bool{}
	for _, q := range svc.ListTVQueue() {
		if q.ID != "TV-MISLEADING-1" && q.ID != "TV-DOUBLE-EP-2" {
			continue
		}
		for _, sm := range q.StatusMessages {
			if strings.Contains(sm.Title, "Not an upgrade") {
				gotNotUpgrade[q.ID] = true
			}
		}
	}
	for _, id := range []string{"TV-MISLEADING-1", "TV-DOUBLE-EP-2"} {
		if !gotNotUpgrade[id] {
			t.Fatalf("expected %s to be blocked with a 'Not an upgrade' status message, queue=%+v", id, svc.ListTVQueue())
		}
	}

	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "WEBDL-1080p") {
		t.Fatalf("expected original WEBDL-1080p untouched, got %+v", efRows)
	}
}

// Partial failure in a multi-file pack refreshes tvState so a subsequent lower-quality
// completion in the same poll cycle cannot downgrade the already-committed episode.
func TestTVPartialPackImportErrorRefreshesStateBeforeLaterPollItem(t *testing.T) {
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

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	packDir := filepath.Join(dlDir, "Severance.S01.1080p.BluRay-PARTIAL")
	ep1High := filepath.Join(packDir, "Severance.S01E01.1080p.BluRay.x264-HIGH.mkv")
	ep2High := filepath.Join(packDir, "Severance.S01E02.1080p.BluRay.x264-HIGH.mkv")
	seedFakeVideoFile(t, ep1High, "ep1-bluray", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep2High, "ep2-bluray", now.Add(-2*time.Minute))

	ep1Low := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-LOW.mkv")
	seedFakeVideoFile(t, ep1Low, "ep1-720p", now.Add(-2*time.Minute))

	// Fail DB history insert ONLY on ep2 so ep1 commits and then the pack returns an error.
	if _, err := st.WriterDB().ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_ep2_partial_poll BEFORE INSERT ON history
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
	dlClient.setItems(
		download.DownloadItem{
			DownloadID: "TV-PARTIAL-PACK",
			Title:      "Severance.S01.1080p.BluRay-PARTIAL",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  4000,
			OutputPath: packDir,
		},
		download.DownloadItem{
			DownloadID: "TV-LOWER-AFTER-PARTIAL",
			Title:      "Severance.S01E01.720p.WEB-DL.x264-LOW",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1000,
			OutputPath: ep1Low,
		},
	)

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

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 2 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=2", pollRes)
	}

	// E01 must retain its committed Bluray-1080p file and NOT be downgraded by item 2.
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "Bluray-1080p") {
		t.Fatalf("expected committed Bluray-1080p preserved, got %+v", efRows)
	}
	foundNotUpgrade := false
	for _, q := range svc.ListTVQueue() {
		if q.ID == "TV-LOWER-AFTER-PARTIAL" && len(q.StatusMessages) > 0 && q.StatusMessages[0].Title == "Not an upgrade" {
			foundNotUpgrade = true
		}
	}
	if !foundNotUpgrade {
		t.Fatalf("expected TV-LOWER-AFTER-PARTIAL blocked with 'Not an upgrade', queue=%+v", svc.ListTVQueue())
	}
}

func TestTVSeasonPackAnyModeRejectsDisallowedQualityReplacement(t *testing.T) {
	cases := []struct {
		name         string
		sdtvAllowed  bool
		wantImported int
		wantBlocked  int
	}{
		{
			name:         "disallowed SDTV rejects mixed pack",
			sdtvAllowed:  false,
			wantImported: 0,
			wantBlocked:  1,
		},
		{
			name:         "allowed SDTV control imports mixed pack under any mode",
			sdtvAllowed:  true,
			wantImported: 1,
			wantBlocked:  0,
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
			qpRow, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
			dlRow := seedMockDownloadClientRow(t, st, "qbit")

			// Preserve quality order (SDTV < WEBDL-720p < WEBDL-1080p) and vary only SDTV Allowed.
			itemsJSON, err := json.Marshal([]domain.QualityProfileItem{
				{Quality: &domain.QualitySDTV, Allowed: tc.sdtvAllowed},
				{Quality: &domain.QualityWEBDL720p, Allowed: true},
				{Quality: &domain.QualityWEBDL1080p, Allowed: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.WriteQueries().UpdateQualityProfile(ctx, sqlc.UpdateQualityProfileParams{
				ID:                    qpRow.ID,
				Name:                  qpRow.Name,
				UpgradeAllowed:        1,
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

			now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
			nowStr := now.Format(time.RFC3339)
			tvMM, _ := json.Marshal(map[string]any{"seasonPackUpgrade": "any"})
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

			// Seed E01 with allowed 720p WEB-DL; E02 remains missing.
			ep1Orig := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-ORIG.mkv")
			seedFakeVideoFile(t, ep1Orig, "ep1-720p-orig", now.Add(-2*time.Minute))
			if _, err := svc.DownloadedEpisodesScan(ctx, ep1Orig, 0); err != nil {
				t.Fatalf("seed ep1Orig: %v", err)
			}

			// External season pack: E01 is SDTV (below WEBDL-720p), E02 fills the missing episode in 1080p WEB-DL.
			packDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL.x264-MIXED")
			seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E01.SDTV.x264-BAD.mkv"), "ep1-sdtv-bad", now.Add(-2*time.Minute))
			seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-GOOD.mkv"), "ep2-1080p-good", now.Add(-2*time.Minute))

			dlClient.setItems(download.DownloadItem{
				DownloadID: "TV-MIXED-PACK-1",
				Title:      "Severance.S01.1080p.WEB-DL.x264-MIXED",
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
			if pollRes.Imported != tc.wantImported || pollRes.Blocked != tc.wantBlocked {
				t.Fatalf("pollRes = %+v, want Imported=%d Blocked=%d (queue=%+v)", pollRes, tc.wantImported, tc.wantBlocked, svc.ListTVQueue())
			}

			efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
			if err != nil {
				t.Fatal(err)
			}
			ep2, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
			if err != nil {
				t.Fatal(err)
			}

			if !tc.sdtvAllowed {
				if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "WEBDL-720p") {
					t.Fatalf("expected only original WEBDL-720p intact, got %+v", efRows)
				}
				if ep2.EpisodeFileID.Valid {
					t.Fatalf("expected E02 not imported when pack rejected for disallowed E01 replacement")
				}
			} else {
				if len(efRows) != 2 {
					t.Fatalf("expected both E01 and E02 imported in allowed SDTV control, got %d files (%+v)", len(efRows), efRows)
				}
				if !ep2.EpisodeFileID.Valid {
					t.Fatalf("expected E02 linked after allowed mixed-pack import")
				}
				ep1, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
				if err != nil {
					t.Fatalf("GetEpisode E01: %v", err)
				}
				if !ep1.EpisodeFileID.Valid {
					t.Fatalf("expected E01 linked to an episode file after allowed mixed-pack import")
				}
				ep1File, err := st.ReadQueries().GetEpisodeFile(ctx, ep1.EpisodeFileID.Int64)
				if err != nil {
					t.Fatalf("GetEpisodeFile E01: %v", err)
				}
				if !strings.Contains(ep1File.QualityJson, "SDTV") {
					t.Fatalf("expected E01 replaced with SDTV quality, got %s", ep1File.QualityJson)
				}
			}
		})
	}
}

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

// An external completed TV download whose source file is hard-linked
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
