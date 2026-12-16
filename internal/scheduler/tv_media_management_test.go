package scheduler_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Persisted "tv_mediamanagement" overrides "mediamanagement" for TV imports and decisions.
func TestTVMediaManagementSettingOverridesGlobalForTVImportsAndDecisions(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	movieRecycle := filepath.Join(tmp, "movie-recycle")
	tvRecycle := filepath.Join(tmp, "tv-recycle")
	for _, d := range []string{tvRoot, dlDir, movieRecycle, tvRecycle} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Global mediamanagement enables hardlinks, movieRecycle, and preferAndUpgrade for propers.
	globalMM, _ := json.Marshal(map[string]any{
		"copyUsingHardlinks":              true,
		"recycleBin":                      movieRecycle,
		"downloadPropersAndRepacks":       "preferAndUpgrade",
		"enableCompletedDownloadHandling": true,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "mediamanagement",
		ValueJson: string(globalMM),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting mediamanagement: %v", err)
	}

	// tv_mediamanagement overrides: copy (hardlinks=false), tvRecycle, importExtraFiles(.nfo), doNotPrefer propers.
	tvMM, _ := json.Marshal(map[string]any{
		"copyUsingHardlinks":        false,
		"recycleBin":                tvRecycle,
		"importExtraFiles":          true,
		"extraFileExtensions":       "nfo",
		"downloadPropersAndRepacks": "doNotPrefer",
		"seasonPackUpgrade":         "any",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvMM),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting tv_mediamanagement: %v", err)
	}

	pack1 := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-OLD")
	ep1V1 := filepath.Join(pack1, "Severance.S01E01.720p.WEB-DL.x264-OLD.mkv")
	ep1NFO := filepath.Join(pack1, "Severance.S01E01.720p.WEB-DL.x264-OLD.nfo")
	seedFakeVideoFile(t, ep1V1, "ep1-720p-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep1NFO, "<episodedetails/>", now.Add(-2*time.Minute))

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
		t.Fatalf("NewService: %v", err)
	}

	// Import v1 via DownloadedEpisodesScan: must copy (not hardlink!) and import .nfo sidecar.
	if _, err := svc.DownloadedEpisodesScan(ctx, pack1, 0); err != nil {
		t.Fatalf("DownloadedEpisodesScan v1: %v", err)
	}
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efRows) != 1 {
		t.Fatalf("expected 1 episode file, got %d (err=%v)", len(efRows), err)
	}
	srcStat, err := os.Stat(ep1V1)
	if err != nil {
		t.Fatalf("stat src %q: %v", ep1V1, err)
	}
	dstStat, err := os.Stat(efRows[0].Path)
	if err != nil {
		t.Fatalf("stat dst %q: %v", efRows[0].Path, err)
	}
	if os.SameFile(srcStat, dstStat) {
		t.Fatalf("expected copy (distinct files) because tv_mediamanagement copyUsingHardlinks=false")
	}
	expectedNFO := strings.TrimSuffix(efRows[0].Path, filepath.Ext(efRows[0].Path)) + ".nfo"
	if _, err := os.Stat(expectedNFO); err != nil {
		t.Fatalf("expected .nfo sidecar imported via tv_mediamanagement extraFileExtensions: %v", err)
	}

	// Untracked PROPER of same 720p quality must be BLOCKED because tv_mediamanagement sets doNotPrefer
	// (even though global mediamanagement has preferAndUpgrade).
	properSrc := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.PROPER.x264-GRP.mkv")
	seedFakeVideoFile(t, properSrc, "ep1-720p-proper", now.Add(-2*time.Minute))
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-PROPER-BLOCKED",
		Title:      "Severance.S01E01.720p.WEB-DL.PROPER.x264-GRP",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  1200,
		OutputPath: properSrc,
	})
	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads proper: %v", err)
	}
	if pollRes.Blocked != 1 || pollRes.Imported != 0 {
		t.Fatalf("expected PROPER blocked by tv_mediamanagement doNotPrefer, got %+v", pollRes)
	}

	// Upgrade to 1080p BluRay must recycle old 720p file into tvRecycle (NOT movieRecycle).
	upgradeSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-UPG.mkv")
	seedFakeVideoFile(t, upgradeSrc, "ep1-1080p-bluray", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, upgradeSrc, 0); err != nil {
		t.Fatalf("DownloadedEpisodesScan upgrade: %v", err)
	}
	tvRecycleCount := countFilesRecursive(t, tvRecycle)
	movieRecycleCount := countFilesRecursive(t, movieRecycle)
	if tvRecycleCount != 1 || movieRecycleCount != 0 {
		t.Fatalf("recycle counts: tvRecycle=%d movieRecycle=%d, want 1 and 0", tvRecycleCount, movieRecycleCount)
	}
}

func countFilesRecursive(t *testing.T, dir string) int {
	t.Helper()
	count := 0
	if err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			count++
		}
		return nil
	}); err != nil {
		t.Fatalf("countFilesRecursive(%q): %v", dir, err)
	}
	return count
}

// The Sonarr recycle-bin default is empty, independent of the Radarr configuration.
// Before TV had its own recycle bin setting, TV imports used the shared one.
// An install that never saved the TV setting keeps recycling there after the
// upgrade; an explicitly saved empty TV setting disables recycling.
func TestTVRecycleBinInheritsSharedUntilExplicitlyCleared(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	globalRecycle := filepath.Join(tmp, "global-recycle")
	for _, d := range []string{tvRoot, dlDir, globalRecycle} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, _, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	globalMM, _ := json.Marshal(map[string]any{"recycleBin": globalRecycle})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "mediamanagement",
		ValueJson: string(globalMM),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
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

	// 1. Absent recycleBin in tv_mediamanagement uses the Sonarr default.
	tvAbsent, _ := json.Marshal(map[string]any{"copyUsingHardlinks": false})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvAbsent),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	ep1V1 := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-V1.mkv")
	ep1V2 := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-V2.mkv")
	seedFakeVideoFile(t, ep1V1, "v1", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep1V2, "v2", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, ep1V1, 0); err != nil {
		t.Fatalf("import ep1V1: %v", err)
	}
	ep1Before, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil || !ep1Before.EpisodeFileID.Valid {
		t.Fatalf("expected E01 imported before upgrade: row=%+v err=%v", ep1Before, err)
	}
	if _, err := svc.DownloadedEpisodesScan(ctx, ep1V2, 0); err != nil {
		t.Fatalf("upgrade ep1V2: %v", err)
	}
	ep1After, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil || !ep1After.EpisodeFileID.Valid || ep1After.EpisodeFileID == ep1Before.EpisodeFileID {
		t.Fatalf("expected E01 linked to a new file: before=%+v after=%+v err=%v", ep1Before.EpisodeFileID, ep1After.EpisodeFileID, err)
	}
	if got := countFilesRecursive(t, globalRecycle); got != 1 {
		t.Fatalf("absent tv recycleBin should keep the shared recycle bin: got %d recycled files, want 1", got)
	}

	// 2. Explicit empty recycleBin "" in tv_mediamanagement disables recycling.
	tvEmpty, _ := json.Marshal(map[string]any{"recycleBin": ""})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvEmpty),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	ep2V1 := filepath.Join(dlDir, "Severance.S01E02.720p.WEB-DL.x264-V1.mkv")
	ep2V2 := filepath.Join(dlDir, "Severance.S01E02.1080p.BluRay.x264-V2.mkv")
	seedFakeVideoFile(t, ep2V1, "e2v1", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep2V2, "e2v2", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, ep2V1, 0); err != nil {
		t.Fatalf("import ep2V1: %v", err)
	}
	ep2Before, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
	if err != nil || !ep2Before.EpisodeFileID.Valid {
		t.Fatalf("expected E02 imported before upgrade: row=%+v err=%v", ep2Before, err)
	}
	ef2Before, err := st.ReadQueries().GetEpisodeFile(ctx, ep2Before.EpisodeFileID.Int64)
	if err != nil {
		t.Fatalf("GetEpisodeFile E02 before: %v", err)
	}
	if !strings.Contains(ef2Before.QualityJson, "WEBDL-720p") {
		t.Fatalf("expected E02 initial quality WEBDL-720p, got %s", ef2Before.QualityJson)
	}
	if _, err := svc.DownloadedEpisodesScan(ctx, ep2V2, 0); err != nil {
		t.Fatalf("upgrade ep2V2: %v", err)
	}
	ep2After, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
	if err != nil || !ep2After.EpisodeFileID.Valid {
		t.Fatalf("expected E02 linked after upgrade: row=%+v err=%v", ep2After, err)
	}
	if ep2After.EpisodeFileID.Int64 == ep2Before.EpisodeFileID.Int64 {
		t.Fatalf("expected E02 episode file ID to change after upgrade (stayed %d)", ep2After.EpisodeFileID.Int64)
	}
	ef2After, err := st.ReadQueries().GetEpisodeFile(ctx, ep2After.EpisodeFileID.Int64)
	if err != nil {
		t.Fatalf("GetEpisodeFile E02 after: %v", err)
	}
	if !strings.Contains(ef2After.QualityJson, "Bluray-1080p") {
		t.Fatalf("expected E02 upgraded quality Bluray-1080p, got %s", ef2After.QualityJson)
	}
	if _, statErr := os.Stat(ef2Before.Path); !os.IsNotExist(statErr) {
		t.Fatalf("expected replaced E02 file %q deleted from disk, stat err=%v", ef2Before.Path, statErr)
	}
	if _, statErr := os.Stat(ef2After.Path); statErr != nil {
		t.Fatalf("expected upgraded E02 file %q present on disk: %v", ef2After.Path, statErr)
	}
	if got := countFilesRecursive(t, globalRecycle); got != 1 {
		t.Fatalf("explicit empty tv recycleBin should disable recycling: globalRecycle count = %d, want only the earlier 1", got)
	}
}
