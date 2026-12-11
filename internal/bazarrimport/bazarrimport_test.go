package bazarrimport

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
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
	score_out_of INTEGER,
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
	score_out_of INTEGER,
	subtitles_path TEXT,
	description TEXT NOT NULL,
	timestamp TEXT NOT NULL
);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("create bazarr schema: %v", err)
	}

	// Profile with Bazarr's Python single-quoted list literals (including embedded comma + escaped quote) and string booleans!
	_, err = db.Exec(`INSERT INTO table_languages_profiles (profileId, name, cutoff, items, mustContain, mustNotContain) VALUES
		(2, 'English + Serbian', 1, '[{"id":1,"language":"en","hi":"False","forced":"False"},{"id":2,"language":"sr","hi":"True","forced":"False"}]', '[''Group, Inc.'', ''O\''Brien'']', '[''CAM'']')`)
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
	// Realistic Bazarr v1.6.2 scores (108/120 = 90%, 325/360 = 90.28% fractional!)
	_, err = db.Exec(`INSERT INTO table_history_movie (id, radarrId, action, provider, language, score, score_out_of, subtitles_path, description, timestamp) VALUES
		(1, 10, 1, 'opensubtitlescom', 'en', 108, 120, '/media/Movies/Arrival (2016)/Arrival.en.srt', 'Downloaded English subtitles', '2026-01-17 08:30:00.123456')`)
	if err != nil {
		t.Fatalf("insert movie history: %v", err)
	}
	_, err = db.Exec(`INSERT INTO table_history (id, sonarrSeriesId, sonarrEpisodeId, action, provider, language, score, score_out_of, subtitles_path, description, timestamp) VALUES
		(1, 20, 201, 5, 'gestdown', 'sr:hi', 325, 360, '/media/TV/Severance/S01E01.sr.hi.srt', 'Synced Serbian HI subtitles', '2026-01-18 09:45:00')`)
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

	// Preserve endpoint overrides, but import fresh OpenSubtitles credentials only at the standard endpoint.
	subSvc := subtitle.NewService(st, nil, nil, nil)
	osInit, _ := json.Marshal(subtitle.OpenSubtitlesSettings{
		BaseURL:  "https://API.OPENSUBTITLES.COM:443/api/v1/",
		APIKey:   "existing-os-key",
		Username: "alice",
		UseHash:  true,
	})
	gdInit, _ := json.Marshal(subtitle.GestdownSettings{BaseURL: "https://custom-gd.example"})
	tvInit, _ := json.Marshal(subtitle.TVSubtitlesSettings{BaseURL: "https://custom-tv.example"})
	_, _ = subSvc.UpdateProvider(ctx, subtitle.ProviderKindOpenSubtitles, true, 1, osInit)
	_, _ = subSvc.UpdateProvider(ctx, subtitle.ProviderKindGestdown, true, 2, gdInit)
	_, _ = subSvc.UpdateProvider(ctx, subtitle.ProviderKindTVSubtitles, true, 3, tvInit)

	// Seed existing movie + series + episode in Telecine.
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

	// 1. Live import writes everything accurately without false API key warning and preserving baseUrls!
	liveReport, err := Import(ctx, Options{
		BackupZip:      zipPath,
		IncludeHistory: true,
		DryRun:         false,
		TargetStore:    st,
	})
	if err != nil {
		t.Fatalf("live import: %v", err)
	}
	if len(liveReport.MaskedSecretFields) != 0 {
		t.Fatalf("expected NO missing apiKey warning when Telecine already had one, got %+v", liveReport.MaskedSecretFields)
	}
	if liveReport.Counts.LanguageProfiles.Created != 1 ||
		liveReport.Counts.MovieAssignments.Updated != 1 ||
		liveReport.Counts.SeriesAssignments.Updated != 1 ||
		liveReport.Counts.Blocklist.Created != 2 ||
		liveReport.Counts.History.Created != 2 {
		t.Fatalf("unexpected live report counts: %+v", liveReport.Counts)
	}

	// Verify baseUrl preserved for all 3 providers!
	provs, _ := st.ReadQueries().ListSubtitleProviders(ctx)
	for _, p := range provs {
		switch p.Kind {
		case string(subtitle.ProviderKindOpenSubtitles):
			var settings subtitle.OpenSubtitlesSettings
			if err := json.Unmarshal([]byte(p.SettingsJson), &settings); err != nil || settings.BaseURL != "https://API.OPENSUBTITLES.COM:443/api/v1/" ||
				settings.APIKey != "existing-os-key" || settings.Password != "secret-password" {
				t.Fatalf("OpenSubtitles settings were not reconciled at the standard endpoint, err=%v", err)
			}
		case string(subtitle.ProviderKindGestdown):
			if !strings.Contains(p.SettingsJson, "https://custom-gd.example") {
				t.Fatalf("gestdown baseUrl not preserved: %s", p.SettingsJson)
			}
		case string(subtitle.ProviderKindTVSubtitles):
			if !strings.Contains(p.SettingsJson, "https://custom-tv.example") {
				t.Fatalf("tvsubtitles baseUrl not preserved: %s", p.SettingsJson)
			}
		}
	}

	// Verify quote-aware Python list parsing preserved comma and escaped apostrophe!
	profs, err := subSvc.ListProfiles(ctx)
	if err != nil || len(profs) != 1 {
		t.Fatalf("expected 1 profile, got %+v err=%v", profs, err)
	}
	if len(profs[0].MustContain) != 2 || profs[0].MustContain[0] != "Group, Inc." || profs[0].MustContain[1] != "O'Brien" {
		t.Fatalf("expected quote-aware MustContain, got %+v", profs[0].MustContain)
	}

	// Verify history score preserves fractional percentages (90% movie, 90.28% series) and action 5 -> "synced"!
	histRows, totalHist, err := subSvc.ListHistory(ctx, 1, 10)
	if err != nil || totalHist != 2 {
		t.Fatalf("expected 2 history rows, got total=%d err=%v", totalHist, err)
	}
	for _, h := range histRows {
		if h.MediaType == "movie" && h.Score != 90 {
			t.Fatalf("expected movie score 90, got %v for %+v", h.Score, h)
		}
		if h.MediaType == "series" {
			if h.Score != 90.28 {
				t.Fatalf("expected fractional series score 90.28, got %v", h.Score)
			}
			if h.Action != "synced" {
				t.Fatalf("expected action 5 -> synced, got %q", h.Action)
			}
		}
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

	// 2. Re-running import must be 100% idempotent.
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
}

func TestSettingsOnlyConfigDoesNotDisableProvidersAndClearsExplicitFalse(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	subSvc := subtitle.NewService(st, nil, nil, nil)
	if err := subSvc.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	osCfg, _ := json.Marshal(subtitle.OpenSubtitlesSettings{APIKey: "k", Username: "u", Password: "p", UseHash: true})
	_, _ = subSvc.UpdateProvider(ctx, subtitle.ProviderKindOpenSubtitles, true, 1, osCfg)
	initSettings := subtitle.DefaultSettings()
	initSettings.StripHearingImpaired = true
	initSettings.DefaultMovieProfileID = 1
	initSettings.DefaultSeriesProfileID = 1
	_, _ = subSvc.SaveSettings(ctx, initSettings)

	// Upload a config.yaml with NO enabled_providers, explicit empty subzero_mods, and explicit disabled defaults!
	yamlPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(yamlPath, []byte(`
general:
  minimum_score_movie: 66
  subzero_mods: ""
  movie_default_enabled: false
  serie_default_enabled: false
`), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := Import(ctx, Options{
		ConfigYAML:  yamlPath,
		TargetStore: st,
	})
	if err != nil {
		t.Fatalf("settings-only import failed: %v", err)
	}
	if rep.Counts.Providers.Total != 0 {
		t.Fatalf("expected 0 provider changes when enabled_providers absent, got %+v", rep.Counts.Providers)
	}

	// OpenSubtitles must still be enabled with its credentials intact!
	row, err := st.ReadQueries().GetSubtitleProviderByKind(ctx, string(subtitle.ProviderKindOpenSubtitles))
	if err != nil || row.Enabled == 0 || !strings.Contains(row.SettingsJson, `"username":"u"`) {
		t.Fatalf("provider should remain untouched, got enabled=%d settings=%s err=%v", row.Enabled, row.SettingsJson, err)
	}

	// Explicit false defaults and empty subzero_mods MUST clear Telecine settings!
	gotCfg, err := subSvc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gotCfg.MinScoreMovie != 66 || gotCfg.StripHearingImpaired || gotCfg.DefaultMovieProfileID != 0 || gotCfg.DefaultSeriesProfileID != 0 {
		t.Fatalf("expected cleared HI & defaults, got %+v", gotCfg)
	}

	// Unrecognized YAML must be rejected!
	bogusPath := filepath.Join(dir, "unrelated.yaml")
	_ = os.WriteFile(bogusPath, []byte("foo: bar\n"), 0o600)
	if _, err := Import(ctx, Options{ConfigYAML: bogusPath, TargetStore: st}); err == nil {
		t.Fatal("expected error for unrecognized config.yaml")
	}
}

func TestDryRunDoesNotCreateTargetDir(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	zipPath := buildTestBazarrBackupZip(t, dir)
	absentDir := filepath.Join(dir, "does-not-exist-yet")
	targetDB := filepath.Join(absentDir, "telecine.db")

	rep, err := Import(ctx, Options{
		BackupZip: zipPath,
		TargetDB:  targetDB,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("dry-run against absent target DB failed: %v", err)
	}
	if rep.Counts.LanguageProfiles.Created != 1 {
		t.Fatalf("unexpected dry-run counts: %+v", rep.Counts)
	}
	if _, err := os.Stat(absentDir); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create absent target directory %s", absentDir)
	}
}

func TestZipValidationDuplicateAndZipSlip(t *testing.T) {
	dir := t.TempDir()

	// Zip-slip
	badZip := filepath.Join(dir, "evil.zip")
	f, _ := os.Create(badZip)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("../../etc/passwd")
	_, _ = w.Write([]byte("nope"))
	_ = zw.Close()
	_ = f.Close()
	if _, err := extractFromBackupZip(context.Background(), badZip, false, nil); err == nil || !strings.Contains(err.Error(), "unsafe path") {
		t.Fatalf("expected unsafe path error, got %v", err)
	}

	// Duplicate config.yaml
	dupZip := filepath.Join(dir, "dup.zip")
	f2, _ := os.Create(dupZip)
	zw2 := zip.NewWriter(f2)
	w1, _ := zw2.Create("a/config.yaml")
	_, _ = w1.Write([]byte("general:\n  minimum_score: 70\n"))
	w2, _ := zw2.Create("b/config.yaml")
	_, _ = w2.Write([]byte("general:\n  minimum_score: 80\n"))
	_ = zw2.Close()
	_ = f2.Close()
	if _, err := extractFromBackupZip(context.Background(), dupZip, false, nil); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate config.yaml error, got %v", err)
	}
}

func TestLiveAPISecurityPaginationAndSubzeroArray(t *testing.T) {
	// Secondary server to verify cross-origin redirect rejection!
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("X-API-KEY leaked to cross-origin server: %q", r.Header.Get("X-API-KEY"))
		w.WriteHeader(http.StatusOK)
	}))
	defer otherSrv.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-KEY") != "bazarr-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/redirect/api/system/settings":
			http.Redirect(w, r, otherSrv.URL+"/steal", http.StatusFound)
		case "/badjson/api/system/settings":
			_, _ = w.Write([]byte("<html>login page</html>"))
		case "/api/system/settings":
			// Bazarr v1.6.2 returns subzero_mods as a JSON array!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"general": map[string]any{
					"enabled_providers":   []string{"gestdown", "tvsubtitles"},
					"minimum_score":       75,
					"minimum_score_movie": 65,
					"utf8_encode":         true,
					"use_embedded_subs":   true,
					"subzero_mods":        []string{"remove_HI"},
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
			// Bazarr v1.6.2 returns imdbId and radarrId (not tmdbId).
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			if start == 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data":  []map[string]any{{"radarrId": 1, "imdbId": "tt2543164", "title": "Arrival", "profileId": 1}},
					"total": 2,
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data":  []map[string]any{{"radarrId": 2, "imdbId": "tt1160419", "title": "Dune", "profileId": 1}},
					"total": 2,
				})
			}
		case "/api/series":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}, "total": 0})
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

	// Cross-origin redirect must be rejected!
	if _, err := Import(ctx, Options{
		FromURL:     srv.URL + "/redirect",
		FromAPIKey:  "bazarr-secret",
		HTTPClient:  srv.Client(),
		TargetStore: st,
	}); err == nil || !strings.Contains(err.Error(), "cross-origin") {
		t.Fatalf("expected cross-origin redirect error, got %v", err)
	}

	// Non-JSON HTML login response must be rejected!
	if _, err := Import(ctx, Options{
		FromURL:     srv.URL + "/badjson",
		FromAPIKey:  "bazarr-secret",
		HTTPClient:  srv.Client(),
		TargetStore: st,
	}); err == nil {
		t.Fatal("expected error on HTML login page response")
	}

	// URL with query or fragment must be rejected!
	if _, err := Import(ctx, Options{
		FromURL:     srv.URL + "?foo=bar",
		FromAPIKey:  "bazarr-secret",
		HTTPClient:  srv.Client(),
		TargetStore: st,
	}); err == nil {
		t.Fatal("expected error for URL with query string")
	}
	if _, err := Import(ctx, Options{
		FromURL:     srv.URL + "#frag",
		FromAPIKey:  "bazarr-secret",
		HTTPClient:  srv.Client(),
		TargetStore: st,
	}); err == nil {
		t.Fatal("expected error for URL with fragment")
	}

	// Seed a movie matched by IMDb ID to verify live movie profile assignment!
	qp, _ := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD-1080p", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	seededMovie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, ImdbID: "tt2543164", Title: "Arrival", OriginalTitle: "Arrival",
		SortTitle: "arrival", CleanTitle: "arrival", Year: 2016, Status: "released",
		MinimumAvailability: "released", Monitored: 1, Path: "/media/Arrival", RootFolderPath: "/media",
		QualityProfileID: qp.ID, OriginalLanguageID: 1, GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`,
		AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}

	// URL with reverse-proxy userinfo must be sanitized in Report.Source!
	urlWithCreds := strings.Replace(srv.URL, "http://", "http://proxyuser:proxypass@", 1)
	rep, err := Import(ctx, Options{
		FromURL:     urlWithCreds,
		FromAPIKey:  "bazarr-secret",
		HTTPClient:  srv.Client(),
		TargetStore: st,
	})
	if err != nil {
		t.Fatalf("live API import: %v", err)
	}
	if strings.Contains(rep.Source, "proxyuser") || strings.Contains(rep.Source, "proxypass") {
		t.Fatalf("credentials leaked into Report.Source: %q", rep.Source)
	}
	if rep.Counts.MovieAssignments.Total != 2 || rep.Counts.MovieAssignments.Updated != 1 {
		t.Fatalf("expected multi-page movie pagination total=2 updated=1, got %+v", rep.Counts.MovieAssignments)
	}
	updatedMovie, _ := st.ReadQueries().GetMovie(ctx, seededMovie.ID)
	if !updatedMovie.SubtitleProfileID.Valid || updatedMovie.SubtitleProfileID.Int64 <= 0 {
		t.Fatalf("expected live movie IMDb match to assign subtitle profile, got %+v", updatedMovie.SubtitleProfileID)
	}
	subSvc := subtitle.NewService(st, nil, nil, nil)
	cfg, _ := subSvc.GetSettings(ctx)
	if !cfg.StripHearingImpaired || cfg.MinScoreMovie != 65 || cfg.MinScoreEpisode != 75 {
		t.Fatalf("expected subzero_mods array decoded & scores applied, got %+v", cfg)
	}
}

func TestActionMappingAndDeterministicTimestamps(t *testing.T) {
	cases := map[int]string{
		0:  "deleted",
		1:  "downloaded",
		2:  "manual",
		3:  "upgraded",
		4:  "uploaded",
		5:  "synced",
		6:  "translated",
		99: "action_99",
	}
	for code, want := range cases {
		if got := mapBazarrAction(code); got != want {
			t.Errorf("mapBazarrAction(%d) = %q, want %q", code, got, want)
		}
	}

	ts1, ok1 := parseBazarrTimestamp("")
	ts2, ok2 := parseBazarrTimestamp("not-a-timestamp")
	if ok1 || ok2 || !ts1.IsZero() || !ts2.IsZero() {
		t.Fatalf("expected deterministic zero timestamps on invalid input, got %v/%v %v/%v", ts1, ok1, ts2, ok2)
	}
}

func TestSameSourceAndTargetDBRejected(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bazarr.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`CREATE TABLE table_languages_profiles (profileId INTEGER PRIMARY KEY, name TEXT NOT NULL, cutoff INTEGER, items TEXT NOT NULL, mustContain TEXT, mustNotContain TEXT)`)
	_ = db.Close()

	_, err = Import(context.Background(), Options{
		FromDB:   dbPath,
		TargetDB: dbPath,
	})
	if err == nil || !strings.Contains(err.Error(), "same file") {
		t.Fatalf("expected same file error, got %v", err)
	}
}

func TestConfigOnlyDefaultProfileWarning(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	yamlPath := filepath.Join(dir, "config.yaml")
	_ = os.WriteFile(yamlPath, []byte(`
general:
  movie_default_enabled: true
  movie_default_profile: 99
  serie_default_enabled: true
  serie_default_profile: 88
`), 0o600)

	rep, err := Import(ctx, Options{ConfigYAML: yamlPath, TargetStore: st})
	if err != nil {
		t.Fatalf("config-only import failed: %v", err)
	}
	if len(rep.Warnings) < 2 {
		t.Fatalf("expected warnings for unmapped default movie & series profiles, got %+v", rep.Warnings)
	}
}

func TestDryRunExistingWALTargetSnapshotAndDuplicateBlocklist(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	targetDB := filepath.Join(dir, "telecine.db")

	// Open a live WAL-mode Telecine store and insert a movie + existing profile.
	// Keep the store open so WAL frames stay active while dry-run snapshots via VACUUM INTO.
	liveStore, err := store.Open(ctx, targetDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = liveStore.Close() }()

	qp, err := liveStore.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD-1080p", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := liveStore.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 157336, ImdbID: "tt0816692", Title: "Interstellar", OriginalTitle: "Interstellar",
		SortTitle: "interstellar", CleanTitle: "interstellar", Year: 2014, Status: "released",
		MinimumAvailability: "released", Monitored: 1, Path: "/media/Interstellar", RootFolderPath: "/media",
		QualityProfileID: qp.ID, OriginalLanguageID: 1, GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`,
		AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Build a Bazarr DB containing duplicate movie blocklist entries for the same subs_id.
	bazarrDB := filepath.Join(dir, "bazarr.db")
	bdb, err := sql.Open("sqlite", bazarrDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = bdb.Exec(`
		CREATE TABLE table_languages_profiles (profileId INTEGER PRIMARY KEY, name TEXT NOT NULL, cutoff INTEGER, items TEXT NOT NULL, mustContain TEXT, mustNotContain TEXT);
		CREATE TABLE table_movies (radarrId INTEGER PRIMARY KEY, tmdbId TEXT, imdbId TEXT, title TEXT, profileId INTEGER);
		CREATE TABLE table_blacklist_movie (id INTEGER PRIMARY KEY, radarr_id INTEGER, provider TEXT, subs_id TEXT, language TEXT, timestamp INTEGER);
		INSERT INTO table_languages_profiles VALUES (1, 'English + Serbian', 1, '[{"id":1,"language":"en","hi":"False","forced":"False"}]', '[]', '[]');
		INSERT INTO table_movies VALUES (10, '157336', 'tt0816692', 'Interstellar', 1);
		INSERT INTO table_blacklist_movie VALUES (1, 10, 'opensubtitlescom', 'dup-sub-1', 'en', 1735689600);
		INSERT INTO table_blacklist_movie VALUES (2, 10, 'opensubtitlescom', 'dup-sub-1', 'en', 1735689601);
	`)
	_ = bdb.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Dry-run against targetDB path (not TargetStore) to exercise openDryRunTargetStore + VACUUM INTO.
	rep, err := Import(ctx, Options{
		FromDB:   bazarrDB,
		TargetDB: targetDB,
		DryRun:   true,
	})
	if err != nil {
		t.Fatalf("dry-run against live WAL target DB failed: %v", err)
	}
	if rep.Counts.MovieAssignments.Updated != 1 {
		t.Fatalf("expected WAL snapshot to see seeded movie (updated=1), got %+v", rep.Counts.MovieAssignments)
	}
	if rep.Counts.Blocklist.Created != 1 || rep.Counts.Blocklist.Unchanged != 1 {
		t.Fatalf("expected duplicate blocklist rows deduplicated in dry-run (created=1, unchanged=1), got %+v", rep.Counts.Blocklist)
	}

	// Confirm the live target DB was NOT mutated by dry-run!
	afterMovie, err := liveStore.ReadQueries().GetMovie(ctx, movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterMovie.SubtitleProfileID.Valid {
		t.Fatalf("dry-run mutated live target DB movie subtitle profile: %+v", afterMovie.SubtitleProfileID)
	}

	// Now close liveStore cleanly so the DB retains its WAL header with no -wal/-shm sidecars,
	// and verify dry-run preview still sees the seeded movie without creating sidecars.
	if err := liveStore.Close(); err != nil {
		t.Fatalf("close live store: %v", err)
	}
	if _, err := os.Stat(targetDB + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected no -wal sidecar after clean close, got err=%v", err)
	}
	if _, err := os.Stat(targetDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("expected no -shm sidecar after clean close, got err=%v", err)
	}

	repClosed, err := Import(ctx, Options{
		FromDB:   bazarrDB,
		TargetDB: targetDB,
		DryRun:   true,
	})
	if err != nil {
		t.Fatalf("dry-run against cleanly closed WAL target DB failed: %v", err)
	}
	if repClosed.Counts.MovieAssignments.Updated != 1 {
		t.Fatalf("expected closed WAL snapshot to see seeded movie (updated=1), got %+v", repClosed.Counts.MovieAssignments)
	}
	if _, err := os.Stat(targetDB + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("dry-run created unexpected -wal sidecar on closed WAL target")
	}
	if _, err := os.Stat(targetDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("dry-run created unexpected -shm sidecar on closed WAL target")
	}
}

func TestRound3CorrectnessAndBounds(t *testing.T) {
	ctx := context.Background()

	t.Run("legacy score denominator consistent across 100 and 101", func(t *testing.T) {
		s100 := normalizeBazarrHistoryScore(sql.NullFloat64{Float64: 100, Valid: true}, sql.NullFloat64{}, 120)
		s101 := normalizeBazarrHistoryScore(sql.NullFloat64{Float64: 101, Valid: true}, sql.NullFloat64{}, 120)
		if s100 != 83.33 || s101 != 84.17 {
			t.Fatalf("expected monotonic legacy scores 83.33 and 84.17, got %v and %v", s100, s101)
		}
	})

	t.Run("enabled default with missing profile ID preserves existing Telecine default", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		subSvc := subtitle.NewService(st, nil, nil, nil)
		if err := subSvc.SeedDefaults(ctx); err != nil {
			t.Fatal(err)
		}
		before, _ := subSvc.GetSettings(ctx)
		if before.DefaultMovieProfileID == 0 || before.DefaultSeriesProfileID == 0 {
			t.Fatalf("expected seeded default profile IDs, got %+v", before)
		}

		yamlPath := filepath.Join(dir, "config.yaml")
		_ = os.WriteFile(yamlPath, []byte("general:\n  movie_default_enabled: true\n  movie_default_profile: \"\"\n  serie_default_enabled: true\n"), 0o600)
		rep, err := Import(ctx, Options{ConfigYAML: yamlPath, TargetStore: st})
		if err != nil {
			t.Fatalf("import failed: %v", err)
		}
		after, _ := subSvc.GetSettings(ctx)
		if after.DefaultMovieProfileID != before.DefaultMovieProfileID || after.DefaultSeriesProfileID != before.DefaultSeriesProfileID {
			t.Fatalf("missing default profile IDs cleared existing defaults: before=%+v after=%+v", before, after)
		}
		if len(rep.Warnings) < 2 {
			t.Fatalf("expected warnings for missing movie/series default profile IDs, got %+v", rep.Warnings)
		}
	})

	t.Run("duplicate normalized items unchanged on rerun, audio restrictions and forced cutoff warn", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		bdbPath := filepath.Join(dir, "bazarr.db")
		bdb, _ := sql.Open("sqlite", bdbPath)
		_, err = bdb.Exec(`
			CREATE TABLE table_languages_profiles (profileId INTEGER PRIMARY KEY, name TEXT NOT NULL, cutoff INTEGER, items TEXT NOT NULL, mustContain TEXT, mustNotContain TEXT);
			CREATE TABLE table_movies (radarrId INTEGER PRIMARY KEY, tmdbId TEXT, imdbId TEXT, title TEXT, profileId INTEGER);
			CREATE TABLE table_history_movie (id INTEGER PRIMARY KEY, radarrId INTEGER, action INTEGER, provider TEXT, language TEXT, score REAL, score_out_of REAL, subtitles_path TEXT, description TEXT, timestamp TEXT);
			INSERT INTO table_languages_profiles VALUES (
				1,
				'Forced Cutoff Profile',
				2,
				'[{"id":1,"language":"en","hi":"False","forced":"False","audio_exclude":"True"},{"id":3,"language":"eng","hi":"False","forced":"False"},{"id":2,"language":"en","hi":"False","forced":"True"}]',
				'[]',
				'[]'
			);
			INSERT INTO table_movies VALUES (1, '1001', 'tt0001001', 'Unmatched A', 1);
			INSERT INTO table_movies VALUES (2, '1002', 'tt0001002', 'Unmatched B', 1);
			INSERT INTO table_history_movie VALUES (1, 1, 1, 'opensubtitlescom', 'en', 110, 120, '', 'English downloaded', '2026-01-01 12:00:00');
			INSERT INTO table_history_movie VALUES (2, 2, 1, 'opensubtitlescom', 'en', 110, 120, '', 'English downloaded', '2026-01-01 12:00:00');
		`)
		_ = bdb.Close()
		if err != nil {
			t.Fatal(err)
		}

		rep1, err := Import(ctx, Options{FromDB: bdbPath, TargetStore: st, IncludeHistory: true})
		if err != nil {
			t.Fatalf("first import: %v", err)
		}
		if rep1.Counts.LanguageProfiles.Created != 1 {
			t.Fatalf("expected 1 created profile, got %+v", rep1.Counts.LanguageProfiles)
		}
		if rep1.Counts.History.Created != 2 {
			t.Fatalf("expected 2 distinct unmatched history rows, got %+v", rep1.Counts.History)
		}
		joinedWarn := strings.Join(rep1.Warnings, "\n")
		if !strings.Contains(joinedWarn, "audio_exclude/audio_only_include") {
			t.Fatalf("expected audio restriction warning, got %v", rep1.Warnings)
		}
		if !strings.Contains(joinedWarn, "omitted cutoff") {
			t.Fatalf("expected forced cutoff warning, got %v", rep1.Warnings)
		}

		subSvc := subtitle.NewService(st, nil, nil, nil)
		profs, _ := subSvc.ListProfiles(ctx)
		if len(profs) != 1 || profs[0].CutoffCode2 != "" || len(profs[0].Items) != 2 {
			t.Fatalf("expected deduplicated 2 items and empty cutoff for forced cutoff item, got %+v", profs)
		}

		// Rerun must report Unchanged for both the deduplicated profile and the two unmatched history rows!
		rep2, err := Import(ctx, Options{FromDB: bdbPath, TargetStore: st, IncludeHistory: true})
		if err != nil {
			t.Fatalf("second import: %v", err)
		}
		if rep2.Counts.LanguageProfiles.Unchanged != 1 || rep2.Counts.LanguageProfiles.Updated != 0 {
			t.Fatalf("expected rerun profile Unchanged=1 Updated=0, got %+v", rep2.Counts.LanguageProfiles)
		}
		if rep2.Counts.History.Unchanged != 2 || rep2.Counts.History.Created != 0 {
			t.Fatalf("expected rerun unmatched history Unchanged=2 Created=0, got %+v", rep2.Counts.History)
		}
	})

	t.Run("live API rejects null profiles and repeated pagination pages without progress", func(t *testing.T) {
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		// 1. Null profiles response rejected
		nullSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/system/settings":
				_, _ = w.Write([]byte(`{"general":{"minimum_score":70}}`))
			case "/api/system/languages/profiles":
				_, _ = w.Write([]byte(`null`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer nullSrv.Close()
		if _, err := Import(ctx, Options{FromURL: nullSrv.URL, FromAPIKey: "k", HTTPClient: nullSrv.Client(), TargetStore: st}); err == nil || !strings.Contains(err.Error(), "null") {
			t.Fatalf("expected null profiles error, got %v", err)
		}

		// 2. Repeated full page without total rejected
		fullPageRows := make([]map[string]any, bazarrAPIPageSize)
		for i := range fullPageRows {
			fullPageRows[i] = map[string]any{"radarrId": i + 1, "imdbId": fmt.Sprintf("tt%07d", i+1), "title": "Loop", "profileId": 1}
		}
		loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/system/settings":
				_, _ = w.Write([]byte(`{"general":{"minimum_score":70}}`))
			case "/api/system/languages/profiles":
				_, _ = w.Write([]byte(`[{"profileId":1,"name":"Audio Restricted","cutoff":1,"items":[{"id":1,"language":"en","hi":"True","forced":"False","audio_only_include":"True"}]}]`))
			case "/api/movies":
				_ = json.NewEncoder(w).Encode(map[string]any{"data": fullPageRows})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer loopSrv.Close()
		if _, err := Import(ctx, Options{FromURL: loopSrv.URL, FromAPIKey: "k", HTTPClient: loopSrv.Client(), TargetStore: st}); err == nil || !strings.Contains(err.Error(), "repeated identical page") {
			t.Fatalf("expected repeated pagination error, got %v", err)
		}

		// 3. Live API propagates audio restriction + HI cutoff warnings cleanly
		warnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/system/settings":
				_, _ = w.Write([]byte(`{"general":{"minimum_score":70}}`))
			case "/api/system/languages/profiles":
				_, _ = w.Write([]byte(`[{"profileId":1,"name":"Live HI Cutoff","cutoff":1,"items":[{"id":1,"language":"en","hi":"True","forced":"False","audio_only_include":"True"}]}]`))
			case "/api/movies", "/api/series":
				_, _ = w.Write([]byte(`{"data":[],"total":0}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer warnSrv.Close()
		rep, err := Import(ctx, Options{FromURL: warnSrv.URL, FromAPIKey: "k", HTTPClient: warnSrv.Client(), TargetStore: st})
		if err != nil {
			t.Fatalf("live warning test failed: %v", err)
		}
		joined := strings.Join(rep.Warnings, "\n")
		if !strings.Contains(joined, "audio_exclude/audio_only_include") || !strings.Contains(joined, "omitted cutoff") {
			t.Fatalf("expected live audio restriction and HI cutoff warnings, got %v", rep.Warnings)
		}
	})
}

func TestRound4EdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("colliding source profile names disambiguated and preserve separate assignments", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		qp, _ := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
			Name: "HD-1080p", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
		})
		m1, _ := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: 111, ImdbID: "tt0000111", Title: "Movie One", OriginalTitle: "Movie One",
			SortTitle: "movie one", CleanTitle: "movieone", Year: 2020, Status: "released",
			MinimumAvailability: "released", Monitored: 1, Path: "/media/M1", RootFolderPath: "/media",
			QualityProfileID: qp.ID, OriginalLanguageID: 1, GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`,
			AddedAt: time.Now().UTC().Format(time.RFC3339),
		})
		m2, _ := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: 222, ImdbID: "tt0000222", Title: "Movie Two", OriginalTitle: "Movie Two",
			SortTitle: "movie two", CleanTitle: "movietwo", Year: 2021, Status: "released",
			MinimumAvailability: "released", Monitored: 1, Path: "/media/M2", RootFolderPath: "/media",
			QualityProfileID: qp.ID, OriginalLanguageID: 1, GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`,
			AddedAt: time.Now().UTC().Format(time.RFC3339),
		})

		// Seed an unrelated Telecine profile that happens to match the first disambiguated name
		// so we prove colliding source names never overwrite unrelated target profiles.
		subSvc := subtitle.NewService(st, nil, nil, nil)
		unrelated, err := subSvc.CreateProfile(ctx, subtitle.Profile{
			Name:  "Default (Bazarr #2)",
			Items: []subtitle.LanguageItem{{Code2: "fr"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		bdbPath := filepath.Join(dir, "bazarr.db")
		bdb, _ := sql.Open("sqlite", bdbPath)
		_, err = bdb.Exec(`
			CREATE TABLE table_languages_profiles (profileId INTEGER PRIMARY KEY, name TEXT NOT NULL, cutoff INTEGER, items TEXT NOT NULL, mustContain TEXT, mustNotContain TEXT);
			CREATE TABLE table_movies (radarrId INTEGER PRIMARY KEY, tmdbId TEXT, imdbId TEXT, title TEXT, profileId INTEGER);
			INSERT INTO table_languages_profiles VALUES (1, 'Default', NULL, '[{"id":1,"language":"en","hi":"False","forced":"False"}]', '[]', '[]');
			INSERT INTO table_languages_profiles VALUES (2, ' default ', NULL, '[{"id":1,"language":"sr","hi":"False","forced":"False"}]', '[]', '[]');
			INSERT INTO table_movies VALUES (10, '111', 'tt0000111', 'Movie One', 1);
			INSERT INTO table_movies VALUES (20, '222', 'tt0000222', 'Movie Two', 2);
		`)
		_ = bdb.Close()
		if err != nil {
			t.Fatal(err)
		}

		rep, err := Import(ctx, Options{FromDB: bdbPath, TargetStore: st})
		if err != nil {
			t.Fatalf("import failed: %v", err)
		}
		if rep.Counts.LanguageProfiles.Created != 2 || rep.Counts.LanguageProfiles.Updated != 0 {
			t.Fatalf("expected 2 new disambiguated profiles (no overwrite of unrelated), got %+v", rep.Counts.LanguageProfiles)
		}
		keptUnrelated, err := subSvc.GetProfile(ctx, unrelated.ID)
		if err != nil || len(keptUnrelated.Items) != 1 || keptUnrelated.Items[0].Code2 != "fr" {
			t.Fatalf("unrelated Telecine profile was overwritten: %+v err=%v", keptUnrelated, err)
		}
		gotM1, _ := st.ReadQueries().GetMovie(ctx, m1.ID)
		gotM2, _ := st.ReadQueries().GetMovie(ctx, m2.ID)
		if !gotM1.SubtitleProfileID.Valid || !gotM2.SubtitleProfileID.Valid || gotM1.SubtitleProfileID.Int64 == gotM2.SubtitleProfileID.Int64 || gotM2.SubtitleProfileID.Int64 == unrelated.ID {
			t.Fatalf("expected distinct subtitle profile IDs not colliding with unrelated, got m1=%+v m2=%+v unrelated=%d", gotM1.SubtitleProfileID, gotM2.SubtitleProfileID, unrelated.ID)
		}
		// Rerun must stay idempotent!
		rep2, err := Import(ctx, Options{FromDB: bdbPath, TargetStore: st})
		if err != nil {
			t.Fatalf("rerun failed: %v", err)
		}
		if rep2.Counts.LanguageProfiles.Unchanged != 2 || rep2.Counts.LanguageProfiles.Created != 0 {
			t.Fatalf("expected idempotent rerun Unchanged=2, got %+v", rep2.Counts.LanguageProfiles)
		}
	})

	t.Run("out-of-range minimum scores clamped and unchanged on rerun", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		yamlPath := filepath.Join(dir, "config.yaml")
		_ = os.WriteFile(yamlPath, []byte("general:\n  minimum_score: 150\n  minimum_score_movie: -10\n"), 0o600)

		rep1, err := Import(ctx, Options{ConfigYAML: yamlPath, TargetStore: st})
		if err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if rep1.Counts.Settings.Updated != 1 {
			t.Fatalf("expected run 1 updated=1, got %+v", rep1.Counts.Settings)
		}
		rep2, err := Import(ctx, Options{ConfigYAML: yamlPath, TargetStore: st})
		if err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if rep2.Counts.Settings.Unchanged != 1 || rep2.Counts.Settings.Updated != 0 {
			t.Fatalf("expected run 2 unchanged=1 updated=0, got %+v", rep2.Counts.Settings)
		}
	})

	t.Run("history stays idempotent after library movie is imported later", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		bdbPath := filepath.Join(dir, "bazarr.db")
		bdb, _ := sql.Open("sqlite", bdbPath)
		_, err = bdb.Exec(`
			CREATE TABLE table_movies (radarrId INTEGER PRIMARY KEY, tmdbId TEXT, imdbId TEXT, title TEXT, profileId INTEGER);
			CREATE TABLE table_history_movie (id INTEGER PRIMARY KEY, radarrId INTEGER, action INTEGER, provider TEXT, language TEXT, score REAL, score_out_of REAL, subtitles_path TEXT, description TEXT, timestamp TEXT);
			INSERT INTO table_movies VALUES (1, '7777', 'tt0007777', 'Later Movie', NULL);
			INSERT INTO table_history_movie VALUES (1, 1, 1, 'opensubtitlescom', 'en', 114, 120, '/subs/later.en.srt', 'Downloaded en', '2026-01-15 12:00:00');
		`)
		_ = bdb.Close()
		if err != nil {
			t.Fatal(err)
		}

		// Run 1: movie does NOT exist in Telecine yet.
		rep1, err := Import(ctx, Options{FromDB: bdbPath, TargetStore: st, IncludeHistory: true})
		if err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if rep1.Counts.History.Created != 1 {
			t.Fatalf("expected 1 history row created before library import, got %+v", rep1.Counts.History)
		}

		// Now user imports the movie into Telecine.
		qp, _ := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
			Name: "HD-1080p", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
		})
		_, err = st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: 7777, ImdbID: "tt0007777", Title: "Later Movie", OriginalTitle: "Later Movie",
			SortTitle: "later movie", CleanTitle: "latermovie", Year: 2022, Status: "released",
			MinimumAvailability: "released", Monitored: 1, Path: "/media/Later", RootFolderPath: "/media",
			QualityProfileID: qp.ID, OriginalLanguageID: 1, GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`,
			AddedAt: time.Now().UTC().Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Run 2: movie now exists — must recognize earlier unmatched import and NOT duplicate!
		rep2, err := Import(ctx, Options{FromDB: bdbPath, TargetStore: st, IncludeHistory: true})
		if err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if rep2.Counts.History.Unchanged != 1 || rep2.Counts.History.Created != 0 {
			t.Fatalf("expected run 2 after library import to be Unchanged=1 Created=0, got %+v", rep2.Counts.History)
		}
	})

	t.Run("unsupported item, any-language cutoff 65535, HI Excluded cutoff, and non-UTC source timezone", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		// Use DATETIME column type (matching real Bazarr database.py) to verify CAST(timestamp AS TEXT)
		// keeps naive wall-clock values intact before applying SourceTimezone!
		bdbPath := filepath.Join(dir, "bazarr.db")
		bdb, _ := sql.Open("sqlite", bdbPath)
		_, err = bdb.Exec(`
			CREATE TABLE table_languages_profiles (profileId INTEGER PRIMARY KEY, name TEXT NOT NULL, cutoff INTEGER, items TEXT NOT NULL, mustContain TEXT, mustNotContain TEXT);
			CREATE TABLE table_movies (radarrId INTEGER PRIMARY KEY, tmdbId TEXT, imdbId TEXT, title TEXT, profileId INTEGER);
			CREATE TABLE table_history_movie (id INTEGER PRIMARY KEY, radarrId INTEGER, action INTEGER, provider TEXT, language TEXT, score REAL, score_out_of REAL, subtitles_path TEXT, description TEXT, timestamp DATETIME);
			INSERT INTO table_languages_profiles VALUES (1, 'Any Cutoff Partial', 65535, '[{"id":1,"language":"en","hi":"False","forced":"False"},{"id":2,"language":"zz_unsupported","hi":"False","forced":"False"},{"id":3,"language":"sr","hi":"False","forced":"False"}]', '[]', '[]');
			INSERT INTO table_languages_profiles VALUES (2, 'HI Excluded Cutoff', 1, '[{"id":1,"language":"en","hi":"Excluded","forced":"False"}]', '[]', '[]');
			INSERT INTO table_movies VALUES (1, '8888', 'tt0008888', 'TZ Movie', 1);
			INSERT INTO table_history_movie VALUES (1, 1, 1, 'opensubtitlescom', 'en', 100, 120, '/subs/tz.en.srt', 'Local time event', '2026-01-15 12:00:00');
		`)
		_ = bdb.Close()
		if err != nil {
			t.Fatal(err)
		}

		// Invalid timezone rejected as ErrInvalidInput.
		if _, err := Import(ctx, Options{FromDB: bdbPath, TargetStore: st, SourceTimezone: "Not/A_Real_Zone"}); err == nil {
			t.Fatal("expected invalid timezone error")
		}

		rep, err := Import(ctx, Options{FromDB: bdbPath, TargetStore: st, IncludeHistory: true, SourceTimezone: "America/New_York"})
		if err != nil {
			t.Fatalf("import with timezone failed: %v", err)
		}
		joined := strings.Join(rep.Warnings, "\n")
		if !strings.Contains(joined, "Skipped unsupported language") {
			t.Fatalf("expected unsupported language warning, got %v", rep.Warnings)
		}
		if !strings.Contains(joined, "65535") {
			t.Fatalf("expected any-language cutoff 65535 warning, got %v", rep.Warnings)
		}
		if !strings.Contains(joined, "hi_excluded=true") {
			t.Fatalf("expected HI Excluded cutoff warning, got %v", rep.Warnings)
		}

		subSvc := subtitle.NewService(st, nil, nil, nil)
		profs, _ := subSvc.ListProfiles(ctx)
		for _, p := range profs {
			if p.CutoffCode2 != "" {
				t.Fatalf("expected both profiles to omit unrepresentable cutoff, got %+v", p)
			}
		}

		histRows, _ := st.ReadQueries().ListSubtitleHistory(ctx, sqlc.ListSubtitleHistoryParams{Limit: 10, Offset: 0})
		if len(histRows) != 1 || histRows[0].CreatedAt != "2026-01-15T17:00:00Z" {
			t.Fatalf("expected 12:00 America/New_York converted to 2026-01-15T17:00:00Z, got %+v", histRows)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestImportReturnsRedactedPartialReport(t *testing.T) {
	ctx := context.Background()
	backup := buildTestBazarrBackupZip(t, t.TempDir())
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.WriterDB().ExecContext(ctx, `DROP TABLE subtitle_providers`); err != nil {
		t.Fatal(err)
	}

	rep, err := Import(ctx, Options{
		BackupZip:   backup,
		TargetStore: st,
		Redactor:    config.NewRedactor(filepath.Base(backup)),
	})
	if err == nil || !strings.Contains(err.Error(), "list existing subtitle providers") {
		t.Fatalf("expected import to fail after importing profiles, got %v", err)
	}
	if rep.Counts.LanguageProfiles.Created != 1 || rep.Source != "zip:[REDACTED]" {
		t.Fatalf("expected scrubbed report for the imported profile, got source=%q counts=%+v", rep.Source, rep.Counts.LanguageProfiles)
	}
	if profiles, err := st.ReadQueries().ListSubtitleProfiles(ctx); err != nil || len(profiles) != 1 {
		t.Fatalf("expected one persisted profile, count=%d err=%v", len(profiles), err)
	}
}

func TestImportRedactsErrorsAndWarnings(t *testing.T) {
	ctx := context.Background()

	t.Run("redacts embedded URL userinfo and API key from transport errors", func(t *testing.T) {
		const apiKey = "bazarr-live-secret-key-xyz"
		const configuredSecret = "telecine-configured-secret"
		redactor := config.NewRedactor(configuredSecret)

		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("dial failed for %s with key %s, password %s, and config %s", req.URL.String(), apiKey, "bazpass", configuredSecret)
			}),
		}

		_, err := Import(ctx, Options{
			FromURL:    "http://bazuser:bazpass@127.0.0.1:6767",
			FromAPIKey: apiKey,
			TargetDB:   filepath.Join(t.TempDir(), "telecine.db"),
			DryRun:     true,
			HTTPClient: client,
			Redactor:   redactor,
		})
		if err == nil {
			t.Fatal("expected transport error")
		}
		for _, secret := range []string{"bazuser", "bazpass", apiKey, configuredSecret} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("secret %q leaked in returned error: %v", secret, err)
			}
		}
		for _, secret := range []string{apiKey, "bazpass", "bazuser:bazpass"} {
			if redactor.RedactString(secret) != secret {
				t.Fatal("request credential mutated the shared redactor")
			}
		}
		if redactor.RedactString(configuredSecret) == configuredSecret {
			t.Fatal("shared redactor lost its configured secret")
		}
	})

	t.Run("preserves ErrInvalidInput while redacting secret values", func(t *testing.T) {
		const apiKey = "invalid-input-secret-key-999"
		redactor := config.NewRedactor()

		_, err := Import(ctx, Options{
			FromURL:        "http://127.0.0.1:6767",
			FromAPIKey:     apiKey,
			SourceTimezone: "Invalid/" + apiKey + "/http://u:p@host",
			TargetDB:       filepath.Join(t.TempDir(), "telecine.db"),
			DryRun:         true,
			Redactor:       redactor,
		})
		if err == nil {
			t.Fatal("expected ErrInvalidInput error")
		}
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected errors.Is(err, ErrInvalidInput) == true, got %v", err)
		}
		for _, secret := range []string{apiKey, "u:p@"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("secret %q leaked in ErrInvalidInput error: %v", secret, err)
			}
		}
	})

	t.Run("redacts embedded URL userinfo including apostrophes and API key from report warnings", func(t *testing.T) {
		const apiKey = "bazarr-warning-secret-key-777"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/system/settings":
				_, _ = w.Write([]byte(`{"general":{"minimum_score":70}}`))
			case "/api/system/languages/profiles":
				_, _ = fmt.Fprintf(w, `[
					{"profileId":1,"name":"bad-http://warnuser:warnpass@internal.local/api-%s","cutoff":null,"items":[]},
					{"profileId":2,"name":"apos-http://aposuser:pa'ssword@internal.local/hook","cutoff":null,"items":[]}
				]`, apiKey)
			case "/api/movies", "/api/series":
				_, _ = w.Write([]byte(`{"data":[],"total":0}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		rep, err := Import(ctx, Options{
			FromURL:    srv.URL,
			FromAPIKey: apiKey,
			TargetDB:   filepath.Join(t.TempDir(), "telecine.db"),
			DryRun:     true,
			HTTPClient: srv.Client(),
			Redactor:   config.NewRedactor(),
		})
		if err != nil {
			t.Fatalf("live import failed: %v", err)
		}
		if len(rep.Warnings) < 2 {
			t.Fatalf("expected warnings for skipped empty profiles, got %v", rep.Warnings)
		}
		joined := strings.Join(rep.Warnings, "\n")
		for _, secret := range []string{"warnuser", "warnpass", "aposuser", "pa'ssword", apiKey} {
			if strings.Contains(joined, secret) {
				t.Fatalf("secret %q leaked in report.Warnings: %v", secret, rep.Warnings)
			}
		}
		if !strings.Contains(joined, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] placeholder in warnings, got %v", rep.Warnings)
		}
	})

	t.Run("preserves cancellation and os.ErrNotExist identities during error redaction", func(t *testing.T) {
		const apiKey = "bazarr-cancel-secret-key-42"
		cancelCtx, cancel := context.WithCancel(ctx)
		cancel()

		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("request to %s failed with key %s: %w", req.URL.String(), apiKey, req.Context().Err())
			}),
		}

		_, err := Import(cancelCtx, Options{
			FromURL:    "http://canceluser:cancelpass@127.0.0.1:6767",
			FromAPIKey: apiKey,
			TargetDB:   filepath.Join(t.TempDir(), "telecine.db"),
			DryRun:     true,
			HTTPClient: client,
			Redactor:   config.NewRedactor(),
		})
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected errors.Is(err, context.Canceled) == true, got %v", err)
		}
		for _, secret := range []string{"canceluser", "cancelpass", apiKey} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("secret %q leaked in canceled error: %v", secret, err)
			}
		}

		const filenameSecret = "private-config-name"
		missingYAML := filepath.Join(t.TempDir(), filenameSecret+".yaml")
		_, notExistErr := Import(ctx, Options{
			ConfigYAML: missingYAML,
			TargetDB:   filepath.Join(t.TempDir(), "telecine.db"),
			DryRun:     true,
			Redactor:   config.NewRedactor(filenameSecret),
		})
		if !errors.Is(notExistErr, os.ErrNotExist) {
			t.Fatalf("expected errors.Is(err, os.ErrNotExist) == true, got %v", notExistErr)
		}
		if strings.Contains(notExistErr.Error(), filenameSecret) {
			t.Fatalf("missing config error exposed the private filename: %v", notExistErr)
		}
	})

	t.Run("redacts skipped provider credentials in marshaled report JSON", func(t *testing.T) {
		const apiKey = "Bazarr-Provider-Secret-Key-888"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/system/settings":
				_, _ = fmt.Fprintf(w, `{"general":{"enabled_providers":["https://provuser:prov'pass@last-half@sub.example/api?keep=ref@site","custom-provider-%s"]}}`, apiKey)
			case "/api/system/languages/profiles":
				_, _ = w.Write([]byte(`[]`))
			case "/api/movies", "/api/series":
				_, _ = w.Write([]byte(`{"data":[],"total":0}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		rep, err := Import(ctx, Options{
			FromURL:    srv.URL,
			FromAPIKey: apiKey,
			TargetDB:   filepath.Join(t.TempDir(), "telecine.db"),
			DryRun:     true,
			HTTPClient: srv.Client(),
			Redactor:   config.NewRedactor(),
		})
		if err != nil {
			t.Fatalf("live import failed: %v", err)
		}
		if len(rep.SkippedProviders) != 2 {
			t.Fatalf("expected 2 skipped providers, got %+v", rep.SkippedProviders)
		}
		rawJSON, err := json.Marshal(rep)
		if err != nil {
			t.Fatalf("marshal report JSON: %v", err)
		}
		jsonStr := string(rawJSON)
		for _, secret := range []string{"provuser", "prov'pass", "last-half", apiKey, strings.ToLower(apiKey)} {
			if strings.Contains(jsonStr, secret) {
				t.Fatalf("secret %q leaked in marshaled report JSON: %s", secret, jsonStr)
			}
		}
		if !strings.Contains(jsonStr, "[REDACTED]@sub.example/api?keep=ref@site") {
			t.Fatalf("expected redacted userinfo and unchanged URL path and query in report")
		}
	})
}
