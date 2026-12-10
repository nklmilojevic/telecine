package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func insertTestSeries(t *testing.T, st *store.Store, p sqlc.CreateSeriesParams) sqlc.Series {
	t.Helper()
	if p.GenresJson == "" {
		p.GenresJson = `[]`
	}
	if p.RatingsJson == "" {
		p.RatingsJson = `{}`
	}
	if p.ImagesJson == "" {
		p.ImagesJson = `[]`
	}
	if p.OriginalLanguageID == 0 {
		p.OriginalLanguageID = int64(domain.LanguageEnglish.ID)
	}
	if p.AddedAt == "" {
		p.AddedAt = formatTimeUTC(time.Now().UTC())
	}
	row, err := st.WriteQueries().CreateSeries(context.Background(), p)
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}
	return row
}

func TestUpdateEpisodeFilePreservesSeasonNumberAndMultiEpisodeReleaseType(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	// Create a quality profile and series via store/service.
	qpRow, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV-HD",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":4,"name":"HDTV-720p"},"allowed":true},{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinFormatScore:        0,
		CutoffFormatScore:     0,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType: %v", err)
	}

	serRow := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           81189,
		Title:            "Breaking Bad",
		CleanTitle:       "breakingbad",
		SortTitle:        "breaking bad",
		TitleSlug:        "breaking-bad",
		SeriesType:       string(domain.SeriesTypeStandard),
		Status:           string(domain.SeriesStatusEnded),
		Monitored:        1,
		QualityProfileID: qpRow.ID,
		Path:             filepath.Join(h.rootDir, "Breaking Bad"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})

	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityHDTV720p})
	efRow, err := h.st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      serRow.ID,
		SeasonNumber:  2,
		RelativePath:  "Season 02/Breaking.Bad.S02E01E02.mkv",
		Path:          filepath.Join(h.rootDir, "Breaking Bad", "Season 02", "Breaking.Bad.S02E01E02.mkv"),
		Size:          1_500_000_000,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
		ReleaseGroup:  "ORIG",
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}

	// Link two episodes to the same episode file so it is a multi-episode file.
	for epNum := 1; epNum <= 2; epNum++ {
		if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      serRow.ID,
			TvdbID:        int64(9000 + epNum),
			SeasonNumber:  2,
			EpisodeNumber: int64(epNum),
			Title:         fmt.Sprintf("Ep %d", epNum),
			Monitored:     1,
			EpisodeFileID: sql.NullInt64{Int64: efRow.ID, Valid: true},
		}); err != nil {
			t.Fatalf("CreateEpisode %d: %v", epNum, err)
		}
	}

	// PUT /api/v3/episodefile/{id} updating releaseGroup must preserve seasonNumber=2
	// AND report releaseType="multiEpisode" (finding #7 and finding #14).
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/episodefile/%d", efRow.ID), map[string]any{
		"id":           efRow.ID,
		"releaseGroup": "UPDATED",
	}, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/episodefile/%d status=%d body=%s", efRow.ID, rec.Code, rec.Body.String())
	}
	var updated EpisodeFileResource
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if updated.SeasonNumber != 2 {
		t.Fatalf("expected seasonNumber=2 preserved, got %d", updated.SeasonNumber)
	}
	if updated.ReleaseGroup != "UPDATED" {
		t.Fatalf("expected releaseGroup=UPDATED, got %q", updated.ReleaseGroup)
	}
	if updated.ReleaseType != "multiEpisode" {
		t.Fatalf("expected releaseType=multiEpisode, got %q", updated.ReleaseType)
	}

	// Verify DB row also kept season_number = 2.
	dbRow, err := h.st.ReadQueries().GetEpisodeFile(ctx, efRow.ID)
	if err != nil {
		t.Fatalf("GetEpisodeFile: %v", err)
	}
	if dbRow.SeasonNumber != 2 {
		t.Fatalf("DB season_number = %d, want 2", dbRow.SeasonNumber)
	}
}

func TestSonarrRejectsMovieProfilesCustomFormatsAndRootFolders(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	movieSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{{
		Spec: domain.ReleaseTitleSpecification{Name: "Title", Pattern: "REMUX"},
	}})
	movieCF, err := h.st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "MovieOnlyCF",
		MediaType:          string(domain.MediaTypeMovie),
		SpecificationsJson: string(movieSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormatWithMediaType movie: %v", err)
	}

	seriesSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{{
		Spec: domain.ReleaseTitleSpecification{Name: "Title", Pattern: "WEB"},
	}})
	seriesCF, err := h.st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "SeriesCF",
		MediaType:          string(domain.MediaTypeSeries),
		SpecificationsJson: string(seriesSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormatWithMediaType series: %v", err)
	}

	movieQP, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "MovieOnlyQP",
		MediaType:             string(domain.MediaTypeMovie),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType movie: %v", err)
	}

	movieDir := filepath.Join(t.TempDir(), "movies")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	movieRF, err := h.st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       movieDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeMovie),
		CreatedAt:  formatTimeUTC(h.now),
		UpdatedAt:  formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateRootFolderWithMediaType movie: %v", err)
	}

	// Single-item Custom Format GET/PUT/DELETE must return 404 for movie CF.
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/customformat/%d", movieCF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET movie CF status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/customformat/%d", movieCF.ID), map[string]any{
		"id":   movieCF.ID,
		"name": "Hacked",
		"specifications": []map[string]any{{
			"name":           "S1",
			"implementation": "ReleaseTitleSpecification",
			"fields":         []map[string]any{{"name": "value", "value": "x265"}},
		}},
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT movie CF status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/customformat/%d", movieCF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE movie CF status=%d, want 404", rec.Code)
	}

	// Bulk PUT with movie CF ID must return 404 and roll back.
	tr := true
	if rec := h.doRaw(t, http.MethodPut, "/api/v3/customformat/bulk", customFormatBulkRequest{
		IDs:                             []int64{seriesCF.ID, movieCF.ID},
		IncludeCustomFormatWhenRenaming: &tr,
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT /customformat/bulk with movie CF status=%d, want 404", rec.Code)
	}
	unchanged, err := h.st.ReadQueries().GetCustomFormat(ctx, seriesCF.ID)
	if err != nil || unchanged.IncludeCustomFormatWhenRenaming != seriesCF.IncludeCustomFormatWhenRenaming {
		t.Fatalf("bulk update did not preserve series format: row=%+v err=%v", unchanged, err)
	}
	// Bulk DELETE with movie CF + series CF must NOT delete movie CF, while deleting series CF.
	if rec := h.doRaw(t, http.MethodDelete, "/api/v3/customformat/bulk", customFormatBulkRequest{
		IDs: []int64{seriesCF.ID, movieCF.ID},
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("DELETE /customformat/bulk status=%d, want 200", rec.Code)
	}
	if _, err := h.st.ReadQueries().GetCustomFormat(ctx, movieCF.ID); err != nil {
		t.Fatalf("movie CF was deleted via Sonarr bulk delete: %v", err)
	}
	if _, err := h.st.ReadQueries().GetCustomFormat(ctx, seriesCF.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("series CF should have been deleted via Sonarr bulk delete, got err=%v (want sql.ErrNoRows)", err)
	}

	// Quality Profile GET/PUT/DELETE must return 404 for movie QP.
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/qualityprofile/%d", movieQP.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET movie QP status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualityprofile/%d", movieQP.ID), map[string]any{
		"id":   movieQP.ID,
		"name": "HackedQP",
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT movie QP status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/qualityprofile/%d", movieQP.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE movie QP status=%d, want 404", rec.Code)
	}
	if _, err := h.st.ReadQueries().GetQualityProfile(ctx, movieQP.ID); err != nil {
		t.Fatalf("movie QP was deleted via Sonarr API: %v", err)
	}

	// Root Folder GET/DELETE must return 404 for movie root folder (finding #11).
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/rootfolder/%d", movieRF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET movie rootfolder status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/rootfolder/%d", movieRF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE movie rootfolder status=%d, want 404", rec.Code)
	}
	if _, err := h.st.ReadQueries().GetRootFolder(ctx, movieRF.ID); err != nil {
		t.Fatalf("movie rootfolder was deleted via Sonarr API: %v", err)
	}
}

func TestGetReleasesUsesProxyAwareDefaultFactoryWhenNoCustomFactoryInjected(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Start an HTTP proxy server that records requests and serves a minimal Torznab XML response.
	var proxyHits, capsHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		if r.URL.Query().Get("t") == "caps" {
			capsHits.Add(1)
			_, _ = w.Write([]byte(`<caps><searching><tv-search available="yes" supportedParams="q,season,ep"/></searching></caps>`))
			return
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <item>
      <title>Breaking.Bad.S01E01.1080p.BluRay.x264-PROXY</title>
      <guid>guid-proxy-1</guid>
      <link>http://indexer.invalid/dl/1.torrent</link>
      <size>1500000000</size>
      <torznab:attr name="seeders" value="25"/>
      <torznab:attr name="peers" value="30"/>
    </item>
  </channel>
</rss>`))
	}))
	defer proxySrv.Close()

	u, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("url.Parse proxySrv: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse proxy port: %v", err)
	}

	// Register global tagless HTTP proxy pointing at proxySrv.
	proxySettings, _ := json.Marshal(map[string]any{"host": u.Hostname(), "port": port})
	if _, err := st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindHTTP),
		Name:         "LocalHTTPProxy",
		TagsJson:     `[]`,
		SettingsJson: string(proxySettings),
	}); err != nil {
		t.Fatalf("CreateIndexerProxy: %v", err)
	}

	// Register an indexer pointing to an unroutable host — it only succeeds if routed through proxySrv!
	idxSettings, _ := json.Marshal(domain.TorznabSettings{
		BaseURL:    "http://indexer.invalid",
		APIPath:    "/api",
		APIKey:     "key",
		Categories: []int{5000},
	})
	idxRow, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "ProxiedIndexer",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                `[]`,
		SettingsJson:            string(idxSettings),
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}

	qpRow, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType: %v", err)
	}
	serRow := insertTestSeries(t, st, sqlc.CreateSeriesParams{
		TvdbID:           81189,
		Title:            "Breaking Bad",
		CleanTitle:       "breakingbad",
		SortTitle:        "breaking bad",
		TitleSlug:        "breaking-bad",
		SeriesType:       string(domain.SeriesTypeStandard),
		Status:           string(domain.SeriesStatusEnded),
		Monitored:        1,
		QualityProfileID: qpRow.ID,
		Path:             filepath.Join(tmpDir, "Breaking Bad"),
		RootFolderPath:   tmpDir,
	})
	epRow, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      serRow.ID,
		TvdbID:        1001,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "Pilot",
		Monitored:     1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode: %v", err)
	}

	cfg := config.Default()
	cfg.APIKey = "sonarr-proxy-test-key"
	// Deliberately do NOT inject IndexerFactory.
	srv, err := NewServer(ServerConfig{
		Config: &cfg,
		Store:  st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v3/release?episodeId=%d", epRow.ID), nil)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/release status=%d body=%s", rec.Code, rec.Body.String())
	}
	if proxyHits.Load() == 0 {
		t.Fatalf("expected indexer request to be routed through HTTP proxy, got 0 hits")
	}
	var releases []ReleaseResource
	if err := json.Unmarshal(rec.Body.Bytes(), &releases); err != nil {
		t.Fatalf("decode releases: %v", err)
	}
	if len(releases) != 1 || !strings.Contains(releases[0].Title, "PROXY") {
		t.Fatalf("expected proxied release, got %+v", releases)
	}

	idx, err := srv.getIndexer(ctx, idxRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(indexerToResource(idx))
	if err != nil {
		t.Fatal(err)
	}
	testReq := httptest.NewRequest(http.MethodPost, "/api/v3/indexer/test", strings.NewReader(string(body)))
	testReq.Header.Set("X-Api-Key", cfg.APIKey)
	testReq.Header.Set("Content-Type", "application/json")
	testRec := httptest.NewRecorder()
	srv.ServeHTTP(testRec, testReq)
	if testRec.Code != http.StatusNoContent || capsHits.Load() != 1 {
		t.Fatalf("POST indexer/test: status %d, proxied caps requests %d, body %s", testRec.Code, capsHits.Load(), testRec.Body.String())
	}

	testAllReq := httptest.NewRequest(http.MethodPost, "/api/v3/indexer/testall", nil)
	testAllReq.Header.Set("X-Api-Key", cfg.APIKey)
	testAllRec := httptest.NewRecorder()
	srv.ServeHTTP(testAllRec, testAllReq)
	var results []ProviderTestAllResult
	if err := json.Unmarshal(testAllRec.Body.Bytes(), &results); testAllRec.Code != http.StatusOK || err != nil ||
		len(results) != 1 || !results[0].IsValid || results[0].ID != idxRow.ID || capsHits.Load() != 2 {
		t.Fatalf("POST indexer/testall: status %d, proxied caps requests %d, body %s", testAllRec.Code, capsHits.Load(), testAllRec.Body.String())
	}
}

func TestSearchMapperAndGrabResolveDailyAnimeSceneMultiSeasonAndOriginalTitle(t *testing.T) {
	t.Parallel()

	intPtr := func(v int) *int { return &v }
	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	// 1) Daily show matching
	dailySer := domain.Series{
		ID:            10,
		Title:         "The Daily Show",
		OriginalTitle: "Daily Show Original",
		CleanTitle:    "thedailyshow",
		SeriesType:    domain.SeriesTypeDaily,
	}
	dailyEps := []domain.Episode{
		{ID: 101, SeriesID: 10, SeasonNumber: 2026, EpisodeNumber: 12, AirDate: "2026-05-14"},
		{ID: 102, SeriesID: 10, SeasonNumber: 2026, EpisodeNumber: 13, AirDate: "2026-05-15"},
	}
	dailyMapper := buildSearchEpisodeMapper(dailySer, dailyEps, nil)
	dailyParsed := parser.ParseEpisodeTitleDetailed("The.Daily.Show.2026.05.14.1080p.WEB-DL-GRP")
	dailyRemote, err := dailyMapper(dailyParsed, domain.ReleaseInfo{}, decision.EpisodeDecisionContext{})
	if err != nil {
		t.Fatalf("dailyMapper: %v", err)
	}
	if len(dailyRemote.Episodes) != 1 || dailyRemote.Episodes[0].ID != 101 {
		t.Fatalf("daily match failed: got %+v", dailyRemote.Episodes)
	}

	// 2) Anime absolute numbering + OriginalTitle matching
	animeSer := domain.Series{
		ID:                20,
		Title:             "Attack on Titan",
		OriginalTitle:     "Shingeki no Kyojin",
		CleanTitle:        "attackontitan",
		SeriesType:        domain.SeriesTypeAnime,
		UseSceneNumbering: true,
	}
	animeEps := []domain.Episode{
		{ID: 201, SeriesID: 20, SeasonNumber: 2, EpisodeNumber: 1, AbsoluteEpisodeNumber: intPtr(26)},
		{ID: 202, SeriesID: 20, SeasonNumber: 2, EpisodeNumber: 2, AbsoluteEpisodeNumber: intPtr(27), SceneAbsoluteEpisodeNumber: intPtr(127)},
	}
	animeMapper := buildSearchEpisodeMapper(animeSer, animeEps, nil)
	animeParsed := parser.ParseEpisodeTitleDetailed("[SubsPlease] Shingeki no Kyojin - 26 (1080p).mkv")
	animeRemote, err := animeMapper(animeParsed, domain.ReleaseInfo{}, decision.EpisodeDecisionContext{})
	if err != nil {
		t.Fatalf("animeMapper: %v", err)
	}
	if len(animeRemote.Episodes) != 1 || animeRemote.Episodes[0].ID != 201 {
		t.Fatalf("anime absolute + OriginalTitle match failed: got %+v", animeRemote.Episodes)
	}
	// Scene absolute number
	animeSceneParsed := parser.ParseEpisodeTitleDetailed("[SubsPlease] Attack on Titan - 127 (1080p).mkv")
	animeSceneRemote, err := animeMapper(animeSceneParsed, domain.ReleaseInfo{}, decision.EpisodeDecisionContext{})
	if err != nil {
		t.Fatalf("animeMapper scene abs: %v", err)
	}
	if len(animeSceneRemote.Episodes) != 1 || animeSceneRemote.Episodes[0].ID != 202 {
		t.Fatalf("anime scene absolute match failed: got %+v", animeSceneRemote.Episodes)
	}

	// 3) Standard UseSceneNumbering + multi-season pack
	stdSer := domain.Series{
		ID:                30,
		Title:             "American Dad",
		CleanTitle:        "americandad",
		SeriesType:        domain.SeriesTypeStandard,
		UseSceneNumbering: true,
	}
	stdEps := []domain.Episode{
		{ID: 301, SeriesID: 30, SeasonNumber: 1, EpisodeNumber: 1},
		{ID: 302, SeriesID: 30, SeasonNumber: 2, EpisodeNumber: 1, SceneSeasonNumber: intPtr(3), SceneEpisodeNumber: intPtr(5)},
		{ID: 303, SeriesID: 30, SeasonNumber: 3, EpisodeNumber: 1},
	}
	stdMapper := buildSearchEpisodeMapper(stdSer, stdEps, nil)
	sceneParsed := parser.ParseEpisodeTitleDetailed("American.Dad.S03E05.1080p.WEB-DL-GRP")
	sceneRemote, err := stdMapper(sceneParsed, domain.ReleaseInfo{}, decision.EpisodeDecisionContext{})
	if err != nil {
		t.Fatalf("stdMapper scene: %v", err)
	}
	if len(sceneRemote.Episodes) != 1 || sceneRemote.Episodes[0].ID != 302 {
		t.Fatalf("scene S03E05 match failed: got %+v", sceneRemote.Episodes)
	}

	multiSeasonParsed := parser.ParseEpisodeTitleDetailed("American.Dad.S01-S02.1080p.BluRay-PACK")
	multiRemote, err := stdMapper(multiSeasonParsed, domain.ReleaseInfo{}, decision.EpisodeDecisionContext{})
	if err != nil {
		t.Fatalf("stdMapper multi-season: %v", err)
	}
	if len(multiRemote.Episodes) != 2 {
		t.Fatalf("multi-season pack expected 2 episodes (S01+S02), got %+v", multiRemote.Episodes)
	}
	gotMultiIDs := map[int64]bool{}
	for _, ep := range multiRemote.Episodes {
		gotMultiIDs[ep.ID] = true
	}
	if !gotMultiIDs[301] || !gotMultiIDs[302] || len(gotMultiIDs) != 2 {
		t.Fatalf("multi-season pack episode IDs = %+v, want {301, 302}", gotMultiIDs)
	}

	// 4) Also verify resolveSeriesAndEpisodesForGrab via DB with OriginalTitle + multi-season pack + anime
	qpRow, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "AnimeQP",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	dbAnime := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:            267440,
		Title:             "Attack on Titan",
		OriginalTitle:     "Shingeki no Kyojin",
		CleanTitle:        "attackontitan",
		SortTitle:         "attack on titan",
		TitleSlug:         "attack-on-titan",
		SeriesType:        string(domain.SeriesTypeAnime),
		Status:            string(domain.SeriesStatusEnded),
		Monitored:         1,
		UseSceneNumbering: 1,
		QualityProfileID:  qpRow.ID,
		Path:              filepath.Join(h.rootDir, "Attack on Titan"),
		RootFolderPath:    h.rootDir,
		AddedAt:           formatTimeUTC(h.now),
	})
	epS1, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      dbAnime.ID,
		TvdbID:        5000,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "To You, in 2000 Years",
		Monitored:     1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode anime S1: %v", err)
	}
	epAbs, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:              dbAnime.ID,
		TvdbID:                5001,
		SeasonNumber:          2,
		EpisodeNumber:         1,
		AbsoluteEpisodeNumber: sql.NullInt64{Int64: 26, Valid: true},
		Title:                 "Beast Titan",
		Monitored:             1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode anime S2: %v", err)
	}
	if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      dbAnime.ID,
		TvdbID:        5002,
		SeasonNumber:  3,
		EpisodeNumber: 1,
		Title:         "Smoke Signal",
		Monitored:     1,
	}); err != nil {
		t.Fatalf("CreateEpisode anime S3: %v", err)
	}

	resolvedSer, resolvedEps, err := h.srv.resolveSeriesAndEpisodesForGrab(ctx, ReleaseResource{}, domain.ReleaseInfo{
		Title: "[SubsPlease] Shingeki no Kyojin - 26 (1080p).mkv",
	})
	if err != nil {
		t.Fatalf("resolveSeriesAndEpisodesForGrab: %v", err)
	}
	if resolvedSer.ID != dbAnime.ID || len(resolvedEps) != 1 || resolvedEps[0].ID != epAbs.ID {
		t.Fatalf("grab resolution failed: ser=%d eps=%+v", resolvedSer.ID, resolvedEps)
	}

	packSer, packEps, err := h.srv.resolveSeriesAndEpisodesForGrab(ctx, ReleaseResource{}, domain.ReleaseInfo{
		Title: "Shingeki.no.Kyojin.S01-S02.1080p.BluRay-PACK",
	})
	if err != nil {
		t.Fatalf("resolveSeriesAndEpisodesForGrab multi-season pack: %v", err)
	}
	if packSer.ID != dbAnime.ID || len(packEps) != 2 {
		t.Fatalf("multi-season grab resolution: ser=%d eps=%+v, want series %d with 2 episodes", packSer.ID, packEps, dbAnime.ID)
	}
	gotPackIDs := map[int64]bool{}
	for _, ep := range packEps {
		gotPackIDs[ep.ID] = true
	}
	if !gotPackIDs[epS1.ID] || !gotPackIDs[epAbs.ID] || len(gotPackIDs) != 2 {
		t.Fatalf("multi-season grab episode IDs = %+v, want {%d, %d}", gotPackIDs, epS1.ID, epAbs.ID)
	}
}

func TestUpdateImportExclusionTransactionalAndMapsUniqueConstraint(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	ex1, err := h.st.WriteQueries().CreateSeriesImportExclusion(ctx, sqlc.CreateSeriesImportExclusionParams{
		TvdbID: 11111,
		Title:  "Show One",
	})
	if err != nil {
		t.Fatalf("CreateSeriesImportExclusion 1: %v", err)
	}
	if _, err := h.st.WriteQueries().CreateSeriesImportExclusion(ctx, sqlc.CreateSeriesImportExclusionParams{
		TvdbID: 22222,
		Title:  "Show Two",
	}); err != nil {
		t.Fatalf("CreateSeriesImportExclusion 2: %v", err)
	}

	// Updating ex1 to duplicate ex2's tvdbId must fail with 400 and MUST NOT delete ex1!
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/importlistexclusion/%d", ex1.ID), ImportListExclusionResource{
		ID:     ex1.ID,
		TVDBID: 22222,
		Title:  "Conflicting Show",
	}, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT duplicate importlistexclusion status=%d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// Verify ex1 still exists intact with its original tvdbId and title.
	stillThere, err := h.st.ReadQueries().GetSeriesImportExclusion(ctx, ex1.ID)
	if err != nil {
		t.Fatalf("original import exclusion was deleted after failed update: %v", err)
	}
	if stillThere.TvdbID != 11111 || stillThere.Title != "Show One" {
		t.Fatalf("original import exclusion mutated: %+v", stillThere)
	}

	// Valid in-place update must return 202 and update both fields preserving ID.
	okRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/importlistexclusion/%d", ex1.ID), ImportListExclusionResource{
		ID:     ex1.ID,
		TVDBID: 33333,
		Title:  "Show One Updated",
	}, true)
	if okRec.Code != http.StatusAccepted {
		t.Fatalf("PUT valid importlistexclusion status=%d, want 202 (body=%s)", okRec.Code, okRec.Body.String())
	}
	var updated ImportListExclusionResource
	if err := json.Unmarshal(okRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated exclusion: %v", err)
	}
	if updated.ID != ex1.ID || updated.TVDBID != 33333 || updated.Title != "Show One Updated" {
		t.Fatalf("unexpected updated exclusion: %+v", updated)
	}
	persisted, err := h.st.ReadQueries().GetSeriesImportExclusion(ctx, ex1.ID)
	if err != nil || persisted.TvdbID != 33333 || persisted.Title != "Show One Updated" {
		t.Fatalf("persisted exclusion after PUT: row=%+v err=%v", persisted, err)
	}

	// Non-existent ID must return 404.
	missingRec := h.doRaw(t, http.MethodPut, "/api/v3/importlistexclusion/99999", ImportListExclusionResource{
		ID:     99999,
		TVDBID: 44444,
		Title:  "Ghost Show",
	}, true)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("PUT missing importlistexclusion status=%d, want 404 (body=%s)", missingRec.Code, missingRec.Body.String())
	}
}

func TestSonarrQualitySourceNumericIDs(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")

	// Check /api/v3/customformat/schema has Sonarr source IDs 0..7.
	schemaRec := h.doRaw(t, http.MethodGet, "/api/v3/customformat/schema", nil, true)
	if schemaRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/customformat/schema status=%d", schemaRec.Code)
	}
	var schemas []CustomFormatSpecificationSchema
	if err := json.Unmarshal(schemaRec.Body.Bytes(), &schemas); err != nil {
		t.Fatalf("decode schemas: %v", err)
	}
	var srcSchema *CustomFormatSpecificationSchema
	for i := range schemas {
		if schemas[i].Implementation == string(domain.CustomFormatSpecSource) {
			srcSchema = &schemas[i]
			break
		}
	}
	if srcSchema == nil || len(srcSchema.Fields) == 0 {
		t.Fatalf("SourceSpecification schema not found")
	}
	defaultSrc, ok := srcSchema.Fields[0].Value.(float64)
	if !ok || defaultSrc != 6 {
		t.Fatalf("expected default Bluray source value=6 (Sonarr ID), got %v (%T)", srcSchema.Fields[0].Value, srcSchema.Fields[0].Value)
	}
	wantOptions := []SelectOptionResource{
		{Value: float64(0), Name: "Unknown", Order: 0},
		{Value: float64(1), Name: "Television", Order: 1},
		{Value: float64(2), Name: "TelevisionRaw", Order: 2},
		{Value: float64(3), Name: "Web", Order: 3},
		{Value: float64(4), Name: "WebRip", Order: 4},
		{Value: float64(5), Name: "DVD", Order: 5},
		{Value: float64(6), Name: "Bluray", Order: 6},
		{Value: float64(7), Name: "BlurayRaw", Order: 7},
	}
	if !reflect.DeepEqual(srcSchema.Fields[0].SelectOptions, wantOptions) {
		t.Fatalf("SourceSpecification SelectOptions = %#v, want %#v", srcSchema.Fields[0].SelectOptions, wantOptions)
	}

	// Round-trip POST/GET with Sonarr numeric IDs: 1=Television, 2=TelevisionRaw, 3=Web, 4=WebRip, 5=DVD, 6=Bluray, 7=BlurayRaw
	cases := []struct {
		id         int
		wantSource domain.QualitySource
		wantOutID  int
	}{
		{id: 1, wantSource: domain.QualitySourceTV, wantOutID: 1},
		{id: 2, wantSource: domain.QualitySourceTVRaw, wantOutID: 2},
		{id: 3, wantSource: domain.QualitySourceWEBDL, wantOutID: 3},
		{id: 4, wantSource: domain.QualitySourceWEBRip, wantOutID: 4},
		{id: 5, wantSource: domain.QualitySourceDVD, wantOutID: 5},
		{id: 6, wantSource: domain.QualitySourceBluray, wantOutID: 6},
		{id: 7, wantSource: domain.QualitySourceBlurayRaw, wantOutID: 7},
	}

	var storedSpecs = make(map[int]domain.SourceSpecification)
	for _, tc := range cases {
		rec := h.doRaw(t, http.MethodPost, "/api/v3/customformat", map[string]any{
			"name": fmt.Sprintf("SrcCF-%d", tc.id),
			"specifications": []map[string]any{{
				"name":           "Source",
				"implementation": "SourceSpecification",
				"fields":         []map[string]any{{"name": "value", "value": tc.id}},
			}},
		}, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST CF source id=%d status=%d body=%s", tc.id, rec.Code, rec.Body.String())
		}
		var created CustomFormatResource
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatalf("decode CF: %v", err)
		}
		rawVal, ok := created.Specifications[0].Fields[0].Value.(float64)
		if !ok {
			t.Fatalf("source id=%d returned non-numeric value %T (%v)", tc.id, created.Specifications[0].Fields[0].Value, created.Specifications[0].Fields[0].Value)
		}
		if rawVal != float64(tc.wantOutID) {
			t.Fatalf("source id=%d returned value=%v, want %d", tc.id, rawVal, tc.wantOutID)
		}
		// Verify stored domain spec has the exact expected QualitySource.
		row, err := h.st.ReadQueries().GetCustomFormat(context.Background(), created.ID)
		if err != nil {
			t.Fatalf("GetCustomFormat: %v", err)
		}
		cf, err := customFormatFromSQLC(row)
		if err != nil {
			t.Fatalf("customFormatFromSQLC: %v", err)
		}
		spec, ok := cf.Specifications[0].Spec.(domain.SourceSpecification)
		if !ok {
			t.Fatalf("expected SourceSpecification, got %T", cf.Specifications[0].Spec)
		}
		if spec.Source != tc.wantSource {
			t.Fatalf("source id=%d stored domain source=%q, want %q", tc.id, spec.Source, tc.wantSource)
		}
		storedSpecs[tc.id] = spec
	}

	// Verify string aliases televisionRaw / blurayRaw round-trip to 2 and 7.
	for _, tc := range []struct {
		rawName string
		wantID  int
	}{
		{rawName: "televisionRaw", wantID: 2},
		{rawName: "blurayRaw", wantID: 7},
	} {
		rec := h.doRaw(t, http.MethodPost, "/api/v3/customformat", map[string]any{
			"name": "Str-" + tc.rawName,
			"specifications": []map[string]any{{
				"name":           "Source",
				"implementation": "SourceSpecification",
				"fields":         []map[string]any{{"name": "value", "value": tc.rawName}},
			}},
		}, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST CF source %q status=%d body=%s", tc.rawName, rec.Code, rec.Body.String())
		}
		var created CustomFormatResource
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatalf("decode CF: %v", err)
		}
		rawVal, ok := created.Specifications[0].Fields[0].Value.(float64)
		if !ok || rawVal != float64(tc.wantID) {
			t.Fatalf("string source %q returned value=%v (%T), want %d", tc.rawName, created.Specifications[0].Fields[0].Value, created.Specifications[0].Fields[0].Value, tc.wantID)
		}
	}

	// Verify evaluator distinguishes raw vs non-raw TV and Blu-ray releases.
	eval := customformat.NewEvaluator()
	hdtvIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityHDTV1080p}}
	rawHDIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityRAWHD}}
	blurayIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityBluray1080p}}
	remuxIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityRemux1080p}}
	brdiskIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityBRDISK}}

	evalChecks := []struct {
		name  string
		spec  domain.SourceSpecification
		input customformat.Input
		want  bool
	}{
		{"Television matches HDTV", storedSpecs[1], hdtvIn, true},
		{"Television does not match RawHD", storedSpecs[1], rawHDIn, false},
		{"TelevisionRaw matches RawHD", storedSpecs[2], rawHDIn, true},
		{"TelevisionRaw does not match HDTV", storedSpecs[2], hdtvIn, false},
		{"Bluray matches Bluray", storedSpecs[6], blurayIn, true},
		{"Bluray does not match Remux", storedSpecs[6], remuxIn, false},
		{"Bluray does not match BRDisk", storedSpecs[6], brdiskIn, false},
		{"BlurayRaw matches Remux", storedSpecs[7], remuxIn, true},
		{"BlurayRaw matches BRDisk", storedSpecs[7], brdiskIn, true},
		{"BlurayRaw does not match Bluray", storedSpecs[7], blurayIn, false},
	}
	for _, ec := range evalChecks {
		got, err := eval.EvaluateSpec(ec.spec, ec.input)
		if err != nil {
			t.Fatalf("%s: EvaluateSpec error: %v", ec.name, err)
		}
		if got != ec.want {
			t.Fatalf("%s: EvaluateSpec() = %v, want %v", ec.name, got, ec.want)
		}
	}

	// Radarr-only numeric IDs and movie-only source names must be rejected in Sonarr.
	for _, badVal := range []any{9, "cam", "telesync", "telecine", "workprint"} {
		badRec := h.doRaw(t, http.MethodPost, "/api/v3/customformat", map[string]any{
			"name": fmt.Sprintf("BadRadarrSrc-%v", badVal),
			"specifications": []map[string]any{{
				"name":           "Source",
				"implementation": "SourceSpecification",
				"fields":         []map[string]any{{"name": "value", "value": badVal}},
			}},
		}, true)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for non-Sonarr source %v, got %d (%s)", badVal, badRec.Code, badRec.Body.String())
		}
	}
}

func TestWantedCutoffMonitoredFalseExcludesMonitoredEpisodes(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	qpRow, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "CutoffQP",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":4,"name":"HDTV-720p"},"allowed":true},{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	serRow := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           70001,
		Title:            "Cutoff Show",
		CleanTitle:       "cutoffshow",
		SortTitle:        "cutoff show",
		TitleSlug:        "cutoff-show",
		SeriesType:       string(domain.SeriesTypeStandard),
		Status:           string(domain.SeriesStatusContinuing),
		Monitored:        1,
		QualityProfileID: qpRow.ID,
		Path:             filepath.Join(h.rootDir, "Cutoff Show"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})

	qJSON, err := json.Marshal(domain.QualityModel{Quality: domain.QualityHDTV720p})
	if err != nil {
		t.Fatalf("marshal quality: %v", err)
	}
	efMon, err := h.st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      serRow.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/S01E01.mkv",
		Path:          filepath.Join(h.rootDir, "Cutoff Show", "Season 01", "S01E01.mkv"),
		Size:          500,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile monitored: %v", err)
	}
	efUnmon, err := h.st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      serRow.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/S01E02.mkv",
		Path:          filepath.Join(h.rootDir, "Cutoff Show", "Season 01", "S01E02.mkv"),
		Size:          500,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile unmonitored: %v", err)
	}

	monEp, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      serRow.ID,
		TvdbID:        71001,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "Monitored Ep",
		Monitored:     1,
		EpisodeFileID: sql.NullInt64{Int64: efMon.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode monitored: %v", err)
	}
	unmonEp, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      serRow.ID,
		TvdbID:        71002,
		SeasonNumber:  1,
		EpisodeNumber: 2,
		Title:         "Unmonitored Ep",
		Monitored:     0,
		EpisodeFileID: sql.NullInt64{Int64: efUnmon.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode unmonitored: %v", err)
	}

	// monitored=false must exclude monEp and include unmonEp.
	rec := h.doRaw(t, http.MethodGet, "/api/v3/wanted/cutoff?monitored=false", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /wanted/cutoff?monitored=false status=%d body=%s", rec.Code, rec.Body.String())
	}
	var page PagingResource[EpisodeResource]
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(page.Records) != 1 || page.Records[0].ID != unmonEp.ID {
		t.Fatalf("monitored=false expected only unmonEp (%d), got %+v (monEp=%d)", unmonEp.ID, page.Records, monEp.ID)
	}
}

func TestPostCommandLocationIncludesURLBaseAndPaginateSliceOverflowGuard(t *testing.T) {
	t.Parallel()

	// Finding #16: Location header includes normalized urlBase across prefix formats (including //media).
	for _, tc := range []struct {
		prefix   string
		reqPath  string
		wantBase string
	}{
		{prefix: "/sonarr", reqPath: "/sonarr/api/v3/command", wantBase: "/sonarr"},
		{prefix: "sonarr", reqPath: "/sonarr/api/v3/command", wantBase: "/sonarr"},
		{prefix: "sonarr/", reqPath: "/sonarr/api/v3/command", wantBase: "/sonarr"},
		{prefix: "/sonarr/", reqPath: "/sonarr/api/v3/command", wantBase: "/sonarr"},
		{prefix: "//media", reqPath: "/media/api/v3/command", wantBase: "/media"},
	} {
		h := newSonarrTestHarness(t, tc.prefix)
		rec := h.doRaw(t, http.MethodPost, tc.reqPath, map[string]any{
			"name": "RssSync",
		}, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("prefix=%q: POST %s status=%d body=%s", tc.prefix, tc.reqPath, rec.Code, rec.Body.String())
		}
		var cmd CommandResource
		if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil {
			t.Fatalf("decode cmd: %v", err)
		}
		wantLoc := fmt.Sprintf("%s/api/v3/command/%d", tc.wantBase, cmd.ID)
		if gotLoc := rec.Header().Get("Location"); gotLoc != wantLoc {
			t.Fatalf("prefix=%q: Location header = %q, want %q", tc.prefix, gotLoc, wantLoc)
		}
	}

	// Finding #17: paginateSlice handles page = math.MaxInt without integer overflow.
	res := paginateSlice([]int{1, 2, 3}, PagingParams{Page: math.MaxInt, PageSize: 20})
	if res.TotalRecords != 3 || len(res.Records) != 0 {
		t.Fatalf("paginateSlice(MaxInt) unexpected result: %+v", res)
	}
	emptyRes := paginateSlice([]int{}, PagingParams{Page: math.MaxInt, PageSize: 20})
	if emptyRes.TotalRecords != 0 || len(emptyRes.Records) != 0 {
		t.Fatalf("paginateSlice(empty, MaxInt) unexpected result: %+v", emptyRes)
	}
}

func TestListSeriesBulkHydrationMatchesSingleSeries(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	// Empty library must return [] (never JSON null) without errors.
	emptyRec := h.doRaw(t, http.MethodGet, "/api/v3/series", nil, true)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty GET /api/v3/series status=%d body=%s", emptyRec.Code, emptyRec.Body.String())
	}
	var emptyListed []SeriesResource
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &emptyListed); err != nil {
		t.Fatalf("decode empty list: %v", err)
	}
	if emptyListed == nil || len(emptyListed) != 0 {
		t.Fatalf("expected [] on empty library, got %s", emptyRec.Body.String())
	}

	qpRow, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "BulkQP",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	futureAirUTC := h.now.Add(48 * time.Hour).UTC().Format(time.RFC3339)
	earlierAir := h.now.Add(24 * time.Hour).UTC()
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	var ids []int64
	for i := 1; i <= 3; i++ {
		ser := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
			TvdbID:           int64(80000 + i),
			Title:            fmt.Sprintf("Show %d", i),
			CleanTitle:       fmt.Sprintf("show%d", i),
			SortTitle:        fmt.Sprintf("show %d", i),
			TitleSlug:        fmt.Sprintf("show-%d", i),
			SeriesType:       string(domain.SeriesTypeStandard),
			Status:           string(domain.SeriesStatusContinuing),
			Monitored:        1,
			QualityProfileID: qpRow.ID,
			Path:             filepath.Join(h.rootDir, fmt.Sprintf("Show %d", i)),
			RootFolderPath:   h.rootDir,
			AddedAt:          formatTimeUTC(h.now),
		})
		ids = append(ids, ser.ID)
		for _, sn := range []int64{1, 2} {
			if _, err := h.st.WriteQueries().UpsertSeason(ctx, sqlc.UpsertSeasonParams{
				SeriesID:     ser.ID,
				SeasonNumber: sn,
				Monitored:    1,
			}); err != nil {
				t.Fatalf("UpsertSeason %d/%d: %v", i, sn, err)
			}
		}
		ef, err := h.st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
			SeriesID:      ser.ID,
			SeasonNumber:  1,
			RelativePath:  fmt.Sprintf("Season 01/Show%d.S01E01.mkv", i),
			Path:          filepath.Join(h.rootDir, fmt.Sprintf("Show %d", i), "Season 01", "S01E01.mkv"),
			Size:          int64(i * 1000),
			ReleaseGroup:  fmt.Sprintf("GRP%d", i),
			DateAdded:     formatTimeUTC(h.now),
			QualityJson:   string(qJSON),
			LanguagesJson: `[{"id":1,"name":"English"}]`,
		})
		if err != nil {
			t.Fatalf("CreateEpisodeFile %d: %v", i, err)
		}
		// Seed i distinct aired monitored episodes in Season 1 with RFC3339 air_date_utc.
		for epNum := 1; epNum <= i; epNum++ {
			var efNull sql.NullInt64
			if epNum == 1 {
				efNull = sql.NullInt64{Int64: ef.ID, Valid: true}
			}
			if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
				SeriesID:      ser.ID,
				TvdbID:        int64(81000 + i*100 + epNum),
				SeasonNumber:  1,
				EpisodeNumber: int64(epNum),
				Title:         fmt.Sprintf("Ep %d", epNum),
				Monitored:     1,
				AirDate:       fmt.Sprintf("2026-01-%02d", epNum),
				AirDateUtc:    sql.NullString{String: fmt.Sprintf("2026-01-%02dT00:00:00Z", epNum), Valid: true},
				EpisodeFileID: efNull,
			}); err != nil {
				t.Fatalf("CreateEpisode %d/%d: %v", i, epNum, err)
			}
		}
		// Seed a monitored file-less episode with a date-only stored air_date_utc ("2026-01-20").
		// Both bulk and detail hydration must parse stored timestamps identically via library.parseNullTimestamp
		// (treating date-only air_date_utc as unknown, so it does NOT inflate aired EpisodeCount or PreviousAiring).
		if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      ser.ID,
			TvdbID:        int64(81500 + i*100 + 1),
			SeasonNumber:  1,
			EpisodeNumber: int64(i + 1),
			Title:         "DateOnly AirDateUTC Ep",
			Monitored:     1,
			AirDate:       "2026-01-20",
			AirDateUtc:    sql.NullString{String: "2026-01-20", Valid: true},
		}); err != nil {
			t.Fatalf("CreateEpisode date-only %d: %v", i, err)
		}
		// Seed a future monitored episode in Season 2 to exercise NextAiring and season-level stats.
		if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      ser.ID,
			TvdbID:        int64(82000 + i*100 + 1),
			SeasonNumber:  2,
			EpisodeNumber: 1,
			Title:         "Future Ep",
			Monitored:     1,
			AirDate:       h.now.Add(48 * time.Hour).UTC().Format("2006-01-02"),
			AirDateUtc:    sql.NullString{String: futureAirUTC, Valid: true},
		}); err != nil {
			t.Fatalf("CreateEpisode future %d: %v", i, err)
		}
		if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      ser.ID,
			TvdbID:        int64(82000 + i*100 + 2),
			SeasonNumber:  2,
			EpisodeNumber: 2,
			Title:         "Earlier Unmonitored Ep",
			AirDate:       earlierAir.Format("2006-01-02"),
			AirDateUtc:    sql.NullString{String: earlierAir.Format(time.RFC3339), Valid: true},
		}); err != nil {
			t.Fatalf("CreateEpisode earlier unmonitored %d: %v", i, err)
		}
	}

	listRec := h.doRaw(t, http.MethodGet, "/api/v3/series", nil, true)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/series status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var listed []SeriesResource
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("expected 3 series, got %d", len(listed))
	}
	byID := make(map[int64]SeriesResource, len(listed))
	for _, sr := range listed {
		byID[sr.ID] = sr
	}

	for i, id := range ids {
		singleRec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/series/%d", id), nil, true)
		if singleRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v3/series/%d status=%d", id, singleRec.Code)
		}
		var single SeriesResource
		if err := json.Unmarshal(singleRec.Body.Bytes(), &single); err != nil {
			t.Fatalf("decode single: %v", err)
		}
		// Also compute directly via library.SeriesService.ListEpisodes/ListEpisodeFiles to guarantee
		// bulk projection matches library.parseNullTimestamp semantics on date-only air_date_utc.
		domSer, err := h.srv.series.Get(ctx, id)
		if err != nil {
			t.Fatalf("series.Get(%d): %v", id, err)
		}
		domEps, err := h.srv.series.ListEpisodes(ctx, id, nil)
		if err != nil {
			t.Fatalf("series.ListEpisodes(%d): %v", id, err)
		}
		domFiles, err := h.srv.series.ListEpisodeFiles(ctx, id)
		if err != nil {
			t.Fatalf("series.ListEpisodeFiles(%d): %v", id, err)
		}
		direct := seriesToResource(*domSer, "BulkQP", domEps, domFiles, h.now.UTC())

		got := byID[id]
		wantAiredEps := i + 1 // date-only air_date_utc episode without a file must NOT count as aired
		wantTotalEps := i + 4 // Season 1 RFC3339 eps + Season 1 date-only ep + two Season 2 future eps
		wantSize := int64((i + 1) * 1000)
		wantPrevAir := fmt.Sprintf("2026-01-%02dT00:00:00Z", i+1)
		if got.Statistics.EpisodeFileCount != 1 || got.Statistics.SizeOnDisk != wantSize || got.Statistics.EpisodeCount != wantAiredEps || got.Statistics.TotalEpisodeCount != wantTotalEps {
			t.Fatalf("series %d bulk stats=%+v, want fileCount=1 size=%d eps=%d total=%d", id, got.Statistics, wantSize, wantAiredEps, wantTotalEps)
		}
		if got.NextAiring == nil || *got.NextAiring != futureAirUTC || got.PreviousAiring == nil || *got.PreviousAiring != wantPrevAir || got.LastAired == nil || *got.LastAired != wantPrevAir {
			t.Fatalf("series %d air dates unexpected: next=%v prev=%v last=%v (want prev=%q)", id, got.NextAiring, got.PreviousAiring, got.LastAired, wantPrevAir)
		}
		if wantAiredEps == 2 && got.Statistics.PercentOfEpisodes != 50 {
			t.Fatalf("series %d completion = %v%%, want 50%%", id, got.Statistics.PercentOfEpisodes)
		}
		if !reflect.DeepEqual(got.Statistics, single.Statistics) || !reflect.DeepEqual(got.Statistics, direct.Statistics) {
			t.Fatalf("series %d stats mismatch: bulk=%+v single=%+v direct=%+v", id, got.Statistics, single.Statistics, direct.Statistics)
		}
		if !reflect.DeepEqual(got.NextAiring, single.NextAiring) || !reflect.DeepEqual(got.PreviousAiring, single.PreviousAiring) || !reflect.DeepEqual(got.LastAired, single.LastAired) ||
			!reflect.DeepEqual(got.NextAiring, direct.NextAiring) || !reflect.DeepEqual(got.PreviousAiring, direct.PreviousAiring) || !reflect.DeepEqual(got.LastAired, direct.LastAired) {
			t.Fatalf("series %d air dates differ: bulk=(%v,%v,%v) single=(%v,%v,%v) direct=(%v,%v,%v)",
				id, got.NextAiring, got.PreviousAiring, got.LastAired,
				single.NextAiring, single.PreviousAiring, single.LastAired,
				direct.NextAiring, direct.PreviousAiring, direct.LastAired)
		}
		if len(got.Seasons) != 2 {
			t.Fatalf("series %d expected 2 seasons, got %d", id, len(got.Seasons))
		}
		if !reflect.DeepEqual(got.Seasons, single.Seasons) || !reflect.DeepEqual(got.Seasons, direct.Seasons) {
			t.Fatalf("series %d seasons mismatch: bulk=%+v single=%+v direct=%+v", id, got.Seasons, single.Seasons, direct.Seasons)
		}
		for _, s := range got.Seasons {
			if s.Statistics == nil {
				t.Fatalf("series %d season %d missing statistics", id, s.SeasonNumber)
			}
			if s.SeasonNumber == 1 {
				if s.Statistics.EpisodeFileCount != 1 || s.Statistics.SizeOnDisk != wantSize || s.Statistics.EpisodeCount != wantAiredEps || s.Statistics.TotalEpisodeCount != wantAiredEps+1 {
					t.Fatalf("series %d season 1 stats=%+v", id, s.Statistics)
				}
				if wantAiredEps == 2 && s.Statistics.PercentOfEpisodes != 50 {
					t.Fatalf("series %d season 1 completion = %v%%, want 50%%", id, s.Statistics.PercentOfEpisodes)
				}
				if !reflect.DeepEqual(s.Statistics.ReleaseGroups, []string{fmt.Sprintf("GRP%d", i+1)}) {
					t.Fatalf("series %d season 1 releaseGroups=%v", id, s.Statistics.ReleaseGroups)
				}
			}
			if s.SeasonNumber == 2 {
				if s.Statistics.EpisodeCount != 0 || s.Statistics.TotalEpisodeCount != 2 || s.Statistics.PercentOfEpisodes != 0 || s.Statistics.NextAiring == nil || *s.Statistics.NextAiring != earlierAir.Format(time.RFC3339) {
					t.Fatalf("series %d season 2 stats=%+v", id, s.Statistics)
				}
			}
		}
	}
}

func TestMatchParsedEpisodesSceneCollisions(t *testing.T) {
	t.Parallel()

	intPtr := func(v int) *int { return &v }

	// Seasonal collision: canonical S02E01 has scene S03E05; another episode is canonical S03E05.
	ser := domain.Series{
		ID:                1,
		Title:             "Collision Show",
		SeriesType:        domain.SeriesTypeStandard,
		UseSceneNumbering: true,
	}
	seasonalEps := []domain.Episode{
		{ID: 10, SeriesID: 1, SeasonNumber: 2, EpisodeNumber: 1, SceneSeasonNumber: intPtr(3), SceneEpisodeNumber: intPtr(5)},
		{ID: 20, SeriesID: 1, SeasonNumber: 3, EpisodeNumber: 5},
		{ID: 30, SeriesID: 1, SeasonNumber: 3, EpisodeNumber: 6},
	}
	gotSeasonal := decision.MatchParsedEpisodes(ser, seasonalEps, &domain.ParsedEpisodeInfo{
		SeasonNumber:   3,
		EpisodeNumbers: []int{5},
	}, []int{3})
	if len(gotSeasonal) != 1 || gotSeasonal[0].ID != 10 {
		t.Fatalf("seasonal scene collision: got %+v, want only episode ID 10", gotSeasonal)
	}
	// Multi-episode: 5 resolves via scene (ID 10), 6 falls back to canonical (ID 30).
	gotMulti := decision.MatchParsedEpisodes(ser, seasonalEps, &domain.ParsedEpisodeInfo{
		SeasonNumber:   3,
		EpisodeNumbers: []int{5, 6},
	}, []int{3})
	if len(gotMulti) != 2 || gotMulti[0].ID != 10 || gotMulti[1].ID != 30 {
		t.Fatalf("seasonal mixed scene+canonical: got %+v, want IDs [10, 30]", gotMulti)
	}

	// Absolute collision: canonical abs 10 has scene abs 15; another episode is canonical abs 15.
	animeSer := domain.Series{
		ID:                2,
		Title:             "Collision Anime",
		SeriesType:        domain.SeriesTypeAnime,
		UseSceneNumbering: true,
	}
	absEps := []domain.Episode{
		{ID: 100, SeriesID: 2, SeasonNumber: 1, EpisodeNumber: 10, AbsoluteEpisodeNumber: intPtr(10), SceneAbsoluteEpisodeNumber: intPtr(15)},
		{ID: 200, SeriesID: 2, SeasonNumber: 1, EpisodeNumber: 15, AbsoluteEpisodeNumber: intPtr(15)},
		{ID: 300, SeriesID: 2, SeasonNumber: 1, EpisodeNumber: 16, AbsoluteEpisodeNumber: intPtr(16)},
	}
	gotAbs := decision.MatchParsedEpisodes(animeSer, absEps, &domain.ParsedEpisodeInfo{
		IsAbsoluteNumbering:    true,
		AbsoluteEpisodeNumbers: []int{15},
	}, nil)
	if len(gotAbs) != 1 || gotAbs[0].ID != 100 {
		t.Fatalf("absolute scene collision: got %+v, want only episode ID 100", gotAbs)
	}
	gotAbsMulti := decision.MatchParsedEpisodes(animeSer, absEps, &domain.ParsedEpisodeInfo{
		IsAbsoluteNumbering:    true,
		AbsoluteEpisodeNumbers: []int{15, 16},
	}, nil)
	if len(gotAbsMulti) != 2 || gotAbsMulti[0].ID != 100 || gotAbsMulti[1].ID != 300 {
		t.Fatalf("absolute mixed scene+canonical: got %+v, want IDs [100, 300]", gotAbsMulti)
	}
}

func TestResolveGrabPrefersCanonicalTitleBeforeAliasAndRejectsAmbiguousAlias(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	qpRow, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:           "TV-Profile",
		UpgradeAllowed: 1,
		Cutoff:         3,
		ItemsJson:      `[{"quality":{"id":3,"name":"WEBDL-1080p","source":"webdl","resolution":1080,"modifier":"none"},"allowed":true}]`,
		MediaType:      string(domain.MediaTypeSeries),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	// Alias owner sorts alphabetically BEFORE canonical owner ("Alpha Show" < "Target Show").
	aliasOwner := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           70101,
		Title:            "Alpha Show",
		OriginalTitle:    "Target Show",
		CleanTitle:       "alphashow",
		SortTitle:        "alpha show",
		Status:           "continuing",
		SeriesType:       "standard",
		Monitored:        1,
		QualityProfileID: qpRow.ID,
		Path:             filepath.Join(h.rootDir, "Alpha Show"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})
	canonicalOwner := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           70102,
		Title:            "Target Show",
		CleanTitle:       "targetshow",
		SortTitle:        "target show",
		Status:           "continuing",
		SeriesType:       "standard",
		Monitored:        1,
		QualityProfileID: qpRow.ID,
		Path:             filepath.Join(h.rootDir, "Target Show"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})
	for _, sid := range []int64{aliasOwner.ID, canonicalOwner.ID} {
		if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      sid,
			TvdbID:        sid*100 + 1,
			SeasonNumber:  1,
			EpisodeNumber: 1,
			Title:         "Pilot",
			Monitored:     1,
		}); err != nil {
			t.Fatalf("CreateEpisode: %v", err)
		}
	}

	ser, _, err := h.srv.resolveSeriesAndEpisodesForGrab(ctx, ReleaseResource{}, domain.ReleaseInfo{
		Title: "Target.Show.S01E01.1080p.WEB-DL.x264-GRP",
	})
	if err != nil {
		t.Fatalf("resolveSeriesAndEpisodesForGrab canonical: %v", err)
	}
	if ser.ID != canonicalOwner.ID {
		t.Fatalf("grab resolved to series ID %d (%s), want canonical owner %d (%s)", ser.ID, ser.Title, canonicalOwner.ID, canonicalOwner.Title)
	}

	// Ambiguous alias-only match: two shows share alias "Shared Alias" and neither has it canonically.
	beta := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           70103,
		Title:            "Beta Show",
		CleanTitle:       "betashow",
		SortTitle:        "beta show",
		Status:           "continuing",
		SeriesType:       "standard",
		Monitored:        1,
		QualityProfileID: qpRow.ID,
		Path:             filepath.Join(h.rootDir, "Beta Show"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})
	gamma := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           70104,
		Title:            "Gamma Show",
		CleanTitle:       "gammashow",
		SortTitle:        "gamma show",
		Status:           "continuing",
		SeriesType:       "standard",
		Monitored:        1,
		QualityProfileID: qpRow.ID,
		Path:             filepath.Join(h.rootDir, "Gamma Show"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})
	if _, err := h.st.WriteQueries().AddSeriesAltTitle(ctx, sqlc.AddSeriesAltTitleParams{
		SeriesID:   beta.ID,
		Title:      "Shared Alias",
		CleanTitle: "sharedalias",
	}); err != nil {
		t.Fatalf("AddSeriesAltTitle beta: %v", err)
	}
	if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      beta.ID,
		TvdbID:        beta.ID*100 + 1,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "Beta Pilot",
		Monitored:     1,
	}); err != nil {
		t.Fatalf("CreateEpisode beta: %v", err)
	}
	uniqueSer, _, err := h.srv.resolveSeriesAndEpisodesForGrab(ctx, ReleaseResource{}, domain.ReleaseInfo{
		Title: "Shared.Alias.S01E01.1080p.WEB-DL.x264-GRP",
	})
	if err != nil {
		t.Fatalf("resolveSeriesAndEpisodesForGrab unique alias: %v", err)
	}
	if uniqueSer.ID != beta.ID {
		t.Fatalf("unique alias resolved to series ID %d, want beta %d", uniqueSer.ID, beta.ID)
	}

	if _, err := h.st.WriteQueries().AddSeriesAltTitle(ctx, sqlc.AddSeriesAltTitleParams{
		SeriesID:   gamma.ID,
		Title:      "Shared Alias",
		CleanTitle: "sharedalias",
	}); err != nil {
		t.Fatalf("AddSeriesAltTitle gamma: %v", err)
	}
	if _, _, err := h.srv.resolveSeriesAndEpisodesForGrab(ctx, ReleaseResource{}, domain.ReleaseInfo{
		Title: "Shared.Alias.S01E01.1080p.WEB-DL.x264-GRP",
	}); !errors.Is(err, library.ErrSeriesNotFound) {
		t.Fatalf("expected ambiguous alias-only grab to fail with ErrSeriesNotFound, got %v", err)
	}
}

func TestLoadEpisodeFileCountsScoped(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	qpRow, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:           "Counts-Profile",
		UpgradeAllowed: 1,
		Cutoff:         3,
		ItemsJson:      `[{"quality":{"id":3,"name":"WEBDL-1080p","source":"webdl","resolution":1080,"modifier":"none"},"allowed":true}]`,
		MediaType:      string(domain.MediaTypeSeries),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	ser := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           70999,
		Title:            "Count Show",
		CleanTitle:       "countshow",
		SortTitle:        "count show",
		Status:           "continuing",
		SeriesType:       "standard",
		Monitored:        1,
		QualityProfileID: qpRow.ID,
		Path:             filepath.Join(h.rootDir, "Count Show"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityWEBDL1080p})
	ef1, err := h.st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      ser.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/S01E01E02.mkv",
		Path:          filepath.Join(h.rootDir, "Count Show", "Season 01", "S01E01E02.mkv"),
		Size:          1000,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile 1: %v", err)
	}
	ef2, err := h.st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      ser.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/S01E03.mkv",
		Path:          filepath.Join(h.rootDir, "Count Show", "Season 01", "S01E03.mkv"),
		Size:          500,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile 2: %v", err)
	}
	for epNum, efID := range map[int64]int64{1: ef1.ID, 2: ef1.ID, 3: ef2.ID} {
		if _, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      ser.ID,
			TvdbID:        709990 + epNum,
			SeasonNumber:  1,
			EpisodeNumber: epNum,
			Title:         fmt.Sprintf("Ep %d", epNum),
			Monitored:     1,
			EpisodeFileID: sql.NullInt64{Int64: efID, Valid: true},
		}); err != nil {
			t.Fatalf("CreateEpisode %d: %v", epNum, err)
		}
	}

	scoped, err := h.srv.loadEpisodeFileCounts(ctx, []int64{ef1.ID})
	if err != nil {
		t.Fatalf("loadEpisodeFileCounts scoped: %v", err)
	}
	if len(scoped) != 1 || scoped[ef1.ID] != 2 {
		t.Fatalf("scoped counts = %+v, want only {%d: 2}", scoped, ef1.ID)
	}
	ids := []int64{0, ef1.ID, ef1.ID}
	for i := range int64(499) {
		ids = append(ids, ef2.ID+1+i)
	}
	ids = append(ids, ef2.ID)
	batched, err := h.srv.loadEpisodeFileCounts(ctx, ids)
	if err != nil || len(batched) != 2 || batched[ef1.ID] != 2 || batched[ef2.ID] != 1 {
		t.Fatalf("batched counts = %+v, err=%v, want {%d: 2, %d: 1}", batched, err, ef1.ID, ef2.ID)
	}
	empty, err := h.srv.loadEpisodeFileCounts(ctx, []int64{})
	if err != nil {
		t.Fatalf("loadEpisodeFileCounts empty: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty counts = %+v, want empty", empty)
	}
	all, err := h.srv.loadEpisodeFileCounts(ctx, nil)
	if err != nil {
		t.Fatalf("loadEpisodeFileCounts all: %v", err)
	}
	if all[ef1.ID] != 2 || all[ef2.ID] != 1 {
		t.Fatalf("all counts = %+v, want {%d: 2, %d: 1}", all, ef1.ID, ef2.ID)
	}
}

func TestSonarrCustomFormatSourceRoundTripAndEvaluation(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	cases := []struct {
		name           string
		inputValue     any
		wantSonarrID   int
		wantSource     domain.QualitySource
		distinguishRaw bool
		matchQuality   domain.Quality
		rejectQuality  domain.Quality
	}{
		{
			name:           "CF-TV-ID1",
			inputValue:     1,
			wantSonarrID:   1,
			wantSource:     domain.QualitySourceTV,
			distinguishRaw: true,
			matchQuality:   domain.QualityHDTV1080p,
			rejectQuality:  domain.QualityRAWHD,
		},
		{
			name:           "CF-TVRaw-ID2",
			inputValue:     2,
			wantSonarrID:   2,
			wantSource:     domain.QualitySourceTVRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityRAWHD,
			rejectQuality:  domain.QualityHDTV1080p,
		},
		{
			name:           "CF-Bluray-ID6",
			inputValue:     6,
			wantSonarrID:   6,
			wantSource:     domain.QualitySourceBluray,
			distinguishRaw: true,
			matchQuality:   domain.QualityBluray1080p,
			rejectQuality:  domain.QualityBRDISK,
		},
		{
			name:           "CF-BlurayRaw-ID7",
			inputValue:     7,
			wantSonarrID:   7,
			wantSource:     domain.QualitySourceBlurayRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityBRDISK,
			rejectQuality:  domain.QualityBluray1080p,
		},
		{
			name:           "CF-TVRaw-Alias-TelevisionRaw",
			inputValue:     "televisionraw",
			wantSonarrID:   2,
			wantSource:     domain.QualitySourceTVRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityRAWHD,
			rejectQuality:  domain.QualityHDTV1080p,
		},
		{
			name:           "CF-TVRaw-Alias-TVRaw",
			inputValue:     "tvraw",
			wantSonarrID:   2,
			wantSource:     domain.QualitySourceTVRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityRAWHD,
			rejectQuality:  domain.QualityHDTV1080p,
		},
		{
			name:           "CF-BlurayRaw-Alias",
			inputValue:     "blurayraw",
			wantSonarrID:   7,
			wantSource:     domain.QualitySourceBlurayRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityBRDISK,
			rejectQuality:  domain.QualityBluray1080p,
		},
	}

	eval := customformat.NewEvaluator()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"name":                            tc.name,
				"includeCustomFormatWhenRenaming": false,
				"specifications": []map[string]any{
					{
						"name":           "Source",
						"implementation": "SourceSpecification",
						"negate":         false,
						"required":       true,
						"fields": []map[string]any{
							{"name": "value", "value": tc.inputValue},
						},
					},
				},
			}
			createRec := h.doRaw(t, http.MethodPost, "/api/v3/customformat", payload, true)
			if createRec.Code != http.StatusCreated {
				t.Fatalf("POST /api/v3/customformat status=%d body=%s", createRec.Code, createRec.Body.String())
			}
			var created CustomFormatResource
			if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
				t.Fatalf("decode created CF: %v", err)
			}

			// GET and PUT round-trip must preserve the exact Sonarr integer source ID.
			getRec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/customformat/%d", created.ID), nil, true)
			if getRec.Code != http.StatusOK {
				t.Fatalf("GET /api/v3/customformat/%d status=%d body=%s", created.ID, getRec.Code, getRec.Body.String())
			}
			var fetched CustomFormatResource
			if err := json.Unmarshal(getRec.Body.Bytes(), &fetched); err != nil {
				t.Fatalf("decode fetched CF: %v", err)
			}
			if len(fetched.Specifications) != 1 || len(fetched.Specifications[0].Fields) != 1 {
				t.Fatalf("unexpected specifications in GET response: %+v", fetched.Specifications)
			}
			if got := fetched.Specifications[0].Fields[0].Value; got != float64(tc.wantSonarrID) {
				t.Fatalf("GET source value = %v (%T), want numeric ID %d", got, got, tc.wantSonarrID)
			}

			// Overwrite the stored source with a distinct sentinel before PUT so a no-op PUT cannot pass.
			sentinelSpecs, err := json.Marshal([]domain.CustomFormatSpecification{{
				Spec: domain.SourceSpecification{
					Name:     "Source",
					Negate:   false,
					Required: true,
					Source:   domain.QualitySourceDVD,
				},
			}})
			if err != nil {
				t.Fatalf("marshal sentinel specs: %v", err)
			}
			if _, err := h.st.WriteQueries().UpdateCustomFormat(ctx, sqlc.UpdateCustomFormatParams{
				ID:                              created.ID,
				Name:                            tc.name,
				IncludeCustomFormatWhenRenaming: 0,
				SpecificationsJson:              string(sentinelSpecs),
			}); err != nil {
				t.Fatalf("seed sentinel source: %v", err)
			}

			putRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/customformat/%d", created.ID), fetched, true)
			if putRec.Code != http.StatusAccepted {
				t.Fatalf("PUT /api/v3/customformat/%d status=%d body=%s", created.ID, putRec.Code, putRec.Body.String())
			}
			var updated CustomFormatResource
			if err := json.Unmarshal(putRec.Body.Bytes(), &updated); err != nil {
				t.Fatalf("decode PUT CF response: %v", err)
			}
			if len(updated.Specifications) != 1 || len(updated.Specifications[0].Fields) != 1 {
				t.Fatalf("unexpected specifications in PUT response: %+v", updated.Specifications)
			}
			if got := updated.Specifications[0].Fields[0].Value; got != float64(tc.wantSonarrID) {
				t.Fatalf("PUT response source value = %v (%T), want numeric ID %d", got, got, tc.wantSonarrID)
			}

			// Verify persisted specification and runtime evaluation.
			row, err := h.st.ReadQueries().GetCustomFormat(ctx, created.ID)
			if err != nil {
				t.Fatalf("GetCustomFormat: %v", err)
			}
			var specs []domain.CustomFormatSpecification
			if err := json.Unmarshal([]byte(row.SpecificationsJson), &specs); err != nil {
				t.Fatalf("unmarshal specifications: %v", err)
			}
			if len(specs) != 1 {
				t.Fatalf("expected 1 spec, got %d", len(specs))
			}
			ss, ok := specs[0].Spec.(domain.SourceSpecification)
			if !ok {
				t.Fatalf("expected SourceSpecification, got %T", specs[0].Spec)
			}
			if ss.Source != tc.wantSource || ss.DistinguishRaw != tc.distinguishRaw {
				t.Fatalf("stored spec = {Source:%q DistinguishRaw:%v}, want {Source:%q DistinguishRaw:%v}",
					ss.Source, ss.DistinguishRaw, tc.wantSource, tc.distinguishRaw)
			}

			cf := domain.CustomFormat{
				ID:             row.ID,
				Name:           row.Name,
				Specifications: []domain.CustomFormatSpecification{{Spec: ss}},
			}
			matched, err := eval.Calculate([]domain.CustomFormat{cf}, customformat.Input{
				Quality: domain.QualityModel{Quality: tc.matchQuality},
			})
			if err != nil {
				t.Fatalf("Calculate match: %v", err)
			}
			if len(matched) != 1 {
				t.Fatalf("expected %s to match quality %s, got %+v", tc.name, tc.matchQuality.Name, matched)
			}
			rejected, err := eval.Calculate([]domain.CustomFormat{cf}, customformat.Input{
				Quality: domain.QualityModel{Quality: tc.rejectQuality},
			})
			if err != nil {
				t.Fatalf("Calculate reject: %v", err)
			}
			if len(rejected) != 0 {
				t.Fatalf("expected %s NOT to match quality %s, got %+v", tc.name, tc.rejectQuality.Name, rejected)
			}
		})
	}
}

func TestSonarrHostConfigOverlaysLiveAPIKeyAfterMigration(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Simulate a shared host setting row retaining an older API key after migration/rotation.
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       settingKeyHost,
		ValueJson: `{"apiKey":"stale-pre-migration-key","instanceName":"MigratedTelecine"}`,
		UpdatedAt: "2026-12-10T00:00:00Z",
	}); err != nil {
		t.Fatalf("UpsertSetting: %v", err)
	}

	activeKey := "live-active-api-key-0001"
	srv, err := NewServer(ServerConfig{
		Store:      st,
		APIKey:     activeKey,
		APIKeyFunc: func() string { return activeKey },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	readHost := func(key string) HostConfigResource {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
		req.Header.Set("X-Api-Key", key)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v3/config/host status=%d body=%s", rec.Code, rec.Body.String())
		}
		var hostCfg HostConfigResource
		if err := json.Unmarshal(rec.Body.Bytes(), &hostCfg); err != nil {
			t.Fatalf("decode host config: %v", err)
		}
		return hostCfg
	}

	got := readHost(activeKey)
	if got.APIKey != activeKey {
		t.Fatalf("GET /api/v3/config/host apiKey = %q, want live key %q", got.APIKey, activeKey)
	}
	if got.InstanceName != "MigratedTelecine" {
		t.Fatalf("GET /api/v3/config/host instanceName = %q, want MigratedTelecine", got.InstanceName)
	}

	// Live key rotation via APIKeyFunc must also be reflected immediately without rewriting the stored host row.
	activeKey = "live-rotated-api-key-0002"
	gotRotated := readHost(activeKey)
	if gotRotated.APIKey != activeKey {
		t.Fatalf("GET /api/v3/config/host after rotation apiKey = %q, want %q", gotRotated.APIKey, activeKey)
	}
}

func TestListSeriesBulkStatsUsesInjectedSeriesServiceStore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	serverStore, err := store.Open(ctx, filepath.Join(tmpDir, "server.db"))
	if err != nil {
		t.Fatalf("store.Open(server): %v", err)
	}
	t.Cleanup(func() { _ = serverStore.Close() })

	seriesStore, err := store.Open(ctx, filepath.Join(tmpDir, "series.db"))
	if err != nil {
		t.Fatalf("store.Open(series): %v", err)
	}
	t.Cleanup(func() { _ = seriesStore.Close() })

	seedStore := func(st *store.Store, title string, tvdbID int64, fileSize int64, releaseGroup string, epCount int) int64 {
		t.Helper()
		qp, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
			Name:                  "QP-" + releaseGroup,
			MediaType:             string(domain.MediaTypeSeries),
			UpgradeAllowed:        1,
			Cutoff:                int64(domain.QualityBluray1080p.ID),
			ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
			MinUpgradeFormatScore: 1,
			FormatItemsJson:       `[]`,
			LanguageID:            int64(domain.LanguageEnglish.ID),
		})
		if err != nil {
			t.Fatalf("CreateQualityProfile: %v", err)
		}
		ser := insertTestSeries(t, st, sqlc.CreateSeriesParams{
			TvdbID:           tvdbID,
			Title:            title,
			CleanTitle:       strings.ToLower(strings.ReplaceAll(title, " ", "")),
			SortTitle:        strings.ToLower(title),
			TitleSlug:        strings.ToLower(strings.ReplaceAll(title, " ", "-")),
			SeriesType:       string(domain.SeriesTypeStandard),
			Status:           string(domain.SeriesStatusContinuing),
			Monitored:        1,
			QualityProfileID: qp.ID,
			Path:             filepath.Join(tmpDir, title),
			RootFolderPath:   tmpDir,
			AddedAt:          formatTimeUTC(now),
		})
		if _, err := st.WriteQueries().UpsertSeason(ctx, sqlc.UpsertSeasonParams{
			SeriesID:     ser.ID,
			SeasonNumber: 1,
			Monitored:    1,
		}); err != nil {
			t.Fatalf("UpsertSeason: %v", err)
		}
		qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
		ef, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
			SeriesID:      ser.ID,
			SeasonNumber:  1,
			RelativePath:  "Season 01/S01E01.mkv",
			Path:          filepath.Join(tmpDir, title, "Season 01", "S01E01.mkv"),
			Size:          fileSize,
			ReleaseGroup:  releaseGroup,
			DateAdded:     formatTimeUTC(now),
			QualityJson:   string(qJSON),
			LanguagesJson: `[{"id":1,"name":"English"}]`,
		})
		if err != nil {
			t.Fatalf("CreateEpisodeFile: %v", err)
		}
		for e := 1; e <= epCount; e++ {
			var efNull sql.NullInt64
			if e == 1 {
				efNull = sql.NullInt64{Int64: ef.ID, Valid: true}
			}
			if _, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
				SeriesID:      ser.ID,
				TvdbID:        tvdbID*100 + int64(e),
				SeasonNumber:  1,
				EpisodeNumber: int64(e),
				Title:         fmt.Sprintf("Ep %d", e),
				Monitored:     1,
				AirDate:       fmt.Sprintf("2026-01-%02d", e),
				AirDateUtc:    sql.NullString{String: fmt.Sprintf("2026-01-%02dT00:00:00Z", e), Valid: true},
				EpisodeFileID: efNull,
			}); err != nil {
				t.Fatalf("CreateEpisode: %v", err)
			}
		}
		return ser.ID
	}

	serverSerID := seedStore(serverStore, "Wrong Store Show", 11111, 999999, "WRONGGRP", 5)
	injectedSerID := seedStore(seriesStore, "Injected Store Show", 22222, 4321, "RIGHTGRP", 2)
	if serverSerID != injectedSerID {
		t.Fatalf("expected colliding numeric series IDs in separate stores, got %d vs %d", serverSerID, injectedSerID)
	}

	seriesSvc := library.NewSeriesService(seriesStore, nil, library.WithSeriesClock(func() time.Time { return now }))
	srv, err := NewServer(ServerConfig{
		Store:  serverStore,
		Series: seriesSvc,
		APIKey: "test-key",
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// List endpoint must read statistics from injected seriesStore, NOT serverStore.
	listReq := httptest.NewRequest(http.MethodGet, "/api/v3/series", nil)
	listReq.Header.Set("X-Api-Key", "test-key")
	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/series status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var listed []SeriesResource
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("expected 1 series from injected service, got %d", len(listed))
	}
	gotList := listed[0]
	if gotList.Title != "Injected Store Show" {
		t.Fatalf("listed title = %q, want Injected Store Show", gotList.Title)
	}
	if gotList.Statistics == nil || gotList.Statistics.SizeOnDisk != 4321 || gotList.Statistics.EpisodeCount != 2 || !reflect.DeepEqual(gotList.Statistics.ReleaseGroups, []string{"RIGHTGRP"}) {
		t.Fatalf("listed stats came from wrong store: %+v", gotList.Statistics)
	}

	// Detail endpoint must match list statistics identically.
	detailReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v3/series/%d", injectedSerID), nil)
	detailReq.Header.Set("X-Api-Key", "test-key")
	detailRec := httptest.NewRecorder()
	srv.ServeHTTP(detailRec, detailReq)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/series/%d status=%d body=%s", injectedSerID, detailRec.Code, detailRec.Body.String())
	}
	var detail SeriesResource
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if !reflect.DeepEqual(gotList.Statistics, detail.Statistics) {
		t.Fatalf("list stats %+v != detail stats %+v", gotList.Statistics, detail.Statistics)
	}
}

type testHostCredentials func(*http.Request) (string, bool)

func (auth testHostCredentials) AuthorizedAPIKey(r *http.Request) (string, bool) {
	return auth(r)
}

func (auth testHostCredentials) WithAuthorizedAPIKeyWrite(r *http.Request, write func(string)) bool {
	key, ok := auth(r)
	if ok {
		write(key)
	}
	return ok
}

func TestSonarrHostConfigRejectsAPIKeyChangeAndDoesNotPersistLiveKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const envLiveKey = "env-managed-live-secret-key-9999"
	sharedAuthorized := false
	srv, err := NewServer(ServerConfig{
		Store:      st,
		APIKey:     envLiveKey,
		APIKeyFunc: func() string { return envLiveKey },
		HostCredentials: testHostCredentials(func(*http.Request) (string, bool) {
			return envLiveKey, sharedAuthorized
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	for _, path := range []string{"/api/v3/config/host", "/api/v3/config/host/1"} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			body := ""
			if method == http.MethodPut {
				body = `{"instanceName":"ShouldNotSave"}`
			}
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", envLiveKey)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), envLiveKey) {
				t.Fatalf("%s %s with denied shared authorization: want 401 without the live key, got %d", method, path, rec.Code)
			}
		}
	}
	sharedAuthorized = true

	// 1. Attempting to change apiKey via Sonarr host config PUT must fail validation instead of
	// echoing an unactivated replacement key.
	badBody := `{"id":1,"instanceName":"ShouldNotSave","apiKey":"attempted-replacement-key-0000"}`
	badReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(badBody))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("X-Api-Key", envLiveKey)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/v3/config/host with changed apiKey status=%d, want 400 body=%s", badRec.Code, badRec.Body.String())
	}
	if !strings.Contains(badRec.Body.String(), `"apiKey"`) {
		t.Fatalf("expected apiKey validation error, got body=%s", badRec.Body.String())
	}
	if strings.Contains(badRec.Body.String(), "attempted-replacement-key-0000") {
		t.Fatalf("validation error must not echo attempted replacement apiKey: %s", badRec.Body.String())
	}

	// Immediate GET must still report the live key and default instanceName.
	getReq1 := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq1.Header.Set("X-Api-Key", envLiveKey)
	getRec1 := httptest.NewRecorder()
	srv.ServeHTTP(getRec1, getReq1)
	if getRec1.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/config/host status=%d body=%s", getRec1.Code, getRec1.Body.String())
	}
	var got1 HostConfigResource
	if err := json.Unmarshal(getRec1.Body.Bytes(), &got1); err != nil {
		t.Fatalf("decode GET host config: %v", err)
	}
	if got1.APIKey != envLiveKey || got1.InstanceName == "ShouldNotSave" {
		t.Fatalf("unexpected host config after rejected PUT: %+v", got1)
	}

	// 2. Updating another field while keeping the live apiKey must succeed, echo the live key,
	// and NEVER persist the overlaid live/env API key into SQLite.
	goodBody := fmt.Sprintf(`{"id":1,"instanceName":"UpdatedSonarrHost","apiKey":%q}`, envLiveKey)
	goodReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host/1", strings.NewReader(goodBody))
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set("X-Api-Key", envLiveKey)
	goodRec := httptest.NewRecorder()
	srv.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/config/host/1 status=%d, want 202 body=%s", goodRec.Code, goodRec.Body.String())
	}
	var putResp HostConfigResource
	if err := json.Unmarshal(goodRec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if putResp.APIKey != envLiveKey || putResp.InstanceName != "UpdatedSonarrHost" {
		t.Fatalf("unexpected PUT response: %+v", putResp)
	}

	// Verify the raw SQLite setting row does not contain the live/env API key.
	rawRow, err := st.ReadQueries().GetSetting(ctx, settingKeyHost)
	if err != nil {
		t.Fatalf("GetSetting(%q): %v", settingKeyHost, err)
	}
	if strings.Contains(rawRow.ValueJson, envLiveKey) {
		t.Fatalf("SQLite host setting persisted overlaid live API key: %s", rawRow.ValueJson)
	}
	var stored HostConfigResource
	if err := json.Unmarshal([]byte(rawRow.ValueJson), &stored); err != nil {
		t.Fatalf("unmarshal stored host setting: %v", err)
	}
	if stored.APIKey != "" {
		t.Fatalf("stored host setting apiKey = %q, want empty", stored.APIKey)
	}

	// Subsequent GET must still overlay the live key and preserve the updated instanceName.
	getReq2 := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq2.Header.Set("X-Api-Key", envLiveKey)
	getRec2 := httptest.NewRecorder()
	srv.ServeHTTP(getRec2, getReq2)
	if getRec2.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/config/host after PUT status=%d body=%s", getRec2.Code, getRec2.Body.String())
	}
	var got2 HostConfigResource
	if err := json.Unmarshal(getRec2.Body.Bytes(), &got2); err != nil {
		t.Fatalf("decode GET host config after PUT: %v", err)
	}
	if got2.APIKey != envLiveKey || got2.InstanceName != "UpdatedSonarrHost" {
		t.Fatalf("unexpected GET host config after PUT: %+v", got2)
	}
}

func TestManualSeasonPackGrabRecordsAllEpisodeIDsInHistory(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := newSonarrTestHarness(t, "")

	qp, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV-HD",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	ser := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           991100,
		Title:            "Pack Show",
		CleanTitle:       "packshow",
		SortTitle:        "pack show",
		TitleSlug:        "pack-show",
		SeriesType:       string(domain.SeriesTypeStandard),
		Status:           string(domain.SeriesStatusContinuing),
		Monitored:        1,
		QualityProfileID: qp.ID,
		Path:             filepath.Join(h.rootDir, "Pack Show"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})
	if _, err := h.st.WriteQueries().UpsertSeason(ctx, sqlc.UpsertSeasonParams{
		SeriesID:     ser.ID,
		SeasonNumber: 1,
		Monitored:    1,
	}); err != nil {
		t.Fatalf("UpsertSeason: %v", err)
	}

	var epIDs []int64
	for epNum := int64(1); epNum <= 3; epNum++ {
		ep, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      ser.ID,
			TvdbID:        9911000 + epNum,
			SeasonNumber:  1,
			EpisodeNumber: epNum,
			Title:         fmt.Sprintf("Episode %d", epNum),
			Monitored:     1,
			AirDate:       fmt.Sprintf("2026-01-%02d", epNum),
			AirDateUtc:    sql.NullString{String: fmt.Sprintf("2026-01-%02dT00:00:00Z", epNum), Valid: true},
		})
		if err != nil {
			t.Fatalf("CreateEpisode %d: %v", epNum, err)
		}
		epIDs = append(epIDs, ep.ID)
	}

	if _, err := h.st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "MockQBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"127.0.0.1","port":8080}`,
		TagsJson:     `[]`,
	}); err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	grabReq := ReleaseResource{
		GUID:        "pack-guid-s01",
		IndexerID:   0,
		Title:       "Pack.Show.S01.1080p.BluRay.x264-GRP",
		DownloadURL: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		Protocol:    "torrent",
		SeriesID:    &ser.ID,
		EpisodeIDs:  epIDs,
	}
	rec := h.doRaw(t, http.MethodPost, "/api/v3/release", grabReq, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v3/release status=%d body=%s", rec.Code, rec.Body.String())
	}

	histRows, err := h.st.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: ser.ID, Valid: true})
	if err != nil {
		t.Fatalf("ListHistoryBySeries: %v", err)
	}
	if len(histRows) != len(epIDs) {
		t.Fatalf("expected %d grabbed history rows (one per episode), got %d", len(epIDs), len(histRows))
	}

	recordedRowEpIDs := make(map[int64]bool, len(epIDs))
	packLists := 0
	for _, hr := range histRows {
		if hr.EventType != string(domain.HistoryEventGrabbed) {
			t.Fatalf("unexpected history event type %q", hr.EventType)
		}
		if !hr.EpisodeID.Valid || hr.EpisodeID.Int64 <= 0 {
			t.Fatalf("expected valid episode_id on grabbed history row, got %+v", hr.EpisodeID)
		}
		recordedRowEpIDs[hr.EpisodeID.Int64] = true

		var data map[string]string
		if err := json.Unmarshal([]byte(hr.DataJson), &data); err != nil {
			t.Fatalf("unmarshal DataJson %q: %v", hr.DataJson, err)
		}
		if data["episodeIds"] == "" {
			continue
		}
		packLists++
		var dataEpIDs []int64
		if err := json.Unmarshal([]byte(data["episodeIds"]), &dataEpIDs); err != nil {
			t.Fatalf("unmarshal data.episodeIds %q: %v", data["episodeIds"], err)
		}
		if !reflect.DeepEqual(dataEpIDs, epIDs) {
			t.Fatalf("history data.episodeIds = %v, want %v", dataEpIDs, epIDs)
		}
	}
	if packLists != 1 {
		t.Fatalf("expected one complete episode list, found %d", packLists)
	}
	for _, wantID := range epIDs {
		if !recordedRowEpIDs[wantID] {
			t.Fatalf("missing HistoryEventGrabbed row for episode %d (recorded=%v)", wantID, recordedRowEpIDs)
		}
		epRow, err := h.st.ReadQueries().GetEpisode(ctx, wantID)
		if err != nil {
			t.Fatalf("GetEpisode %d: %v", wantID, err)
		}
		if epRow.Grabbed != 1 {
			t.Fatalf("expected episode %d grabbed=1, got %d", wantID, epRow.Grabbed)
		}
	}
}

func TestManualGrabSurfacesRolledBackHistoryTransaction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := newSonarrTestHarness(t, "")

	qp, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV-HD-TxFail",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	ser := insertTestSeries(t, h.st, sqlc.CreateSeriesParams{
		TvdbID:           991155,
		Title:            "Tx Fail Show",
		CleanTitle:       "txfailshow",
		SortTitle:        "tx fail show",
		TitleSlug:        "tx-fail-show",
		SeriesType:       string(domain.SeriesTypeStandard),
		Status:           string(domain.SeriesStatusContinuing),
		Monitored:        1,
		QualityProfileID: qp.ID,
		Path:             filepath.Join(h.rootDir, "Tx Fail Show"),
		RootFolderPath:   h.rootDir,
		AddedAt:          formatTimeUTC(h.now),
	})
	if _, err := h.st.WriteQueries().UpsertSeason(ctx, sqlc.UpsertSeasonParams{
		SeriesID:     ser.ID,
		SeasonNumber: 1,
		Monitored:    1,
	}); err != nil {
		t.Fatalf("UpsertSeason: %v", err)
	}
	var epIDs []int64
	for epNum := int64(1); epNum <= 2; epNum++ {
		ep, err := h.st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      ser.ID,
			TvdbID:        9911550 + epNum,
			SeasonNumber:  1,
			EpisodeNumber: epNum,
			Title:         fmt.Sprintf("Ep %d", epNum),
			Monitored:     1,
			AirDate:       fmt.Sprintf("2026-02-%02d", epNum),
			AirDateUtc:    sql.NullString{String: fmt.Sprintf("2026-02-%02dT00:00:00Z", epNum), Valid: true},
		})
		if err != nil {
			t.Fatalf("CreateEpisode %d: %v", epNum, err)
		}
		epIDs = append(epIDs, ep.ID)
	}
	if _, err := h.st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "MockQBitTxFail",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"127.0.0.1","port":8080}`,
		TagsJson:     `[]`,
	}); err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	// Force the history write for the second episode to fail after dlClient.Add succeeds.
	if _, err := h.st.WriterDB().ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_second_grab_history
		BEFORE INSERT ON history
		WHEN NEW.event_type = 'grabbed' AND NEW.episode_id = %d
		BEGIN
			SELECT RAISE(ABORT, 'simulated grab history write failure');
		END;
	`, epIDs[1])); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	grabReq := ReleaseResource{
		GUID:        "tx-fail-guid-s01",
		IndexerID:   0,
		Title:       "Tx.Fail.Show.S01.1080p.BluRay.x264-GRP",
		DownloadURL: "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01",
		Protocol:    "torrent",
		SeriesID:    &ser.ID,
		EpisodeIDs:  epIDs,
	}
	rec := h.doRaw(t, http.MethodPost, "/api/v3/release", grabReq, true)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /api/v3/release status=%d, want 500 (body=%s)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "already accepted") || !strings.Contains(body, "dl-1") || !strings.Contains(body, "simulated grab history write failure") {
		t.Fatalf("expected bookkeeping failure mentioning accepted downloadId dl-1 and underlying error, got %q", body)
	}

	// Transaction rolled back: no history rows and no episodes marked grabbed.
	histRows, err := h.st.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: ser.ID, Valid: true})
	if err != nil {
		t.Fatalf("ListHistoryBySeries: %v", err)
	}
	if len(histRows) != 0 {
		t.Fatalf("expected 0 history rows after rolled-back tx, got %d", len(histRows))
	}
	for _, epID := range epIDs {
		epRow, err := h.st.ReadQueries().GetEpisode(ctx, epID)
		if err != nil {
			t.Fatalf("GetEpisode %d: %v", epID, err)
		}
		if epRow.Grabbed != 0 {
			t.Fatalf("expected episode %d grabbed=0 after rollback, got %d", epID, epRow.Grabbed)
		}
	}
}
