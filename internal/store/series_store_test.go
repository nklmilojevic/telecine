package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	_ "modernc.org/sqlite"
)

func TestUpgradeFromV1PreservesMovieDataAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")

	v1SQL, err := os.ReadFile(filepath.Join("migrations", "001_initial.sql"))
	if err != nil {
		t.Fatalf("read 001_initial.sql: %v", err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw v1 sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = ON;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("enable foreign keys: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL
		);
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, string(v1SQL)); err != nil {
		_ = rawDB.Close()
		t.Fatalf("apply 001_initial.sql: %v", err)
	}
	nowStr := "2026-12-09T12:00:00Z"
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES ('001_initial.sql', ?)`, nowStr); err != nil {
		_ = rawDB.Close()
		t.Fatalf("record 001_initial.sql: %v", err)
	}

	// Seed existing v1 movie data before 002 runs.
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO root_folders (path, accessible, created_at, updated_at) VALUES ('/movies', 1, ?, ?);
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD-1080p', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at)
		VALUES (10, 603, 'The Matrix', '/movies/The Matrix (1999)', '/movies', 1, ?);
		INSERT INTO history (movie_id, source_title, quality_json, event_type, download_id, date)
		VALUES (10, 'The.Matrix.1999.1080p', '{}', 'grabbed', 'dl-v1', ?);
		INSERT INTO blocklist (movie_id, source_title, quality_json, protocol, date)
		VALUES (10, 'The.Matrix.BAD', '{}', 'torrent', ?);
	`, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v1 movie data: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v1 db: %v", err)
	}

	// Open with store.Open to run 002_series_and_prowlarr.sql.
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open upgrade: %v", err)
	}

	var migCount int
	if err := s.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migCount); err != nil {
		_ = s.Close()
		t.Fatalf("count schema_migrations: %v", err)
	}
	if want := migrationFiles(t); migCount != want {
		_ = s.Close()
		t.Fatalf("expected %d migrations after upgrade, got %d", want, migCount)
	}

	rf, err := s.ReadQueries().GetRootFolderByPath(ctx, "/movies")
	if err != nil || rf.MediaType != string(domain.MediaTypeMovie) {
		_ = s.Close()
		t.Fatalf("expected existing root folder to default to movie media_type, got %+v, err=%v", rf, err)
	}
	m, err := s.ReadQueries().GetMovieByTMDBID(ctx, 603)
	if err != nil || m.Title != "The Matrix" {
		_ = s.Close()
		t.Fatalf("expected existing movie preserved, got %+v, err=%v", m, err)
	}
	hist, err := s.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: 10, Valid: true})
	if err != nil || len(hist) != 1 || hist[0].SeriesID.Valid || hist[0].EpisodeID.Valid {
		_ = s.Close()
		t.Fatalf("expected v1 history preserved with null series/episode, got %+v, err=%v", hist, err)
	}
	blk, err := s.ReadQueries().ListBlocklistByMovie(ctx, 10)
	if err != nil || len(blk) != 1 || blk[0].EpisodeIdsJson != "[]" {
		_ = s.Close()
		t.Fatalf("expected v1 blocklist preserved, got %+v, err=%v", blk, err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("close upgraded store: %v", err)
	}

	// Re-open must be idempotent.
	reopened, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen upgraded store: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if _, err := reopened.ReadQueries().GetMovie(ctx, 10); err != nil {
		t.Fatalf("movie missing after idempotent reopen: %v", err)
	}
}

func TestSeriesEpisodesCalendarMissingAndCascades(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Root folders separated by media_type.
	if _, err := s.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       "/movies",
		Accessible: 1,
		MediaType:  string(domain.MediaTypeMovie),
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("create movie root folder: %v", err)
	}
	if _, err := s.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       "/tv",
		Accessible: 1,
		MediaType:  string(domain.MediaTypeSeries),
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("create tv root folder: %v", err)
	}
	tvRoots, err := s.ReadQueries().ListRootFoldersByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil || len(tvRoots) != 1 || tvRoots[0].Path != "/tv" {
		t.Fatalf("ListRootFoldersByMediaType(series): %+v, err=%v", tvRoots, err)
	}

	qp, err := s.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "WEB-1080p",
		UpgradeAllowed: 1,
		Cutoff:         int64(domain.QualityWEBDL1080p.ID),
		ItemsJson:      `[]`,
		LanguageID:     int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	// FK violation: series with missing quality_profile_id must fail.
	if _, err := s.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:           11111,
		Title:            "Bad Profile",
		QualityProfileID: 999999,
		AddedAt:          nowStr,
	}); err == nil {
		t.Fatalf("expected FK violation for nonexistent quality_profile_id")
	}

	ser, err := s.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             371980,
		TmdbID:             95396,
		ImdbID:             "tt11280740",
		TvmazeID:           44933,
		Title:              "Severance",
		OriginalTitle:      "Severance",
		SortTitle:          "severance",
		CleanTitle:         "severance",
		TitleSlug:          "severance",
		Year:               2022,
		Runtime:            50,
		Network:            "Apple TV+",
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		Path:               "/tv/Severance",
		RootFolderPath:     "/tv",
		QualityProfileID:   qp.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         `["Drama","Mystery"]`,
		RatingsJson:        `{}`,
		ImagesJson:         `[]`,
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}

	// Explicit-ID insert for import-sonarr.
	serExplicit, err := s.WriteQueries().InsertSeriesWithID(ctx, sqlc.InsertSeriesWithIDParams{
		ID:               500,
		TvdbID:           81189,
		Title:            "Breaking Bad",
		SortTitle:        "breaking bad",
		CleanTitle:       "breakingbad",
		TitleSlug:        "breaking-bad",
		Status:           string(domain.SeriesStatusEnded),
		SeriesType:       string(domain.SeriesTypeStandard),
		Monitored:        0,
		QualityProfileID: qp.ID,
		GenresJson:       `[]`,
		RatingsJson:      `{}`,
		ImagesJson:       `[]`,
		AddedAt:          nowStr,
	})
	if err != nil || serExplicit.ID != 500 {
		t.Fatalf("InsertSeriesWithID: %+v, err=%v", serExplicit, err)
	}

	if _, err := s.ReadQueries().GetSeriesByTVDBID(ctx, 371980); err != nil {
		t.Fatalf("GetSeriesByTVDBID: %v", err)
	}
	if _, err := s.ReadQueries().GetSeriesByTitleSlug(ctx, "severance"); err != nil {
		t.Fatalf("GetSeriesByTitleSlug: %v", err)
	}

	if _, err := s.WriteQueries().AddSeriesAltTitle(ctx, sqlc.AddSeriesAltTitleParams{
		SeriesID:   ser.ID,
		Title:      "Severance Alt",
		CleanTitle: "severancealt",
	}); err != nil {
		t.Fatalf("AddSeriesAltTitle: %v", err)
	}
	if _, err := s.WriteQueries().UpsertSeason(ctx, sqlc.UpsertSeasonParams{
		SeriesID:     ser.ID,
		SeasonNumber: 1,
		Monitored:    1,
	}); err != nil {
		t.Fatalf("UpsertSeason: %v", err)
	}

	tag, err := s.WriteQueries().CreateTag(ctx, "scifi")
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if err := s.WriteQueries().AddSeriesTag(ctx, sqlc.AddSeriesTagParams{SeriesID: ser.ID, TagID: tag.ID}); err != nil {
		t.Fatalf("AddSeriesTag: %v", err)
	}

	qmBytes, _ := json.Marshal(domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision()))
	ef, err := s.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      ser.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 1/Severance - S01E01.mkv",
		Path:          "/tv/Severance/Season 1/Severance - S01E01.mkv",
		Size:          2_000_000_000,
		DateAdded:     nowStr,
		QualityJson:   string(qmBytes),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}

	// FK violation: episode with missing series_id must fail.
	if _, err := s.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      999999,
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}); err == nil {
		t.Fatalf("expected FK violation for nonexistent series_id on episode")
	}

	ep1, err := s.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      ser.ID,
		TvdbID:        8001,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "Good News About Hell",
		AirDate:       "2026-12-01",
		AirDateUtc:    sql.NullString{String: "2026-12-01T05:00:00Z", Valid: true},
		Runtime:       57,
		Monitored:     1,
		EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode ep1: %v", err)
	}

	ep2Missing, err := s.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      ser.ID,
		TvdbID:        8002,
		SeasonNumber:  1,
		EpisodeNumber: 2,
		Title:         "Half Loop",
		AirDate:       "2026-12-05",
		AirDateUtc:    sql.NullString{String: "2026-12-05T05:00:00Z", Valid: true},
		Runtime:       47,
		Monitored:     1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode ep2: %v", err)
	}

	// Future episode (after nowStr): should appear in wider calendar range, NOT in missing as of nowStr.
	if _, err := s.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      ser.ID,
		TvdbID:        8003,
		SeasonNumber:  1,
		EpisodeNumber: 3,
		Title:         "In Perpetuity",
		AirDate:       "2026-12-15",
		AirDateUtc:    sql.NullString{String: "2026-12-15T05:00:00Z", Valid: true},
		Monitored:     1,
	}); err != nil {
		t.Fatalf("CreateEpisode ep3: %v", err)
	}

	// Unmonitored series episode: excluded from monitored calendar and missing.
	if _, err := s.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      serExplicit.ID,
		TvdbID:        9001,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "Pilot",
		AirDate:       "2026-12-05",
		AirDateUtc:    sql.NullString{String: "2026-12-05T05:00:00Z", Valid: true},
		Monitored:     1,
	}); err != nil {
		t.Fatalf("CreateEpisode unmonitored series: %v", err)
	}

	calAll, err := s.ReadQueries().ListEpisodesByAirDateRange(ctx, sqlc.ListEpisodesByAirDateRangeParams{
		AirDateUtc:   sql.NullString{String: "2026-12-01T00:00:00Z", Valid: true},
		AirDateUtc_2: sql.NullString{String: "2026-12-10T00:00:00Z", Valid: true},
	})
	if err != nil || len(calAll) != 3 {
		t.Fatalf("expected 3 episodes in calendar range (including unmonitored series), got %d, err=%v", len(calAll), err)
	}

	calMon, err := s.ReadQueries().ListMonitoredEpisodesByAirDateRange(ctx, sqlc.ListMonitoredEpisodesByAirDateRangeParams{
		AirDateUtc:   sql.NullString{String: "2026-12-01T00:00:00Z", Valid: true},
		AirDateUtc_2: sql.NullString{String: "2026-12-10T00:00:00Z", Valid: true},
	})
	if err != nil || len(calMon) != 2 {
		t.Fatalf("expected 2 monitored episodes in calendar range, got %d, err=%v", len(calMon), err)
	}

	missingCount, err := s.ReadQueries().CountMissingEpisodes(ctx, sql.NullString{String: nowStr, Valid: true})
	if err != nil || missingCount != 1 {
		t.Fatalf("expected 1 missing episode as of %s, got %d, err=%v", nowStr, missingCount, err)
	}
	missingRows, err := s.ReadQueries().ListMissingEpisodes(ctx, sqlc.ListMissingEpisodesParams{
		AirDateUtc: sql.NullString{String: nowStr, Valid: true},
		Limit:      10,
		Offset:     0,
	})
	if err != nil || len(missingRows) != 1 || missingRows[0].ID != ep2Missing.ID {
		t.Fatalf("expected missing episode %d, got %+v, err=%v", ep2Missing.ID, missingRows, err)
	}

	// History & Series Blocklist & Exclusions
	if _, err := s.WriteQueries().CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
		SeriesID:      sql.NullInt64{Int64: ser.ID, Valid: true},
		EpisodeID:     sql.NullInt64{Int64: ep1.ID, Valid: true},
		SourceTitle:   "Severance.S01E01.1080p",
		QualityJson:   string(qmBytes),
		LanguagesJson: `[]`,
		EventType:     string(domain.HistoryEventImported),
		DownloadID:    "dl-ep-1",
		DataJson:      `{}`,
		Date:          nowStr,
	}); err != nil {
		t.Fatalf("CreateSeriesHistory: %v", err)
	}
	if _, err := s.WriteQueries().CreateSeriesBlocklist(ctx, sqlc.CreateSeriesBlocklistParams{
		SeriesID:        ser.ID,
		EpisodeIdsJson:  `[2]`,
		SourceTitle:     "Severance.S01E02.BAD",
		QualityJson:     string(qmBytes),
		LanguagesJson:   `[]`,
		Protocol:        string(domain.ProtocolTorrent),
		Indexer:         "NZBgeek",
		TorrentInfohash: "deadbeef",
		Date:            nowStr,
	}); err != nil {
		t.Fatalf("CreateSeriesBlocklist: %v", err)
	}
	if _, err := s.WriteQueries().CreateSeriesImportExclusion(ctx, sqlc.CreateSeriesImportExclusionParams{
		TvdbID: 123456,
		Title:  "Excluded Show",
	}); err != nil {
		t.Fatalf("CreateSeriesImportExclusion: %v", err)
	}

	// Deleting episode file sets episode.episode_file_id = NULL (ON DELETE SET NULL).
	if err := s.WriteQueries().DeleteEpisodeFile(ctx, ef.ID); err != nil {
		t.Fatalf("DeleteEpisodeFile: %v", err)
	}
	ep1AfterFileDel, err := s.ReadQueries().GetEpisode(ctx, ep1.ID)
	if err != nil || ep1AfterFileDel.EpisodeFileID.Valid {
		t.Fatalf("expected ep1 episode_file_id to become NULL on file delete, got %+v, err=%v", ep1AfterFileDel, err)
	}

	// Deleting series cascades to episodes, seasons, alt_titles, tags, history, series_blocklist.
	if err := s.WriteQueries().DeleteSeries(ctx, ser.ID); err != nil {
		t.Fatalf("DeleteSeries: %v", err)
	}
	if _, err := s.ReadQueries().GetEpisode(ctx, ep1.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected ep1 cascade deleted, got err=%v", err)
	}
	if bl, err := s.ReadQueries().ListBlocklistBySeries(ctx, ser.ID); err != nil || len(bl) != 0 {
		t.Fatalf("expected series_blocklist cascade deleted, got %+v, err=%v", bl, err)
	}
	if hist, err := s.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: ser.ID, Valid: true}); err != nil || len(hist) != 0 {
		t.Fatalf("expected series history cascade deleted, got %+v, err=%v", hist, err)
	}
}

func TestProwlarrIndexerProxiesAndStatsAggregation(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)

	// Indexer Proxies CRUD
	proxy, err := s.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindFlareSolverr),
		Name:         "FlareSolverr",
		SettingsJson: `{"host":"http://flaresolverr","port":8191,"requestTimeout":60}`,
		TagsJson:     `[1]`,
	})
	if err != nil {
		t.Fatalf("CreateIndexerProxy: %v", err)
	}
	byName, err := s.ReadQueries().GetIndexerProxyByName(ctx, "FlareSolverr")
	if err != nil || byName.ID != proxy.ID {
		t.Fatalf("GetIndexerProxyByName: %+v, err=%v", byName, err)
	}
	updated, err := s.WriteQueries().UpdateIndexerProxy(ctx, sqlc.UpdateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindHTTP),
		Name:         "HTTP-Proxy",
		SettingsJson: `{"host":"127.0.0.1","port":8888}`,
		TagsJson:     `[]`,
		ID:           proxy.ID,
	})
	if err != nil || updated.Name != "HTTP-Proxy" {
		t.Fatalf("UpdateIndexerProxy: %+v, err=%v", updated, err)
	}

	// Indexers + Stats
	idx1, err := s.WriteQueries().InsertIndexerWithID(ctx, sqlc.InsertIndexerWithIDParams{
		ID:                      10,
		Kind:                    string(domain.IndexerKindNewznab),
		Name:                    "NZBgeek",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		SettingsJson:            `{}`,
		TagsJson:                `[]`,
	})
	if err != nil {
		t.Fatalf("InsertIndexerWithID 10: %v", err)
	}
	idx2, err := s.WriteQueries().InsertIndexerWithID(ctx, sqlc.InsertIndexerWithIDParams{
		ID:                      20,
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "1337x",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                30,
		SettingsJson:            `{}`,
		TagsJson:                `[]`,
	})
	if err != nil {
		t.Fatalf("InsertIndexerWithID 20: %v", err)
	}

	// FK check: stat for unknown indexer fails.
	if _, err := s.WriteQueries().CreateIndexerStat(ctx, sqlc.CreateIndexerStatParams{
		IndexerID:      99999,
		EventType:      string(domain.IndexerStatEventQuery),
		CategoriesJson: `[]`,
		Successful:     1,
		Date:           "2026-12-09T12:00:00Z",
	}); err == nil {
		t.Fatalf("expected FK violation for nonexistent indexer_id")
	}

	events := []sqlc.CreateIndexerStatParams{
		// Old event before window (should be excluded by since cutoff)
		{IndexerID: idx1.ID, EventType: "query", Query: "old", CategoriesJson: "[]", Successful: 1, ElapsedMs: 1000, ResultCount: 1, Date: "2026-12-01T00:00:00Z"},
		// Within window for idx1
		{IndexerID: idx1.ID, EventType: "query", Query: "Severance", CategoriesJson: "[5000]", Successful: 1, ElapsedMs: 100, ResultCount: 5, Date: "2026-12-09T10:00:00Z"},
		{IndexerID: idx1.ID, EventType: "query", Query: "Lost", CategoriesJson: "[5000]", Successful: 0, ElapsedMs: 200, ErrorMessage: "timeout", Date: "2026-12-09T11:00:00Z"},
		{IndexerID: idx1.ID, EventType: "rss", CategoriesJson: "[5000]", Successful: 1, ElapsedMs: 150, ResultCount: 20, Date: "2026-12-09T12:00:00Z"},
		{IndexerID: idx1.ID, EventType: "rss", CategoriesJson: "[5000]", Successful: 0, ElapsedMs: 350, ErrorMessage: "502", Date: "2026-12-09T13:00:00Z"},
		{IndexerID: idx1.ID, EventType: "grab", CategoriesJson: "[]", Successful: 1, ElapsedMs: 50, ResultCount: 1, Date: "2026-12-09T14:00:00Z"},
		{IndexerID: idx1.ID, EventType: "grab", CategoriesJson: "[]", Successful: 0, ElapsedMs: 50, ErrorMessage: "404", Date: "2026-12-09T15:00:00Z"},
	}
	for _, ev := range events {
		if _, err := s.WriteQueries().CreateIndexerStat(ctx, ev); err != nil {
			t.Fatalf("CreateIndexerStat: %v", err)
		}
	}

	since := "2026-12-08T00:00:00Z"
	summaries, err := s.ReadQueries().SummarizeIndexerStats(ctx, since)
	if err != nil {
		t.Fatalf("SummarizeIndexerStats: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 indexer summaries, got %d", len(summaries))
	}

	s1 := summaries[0]
	if s1.IndexerID != idx1.ID || s1.IndexerName != "NZBgeek" ||
		s1.NumberOfQueries != 1 || s1.NumberOfFailedQueries != 1 ||
		s1.NumberOfRssQueries != 1 || s1.NumberOfFailedRssQueries != 1 ||
		s1.NumberOfGrabs != 1 || s1.NumberOfFailedGrabs != 1 ||
		s1.AverageResponseTimeMs != 150 {
		t.Fatalf("unexpected summary for idx1: %+v", s1)
	}

	s2 := summaries[1]
	if s2.IndexerID != idx2.ID || s2.NumberOfQueries != 0 || s2.AverageResponseTimeMs != 0 {
		t.Fatalf("expected zeroed summary for idle idx2, got %+v", s2)
	}

	oneSummary, err := s.ReadQueries().GetIndexerStatsSummaryByIndexer(ctx, sqlc.GetIndexerStatsSummaryByIndexerParams{
		Date: since,
		ID:   idx1.ID,
	})
	if err != nil || oneSummary.NumberOfQueries != 1 || oneSummary.AverageResponseTimeMs != 150 {
		t.Fatalf("GetIndexerStatsSummaryByIndexer mismatch: %+v, err=%v", oneSummary, err)
	}

	pruned, err := s.WriteQueries().DeleteIndexerStatsBefore(ctx, since)
	if err != nil || pruned != 1 {
		t.Fatalf("expected 1 pruned old stat row, got %d, err=%v", pruned, err)
	}

	// Deleting indexer cascades its stats.
	if err := s.WriteQueries().DeleteIndexer(ctx, idx1.ID); err != nil {
		t.Fatalf("DeleteIndexer: %v", err)
	}
	remaining, err := s.ReadQueries().ListIndexerStatsByIndexer(ctx, sqlc.ListIndexerStatsByIndexerParams{
		IndexerID: idx1.ID,
		Limit:     10,
		Offset:    0,
	})
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected indexer_stats cascade deleted, got %+v, err=%v", remaining, err)
	}
}
