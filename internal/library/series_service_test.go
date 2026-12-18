package library_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type stubTVProvider struct {
	mu          sync.Mutex
	searchRes   map[string][]domain.Series
	byTVDB      map[int]*metadata.TVSeriesDetails
	byIMDB      map[string]*metadata.TVSeriesDetails
	forceChecks atomic.Int32
	onRefresh   func()
}

func (p *stubTVProvider) SearchSeries(_ context.Context, query string) ([]domain.Series, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	res := p.searchRes[query]
	out := make([]domain.Series, len(res))
	copy(out, res)
	return out, nil
}

func (p *stubTVProvider) LookupTVDB(ctx context.Context, tvdbID int) (*metadata.TVSeriesDetails, error) {
	if metadata.ForceRefresh(ctx) {
		p.forceChecks.Add(1)
		if p.onRefresh != nil {
			p.onRefresh()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	d, ok := p.byTVDB[tvdbID]
	if !ok {
		return nil, metadata.ErrNotFound
	}
	return cloneTVDetails(d), nil
}

func (p *stubTVProvider) LookupIMDBSeries(_ context.Context, imdbID string) (*metadata.TVSeriesDetails, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d, ok := p.byIMDB[imdbID]
	if !ok {
		return nil, metadata.ErrNotFound
	}
	return cloneTVDetails(d), nil
}

func cloneTVDetails(d *metadata.TVSeriesDetails) *metadata.TVSeriesDetails {
	if d == nil {
		return nil
	}
	ser := d.Series
	ser.Genres = append([]string(nil), d.Series.Genres...)
	ser.Images = append([]domain.Image(nil), d.Series.Images...)
	ser.Seasons = append([]domain.Season(nil), d.Series.Seasons...)
	ser.AlternateTitles = append([]domain.SeriesAltTitle(nil), d.Series.AlternateTitles...)
	eps := make([]domain.Episode, len(d.Episodes))
	copy(eps, d.Episodes)
	return &metadata.TVSeriesDetails{
		Series:   ser,
		Episodes: eps,
	}
}

func setupSeriesFixture(t *testing.T) (*store.Store, *library.SeriesService, *stubTVProvider, string, int64, int64, int64, time.Time) {
	t.Helper()
	ctx := context.Background()

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine-tv.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	rootDir := filepath.Join(t.TempDir(), "tv")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatalf("MkdirAll rootDir: %v", err)
	}
	fixedNow := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	nowStr := fixedNow.Format(time.RFC3339)

	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       rootDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeSeries),
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolderWithMediaType: %v", err)
	}

	profile, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:       "WEB-1080p",
		Cutoff:     7,
		ItemsJson:  `[]`,
		LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	tag1, err := st.WriteQueries().CreateTag(ctx, "drama")
	if err != nil {
		t.Fatalf("CreateTag 1: %v", err)
	}
	tag2, err := st.WriteQueries().CreateTag(ctx, "scifi")
	if err != nil {
		t.Fatalf("CreateTag 2: %v", err)
	}

	sev := domain.Series{
		TVDBID:           371980,
		TMDBID:           95396,
		IMDbID:           "tt11280740",
		TVMazeID:         44933,
		Title:            "Severance",
		OriginalTitle:    "Severance",
		TitleSlug:        "severance",
		Year:             2022,
		Overview:         "Mark leads a team of office workers.",
		Runtime:          50,
		Network:          "Apple TV+",
		Certification:    "TV-MA",
		Status:           domain.SeriesStatusContinuing,
		SeriesType:       domain.SeriesTypeStandard,
		OriginalLanguage: domain.LanguageEnglish,
		Genres:           []string{"Drama", "Mystery"},
		Ratings:          domain.Ratings{IMDb: &domain.Rating{Votes: 300000, Value: 8.7, Type: domain.RatingTypeUser}},
		Images:           []domain.Image{{CoverType: domain.ImageTypePoster, URL: "/poster.jpg", RemoteURL: "https://img/poster.jpg"}},
		FirstAired:       ptrTime(time.Date(2022, 2, 18, 0, 0, 0, 0, time.UTC)),
		Seasons: []domain.Season{
			{SeasonNumber: 0, Monitored: false},
			{SeasonNumber: 1, Monitored: true},
			{SeasonNumber: 2, Monitored: true},
		},
		AlternateTitles: []domain.SeriesAltTitle{
			{Title: "Severance (2022)"},
			{Title: "Rozdzielenie"},
		},
	}

	sevEpisodes := []domain.Episode{
		{
			TVDBID:        8000,
			SeasonNumber:  0,
			EpisodeNumber: 1,
			Title:         "Special Feature",
			AirDate:       "2022-02-18",
			AirDateUTC:    ptrTime(time.Date(2022, 2, 18, 5, 0, 0, 0, time.UTC)),
			Runtime:       15,
		},
		{
			TVDBID:        8001,
			SeasonNumber:  1,
			EpisodeNumber: 1,
			Title:         "Good News About Hell",
			AirDate:       "2026-12-01",
			AirDateUTC:    ptrTime(time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC)),
			Runtime:       57,
		},
		{
			TVDBID:        8002,
			SeasonNumber:  1,
			EpisodeNumber: 2,
			Title:         "Half Loop",
			AirDate:       "2026-12-05",
			AirDateUTC:    ptrTime(time.Date(2026, 12, 5, 5, 0, 0, 0, time.UTC)),
			Runtime:       47,
		},
		{
			TVDBID:        8003,
			SeasonNumber:  2,
			EpisodeNumber: 1,
			Title:         "Hello, Ms. Cobel",
			AirDate:       "2026-12-12",
			AirDateUTC:    ptrTime(time.Date(2026, 12, 12, 5, 0, 0, 0, time.UTC)),
			Runtime:       52,
		},
		{
			TVDBID:        8004,
			SeasonNumber:  2,
			EpisodeNumber: 2,
			Title:         "Goodbye, Mrs. Selvig",
			AirDate:       "2026-12-19",
			AirDateUTC:    ptrTime(time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC)),
			Runtime:       49,
		},
	}

	other := domain.Series{
		TVDBID:           81189,
		TMDBID:           1396,
		IMDbID:           "tt0903747",
		Title:            "Breaking Bad",
		TitleSlug:        "breaking-bad",
		Year:             2008,
		Status:           domain.SeriesStatusEnded,
		SeriesType:       domain.SeriesTypeStandard,
		OriginalLanguage: domain.LanguageEnglish,
		Seasons: []domain.Season{
			{SeasonNumber: 1, Monitored: true},
		},
	}
	otherEps := []domain.Episode{
		{
			TVDBID:        9001,
			SeasonNumber:  1,
			EpisodeNumber: 1,
			Title:         "Pilot",
			AirDate:       "2008-01-20",
			AirDateUTC:    ptrTime(time.Date(2008, 1, 21, 2, 0, 0, 0, time.UTC)),
		},
	}

	provider := &stubTVProvider{
		searchRes: map[string][]domain.Series{
			"Severance": {sev, other},
		},
		byTVDB: map[int]*metadata.TVSeriesDetails{
			371980: {Series: sev, Episodes: sevEpisodes},
			81189:  {Series: other, Episodes: otherEps},
		},
		byIMDB: map[string]*metadata.TVSeriesDetails{
			"tt11280740": {Series: sev, Episodes: sevEpisodes},
			"tt0903747":  {Series: other, Episodes: otherEps},
		},
	}

	svc := library.NewSeriesService(st, provider, library.WithSeriesClock(func() time.Time { return fixedNow }))
	return st, svc, provider, rootDir, profile.ID, tag1.ID, tag2.ID, fixedNow
}

func TestSeriesLookupAndAnnotation(t *testing.T) {
	ctx := context.Background()
	_, svc, _, rootDir, profileID, _, _, _ := setupSeriesFixture(t)

	// Before adding: tvdb:, imdb:, bare tt, and free-text search leave ID=0.
	byTVDB, err := svc.Lookup(ctx, "tvdb:371980")
	if err != nil || len(byTVDB) != 1 || byTVDB[0].TVDBID != 371980 || byTVDB[0].ID != 0 {
		t.Fatalf("Lookup tvdb:371980 = %+v, err=%v", byTVDB, err)
	}
	byIMDB, err := svc.Lookup(ctx, "imdb:tt11280740")
	if err != nil || len(byIMDB) != 1 || byIMDB[0].TVDBID != 371980 || byIMDB[0].ID != 0 {
		t.Fatalf("Lookup imdb:tt11280740 = %+v, err=%v", byIMDB, err)
	}
	byBare, err := svc.Lookup(ctx, "tt11280740")
	if err != nil || len(byBare) != 1 || byBare[0].TVDBID != 371980 {
		t.Fatalf("Lookup bare tt11280740 = %+v, err=%v", byBare, err)
	}

	added, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           371980,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
		Monitored:        true,
		SeasonFolder:     true,
		MonitorOption:    "all",
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	// After adding: free-text search annotates tracked series (371980) and leaves untracked (81189) unannotated.
	res, err := svc.Lookup(ctx, "Severance")
	if err != nil || len(res) != 2 {
		t.Fatalf("Lookup Severance = %+v, err=%v", res, err)
	}
	if res[0].ID != added.ID || res[0].Path != added.Path || res[0].AddedAt.IsZero() {
		t.Fatalf("expected annotated tracked series, got %+v", res[0])
	}
	if res[1].ID != 0 || res[1].Path != "" || !res[1].AddedAt.IsZero() {
		t.Fatalf("expected unannotated untracked series, got %+v", res[1])
	}
}

func TestSeriesAddMonitorOptionsAndValidation(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name          string
		monitorOption string
		seasons       []domain.Season
		wantSeasons   map[int]bool
		wantMonitored map[string]bool
	}{
		{
			name:          "all monitors all regular seasons and episodes",
			monitorOption: "all",
			wantSeasons:   map[int]bool{0: false, 1: true, 2: true},
			wantMonitored: map[string]bool{"S00E01": false, "S01E01": true, "S01E02": true, "S02E01": true, "S02E02": true},
		},
		{
			name:          "future monitors only unaired episodes",
			monitorOption: "future",
			wantSeasons:   map[int]bool{0: false, 1: false, 2: true},
			wantMonitored: map[string]bool{"S00E01": false, "S01E01": false, "S01E02": false, "S02E01": true, "S02E02": true},
		},
		{
			name:          "missing monitors all episodes without files",
			monitorOption: "missing",
			wantSeasons:   map[int]bool{0: false, 1: true, 2: true},
			wantMonitored: map[string]bool{"S00E01": false, "S01E01": true, "S01E02": true, "S02E01": true, "S02E02": true},
		},
		{
			name:          "firstSeason monitors only season 1",
			monitorOption: "firstSeason",
			wantSeasons:   map[int]bool{0: false, 1: true, 2: false},
			wantMonitored: map[string]bool{"S00E01": false, "S01E01": true, "S01E02": true, "S02E01": false, "S02E02": false},
		},
		{
			name:          "latestSeason monitors only season 2",
			monitorOption: "latestSeason",
			wantSeasons:   map[int]bool{0: false, 1: false, 2: true},
			wantMonitored: map[string]bool{"S00E01": false, "S01E01": false, "S01E02": false, "S02E01": true, "S02E02": true},
		},
		{
			name:          "pilot monitors only S01E01",
			monitorOption: "pilot",
			wantSeasons:   map[int]bool{0: false, 1: true, 2: false},
			wantMonitored: map[string]bool{"S00E01": false, "S01E01": true, "S01E02": false, "S02E01": false, "S02E02": false},
		},
		{
			name:          "none unmonitors all seasons and episodes",
			monitorOption: "none",
			wantSeasons:   map[int]bool{0: false, 1: false, 2: false},
			wantMonitored: map[string]bool{"S00E01": false, "S01E01": false, "S01E02": false, "S02E01": false, "S02E02": false},
		},
		{
			name:          "existing leaves all unmonitored when no files exist",
			monitorOption: "existing",
			wantSeasons:   map[int]bool{0: false, 1: false, 2: false},
			wantMonitored: map[string]bool{"S00E01": false, "S01E01": false, "S01E02": false, "S02E01": false, "S02E02": false},
		},
		{
			name:          "explicit season overrides adjust monitor flags",
			monitorOption: "all",
			seasons:       []domain.Season{{SeasonNumber: 0, Monitored: true}, {SeasonNumber: 2, Monitored: false}},
			wantSeasons:   map[int]bool{0: true, 1: true, 2: false},
			wantMonitored: map[string]bool{"S00E01": true, "S01E01": true, "S01E02": true, "S02E01": false, "S02E02": false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, svc, _, rootDir, profileID, tag1ID, tag2ID, _ := setupSeriesFixture(t)
			added, err := svc.Add(ctx, library.AddSeriesRequest{
				TVDBID:           371980,
				QualityProfileID: profileID,
				RootFolderPath:   rootDir,
				Monitored:        true,
				SeasonFolder:     true,
				MonitorOption:    tc.monitorOption,
				Seasons:          tc.seasons,
				Tags:             []int64{tag1ID, tag2ID},
			})
			if err != nil {
				t.Fatalf("Add(%s): %v", tc.monitorOption, err)
			}

			wantPath := filepath.Join(rootDir, "Severance")
			if added.Path != wantPath {
				t.Fatalf("Path = %q, want %q", added.Path, wantPath)
			}
			if len(added.Tags) != 2 || len(added.AlternateTitles) != 2 {
				t.Fatalf("expected 2 tags and 2 alt titles, got tags=%d alts=%d", len(added.Tags), len(added.AlternateTitles))
			}
			for _, sec := range added.Seasons {
				if want, ok := tc.wantSeasons[sec.SeasonNumber]; ok && sec.Monitored != want {
					t.Fatalf("season %d Monitored = %v, want %v", sec.SeasonNumber, sec.Monitored, want)
				}
			}

			eps, err := svc.ListEpisodes(ctx, added.ID, nil)
			if err != nil {
				t.Fatalf("ListEpisodes: %v", err)
			}
			for _, ep := range eps {
				key := fmt.Sprintf("S%02dE%02d", ep.SeasonNumber, ep.EpisodeNumber)
				if want, ok := tc.wantMonitored[key]; ok && ep.Monitored != want {
					t.Fatalf("%s Monitored = %v, want %v", key, ep.Monitored, want)
				}
			}
		})
	}

	// Duplicate TVDB ID rejected with ErrAlreadyExists, explicit Path works without RootFolderPath,
	// and invalid inputs fail cleanly.
	_, svc, _, rootDir, profileID, _, _, _ := setupSeriesFixture(t)
	if _, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           371980,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
		Monitored:        true,
		SeasonFolder:     true,
	}); err != nil {
		t.Fatalf("Add primary: %v", err)
	}
	if _, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           371980,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
	}); !errors.Is(err, library.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", err)
	}
	explicitPath := filepath.Join(rootDir, "Breaking Bad Custom")
	bb, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           81189,
		QualityProfileID: profileID,
		Path:             explicitPath,
		Monitored:        true,
	})
	if err != nil {
		t.Fatalf("Add with explicit Path: %v", err)
	}
	if bb.Path != explicitPath || bb.RootFolderPath != rootDir {
		t.Fatalf("unexpected explicit path resolution: path=%q root=%q", bb.Path, bb.RootFolderPath)
	}
	if _, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           999,
		QualityProfileID: profileID,
		RootFolderPath:   "relative/tv",
	}); !errors.Is(err, library.ErrInvalidRootFolder) {
		t.Fatalf("expected ErrInvalidRootFolder, got %v", err)
	}
}

func TestSeriesRefreshPreservesMonitoredAndEpisodeFiles(t *testing.T) {
	ctx := context.Background()
	st, svc, provider, rootDir, profileID, _, _, fixedNow := setupSeriesFixture(t)

	added, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           371980,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
		Monitored:        true,
		SeasonFolder:     true,
		MonitorOption:    "all",
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	eps, err := svc.ListEpisodes(ctx, added.ID, nil)
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	var s1e1, s1e2 domain.Episode
	for _, ep := range eps {
		if ep.SeasonNumber == 1 && ep.EpisodeNumber == 1 {
			s1e1 = ep
		}
		if ep.SeasonNumber == 1 && ep.EpisodeNumber == 2 {
			s1e2 = ep
		}
	}

	// Link an episode file to S01E01 and unmonitor S01E02 + Season 2.
	qmBytes, _ := json.Marshal(domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision()))
	ef, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      added.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 1/Severance - S01E01.mkv",
		Path:          filepath.Join(added.Path, "Season 1", "Severance - S01E01.mkv"),
		Size:          1_500_000_000,
		DateAdded:     fixedNow.Format(time.RFC3339),
		QualityJson:   string(qmBytes),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}
	if err := st.WriteQueries().SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true},
		ID:            s1e1.ID,
	}); err != nil {
		t.Fatalf("SetEpisodeFileID: %v", err)
	}
	if err := svc.SetEpisodesMonitored(ctx, []int64{s1e2.ID}, false); err != nil {
		t.Fatalf("SetEpisodesMonitored: %v", err)
	}
	if err := svc.SetSeasonMonitored(ctx, added.ID, 2, false); err != nil {
		t.Fatalf("SetSeasonMonitored: %v", err)
	}

	// Update upstream metadata with new overview, alt title, renamed S01E01, and a brand-new S01E03 + S02E03.
	provider.mu.Lock()
	d := provider.byTVDB[371980]
	d.Series.Overview = "Updated Severance overview v2"
	d.Series.AlternateTitles = []domain.SeriesAltTitle{{Title: "Severance Refreshed"}}
	d.Episodes[1].Title = "Good News About Hell (Updated)"
	d.Episodes = append(d.Episodes,
		domain.Episode{
			TVDBID:        8005,
			SeasonNumber:  1,
			EpisodeNumber: 3,
			Title:         "In Perpetuity",
			AirDate:       "2026-12-08",
			AirDateUTC:    ptrTime(time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)),
			Monitored:     true,
		},
		domain.Episode{
			TVDBID:        8006,
			SeasonNumber:  2,
			EpisodeNumber: 3,
			Title:         "Who Is Alive?",
			AirDate:       "2026-12-26",
			AirDateUTC:    ptrTime(time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)),
			Monitored:     true,
		},
	)
	provider.mu.Unlock()

	refreshedCount, err := svc.RefreshAll(ctx)
	if err != nil || refreshedCount != 1 {
		t.Fatalf("RefreshAll = (%d, %v), want (1, nil)", refreshedCount, err)
	}
	if provider.forceChecks.Load() == 0 {
		t.Fatalf("expected Refresh to pass metadata.WithForceRefresh(ctx)")
	}

	got, err := svc.Get(ctx, added.ID)
	if err != nil {
		t.Fatalf("Get after Refresh: %v", err)
	}
	if got.Overview != "Updated Severance overview v2" {
		t.Fatalf("Overview = %q, want updated", got.Overview)
	}
	if len(got.AlternateTitles) != 1 || got.AlternateTitles[0].Title != "Severance Refreshed" {
		t.Fatalf("unexpected refreshed alt titles: %+v", got.AlternateTitles)
	}

	epsAfter, err := svc.ListEpisodes(ctx, added.ID, nil)
	if err != nil {
		t.Fatalf("ListEpisodes after refresh: %v", err)
	}
	byCode := make(map[string]domain.Episode, len(epsAfter))
	for _, ep := range epsAfter {
		byCode[fmt.Sprintf("S%02dE%02d", ep.SeasonNumber, ep.EpisodeNumber)] = ep
	}
	if byCode["S01E01"].Title != "Good News About Hell (Updated)" || !byCode["S01E01"].HasFile() || *byCode["S01E01"].EpisodeFileID != ef.ID {
		t.Fatalf("S01E01 did not preserve EpisodeFileID or update title: %+v", byCode["S01E01"])
	}
	if byCode["S01E02"].Monitored {
		t.Fatalf("expected user-unmonitored S01E02 to stay unmonitored after Refresh")
	}
	if !byCode["S01E03"].Monitored {
		t.Fatalf("expected new S01E03 in monitored Season 1 to be monitored")
	}
	if byCode["S02E01"].Monitored || byCode["S02E03"].Monitored {
		t.Fatalf("expected episodes in unmonitored Season 2 to stay/inherit unmonitored: E01=%v E03=%v", byCode["S02E01"].Monitored, byCode["S02E03"].Monitored)
	}
}

func TestSeriesRefreshKeepsPathEditedDuringMetadataLookup(t *testing.T) {
	ctx := context.Background()
	_, svc, provider, root, profile, _, _, _ := setupSeriesFixture(t)
	series, err := svc.Add(ctx, library.AddSeriesRequest{TVDBID: 371980, QualityProfileID: profile, RootFolderPath: root})
	if err != nil {
		t.Fatal(err)
	}
	updated := *series
	updated.Path = filepath.Join(root, "Severance renamed")
	provider.onRefresh = func() {
		if _, err := svc.Update(ctx, updated); err != nil {
			t.Fatal(err)
		}
	}
	if refreshed, err := svc.Refresh(ctx, series.ID); err != nil || refreshed.Path != updated.Path {
		t.Fatalf("refresh should keep the edited path: %+v, %v", refreshed, err)
	}
}

func TestSeriesUpdateRequiresPendingImportCleanupBeforeChangingPath(t *testing.T) {
	ctx := context.Background()
	st, svc, _, root, profile, _, _, now := setupSeriesFixture(t)
	series, err := svc.Add(ctx, library.AddSeriesRequest{TVDBID: 371980, QualityProfileID: profile, RootFolderPath: root})
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("importer:pending_cleanup:series:%d", series.ID)
	saveJournal := func(journal string) {
		t.Helper()
		if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
			Key: key, ValueJson: journal, UpdatedAt: now.Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
	}
	updated := *series
	updated.Path = filepath.Join(root, "Severance renamed")
	for _, journal := range []string{
		`[{"id":"pending-promotion","kind":"replaced","isSidecar":true,"sidecarStagePath":"staged.srt"}]`,
		`[{"id":"pending-source-cleanup","kind":"source"}]`,
		`[{"id":"pending-replaced-cleanup","kind":"replaced","isSidecar":true}]`,
	} {
		saveJournal(journal)
		if _, err := svc.Update(ctx, updated); !errors.Is(err, library.ErrInvalidRootFolder) {
			t.Fatalf("path update should require completion of %s, got %v", journal, err)
		}
	}
	current, err := svc.Get(ctx, series.ID)
	if err != nil || current.Path != series.Path {
		t.Fatalf("rejected update changed the stored path: %+v, %v", current, err)
	}
	current.Monitored = !current.Monitored
	if saved, err := svc.Update(ctx, *current); err != nil || saved.Monitored != current.Monitored {
		t.Fatalf("pending cleanup should not block non-path edits: %+v, %v", saved, err)
	}

	saveJournal(`[]`)
	if saved, err := svc.Update(ctx, updated); err != nil || saved.Path != updated.Path {
		t.Fatalf("path update should work after cleanup: %+v, %v", saved, err)
	}
}

func TestSeriesUpdateRejectsAnotherSeriesDirectory(t *testing.T) {
	ctx := context.Background()
	_, svc, _, root, profile, _, _, _ := setupSeriesFixture(t)
	severance, err := svc.Add(ctx, library.AddSeriesRequest{TVDBID: 371980, QualityProfileID: profile, RootFolderPath: root})
	if err != nil {
		t.Fatal(err)
	}
	other, err := svc.Add(ctx, library.AddSeriesRequest{TVDBID: 81189, QualityProfileID: profile, RootFolderPath: root})
	if err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"the same directory":    other.Path,
		"a directory inside it": filepath.Join(other.Path, "Severance"),
	} {
		moved := *severance
		moved.Path = path
		if _, err := svc.Update(ctx, moved); !errors.Is(err, library.ErrSeriesPathInUse) {
			t.Fatalf("moving into %s (%q) = %v, want ErrSeriesPathInUse", name, path, err)
		}
	}
	if current, err := svc.Get(ctx, severance.ID); err != nil || current.Path != severance.Path {
		t.Fatalf("rejected move changed the stored path: %+v, %v", current, err)
	}
}

func TestSeriesCalendarMissingStatsAndToggles(t *testing.T) {
	ctx := context.Background()
	st, svc, _, rootDir, profileID, tag1ID, tag2ID, fixedNow := setupSeriesFixture(t)

	sev, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           371980,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
		Monitored:        true,
		SeasonFolder:     true,
		MonitorOption:    "all",
		Tags:             []int64{tag1ID},
	})
	if err != nil {
		t.Fatalf("Add Severance: %v", err)
	}

	// Add Breaking Bad as unmonitored series airing within calendar window?
	// Let's test unmonitored toggle via Update + SetSeasonMonitored + SetEpisodesMonitored.
	bb, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           81189,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
		Monitored:        false,
		SeasonFolder:     false,
		MonitorOption:    "all",
	})
	if err != nil {
		t.Fatalf("Add Breaking Bad: %v", err)
	}

	// List returns both series with seasons & tags.
	allSeries, err := svc.List(ctx)
	if err != nil || len(allSeries) != 2 {
		t.Fatalf("List = %d series, err=%v", len(allSeries), err)
	}

	// Update Severance: change tags, seriesType, quality profile, season 2 monitored=false.
	sev.Tags = []int64{tag2ID}
	sev.SeriesType = domain.SeriesTypeDaily
	sev.Seasons = []domain.Season{{SeasonNumber: 2, Monitored: false}}
	updatedSev, err := svc.Update(ctx, *sev)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updatedSev.SeriesType != domain.SeriesTypeDaily || len(updatedSev.Tags) != 1 || updatedSev.Tags[0] != tag2ID {
		t.Fatalf("unexpected updated series: %+v", updatedSev)
	}

	// Calendar in [2026-12-01, 2026-12-20]:
	// With includeUnmonitored=false, Season 2 was unmonitored above, so only S01E01 & S01E02 match.
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	calMon, err := svc.Calendar(ctx, start, end, false)
	if err != nil || len(calMon) != 2 {
		t.Fatalf("Calendar(monitored) = %d, err=%v", len(calMon), err)
	}
	if calMon[0].Series.ID != sev.ID || calMon[0].Series.Title != "Severance" {
		t.Fatalf("expected parent Series summary joined on CalendarEpisode, got %+v", calMon[0].Series)
	}

	// With includeUnmonitored=true, all 4 Dec 2026 episodes match.
	calAll, err := svc.Calendar(ctx, start, end, true)
	if err != nil || len(calAll) != 4 {
		t.Fatalf("Calendar(includeUnmonitored) = %d, err=%v", len(calAll), err)
	}

	// Re-monitor Season 2, and unmonitor S01E02 individually.
	if err := svc.SetSeasonMonitored(ctx, sev.ID, 2, true); err != nil {
		t.Fatalf("SetSeasonMonitored: %v", err)
	}
	season1Num := 1
	s1Eps, err := svc.ListEpisodes(ctx, sev.ID, &season1Num)
	if err != nil || len(s1Eps) != 2 {
		t.Fatalf("ListEpisodes(season 1) = %d, err=%v", len(s1Eps), err)
	}
	if err := svc.SetEpisodesMonitored(ctx, []int64{s1Eps[1].ID}, false); err != nil {
		t.Fatalf("SetEpisodesMonitored: %v", err)
	}
	gotEp, err := svc.GetEpisode(ctx, s1Eps[1].ID)
	if err != nil || gotEp.Monitored {
		t.Fatalf("GetEpisode after unmonitor = %+v, err=%v", gotEp, err)
	}

	// MissingEpisodes at fixedNow (2026-12-09):
	// Severance S01E01 is aired & monitored & no file -> missing!
	// Severance S01E02 is unmonitored -> NOT missing.
	// Severance S02E01/E02 are future (Dec 12/19) -> NOT missing.
	// Breaking Bad is unmonitored series -> NOT missing.
	missing, total, err := svc.MissingEpisodes(ctx, 10, 0)
	if err != nil || total != 1 || len(missing) != 1 || missing[0].ID != s1Eps[0].ID {
		t.Fatalf("MissingEpisodes = (%+v, total=%d, err=%v), want S01E01", missing, total, err)
	}

	// Attach an episode file to S01E01 and check SeriesStats, ListEpisodeFiles, DeleteEpisodeFile.
	if err := os.MkdirAll(filepath.Join(sev.Path, "Season 1"), 0o755); err != nil {
		t.Fatalf("MkdirAll Season 1: %v", err)
	}
	epDiskPath := filepath.Join(sev.Path, "Season 1", "Severance - S01E01.mkv")
	if err := os.WriteFile(epDiskPath, []byte("episode-bytes"), 0o644); err != nil {
		t.Fatalf("WriteFile episode: %v", err)
	}
	qmBytes, _ := json.Marshal(domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision()))
	ef, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      sev.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 1/Severance - S01E01.mkv",
		Path:          epDiskPath,
		Size:          2_048,
		DateAdded:     fixedNow.Format(time.RFC3339),
		QualityJson:   string(qmBytes),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}
	if err := st.WriteQueries().SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true},
		ID:            s1Eps[0].ID,
	}); err != nil {
		t.Fatalf("SetEpisodeFileID: %v", err)
	}

	stats, err := svc.SeriesStats(ctx, sev.ID)
	if err != nil {
		t.Fatalf("SeriesStats: %v", err)
	}
	if stats.SeasonCount != 2 || stats.TotalEpisodeCount != 4 || stats.EpisodeCount != 1 || stats.EpisodeFileCount != 1 || stats.SizeOnDisk != 2_048 || stats.PercentComplete != 100 {
		t.Fatalf("unexpected SeriesStats: %+v", stats)
	}

	files, err := svc.ListEpisodeFiles(ctx, sev.ID)
	if err != nil || len(files) != 1 || files[0].Size != 2_048 {
		t.Fatalf("ListEpisodeFiles = %+v, err=%v", files, err)
	}

	// DeleteEpisodeFile clears episode_file_id and deletes file from disk.
	if err := svc.DeleteEpisodeFile(ctx, ef.ID, true); err != nil {
		t.Fatalf("DeleteEpisodeFile: %v", err)
	}
	if _, err := os.Stat(epDiskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected episode file deleted from disk, stat err=%v", err)
	}
	epAfterDel, err := svc.GetEpisode(ctx, s1Eps[0].ID)
	if err != nil || epAfterDel.HasFile() {
		t.Fatalf("expected episode_file_id cleared after DeleteEpisodeFile, got %+v, err=%v", epAfterDel, err)
	}

	_ = bb
}

func TestSeriesDeleteSafetyAndCascades(t *testing.T) {
	ctx := context.Background()
	st, svc, _, rootDir, profileID, _, _, _ := setupSeriesFixture(t)

	sev, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           371980,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
		Monitored:        true,
		SeasonFolder:     true,
	})
	if err != nil {
		t.Fatalf("Add Severance: %v", err)
	}
	bb, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           81189,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
		Monitored:        true,
		SeasonFolder:     true,
	})
	if err != nil {
		t.Fatalf("Add Breaking Bad: %v", err)
	}

	// DB-only delete leaves disk files intact and cascades DB children.
	if err := os.MkdirAll(bb.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll bb.Path: %v", err)
	}
	bbFile := filepath.Join(bb.Path, "pilot.mkv")
	if err := os.WriteFile(bbFile, []byte("keep-me"), 0o644); err != nil {
		t.Fatalf("WriteFile bbFile: %v", err)
	}
	if err := svc.Delete(ctx, bb.ID, false); err != nil {
		t.Fatalf("Delete(deleteFiles=false): %v", err)
	}
	if _, err := os.Stat(bbFile); err != nil {
		t.Fatalf("expected disk file preserved on deleteFiles=false, err=%v", err)
	}
	if _, err := svc.Get(ctx, bb.ID); !errors.Is(err, library.ErrSeriesNotFound) {
		t.Fatalf("expected ErrSeriesNotFound after Delete, got %v", err)
	}
	if eps, _ := st.ReadQueries().ListEpisodesBySeries(ctx, bb.ID); len(eps) != 0 {
		t.Fatalf("expected episodes cascaded on Delete, got %d", len(eps))
	}

	// Symlink escape refusal when deleteFiles=true.
	outsideDir := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("MkdirAll outsideDir: %v", err)
	}
	if err := os.Symlink(outsideDir, sev.Path); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := svc.Delete(ctx, sev.ID, true); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("expected ErrPathOutsideAllowedRoot on symlink escape, got %v", err)
	}

	// Replace symlink with real directory and verify deleteFiles=true removes folder + DB row.
	if err := os.Remove(sev.Path); err != nil {
		t.Fatalf("Remove symlink: %v", err)
	}
	if err := os.MkdirAll(sev.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll sev.Path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sev.Path, "ep.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatalf("WriteFile ep.mkv: %v", err)
	}
	if err := svc.Delete(ctx, sev.ID, true); err != nil {
		t.Fatalf("Delete(deleteFiles=true): %v", err)
	}
	if _, err := os.Stat(sev.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected series directory deleted, stat err=%v", err)
	}
	if _, err := svc.GetByTVDBID(ctx, 371980); !errors.Is(err, library.ErrSeriesNotFound) {
		t.Fatalf("expected ErrSeriesNotFound after Delete, got %v", err)
	}

	// Refuses to delete root folder itself even if series.Path was corrupted to equal rootDir.
	corrupt, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           81189,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
		Monitored:        true,
	})
	if err != nil {
		t.Fatalf("Add corrupt test series: %v", err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE series SET path = ? WHERE id = ?`, rootDir, corrupt.ID); err != nil {
		t.Fatalf("corrupt series path: %v", err)
	}
	if err := svc.Delete(ctx, corrupt.ID, true); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("expected ErrPathOutsideAllowedRoot when deleting root folder itself, got %v", err)
	}
	if _, err := os.Stat(rootDir); err != nil {
		t.Fatalf("expected rootDir intact after refused Delete, err=%v", err)
	}
}

func TestRestrictiveMonitorOptionsNotUndoneByLookupSeasons(t *testing.T) {
	ctx := context.Background()
	_, svc, provider, rootDir, profileID, _, _, fixedNow := setupSeriesFixture(t)

	past1 := fixedNow.Add(-40 * 24 * time.Hour)
	past2 := fixedNow.Add(-10 * 24 * time.Hour)
	future1 := fixedNow.Add(10 * 24 * time.Hour)

	lookupSeasons := []domain.Season{
		{SeasonNumber: 0, Monitored: false},
		{SeasonNumber: 1, Monitored: true},
		{SeasonNumber: 2, Monitored: true},
	}

	cases := []struct {
		name                string
		tvdbID              int
		option              string
		seasonsOverride     []domain.Season
		wantSeasonMonitored map[int]bool
		wantMonitoredPairs  map[[2]int]bool
	}{
		{
			name:            "none",
			tvdbID:          910001,
			option:          "none",
			seasonsOverride: lookupSeasons,
			wantSeasonMonitored: map[int]bool{
				0: false, 1: false, 2: false,
			},
			wantMonitoredPairs: map[[2]int]bool{
				{0, 1}: false, {1, 1}: false, {1, 2}: false, {2, 1}: false, {2, 2}: false,
			},
		},
		{
			name:            "future",
			tvdbID:          910002,
			option:          "future",
			seasonsOverride: lookupSeasons,
			wantSeasonMonitored: map[int]bool{
				0: false, 1: false, 2: true,
			},
			wantMonitoredPairs: map[[2]int]bool{
				{0, 1}: false, {1, 1}: false, {1, 2}: false, {2, 1}: false, {2, 2}: true,
			},
		},
		{
			name:            "firstSeason",
			tvdbID:          910003,
			option:          "firstSeason",
			seasonsOverride: lookupSeasons,
			wantSeasonMonitored: map[int]bool{
				0: false, 1: true, 2: false,
			},
			wantMonitoredPairs: map[[2]int]bool{
				{0, 1}: false, {1, 1}: true, {1, 2}: true, {2, 1}: false, {2, 2}: false,
			},
		},
		{
			name:            "latestSeason",
			tvdbID:          910004,
			option:          "latestSeason",
			seasonsOverride: lookupSeasons,
			wantSeasonMonitored: map[int]bool{
				0: false, 1: false, 2: true,
			},
			wantMonitoredPairs: map[[2]int]bool{
				{0, 1}: false, {1, 1}: false, {1, 2}: false, {2, 1}: true, {2, 2}: true,
			},
		},
		{
			name:            "pilot",
			tvdbID:          910005,
			option:          "pilot",
			seasonsOverride: lookupSeasons,
			wantSeasonMonitored: map[int]bool{
				0: false, 1: true, 2: false,
			},
			wantMonitoredPairs: map[[2]int]bool{
				{0, 1}: false, {1, 1}: true, {1, 2}: false, {2, 1}: false, {2, 2}: false,
			},
		},
		{
			name:            "existing",
			tvdbID:          910006,
			option:          "existing",
			seasonsOverride: lookupSeasons,
			wantSeasonMonitored: map[int]bool{
				0: false, 1: false, 2: false,
			},
			wantMonitoredPairs: map[[2]int]bool{
				{0, 1}: false, {1, 1}: false, {1, 2}: false, {2, 1}: false, {2, 2}: false,
			},
		},
		{
			name:   "firstSeason_honors_explicit_false_exclusion",
			tvdbID: 910007,
			option: "firstSeason",
			seasonsOverride: []domain.Season{
				{SeasonNumber: 1, Monitored: false},
				{SeasonNumber: 2, Monitored: true},
			},
			wantSeasonMonitored: map[int]bool{
				0: false, 1: false, 2: false,
			},
			wantMonitoredPairs: map[[2]int]bool{
				{0, 1}: false, {1, 1}: false, {1, 2}: false, {2, 1}: false, {2, 2}: false,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider.byTVDB[tc.tvdbID] = &metadata.TVSeriesDetails{
				Series: domain.Series{
					TVDBID: tc.tvdbID,
					Title:  fmt.Sprintf("Monitor Test %s", tc.name),
					Year:   2025,
					Status: domain.SeriesStatusContinuing,
					Seasons: []domain.Season{
						{SeasonNumber: 0},
						{SeasonNumber: 1},
						{SeasonNumber: 2},
					},
				},
				Episodes: []domain.Episode{
					{TVDBID: tc.tvdbID*10 + 1, SeasonNumber: 0, EpisodeNumber: 1, Title: "Special", AirDate: past1.Format("2006-01-02"), AirDateUTC: &past1},
					{TVDBID: tc.tvdbID*10 + 2, SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", AirDate: past1.Format("2006-01-02"), AirDateUTC: &past1},
					{TVDBID: tc.tvdbID*10 + 3, SeasonNumber: 1, EpisodeNumber: 2, Title: "S1E2", AirDate: past2.Format("2006-01-02"), AirDateUTC: &past2},
					{TVDBID: tc.tvdbID*10 + 4, SeasonNumber: 2, EpisodeNumber: 1, Title: "S2E1", AirDate: past2.Format("2006-01-02"), AirDateUTC: &past2},
					{TVDBID: tc.tvdbID*10 + 5, SeasonNumber: 2, EpisodeNumber: 2, Title: "S2E2 Future", AirDate: future1.Format("2006-01-02"), AirDateUTC: &future1},
				},
			}

			added, err := svc.Add(ctx, library.AddSeriesRequest{
				TVDBID:           tc.tvdbID,
				QualityProfileID: profileID,
				RootFolderPath:   rootDir,
				Monitored:        true,
				MonitorOption:    tc.option,
				Seasons:          tc.seasonsOverride,
			})
			if err != nil {
				t.Fatalf("Add(%s): %v", tc.name, err)
			}

			persisted, err := svc.Get(ctx, added.ID)
			if err != nil {
				t.Fatalf("Get(%d): %v", added.ID, err)
			}
			gotSeasonMonitored := make(map[int]bool, len(persisted.Seasons))
			for _, season := range persisted.Seasons {
				if _, dup := gotSeasonMonitored[season.SeasonNumber]; dup {
					t.Fatalf("mode %s duplicate season %d", tc.name, season.SeasonNumber)
				}
				gotSeasonMonitored[season.SeasonNumber] = season.Monitored
			}
			if !maps.Equal(gotSeasonMonitored, tc.wantSeasonMonitored) {
				t.Fatalf("mode %s persisted season monitored map = %v, want %v", tc.name, gotSeasonMonitored, tc.wantSeasonMonitored)
			}

			eps, err := svc.ListEpisodes(ctx, added.ID, nil)
			if err != nil {
				t.Fatalf("ListEpisodes: %v", err)
			}
			gotMonitoredPairs := make(map[[2]int]bool, len(eps))
			for _, ep := range eps {
				key := [2]int{ep.SeasonNumber, ep.EpisodeNumber}
				if _, dup := gotMonitoredPairs[key]; dup {
					t.Fatalf("mode %s duplicate episode %v", tc.name, key)
				}
				gotMonitoredPairs[key] = ep.Monitored
			}
			if !maps.Equal(gotMonitoredPairs, tc.wantMonitoredPairs) {
				t.Fatalf("mode %s persisted monitored map = %v, want %v", tc.name, gotMonitoredPairs, tc.wantMonitoredPairs)
			}
		})
	}
}

func TestDeleteSeriesAndEpisodeFileRefuseInRootSymlinkLeaves(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "tv")
	siblingSeriesDir := filepath.Join(rootDir, "Sibling Show")
	if err := os.MkdirAll(siblingSeriesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	siblingSentinel := filepath.Join(siblingSeriesDir, "keep.mkv")
	if err := os.WriteFile(siblingSentinel, []byte("keep-series"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	svc := library.NewSeriesService(st, nil)

	// Subtest 1: DeleteSeries refuses an in-root symlink leaf pointing at a sibling series directory.
	symlinkSeriesDir := filepath.Join(rootDir, "Linked Show")
	if err := os.Symlink(siblingSeriesDir, symlinkSeriesDir); err != nil {
		t.Fatalf("Symlink series: %v", err)
	}
	linkedSeries, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:           91001,
		Title:            "Linked Show",
		CleanTitle:       "linked show",
		SortTitle:        "linked show",
		TitleSlug:        "linked-show",
		Status:           "continuing",
		SeriesType:       "standard",
		Path:             symlinkSeriesDir,
		RootFolderPath:   rootDir,
		QualityProfileID: qp.ID,
		Monitored:        1,
		GenresJson:       "[]",
		ImagesJson:       "[]",
		RatingsJson:      "{}",
		AddedAt:          nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries linked: %v", err)
	}
	if err := svc.Delete(ctx, linkedSeries.ID, true); !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("Delete on in-root symlink series dir error = %v, want ErrPathTraversal", err)
	}
	if _, err := os.Stat(siblingSentinel); err != nil {
		t.Fatalf("sibling series sentinel deleted through symlink: %v", err)
	}

	// Subtest 2: DeleteEpisodeFile refuses a symlink leaf pointing at another file inside the series dir.
	realSeriesDir := filepath.Join(rootDir, "Real Show")
	seasonDir := filepath.Join(realSeriesDir, "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realEpPath := filepath.Join(seasonDir, "Real.Show.S01E01.mkv")
	if err := os.WriteFile(realEpPath, []byte("real-episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkEpPath := filepath.Join(seasonDir, "Real.Show.S01E02.mkv")
	if err := os.Symlink(realEpPath, linkEpPath); err != nil {
		t.Fatalf("Symlink episode file: %v", err)
	}

	realSeries, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:           91002,
		Title:            "Real Show",
		CleanTitle:       "real show",
		SortTitle:        "real show",
		TitleSlug:        "real-show",
		Status:           "continuing",
		SeriesType:       "standard",
		Path:             realSeriesDir,
		RootFolderPath:   rootDir,
		QualityProfileID: qp.ID,
		Monitored:        1,
		GenresJson:       "[]",
		ImagesJson:       "[]",
		RatingsJson:      "{}",
		AddedAt:          nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries real: %v", err)
	}
	efRow, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      realSeries.ID,
		SeasonNumber:  1,
		RelativePath:  filepath.Join("Season 01", "Real.Show.S01E02.mkv"),
		Path:          linkEpPath,
		Size:          12,
		DateAdded:     nowStr,
		QualityJson:   "{}",
		LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}

	if err := svc.DeleteEpisodeFile(ctx, efRow.ID, true); !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("DeleteEpisodeFile on symlink leaf error = %v, want ErrPathTraversal", err)
	}
	if _, err := os.Stat(realEpPath); err != nil {
		t.Fatalf("target episode file deleted via symlink: %v", err)
	}
	if _, err := os.Lstat(linkEpPath); err != nil {
		t.Fatalf("symlink episode file unexpectedly removed: %v", err)
	}
}

func TestDeleteEpisodeFilePreservesWhitespaceFilename(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "tv")
	seriesDir := filepath.Join(rootDir, "Space Show")
	seasonDir := filepath.Join(seriesDir, "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	series, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:           91050,
		Title:            "Space Show",
		CleanTitle:       "space show",
		SortTitle:        "space show",
		TitleSlug:        "space-show",
		Status:           "continuing",
		SeriesType:       "standard",
		Path:             seriesDir,
		RootFolderPath:   rootDir,
		QualityProfileID: qp.ID,
		Monitored:        1,
		GenresJson:       "[]",
		ImagesJson:       "[]",
		RatingsJson:      "{}",
		AddedAt:          nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}

	svc := library.NewSeriesService(st, nil)

	// Case 1: Leading-space filename.
	t.Run("leading space relative path", func(t *testing.T) {
		epLeadingSpace := filepath.Join(seriesDir, " Space.Show.S01E03.mkv")
		epTrimmedLeading := filepath.Join(seriesDir, "Space.Show.S01E03.mkv")
		if err := os.WriteFile(epLeadingSpace, []byte("leading-space"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(epTrimmedLeading, []byte("trimmed-keep-leading"), 0o644); err != nil {
			t.Fatal(err)
		}
		efLead, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
			SeriesID:      series.ID,
			SeasonNumber:  1,
			RelativePath:  " Space.Show.S01E03.mkv",
			Path:          "",
			Size:          13,
			DateAdded:     nowStr,
			QualityJson:   "{}",
			LanguagesJson: "[]",
		})
		if err != nil {
			t.Fatalf("CreateEpisodeFile efLead: %v", err)
		}
		if err := svc.DeleteEpisodeFile(ctx, efLead.ID, true); err != nil {
			t.Fatalf("DeleteEpisodeFile(efLead): %v", err)
		}
		if _, err := os.Lstat(epLeadingSpace); !os.IsNotExist(err) {
			t.Fatalf("expected leading-space file deleted, err=%v", err)
		}
		if got, err := os.ReadFile(epTrimmedLeading); err != nil || string(got) != "trimmed-keep-leading" {
			t.Fatalf("trimmed sibling (leading) altered or deleted: got=%q err=%v", string(got), err)
		}
	})

	// Case 2: Stored absolute Path with trailing space must delete the exact whitespace-named file
	// and leave the trimmed sibling untouched.
	t.Run("trailing space absolute path", func(t *testing.T) {
		epTrailingSpace := filepath.Join(seasonDir, "Space.Show.S01E01.mkv ")
		epTrimmed1 := filepath.Join(seasonDir, "Space.Show.S01E01.mkv")
		if err := os.WriteFile(epTrailingSpace, []byte("trailing-space"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(epTrimmed1, []byte("trimmed-keep-1"), 0o644); err != nil {
			t.Fatal(err)
		}
		ef1, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
			SeriesID:      series.ID,
			SeasonNumber:  1,
			RelativePath:  filepath.Join("Season 01", "Space.Show.S01E01.mkv "),
			Path:          epTrailingSpace,
			Size:          14,
			DateAdded:     nowStr,
			QualityJson:   "{}",
			LanguagesJson: "[]",
		})
		if err != nil {
			t.Fatalf("CreateEpisodeFile ef1: %v", err)
		}
		if err := svc.DeleteEpisodeFile(ctx, ef1.ID, true); err != nil {
			t.Fatalf("DeleteEpisodeFile(ef1): %v", err)
		}
		if _, err := os.Lstat(epTrailingSpace); !os.IsNotExist(err) {
			t.Fatalf("expected trailing-space file deleted, err=%v", err)
		}
		if got, err := os.ReadFile(epTrimmed1); err != nil || string(got) != "trimmed-keep-1" {
			t.Fatalf("trimmed sibling 1 altered or deleted: got=%q err=%v", string(got), err)
		}
	})

	// Case 3: Relative-only row with leading/trailing spaces must delete the exact file
	// and leave the trimmed sibling untouched.
	t.Run("leading and trailing space relative path", func(t *testing.T) {
		epRelSpace := filepath.Join(seasonDir, " Space.Show.S01E02.mkv ")
		epTrimmed2 := filepath.Join(seasonDir, "Space.Show.S01E02.mkv")
		if err := os.WriteFile(epRelSpace, []byte("rel-space"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(epTrimmed2, []byte("trimmed-keep-2"), 0o644); err != nil {
			t.Fatal(err)
		}
		ef2, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
			SeriesID:      series.ID,
			SeasonNumber:  1,
			RelativePath:  filepath.Join("Season 01", " Space.Show.S01E02.mkv "),
			Path:          "",
			Size:          9,
			DateAdded:     nowStr,
			QualityJson:   "{}",
			LanguagesJson: "[]",
		})
		if err != nil {
			t.Fatalf("CreateEpisodeFile ef2: %v", err)
		}
		if err := svc.DeleteEpisodeFile(ctx, ef2.ID, true); err != nil {
			t.Fatalf("DeleteEpisodeFile(ef2): %v", err)
		}
		if _, err := os.Lstat(epRelSpace); !os.IsNotExist(err) {
			t.Fatalf("expected whitespace relative-path file deleted, err=%v", err)
		}
		if got, err := os.ReadFile(epTrimmed2); err != nil || string(got) != "trimmed-keep-2" {
			t.Fatalf("trimmed sibling 2 altered or deleted: got=%q err=%v", string(got), err)
		}
	})
}

func TestDeleteEpisodeFileRefusesSymlinkedAndOutsideRootSeriesPath(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "tv")
	outsideDir := filepath.Join(tmp, "outside")
	outsideSeason := filepath.Join(outsideDir, "Season 01")
	inRootRealShow := filepath.Join(rootDir, "Real Show")
	inRootRealSeason := filepath.Join(inRootRealShow, "Season 01")
	if err := os.MkdirAll(outsideSeason, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(inRootRealSeason, 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	svc := library.NewSeriesService(st, nil)

	// Subcase 1: Series.Path lies outside configured root folder.
	outsideFile := filepath.Join(outsideSeason, "Outside.S01E01.mkv")
	if err := os.WriteFile(outsideFile, []byte("precious-outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideSeries, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:           91060,
		Title:            "Outside Show",
		CleanTitle:       "outside show",
		SortTitle:        "outside show",
		TitleSlug:        "outside-show",
		Status:           "continuing",
		SeriesType:       "standard",
		Path:             outsideDir,
		RootFolderPath:   rootDir,
		QualityProfileID: qp.ID,
		Monitored:        1,
		GenresJson:       "[]",
		ImagesJson:       "[]",
		RatingsJson:      "{}",
		AddedAt:          nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries outside: %v", err)
	}
	efOutside, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      outsideSeries.ID,
		SeasonNumber:  1,
		RelativePath:  filepath.Join("Season 01", "Outside.S01E01.mkv"),
		Path:          outsideFile,
		Size:          16,
		DateAdded:     nowStr,
		QualityJson:   "{}",
		LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile outside: %v", err)
	}
	if err := svc.DeleteEpisodeFile(ctx, efOutside.ID, true); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("DeleteEpisodeFile with outside-root series.Path error = %v, want ErrPathOutsideAllowedRoot", err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside-root file was deleted: %v", err)
	}

	// Subcase 2: Series.Path is a symlink inside root pointing to another directory inside root.
	inRootRealFile := filepath.Join(inRootRealSeason, "Real.Show.S01E01.mkv")
	if err := os.WriteFile(inRootRealFile, []byte("precious-in-root"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkSeriesDir := filepath.Join(rootDir, "Symlink Show")
	if err := os.Symlink(inRootRealShow, symlinkSeriesDir); err != nil {
		t.Fatalf("symlink series dir: %v", err)
	}
	symlinkSeries, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:           91061,
		Title:            "Symlink Show",
		CleanTitle:       "symlink show",
		SortTitle:        "symlink show",
		TitleSlug:        "symlink-show",
		Status:           "continuing",
		SeriesType:       "standard",
		Path:             symlinkSeriesDir,
		RootFolderPath:   rootDir,
		QualityProfileID: qp.ID,
		Monitored:        1,
		GenresJson:       "[]",
		ImagesJson:       "[]",
		RatingsJson:      "{}",
		AddedAt:          nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries symlink: %v", err)
	}
	efSymlink, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      symlinkSeries.ID,
		SeasonNumber:  1,
		RelativePath:  filepath.Join("Season 01", "Real.Show.S01E01.mkv"),
		Path:          filepath.Join(symlinkSeriesDir, "Season 01", "Real.Show.S01E01.mkv"),
		Size:          16,
		DateAdded:     nowStr,
		QualityJson:   "{}",
		LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile symlink: %v", err)
	}
	if err := svc.DeleteEpisodeFile(ctx, efSymlink.ID, true); !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("DeleteEpisodeFile with symlinked series.Path error = %v, want ErrPathTraversal", err)
	}
	if _, err := os.Stat(inRootRealFile); err != nil {
		t.Fatalf("target episode file deleted through symlinked series.Path: %v", err)
	}

	// Subcase 3: Series.Path is a symlink pointing outside the configured root folder.
	escapeLinkSeriesDir := filepath.Join(rootDir, "Escape Show")
	if err := os.Symlink(outsideDir, escapeLinkSeriesDir); err != nil {
		t.Fatalf("symlink escape series dir: %v", err)
	}
	escapeSeries, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:           91062,
		Title:            "Escape Show",
		CleanTitle:       "escape show",
		SortTitle:        "escape show",
		TitleSlug:        "escape-show",
		Status:           "continuing",
		SeriesType:       "standard",
		Path:             escapeLinkSeriesDir,
		RootFolderPath:   rootDir,
		QualityProfileID: qp.ID,
		Monitored:        1,
		GenresJson:       "[]",
		ImagesJson:       "[]",
		RatingsJson:      "{}",
		AddedAt:          nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries escape: %v", err)
	}
	efEscape, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      escapeSeries.ID,
		SeasonNumber:  1,
		RelativePath:  filepath.Join("Season 01", "Outside.S01E01.mkv"),
		Path:          filepath.Join(escapeLinkSeriesDir, "Season 01", "Outside.S01E01.mkv"),
		Size:          16,
		DateAdded:     nowStr,
		QualityJson:   "{}",
		LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile escape: %v", err)
	}
	if err := svc.DeleteEpisodeFile(ctx, efEscape.ID, true); !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("DeleteEpisodeFile with escaping symlinked series.Path error = %v, want ErrPathTraversal", err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside file deleted through escaping symlinked series.Path: %v", err)
	}
}

func TestSeriesServiceUpdateEnforcesConfiguredRootContainment(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "tv")
	outsideDir := filepath.Join(tmp, "outside")
	seriesDir := filepath.Join(rootDir, "Valid Show")
	escapeLink := filepath.Join(rootDir, "Escape Show")
	if err := os.MkdirAll(seriesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink escape dir: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	seriesParams := sqlc.CreateSeriesParams{
		TvdbID:           91070,
		Title:            "Valid Show",
		CleanTitle:       "valid show",
		SortTitle:        "valid show",
		TitleSlug:        "valid-show",
		Status:           "continuing",
		SeriesType:       "standard",
		Path:             seriesDir,
		RootFolderPath:   rootDir,
		QualityProfileID: qp.ID,
		Monitored:        1,
		GenresJson:       "[]",
		ImagesJson:       "[]",
		RatingsJson:      "{}",
		AddedAt:          nowStr,
	}
	created, err := st.WriteQueries().CreateSeries(ctx, seriesParams)
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}

	svc := library.NewSeriesService(st, nil)
	t.Run("preserves an unmatched location for monitoring-only updates", func(t *testing.T) {
		legacy := seriesParams
		legacy.TvdbID++
		legacy.Title = "Legacy Show"
		legacy.CleanTitle = "legacy show"
		legacy.SortTitle = "legacy show"
		legacy.TitleSlug = "legacy-show"
		legacy.Path = filepath.Join(outsideDir, "Legacy Show")
		legacy.RootFolderPath = outsideDir
		row, err := st.WriteQueries().CreateSeries(ctx, legacy)
		if err != nil {
			t.Fatalf("CreateSeries: %v", err)
		}
		existing, err := svc.Get(ctx, row.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		existing.Monitored = false
		updated, err := svc.Update(ctx, *existing)
		if err != nil {
			t.Fatalf("Update monitoring: %v", err)
		}
		if updated.Monitored || updated.Path != legacy.Path || updated.RootFolderPath != legacy.RootFolderPath {
			t.Fatalf("Update monitoring = (%v, %q, %q), want (false, %q, %q)",
				updated.Monitored, updated.Path, updated.RootFolderPath, legacy.Path, legacy.RootFolderPath)
		}
	})

	base, err := svc.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	// Updating Path outside configured root folder (even with matching non-configured RootFolderPath) must fail.
	outsideUpdate := *base
	outsideUpdate.RootFolderPath = outsideDir
	outsideUpdate.Path = filepath.Join(outsideDir, "Evil Show")
	if _, err := svc.Update(ctx, outsideUpdate); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("Update outside configured root error = %v, want ErrPathOutsideAllowedRoot", err)
	}

	// Updating Path to a symlink inside root that resolves outside configured root must fail.
	symlinkUpdate := *base
	symlinkUpdate.RootFolderPath = rootDir
	symlinkUpdate.Path = filepath.Join(escapeLink, "Nested Show")
	if _, err := svc.Update(ctx, symlinkUpdate); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("Update symlink escaping configured root error = %v, want ErrPathOutsideAllowedRoot", err)
	}

	// Updating Path to a valid subdirectory inside configured root must succeed.
	validUpdate := *base
	validUpdate.Path = filepath.Join(rootDir, "Valid Show (2024)")
	updated, err := svc.Update(ctx, validUpdate)
	if err != nil {
		t.Fatalf("Update within configured root failed: %v", err)
	}
	if updated.Path != filepath.Clean(validUpdate.Path) {
		t.Fatalf("updated path = %q, want %q", updated.Path, filepath.Clean(validUpdate.Path))
	}
}

func TestDeleteSeriesWithoutAnIDReportsNotFound(t *testing.T) {
	_, svc, _, _, _, _, _, _ := setupSeriesFixture(t)
	for _, id := range []int64{0, -1} {
		if err := svc.Delete(context.Background(), id, true); !errors.Is(err, library.ErrSeriesNotFound) {
			t.Fatalf("Delete(%d) = %v, want ErrSeriesNotFound", id, err)
		}
	}
}

func TestSeriesDeleteWaitsForAJournalGroupOfTheSameSeries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, svc, _, rootDir, profileID, _, _, _ := setupSeriesFixture(t)
	added, err := svc.Add(ctx, library.AddSeriesRequest{
		TVDBID: 371980, QualityProfileID: profileID, RootFolderPath: rootDir,
		Monitored: true, SeasonFolder: true, MonitorOption: "all",
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Series(added.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	g, err := fsjournal.New(st, fsjournal.OS{}).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = g.Close(context.Background()) }()

	done := make(chan error, 1)
	go func() { done <- svc.Delete(ctx, added.ID, false) }()
	if err := fsjournal.WaitForContention(ctx, st, fsjournal.Series(added.ID)); err != nil {
		t.Fatalf("Delete did not wait on the journal's lock: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("Delete ran while a journal group held the series: %v", err)
	default:
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("Delete after release: %v", err)
	}
	if _, err := st.ReadQueries().GetSeries(ctx, added.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("series still there after Delete: %v", err)
	}
}

// An episode file a kept legacy subtitle replacement was recorded for stays
// in the library: startup proves that replacement against it.
func TestDeleteEpisodeFileRefusesAVideoAKeptSubtitleReplacementIsBoundTo(t *testing.T) {
	ctx := context.Background()
	st, svc, _, root, profile, _, _, now := setupSeriesFixture(t)
	series, err := svc.Add(ctx, library.AddSeriesRequest{TVDBID: 371980, QualityProfileID: profile, RootFolderPath: root})
	if err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(series.Path, "Season 1", "Severance - S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(video), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(video, []byte("episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	ef, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: series.ID, SeasonNumber: 1, RelativePath: "Season 1/Severance - S01E01.mkv", Path: video,
		Size: 7, DateAdded: now.Format(time.RFC3339), QualityJson: `{}`, LanguagesJson: `[]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       fmt.Sprintf("importer:pending_cleanup:series:%d", series.ID),
		ValueJson: fmt.Sprintf(`[{"id":"promotion","kind":"replaced","isSidecar":true,"sidecarStagePath":"staged.srt","boundVideo":{"seriesId":%d,"fileId":%d}}]`, series.ID, ef.ID),
		UpdatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	for _, fromDisk := range []bool{false, true} {
		if err := svc.DeleteEpisodeFile(ctx, ef.ID, fromDisk); !errors.Is(err, library.ErrEpisodeFileBusy) {
			t.Fatalf("delete (from disk %v) = %v, want the file kept for its subtitle replacement", fromDisk, err)
		}
	}
	if _, err := os.Stat(video); err != nil {
		t.Fatalf("video: %v", err)
	}
	if _, err := st.ReadQueries().GetEpisodeFile(ctx, ef.ID); err != nil {
		t.Fatalf("episode file row: %v", err)
	}
}

// A delete under the new series' folder that commits before the series is
// inserted refuses the add, which the insert's transaction checks again.
func TestSeriesAddRefusesADeleteOfItsFolderThatCommitsBeforeTheInsert(t *testing.T) {
	ctx := context.Background()
	st, svc, _, root, profile, _, _, _ := setupSeriesFixture(t)
	video := filepath.Join(root, "Severance", "Season 1", "Severance.S01E01.mkv")
	if _, err := st.WriterDB().ExecContext(ctx, `CREATE TRIGGER late_delete AFTER INSERT ON series BEGIN
		INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, status, created_at)
		VALUES ('late', 1, 'series', 999, 'remove', '`+video+`', 'applied', '2026-01-01T00:00:00Z'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Add(ctx, library.AddSeriesRequest{TVDBID: 371980, QualityProfileID: profile, RootFolderPath: root}); err == nil || !strings.Contains(err.Error(), "unfinished file operations") {
		t.Fatalf("Add = %v, want it refused for the open delete", err)
	}
	var n int
	if err := st.WriterDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM series`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("series = %d, %v; want the add rolled back", n, err)
	}
}
