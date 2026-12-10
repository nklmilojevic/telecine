package bazarrimport

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/subtitle"
	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"
)

const (
	maxBazarrDBBytes   int64 = 256 << 20 // 256 MiB
	maxBazarrYAMLBytes int64 = 4 << 20   // 4 MiB
)

type bazarrYAMLConfig struct {
	General struct {
		EnabledProviders    []string `yaml:"enabled_providers"`
		MinimumScore        *int     `yaml:"minimum_score"`
		MinimumScoreMovie   *int     `yaml:"minimum_score_movie"`
		UTF8Encode          *bool    `yaml:"utf8_encode"`
		UseEmbeddedSubs     *bool    `yaml:"use_embedded_subs"`
		SingleLanguage      *bool    `yaml:"single_language"`
		SubzeroMods         string   `yaml:"subzero_mods"`
		MovieDefaultEnabled *bool    `yaml:"movie_default_enabled"`
		MovieDefaultProfile any      `yaml:"movie_default_profile"`
		SerieDefaultEnabled *bool    `yaml:"serie_default_enabled"`
		SerieDefaultProfile any      `yaml:"serie_default_profile"`
	} `yaml:"general"`
	OpenSubtitlesCom struct {
		APIKey                   string `yaml:"apikey"`
		Username                 string `yaml:"username"`
		Password                 string `yaml:"password"`
		UseHash                  *bool  `yaml:"use_hash"`
		IncludeAITranslated      *bool  `yaml:"include_ai_translated"`
		IncludeMachineTranslated *bool  `yaml:"include_machine_translated"`
	} `yaml:"opensubtitlescom"`
}

func extractFromBackupZip(ctx context.Context, zipPath string, includeHistory bool) (*Snapshot, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("open bazarr backup zip: %w", err)
	}
	defer func() { _ = zr.Close() }()

	tmpDir, err := os.MkdirTemp("", "telecine-bazarr-import-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir for bazarr backup: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var dbPath string
	var yamlBytes []byte

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		cleanName := filepath.Clean(f.Name)
		if strings.HasPrefix(cleanName, "..") || filepath.IsAbs(cleanName) || strings.Contains(cleanName, string(filepath.Separator)+"..") {
			return nil, fmt.Errorf("unsafe path in bazarr backup zip: %q", f.Name)
		}
		baseLower := strings.ToLower(filepath.Base(cleanName))
		switch {
		case baseLower == "bazarr.db" || strings.HasSuffix(baseLower, ".db"):
			if dbPath != "" && baseLower != "bazarr.db" {
				continue
			}
			dest := filepath.Join(tmpDir, "bazarr.db")
			if err := extractZipEntryToFile(f, dest, maxBazarrDBBytes); err != nil {
				return nil, fmt.Errorf("extract %s: %w", f.Name, err)
			}
			dbPath = dest
		case baseLower == "config.yaml" || baseLower == "config.yml":
			data, err := readZipEntryBytes(f, maxBazarrYAMLBytes)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", f.Name, err)
			}
			yamlBytes = data
		}
	}

	if dbPath == "" && len(yamlBytes) == 0 {
		return nil, errors.New("bazarr backup zip contains neither bazarr.db nor config.yaml")
	}

	snap, err := extractFromSQLiteAndYAML(ctx, dbPath, yamlBytes, includeHistory)
	if err != nil {
		return nil, err
	}
	snap.Source = fmt.Sprintf("zip:%s", filepath.Base(zipPath))
	return snap, nil
}

func extractZipEntryToFile(f *zip.File, dest string, limit int64) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(out, io.LimitReader(rc, limit+1))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n > limit {
		return fmt.Errorf("entry exceeds safety limit of %d bytes", limit)
	}
	return nil
}

func readZipEntryBytes(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("entry exceeds safety limit of %d bytes", limit)
	}
	return data, nil
}

func extractFromSQLiteAndYAML(ctx context.Context, dbPath string, yamlBytes []byte, includeHistory bool) (*Snapshot, error) {
	snap := &Snapshot{
		Source:             "sqlite",
		SkippedProviders:   []SkippedProvider{},
		MaskedSecretFields: []MaskedCredentialProvider{},
		Warnings:           []string{},
	}

	if len(yamlBytes) > 0 {
		if err := applyBazarrYAML(snap, yamlBytes); err != nil {
			return nil, err
		}
	}

	if strings.TrimSpace(dbPath) == "" {
		return snap, nil
	}

	absDB, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve bazarr db path: %w", err)
	}
	dsn := buildReadOnlySQLiteDSN(absDB)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open bazarr sqlite: %w", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping bazarr sqlite: %w", err)
	}

	if err := loadBazarrProfilesSQLite(ctx, db, snap); err != nil {
		return nil, err
	}
	radarrByID, err := loadBazarrMoviesSQLite(ctx, db, snap)
	if err != nil {
		return nil, err
	}
	sonarrSeriesByID, err := loadBazarrShowsSQLite(ctx, db, snap)
	if err != nil {
		return nil, err
	}
	sonarrEpByID, err := loadBazarrEpisodesMapSQLite(ctx, db)
	if err != nil {
		return nil, err
	}
	if err := loadBazarrBlocklistSQLite(ctx, db, snap, radarrByID, sonarrSeriesByID, sonarrEpByID); err != nil {
		return nil, err
	}
	if includeHistory {
		if err := loadBazarrHistorySQLite(ctx, db, snap, radarrByID, sonarrSeriesByID, sonarrEpByID); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

func applyBazarrYAML(snap *Snapshot, yamlBytes []byte) error {
	var cfg bazarrYAMLConfig
	if err := yaml.Unmarshal(yamlBytes, &cfg); err != nil {
		return fmt.Errorf("parse bazarr config.yaml: %w", err)
	}

	settings := &BazarrSettings{
		MinScoreMovie:          cfg.General.MinimumScoreMovie,
		MinScoreEpisode:        cfg.General.MinimumScore,
		UTF8Encode:             cfg.General.UTF8Encode,
		UseEmbeddedSubtitles:   cfg.General.UseEmbeddedSubs,
		SingleLanguageNoSuffix: cfg.General.SingleLanguage,
	}
	if strings.Contains(strings.ToLower(cfg.General.SubzeroMods), "remove_hi") {
		v := true
		settings.StripHearingImpaired = &v
	}
	if cfg.General.MovieDefaultEnabled != nil && *cfg.General.MovieDefaultEnabled {
		if pid, ok := parseFlexInt64(cfg.General.MovieDefaultProfile); ok && pid > 0 {
			settings.DefaultMovieProfile = &pid
		}
	}
	if cfg.General.SerieDefaultEnabled != nil && *cfg.General.SerieDefaultEnabled {
		if pid, ok := parseFlexInt64(cfg.General.SerieDefaultProfile); ok && pid > 0 {
			settings.DefaultSeriesProfile = &pid
		}
	}
	snap.Settings = settings

	// Build provider list from general.enabled_providers + opensubtitlescom config.
	enabledLower := make([]string, 0, len(cfg.General.EnabledProviders))
	for _, raw := range cfg.General.EnabledProviders {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p != "" && !slices.Contains(enabledLower, p) {
			enabledLower = append(enabledLower, p)
		}
	}

	supportedKinds := []subtitle.ProviderKind{
		subtitle.ProviderKindOpenSubtitles,
		subtitle.ProviderKindGestdown,
		subtitle.ProviderKindTVSubtitles,
	}

	for _, p := range enabledLower {
		if !subtitle.ProviderKind(p).Valid() {
			snap.SkippedProviders = append(snap.SkippedProviders, SkippedProvider{
				Kind:           "subtitle_provider",
				Name:           p,
				Implementation: p,
				Reason:         "provider not yet supported in Telecine (supported: opensubtitlescom, gestdown, tvsubtitles)",
			})
		}
	}

	priority := 1
	for _, kind := range supportedKinds {
		isEnabled := slices.Contains(enabledLower, string(kind))
		var rawSettings json.RawMessage
		switch kind {
		case subtitle.ProviderKindOpenSubtitles:
			useHash := true
			if cfg.OpenSubtitlesCom.UseHash != nil {
				useHash = *cfg.OpenSubtitlesCom.UseHash
			}
			incAI := cfg.OpenSubtitlesCom.IncludeAITranslated != nil && *cfg.OpenSubtitlesCom.IncludeAITranslated
			incMachine := cfg.OpenSubtitlesCom.IncludeMachineTranslated != nil && *cfg.OpenSubtitlesCom.IncludeMachineTranslated
			osCfg := subtitle.OpenSubtitlesSettings{
				APIKey:                   strings.TrimSpace(cfg.OpenSubtitlesCom.APIKey),
				Username:                 strings.TrimSpace(cfg.OpenSubtitlesCom.Username),
				Password:                 cfg.OpenSubtitlesCom.Password,
				UseHash:                  useHash,
				IncludeAITranslated:      incAI,
				IncludeMachineTranslated: incMachine,
			}
			rawSettings, _ = json.Marshal(osCfg)
			if isEnabled && osCfg.APIKey == "" {
				snap.MaskedSecretFields = append(snap.MaskedSecretFields, MaskedCredentialProvider{
					Kind:           "subtitle_provider",
					Name:           "OpenSubtitles.com",
					Implementation: "opensubtitlescom",
					MaskedFields:   []string{"apiKey"},
				})
				snap.Warnings = append(snap.Warnings, "OpenSubtitles.com username/password were imported, but Bazarr does not store an OpenSubtitles API key in config.yaml; add your free API key under Settings -> Subtitles.")
			}
		case subtitle.ProviderKindGestdown:
			rawSettings = json.RawMessage(`{}`)
		case subtitle.ProviderKindTVSubtitles:
			rawSettings = json.RawMessage(`{}`)
		}

		snap.Providers = append(snap.Providers, BazarrProvider{
			Kind:     kind,
			Enabled:  isEnabled,
			Priority: priority,
			Settings: rawSettings,
		})
		priority++
	}
	return nil
}

func tableExists(ctx context.Context, db *sql.DB, tableName string) bool {
	var name string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tableName).Scan(&name)
	return err == nil && name != ""
}

func loadBazarrProfilesSQLite(ctx context.Context, db *sql.DB, snap *Snapshot) error {
	if !tableExists(ctx, db, "table_languages_profiles") {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT profileId, name, cutoff, items, mustContain, mustNotContain FROM table_languages_profiles ORDER BY profileId`)
	if err != nil {
		return fmt.Errorf("query table_languages_profiles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			profileID      int64
			name           sql.NullString
			cutoff         sql.NullInt64
			itemsJSON      sql.NullString
			mustContain    sql.NullString
			mustNotContain sql.NullString
		)
		if err := rows.Scan(&profileID, &name, &cutoff, &itemsJSON, &mustContain, &mustNotContain); err != nil {
			return fmt.Errorf("scan bazarr language profile: %w", err)
		}
		var cutoffPtr *int64
		if cutoff.Valid {
			v := cutoff.Int64
			cutoffPtr = &v
		}
		items, cutoffCode2 := parseBazarrProfileItems(itemsJSON.String, cutoffPtr)
		if len(items) == 0 {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("Skipped Bazarr language profile %q (no recognized languages)", name.String))
			continue
		}
		snap.Profiles = append(snap.Profiles, BazarrProfile{
			BazarrID:       profileID,
			Name:           strings.TrimSpace(name.String),
			Items:          items,
			CutoffCode2:    cutoffCode2,
			MustContain:    parsePythonOrJSONStringList(mustContain.String),
			MustNotContain: parsePythonOrJSONStringList(mustNotContain.String),
		})
	}
	return rows.Err()
}

type bazarrMovieRef struct {
	TMDBID int64
	IMDbID string
	Title  string
}

func loadBazarrMoviesSQLite(ctx context.Context, db *sql.DB, snap *Snapshot) (map[int64]bazarrMovieRef, error) {
	refs := make(map[int64]bazarrMovieRef)
	if !tableExists(ctx, db, "table_movies") {
		return refs, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT radarrId, tmdbId, imdbId, title, profileId FROM table_movies`)
	if err != nil {
		return refs, fmt.Errorf("query table_movies: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			radarrID  int64
			tmdbRaw   sql.NullString
			imdbID    sql.NullString
			title     sql.NullString
			profileID sql.NullInt64
		)
		if err := rows.Scan(&radarrID, &tmdbRaw, &imdbID, &title, &profileID); err != nil {
			return refs, fmt.Errorf("scan bazarr movie: %w", err)
		}
		tmdbID, _ := strconv.ParseInt(strings.TrimSpace(tmdbRaw.String), 10, 64)
		ref := bazarrMovieRef{
			TMDBID: tmdbID,
			IMDbID: strings.TrimSpace(imdbID.String),
			Title:  strings.TrimSpace(title.String),
		}
		refs[radarrID] = ref
		if profileID.Valid && profileID.Int64 > 0 {
			snap.MovieAssignments = append(snap.MovieAssignments, BazarrMovieAssignment{
				TMDBID:          ref.TMDBID,
				IMDbID:          ref.IMDbID,
				Title:           ref.Title,
				BazarrProfileID: profileID.Int64,
			})
		}
	}
	return refs, rows.Err()
}

type bazarrSeriesRef struct {
	TVDBID int64
	IMDbID string
	Title  string
}

func loadBazarrShowsSQLite(ctx context.Context, db *sql.DB, snap *Snapshot) (map[int64]bazarrSeriesRef, error) {
	refs := make(map[int64]bazarrSeriesRef)
	if !tableExists(ctx, db, "table_shows") {
		return refs, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT sonarrSeriesId, tvdbId, imdbId, title, profileId FROM table_shows`)
	if err != nil {
		return refs, fmt.Errorf("query table_shows: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			seriesID  int64
			tvdbID    sql.NullInt64
			imdbID    sql.NullString
			title     sql.NullString
			profileID sql.NullInt64
		)
		if err := rows.Scan(&seriesID, &tvdbID, &imdbID, &title, &profileID); err != nil {
			return refs, fmt.Errorf("scan bazarr show: %w", err)
		}
		ref := bazarrSeriesRef{
			TVDBID: tvdbID.Int64,
			IMDbID: strings.TrimSpace(imdbID.String),
			Title:  strings.TrimSpace(title.String),
		}
		refs[seriesID] = ref
		if profileID.Valid && profileID.Int64 > 0 {
			snap.SeriesAssignments = append(snap.SeriesAssignments, BazarrSeriesAssignment{
				TVDBID:          ref.TVDBID,
				IMDbID:          ref.IMDbID,
				Title:           ref.Title,
				BazarrProfileID: profileID.Int64,
			})
		}
	}
	return refs, rows.Err()
}

type bazarrEpisodeRef struct {
	SonarrSeriesID int64
	Season         int
	Episode        int
}

func loadBazarrEpisodesMapSQLite(ctx context.Context, db *sql.DB) (map[int64]bazarrEpisodeRef, error) {
	refs := make(map[int64]bazarrEpisodeRef)
	if !tableExists(ctx, db, "table_episodes") {
		return refs, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT sonarrEpisodeId, sonarrSeriesId, season, episode FROM table_episodes`)
	if err != nil {
		return refs, fmt.Errorf("query table_episodes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var epID, seriesID int64
		var season, episode int
		if err := rows.Scan(&epID, &seriesID, &season, &episode); err != nil {
			return refs, fmt.Errorf("scan bazarr episode: %w", err)
		}
		refs[epID] = bazarrEpisodeRef{SonarrSeriesID: seriesID, Season: season, Episode: episode}
	}
	return refs, rows.Err()
}

func loadBazarrBlocklistSQLite(
	ctx context.Context,
	db *sql.DB,
	snap *Snapshot,
	movies map[int64]bazarrMovieRef,
	shows map[int64]bazarrSeriesRef,
	episodes map[int64]bazarrEpisodeRef,
) error {
	if tableExists(ctx, db, "table_blacklist_movie") {
		rows, err := db.QueryContext(ctx, `SELECT radarr_id, provider, subs_id, language, timestamp FROM table_blacklist_movie`)
		if err != nil {
			return fmt.Errorf("query table_blacklist_movie: %w", err)
		}
		for rows.Next() {
			var radarrID sql.NullInt64
			var provider, subsID, lang, ts sql.NullString
			if err := rows.Scan(&radarrID, &provider, &subsID, &lang, &ts); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan bazarr movie blocklist: %w", err)
			}
			mRef, ok := movies[radarrID.Int64]
			if !ok {
				continue
			}
			code2, _, _ := parseBazarrLangTag(lang.String)
			if code2 == "" {
				code2 = strings.TrimSpace(lang.String)
			}
			snap.Blocklist = append(snap.Blocklist, BazarrBlocklistEntry{
				MediaType:     "movie",
				TMDBID:        mRef.TMDBID,
				IMDbID:        mRef.IMDbID,
				Provider:      strings.TrimSpace(provider.String),
				ProviderSubID: strings.TrimSpace(subsID.String),
				Language:      code2,
				Timestamp:     parseBazarrTimestamp(ts.String),
			})
		}
		_ = rows.Close()
	}

	if tableExists(ctx, db, "table_blacklist") {
		rows, err := db.QueryContext(ctx, `SELECT sonarr_series_id, sonarr_episode_id, provider, subs_id, language, timestamp FROM table_blacklist`)
		if err != nil {
			return fmt.Errorf("query table_blacklist: %w", err)
		}
		for rows.Next() {
			var seriesID, epID sql.NullInt64
			var provider, subsID, lang, ts sql.NullString
			if err := rows.Scan(&seriesID, &epID, &provider, &subsID, &lang, &ts); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan bazarr episode blocklist: %w", err)
			}
			sRef, okS := shows[seriesID.Int64]
			eRef, okE := episodes[epID.Int64]
			if !okS || !okE {
				continue
			}
			code2, _, _ := parseBazarrLangTag(lang.String)
			if code2 == "" {
				code2 = strings.TrimSpace(lang.String)
			}
			snap.Blocklist = append(snap.Blocklist, BazarrBlocklistEntry{
				MediaType:     "series",
				TVDBID:        sRef.TVDBID,
				IMDbID:        sRef.IMDbID,
				SeasonNumber:  eRef.Season,
				EpisodeNumber: eRef.Episode,
				Provider:      strings.TrimSpace(provider.String),
				ProviderSubID: strings.TrimSpace(subsID.String),
				Language:      code2,
				Timestamp:     parseBazarrTimestamp(ts.String),
			})
		}
		_ = rows.Close()
	}
	return nil
}

func loadBazarrHistorySQLite(
	ctx context.Context,
	db *sql.DB,
	snap *Snapshot,
	movies map[int64]bazarrMovieRef,
	shows map[int64]bazarrSeriesRef,
	episodes map[int64]bazarrEpisodeRef,
) error {
	if tableExists(ctx, db, "table_history_movie") {
		rows, err := db.QueryContext(ctx, `SELECT radarrId, action, provider, language, score, subtitles_path, description, timestamp FROM table_history_movie ORDER BY id DESC LIMIT 2000`)
		if err != nil {
			return fmt.Errorf("query table_history_movie: %w", err)
		}
		for rows.Next() {
			var radarrID sql.NullInt64
			var action sql.NullInt64
			var score sql.NullFloat64
			var provider, lang, subPath, desc, ts sql.NullString
			if err := rows.Scan(&radarrID, &action, &provider, &lang, &score, &subPath, &desc, &ts); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan bazarr movie history: %w", err)
			}
			mRef := movies[radarrID.Int64]
			code2, forced, hi := parseBazarrLangTag(lang.String)
			if code2 == "" {
				code2 = strings.TrimSpace(lang.String)
			}
			snap.History = append(snap.History, BazarrHistoryEntry{
				MediaType:    "movie",
				TMDBID:       mRef.TMDBID,
				IMDbID:       mRef.IMDbID,
				Action:       mapBazarrAction(int(action.Int64)),
				Provider:     strings.TrimSpace(provider.String),
				Language:     code2,
				Forced:       forced,
				HI:           hi,
				Score:        score.Float64,
				SubtitlePath: strings.TrimSpace(subPath.String),
				Description:  strings.TrimSpace(desc.String),
				Timestamp:    parseBazarrTimestamp(ts.String),
			})
		}
		_ = rows.Close()
	}

	if tableExists(ctx, db, "table_history") {
		rows, err := db.QueryContext(ctx, `SELECT sonarrSeriesId, sonarrEpisodeId, action, provider, language, score, subtitles_path, description, timestamp FROM table_history ORDER BY id DESC LIMIT 2000`)
		if err != nil {
			return fmt.Errorf("query table_history: %w", err)
		}
		for rows.Next() {
			var seriesID, epID, action sql.NullInt64
			var score sql.NullFloat64
			var provider, lang, subPath, desc, ts sql.NullString
			if err := rows.Scan(&seriesID, &epID, &action, &provider, &lang, &score, &subPath, &desc, &ts); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan bazarr episode history: %w", err)
			}
			sRef := shows[seriesID.Int64]
			eRef := episodes[epID.Int64]
			code2, forced, hi := parseBazarrLangTag(lang.String)
			if code2 == "" {
				code2 = strings.TrimSpace(lang.String)
			}
			snap.History = append(snap.History, BazarrHistoryEntry{
				MediaType:     "series",
				TVDBID:        sRef.TVDBID,
				IMDbID:        sRef.IMDbID,
				SeasonNumber:  eRef.Season,
				EpisodeNumber: eRef.Episode,
				Action:        mapBazarrAction(int(action.Int64)),
				Provider:      strings.TrimSpace(provider.String),
				Language:      code2,
				Forced:        forced,
				HI:            hi,
				Score:         score.Float64,
				SubtitlePath:  strings.TrimSpace(subPath.String),
				Description:   strings.TrimSpace(desc.String),
				Timestamp:     parseBazarrTimestamp(ts.String),
			})
		}
		_ = rows.Close()
	}
	return nil
}

func buildReadOnlySQLiteDSN(absPath string) string {
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(ON)")
	q.Add("_pragma", "busy_timeout(5000)")
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: q.Encode(),
	}
	return u.String()
}
