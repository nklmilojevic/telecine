package bazarrimport

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
	_ "modernc.org/sqlite"
)

func buildTestBazarrBackupZip(t *testing.T, dir string) string {
	t.Helper()
	bazarrDBPath := filepath.Join(dir, "source-bazarr.db")
	db, err := sql.Open("sqlite", bazarrDBPath)
	if err != nil {
		t.Fatalf("open source bazarr sqlite: %v", err)
	}
	schema := `
CREATE TABLE table_languages_profiles (
	profileId INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	cutoff INTEGER,
	items TEXT NOT NULL,
	mustContain TEXT,
	mustNotContain TEXT
);
CREATE TABLE table_movies (
	radarrId INTEGER PRIMARY KEY,
	tmdbId TEXT NOT NULL,
	imdbId TEXT,
	title TEXT NOT NULL,
	path TEXT NOT NULL,
	profileId INTEGER
);
CREATE TABLE table_shows (
	sonarrSeriesId INTEGER PRIMARY KEY,
	tvdbId INTEGER,
	imdbId TEXT,
	title TEXT NOT NULL,
	path TEXT NOT NULL,
	profileId INTEGER
);
CREATE TABLE table_episodes (
	sonarrEpisodeId INTEGER PRIMARY KEY,
	sonarrSeriesId INTEGER,
	season INTEGER NOT NULL,
	episode INTEGER NOT NULL,
	title TEXT NOT NULL,
	path TEXT NOT NULL
);
CREATE TABLE table_blacklist_movie (
	id INTEGER PRIMARY KEY,
	radarr_id INTEGER,
	provider TEXT,
	subs_id TEXT,
	language TEXT,
	timestamp TEXT
);
CREATE TABLE table_blacklist (
	id INTEGER PRIMARY KEY,
	sonarr_series_id INTEGER,
	sonarr_episode_id INTEGER,
	provider TEXT,
	subs_id TEXT,
	language TEXT,
	timestamp TEXT
);
CREATE TABLE table_history_movie (
	id INTEGER PRIMARY KEY,
	radarrId INTEGER,
	action INTEGER NOT NULL,
	provider TEXT,
	language TEXT,
	score INTEGER,
	subtitles_path TEXT,
	description TEXT NOT NULL,
	timestamp TEXT NOT NULL
);
CREATE TABLE table_history (
	id INTEGER PRIMARY KEY,
	sonarrSeriesId INTEGER,
	sonarrEpisodeId INTEGER,
	action INTEGER NOT NULL,
	provider TEXT,
	language TEXT,
	score INTEGER,
	subtitles_path TEXT,
	description TEXT NOT NULL,
	timestamp TEXT NOT NULL
);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("create bazarr schema: %v", err)
	}

	// Insert profile with Bazarr's Python single-quoted list literals and string booleans!
	_, err = db.Exec(`INSERT INTO table_languages_profiles (profileId, name, cutoff, items, mustContain, mustNotContain) VALUES
		(2, 'English + Serbian', 1, '[{"id":1,"language":"en","hi":"False","forced":"False"},{"id":2,"language":"sr","hi":"True","forced":"False"}]', '[''WEB-DL'', ''FLUX'']', '[''CAM'']')`)
	if err != nil {
		t.Fatalf("insert profile: %v", err)
	}
	_, err = db.Exec(`INSERT INTO table_movies (radarrId, tmdbId, imdbId, title, path, profileId) VALUES
		(10, '329865', 'tt2543164', 'Arrival', '/media/Movies/Arrival (2016)/Arrival.mkv', 2)`)
	if err != nil {
		t.Fatalf("insert movie: %v", err)
	}
	_, err = db.Exec(`INSERT INTO table_shows (sonarrSeriesId, tvdbId, imdbId, title, path, profileId) VALUES
		(20, 371980, 'tt11280740', 'Severance', '/media/TV/Severance', 2)`)
	if err != nil {
		t.Fatalf("insert show: %v", err)
	}
	_, err = db.Exec(`INSERT INTO table_episodes (sonarrEpisodeId, sonarrSeriesId, season, episode, title, path) VALUES
		(201, 20, 1, 1, 'Good News About Hell', '/media/TV/Severance/S01E01.mkv')`)
	if err != nil {
		t.Fatalf("insert episode: %v", err)
	}
	_, err = db.Exec(`INSERT INTO table_blacklist_movie (id, radarr_id, provider, subs_id, language, timestamp) VALUES
		(1, 10, 'opensubtitlescom', 'sub-999', 'en', '2026-01-15 10:00:00')`)
	if err != nil {
		t.Fatalf("insert movie blacklist: %v", err)
	}
	_, err = db.Exec(`INSERT INTO table_blacklist (id, sonarr_series_id, sonarr_episode_id, provider, subs_id, language, timestamp) VALUES
		(1, 20, 201, 'gestdown', 'gd-555', 'sr:hi', '2026-01-16 12:00:00')`)
	if err != nil {
		t.Fatalf("insert episode blacklist: %v", err)
	}
	_, err = db.Exec(`INSERT INTO table_history_movie (id, radarrId, action, provider, language, score, subtitles_path, description, timestamp) VALUES
		(1, 10, 1, 'opensubtitlescom', 'en', 92, '/media/Movies/Arrival (2016)/Arrival.en.srt', 'Downloaded English subtitles', '2026-01-17 08:30:00')`)
	if err != nil {
		t.Fatalf("insert movie history: %v", err)
	}
	_, err = db.Exec(`INSERT INTO table_history (id, sonarrSeriesId, sonarrEpisodeId, action, provider, language, score, subtitles_path, description, timestamp) VALUES
		(1, 20, 201, 3, 'gestdown', 'sr:hi', 88, '/media/TV/Severance/S01E01.sr.hi.srt', 'Upgraded Serbian HI subtitles', '2026-01-18 09:45:00')`)
	if err != nil {
		t.Fatalf("insert episode history: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close bazarr db: %v", err)
	}

	dbBytes, err := os.ReadFile(bazarrDBPath)
	if err != nil {
		t.Fatal(err)
	}

	yamlCfg := `
general:
  enabled_providers:
    - gestdown
    - tvsubtitles
    - opensubtitlescom
    - podnapisi
  minimum_score: 82
  minimum_score_movie: 74
  utf8_encode: true
  use_embedded_subs: true
  single_language: false
  subzero_mods: "remove_HI,color(name=white)"
  movie_default_enabled: true
  movie_default_profile: 2
  serie_default_enabled: true
  serie_default_profile: 2
opensubtitlescom:
  username: alice
  password: secret-password
  use_hash: true
  include_ai_translated: false
  include_machine_translated: true
`

	zipPath := filepath.Join(dir, "bazarr_backup_v1.6.2.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w1, _ := zw.Create("bazarr.db")
	_, _ = w1.Write(dbBytes)
	w2, _ := zw.Create("config.yaml")
	_, _ = w2.Write([]byte(yamlCfg))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return zipPath
}

func TestImportFromBackupZipAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	zipPath := buildTestBazarrBackupZip(t, dir)

	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatalf("open telecine store: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed existing movie + series + episode in Telecine to test profile assignments, blocklist, history!
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:            "HD-1080p",
		UpgradeAllowed:  1,
		Cutoff:          4,
		ItemsJson:       `[]`,
		FormatItemsJson: `[]`,
		LanguageID:      1,
	})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              329865,
		ImdbID:              "tt2543164",
		Title:               "Arrival",
		OriginalTitle:       "Arrival",
		SortTitle:           "arrival",
		CleanTitle:          "arrival",
		Year:                2016,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		Path:                "/media/Movies/Arrival (2016)",
		RootFolderPath:      "/media/Movies",
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          `[]`,
		RatingsJson:         `{}`,
		ImagesJson:          `[]`,
		AddedAt:             time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	series, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             371980,
		TmdbID:             95396,
		ImdbID:             "tt11280740",
		Title:              "Severance",
		OriginalTitle:      "Severance",
		SortTitle:          "severance",
		CleanTitle:         "severance",
		TitleSlug:          "severance",
		Year:               2022,
		Status:             "continuing",
		SeriesType:         "standard",
		Monitored:          1,
		SeasonFolder:       1,
		Path:               "/media/TV/Severance",
		RootFolderPath:     "/media/TV",
		QualityProfileID:   qp.ID,
		OriginalLanguageID: 1,
		GenresJson:         `[]`,
		RatingsJson:        `{}`,
		ImagesJson:         `[]`,
		AddedAt:            time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      series.ID,
		TvdbID:        800001,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "Good News About Hell",
		Monitored:     1,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run must NOT mutate the database.
	dryReport, err := Import(ctx, Options{
		BackupZip:      zipPath,
		IncludeHistory: true,
		DryRun:         true,
		TargetStore:    st,
	})
	if err != nil {
		t.Fatalf("dry-run import: %v", err)
	}
	if dryReport.Counts.LanguageProfiles.Created != 1 || dryReport.Counts.Providers.Created != 3 {
		t.Fatalf("unexpected dry-run counts: %+v", dryReport.Counts)
	}
	if len(dryReport.SkippedProviders) != 1 || dryReport.SkippedProviders[0].Name != "podnapisi" {
		t.Fatalf("expected podnapisi skipped, got %+v", dryReport.SkippedProviders)
	}
	subSvc := subtitle.NewService(st, nil, nil, nil)
	if profs, _ := subSvc.ListProfiles(ctx); len(profs) != 0 {
		t.Fatalf("dry-run should not write profiles, found %d", len(profs))
	}

	// 2. Live import writes everything accurately.
	liveReport, err := Import(ctx, Options{
		BackupZip:      zipPath,
		IncludeHistory: true,
		DryRun:         false,
		TargetStore:    st,
	})
	if err != nil {
		t.Fatalf("live import: %v", err)
	}
	if liveReport.Counts.LanguageProfiles.Created != 1 ||
		liveReport.Counts.MovieAssignments.Updated != 1 ||
		liveReport.Counts.SeriesAssignments.Updated != 1 ||
		liveReport.Counts.Blocklist.Created != 2 ||
		liveReport.Counts.History.Created != 2 {
		t.Fatalf("unexpected live report counts: %+v", liveReport.Counts)
	}

	// Verify imported profile details.
	profs, err := subSvc.ListProfiles(ctx)
	if err != nil || len(profs) != 1 {
		t.Fatalf("expected 1 profile, got %+v err=%v", profs, err)
	}
	if profs[0].CutoffCode2 != "en" || len(profs[0].Items) != 2 || !profs[0].Items[1].HI {
		t.Fatalf("unexpected imported profile: %+v", profs[0])
	}
	if len(profs[0].MustContain) != 2 || profs[0].MustContain[0] != "WEB-DL" {
		t.Fatalf("expected Python list parsed into MustContain, got %+v", profs[0].MustContain)
	}

	// Verify imported settings.
	cfg, err := subSvc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinScoreMovie != 74 || cfg.MinScoreEpisode != 82 || !cfg.StripHearingImpaired ||
		cfg.DefaultMovieProfileID != profs[0].ID || cfg.DefaultSeriesProfileID != profs[0].ID {
		t.Fatalf("unexpected imported subtitle settings: %+v", cfg)
	}

	// Verify movie & series subtitle_profile_id updated.
	gotMovie, _ := st.ReadQueries().GetMovie(ctx, movie.ID)
	if !gotMovie.SubtitleProfileID.Valid || gotMovie.SubtitleProfileID.Int64 != profs[0].ID {
		t.Fatalf("movie subtitle_profile_id not assigned: %+v", gotMovie.SubtitleProfileID)
	}
	gotSeries, _ := st.ReadQueries().GetSeries(ctx, series.ID)
	if !gotSeries.SubtitleProfileID.Valid || gotSeries.SubtitleProfileID.Int64 != profs[0].ID {
		t.Fatalf("series subtitle_profile_id not assigned: %+v", gotSeries.SubtitleProfileID)
	}

	// 3. Re-running import must be 100% idempotent (0 created, 0 updated).
	rerunReport, err := Import(ctx, Options{
		BackupZip:      zipPath,
		IncludeHistory: true,
		DryRun:         false,
		TargetStore:    st,
	})
	if err != nil {
		t.Fatalf("rerun import: %v", err)
	}
	if rerunReport.Counts.LanguageProfiles.Unchanged != 1 ||
		rerunReport.Counts.Providers.Unchanged != 3 ||
		rerunReport.Counts.Settings.Unchanged != 1 ||
		rerunReport.Counts.MovieAssignments.Unchanged != 1 ||
		rerunReport.Counts.SeriesAssignments.Unchanged != 1 ||
		rerunReport.Counts.Blocklist.Unchanged != 2 ||
		rerunReport.Counts.History.Unchanged != 2 {
		t.Fatalf("expected idempotent rerun, got %+v", rerunReport.Counts)
	}

	if !strings.Contains(FormatReportText(liveReport), "Bazarr import complete") {
		t.Fatalf("unexpected report text")
	}
}

func TestZipSlipRejected(t *testing.T) {
	dir := t.TempDir()
	badZip := filepath.Join(dir, "evil.zip")
	f, err := os.Create(badZip)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("../../etc/passwd")
	_, _ = w.Write([]byte("nope"))
	_ = zw.Close()
	_ = f.Close()

	_, err = extractFromBackupZip(context.Background(), badZip, false)
	if err == nil || !strings.Contains(err.Error(), "unsafe path") {
		t.Fatalf("expected unsafe path error, got %v", err)
	}
}

func TestImportFromLiveAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-KEY") != "bazarr-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/system/settings":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"general": map[string]any{
					"enabled_providers":   []string{"gestdown", "tvsubtitles"},
					"minimum_score":       75,
					"minimum_score_movie": 65,
					"utf8_encode":         true,
					"use_embedded_subs":   true,
				},
			})
		case "/api/system/languages/profiles":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"profileId":      1,
					"name":           "English Only",
					"items":          []map[string]any{{"id": 1, "language": "en", "hi": "False", "forced": "False"}},
					"mustContain":    []string{},
					"mustNotContain": []string{},
				},
			})
		case "/api/movies":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		case "/api/series":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rep, err := Import(ctx, Options{
		FromURL:     srv.URL,
		FromAPIKey:  "bazarr-secret",
		HTTPClient:  srv.Client(),
		TargetStore: st,
	})
	if err != nil {
		t.Fatalf("live API import: %v", err)
	}
	if rep.Counts.LanguageProfiles.Created != 1 || rep.Counts.Providers.Created != 3 {
		t.Fatalf("unexpected live API report: %+v", rep.Counts)
	}
}
