package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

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
