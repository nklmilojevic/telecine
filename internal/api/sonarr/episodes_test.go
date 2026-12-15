package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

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

func TestLoadEpisodeFileCountsReturnsOnlyRequestedFileIDs(t *testing.T) {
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
