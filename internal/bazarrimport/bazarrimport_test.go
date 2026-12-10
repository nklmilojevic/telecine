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
	"strconv"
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

	// Pre-configure custom baseUrl overrides and an existing OpenSubtitles API key to verify preservation!
	subSvc := subtitle.NewService(st, nil, nil, nil)
	osInit, _ := json.Marshal(subtitle.OpenSubtitlesSettings{
		BaseURL: "https://custom-os.example/api/v1",
		APIKey:  "existing-os-key",
		UseHash: true,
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
			if !strings.Contains(p.SettingsJson, "https://custom-os.example/api/v1") || !strings.Contains(p.SettingsJson, "existing-os-key") {
				t.Fatalf("opensubtitles baseUrl/apiKey not preserved: %s", p.SettingsJson)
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
	if _, err := extractFromBackupZip(context.Background(), badZip, false); err == nil || !strings.Contains(err.Error(), "unsafe path") {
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
	if _, err := extractFromBackupZip(context.Background(), dupZip, false); err == nil || !strings.Contains(err.Error(), "duplicate") {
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
}
