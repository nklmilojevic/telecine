package importer_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type tvTestEnv struct {
	store       *store.Store
	tvRoot      string
	downloadDir string
	recycleDir  string
	qualityProf sqlc.QualityProfile
	series      domain.Series
	episodes    []domain.Episode
	now         time.Time
}

func setupTVTestEnv(t *testing.T) *tvTestEnv {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	dbPath := filepath.Join(base, "telecine.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	tvRoot := filepath.Join(base, "tv")
	downloadDir := filepath.Join(base, "downloads")
	recycleDir := filepath.Join(base, "recycle")
	for _, d := range []string{tvRoot, downloadDir, recycleDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)

	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       tvRoot,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeSeries),
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolderWithMediaType: %v", err)
	}

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "WEB-1080p",
		UpgradeAllowed: 1,
		Cutoff:         int64(domain.QualityBluray1080p.ID),
		ItemsJson:      "[]",
		LanguageID:     int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	seriesDir := filepath.Join(tvRoot, "Severance")
	if err := os.MkdirAll(seriesDir, 0o750); err != nil {
		t.Fatalf("mkdir seriesDir: %v", err)
	}

	serRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             371980,
		TmdbID:             95396,
		ImdbID:             "tt11280740",
		Title:              "Severance",
		OriginalTitle:      "Severance",
		SortTitle:          "severance",
		CleanTitle:         "severance",
		TitleSlug:          "severance",
		Year:               2022,
		Runtime:            50,
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		Path:               seriesDir,
		RootFolderPath:     tvRoot,
		QualityProfileID:   qp.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}

	epSpecs := []struct {
		num   int
		tvdb  int64
		title string
		date  string
	}{
		{1, 8001, "Good News About Hell", "2022-02-18"},
		{2, 8002, "Half Loop", "2022-02-18"},
		{3, 8003, "In Perpetuity", "2022-02-25"},
	}

	episodes := make([]domain.Episode, 0, len(epSpecs))
	for _, spec := range epSpecs {
		epRow, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      serRow.ID,
			TvdbID:        spec.tvdb,
			SeasonNumber:  1,
			EpisodeNumber: int64(spec.num),
			Title:         spec.title,
			AirDate:       spec.date,
			Runtime:       50,
			Monitored:     1,
		})
		if err != nil {
			t.Fatalf("CreateEpisode S01E%02d: %v", spec.num, err)
		}
		episodes = append(episodes, domain.Episode{
			ID:            epRow.ID,
			SeriesID:      serRow.ID,
			TVDBID:        int(spec.tvdb),
			SeasonNumber:  1,
			EpisodeNumber: spec.num,
			Title:         spec.title,
			AirDate:       spec.date,
			Runtime:       50,
			Monitored:     true,
		})
	}

	return &tvTestEnv{
		store:       st,
		tvRoot:      tvRoot,
		downloadDir: downloadDir,
		recycleDir:  recycleDir,
		qualityProf: qp,
		series: domain.Series{
			ID:               serRow.ID,
			TVDBID:           371980,
			TMDBID:           95396,
			IMDbID:           "tt11280740",
			Title:            "Severance",
			OriginalTitle:    "Severance",
			Year:             2022,
			Runtime:          50,
			Status:           domain.SeriesStatusContinuing,
			SeriesType:       domain.SeriesTypeStandard,
			Monitored:        true,
			SeasonFolder:     true,
			Path:             seriesDir,
			RootFolderPath:   tvRoot,
			QualityProfileID: qp.ID,
		},
		episodes: episodes,
		now:      now,
	}
}

func newTVTestImporter(env *tvTestEnv, opts ...func(*importer.Config)) *importer.Importer {
	cfg := importer.DefaultConfig()
	cfg.HardlinkEnabled = true
	cfg.RecycleBinPath = env.recycleDir
	cfg.ReadinessAge = 10 * time.Second
	cfg.SampleMinDuration = 2 * time.Second
	cfg.AllowedDownloadDirs = []string{env.downloadDir}
	cfg.Clock = func() time.Time { return env.now }
	for _, fn := range opts {
		fn(&cfg)
	}
	return importer.New(env.store, mediainfo.NewFFProbe(), nil, cfg)
}

func mustEvalPath(t *testing.T, p string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", p, err)
	}
	return filepath.Clean(resolved)
}

func testTVNamingConfig() domain.TVNamingConfig {
	cfg := domain.DefaultTVNamingConfig()
	cfg.RenameEpisodes = true
	cfg.SeasonFolderFormat = "Season {season:00}"
	cfg.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00} - {Episode Title} {Quality Full}"
	return cfg
}

func TestImportSingleEpisodeHardlinkAndHistory(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcFile := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, srcFile, 3, oldTime)

	imp := newTVTestImporter(env)
	res, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcFile,
		DownloadID: "tv-dl-single-1",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("ImportEpisodeDownload failed: %v", err)
	}
	if res.AlreadyImported {
		t.Fatalf("expected AlreadyImported=false on first run")
	}
	if len(res.ImportedFiles) != 1 {
		t.Fatalf("expected 1 imported file, got %d", len(res.ImportedFiles))
	}

	got := res.ImportedFiles[0]
	if got.TransferUsed != importer.TransferModeHardlink {
		t.Fatalf("TransferUsed = %q, want hardlink", got.TransferUsed)
	}
	wantDest := filepath.Join(mustEvalPath(t, env.series.Path), "Season 01", "Severance - S01E01 - Good News About Hell WEBDL-1080p.mkv")
	if got.DestinationPath != wantDest {
		t.Fatalf("DestinationPath = %q, want %q", got.DestinationPath, wantDest)
	}
	if !sameTestFile(t, srcFile, got.DestinationPath) {
		t.Fatalf("expected identical inodes for hardlink")
	}

	// Verify episode_files row + MediaInfo + episodes.episode_file_id linkage.
	efRows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 1 || !efRows[0].MediaInfoJson.Valid {
		t.Fatalf("expected 1 episode_files row with valid media_info_json, got %+v", efRows)
	}
	var mi domain.MediaInfo
	if err := json.Unmarshal([]byte(efRows[0].MediaInfoJson.String), &mi); err != nil {
		t.Fatalf("unmarshal media_info_json: %v", err)
	}
	if mi.VideoFormat != "h264" || mi.Width != 640 || mi.Height != 360 {
		t.Fatalf("unexpected MediaInfo: %+v", mi)
	}

	ep1Row, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[0].ID)
	if err != nil {
		t.Fatalf("GetEpisode ep1: %v", err)
	}
	if !ep1Row.EpisodeFileID.Valid || ep1Row.EpisodeFileID.Int64 != efRows[0].ID {
		t.Fatalf("ep1.EpisodeFileID = %+v, want %d", ep1Row.EpisodeFileID, efRows[0].ID)
	}

	// Verify history row recorded via CreateSeriesHistory.
	histRows, err := env.store.ReadQueries().ListHistoryByEpisode(ctx, sql.NullInt64{Int64: env.episodes[0].ID, Valid: true})
	if err != nil {
		t.Fatalf("ListHistoryByEpisode: %v", err)
	}
	if len(histRows) != 1 || histRows[0].EventType != string(domain.HistoryEventImported) || histRows[0].DownloadID != "tv-dl-single-1" {
		t.Fatalf("unexpected episode history rows: %+v", histRows)
	}

	// Idempotent retry with same DownloadID.
	resRetry, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcFile,
		DownloadID: "tv-dl-single-1",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	if !resRetry.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on DownloadID retry")
	}
}

func TestImportMultiEpisodeLinksBothEpisodesToSingleFile(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcFile := filepath.Join(env.downloadDir, "Severance.S01E01E02.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, srcFile, 3, oldTime)

	imp := newTVTestImporter(env)
	res, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcFile,
		DownloadID: "tv-dl-multi-1",
		SceneName:  "Severance.S01E01E02.1080p.WEB-DL.x264-GRP",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("multi-episode import failed: %v", err)
	}
	if len(res.ImportedFiles) != 1 {
		t.Fatalf("expected 1 imported episode file, got %d", len(res.ImportedFiles))
	}
	if len(res.ImportedFiles[0].Episodes) != 2 {
		t.Fatalf("expected 2 linked episodes, got %d", len(res.ImportedFiles[0].Episodes))
	}

	efRows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 1 {
		t.Fatalf("expected exactly 1 episode_files row for multi-episode file, got %d", len(efRows))
	}
	fileID := efRows[0].ID

	for i := 0; i < 2; i++ {
		epRow, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[i].ID)
		if err != nil {
			t.Fatalf("GetEpisode %d: %v", i+1, err)
		}
		if !epRow.EpisodeFileID.Valid || epRow.EpisodeFileID.Int64 != fileID {
			t.Fatalf("episode %d EpisodeFileID = %+v, want %d", i+1, epRow.EpisodeFileID, fileID)
		}
	}
	ep3Row, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[2].ID)
	if err != nil {
		t.Fatalf("GetEpisode 3: %v", err)
	}
	if ep3Row.EpisodeFileID.Valid {
		t.Fatalf("expected episode 3 EpisodeFileID to remain NULL, got %+v", ep3Row.EpisodeFileID)
	}

	histRows, err := env.store.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: env.series.ID, Valid: true})
	if err != nil {
		t.Fatalf("ListHistoryBySeries: %v", err)
	}
	if len(histRows) != 2 {
		t.Fatalf("expected 2 history rows (one per linked episode), got %d", len(histRows))
	}
}

func TestImportSeasonPackWithSampleAndSidecarSubtitles(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	packDir := filepath.Join(env.downloadDir, "Severance.S01.1080p.WEB-DL.x264-GRP")
	ep1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	ep2Src := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-GRP.mkv")
	ep3Src := filepath.Join(packDir, "Disc1", "Severance.S01E03.1080p.WEB-DL.x264-GRP.mkv")
	sampleSrc := filepath.Join(packDir, "Sample", "sample.mkv")
	sub1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.en.srt")
	sub2Src := filepath.Join(packDir, "Subs", "Severance.S01E02.srt")
	nfo1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.nfo")
	readmeSrc := filepath.Join(packDir, "README.txt")

	generateTestVideo(t, ep1Src, 3, oldTime)
	generateTestVideo(t, ep2Src, 3, oldTime)
	generateTestVideo(t, ep3Src, 3, oldTime)
	generateTestVideo(t, sampleSrc, 1, oldTime)

	for _, f := range []struct {
		path string
		body string
	}{
		{sub1Src, "1\n00:00:00,000 --> 00:00:01,000\nHello\n"},
		{sub2Src, "1\n00:00:00,000 --> 00:00:01,000\nWorld\n"},
		{nfo1Src, "<episodedetails/>"},
		{readmeSrc, "season pack info"},
	} {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", filepath.Dir(f.path), err)
		}
		if err := os.WriteFile(f.path, []byte(f.body), 0o644); err != nil {
			t.Fatalf("write %q: %v", f.path, err)
		}
	}

	imp := newTVTestImporter(env)
	var preflight importer.EpisodeSidecarCandidates
	res, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:              env.series,
		Episodes:            env.episodes,
		SourcePath:          packDir,
		DownloadID:          "tv-dl-pack-1",
		SceneName:           "Severance.S01.1080p.WEB-DL.x264-GRP",
		Naming:              testTVNamingConfig(),
		ExtraFileExtensions: []string{".nfo"},
		ValidateCandidates: func(_ []importer.EpisodeCandidateAssessment, sidecars importer.EpisodeSidecarCandidates) error {
			preflight = sidecars
			return nil
		},
	})
	if err != nil {
		t.Fatalf("season pack import failed: %v", err)
	}
	wantSidecars := []string{mustEvalPath(t, sub1Src), mustEvalPath(t, sub2Src), mustEvalPath(t, nfo1Src)}
	slices.Sort(wantSidecars)
	if !slices.Equal(preflight.Paths, wantSidecars) || preflight.DownloadDir != mustEvalPath(t, env.downloadDir) {
		t.Fatalf("preflight sidecar pool: %+v, want paths %v", preflight, wantSidecars)
	}
	if len(res.ImportedFiles) != 3 {
		t.Fatalf("expected 3 imported episodes, got %d (skipped=%+v)", len(res.ImportedFiles), res.SkippedFiles)
	}

	// Verify sample.mkv and README.txt were recorded in SkippedFiles.
	wantSample := mustEvalPath(t, sampleSrc)
	wantReadme := mustEvalPath(t, readmeSrc)
	var sawSample, sawReadme bool
	for _, sk := range res.SkippedFiles {
		if filepath.Clean(sk.Path) == wantSample && sk.Reason == "sample file" {
			sawSample = true
		}
		if filepath.Clean(sk.Path) == wantReadme && sk.Reason == "non-video" {
			sawReadme = true
		}
	}
	if !sawSample {
		t.Fatalf("expected sample.mkv in SkippedFiles, got %+v", res.SkippedFiles)
	}
	if !sawReadme {
		t.Fatalf("expected README.txt in SkippedFiles, got %+v", res.SkippedFiles)
	}

	// Verify sidecars arrived alongside E01 (.en.srt + .nfo) and E02 (.srt).
	wantSub1 := filepath.Join(env.series.Path, "Season 01", "Severance - S01E01 - Good News About Hell WEBDL-1080p.en.srt")
	wantNfo1 := filepath.Join(env.series.Path, "Season 01", "Severance - S01E01 - Good News About Hell WEBDL-1080p.nfo")
	wantSub2 := filepath.Join(env.series.Path, "Season 01", "Severance - S01E02 - Half Loop WEBDL-1080p.srt")
	for _, p := range []string{wantSub1, wantNfo1, wantSub2} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected transferred sidecar at %q: %v", p, err)
		}
	}

	// Verify all 3 episodes are linked in DB with MediaInfo populated.
	efRows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 3 {
		t.Fatalf("expected 3 episode_files rows, got %d", len(efRows))
	}
	for _, r := range efRows {
		if !r.MediaInfoJson.Valid || r.MediaInfoJson.String == "" {
			t.Fatalf("expected valid MediaInfoJson on episode_file %d", r.ID)
		}
	}
	for i := 0; i < 3; i++ {
		epRow, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[i].ID)
		if err != nil {
			t.Fatalf("GetEpisode %d: %v", i+1, err)
		}
		if !epRow.EpisodeFileID.Valid {
			t.Fatalf("expected episode %d to have episode_file_id linked", i+1)
		}
	}
}

func TestEpisodeUpgradeRecycleBinAndTxRollback(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTVTestImporter(env)

	// Step 1: Import initial 720p WEB-DL episode.
	src720 := filepath.Join(env.downloadDir, "Severance.S01E01.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, src720, 3, oldTime)

	res720, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: src720,
		DownloadID: "tv-upgrade-720p",
		SceneName:  "Severance.S01E01.720p.WEB-DL.x264-OLD",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial 720p episode import failed: %v", err)
	}
	oldDest := res720.ImportedFiles[0].DestinationPath
	oldFileID := res720.ImportedFiles[0].EpisodeFile.ID

	// Refresh in-memory episode linkage.
	env.episodes[0].EpisodeFileID = &oldFileID

	// Step 2: Simulate SQLite transaction failure during 1080p Bluray upgrade.
	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_tv_history_insert BEFORE INSERT ON history
		BEGIN
			SELECT RAISE(ABORT, 'simulated tv db tx failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	src1080 := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.Bluray.x264-NEW.mkv")
	generateTestVideo(t, src1080, 3, oldTime)

	_, err = imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: src1080,
		DownloadID: "tv-upgrade-1080p-fail",
		SceneName:  "Severance.S01E01.1080p.Bluray.x264-NEW",
		Naming:     testTVNamingConfig(),
		IsUpgrade:  true,
	})
	if err == nil {
		t.Fatalf("expected DB failure during upgrade, got nil")
	}

	// Old 720p file and DB row MUST remain intact; new 1080p file MUST be rolled back from disk.
	if _, err := os.Stat(oldDest); err != nil {
		t.Fatalf("expected old 720p file intact at %q: %v", oldDest, err)
	}
	expected1080Dest := filepath.Join(mustEvalPath(t, env.series.Path), "Season 01", "Severance - S01E01 - Good News About Hell Bluray-1080p.mkv")
	if _, err := os.Stat(expected1080Dest); !os.IsNotExist(err) {
		t.Fatalf("expected rolled-back 1080p file %q not to remain on disk", expected1080Dest)
	}
	efAfterFail, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efAfterFail) != 1 || efAfterFail[0].ID != oldFileID {
		t.Fatalf("expected original episode_file preserved after rollback, got %+v", efAfterFail)
	}
	ep1AfterFail, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[0].ID)
	if err != nil {
		t.Fatalf("GetEpisode: %v", err)
	}
	if !ep1AfterFail.EpisodeFileID.Valid || ep1AfterFail.EpisodeFileID.Int64 != oldFileID {
		t.Fatalf("expected episode 1 still linked to %d after rollback, got %+v", oldFileID, ep1AfterFail.EpisodeFileID)
	}

	// Step 3: Drop trigger and retry upgrade -> succeeds, deletes old DB row, moves old file to Recycle Bin.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_tv_history_insert;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	res1080, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: src1080,
		DownloadID: "tv-upgrade-1080p-ok",
		SceneName:  "Severance.S01E01.1080p.Bluray.x264-NEW",
		Naming:     testTVNamingConfig(),
		IsUpgrade:  true,
	})
	if err != nil {
		t.Fatalf("upgrade 1080p import failed: %v", err)
	}
	if len(res1080.ImportedFiles) != 1 {
		t.Fatalf("expected 1 imported file, got %d", len(res1080.ImportedFiles))
	}
	impFile := res1080.ImportedFiles[0]
	if impFile.DestinationPath != expected1080Dest {
		t.Fatalf("DestinationPath = %q, want %q", impFile.DestinationPath, expected1080Dest)
	}
	if _, err := os.Stat(expected1080Dest); err != nil {
		t.Fatalf("expected new 1080p file on disk: %v", err)
	}
	if _, err := os.Stat(oldDest); !os.IsNotExist(err) {
		t.Fatalf("expected old 720p file removed from series folder, stat err=%v", err)
	}
	if len(impFile.ReplacedFiles) != 1 || impFile.ReplacedFiles[0].ID != oldFileID {
		t.Fatalf("expected ReplacedFiles=[%d], got %+v", oldFileID, impFile.ReplacedFiles)
	}
	if len(impFile.RecycledFiles) != 1 {
		t.Fatalf("expected 1 recycled file, got %v", impFile.RecycledFiles)
	}
	if _, err := os.Stat(impFile.RecycledFiles[0]); err != nil {
		t.Fatalf("expected recycled old file at %q: %v", impFile.RecycledFiles[0], err)
	}

	efAfterUpgrade, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efAfterUpgrade) != 1 || efAfterUpgrade[0].ID != impFile.EpisodeFile.ID {
		t.Fatalf("expected only new episode_file row in DB, got %+v", efAfterUpgrade)
	}
	ep1AfterUpgrade, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[0].ID)
	if err != nil {
		t.Fatalf("GetEpisode: %v", err)
	}
	if !ep1AfterUpgrade.EpisodeFileID.Valid || ep1AfterUpgrade.EpisodeFileID.Int64 != impFile.EpisodeFile.ID {
		t.Fatalf("expected episode 1 linked to new file %d, got %+v", impFile.EpisodeFile.ID, ep1AfterUpgrade.EpisodeFileID)
	}
}

func TestEpisodeTraversalAndSymlinkEscapesRejected(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTVTestImporter(env)

	outsideDir := t.TempDir()
	outsideVideo := filepath.Join(outsideDir, "secret.mkv")
	generateTestVideo(t, outsideVideo, 3, oldTime)

	t.Run("source_symlink_escaping_download_dir_rejected", func(t *testing.T) {
		dlDir := filepath.Join(env.downloadDir, "evil_tv_pack")
		if err := os.MkdirAll(dlDir, 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		evilLink := filepath.Join(dlDir, "Severance.S01E01.1080p.mkv")
		if err := os.Symlink(outsideVideo, evilLink); err != nil {
			t.Fatalf("symlink outsideVideo: %v", err)
		}

		_, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: dlDir,
			DownloadID: "tv-evil-src-symlink",
			Naming:     testTVNamingConfig(),
		})
		if !errors.Is(err, importer.ErrPathOutsideAllowedRoot) && !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected containment rejection for source symlink, got %v", err)
		}
	})

	t.Run("source_dotdot_traversal_rejected", func(t *testing.T) {
		_, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: env.downloadDir + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside.mkv",
			DownloadID: "tv-evil-dotdot",
			Naming:     testTVNamingConfig(),
		})
		if !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for .. in SourcePath, got %v", err)
		}
	})

	t.Run("destination_symlinked_season_folder_escaping_series_rejected", func(t *testing.T) {
		validSrc := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.mkv")
		generateTestVideo(t, validSrc, 3, oldTime)

		escapedSeason := filepath.Join(env.series.Path, "Season 01")
		if err := os.Symlink(outsideDir, escapedSeason); err != nil {
			t.Fatalf("symlink escapedSeason: %v", err)
		}

		_, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: validSrc,
			DownloadID: "tv-evil-dest-season",
			Naming:     testTVNamingConfig(),
		})
		if !errors.Is(err, importer.ErrPathOutsideAllowedRoot) && !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected containment rejection for symlinked Season 01 escaping series dir, got %v", err)
		}
		entries, err := os.ReadDir(outsideDir)
		if err != nil {
			t.Fatalf("ReadDir outsideDir: %v", err)
		}
		if len(entries) != 1 {
			t.Fatalf("expected outsideDir untouched (1 file), got %d entries", len(entries))
		}
	})

	t.Run("destination_symlinked_series_path_escaping_root_rejected", func(t *testing.T) {
		validSrc := filepath.Join(env.downloadDir, "Severance.S01E02.1080p.WEB-DL.mkv")
		generateTestVideo(t, validSrc, 3, oldTime)

		escapedSeriesDir := filepath.Join(env.tvRoot, "EscapedShow")
		if err := os.Symlink(outsideDir, escapedSeriesDir); err != nil {
			t.Fatalf("symlink escapedSeriesDir: %v", err)
		}
		nowStr := env.now.Format(time.RFC3339Nano)
		badSeriesRow, err := env.store.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
			TvdbID:             999111,
			Title:              "EscapedShow",
			Status:             string(domain.SeriesStatusContinuing),
			SeriesType:         string(domain.SeriesTypeStandard),
			Monitored:          1,
			SeasonFolder:       1,
			Path:               escapedSeriesDir,
			RootFolderPath:     env.tvRoot,
			QualityProfileID:   env.qualityProf.ID,
			OriginalLanguageID: int64(domain.LanguageEnglish.ID),
			GenresJson:         "[]",
			RatingsJson:        "{}",
			ImagesJson:         "[]",
			AddedAt:            nowStr,
		})
		if err != nil {
			t.Fatalf("CreateSeries badSeries: %v", err)
		}
		badSeries := env.series
		badSeries.ID = badSeriesRow.ID
		badSeries.Title = "EscapedShow"
		badSeries.Path = escapedSeriesDir

		_, err = imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     badSeries,
			Episodes:   env.episodes,
			SourcePath: validSrc,
			DownloadID: "tv-evil-dest-series",
			Naming:     testTVNamingConfig(),
		})
		if !errors.Is(err, importer.ErrPathOutsideAllowedRoot) && !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected containment rejection for symlinked series folder escaping root, got %v", err)
		}
	})
}

func TestRescanSeriesDetectsNewAndCleansDeletedFiles(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTVTestImporter(env)

	seasonDir := filepath.Join(env.series.Path, "Season 01")
	if err := os.MkdirAll(seasonDir, 0o750); err != nil {
		t.Fatalf("mkdir seasonDir: %v", err)
	}

	// 1. Existing tracked episode file (E01) with NULL media_info_json (lazy probe).
	existingE01Path := filepath.Join(seasonDir, "Severance - S01E01 - Good News About Hell WEBDL-1080p.mkv")
	generateTestVideo(t, existingE01Path, 3, oldTime)
	nowStr := env.now.Format(time.RFC3339Nano)
	existingRow, err := env.store.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      env.series.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/Severance - S01E01 - Good News About Hell WEBDL-1080p.mkv",
		Path:          existingE01Path,
		Size:          0,
		DateAdded:     nowStr,
		QualityJson:   "{}",
		LanguagesJson: "[]",
		MediaInfoJson: sql.NullString{Valid: false},
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile existing: %v", err)
	}
	if err := env.store.WriteQueries().SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: existingRow.ID, Valid: true},
		ID:            env.episodes[0].ID,
	}); err != nil {
		t.Fatalf("SetEpisodeFileID ep1: %v", err)
	}

	// 2. Vanished DB episode file (E02 deleted from disk).
	vanishedE02Path := filepath.Join(seasonDir, "Severance - S01E02 - Half Loop HDTV-720p.mkv")
	vanishedRow, err := env.store.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      env.series.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/Severance - S01E02 - Half Loop HDTV-720p.mkv",
		Path:          vanishedE02Path,
		Size:          1234,
		DateAdded:     nowStr,
		QualityJson:   "{}",
		LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile vanished: %v", err)
	}
	if err := env.store.WriteQueries().SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: vanishedRow.ID, Valid: true},
		ID:            env.episodes[1].ID,
	}); err != nil {
		t.Fatalf("SetEpisodeFileID ep2: %v", err)
	}

	// 3. Brand-new untracked episode file dropped on disk (E03).
	droppedE03Path := filepath.Join(seasonDir, "Severance.S01E03.1080p.Bluray.x264-GRP.mkv")
	generateTestVideo(t, droppedE03Path, 3, oldTime)

	res, err := imp.RescanSeries(ctx, env.series)
	if err != nil {
		t.Fatalf("RescanSeries failed: %v", err)
	}
	if res.Added != 1 || res.Removed != 1 || res.Existing != 1 {
		t.Fatalf("RescanSeries counts = %+v, want Added=1 Removed=1 Existing=1", res)
	}

	efRows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 2 {
		t.Fatalf("expected 2 episode_files rows after rescan, got %d", len(efRows))
	}
	var paths []string
	for _, r := range efRows {
		if !r.MediaInfoJson.Valid || r.MediaInfoJson.String == "" {
			t.Fatalf("expected non-empty MediaInfoJson on row %d", r.ID)
		}
		paths = append(paths, r.Path)
	}
	if !slices.Contains(paths, mustEvalPath(t, existingE01Path)) || !slices.Contains(paths, mustEvalPath(t, droppedE03Path)) {
		t.Fatalf("unexpected episode_files paths after rescan: %v", paths)
	}

	// Verify vanished ep2 has EpisodeFileID cleared, and discovered ep3 is linked!
	ep2After, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[1].ID)
	if err != nil {
		t.Fatalf("GetEpisode ep2: %v", err)
	}
	if ep2After.EpisodeFileID.Valid {
		t.Fatalf("expected ep2.EpisodeFileID cleared to NULL, got %+v", ep2After.EpisodeFileID)
	}
	ep3After, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[2].ID)
	if err != nil {
		t.Fatalf("GetEpisode ep3: %v", err)
	}
	if !ep3After.EpisodeFileID.Valid {
		t.Fatalf("expected ep3.EpisodeFileID linked to discovered file")
	}
}

func TestImportDailyAndAnimeAndEXDEVFallback(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	nowStr := env.now.Format(time.RFC3339Nano)

	// Daily series test + EXDEV fallback to atomic copy.
	dailyDir := filepath.Join(env.tvRoot, "The Daily Show")
	if err := os.MkdirAll(dailyDir, 0o750); err != nil {
		t.Fatalf("mkdir dailyDir: %v", err)
	}
	dailyRow, err := env.store.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             71256,
		Title:              "The Daily Show",
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeDaily),
		Monitored:          1,
		SeasonFolder:       1,
		Path:               dailyDir,
		RootFolderPath:     env.tvRoot,
		QualityProfileID:   env.qualityProf.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries daily: %v", err)
	}
	dailyEpRow, err := env.store.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      dailyRow.ID,
		TvdbID:        9001,
		SeasonNumber:  2026,
		EpisodeNumber: 42,
		Title:         "Guest Episode",
		AirDate:       "2026-12-01",
		Runtime:       30,
		Monitored:     1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode daily: %v", err)
	}

	dailySrc := filepath.Join(env.downloadDir, "The.Daily.Show.2026.12.01.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, dailySrc, 3, oldTime)

	impEXDEV := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), nil)
	})

	resDaily, err := impEXDEV.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series: domain.Series{
			ID:             dailyRow.ID,
			Title:          "The Daily Show",
			SeriesType:     domain.SeriesTypeDaily,
			SeasonFolder:   true,
			Path:           dailyDir,
			RootFolderPath: env.tvRoot,
		},
		Episodes: []domain.Episode{{
			ID:            dailyEpRow.ID,
			SeriesID:      dailyRow.ID,
			SeasonNumber:  2026,
			EpisodeNumber: 42,
			Title:         "Guest Episode",
			AirDate:       "2026-12-01",
		}},
		SourcePath: dailySrc,
		DownloadID: "tv-daily-exdev",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("daily EXDEV import failed: %v", err)
	}
	if len(resDaily.ImportedFiles) != 1 || resDaily.ImportedFiles[0].TransferUsed != importer.TransferModeCopy {
		t.Fatalf("expected EXDEV fallback to copy, got %+v", resDaily.ImportedFiles)
	}
	if sameTestFile(t, dailySrc, resDaily.ImportedFiles[0].DestinationPath) {
		t.Fatalf("expected distinct inodes after EXDEV copy fallback")
	}

	// Anime series absolute episode number match.
	animeDir := filepath.Join(env.tvRoot, "Frieren")
	if err := os.MkdirAll(animeDir, 0o750); err != nil {
		t.Fatalf("mkdir animeDir: %v", err)
	}
	animeRow, err := env.store.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             424536,
		Title:              "Frieren",
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeAnime),
		Monitored:          1,
		SeasonFolder:       1,
		Path:               animeDir,
		RootFolderPath:     env.tvRoot,
		QualityProfileID:   env.qualityProf.ID,
		OriginalLanguageID: int64(domain.LanguageJapanese.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries anime: %v", err)
	}
	abs15 := int64(15)
	animeEpRow, err := env.store.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:              animeRow.ID,
		TvdbID:                9002,
		SeasonNumber:          1,
		EpisodeNumber:         15,
		AbsoluteEpisodeNumber: sql.NullInt64{Int64: abs15, Valid: true},
		Title:                 "Smell of Trouble",
		Runtime:               24,
		Monitored:             1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode anime: %v", err)
	}

	animeSrc := filepath.Join(env.downloadDir, "[SubsPlease] Frieren - 15 (1080p) [ABCDEF12].mkv")
	generateTestVideo(t, animeSrc, 3, oldTime)

	absInt := 15
	imp := newTVTestImporter(env)
	resAnime, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series: domain.Series{
			ID:             animeRow.ID,
			Title:          "Frieren",
			SeriesType:     domain.SeriesTypeAnime,
			SeasonFolder:   true,
			Path:           animeDir,
			RootFolderPath: env.tvRoot,
		},
		Episodes: []domain.Episode{{
			ID:                    animeEpRow.ID,
			SeriesID:              animeRow.ID,
			SeasonNumber:          1,
			EpisodeNumber:         15,
			AbsoluteEpisodeNumber: &absInt,
			Title:                 "Smell of Trouble",
		}},
		SourcePath: animeSrc,
		DownloadID: "tv-anime-15",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("anime import failed: %v", err)
	}
	if len(resAnime.ImportedFiles) != 1 || len(resAnime.ImportedFiles[0].Episodes) != 1 {
		t.Fatalf("expected 1 anime episode imported, got %+v", resAnime.ImportedFiles)
	}
	if resAnime.ImportedFiles[0].Episodes[0].ID != animeEpRow.ID {
		t.Fatalf("matched wrong anime episode: %+v", resAnime.ImportedFiles[0].Episodes)
	}
}

func TestImportSeasonPackPartialFailureRetry(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	packDir := filepath.Join(env.downloadDir, "Severance.S01.1080p.WEB-DL-GRP")
	ep1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	ep2Src := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-GRP.mkv")
	ep3Src := filepath.Join(packDir, "Severance.S01E03.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, ep1Src, 3, oldTime)
	generateTestVideo(t, ep2Src, 3, oldTime)
	generateTestVideo(t, ep3Src, 3, oldTime)

	// Fail the import receipt after the episode link and history inserts.
	// All three writes must roll back together for episode 3.
	ep3ID := env.episodes[2].ID
	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_ep3_receipt BEFORE INSERT ON episode_import_commits
		WHEN NEW.source_path LIKE '%S01E03.%'
		BEGIN
			SELECT RAISE(ABORT, 'simulated ep3 commit failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	imp := newTVTestImporter(env)
	req := importer.ImportEpisodeRequest{
		Series:             env.series,
		Episodes:           env.episodes,
		SourcePath:         packDir,
		DownloadID:         "tv-pack-partial-1",
		Mode:               importer.TransferModeCopy,
		DownloadClientID:   1,
		DownloadGeneration: oldTime,
		GrabbedEpisodeIDs:  []int64{env.episodes[0].ID, env.episodes[1].ID, env.episodes[2].ID},
		SceneName:          "Severance.S01.1080p.WEB-DL-GRP",
		ClientTitle:        "Severance.S01.1080p.WEB-DL-GRP",
		Naming:             testTVNamingConfig(),
	}
	var firstSidecar importer.EpisodeSidecarIntent
	req.PlanSidecars = func(candidates []importer.EpisodeCandidateAssessment, _ importer.EpisodeSidecarCandidates) ([]importer.EpisodeSidecarIntent, error) {
		for _, candidate := range candidates {
			if candidate.AlreadyImported || len(candidate.Episodes) != 1 || candidate.Episodes[0].ID != env.episodes[0].ID {
				continue
			}
			dest := candidate.DestinationPath
			firstSidecar = importer.EpisodeSidecarIntent{
				VideoSource: candidate.SourcePath, VideoDestination: dest,
				Source: candidate.SourcePath + ".en.srt", Destination: dest + ".en.srt", Mode: importer.TransferModeCopy,
			}
			return []importer.EpisodeSidecarIntent{firstSidecar}, nil
		}
		return nil, nil
	}
	_, err := imp.ImportEpisodeDownload(ctx, req)
	if err == nil {
		t.Fatalf("expected partial season-pack import to fail on ep3")
	}

	efAfterPartial, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efAfterPartial) != 2 {
		t.Fatalf("expected 2 episode files committed before ep3 failure, got %d", len(efAfterPartial))
	}

	key := sqlc.GetEpisodeImportAttemptParams{
		ClientID: req.DownloadClientID, DownloadID: "TV-PACK-PARTIAL-1",
		Generation: oldTime.UTC().Format(time.RFC3339Nano), SeriesID: env.series.ID,
	}
	attempt, err := env.store.ReadQueries().GetEpisodeImportAttempt(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Videos map[string][]int64 `json:"videos"`
	}
	if err := json.Unmarshal([]byte(attempt.PlanJson), &plan); err != nil || len(plan.Videos) != 3 {
		t.Fatalf("expected one frozen three-video plan, got %+v: %v", plan, err)
	}
	assertReceipts := func(want int) {
		t.Helper()
		rows, err := env.store.ReadQueries().ListEpisodeImportCommits(ctx, attempt.ID)
		if err != nil || len(rows) != want {
			t.Fatalf("attempt receipts = %d, want %d: %v", len(rows), want, err)
		}
		for _, row := range rows {
			var receipt struct {
				EpisodeIDs  []int64 `json:"episodeIds"`
				Destination string  `json:"destination"`
				Identity    struct {
					ContentHash string `json:"contentHash"`
				} `json:"identity"`
			}
			if err := json.Unmarshal([]byte(row.VideoJson), &receipt); err != nil {
				t.Fatal(err)
			}
			if len(receipt.EpisodeIDs) != 1 || !slices.Equal(receipt.EpisodeIDs, plan.Videos[row.SourcePath]) {
				t.Fatalf("receipt missing membership: %+v", receipt)
			}
			file, err := env.store.ReadQueries().GetEpisodeFile(ctx, row.EpisodeFileID)
			if err != nil || file.Path != receipt.Destination {
				t.Fatalf("file path = %q, want receipt destination %q: %v", file.Path, receipt.Destination, err)
			}
			video, err := os.ReadFile(file.Path)
			if err != nil {
				t.Fatal(err)
			}
			h := sha256.New()
			_, _ = fmt.Fprintf(h, "size:%d\x00", len(video))
			_, _ = h.Write(video)
			if got, want := receipt.Identity.ContentHash, fmt.Sprintf("full:%x", h.Sum(nil)); got != want {
				t.Fatalf("installed digest = %q, want %q", got, want)
			}
			ep, err := env.store.ReadQueries().GetEpisode(ctx, receipt.EpisodeIDs[0])
			if err != nil || !ep.EpisodeFileID.Valid || ep.EpisodeFileID.Int64 != row.EpisodeFileID {
				t.Fatalf("receipt does not name the installed file for episode %d: %+v %v", receipt.EpisodeIDs[0], ep.EpisodeFileID, err)
			}
		}
	}
	assertReceipts(2)
	if left, err := filepath.Glob(filepath.Join(mustEvalPath(t, env.series.Path), "Season 01", "*S01E03*")); err != nil || len(left) != 0 {
		t.Fatalf("the failed episode's placed file was not rolled back: %v %v", left, err)
	}
	download := importer.EpisodeDownloadKey{ClientID: req.DownloadClientID, DownloadID: req.DownloadID, Generation: oldTime, SeriesID: env.series.ID, ClientTitle: req.ClientTitle}
	assertCompleted := func(key importer.EpisodeDownloadKey, want bool) {
		t.Helper()
		if got, err := importer.EpisodeDownloadCompleted(ctx, env.store, key); err != nil || got != want {
			t.Fatalf("download %+v completed = %v, want %v: %v", key, got, want, err)
		}
	}
	if err := imp.CompleteEpisodeDownload(ctx, download, env.series.Path); err == nil || !strings.Contains(err.Error(), "has no import receipt") {
		t.Fatalf("a partial pack was recorded complete: %v", err)
	}
	assertCompleted(download, false)
	lock, err := fsjournal.LockMedia(ctx, env.store, fsjournal.Series(env.series.ID))
	if err != nil {
		t.Fatal(err)
	}
	bindingErr := importer.VerifyEpisodeSidecarBinding(ctx, env.store, env.series.ID, req.DownloadClientID, req.DownloadID, oldTime, env.series.Path, firstSidecar)
	lock.Unlock()
	if bindingErr != nil {
		t.Fatalf("the committed video did not bind its planned subtitle: %v", bindingErr)
	}
	for _, src := range []string{ep1Src, ep2Src} {
		if err := os.Remove(src); err != nil {
			t.Fatal(err)
		}
	}

	// Drop trigger and retry the same DownloadID: ep1-2 must be skipped as already imported, ep3 must import.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_ep3_receipt;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	resRetry, err := imp.ImportEpisodeDownload(ctx, req)
	if err != nil {
		t.Fatalf("retry ImportEpisodeDownload failed: %v", err)
	}
	if resRetry.AlreadyImported {
		t.Fatalf("expected AlreadyImported=false when ep3 was newly imported on retry")
	}
	newlyImported := 0
	alreadyImported := 0
	committedByEpID := make(map[int64]sqlc.EpisodeFile)
	for _, ef := range efAfterPartial {
		epsLinked, lerr := env.store.ReadQueries().ListEpisodesByEpisodeFile(ctx, sql.NullInt64{Int64: ef.ID, Valid: true})
		if lerr != nil {
			t.Fatalf("ListEpisodesByEpisodeFile: %v", lerr)
		}
		for _, ep := range epsLinked {
			committedByEpID[ep.ID] = ef
		}
	}
	seenAlreadyEpIDs := make(map[int64]int)
	seenNewEpIDs := make(map[int64]int)
	for _, f := range resRetry.ImportedFiles {
		if f.AlreadyImported {
			alreadyImported++
			if f.EpisodeFile.ID == 0 || f.DestinationPath == "" {
				t.Fatalf("already-imported entry missing real DB file ID/path: %+v", f)
			}
			if len(f.Episodes) == 0 {
				t.Fatalf("already-imported entry returned empty Episodes slice: %+v", f)
			}
			for _, ep := range f.Episodes {
				wantRow, ok := committedByEpID[ep.ID]
				if !ok {
					t.Fatalf("no committed row found for already-imported ep %d", ep.ID)
				}
				if f.EpisodeFile.ID != wantRow.ID || f.DestinationPath != wantRow.Path {
					t.Fatalf("ep %d returned file (%d, %q), want (%d, %q)", ep.ID, f.EpisodeFile.ID, f.DestinationPath, wantRow.ID, wantRow.Path)
				}
				seenAlreadyEpIDs[ep.ID]++
				if seenAlreadyEpIDs[ep.ID] > 1 {
					t.Fatalf("already-imported ep %d returned %d times, want once", ep.ID, seenAlreadyEpIDs[ep.ID])
				}
			}
		} else {
			newlyImported++
			if len(f.Episodes) == 0 {
				t.Fatalf("newly-imported entry returned empty Episodes slice: %+v", f)
			}
			for _, ep := range f.Episodes {
				seenNewEpIDs[ep.ID]++
			}
		}
	}
	if alreadyImported != 2 || newlyImported != 1 {
		t.Fatalf("expected 2 already-imported and 1 newly-imported on retry, got already=%d new=%d", alreadyImported, newlyImported)
	}
	if len(seenAlreadyEpIDs) != len(committedByEpID) {
		t.Fatalf("already-imported episode count = %d, want %d (seen=%v committed=%v)", len(seenAlreadyEpIDs), len(committedByEpID), seenAlreadyEpIDs, committedByEpID)
	}
	for epID := range committedByEpID {
		if seenAlreadyEpIDs[epID] != 1 {
			t.Fatalf("committed ep %d seen %d times in already-imported results, want 1", epID, seenAlreadyEpIDs[epID])
		}
	}
	if len(seenNewEpIDs) != 1 || seenNewEpIDs[ep3ID] != 1 {
		t.Fatalf("expected only ep3 (%d) newly imported once, got %v", ep3ID, seenNewEpIDs)
	}

	ep3Row, err := env.store.ReadQueries().GetEpisode(ctx, ep3ID)
	if err != nil {
		t.Fatalf("GetEpisode ep3: %v", err)
	}
	if !ep3Row.EpisodeFileID.Valid {
		t.Fatalf("expected ep3 linked to episode_file after retry")
	}

	// A subsequent retry when all 3 episodes are imported must return AlreadyImported=true.
	resFullRetry, err := imp.ImportEpisodeDownload(ctx, req)
	if err != nil {
		t.Fatalf("third retry failed: %v", err)
	}
	assertReceipts(3)
	if after, err := env.store.ReadQueries().GetEpisodeImportAttempt(ctx, key); err != nil || after.ID != attempt.ID || after.PlanJson != attempt.PlanJson {
		t.Fatalf("retry replaced its import plan: %+v %v", after, err)
	}
	if !resFullRetry.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true once all episodes are imported")
	}

	// Only this generation's receipts prove completion; a reused download ID
	// or a client without a stable generation has no proof.
	reused := download
	reused.Generation = oldTime.Add(time.Hour)
	ambiguous := download
	ambiguous.Generation = time.Time{}
	renamed := download
	renamed.ClientTitle = "Severance.S01E01.1080p.WEB-DL-GRP"
	for _, key := range []importer.EpisodeDownloadKey{reused, ambiguous, renamed} {
		if err := imp.CompleteEpisodeDownload(ctx, key, env.series.Path); !errors.Is(err, importer.ErrEpisodeDownloadUnproven) {
			t.Fatalf("download %+v without its own attempt = %v", key, err)
		}
		assertCompleted(key, false)
	}

	// The proof re-checks installed files, so a replaced video blocks completion.
	ep3File, err := env.store.ReadQueries().GetEpisodeFile(ctx, ep3Row.EpisodeFileID.Int64)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(ep3File.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep3File.Path, append(slices.Clone(original), 0), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := imp.CompleteEpisodeDownload(ctx, download, env.series.Path); !errors.Is(err, importer.ErrEpisodeVideoChanged) {
		t.Fatalf("completion accepted a replaced video: %v", err)
	}
	assertCompleted(download, false)
	if err := os.WriteFile(ep3File.Path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	modTime := time.Unix(0, 0)
	if rows, err := env.store.ReadQueries().ListEpisodeImportCommits(ctx, attempt.ID); err == nil {
		for _, row := range rows {
			if row.EpisodeFileID != ep3File.ID {
				continue
			}
			var receipt struct {
				Identity struct {
					ModTimeUnix int64 `json:"modTimeUnix"`
				} `json:"identity"`
			}
			if err := json.Unmarshal([]byte(row.VideoJson), &receipt); err != nil {
				t.Fatal(err)
			}
			modTime = time.Unix(0, receipt.Identity.ModTimeUnix)
		}
	}
	if err := os.Chtimes(ep3File.Path, modTime, modTime); err != nil {
		t.Fatal(err)
	}

	if err := imp.CompleteEpisodeDownload(ctx, download, env.series.Path); err != nil {
		t.Fatalf("complete pack was not recorded: %v", err)
	}
	assertCompleted(download, true)
	assertCompleted(reused, false)
	assertCompleted(renamed, false)

	// Removal re-proves the record against the library and the download, and
	// calls the client only when the proof holds.
	source, _, err := importer.EnsureContainedInAny([]string{env.downloadDir}, packDir)
	if err != nil {
		t.Fatal(err)
	}
	removals := 0
	removeWith := func(folder string) error {
		return imp.RemoveProvenEpisodeDownload(ctx, download, env.series.Path, folder, func(context.Context) error {
			removals++
			return nil
		})
	}
	expectKept := func(folder string, want error, why string) {
		t.Helper()
		before := removals
		if err := removeWith(folder); !errors.Is(err, want) || removals != before {
			t.Fatalf("%s: err = %v, removals = %d", why, err, removals-before)
		}
	}
	// The client call runs inside the series lock, so library writers that
	// take it cannot change the proven files before the data is deleted.
	if err := imp.RemoveProvenEpisodeDownload(ctx, download, env.series.Path, source, func(ctx context.Context) error {
		removals++
		probe, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if lock, err := fsjournal.LockMedia(probe, env.store, fsjournal.Series(env.series.ID)); err == nil {
			lock.Unlock()
			return errors.New("series lock was released before the client call")
		}
		return nil
	}); err != nil || removals != 1 {
		t.Fatalf("completed pack was not removed: err = %v, removals = %d", err, removals)
	}
	expectKept(filepath.Dir(source), importer.ErrEpisodeDownloadUnproven, "a different client folder")

	extra := filepath.Join(packDir, "Severance.S01E04.1080p.WEB-DL.x264-GRP.mkv")
	if err := os.WriteFile(extra, []byte("arrived after import"), 0o644); err != nil {
		t.Fatal(err)
	}
	expectKept(source, importer.ErrEpisodeDownloadUnproven, "a video added after the import")
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}

	// Different bytes at a recorded source path are not the video imported,
	// even with the same size, file and modification time.
	sourceBytes, err := os.ReadFile(ep3Src)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(ep3Src)
	if err != nil {
		t.Fatal(err)
	}
	tampered := slices.Clone(sourceBytes)
	tampered[len(tampered)-1] ^= 0xff
	rewrite := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(ep3Src, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(ep3Src, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	rewrite(tampered)
	expectKept(source, importer.ErrEpisodeDownloadUnproven, "a source video rewritten in place")
	rewrite(sourceBytes)

	if err := os.WriteFile(ep3File.Path, append(slices.Clone(original), 0), 0o644); err != nil {
		t.Fatal(err)
	}
	expectKept(source, importer.ErrEpisodeVideoChanged, "a replaced library video")
	if err := os.WriteFile(ep3File.Path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ep3File.Path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

func TestMergeSeriesPreservesDBSeasonFolderAndUseSceneNumbering(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	nowStr := env.now.Format(time.RFC3339Nano)

	seriesDir := filepath.Join(env.tvRoot, "Scene Show")
	if err := os.MkdirAll(seriesDir, 0o750); err != nil {
		t.Fatalf("mkdir seriesDir: %v", err)
	}
	serRow, err := env.store.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             555001,
		Title:              "Scene Show",
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		UseSceneNumbering:  1,
		Path:               seriesDir,
		RootFolderPath:     env.tvRoot,
		QualityProfileID:   env.qualityProf.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}
	epRow, err := env.store.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:           serRow.ID,
		TvdbID:             555101,
		SeasonNumber:       1,
		EpisodeNumber:      1,
		SceneSeasonNumber:  sql.NullInt64{Int64: 2, Valid: true},
		SceneEpisodeNumber: sql.NullInt64{Int64: 5, Valid: true},
		Title:              "Scene Ep",
		Runtime:            45,
		Monitored:          1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode: %v", err)
	}

	srcFile := filepath.Join(env.downloadDir, "Scene.Show.S02E05.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, srcFile, 3, oldTime)

	// Pass req.Series with Title set and SeasonFolder=false, UseSceneNumbering=false;
	// DB flags (true, true) must NOT be clobbered.
	imp := newTVTestImporter(env)
	res, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series: domain.Series{
			ID:    serRow.ID,
			Title: "Scene Show",
		},
		SourcePath: srcFile,
		DownloadID: "tv-scene-flags-1",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("ImportEpisodeDownload failed: %v", err)
	}
	if len(res.ImportedFiles) != 1 || res.ImportedFiles[0].Episodes[0].ID != epRow.ID {
		t.Fatalf("expected scene-numbered episode matched, got %+v", res.ImportedFiles)
	}
	wantDir := filepath.Join(mustEvalPath(t, seriesDir), "Season 01")
	if filepath.Dir(res.ImportedFiles[0].DestinationPath) != wantDir {
		t.Fatalf("DestinationPath = %q, want inside SeasonFolder %q", res.ImportedFiles[0].DestinationPath, wantDir)
	}
}

func TestEpisodeSamePathUpgradeKeepsTheOldFileWhenItCannotCommit(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcOld := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	oldSize := statSize(t, srcOld)

	imp := newTVTestImporter(env)
	resOld, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcOld,
		DownloadID: "tv-same-old",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-OLD",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial episode import failed: %v", err)
	}
	destPath := resOld.ImportedFiles[0].DestinationPath

	// Refresh episode linkage for upgrade requests.
	ep1Row, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[0].ID)
	if err != nil {
		t.Fatalf("GetEpisode: %v", err)
	}
	efID := ep1Row.EpisodeFileID.Int64
	epsWithLink := append([]domain.Episode(nil), env.episodes...)
	epsWithLink[0].EpisodeFileID = &efID

	srcNew := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, srcNew, 5, oldTime)
	newSize := statSize(t, srcNew)
	if newSize == oldSize {
		t.Fatalf("expected distinct sizes for old (%d) and new (%d)", oldSize, newSize)
	}

	// Part A: DB failure must restore old file at destPath.
	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_ep_samepath BEFORE INSERT ON history
		BEGIN
			SELECT RAISE(ABORT, 'simulated db tx failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	if _, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   epsWithLink,
		SourcePath: srcNew,
		DownloadID: "tv-same-dbfail",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-NEW",
		Naming:     testTVNamingConfig(),
	}); err == nil || !strings.Contains(err.Error(), "simulated db tx failure") {
		t.Fatalf("expected injected history failure on same-path episode upgrade, got %v", err)
	}
	if gotSize := statSize(t, destPath); gotSize != oldSize {
		t.Fatalf("destPath size after DB rollback = %d, want original %d", gotSize, oldSize)
	}

	// Part B: An unusable recycle bin fails the upgrade before anything changes.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_ep_samepath;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	badRecycle := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(badRecycle, []byte("block-mkdir"), 0o600); err != nil {
		t.Fatalf("write badRecycle: %v", err)
	}
	impBadRecycle := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = badRecycle
	})

	if _, err := impBadRecycle.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   epsWithLink,
		SourcePath: srcNew,
		DownloadID: "tv-same-disposefail",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-NEW",
		Naming:     testTVNamingConfig(),
	}); err == nil {
		t.Fatalf("expected failure on bad recycle bin")
	}
	if gotSize := statSize(t, destPath); gotSize != oldSize {
		t.Fatalf("destPath size after refused upgrade = %d, want original %d", gotSize, oldSize)
	}
}

func TestImportEpisodePartialPackEmptyRetryDirPreservesScanError(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	packDir := filepath.Join(env.downloadDir, "Severance.S01.1080p.WEB-DL-EMPTY")
	ep1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	ep2Src := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, ep1Src, 3, oldTime)
	generateTestVideo(t, ep2Src, 3, oldTime)

	// Fail commit on ep2 so only ep1 has history for this DownloadID.
	ep2ID := env.episodes[1].ID
	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_ep2_empty_pack BEFORE INSERT ON history
		WHEN NEW.episode_id = `+itoa(int(ep2ID))+`
		BEGIN
			SELECT RAISE(ABORT, 'simulated ep2 commit failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	imp := newTVTestImporter(env)
	if _, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: packDir,
		DownloadID: "tv-empty-partial-1",
		SceneName:  "Severance.S01.1080p.WEB-DL-EMPTY",
		Naming:     testTVNamingConfig(),
	}); err == nil {
		t.Fatalf("expected partial pack failure on ep2")
	}
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_ep2_empty_pack;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// Empty the pack directory while ep2 and ep3 still have no import history.
	if err := os.Remove(ep1Src); err != nil {
		t.Fatalf("remove ep1Src: %v", err)
	}
	if err := os.Remove(ep2Src); err != nil {
		t.Fatalf("remove ep2Src: %v", err)
	}

	_, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: packDir,
		DownloadID: "tv-empty-partial-1",
		SceneName:  "Severance.S01.1080p.WEB-DL-EMPTY",
		Naming:     testTVNamingConfig(),
	})
	if !errors.Is(err, importer.ErrNoVideoFiles) {
		t.Fatalf("expected ErrNoVideoFiles for incomplete pack in empty dir, got %v", err)
	}
}

func TestImportEpisodeMovedSingleFileRetryRecognizesWrappedNotExist(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcFile := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-MOVED.mkv")
	generateTestVideo(t, srcFile, 3, oldTime)

	imp := newTVTestImporter(env)
	firstRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   srcFile,
		DownloadID:   "tv-moved-single-1",
		SceneName:    "Severance.S01E01.1080p.WEB-DL.x264-MOVED",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial move import failed: %v", err)
	}
	if _, serr := os.Stat(srcFile); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected moved source removed, stat err = %v", serr)
	}

	// Retry after move removed srcFile: wrapped os.ErrNotExist + complete history => AlreadyImported.
	retryRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   srcFile,
		DownloadID:   "tv-moved-single-1",
		SceneName:    "Severance.S01E01.1080p.WEB-DL.x264-MOVED",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("retry moved single episode failed: %v", err)
	}
	if !retryRes.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on moved single-episode retry")
	}
	if len(retryRes.ImportedFiles) != 1 || retryRes.ImportedFiles[0].EpisodeFile.ID != firstRes.ImportedFiles[0].EpisodeFile.ID {
		t.Fatalf("expected resolved existing episode file %d, got %+v", firstRes.ImportedFiles[0].EpisodeFile.ID, retryRes.ImportedFiles)
	}
}

func TestImportEpisodeDownloadAssessesActualDestination(t *testing.T) {
	ctx := context.Background()
	env := setupTVTestEnv(t)
	cfg := importer.DefaultConfig()
	cfg.AllowedDownloadDirs = []string{env.downloadDir}
	cfg.Clock = func() time.Time { return env.now }
	imp := importer.New(env.store, stubTVProber{}, nil, cfg)
	src := filepath.Join(env.downloadDir, "Severance.S01E01.mkv")
	if err := os.WriteFile(src, []byte("episode"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := env.now.Add(-time.Minute)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}
	seriesDir := mustEvalPath(t, env.series.Path)
	naming := testTVNamingConfig()
	naming.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00}"
	req := importer.ImportEpisodeRequest{
		Series: env.series, SourcePath: src, Mode: importer.TransferModeHardlink, Naming: naming,
	}
	checkAssessment := func(destination string, noOp bool, validationErr error) func([]importer.EpisodeCandidateAssessment, importer.EpisodeSidecarCandidates) error {
		return func(candidates []importer.EpisodeCandidateAssessment, _ importer.EpisodeSidecarCandidates) error {
			if len(candidates) != 1 || candidates[0].DestinationPath != destination || candidates[0].DestinationNoOp != noOp {
				t.Fatalf("candidate assessment = %+v, want destination %s, no-op %t", candidates, destination, noOp)
			}
			return validationErr
		}
	}
	seasonDest := filepath.Join(seriesDir, "Season 01", "Severance - S01E01.mkv")
	req.ValidateCandidates = checkAssessment(seasonDest, false, nil)
	res, err := imp.ImportEpisodeDownload(ctx, req)
	if err != nil || len(res.ImportedFiles) != 1 || res.ImportedFiles[0].DestinationPath != seasonDest {
		t.Fatalf("first import = %+v, %v, want destination %s", res, err, seasonDest)
	}
	req.ValidateCandidates = checkAssessment(seasonDest, true, nil)
	res, err = imp.ImportEpisodeDownload(ctx, req)
	if err != nil || len(res.ImportedFiles) != 1 || !res.ImportedFiles[0].AlreadyImported {
		t.Fatalf("repeat import = %+v, %v, want an already imported file", res, err)
	}

	if _, err := env.store.WriterDB().ExecContext(ctx, `UPDATE series SET season_folder = 0 WHERE id = ?`, env.series.ID); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(seriesDir, "Severance - S01E01.mkv")
	validationErr := errors.New("destination not approved")
	req.ValidateCandidates = checkAssessment(destination, false, validationErr)
	if _, err := imp.ImportEpisodeDownload(ctx, req); !errors.Is(err, validationErr) {
		t.Fatalf("import with a different destination returned %v, want validator rejection", err)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected destination must not be written, stat error = %v", err)
	}
}

func TestImportEpisodeValidationRejectsUndecodableExistingFile(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	imp := newTVTestImporter(env)
	oldSrc := filepath.Join(env.downloadDir, "Severance.S01E01.720p.HDTV.x264-OLD.mkv")
	newSrc := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-NEW.mkv")
	for _, path := range []string{oldSrc, newSrc} {
		generateTestVideo(t, path, 2, env.now.Add(-time.Minute))
	}
	req := importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: oldSrc, Naming: testTVNamingConfig(),
	}
	res, err := imp.ImportEpisodeDownload(ctx, req)
	if err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("initial episode import failed: %+v, %v", res, err)
	}
	oldFile := res.ImportedFiles[0].EpisodeFile
	if _, err := env.store.WriterDB().ExecContext(ctx, `UPDATE episode_files SET quality_json = '[]' WHERE id = ?`, oldFile.ID); err != nil {
		t.Fatal(err)
	}
	req.SourcePath = newSrc
	req.IsUpgrade = true
	req.ValidateCandidates = func([]importer.EpisodeCandidateAssessment, importer.EpisodeSidecarCandidates) error {
		t.Error("validator received a candidate without readable existing file metadata")
		return nil
	}
	if _, err := imp.ImportEpisodeDownload(ctx, req); err == nil || !strings.Contains(err.Error(), "decode existing episode file") {
		t.Fatalf("expected existing file decode error, got %v", err)
	}
	if _, err := os.Stat(oldFile.Path); err != nil {
		t.Fatalf("previous episode file was not preserved: %v", err)
	}
}

func TestImportEpisodeDownloadRejectsOverlappingCandidatesForMissingEpisode(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	packDir := filepath.Join(env.downloadDir, "Severance.S01E01.Ambiguous")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Two files targeting the same previously missing S01E01 with different qualities.
	hiFile := filepath.Join(packDir, "A-Severance.S01E01.1080p.WEB-DL.x264-HI.mkv")
	loFile := filepath.Join(packDir, "Z-Severance.S01E01.720p.HDTV.x264-LO.mkv")
	generateTestVideo(t, hiFile, 2, oldTime)
	generateTestVideo(t, loFile, 2, oldTime)

	imp := newTVTestImporter(env)
	validatorCalled := false
	_, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: packDir,
		DownloadID: "tv-overlap-missing",
		SceneName:  "Severance.S01E01.Ambiguous",
		Naming:     testTVNamingConfig(),
		ValidateCandidates: func([]importer.EpisodeCandidateAssessment, importer.EpisodeSidecarCandidates) error {
			validatorCalled = true
			return nil
		},
	})
	if !errors.Is(err, importer.ErrAmbiguousEpisodeCandidates) {
		t.Fatalf("ImportEpisodeDownload overlapping candidates error = %v, want ErrAmbiguousEpisodeCandidates", err)
	}
	if validatorCalled {
		t.Fatalf("expected overlapping candidates rejected before ValidateCandidates")
	}

	efRows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 0 {
		t.Fatalf("expected 0 episode_files written on overlapping candidate rejection, got %d", len(efRows))
	}
	ep1, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ep1.EpisodeFileID.Valid {
		t.Fatalf("expected episode 1 to remain unlinked, got %+v", ep1.EpisodeFileID)
	}
}

func TestEpisodeImportTransfersAllSubtitlesWhenSourceCleanupFails(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	downloadDir := filepath.Join(env.downloadDir, "ep-subs")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		t.Fatal(err)
	}

	stem := "Severance.S01E01.1080p.WEB-DL.x264-ROSUBS"
	srcVideo := filepath.Join(downloadDir, stem+".mkv")
	generateTestVideo(t, srcVideo, 2, oldTime)
	enSubSrc := filepath.Join(downloadDir, stem+".en.srt")
	esSubSrc := filepath.Join(downloadDir, stem+".es.srt")
	enSubBytes := []byte("1\n00:00:00,000 --> 00:00:01,000\nHello world\n")
	esSubBytes := []byte("1\n00:00:00,000 --> 00:00:01,000\nHola mundo\n")
	if err := os.WriteFile(enSubSrc, enSubBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(esSubSrc, esSubBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{enSubSrc, esSubSrc} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	resolvedDir := mustEvalPath(t, downloadDir)
	unlinkErr := errors.New("injected subtitle source unlink failure")
	impEXDEV := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Dir(oldpath) == resolvedDir {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			},
			Remove: func(name string) error {
				if filepath.Ext(name) == ".srt" {
					return unlinkErr
				}
				return os.Remove(name)
			},
		}
		cfg.FS = hookfs.CrossDevice(resolvedDir, nil)
	})

	res, err := impEXDEV.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   downloadDir,
		DownloadID:   "tv-ro-subs",
		SceneName:    stem,
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	})
	if !errors.Is(err, unlinkErr) {
		t.Fatalf("expected injected subtitle source cleanup error, got %v", err)
	}
	if res == nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("expected 1 committed episode file in result despite cleanup failure, got %+v", res)
	}
	extras := res.ImportedFiles[0].ExtraFiles
	if len(extras) != 2 {
		t.Fatalf("expected both matched subtitles transferred despite source cleanup failures, got ExtraFiles=%v (err=%v)", extras, err)
	}
	gotEn := false
	gotEs := false
	for _, extraPath := range extras {
		data, rerr := os.ReadFile(extraPath)
		if rerr != nil {
			t.Fatalf("read transferred subtitle %q: %v", extraPath, rerr)
		}
		switch {
		case strings.HasSuffix(extraPath, ".en.srt") && bytes.Equal(data, enSubBytes):
			gotEn = true
		case strings.HasSuffix(extraPath, ".es.srt") && bytes.Equal(data, esSubBytes):
			gotEs = true
		default:
			t.Fatalf("unexpected transferred subtitle %q (%q)", extraPath, string(data))
		}
	}
	if !gotEn || !gotEs {
		t.Fatalf("expected both .en.srt and .es.srt transferred, got en=%v es=%v (%v)", gotEn, gotEs, extras)
	}
}

func TestEpisodeSamePathUpgradeRefusesDirectoryAtDestination(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Import an initial indexed episode file first so the upgrade exercises the same-path backup guard.
	srcOld := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-EPDIR-OLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	imp := newTVTestImporter(env)
	resOld, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcOld,
		DownloadID: "tv-dir-dest-old",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-EPDIR-OLD",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial episode import: %v", err)
	}

	destDir := resOld.ImportedFiles[0].DestinationPath
	if err := os.Remove(destDir); err != nil {
		t.Fatalf("remove indexed episode file before planting directory: %v", err)
	}
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}
	marker := filepath.Join(destDir, "keep.txt")
	if err := os.WriteFile(marker, []byte("episode-dir-marker"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcNew := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-EPDIR-NEW.mkv")
	generateTestVideo(t, srcNew, 3, oldTime)
	_, err = imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcNew,
		DownloadID: "tv-dir-dest-new",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-EPDIR-NEW",
		Naming:     testTVNamingConfig(),
	})
	if err == nil {
		t.Fatalf("expected error when same-path episode upgrade destination is a directory")
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular destination error from same-path episode upgrade guard, got: %v", err)
	}
	info, lerr := os.Lstat(destDir)
	if lerr != nil || !info.IsDir() {
		t.Fatalf("expected directory at %q preserved untouched, info=%v err=%v", destDir, info, lerr)
	}
	if got, rerr := os.ReadFile(marker); rerr != nil || string(got) != "episode-dir-marker" {
		t.Fatalf("expected directory contents preserved untouched: err=%v got=%q", rerr, string(got))
	}
	entries, err := os.ReadDir(filepath.Dir(destDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), importer.BackupFileSuffix) {
			t.Fatalf("unexpected recovery backup created for episode directory destination: %q", entry.Name())
		}
	}
}

func TestEpisodeRetryCompletesUnfinishedMoveCleanup(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()

	t.Run("EXDEV move retries remove video and sidecar sources without duplicating history or deleting reused paths", func(t *testing.T) {
		env := setupTVTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		downloadDir := filepath.Join(env.downloadDir, "ep-move-retry")
		if err := os.MkdirAll(downloadDir, 0o755); err != nil {
			t.Fatal(err)
		}

		stem := "Severance.S01E01.1080p.WEB-DL.x264-MOVERETRY"
		srcVideo := filepath.Join(downloadDir, stem+".mkv")
		generateTestVideo(t, srcVideo, 2, oldTime)
		srcSub := filepath.Join(downloadDir, stem+".en.srt")
		if err := os.WriteFile(srcSub, []byte("1\n00:00:00,000 --> 00:00:01,000\nHi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(srcSub, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		resolvedDir := mustEvalPath(t, downloadDir)
		unlinkErr := errors.New("injected episode move unlink failure")
		failUnlink := true

		impEXDEV := newTVTestImporter(env, func(cfg *importer.Config) {
			cfg.TransferHooks = importer.TransferHooks{
				Rename: func(oldpath, newpath string) error {
					if filepath.Clean(filepath.Dir(oldpath)) == filepath.Clean(resolvedDir) {
						return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
					}
					return os.Rename(oldpath, newpath)
				},
				Remove: func(path string) error {
					if failUnlink && (filepath.Base(path) == filepath.Base(srcVideo) || filepath.Base(path) == filepath.Base(srcSub)) {
						return unlinkErr
					}
					return os.Remove(path)
				},
			}
			cfg.FS = hookfs.CrossDevice(resolvedDir, func(op, from, _ string) error {
				if failUnlink && op == "remove" && filepath.Base(from) == filepath.Base(srcVideo) {
					return unlinkErr
				}
				return nil
			})
		})

		req := importer.ImportEpisodeRequest{
			Series:       env.series,
			Episodes:     env.episodes,
			SourcePath:   downloadDir,
			DownloadID:   "tv-move-retry-1",
			SceneName:    stem,
			Mode:         importer.TransferModeMove,
			CanMoveFiles: true,
			Naming:       testTVNamingConfig(),
		}

		// Attempt 1: commits episode & transfers subtitle, fails source removal.
		res1, err1 := impEXDEV.ImportEpisodeDownload(ctx, req)
		if !errors.Is(err1, unlinkErr) {
			t.Fatalf("attempt 1: expected injected source cleanup failure, got %v", err1)
		}
		if res1 == nil || len(res1.ImportedFiles) != 1 {
			t.Fatalf("attempt 1: expected 1 committed episode file, got %+v", res1)
		}

		histAfter1, err := env.store.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: env.series.ID, Valid: true})
		if err != nil {
			t.Fatal(err)
		}

		// Attempt 2 still fails to remove the source files.
		if _, err2 := impEXDEV.ImportEpisodeDownload(ctx, req); !errors.Is(err2, unlinkErr) {
			t.Fatalf("attempt 2: expected injected source cleanup failure, got %v", err2)
		}
		if !sourceKept(t, srcVideo) {
			t.Fatal("attempt 2: source video lost while its removal is failing")
		}

		// Attempt 3 cleans up both source files without another import.
		failUnlink = false
		res3, err3 := impEXDEV.ImportEpisodeDownload(ctx, req)
		if err3 != nil {
			t.Fatalf("attempt 3: expected retry after clearing unlink failure to succeed, got: %v", err3)
		}
		if !res3.AlreadyImported {
			t.Fatalf("attempt 3: expected AlreadyImported=true")
		}
		if _, serr := os.Lstat(srcVideo); !os.IsNotExist(serr) {
			t.Fatalf("attempt 3: expected moved source video removed, err=%v", serr)
		}
		if _, serr := os.Lstat(srcSub); !os.IsNotExist(serr) {
			t.Fatalf("attempt 3: expected moved source subtitle removed, err=%v", serr)
		}

		histAfter3, err := env.store.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: env.series.ID, Valid: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(histAfter3) != len(histAfter1) {
			t.Fatalf("expected no duplicate history rows across retries: before=%d after=%d", len(histAfter1), len(histAfter3))
		}

		// Recreate a new video at the same path and retry Attempt 4: completed cleanup must NOT replay!
		recreated := filepath.Join(downloadDir, stem+".mkv")
		generateTestVideo(t, recreated, 3, oldTime)
		recreatedBytes, err := os.ReadFile(recreated)
		if err != nil {
			t.Fatal(err)
		}
		res4, err4 := impEXDEV.ImportEpisodeDownload(ctx, req)
		if err4 != nil {
			t.Fatalf("attempt 4: expected completed retry to succeed, got: %v", err4)
		}
		if !res4.AlreadyImported {
			t.Fatalf("attempt 4: expected AlreadyImported=true")
		}
		gotRecreated, rerr := os.ReadFile(recreated)
		if rerr != nil || !bytes.Equal(gotRecreated, recreatedBytes) {
			t.Fatalf("attempt 4: recreated source file at reused path was deleted or modified: err=%v", rerr)
		}
	})

	t.Run("copy import retried with TransferModeMove preserves original source", func(t *testing.T) {
		env := setupTVTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		srcVideo := filepath.Join(env.downloadDir, "Severance.S01E02.1080p.WEB-DL.x264-COPYKEEP.mkv")
		generateTestVideo(t, srcVideo, 2, oldTime)

		imp := newTVTestImporter(env)
		if _, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:       env.series,
			Episodes:     env.episodes,
			SourcePath:   srcVideo,
			DownloadID:   "tv-copy-keep",
			SceneName:    "Severance.S01E02.1080p.WEB-DL.x264-COPYKEEP",
			Mode:         importer.TransferModeCopy,
			CanMoveFiles: false,
			Naming:       testTVNamingConfig(),
		}); err != nil {
			t.Fatalf("initial copy import: %v", err)
		}

		resRetry, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:       env.series,
			Episodes:     env.episodes,
			SourcePath:   srcVideo,
			DownloadID:   "tv-copy-keep",
			SceneName:    "Severance.S01E02.1080p.WEB-DL.x264-COPYKEEP",
			Mode:         importer.TransferModeMove,
			CanMoveFiles: true,
			Naming:       testTVNamingConfig(),
		})
		if err != nil {
			t.Fatalf("retry with Move mode failed: %v", err)
		}
		if !resRetry.AlreadyImported {
			t.Fatalf("expected AlreadyImported=true")
		}
		if _, serr := os.Lstat(srcVideo); serr != nil {
			t.Fatalf("copied episode source must not be deleted on Move retry: %v", serr)
		}
	})
}

func TestEpisodeImportRejectsSymlinkAtIndexedDestination(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTVTestImporter(env)

	srcE1 := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-SYME1.mkv")
	srcE2 := filepath.Join(env.downloadDir, "Severance.S01E02.1080p.WEB-DL.x264-SYME2.mkv")
	generateTestVideo(t, srcE1, 2, oldTime)
	generateTestVideo(t, srcE2, 3, oldTime)

	resE1, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcE1,
		DownloadID: "tv-sym-e1-old",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SYME1",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("import E1: %v", err)
	}
	resE2, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcE2,
		DownloadID: "tv-sym-e2",
		SceneName:  "Severance.S01E02.1080p.WEB-DL.x264-SYME2",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("import E2: %v", err)
	}

	destE1 := resE1.ImportedFiles[0].DestinationPath
	destE2 := resE2.ImportedFiles[0].DestinationPath
	e2Bytes, err := os.ReadFile(destE2)
	if err != nil {
		t.Fatal(err)
	}

	// Replace indexed E1 destination with an in-series symlink pointing to E2.
	if err := os.Remove(destE1); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(destE2, destE1); err != nil {
		t.Fatal(err)
	}

	srcE1New := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-SYME1NEW.mkv")
	generateTestVideo(t, srcE1New, 4, oldTime)
	_, err = imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: srcE1New,
		DownloadID: "tv-sym-e1-new",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SYME1NEW",
		Naming:     testTVNamingConfig(),
	})
	if !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal for symlink episode destination, got: %v", err)
	}

	gotE2, rerr := os.ReadFile(destE2)
	if rerr != nil || !bytes.Equal(gotE2, e2Bytes) {
		t.Fatalf("symlink target E2 was modified: err=%v equal=%v", rerr, bytes.Equal(gotE2, e2Bytes))
	}
	if info, lerr := os.Lstat(destE1); lerr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected E1 destination symlink left untouched, info=%v err=%v", info, lerr)
	}
	entries, err := os.ReadDir(filepath.Dir(destE1))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), importer.BackupFileSuffix) {
			t.Fatalf("unexpected backup file %q created for symlink destination", entry.Name())
		}
	}
}

func TestEpisodeRescanPreservesRelativePathFallbackForDotStoredPath(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTVTestImporter(env)

	src := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-DOTPATH.mkv")
	generateTestVideo(t, src, 2, oldTime)
	res, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: src,
		DownloadID: "tv-dot-path",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-DOTPATH",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	efID := res.ImportedFiles[0].EpisodeFile.ID

	// Set path = "." while keeping a valid relative_path.
	if _, err := env.store.WriterDB().ExecContext(ctx,
		`UPDATE episode_files SET path = '.' WHERE id = ?`,
		efID,
	); err != nil {
		t.Fatalf("update episode_files path to dot: %v", err)
	}

	rescanRes, err := imp.RescanSeries(ctx, env.series)
	if err != nil {
		t.Fatalf("RescanSeries failed: %v", err)
	}
	if rescanRes.Removed != 0 || rescanRes.Added != 0 {
		t.Fatalf("expected dot stored path to fall back to relative_path cleanly, got %+v", rescanRes)
	}
	if _, err := env.store.ReadQueries().GetEpisodeFile(ctx, efID); err != nil {
		t.Fatalf("expected episode_files row %d preserved after rescan, err=%v", efID, err)
	}
	epRow, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !epRow.EpisodeFileID.Valid || epRow.EpisodeFileID.Int64 != efID {
		t.Fatalf("expected episode link preserved to %d, got %+v", efID, epRow.EpisodeFileID)
	}
}

func TestImportEpisodeMoveRecoveryWithSampleOnlyPreservesSkippedFiles(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	dlDir := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-SAMPLEONLY")
	featureSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-SAMPLEONLY.mkv")
	sampleSrc := filepath.Join(dlDir, "Severance.S01E01.Sample.mkv")
	generateTestVideo(t, featureSrc, 3, oldTime)
	generateTestVideo(t, sampleSrc, 1, oldTime)

	imp := newTVTestImporter(env)
	req := importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   dlDir,
		DownloadID:   "tv-move-sample-only-1",
		SceneName:    "Severance.S01E01.1080p.WEB-DL.x264-SAMPLEONLY",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	}
	res1, err := imp.ImportEpisodeDownload(ctx, req)
	if err != nil {
		t.Fatalf("initial move import failed: %v", err)
	}
	if len(res1.ImportedFiles) != 1 || len(res1.SkippedFiles) != 1 {
		t.Fatalf("expected 1 imported + 1 skipped sample on first run, got imported=%d skipped=%d", len(res1.ImportedFiles), len(res1.SkippedFiles))
	}
	if _, serr := os.Lstat(featureSrc); !os.IsNotExist(serr) {
		t.Fatalf("expected feature video moved out of dlDir, err=%v", serr)
	}
	if _, serr := os.Stat(sampleSrc); serr != nil {
		t.Fatalf("expected sample video still present in dlDir: %v", serr)
	}

	// Retry when only the sample video remains (scanDownloadMedia returns ErrSampleOnly).
	res2, err := imp.ImportEpisodeDownload(ctx, req)
	if err != nil {
		t.Fatalf("retry with sample-only remaining should recover cleanly, got: %v", err)
	}
	if !res2.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on sample-only retry")
	}
	if len(res2.ImportedFiles) != 1 {
		t.Fatalf("expected 1 resolved imported file on sample-only retry, got %d", len(res2.ImportedFiles))
	}
	if len(res2.SkippedFiles) != 1 {
		t.Fatalf("expected skipped sample preserved in result, got %+v", res2.SkippedFiles)
	}
}

func TestImportEpisodeMoveRecoveryPartialAndUnparsedPacks(t *testing.T) {
	requireFFmpeg(t)

	cases := []struct {
		name      string
		dirName   string
		sceneName string
	}{
		{
			name:      "partial_season_pack_with_unaired_ep3",
			dirName:   "Severance.S01.1080p.WEB-DL-PARTIAL",
			sceneName: "Severance.S01.1080p.WEB-DL-PARTIAL",
		},
		{
			name:      "unparsed_pack_folder",
			dirName:   "Severance.Complete.Collection",
			sceneName: "Severance.Complete.Collection",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := setupTVTestEnv(t)
			oldTime := env.now.Add(-1 * time.Minute)

			packDir := filepath.Join(env.downloadDir, tc.dirName)
			ep1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-PACK.mkv")
			ep2Src := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-PACK.mkv")
			generateTestVideo(t, ep1Src, 3, oldTime)
			generateTestVideo(t, ep2Src, 3, oldTime)

			imp := newTVTestImporter(env)
			req := importer.ImportEpisodeRequest{
				Series:       env.series,
				Episodes:     env.episodes, // includes E03 which is not in the pack
				SourcePath:   packDir,
				DownloadID:   "tv-move-pack-" + tc.name,
				SceneName:    tc.sceneName,
				Mode:         importer.TransferModeMove,
				CanMoveFiles: true,
				Naming:       testTVNamingConfig(),
			}
			res1, err := imp.ImportEpisodeDownload(ctx, req)
			if err != nil {
				t.Fatalf("initial move pack import failed: %v", err)
			}
			if len(res1.ImportedFiles) != 2 {
				t.Fatalf("expected 2 imported files, got %d", len(res1.ImportedFiles))
			}

			// Pack dir is now empty (ErrNoVideoFiles); move-mode retry must reconcile from importedEpisodeIDs.
			res2, err := imp.ImportEpisodeDownload(ctx, req)
			if err != nil {
				t.Fatalf("move-mode empty pack retry failed: %v", err)
			}
			if !res2.AlreadyImported {
				t.Fatalf("expected AlreadyImported=true on move-mode pack retry")
			}
			if len(res2.ImportedFiles) != 2 {
				t.Fatalf("expected 2 resolved imported files on retry, got %d", len(res2.ImportedFiles))
			}
		})
	}
}

func TestImportEpisodeTwoEpisodeMovePackReconcilesMovedEp1OnRetry(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	packDir := filepath.Join(env.downloadDir, "Severance.S01.1080p.WEB-DL-TWOPACK")
	ep1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-TWOPACK.mkv")
	ep1Sub := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-TWOPACK.en.srt")
	ep2Src := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-TWOPACK.mkv")
	generateTestVideo(t, ep1Src, 3, oldTime)
	generateTestVideo(t, ep2Src, 3, oldTime)
	if err := os.WriteFile(ep1Sub, []byte("1\n00:00:01,000 --> 00:00:02,000\nEp1 sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ep1Sub, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Fail only ep1's subtitle unlink after its video has moved.
	unlinkErr := errors.New("injected ep1 subtitle unlink failure")
	blockUnlink := true
	imp := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Base(oldpath) == filepath.Base(ep1Sub) {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			},
			Remove: func(path string) error {
				if blockUnlink && filepath.Base(path) == filepath.Base(ep1Sub) {
					return unlinkErr
				}
				return os.Remove(path)
			},
		}
	})

	req := importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   packDir,
		DownloadID:   "tv-two-pack-reconcile",
		SceneName:    "Severance.S01.1080p.WEB-DL-TWOPACK",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	}
	_, err1 := imp.ImportEpisodeDownload(ctx, req)
	if !errors.Is(err1, unlinkErr) {
		t.Fatalf("expected injected ep1 subtitle unlink error, got %v", err1)
	}
	if _, serr := os.Lstat(ep1Src); !os.IsNotExist(serr) {
		t.Fatalf("expected ep1.mkv already moved out of packDir, err=%v", serr)
	}
	if _, serr := os.Lstat(ep1Sub); serr != nil {
		t.Fatalf("expected ep1.en.srt still pending cleanup in packDir: %v", serr)
	}
	if _, serr := os.Lstat(ep2Src); serr != nil {
		t.Fatalf("expected ep2.mkv still remaining in packDir: %v", serr)
	}

	// Retry: scan sees only ep2.mkv, yet ep1's pending
	// sidecar cleanup must be retired and BOTH ep1 (AlreadyImported=true) and ep2
	// (AlreadyImported=false) must be reported once.
	blockUnlink = false
	res2, err2 := imp.ImportEpisodeDownload(ctx, req)
	if err2 != nil {
		t.Fatalf("retry failed: %v", err2)
	}
	if res2.AlreadyImported {
		t.Fatalf("expected top-level AlreadyImported=false because ep2 was newly imported")
	}
	if _, serr := os.Lstat(ep1Sub); !os.IsNotExist(serr) {
		t.Fatalf("expected pending ep1.en.srt cleaned up on retry, err=%v", serr)
	}
	if _, serr := os.Lstat(ep2Src); !os.IsNotExist(serr) {
		t.Fatalf("expected ep2.mkv moved on retry, err=%v", serr)
	}
	if len(res2.ImportedFiles) != 2 {
		t.Fatalf("expected 2 reported imported files (ep1 reconciled + ep2 newly imported), got %d: %+v", len(res2.ImportedFiles), res2.ImportedFiles)
	}
	seenEp := make(map[int]bool)
	for _, f := range res2.ImportedFiles {
		for _, ep := range f.Episodes {
			if seenEp[ep.EpisodeNumber] {
				t.Fatalf("duplicate report for episode %d in %+v", ep.EpisodeNumber, res2.ImportedFiles)
			}
			seenEp[ep.EpisodeNumber] = true
			if ep.EpisodeNumber == 1 && !f.AlreadyImported {
				t.Fatalf("expected ep1 reported with AlreadyImported=true")
			}
			if ep.EpisodeNumber == 2 && f.AlreadyImported {
				t.Fatalf("expected ep2 reported with AlreadyImported=false")
			}
		}
	}
	if !seenEp[1] || !seenEp[2] {
		t.Fatalf("expected both ep1 and ep2 reported, got %v", seenEp)
	}
}

func TestImportEpisodeManualScanEXDEVMoveRetryAfterSourceIsGone(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	manualDir := filepath.Join(env.downloadDir, "manual-exdev-tv")
	src := filepath.Join(manualDir, "Severance.S01E01.1080p.WEB-DL.x264-MANUALTV.mkv")
	generateTestVideo(t, src, 3, oldTime)

	unlinkErr := errors.New("injected episode source unlink failure")
	imp := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Base(oldpath) == filepath.Base(src) {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			},
			Remove: func(name string) error {
				if filepath.Base(name) == filepath.Base(src) {
					return unlinkErr
				}
				return os.Remove(name)
			},
		}
		cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), func(op, from, _ string) error {
			if op == "remove" && filepath.Base(from) == filepath.Base(src) {
				return unlinkErr
			}
			return nil
		})
	})

	req := importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   src,
		DownloadID:   "", // manual scan
		SceneName:    "Severance.S01E01.1080p.WEB-DL.x264-MANUALTV",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	}
	_, err1 := imp.ImportEpisodeDownload(ctx, req)
	if !errors.Is(err1, unlinkErr) {
		t.Fatalf("expected injected manual move source unlink failure, got %v", err1)
	}
	if !sourceKept(t, src) {
		t.Fatal("source video lost while its removal is failing")
	}
	efRowsBefore, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRowsBefore) != 1 {
		t.Fatalf("expected 1 committed episode_file before retry, got %d", len(efRowsBefore))
	}
	origRowID := efRowsBefore[0].ID
	histBefore, err := env.store.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: env.series.ID, Valid: true})
	if err != nil {
		t.Fatal(err)
	}

	// The retry finishes the removal, then finds the source gone.
	res2, err2 := newTVTestImporter(env).ImportEpisodeDownload(ctx, req)
	if err2 != nil {
		t.Fatalf("manual EXDEV retry failed: %v", err2)
	}
	if !res2.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on manual pending-cleanup retry")
	}
	if len(res2.ImportedFiles) != 1 || res2.ImportedFiles[0].EpisodeFile.ID != origRowID {
		t.Fatalf("expected retry to return original episode_file ID %d, got %+v", origRowID, res2.ImportedFiles)
	}
	if _, serr := os.Lstat(src); !os.IsNotExist(serr) {
		t.Fatalf("expected source video removed after manual retry, err=%v", serr)
	}
	efRows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 1 || efRows[0].ID != origRowID {
		t.Fatalf("expected original episode_file row ID %d preserved (no duplicate re-import), got %+v", origRowID, efRows)
	}
	histAfter, err := env.store.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: env.series.ID, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(histAfter) != len(histBefore) {
		t.Fatalf("expected history count unchanged on manual retry (%d -> %d)", len(histBefore), len(histAfter))
	}
	key := "importer:pending_cleanup:series:" + itoa(int(env.series.ID))
	if _, err := env.store.ReadQueries().GetSetting(ctx, key); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty manual retry did not retire source cleanup: %v", err)
	}
}

func TestImportEpisodeInitialDisposalConfinedToSeriesDir(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	siblingSeriesDir := filepath.Join(env.series.RootFolderPath, "Sibling Series")
	if err := os.MkdirAll(siblingSeriesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(siblingSeriesDir, "Sibling.S01E01.mkv")
	if err := os.WriteFile(siblingFile, []byte("sibling-series-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Insert a malicious relative-only episode_files row escaping seriesDir into siblingSeriesDir.
	efRow, err := env.store.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      env.series.ID,
		SeasonNumber:  1,
		RelativePath:  filepath.Join("..", "Sibling Series", "Sibling.S01E01.mkv"),
		Path:          "",
		Size:          20,
		DateAdded:     env.now.Format(time.RFC3339Nano),
		QualityJson:   `{"quality":{"id":4,"name":"HDTV-720p","source":"tv","resolution":720},"revision":{"version":1,"real":0}}`,
		LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}
	if err := env.store.WriteQueries().SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: efRow.ID, Valid: true},
		ID:            env.episodes[0].ID,
	}); err != nil {
		t.Fatalf("SetEpisodeFileID: %v", err)
	}

	src := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-TVCONFINED.mkv")
	generateTestVideo(t, src, 3, oldTime)

	imp := newTVTestImporter(env)
	_, err = imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: src,
		DownloadID: "tv-confined-disposal",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-TVCONFINED",
		Naming:     testTVNamingConfig(),
	})
	if err == nil || !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal rejecting escaping episode relative_path, got: %v", err)
	}

	got, rerr := os.ReadFile(siblingFile)
	if rerr != nil {
		t.Fatalf("sibling series episode file was deleted or recycled via escaping relative_path: %v", rerr)
	}
	if string(got) != "sibling-series-bytes" {
		t.Fatalf("sibling series file content altered: %q", string(got))
	}
	efRows, ferr := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if ferr != nil {
		t.Fatal(ferr)
	}
	if len(efRows) != 1 || efRows[0].ID != efRow.ID {
		t.Fatalf("expected original episode_file row %d preserved on confinement rejection, got %+v", efRow.ID, efRows)
	}
}

func TestImportEpisodeMovePreTransferIdentityAndMissingSidecarDest(t *testing.T) {
	requireFFmpeg(t)

	t.Run("video_and_sidecar_replaced_before_unlink", func(t *testing.T) {
		ctx := context.Background()
		env := setupTVTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		dlDir := filepath.Join(env.downloadDir, "tv-replace-src")
		src := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-IDCHECK.mkv")
		subSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-IDCHECK.en.srt")
		generateTestVideo(t, src, 3, oldTime)
		if err := os.WriteFile(subSrc, []byte("1\n00:00:01,000 --> 00:00:02,000\nOrig sub\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(subSrc, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		videoReplacement := []byte("replaced-video-after-copy")
		subReplacement := []byte("replaced-sidecar-after-copy")
		videoReplaced := false
		subReplaced := false

		imp := newTVTestImporter(env, func(cfg *importer.Config) {
			cfg.TransferHooks = importer.TransferHooks{
				Rename: func(oldpath, newpath string) error {
					if filepath.Base(oldpath) == filepath.Base(src) || filepath.Base(oldpath) == filepath.Base(subSrc) {
						return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
					}
					if strings.HasSuffix(oldpath, importer.TempFileSuffix) && strings.HasSuffix(newpath, ".srt") && !subReplaced {
						subReplaced = true
						if err := os.Rename(oldpath, newpath); err != nil {
							return err
						}
						if err := os.Remove(subSrc); err != nil {
							return err
						}
						return os.WriteFile(subSrc, subReplacement, 0o644)
					}
					return os.Rename(oldpath, newpath)
				},
			}
			// The source is replaced just before the journal parks it to
			// remove it.
			cfg.FS = hookfs.CrossDevice(mustEvalPath(t, dlDir), func(op, from, to string) error {
				if op == "rename" && filepath.Base(from) == filepath.Base(src) && strings.Contains(to, fsjournal.HoldDirPrefix) && !videoReplaced {
					videoReplaced = true
					if err := os.Remove(from); err != nil {
						return err
					}
					return os.WriteFile(from, videoReplacement, 0o644)
				}
				return nil
			})
		})

		_, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:       env.series,
			Episodes:     env.episodes,
			SourcePath:   dlDir,
			DownloadID:   "tv-move-pre-id-check",
			SceneName:    "Severance.S01E01.1080p.WEB-DL.x264-IDCHECK",
			Mode:         importer.TransferModeMove,
			CanMoveFiles: true,
			Naming:       testTVNamingConfig(),
		})
		if err != nil {
			t.Fatalf("ImportEpisodeDownload failed: %v", err)
		}
		if !videoReplaced || !subReplaced {
			t.Fatalf("expected both video and sidecar hooks to fire, got video=%v sub=%v", videoReplaced, subReplaced)
		}
		gotVideo, verr := os.ReadFile(src)
		if verr != nil || !bytes.Equal(gotVideo, videoReplacement) {
			t.Fatalf("expected video replacement to survive, err=%v got=%q", verr, string(gotVideo))
		}
		gotSub, serr := os.ReadFile(subSrc)
		if serr != nil || !bytes.Equal(gotSub, subReplacement) {
			t.Fatalf("expected sidecar replacement to survive, err=%v got=%q", serr, string(gotSub))
		}
	})

	t.Run("missing_sidecar_dest_refuses_source_delete", func(t *testing.T) {
		ctx := context.Background()
		env := setupTVTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		dlDir := filepath.Join(env.downloadDir, "tv-missing-sidecar-dest")
		src := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-SUBDEST.mkv")
		subSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-SUBDEST.en.srt")
		subBytes := []byte("1\n00:00:01,000 --> 00:00:02,000\nSurvive!\n")
		generateTestVideo(t, src, 3, oldTime)
		if err := os.WriteFile(subSrc, subBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(subSrc, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		unlinkErr := errors.New("injected subtitle unlink failure")
		blockUnlink := true
		var capturedSubDest string
		imp := newTVTestImporter(env, func(cfg *importer.Config) {
			cfg.TransferHooks = importer.TransferHooks{
				Rename: func(oldpath, newpath string) error {
					if filepath.Base(oldpath) == filepath.Base(subSrc) {
						return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
					}
					if strings.HasSuffix(oldpath, importer.TempFileSuffix) && strings.HasSuffix(newpath, ".srt") {
						capturedSubDest = newpath
					}
					return os.Rename(oldpath, newpath)
				},
				Remove: func(path string) error {
					if blockUnlink && filepath.Base(path) == filepath.Base(subSrc) {
						return unlinkErr
					}
					return os.Remove(path)
				},
			}
		})

		req := importer.ImportEpisodeRequest{
			Series:       env.series,
			Episodes:     env.episodes,
			SourcePath:   dlDir,
			DownloadID:   "tv-missing-sub-dest-1",
			SceneName:    "Severance.S01E01.1080p.WEB-DL.x264-SUBDEST",
			Mode:         importer.TransferModeMove,
			CanMoveFiles: true,
			Naming:       testTVNamingConfig(),
		}
		_, err1 := imp.ImportEpisodeDownload(ctx, req)
		if !errors.Is(err1, unlinkErr) {
			t.Fatalf("expected injected subtitle unlink error, got %v", err1)
		}
		if capturedSubDest == "" {
			t.Fatalf("expected sidecar destination path captured")
		}
		// Delete the library sidecar destination before retrying.
		if err := os.Remove(capturedSubDest); err != nil {
			t.Fatalf("remove library sidecarDest: %v", err)
		}
		blockUnlink = false

		_, errRetry := imp.ImportEpisodeDownload(ctx, req)
		if !errors.Is(errRetry, os.ErrNotExist) {
			t.Fatalf("expected missing library sidecar destination error, got %v", errRetry)
		}
		gotSub, serr := os.ReadFile(subSrc)
		if serr != nil || !bytes.Equal(gotSub, subBytes) {
			t.Fatalf("expected source sidecar to survive when library sidecar is missing, err=%v got=%q", serr, string(gotSub))
		}
	})
}

func TestImportEpisodeSidecarStageBeforeReplaceAndRejectNonRegularDest(t *testing.T) {
	requireFFmpeg(t)

	t.Run("reject_non_regular_sidecar_dest", func(t *testing.T) {
		ctx := context.Background()
		env := setupTVTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		dlDir := filepath.Join(env.downloadDir, "tv-nonreg-sub")
		src := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-NONREG.mkv")
		subSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-NONREG.en.srt")
		generateTestVideo(t, src, 3, oldTime)
		if err := os.WriteFile(subSrc, []byte("sub"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(subSrc, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		// Pre-create a directory at the expected sidecar destination path.
		seasonDir := filepath.Join(env.series.Path, "Season 01")
		badSidecarDestDir := filepath.Join(seasonDir, "Severance - S01E01 - Good News About Hell WEBDL-1080p.en.srt")
		if err := os.MkdirAll(badSidecarDestDir, 0o755); err != nil {
			t.Fatal(err)
		}

		imp := newTVTestImporter(env)
		_, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: dlDir,
			DownloadID: "tv-nonreg-sub-1",
			SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-NONREG",
			Naming:     testTVNamingConfig(),
		})
		if err == nil {
			t.Fatalf("expected error when sidecar destination is a directory")
		}
		info, serr := os.Lstat(badSidecarDestDir)
		if serr != nil || !info.IsDir() {
			t.Fatalf("expected directory at sidecar destination left intact, info=%v err=%v", info, serr)
		}
	})

	testReplacement := func(t *testing.T, mode importer.TransferMode, failPromotion bool) {
		t.Helper()
		ctx := context.Background()
		env := setupTVTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		// Step 1: Initial import with original sidecar.
		dl1 := filepath.Join(env.downloadDir, "tv-stage-sub-1")
		src1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-SUB1.mkv")
		sub1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-SUB1.en.srt")
		origSub := []byte("1\n00:00:01,000 --> 00:00:02,000\nOriginal subtitle\n")
		generateTestVideo(t, src1, 3, oldTime)
		if err := os.WriteFile(sub1, origSub, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(sub1, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		imp := newTVTestImporter(env)
		res1, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: dl1,
			DownloadID: "tv-stage-sub-1",
			SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SUB1",
			Naming:     testTVNamingConfig(),
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}
		destStem := strings.TrimSuffix(res1.ImportedFiles[0].DestinationPath, filepath.Ext(res1.ImportedFiles[0].DestinationPath))
		sidecarDest := destStem + ".en.srt"
		if got, err := os.ReadFile(sidecarDest); err != nil || !bytes.Equal(got, origSub) {
			t.Fatalf("expected initial sidecar at %q, err=%v", sidecarDest, err)
		}

		// Step 2: Same-path upgrade with an updated sidecar.
		dl2 := filepath.Join(env.downloadDir, "tv-stage-sub-2")
		src2 := filepath.Join(dl2, "Severance.S01E01.1080p.WEB-DL.x264-SUB2.mkv")
		sub2 := filepath.Join(dl2, "Severance.S01E01.1080p.WEB-DL.x264-SUB2.en.srt")
		generateTestVideo(t, src2, 4, oldTime)
		if err := os.WriteFile(sub2, []byte("updated-subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(sub2, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		promotionErr := errors.New("simulated sidecar promotion failure")
		upgradeImporter := newTVTestImporter(env, func(cfg *importer.Config) {
			if failPromotion {
				cfg.TransferHooks.RenameNoReplace = func(oldpath, newpath string) error {
					if filepath.Base(newpath) == filepath.Base(sidecarDest) && !strings.HasSuffix(oldpath, importer.BackupFileSuffix) {
						return promotionErr
					}
					return errors.ErrUnsupported
				}
			} else {
				cfg.TransferHooks.Link = func(string, string) error { return syscall.EOPNOTSUPP }
			}
		})

		_, err = upgradeImporter.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: dl2,
			DownloadID: "tv-stage-sub-2",
			SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SUB2",
			Mode:       mode,
			Naming:     testTVNamingConfig(),
		})
		want := "updated-subtitle"
		if failPromotion {
			if !errors.Is(err, promotionErr) {
				t.Fatalf("expected injected promotion failure, got %v", err)
			}
			want = string(origSub)
		} else if err != nil {
			t.Fatalf("replace subtitle without hard links: %v", err)
		}
		if got, err := os.ReadFile(sidecarDest); err != nil || string(got) != want {
			t.Fatalf("library subtitle = %q, want %q: %v", got, want, err)
		}
		if mode == importer.TransferModeMove && !failPromotion {
			if _, err := os.Lstat(sub2); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected moved subtitle source to be removed: %v", err)
			}
		} else if got, err := os.ReadFile(sub2); err != nil || string(got) != "updated-subtitle" {
			t.Fatalf("expected source subtitle preserved, got %q, err=%v", got, err)
		}
	}
	t.Run("restore_existing_sidecar_on_promotion_failure", func(t *testing.T) { testReplacement(t, importer.TransferModeCopy, true) })
	for _, mode := range []importer.TransferMode{importer.TransferModeCopy, importer.TransferModeMove} {
		t.Run(string(mode)+"_replaces_sidecar_without_hard_links", func(t *testing.T) { testReplacement(t, mode, false) })
	}
}

type funcProber func(ctx context.Context, path string) (*domain.MediaInfo, error)

func (f funcProber) Probe(ctx context.Context, path string) (*domain.MediaInfo, error) {
	return f(ctx, path)
}

func TestEpisodeImportMidWalkENOENTNotTreatedAsMissingSource(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Import S01E01 under downloadID so history has an import record for this download.
	packDir := filepath.Join(env.downloadDir, "severance-midwalk-enoent")
	ep1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-WALK.mkv")
	generateTestVideo(t, ep1Src, 2, oldTime)

	imp := newTVTestImporter(env)
	if _, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   packDir,
		DownloadID:   "tv-midwalk-enoent",
		SceneName:    "Severance.S01.1080p.WEB-DL.x264-WALK",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	}); err != nil {
		t.Fatalf("initial import: %v", err)
	}

	// Step 2: Place S01E02 and S01E03 inside packDir and remove S01E03 mid-scan while probing S01E02
	// so scanDownloadMedia encounters a real non-root os.ErrNotExist error.
	ep2Src := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-WALK.mkv")
	ep3Src := filepath.Join(packDir, "Severance.S01E03.1080p.WEB-DL.x264-WALK.mkv")
	generateTestVideo(t, ep2Src, 2, oldTime)
	generateTestVideo(t, ep3Src, 2, oldTime)

	baseProber := mediainfo.NewFFProbe()
	removedMidScan := false
	midWalkProber := funcProber(func(ctx context.Context, path string) (*domain.MediaInfo, error) {
		if !removedMidScan && filepath.Base(path) == filepath.Base(ep2Src) {
			removedMidScan = true
			if err := os.Remove(ep3Src); err != nil {
				return nil, err
			}
			return baseProber.Probe(ctx, path)
		}
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return baseProber.Probe(ctx, path)
	})

	cfg := importer.DefaultConfig()
	cfg.HardlinkEnabled = true
	cfg.RecycleBinPath = env.recycleDir
	cfg.ReadinessAge = 10 * time.Second
	cfg.SampleMinDuration = 2 * time.Second
	cfg.AllowedDownloadDirs = []string{env.downloadDir}
	cfg.Clock = func() time.Time { return env.now }
	impMidWalk := importer.New(env.store, midWalkProber, nil, cfg)

	res, err := impMidWalk.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   packDir,
		DownloadID:   "tv-midwalk-enoent",
		SceneName:    "Severance.S01.1080p.WEB-DL.x264-WALK",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	})
	if !removedMidScan {
		t.Fatalf("expected mid-scan removal hook to trigger")
	}
	if err == nil {
		t.Fatalf("expected error on mid-walk ENOENT, got nil (result=%+v)", res)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected real os.ErrNotExist error, got: %v", err)
	}
	if errors.Is(err, importer.ErrSourceNotFound) {
		t.Fatalf("mid-walk ENOENT must NOT wrap ErrSourceNotFound, got: %v", err)
	}
	if res != nil && res.AlreadyImported {
		t.Fatalf("mid-walk ENOENT must NOT be misclassified as AlreadyImported")
	}
}

func TestManualEpisodePackRetryFinishesTheCommittedMemberAndImportsTheRest(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Seed S01E01 with a 720p episode file so upgrading S01E01 creates replaced cleanup.
	oldEp1Src := filepath.Join(env.downloadDir, "Severance.S01E01.720p.WEB-DL.x264-PACKOLD.mkv")
	generateTestVideo(t, oldEp1Src, 2, oldTime)
	imp := newTVTestImporter(env)
	resOld, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: oldEp1Src,
		DownloadID: "",
		SceneName:  "Severance.S01E01.720p.WEB-DL.x264-PACKOLD",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("seed 720p S01E01: %v", err)
	}
	oldEp1Dest := resOld.ImportedFiles[0].DestinationPath

	// Step 2: Create a manual pack directory containing 1080p S01E01 + S01E02.
	// The first run moves and commits S01E01, then fails recycling oldEp1Dest
	// before S01E02 is processed, leaving that removal unfinished.
	packDir := filepath.Join(env.downloadDir, "manual-pack-absent")
	ep1Src := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-PACKNEW.mkv")
	ep2Src := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-PACKNEW.mkv")
	generateTestVideo(t, ep1Src, 3, oldTime)
	generateTestVideo(t, ep2Src, 3, oldTime)

	removeErr := errors.New("injected recycle failure")
	impBad := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = hookfs.New(func(op, from, to string) error {
			if op == "rename" && filepath.Base(from) == filepath.Base(oldEp1Dest) && !strings.Contains(to, fsjournal.HoldDirPrefix) {
				return removeErr
			}
			return nil
		})
	})
	_, err1 := impBad.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   packDir,
		DownloadID:   "", // manual scan
		SceneName:    "Severance.S01.1080p.WEB-DL.x264-PACKNEW",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	})
	if !errors.Is(err1, removeErr) {
		t.Fatalf("expected removal failure on S01E01 old 720p file, got %v", err1)
	}
	if _, serr := os.Lstat(ep2Src); serr != nil {
		t.Fatalf("expected S01E02 still present in packDir: %v", serr)
	}
	if !sourceKept(t, oldEp1Dest) {
		t.Fatal("old 720p S01E01 lost while its removal is failing")
	}

	// Step 3: Retry the manual pack scan. The unfinished removal of
	// S01E01's old file finishes and S01E02 imports.
	res2, err2 := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   packDir,
		DownloadID:   "", // manual scan
		SceneName:    "Severance.S01.1080p.WEB-DL.x264-PACKNEW",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	})
	if err2 != nil {
		t.Fatalf("manual pack retry failed: %v", err2)
	}
	if sourceKept(t, oldEp1Dest) {
		t.Fatal("expected S01E01 old 720p file removed on manual pack retry")
	}
	if _, serr := os.Lstat(ep1Src); !os.IsNotExist(serr) {
		t.Fatalf("expected S01E01 moved out of packDir, err=%v", serr)
	}
	if _, serr := os.Lstat(ep2Src); !os.IsNotExist(serr) {
		t.Fatalf("expected S01E02 moved on manual pack retry, err=%v", serr)
	}
	efRows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 2 {
		t.Fatalf("expected 2 committed episode_files (S01E01 + S01E02), got %d (res2=%+v)", len(efRows), res2)
	}
	if pending, err := importer.SeriesCleanupPending(ctx, env.store, env.series.ID); err != nil || pending {
		t.Fatalf("cleanup still pending after the retry: %v %v", pending, err)
	}
}

func TestEpisodeImportRecoversInterruptedSubtitleReplacement(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()

	t.Run("recovers missing subtitle from telecine backup on rescan", func(t *testing.T) {
		env := setupTVTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		dl1 := filepath.Join(env.downloadDir, "tv-sub-rec-1")
		src1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-SUBREC.mkv")
		sub1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-SUBREC.en.srt")
		generateTestVideo(t, src1, 2, oldTime)
		origSub := []byte("1\n00:00:01,000 --> 00:00:02,000\nOriginal sub\n")
		if err := os.WriteFile(sub1, origSub, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(sub1, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		imp := newTVTestImporter(env)
		res1, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: dl1,
			DownloadID: "tv-sub-rec-1",
			SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SUBREC",
			Naming:     testTVNamingConfig(),
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}
		destPath := res1.ImportedFiles[0].DestinationPath
		subDest := strings.TrimSuffix(destPath, filepath.Ext(destPath)) + ".en.srt"
		subBak := subDest + importer.BackupFileSuffix

		// Simulate crash right after backing up subDest (before promoting replacement).
		if err := os.Rename(subDest, subBak); err != nil {
			t.Fatalf("simulate interrupted subtitle backup: %v", err)
		}

		if _, err := imp.RescanSeries(ctx, env.series); err != nil {
			t.Fatalf("RescanSeries: %v", err)
		}
		got, rerr := os.ReadFile(subDest)
		if rerr != nil || !bytes.Equal(got, origSub) {
			t.Fatalf("expected RescanSeries to restore subtitle from backup, got=%q err=%v", string(got), rerr)
		}
		if _, serr := os.Lstat(subBak); !os.IsNotExist(serr) {
			t.Fatalf("expected backup removed after restore, err=%v", serr)
		}
	})

	t.Run("reconciles leftover subtitle backup during next subtitle replacement", func(t *testing.T) {
		env := setupTVTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		dl1 := filepath.Join(env.downloadDir, "tv-sub-rec-2a")
		src1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-SUBREC2.mkv")
		sub1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-SUBREC2.en.srt")
		generateTestVideo(t, src1, 2, oldTime)
		if err := os.WriteFile(sub1, []byte("v1-sub"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(sub1, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		imp := newTVTestImporter(env)
		res1, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: dl1,
			DownloadID: "tv-sub-rec-2a",
			SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SUBREC2",
			Naming:     testTVNamingConfig(),
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}
		destPath := res1.ImportedFiles[0].DestinationPath
		subDest := strings.TrimSuffix(destPath, filepath.Ext(destPath)) + ".en.srt"
		leftoverBak := subDest + importer.BackupFileSuffix
		if err := os.WriteFile(leftoverBak, []byte("stale-backup"), 0o644); err != nil {
			t.Fatal(err)
		}

		dl2 := filepath.Join(env.downloadDir, "tv-sub-rec-2b")
		src2 := filepath.Join(dl2, "Severance.S01E01.1080p.WEB-DL.x264-SUBREC2B.mkv")
		sub2 := filepath.Join(dl2, "Severance.S01E01.1080p.WEB-DL.x264-SUBREC2B.en.srt")
		generateTestVideo(t, src2, 3, oldTime)
		newSub := []byte("v2-sub-updated")
		if err := os.WriteFile(sub2, newSub, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(sub2, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		if _, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:     env.series,
			Episodes:   env.episodes,
			SourcePath: dl2,
			DownloadID: "tv-sub-rec-2b",
			SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SUBREC2B",
			Naming:     testTVNamingConfig(),
		}); err != nil {
			t.Fatalf("upgrade with leftover subtitle backup failed: %v", err)
		}
		got, rerr := os.ReadFile(subDest)
		if rerr != nil || !bytes.Equal(got, newSub) {
			t.Fatalf("expected updated subtitle %q, got %q err=%v", string(newSub), string(got), rerr)
		}
		if _, serr := os.Lstat(leftoverBak); !os.IsNotExist(serr) {
			t.Fatalf("expected leftover subtitle backup disposed, err=%v", serr)
		}
	})
}

func TestEpisodeImportJournalsFailedSubtitleBackupRemovalWithoutRecycleBin(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Initial import with subtitle.
	dl1 := filepath.Join(env.downloadDir, "tv-sub-jnl-1")
	src1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-SUBJNL1.mkv")
	sub1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-SUBJNL1.en.srt")
	generateTestVideo(t, src1, 2, oldTime)
	if err := os.WriteFile(sub1, []byte("sub-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sub1, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	impNoRecycle := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
	})
	res1, err := impNoRecycle.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: dl1,
		DownloadID: "tv-sub-jnl-1",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SUBJNL1",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	destPath := res1.ImportedFiles[0].DestinationPath
	subDest := strings.TrimSuffix(destPath, filepath.Ext(destPath)) + ".en.srt"

	// Step 2: Same-path upgrade with updated subtitle, RecycleBinPath == "", and Remove failing on the subtitle backup.
	dl2 := filepath.Join(env.downloadDir, "tv-sub-jnl-2")
	src2 := filepath.Join(dl2, "Severance.S01E01.1080p.WEB-DL.x264-SUBJNL2.mkv")
	sub2 := filepath.Join(dl2, "Severance.S01E01.1080p.WEB-DL.x264-SUBJNL2.en.srt")
	generateTestVideo(t, src2, 3, oldTime)
	if err := os.WriteFile(sub2, []byte("sub-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sub2, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	var failedBakPath string
	impFailRemove := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
		cfg.TransferHooks = importer.TransferHooks{
			Remove: func(name string) error {
				if strings.Contains(filepath.Base(name), ".en.srt") && strings.HasSuffix(name, importer.BackupFileSuffix) {
					failedBakPath = name
					return &os.PathError{Op: "remove", Path: name, Err: os.ErrPermission}
				}
				return os.Remove(name)
			},
		}
	})

	_, err2 := impFailRemove.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: dl2,
		DownloadID: "tv-sub-jnl-2",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SUBJNL2",
		Naming:     testTVNamingConfig(),
	})
	if err2 == nil || !errors.Is(err2, os.ErrPermission) {
		t.Fatalf("expected permission error removing subtitle backup, got: %v", err2)
	}
	if failedBakPath == "" {
		t.Fatalf("expected subtitle backup removal hook to trigger")
	}
	if _, serr := os.Lstat(failedBakPath); serr != nil {
		t.Fatalf("expected failed subtitle backup %q still on disk before retry: %v", failedBakPath, serr)
	}

	// Journal MUST record the failed subtitle backup cleanup even when RecycleBinPath is empty.
	key := "importer:pending_cleanup:series:" + itoa(int(env.series.ID))
	rowBefore, qerr := env.store.ReadQueries().GetSetting(ctx, key)
	if qerr != nil || !strings.Contains(rowBefore.ValueJson, filepath.Base(failedBakPath)) {
		t.Fatalf("expected failed subtitle backup journaled in %q, got row=%+v err=%v", key, rowBefore, qerr)
	}

	// Step 3: Retry without the failing remove hook -> removes backup and retires journal.
	res3, err3 := impNoRecycle.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: dl2,
		DownloadID: "tv-sub-jnl-2",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-SUBJNL2",
		Naming:     testTVNamingConfig(),
	})
	if err3 != nil {
		t.Fatalf("retry after subtitle backup removal failure failed: %v", err3)
	}
	if !res3.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on retry")
	}
	if _, serr := os.Lstat(failedBakPath); !os.IsNotExist(serr) {
		t.Fatalf("expected subtitle backup %q removed on retry, err=%v", failedBakPath, serr)
	}
	if got, rerr := os.ReadFile(subDest); rerr != nil || string(got) != "sub-v2" {
		t.Fatalf("expected promoted subtitle v2 preserved, got=%q err=%v", string(got), rerr)
	}
	if _, qerr := env.store.ReadQueries().GetSetting(ctx, key); !errors.Is(qerr, sql.ErrNoRows) {
		t.Fatalf("expected pending cleanup journal %q retired after retry, got err=%v", key, qerr)
	}
}

func TestEpisodeSubtitleBackupPreservedWhenPromotedDestMutated(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Initial episode + subtitle import.
	dl1 := filepath.Join(env.downloadDir, "tv-bak-mut-1")
	src1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-BAKMUT1.mkv")
	sub1 := filepath.Join(dl1, "Severance.S01E01.1080p.WEB-DL.x264-BAKMUT1.en.srt")
	generateTestVideo(t, src1, 2, oldTime)
	if err := os.WriteFile(sub1, []byte("sub-v1-orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sub1, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	impNoRecycle := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
	})
	res1, err := impNoRecycle.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: dl1,
		DownloadID: "tv-bak-mut-1",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-BAKMUT1",
		Naming:     testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	destPath := res1.ImportedFiles[0].DestinationPath
	subDest := strings.TrimSuffix(destPath, filepath.Ext(destPath)) + ".en.srt"

	// Step 2: Same-path episode + subtitle upgrade where removing the subtitle
	// backup fails, journaling a pendingCleanupKindReplaced action with KeepIdentity.
	dl2 := filepath.Join(env.downloadDir, "tv-bak-mut-2")
	src2 := filepath.Join(dl2, "Severance.S01E01.1080p.WEB-DL.x264-BAKMUT2.mkv")
	sub2 := filepath.Join(dl2, "Severance.S01E01.1080p.WEB-DL.x264-BAKMUT2.en.srt")
	generateTestVideo(t, src2, 3, oldTime)
	if err := os.WriteFile(sub2, []byte("sub-v2-promoted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sub2, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	var subBakPath string
	impFailRemove := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
		cfg.TransferHooks = importer.TransferHooks{
			Remove: func(name string) error {
				if strings.HasSuffix(name, importer.BackupFileSuffix) && strings.Contains(filepath.Base(name), ".en.srt") {
					subBakPath = name
					return &os.PathError{Op: "remove", Path: name, Err: os.ErrPermission}
				}
				return os.Remove(name)
			},
		}
	})
	_, err2 := impFailRemove.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: dl2,
		DownloadID: "tv-bak-mut-2",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-BAKMUT2",
		Mode:       importer.TransferModeCopy,
		Naming:     testTVNamingConfig(),
	})
	if err2 == nil || !errors.Is(err2, os.ErrPermission) {
		t.Fatalf("expected permission error removing the subtitle backup, got: %v", err2)
	}
	if subBakPath == "" {
		t.Fatal("expected the subtitle backup path recorded")
	}

	// Step 3: Mutate BOTH the promoted video and promoted subtitle so neither matches KeepIdentity.
	mutatedVideo := filepath.Join(t.TempDir(), "mutated-ep.mkv")
	generateTestVideo(t, mutatedVideo, 4, env.now)
	mutatedVideoBytes, err := os.ReadFile(mutatedVideo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destPath, mutatedVideoBytes, 0o644); err != nil {
		t.Fatalf("mutate promoted episode video: %v", err)
	}
	if err := os.WriteFile(subDest, []byte("sub-mutated-tampered"), 0o644); err != nil {
		t.Fatalf("mutate promoted episode subtitle: %v", err)
	}

	// Step 4: RescanSeries must NOT blindly dispose either pending-tracked backup.
	if _, err := impNoRecycle.RescanSeries(ctx, env.series); err != nil {
		t.Fatalf("RescanSeries with mutated dests and pending backups failed: %v", err)
	}
	if gotSubBak, rerr := os.ReadFile(subBakPath); rerr != nil || string(gotSubBak) != "sub-v1-orig" {
		t.Fatalf("RescanSeries deleted or altered subtitle backup %q: err=%v got=%q", subBakPath, rerr, string(gotSubBak))
	}

	// Step 5: Retry ImportEpisodeDownload must fail KeepIdentity verification and preserve both backups.
	_, errRetry := impNoRecycle.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: dl2,
		DownloadID: "tv-bak-mut-2",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-BAKMUT2",
		Naming:     testTVNamingConfig(),
	})
	if errRetry == nil {
		t.Fatalf("expected retry to refuse disposing backups when promoted video/subtitle were mutated")
	}
	if gotSubBak, rerr := os.ReadFile(subBakPath); rerr != nil || string(gotSubBak) != "sub-v1-orig" {
		t.Fatalf("retry deleted or altered subtitle backup %q: err=%v got=%q", subBakPath, rerr, string(gotSubBak))
	}

	// Step 6: Also remove the promoted subtitle completely; RescanSeries and retry must preserve subBakPath.
	if err := os.Remove(subDest); err != nil {
		t.Fatalf("remove promoted subtitle: %v", err)
	}
	if _, err := impNoRecycle.RescanSeries(ctx, env.series); err != nil {
		t.Fatalf("RescanSeries with missing promoted subtitle failed: %v", err)
	}
	if gotSubBak, rerr := os.ReadFile(subBakPath); rerr != nil || string(gotSubBak) != "sub-v1-orig" {
		t.Fatalf("RescanSeries deleted or renamed subtitle backup %q when dest missing: err=%v got=%q", subBakPath, rerr, string(gotSubBak))
	}
	if _, serr := os.Lstat(subDest); !os.IsNotExist(serr) {
		t.Fatalf("RescanSeries unexpectedly overwrote missing subtitle dest %q, err=%v", subDest, serr)
	}

	_, errRetry = impNoRecycle.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:     env.series,
		Episodes:   env.episodes,
		SourcePath: dl2,
		DownloadID: "tv-bak-mut-2",
		SceneName:  "Severance.S01E01.1080p.WEB-DL.x264-BAKMUT2",
		Naming:     testTVNamingConfig(),
	})
	// The promoted video was replaced in step 3, so the subtitle action can no
	// longer prove its video and must stop before inspecting the subtitle.
	if !errors.Is(errRetry, importer.ErrUnboundEpisodeSidecar) || !strings.Contains(errRetry.Error(), destPath) {
		t.Fatalf("expected retry to refuse subtitle cleanup for replaced video %q; got %v", destPath, errRetry)
	}
	if got, err := os.ReadFile(subBakPath); err != nil || string(got) != "sub-v1-orig" {
		t.Fatalf("retry did not preserve subtitle backup: data=%q err=%v", got, err)
	}

	key := "importer:pending_cleanup:series:" + itoa(int(env.series.ID))
	rowAfter, qerr := env.store.ReadQueries().GetSetting(ctx, key)
	if qerr != nil || strings.TrimSpace(rowAfter.ValueJson) == "" || strings.TrimSpace(rowAfter.ValueJson) == "[]" {
		t.Fatalf("expected pending cleanup journal %q preserved, got row=%+v err=%v", key, rowAfter, qerr)
	}
}

type stubTVProber struct{}

func (stubTVProber) Probe(_ context.Context, _ string) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{
		ContainerFormat: "matroska",
		VideoFormat:     "H.264",
		Width:           1920,
		Height:          1080,
		RuntimeSeconds:  2400,
		SchemaRevision:  mediainfo.CurrentSchemaRevision,
	}, nil
}

func TestImportSceneShiftedPackRetryAfterSourceMovedReturnsAlreadyImported(t *testing.T) {
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	nowStr := env.now.Format(time.RFC3339Nano)

	seriesDir := filepath.Join(env.tvRoot, "Scene Show")
	if err := os.MkdirAll(seriesDir, 0o750); err != nil {
		t.Fatalf("mkdir seriesDir: %v", err)
	}
	serRow, err := env.store.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             499100,
		Title:              "Scene Show",
		OriginalTitle:      "Scene Show",
		SortTitle:          "scene show",
		CleanTitle:         "sceneshow",
		TitleSlug:          "scene-show",
		Year:               2023,
		Runtime:            45,
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		UseSceneNumbering:  1,
		Path:               seriesDir,
		RootFolderPath:     env.tvRoot,
		QualityProfileID:   env.qualityProf.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}

	intPtr := func(v int) *int { return &v }
	type epSpec struct {
		tvdb    int64
		season  int
		ep      int
		sceneS  int
		sceneE  int
		epTitle string
	}
	specs := []epSpec{
		{tvdb: 499101, season: 2, ep: 1, sceneS: 3, sceneE: 1, epTitle: "S02 Ep 1"},
		{tvdb: 499102, season: 2, ep: 2, sceneS: 3, sceneE: 2, epTitle: "S02 Ep 2"},
		{tvdb: 499103, season: 3, ep: 1, sceneS: 4, sceneE: 1, epTitle: "S03 Ep 1"},
		{tvdb: 499104, season: 3, ep: 2, sceneS: 4, sceneE: 2, epTitle: "S03 Ep 2"},
	}
	var allEps []domain.Episode
	for _, sp := range specs {
		row, err := env.store.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:           serRow.ID,
			TvdbID:             sp.tvdb,
			SeasonNumber:       int64(sp.season),
			EpisodeNumber:      int64(sp.ep),
			Title:              sp.epTitle,
			Monitored:          1,
			SceneSeasonNumber:  sql.NullInt64{Int64: int64(sp.sceneS), Valid: true},
			SceneEpisodeNumber: sql.NullInt64{Int64: int64(sp.sceneE), Valid: true},
		})
		if err != nil {
			t.Fatalf("CreateEpisode: %v", err)
		}
		allEps = append(allEps, domain.Episode{
			ID:                 row.ID,
			SeriesID:           serRow.ID,
			TVDBID:             int(sp.tvdb),
			SeasonNumber:       sp.season,
			EpisodeNumber:      sp.ep,
			Title:              sp.epTitle,
			Monitored:          true,
			SceneSeasonNumber:  intPtr(sp.sceneS),
			SceneEpisodeNumber: intPtr(sp.sceneE),
		})
	}
	ser := domain.Series{
		ID:                serRow.ID,
		TVDBID:            499100,
		Title:             "Scene Show",
		CleanTitle:        "sceneshow",
		SeriesType:        domain.SeriesTypeStandard,
		Monitored:         true,
		SeasonFolder:      true,
		UseSceneNumbering: true,
		Path:              seriesDir,
		RootFolderPath:    env.tvRoot,
		QualityProfileID:  env.qualityProf.ID,
	}

	packDir := filepath.Join(env.downloadDir, "Scene.Show.S03.1080p.WEB-DL-GRP")
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatalf("mkdir packDir: %v", err)
	}
	for _, name := range []string{
		"Scene.Show.S03E01.1080p.WEB-DL-GRP.mkv",
		"Scene.Show.S03E02.1080p.WEB-DL-GRP.mkv",
	} {
		p := filepath.Join(packDir, name)
		if err := os.WriteFile(p, bytes.Repeat([]byte("v"), 4096), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}

	cfg := importer.DefaultConfig()
	cfg.HardlinkEnabled = false
	cfg.RecycleBinPath = env.recycleDir
	cfg.ReadinessAge = 10 * time.Second
	cfg.SampleMinDuration = 2 * time.Second
	cfg.AllowedDownloadDirs = []string{env.downloadDir}
	cfg.Clock = func() time.Time { return env.now }
	imp := importer.New(env.store, stubTVProber{}, nil, cfg)

	firstRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       ser,
		Episodes:     allEps,
		SourcePath:   packDir,
		DownloadID:   "scene-pack-dl-1",
		SceneName:    "Scene.Show.S03.1080p.WEB-DL-GRP",
		Naming:       testTVNamingConfig(),
		Protocol:     domain.ProtocolUsenet,
		CanMoveFiles: true,
		Mode:         importer.TransferModeMove,
	})
	if err != nil {
		t.Fatalf("first ImportEpisodeDownload: %v", err)
	}
	if firstRes.AlreadyImported || len(firstRes.ImportedFiles) != 2 {
		t.Fatalf("first import unexpected result: already=%v files=%d", firstRes.AlreadyImported, len(firstRes.ImportedFiles))
	}
	// Verify files were linked to canonical S02 episodes (not canonical S03).
	for _, f := range firstRes.ImportedFiles {
		if len(f.Episodes) != 1 || f.Episodes[0].SeasonNumber != 2 {
			t.Fatalf("expected scene S03 pack files to link to canonical S02, got %+v", f.Episodes)
		}
	}

	// Remove the now-empty pack directory to simulate a moved source gone on retry.
	if err := os.RemoveAll(packDir); err != nil {
		t.Fatalf("RemoveAll packDir: %v", err)
	}

	retryRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       ser,
		Episodes:     allEps,
		SourcePath:   packDir,
		DownloadID:   "scene-pack-dl-1",
		SceneName:    "Scene.Show.S03.1080p.WEB-DL-GRP",
		Naming:       testTVNamingConfig(),
		Protocol:     domain.ProtocolUsenet,
		CanMoveFiles: true,
		Mode:         importer.TransferModeMove,
	})
	if err != nil {
		t.Fatalf("retry after moved scene-shifted pack failed: %v", err)
	}
	if !retryRes.AlreadyImported {
		t.Fatalf("expected retryRes.AlreadyImported=true, got false (result=%+v)", retryRes)
	}
	if len(retryRes.ImportedFiles) != 2 {
		t.Fatalf("expected 2 already-imported S02 files on retry, got %d", len(retryRes.ImportedFiles))
	}

	// Non-move (TransferModeCopy) retry exercises expectedEpisodesForDownload when the source
	// is removed between requests; verify it recovers the same two canonical S02 episode IDs.
	copyPackDir := filepath.Join(env.downloadDir, "Scene.Show.S03.1080p.WEB-DL-COPYGRP")
	if err := os.MkdirAll(copyPackDir, 0o750); err != nil {
		t.Fatalf("mkdir copyPackDir: %v", err)
	}
	for _, name := range []string{
		"Scene.Show.S03E01.1080p.WEB-DL-COPYGRP.mkv",
		"Scene.Show.S03E02.1080p.WEB-DL-COPYGRP.mkv",
	} {
		p := filepath.Join(copyPackDir, name)
		if err := os.WriteFile(p, bytes.Repeat([]byte("c"), 4096), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}
	copyFirstRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       ser,
		Episodes:     allEps,
		SourcePath:   copyPackDir,
		DownloadID:   "scene-pack-copy-dl-1",
		SceneName:    "Scene.Show.S03.1080p.WEB-DL-COPYGRP",
		Naming:       testTVNamingConfig(),
		Protocol:     domain.ProtocolTorrent,
		CanMoveFiles: false,
		Mode:         importer.TransferModeCopy,
	})
	if err != nil {
		t.Fatalf("first copy ImportEpisodeDownload: %v", err)
	}
	if copyFirstRes.AlreadyImported || len(copyFirstRes.ImportedFiles) != 2 {
		t.Fatalf("first copy import unexpected result: already=%v files=%d", copyFirstRes.AlreadyImported, len(copyFirstRes.ImportedFiles))
	}
	if err := os.RemoveAll(copyPackDir); err != nil {
		t.Fatalf("RemoveAll copyPackDir: %v", err)
	}
	copyRetryRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:       ser,
		Episodes:     allEps,
		SourcePath:   copyPackDir,
		DownloadID:   "scene-pack-copy-dl-1",
		SceneName:    "Scene.Show.S03.1080p.WEB-DL-COPYGRP",
		Naming:       testTVNamingConfig(),
		Protocol:     domain.ProtocolTorrent,
		CanMoveFiles: false,
		Mode:         importer.TransferModeCopy,
	})
	if err != nil {
		t.Fatalf("copy-mode retry after scene-shifted pack failed: %v", err)
	}
	if !copyRetryRes.AlreadyImported {
		t.Fatalf("expected copyRetryRes.AlreadyImported=true, got false (result=%+v)", copyRetryRes)
	}
	wantS02IDs := map[int64]bool{allEps[0].ID: true, allEps[1].ID: true}
	gotS02IDs := make(map[int64]bool)
	for _, f := range copyRetryRes.ImportedFiles {
		for _, ep := range f.Episodes {
			gotS02IDs[ep.ID] = true
		}
	}
	if len(gotS02IDs) != len(wantS02IDs) {
		t.Fatalf("copy-mode retry recovered episode IDs = %v, want %v", gotS02IDs, wantS02IDs)
	}
	for id := range wantS02IDs {
		if !gotS02IDs[id] {
			t.Fatalf("copy-mode retry missing canonical S02 episode ID %d (got=%v)", id, gotS02IDs)
		}
	}
}

func TestRescanSeriesPrefersCanonicalOverCollidingSceneEpisode(t *testing.T) {
	ctx := context.Background()
	env := setupTVTestEnv(t)
	nowStr := env.now.Format(time.RFC3339Nano)

	seriesDir := filepath.Join(env.tvRoot, "Canonical Rescan Show")
	season1Dir := filepath.Join(seriesDir, "Season 01")
	season3Dir := filepath.Join(seriesDir, "Season 03")
	for _, d := range []string{season1Dir, season3Dir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	serRow, err := env.store.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             499200,
		Title:              "Canonical Rescan Show",
		OriginalTitle:      "Canonical Rescan Show",
		SortTitle:          "canonical rescan show",
		CleanTitle:         "canonicalrescanshow",
		TitleSlug:          "canonical-rescan-show",
		Year:               2023,
		Runtime:            45,
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		UseSceneNumbering:  1,
		Path:               seriesDir,
		RootFolderPath:     env.tvRoot,
		QualityProfileID:   env.qualityProf.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}

	// Canonical S01E05 (no scene mapping).
	canonS01E05, err := env.store.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      serRow.ID,
		TvdbID:        499201,
		SeasonNumber:  1,
		EpisodeNumber: 5,
		Title:         "Canonical S01E05",
		Monitored:     1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode canonical S01E05: %v", err)
	}
	// Canonical S02E01 mapped to colliding scene S01E05.
	sceneCollisionEp, err := env.store.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:           serRow.ID,
		TvdbID:             499202,
		SeasonNumber:       2,
		EpisodeNumber:      1,
		Title:              "Scene Collision S02E01",
		Monitored:          1,
		SceneSeasonNumber:  sql.NullInt64{Int64: 1, Valid: true},
		SceneEpisodeNumber: sql.NullInt64{Int64: 5, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode scene collision: %v", err)
	}
	// Canonical S02E02 mapped to scene S03E01 (with NO canonical S03E01, exercising scene fallback).
	sceneFallbackEp, err := env.store.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:           serRow.ID,
		TvdbID:             499203,
		SeasonNumber:       2,
		EpisodeNumber:      2,
		Title:              "Scene Fallback S02E02",
		Monitored:          1,
		SceneSeasonNumber:  sql.NullInt64{Int64: 3, Valid: true},
		SceneEpisodeNumber: sql.NullInt64{Int64: 1, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode scene fallback: %v", err)
	}

	canonFile := filepath.Join(season1Dir, "Canonical Rescan Show - S01E05 - Canonical S01E05 WEBDL-1080p.mkv")
	fallbackFile := filepath.Join(season3Dir, "Canonical Rescan Show - S03E01 - Scene Fallback WEBDL-1080p.mkv")
	for _, p := range []string{canonFile, fallbackFile} {
		if err := os.WriteFile(p, bytes.Repeat([]byte("m"), 4096), 0o644); err != nil {
			t.Fatalf("write %q: %v", p, err)
		}
	}

	cfg := importer.DefaultConfig()
	cfg.RecycleBinPath = env.recycleDir
	cfg.Clock = func() time.Time { return env.now }
	imp := importer.New(env.store, stubTVProber{}, nil, cfg)

	res, err := imp.RescanSeries(ctx, domain.Series{
		ID:                serRow.ID,
		Title:             "Canonical Rescan Show",
		UseSceneNumbering: true,
		Path:              seriesDir,
		RootFolderPath:    env.tvRoot,
	})
	if err != nil {
		t.Fatalf("RescanSeries: %v", err)
	}
	if res.Added != 2 {
		t.Fatalf("RescanSeries Added = %d, want 2", res.Added)
	}

	epCanon, err := env.store.ReadQueries().GetEpisode(ctx, canonS01E05.ID)
	if err != nil {
		t.Fatalf("GetEpisode canonS01E05: %v", err)
	}
	if !epCanon.EpisodeFileID.Valid || epCanon.EpisodeFileID.Int64 <= 0 {
		t.Fatalf("expected canonical S01E05 (id=%d) to be linked to discovered S01E05 file", canonS01E05.ID)
	}
	canonEF, err := env.store.ReadQueries().GetEpisodeFile(ctx, epCanon.EpisodeFileID.Int64)
	if err != nil {
		t.Fatalf("GetEpisodeFile canon: %v", err)
	}
	wantCanonRel, err := filepath.Rel(seriesDir, canonFile)
	if err != nil {
		t.Fatalf("filepath.Rel canonFile: %v", err)
	}
	if filepath.ToSlash(canonEF.RelativePath) != filepath.ToSlash(wantCanonRel) {
		t.Fatalf("canon episode file relative path = %q, want %q", canonEF.RelativePath, wantCanonRel)
	}

	epCollide, err := env.store.ReadQueries().GetEpisode(ctx, sceneCollisionEp.ID)
	if err != nil {
		t.Fatalf("GetEpisode sceneCollisionEp: %v", err)
	}
	if epCollide.EpisodeFileID.Valid && epCollide.EpisodeFileID.Int64 > 0 {
		t.Fatalf("colliding scene episode S02E01 (scene S01E05) must NOT steal canonical S01E05 file, got episode_file_id=%d", epCollide.EpisodeFileID.Int64)
	}

	epFallback, err := env.store.ReadQueries().GetEpisode(ctx, sceneFallbackEp.ID)
	if err != nil {
		t.Fatalf("GetEpisode sceneFallbackEp: %v", err)
	}
	if !epFallback.EpisodeFileID.Valid || epFallback.EpisodeFileID.Int64 <= 0 {
		t.Fatalf("expected scene fallback S02E02 (scene S03E01) to link when no canonical S03E01 exists")
	}
	fallbackEF, err := env.store.ReadQueries().GetEpisodeFile(ctx, epFallback.EpisodeFileID.Int64)
	if err != nil {
		t.Fatalf("GetEpisodeFile fallback: %v", err)
	}
	wantFallbackRel, err := filepath.Rel(seriesDir, fallbackFile)
	if err != nil {
		t.Fatalf("filepath.Rel fallbackFile: %v", err)
	}
	if filepath.ToSlash(fallbackEF.RelativePath) != filepath.ToSlash(wantFallbackRel) {
		t.Fatalf("fallback episode file relative path = %q, want %q", fallbackEF.RelativePath, wantFallbackRel)
	}
}

func TestEpisodeMoveRejectsACopyThatDiffersFromItsSource(t *testing.T) {
	env := setupTVTestEnv(t)
	name := "Severance.S01E01.1080p.WEB-DL.x264-COPY.mkv"
	source := filepath.Join(env.downloadDir, name)
	if err := os.WriteFile(source, []byte("source video"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := env.now.Add(-time.Hour)
	if err := os.Chtimes(source, old, old); err != nil {
		t.Fatal(err)
	}
	cfg := importer.DefaultConfig()
	cfg.AllowedDownloadDirs = []string{env.downloadDir}
	cfg.Clock = func() time.Time { return env.now }
	cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), func(op, from, _ string) error {
		if info, err := os.Lstat(from); err == nil && info.Mode().IsRegular() && op == "rename" && strings.HasSuffix(from, importer.TempFileSuffix) {
			// The copy is corrupted before it is published; a directory
			// published the same way is left alone.
			return os.WriteFile(from, []byte("copied video"), 0o644)
		}
		return nil
	})
	prober := funcProber(func(context.Context, string) (*domain.MediaInfo, error) {
		return &domain.MediaInfo{RuntimeSeconds: 3600}, nil
	})
	_, err := importer.New(env.store, prober, nil, cfg).ImportEpisodeDownload(t.Context(), importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: source, Naming: testTVNamingConfig(),
		Mode: importer.TransferModeMove, CanMoveFiles: true,
	})
	if err == nil || !strings.Contains(err.Error(), "changed since verification") {
		t.Fatalf("import should report a mismatched copy, got %v", err)
	}
	if got, err := os.ReadFile(source); err != nil || string(got) != "source video" {
		t.Fatalf("source was not preserved: %q, %v", got, err)
	}
	if rows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(t.Context(), env.series.ID); err != nil || len(rows) != 0 {
		t.Fatalf("mismatched copy must not be committed: rows=%+v, err=%v", rows, err)
	}
}

func TestEpisodeImportMoveReportsSourceCleanupFailureAfterCommit(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcFile := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-ROEP.mkv")
	generateTestVideo(t, srcFile, 2, oldTime)
	resolvedSrcFile := mustEvalPath(t, srcFile)
	unlinkErr := errors.New("injected episode source unlink failure")

	impEXDEV := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), func(op, from, _ string) error {
			if op == "remove" && filepath.Base(from) == filepath.Base(srcFile) {
				return unlinkErr
			}
			return nil
		})
	})

	req := importer.ImportEpisodeRequest{
		Series:       env.series,
		Episodes:     env.episodes,
		SourcePath:   srcFile,
		DownloadID:   "tv-move-ro",
		SceneName:    "Severance.S01E01.1080p.WEB-DL.x264-ROEP",
		Mode:         importer.TransferModeMove,
		CanMoveFiles: true,
		Naming:       testTVNamingConfig(),
	}
	res, err := impEXDEV.ImportEpisodeDownload(ctx, req)
	if !errors.Is(err, unlinkErr) {
		t.Fatalf("expected injected source cleanup error, got %v", err)
	}
	if res == nil || len(res.ImportedFiles) != 1 || res.ImportedFiles[0].EpisodeFile.ID == 0 {
		t.Fatalf("expected committed episode file in result despite cleanup error, got %+v", res)
	}
	if res.ImportedFiles[0].TransferUsed != importer.TransferModeCopy {
		t.Fatalf("cross-device move reported transfer %q, want copy", res.ImportedFiles[0].TransferUsed)
	}
	if _, serr := os.Stat(res.ImportedFiles[0].DestinationPath); serr != nil {
		t.Fatalf("expected committed destination preserved: %v", serr)
	}
	if pending, err := importer.SeriesCleanupPending(ctx, env.store, env.series.ID); err != nil || !pending {
		t.Fatalf("source removal not left pending: %v %v", pending, err)
	}

	// The retry finishes the removal and reports the committed file.
	retry, err := newTVTestImporter(env).ImportEpisodeDownload(ctx, req)
	if err != nil || retry == nil || !retry.AlreadyImported || len(retry.ImportedFiles) != 1 || retry.ImportedFiles[0].EpisodeFile.ID != res.ImportedFiles[0].EpisodeFile.ID {
		t.Fatalf("retry should return the committed file: %+v, %v", retry, err)
	}
	if _, err := os.Lstat(resolvedSrcFile); !os.IsNotExist(err) {
		t.Fatalf("retry did not finish removing the moved source: %v", err)
	}
	if pending, err := importer.SeriesCleanupPending(ctx, env.store, env.series.ID); err != nil || pending {
		t.Fatalf("source removal still pending after retry: %v %v", pending, err)
	}
}

// sourceKept reports whether a download file is still at path or parked in
// the journal's hold beside it, where a removal that failed leaves it.
func sourceKept(t *testing.T, path string) bool {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		return true
	}
	held, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".telecine-*", filepath.Base(path)))
	if err != nil {
		t.Fatal(err)
	}
	return len(held) == 1
}

func TestEpisodeUpgradeRemovesSubtitlesOnlyOfAReplacedFileWithAnotherName(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		next     string
		keepSubs bool
	}{
		{"another name", "Severance.S01E01.1080p.WEB-DL.x264-STEMB.mkv", false},
		{"same name, another container", "Severance.S01E01.720p.WEB-DL.x264-STEMA.mp4", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTVTestEnv(t)
			oldTime := env.now.Add(-1 * time.Minute)
			// Without a recycle bin the replaced file's subtitles are deleted
			// with it; a bin keeps them.
			imp := newTVTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = "" })
			srcA := filepath.Join(env.downloadDir, "A", "Severance.S01E01.720p.WEB-DL.x264-STEMA.mkv")
			generateTestVideo(t, srcA, 3, oldTime)
			resA, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
				Series:     env.series,
				Episodes:   env.episodes,
				SourcePath: filepath.Dir(srcA),
				DownloadID: "dl-stem-a",
				SceneName:  "Severance.S01E01.720p.WEB-DL.x264-STEMA",
				Naming:     testTVNamingConfig(),
			})
			if err != nil {
				t.Fatalf("import A: %v", err)
			}
			oldDest := resA.ImportedFiles[0].DestinationPath
			sub := strings.TrimSuffix(oldDest, filepath.Ext(oldDest)) + ".en.srt"
			if err := os.WriteFile(sub, []byte("1\n00:00:01,000 --> 00:00:02,000\nhello\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			srcB := filepath.Join(env.downloadDir, "B", tc.next)
			generateTestVideo(t, srcB, 4, oldTime)
			resB, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
				Series:     env.series,
				Episodes:   env.episodes,
				SourcePath: filepath.Dir(srcB),
				DownloadID: "dl-stem-b",
				SceneName:  strings.TrimSuffix(tc.next, filepath.Ext(tc.next)),
				Naming:     testTVNamingConfig(),
			})
			if err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			newDest := resB.ImportedFiles[0].DestinationPath
			if _, err := os.Lstat(oldDest); !os.IsNotExist(err) {
				t.Fatalf("replaced file kept: %v", err)
			}
			if len(resB.ImportedFiles[0].ReplacedFiles) != 1 || resB.ImportedFiles[0].ReplacedFiles[0].ID != resA.ImportedFiles[0].EpisodeFile.ID {
				t.Fatalf("replaced files = %+v, want the first import's file", resB.ImportedFiles[0].ReplacedFiles)
			}
			sameStem := strings.TrimSuffix(newDest, filepath.Ext(newDest)) == strings.TrimSuffix(oldDest, filepath.Ext(oldDest))
			if sameStem != tc.keepSubs {
				t.Fatalf("test setup: new file %q, old %q", newDest, oldDest)
			}
			if _, err := os.Lstat(sub); (err == nil) != tc.keepSubs {
				t.Fatalf("subtitle %q exists=%v, want %v; kept %+v", sub, err == nil, tc.keepSubs, resB.Kept)
			}
		})
	}
}

func TestEpisodeImportAndRescanLeaveAPreJournalBackupToTheUser(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTVTestImporter(env)
	srcOld := filepath.Join(env.downloadDir, "Severance.S01E01.720p.WEB-DL.x264-BAKOLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	first, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: srcOld, DownloadID: "tv-bak-old",
		SceneName: "Severance.S01E01.720p.WEB-DL.x264-BAKOLD", Naming: testTVNamingConfig(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// An old importer stopped after parking the file in its row-tagged backup.
	dest := first.ImportedFiles[0].DestinationPath
	backup := dest + ".id" + strconv.FormatInt(first.ImportedFiles[0].EpisodeFile.ID, 10) + importer.BackupFileSuffix
	if err := os.Rename(dest, backup); err != nil {
		t.Fatal(err)
	}

	srcNew := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-BAKNEW.mkv")
	generateTestVideo(t, srcNew, 3, oldTime)
	if _, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: srcNew, DownloadID: "tv-bak-new",
		SceneName: "Severance.S01E01.1080p.WEB-DL.x264-BAKNEW", Naming: testTVNamingConfig(),
	}); !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("import = %v, want ErrLegacyCleanupPending", err)
	}
	res, err := imp.RescanSeries(ctx, env.series)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 0 || len(res.Kept) != 1 || res.Kept[0].Path != backup {
		t.Fatalf("rescan = %+v, want the row left alone and its backup reported", res)
	}
	rows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != first.ImportedFiles[0].EpisodeFile.ID {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("backup: %v", err)
	}
}
