package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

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
