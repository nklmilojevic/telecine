package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestTVDownloadBlocksOverlappingCandidatesInSameDirectory(t *testing.T) {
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
	overlapDir := filepath.Join(dlDir, "Severance.S01E01.DualQuality")
	hiFile := filepath.Join(overlapDir, "A-Severance.S01E01.1080p.WEB-DL.x264-HI.mkv")
	loFile := filepath.Join(overlapDir, "Z-Severance.S01E01.720p.HDTV.x264-LO.mkv")
	seedFakeVideoFile(t, hiFile, "ep1-1080p-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, loFile, "ep1-720p-bytes", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-OVERLAP-1",
		Title:      "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  2000,
		OutputPath: overlapDir,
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
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1", pollRes)
	}

	tvQueue := svc.ListTVQueue()
	foundOverlapMsg := false
	for _, q := range tvQueue {
		if q.ID != "TV-OVERLAP-1" {
			continue
		}
		if q.State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("TV-OVERLAP-1 state = %q, want import_blocked", q.State)
		}
		for _, sm := range q.StatusMessages {
			if sm.Title == "Import blocked" {
				for _, m := range sm.Messages {
					if strings.Contains(m, importer.ErrAmbiguousEpisodeCandidates.Error()) {
						foundOverlapMsg = true
					}
				}
			}
		}
	}
	if !foundOverlapMsg {
		t.Fatalf("expected TV-OVERLAP-1 Import blocked message containing %q, got queue=%+v", importer.ErrAmbiguousEpisodeCandidates.Error(), tvQueue)
	}

	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 0 {
		t.Fatalf("expected 0 episode_files imported for overlapping download, got %d", len(efRows))
	}
	ep1, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ep1.EpisodeFileID.Valid {
		t.Fatalf("expected episode 1 unlinked after blocked overlapping download, got %+v", ep1.EpisodeFileID)
	}
}

func TestSceneNumberCollisionGrabAndImportOnlyApprovedEpisode(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	tvRoot := filepath.Join(base, "tv")
	dlDir := filepath.Join(base, "downloads")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, base)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)

	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       tvRoot,
		Accessible: 1,
		FreeSpace:  sql.NullInt64{Int64: 100 << 30, Valid: true},
		CreatedAt:  nowStr,
		MediaType:  string(domain.MediaTypeSeries),
	}); err != nil {
		t.Fatalf("CreateRootFolderWithMediaType: %v", err)
	}
	itemsJSON, err := json.Marshal([]domain.QualityProfileItem{
		{Quality: &domain.QualityWEBDL1080p, Allowed: true},
		{Quality: &domain.QualityBluray1080p, Allowed: true},
	})
	if err != nil {
		t.Fatalf("marshal profile items: %v", err)
	}
	qpRow, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV-1080p",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             string(itemsJSON),
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType: %v", err)
	}

	seriesDir := filepath.Join(tvRoot, "Scene Show")
	if err := os.MkdirAll(filepath.Join(seriesDir, "Season 01"), 0o755); err != nil {
		t.Fatal(err)
	}
	seriesRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             987654,
		Title:              "Scene Show",
		OriginalTitle:      "Scene Show",
		SortTitle:          "scene show",
		CleanTitle:         "sceneshow",
		TitleSlug:          "scene-show",
		Year:               2025,
		Runtime:            45,
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		UseSceneNumbering:  1,
		Path:               seriesDir,
		RootFolderPath:     tvRoot,
		QualityProfileID:   qpRow.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}
	for _, sNum := range []int64{1, 2} {
		if _, err := st.WriteQueries().UpsertSeason(ctx, sqlc.UpsertSeasonParams{
			SeriesID:     seriesRow.ID,
			SeasonNumber: sNum,
			Monitored:    1,
		}); err != nil {
			t.Fatalf("UpsertSeason %d: %v", sNum, err)
		}
	}

	// Episode A: canonical S01E05 already has a Bluray-1080p file at cutoff (must NOT be replaced).
	existingCanonicalPath := filepath.Join(seriesDir, "Season 01", "Scene Show - S01E05 - Canonical.mkv")
	seedFakeVideoFile(t, existingCanonicalPath, "existing-bluray-bytes", now.Add(-24*time.Hour))
	blurayJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	existingEF, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      seriesRow.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/Scene Show - S01E05 - Canonical.mkv",
		Path:          existingCanonicalPath,
		Size:          int64(len("existing-bluray-bytes")),
		DateAdded:     nowStr,
		QualityJson:   string(blurayJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}
	epCanonical, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      seriesRow.ID,
		TvdbID:        98765401,
		SeasonNumber:  1,
		EpisodeNumber: 5,
		Title:         "Canonical E05",
		Monitored:     1,
		AirDate:       "2025-01-05",
		AirDateUtc:    sql.NullString{String: "2025-01-05T00:00:00Z", Valid: true},
		EpisodeFileID: sql.NullInt64{Int64: existingEF.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode canonical: %v", err)
	}

	// Episode B: canonical S02E01, scene-mapped to S01E05 (missing file; approved by scheduler).
	epScene, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:           seriesRow.ID,
		TvdbID:             98765402,
		SeasonNumber:       2,
		EpisodeNumber:      1,
		SceneSeasonNumber:  sql.NullInt64{Int64: 1, Valid: true},
		SceneEpisodeNumber: sql.NullInt64{Int64: 5, Valid: true},
		Title:              "Scene Mapped E05",
		Monitored:          1,
		AirDate:            "2025-02-01",
		AirDateUtc:         sql.NullString{String: "2025-02-01T00:00:00Z", Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode scene: %v", err)
	}

	releaseTitle := "Scene.Show.S01E05.1080p.WEB-DL.x264-GRP"
	torrentBytes, err := indexer.BuildTorrent(releaseTitle+".mkv", []byte("scene-webdl-torrent"), "http://127.0.0.1:9999/announce")
	if err != nil {
		t.Fatalf("BuildTorrent: %v", err)
	}
	torrentMeta, err := indexer.ParseTorrent(torrentBytes)
	if err != nil {
		t.Fatalf("ParseTorrent: %v", err)
	}

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			item := tvTorznabItemXML(releaseTitle, "guid-scene-s01e05", torznabSrv.URL+"/dl/s01e05.torrent", 600*1024*1024, torrentMeta.InfoHash, 987654, 1, 5, 10)
			_, _ = io.WriteString(w, buildTorznabFeedXML(item))
		case "/dl/s01e05.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(torrentBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	seedTorznabIndexer(t, st, "SceneIdx", torznabSrv.URL, 10)
	dlRow := seedMockDownloadClientRow(t, st, "SceneQBit")
	dlClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     dlRow.Name,
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "movies"},
		},
		movieCategory: "movies",
		tvCategory:    "tv",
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

	// 1. Grab via scheduler (approves ONLY epScene via scene-first S01E05 matching).
	grabbed, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil || grabbed != 1 {
		t.Fatalf("SearchSeries grabbed=%d err=%v, want 1", grabbed, err)
	}

	// 2. Complete download with a file named S01E05 and poll to import.
	completedFile := filepath.Join(dlDir, releaseTitle+".mkv")
	seedFakeVideoFile(t, completedFile, "downloaded-scene-s01e05-bytes", now.Add(-2*time.Minute))
	dlClient.setItems(download.DownloadItem{
		DownloadID:   strings.ToUpper(torrentMeta.InfoHash),
		Title:        releaseTitle,
		Category:     "tv",
		Protocol:     domain.ProtocolTorrent,
		Status:       download.ItemStatusCompleted,
		TotalSize:    int64(len("downloaded-scene-s01e05-bytes")),
		OutputPath:   completedFile,
		CanMoveFiles: true,
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 1 {
		t.Fatalf("expected Imported=1, got %+v", pollRes)
	}

	// 3. Verify ONLY epScene was linked to the imported file and epCanonical kept its original Bluray file.
	gotScene, err := st.ReadQueries().GetEpisode(ctx, epScene.ID)
	if err != nil {
		t.Fatalf("GetEpisode scene: %v", err)
	}
	if !gotScene.EpisodeFileID.Valid || gotScene.EpisodeFileID.Int64 == existingEF.ID {
		t.Fatalf("expected scene episode %d linked to newly imported file, got %+v", epScene.ID, gotScene.EpisodeFileID)
	}
	gotCanonical, err := st.ReadQueries().GetEpisode(ctx, epCanonical.ID)
	if err != nil {
		t.Fatalf("GetEpisode canonical: %v", err)
	}
	if !gotCanonical.EpisodeFileID.Valid || gotCanonical.EpisodeFileID.Int64 != existingEF.ID {
		t.Fatalf("canonical episode %d file was clobbered: got %+v, want %d", epCanonical.ID, gotCanonical.EpisodeFileID, existingEF.ID)
	}
	gotDiskBytes, err := os.ReadFile(existingCanonicalPath)
	if err != nil || string(gotDiskBytes) != "existing-bluray-bytes" {
		t.Fatalf("canonical episode file on disk was modified/removed: bytes=%q err=%v", string(gotDiskBytes), err)
	}
}

func TestAmbiguousTVDownloadStaysInTVQueue(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	tvRoot := filepath.Join(base, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, base)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)

	qpRow, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV-Shared",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":3,"name":"WEBDL-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType: %v", err)
	}

	for i, name := range []string{"Beta Show", "Gamma Show"} {
		serRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
			TvdbID:           int64(80100 + i),
			Title:            name,
			SortTitle:        strings.ToLower(name),
			CleanTitle:       strings.ReplaceAll(strings.ToLower(name), " ", ""),
			TitleSlug:        strings.ReplaceAll(strings.ToLower(name), " ", "-"),
			Year:             2024,
			Status:           string(domain.SeriesStatusContinuing),
			SeriesType:       string(domain.SeriesTypeStandard),
			Monitored:        1,
			SeasonFolder:     1,
			Path:             filepath.Join(tvRoot, name),
			RootFolderPath:   tvRoot,
			QualityProfileID: qpRow.ID,
			AddedAt:          nowStr,
		})
		if err != nil {
			t.Fatalf("CreateSeries %s: %v", name, err)
		}
		if _, err := st.WriteQueries().AddSeriesAltTitle(ctx, sqlc.AddSeriesAltTitleParams{
			SeriesID:   serRow.ID,
			Title:      "Shared Alias",
			CleanTitle: "sharedalias",
		}); err != nil {
			t.Fatalf("AddSeriesAltTitle %s: %v", name, err)
		}
	}

	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "SharedCatQBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"localhost","port":8080,"category":"shared","tvCategory":"shared"}`,
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	dlClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     dlRow.Name,
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "shared"},
		},
		movieCategory: "shared",
		tvCategory:    "shared",
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "DL-AMBIG-TV-1",
		Title:         "Shared.Alias.S01E01.1080p.WEB-DL.x264-GRP",
		Category:      "shared",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		ClientStatus:  "downloading",
		TotalSize:     1000,
		RemainingSize: 500,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}

	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 || tvQueue[0].ID != "DL-AMBIG-TV-1" {
		t.Fatalf("expected ambiguous untracked TV download in TV queue, got %+v", tvQueue)
	}
	if tvQueue[0].SeriesID != 0 {
		t.Fatalf("expected ambiguous TV download to have unassigned SeriesID=0, got %d", tvQueue[0].SeriesID)
	}
	if movieQueue := svc.TrackedDownloads(); len(movieQueue) != 0 {
		t.Fatalf("expected ambiguous TV download NOT in movie queue, got %+v", movieQueue)
	}
}
