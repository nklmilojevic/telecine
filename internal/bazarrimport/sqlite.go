package bazarrimport

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/subtitle"
	"gopkg.in/yaml.v3"
	sqlite "modernc.org/sqlite"
)

const (
	maxBazarrDBBytes   int64 = 256 << 20 // 256 MiB
	maxBazarrYAMLBytes int64 = 4 << 20   // 4 MiB
)

// bazarrModList decodes Bazarr's subzero_mods whether it is a comma-separated string (config.yaml)
// or a sequence of strings (Bazarr v1.6.2 live API /api/system/settings).
type bazarrModList struct {
	Present bool
	Mods    []string
}

func (m *bazarrModList) UnmarshalYAML(node *yaml.Node) error {
	m.Present = true
	switch node.Kind {
	case yaml.ScalarNode:
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		if strings.TrimSpace(s) == "" {
			m.Mods = []string{}
			return nil
		}
		parts := strings.Split(s, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				out = append(out, t)
			}
		}
		m.Mods = out
		return nil
	case yaml.SequenceNode:
		var arr []string
		if err := node.Decode(&arr); err != nil {
			return err
		}
		m.Mods = trimNonEmpty(arr)
		return nil
	case 0:
		m.Mods = []string{}
		return nil
	default:
		return fmt.Errorf("unexpected YAML kind for subzero_mods: %d", node.Kind)
	}
}

func (m bazarrModList) hasMod(name string) bool {
	want := strings.ToLower(strings.TrimSpace(name))
	for _, mod := range m.Mods {
		token := strings.ToLower(strings.TrimSpace(mod))
		if base, _, hasArgs := strings.Cut(token, "("); hasArgs {
			token = strings.TrimSpace(base)
		}
		if token == want {
			return true
		}
	}
	return false
}

type bazarrYAMLGeneral struct {
	EnabledProviders    *[]string     `yaml:"enabled_providers"`
	MinimumScore        *int          `yaml:"minimum_score"`
	MinimumScoreMovie   *int          `yaml:"minimum_score_movie"`
	UTF8Encode          *bool         `yaml:"utf8_encode"`
	UseEmbeddedSubs     *bool         `yaml:"use_embedded_subs"`
	SingleLanguage      *bool         `yaml:"single_language"`
	SubzeroMods         bazarrModList `yaml:"subzero_mods"`
	MovieDefaultEnabled *bool         `yaml:"movie_default_enabled"`
	MovieDefaultProfile any           `yaml:"movie_default_profile"`
	SerieDefaultEnabled *bool         `yaml:"serie_default_enabled"`
	SerieDefaultProfile any           `yaml:"serie_default_profile"`
}

type bazarrYAMLOpenSubtitles struct {
	APIKey                   string `yaml:"apikey"`
	Username                 string `yaml:"username"`
	Password                 string `yaml:"password"`
	UseHash                  *bool  `yaml:"use_hash"`
	IncludeAITranslated      *bool  `yaml:"include_ai_translated"`
	IncludeMachineTranslated *bool  `yaml:"include_machine_translated"`
}

type bazarrYAMLConfig struct {
	General          *bazarrYAMLGeneral       `yaml:"general"`
	OpenSubtitlesCom *bazarrYAMLOpenSubtitles `yaml:"opensubtitlescom"`
}

func extractFromBackupZip(ctx context.Context, zipPath string, includeHistory bool, sourceLoc *time.Location) (*Snapshot, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("%w: open bazarr backup zip: %w", ErrInvalidInput, err)
	}
	defer func() { _ = zr.Close() }()

	// Preflight the archive directory before extracting any bytes so duplicate entries
	// are rejected deterministically and total decompression work is strictly bounded.
	var (
		exactDBEntry *zip.File
		otherDBEntry *zip.File
		exactDBCount int
		otherDBCount int
		yamlEntry    *zip.File
		yamlCount    int
	)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		cleanName := filepath.Clean(f.Name)
		if strings.HasPrefix(cleanName, "..") || filepath.IsAbs(cleanName) || strings.Contains(cleanName, string(filepath.Separator)+"..") {
			return nil, fmt.Errorf("%w: unsafe path in bazarr backup zip: %q", ErrInvalidInput, f.Name)
		}
		baseLower := strings.ToLower(filepath.Base(cleanName))
		switch {
		case baseLower == "bazarr.db":
			exactDBCount++
			if exactDBCount > 1 {
				return nil, fmt.Errorf("%w: bazarr backup zip contains duplicate bazarr.db entries", ErrInvalidInput)
			}
			exactDBEntry = f
		case strings.HasSuffix(baseLower, ".db"):
			otherDBCount++
			if otherDBCount == 1 {
				otherDBEntry = f
			}
		case baseLower == "config.yaml" || baseLower == "config.yml":
			yamlCount++
			if yamlCount > 1 {
				return nil, fmt.Errorf("%w: bazarr backup zip contains duplicate config.yaml entries", ErrInvalidInput)
			}
			yamlEntry = f
		}
	}

	selectedDB := exactDBEntry
	if selectedDB == nil {
		if otherDBCount > 1 {
			return nil, fmt.Errorf("%w: bazarr backup zip contains multiple ambiguous .db files", ErrInvalidInput)
		}
		selectedDB = otherDBEntry
	}

	if selectedDB == nil && yamlEntry == nil {
		return nil, fmt.Errorf("%w: bazarr backup zip contains neither bazarr.db nor config.yaml", ErrInvalidInput)
	}

	tmpDir, err := os.MkdirTemp("", "telecine-bazarr-import-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir for bazarr backup: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var dbPath string
	if selectedDB != nil {
		dest := filepath.Join(tmpDir, "bazarr.db")
		if err := extractZipEntryToFile(selectedDB, dest, maxBazarrDBBytes); err != nil {
			return nil, fmt.Errorf("extract %s: %w", selectedDB.Name, err)
		}
		dbPath = dest
	}

	var yamlBytes []byte
	if yamlEntry != nil {
		data, err := readZipEntryBytes(yamlEntry, maxBazarrYAMLBytes)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", yamlEntry.Name, err)
		}
		yamlBytes = data
	}

	snap, err := extractFromSQLiteAndYAML(ctx, dbPath, yamlBytes, includeHistory, sourceLoc)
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
		return fmt.Errorf("%w: entry exceeds safety limit of %d bytes", ErrInvalidInput, limit)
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
		return nil, fmt.Errorf("%w: entry exceeds safety limit of %d bytes", ErrInvalidInput, limit)
	}
	return data, nil
}

var recognizedBazarrTables = []string{
	"table_languages_profiles",
	"table_movies",
	"table_shows",
	"table_episodes",
	"table_history",
	"table_history_movie",
	"table_blacklist",
	"table_blacklist_movie",
}

func extractFromSQLiteAndYAML(ctx context.Context, dbPath string, yamlBytes []byte, includeHistory bool, sourceLoc *time.Location) (*Snapshot, error) {
	snap := &Snapshot{
		Source:             "sqlite",
		SkippedProviders:   []SkippedProvider{},
		MaskedSecretFields: []MaskedCredentialProvider{},
		Warnings:           []string{},
	}

	hasRecognizedYAML := false
	if len(yamlBytes) > 0 {
		recognized, err := applyBazarrYAML(snap, yamlBytes)
		if err != nil {
			return nil, err
		}
		hasRecognizedYAML = recognized
	}

	if strings.TrimSpace(dbPath) == "" {
		if !hasRecognizedYAML {
			return nil, fmt.Errorf("%w: config.yaml contains no recognized Bazarr settings", ErrInvalidInput)
		}
		return snap, nil
	}

	absDB, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve bazarr db path: %w", err)
	}
	dsn := buildReadOnlySQLiteDSN(absDB)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, classifySourceSQLiteErr("open bazarr sqlite", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(ctx); err != nil {
		return nil, classifySourceSQLiteErr("ping bazarr sqlite", err)
	}

	hasBazarrTable := false
	for _, tbl := range recognizedBazarrTables {
		exists, err := tableExists(ctx, db, tbl)
		if err != nil {
			return nil, classifySourceSQLiteErr("inspect bazarr database schema", err)
		}
		if exists {
			hasBazarrTable = true
			break
		}
	}
	if !hasBazarrTable {
		return nil, fmt.Errorf("%w: SQLite file does not contain any recognized Bazarr tables", ErrInvalidInput)
	}

	if err := loadBazarrProfilesSQLite(ctx, db, snap); err != nil {
		return nil, classifySourceSQLiteErr("load bazarr profiles", err)
	}
	radarrByID, err := loadBazarrMoviesSQLite(ctx, db, snap)
	if err != nil {
		return nil, classifySourceSQLiteErr("load bazarr movies", err)
	}
	sonarrSeriesByID, err := loadBazarrShowsSQLite(ctx, db, snap)
	if err != nil {
		return nil, classifySourceSQLiteErr("load bazarr shows", err)
	}
	sonarrEpByID, err := loadBazarrEpisodesMapSQLite(ctx, db)
	if err != nil {
		return nil, classifySourceSQLiteErr("load bazarr episodes", err)
	}
	naiveCount := 0
	if err := loadBazarrBlocklistSQLite(ctx, db, snap, radarrByID, sonarrSeriesByID, sonarrEpByID, sourceLoc, &naiveCount); err != nil {
		return nil, classifySourceSQLiteErr("load bazarr blocklist", err)
	}
	if includeHistory {
		if err := loadBazarrHistorySQLite(ctx, db, snap, radarrByID, sonarrSeriesByID, sonarrEpByID, sourceLoc, &naiveCount); err != nil {
			return nil, classifySourceSQLiteErr("load bazarr history", err)
		}
	}
	if sourceLoc == nil && naiveCount > 0 {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("Parsed %d naive Bazarr history/blocklist timestamp(s) as UTC because no source timezone was specified (pass --source-timezone if Bazarr ran in a non-UTC timezone).", naiveCount))
	}
	return snap, nil
}

// classifySourceSQLiteErr wraps SQLite not-a-database (26) and corrupt-database (11)
// errors as ErrInvalidInput so invalid uploaded databases return HTTP 400 while genuine
// I/O failures remain internal errors.
func classifySourceSQLiteErr(op string, err error) error {
	if err == nil {
		return nil
	}
	var sqlErr *sqlite.Error
	if errors.As(err, &sqlErr) {
		primaryCode := sqlErr.Code() & 0xff
		if primaryCode == 26 || primaryCode == 11 { // SQLITE_NOTADB, SQLITE_CORRUPT
			return fmt.Errorf("%w: %s: %w", ErrInvalidInput, op, err)
		}
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "file is not a database") || strings.Contains(lower, "database disk image is malformed") {
		return fmt.Errorf("%w: %s: %w", ErrInvalidInput, op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// applyBazarrYAML decodes Bazarr YAML config into snap, returning true if any recognized Bazarr section
// or setting was present. Absent enabled_providers never disables existing Telecine providers.
func applyBazarrYAML(snap *Snapshot, yamlBytes []byte) (bool, error) {
	var cfg bazarrYAMLConfig
	if err := yaml.Unmarshal(yamlBytes, &cfg); err != nil {
		return false, fmt.Errorf("%w: parse bazarr config.yaml: %w", ErrInvalidInput, err)
	}

	if cfg.General == nil && cfg.OpenSubtitlesCom == nil {
		return false, nil
	}

	recognized := false
	if cfg.General != nil {
		g := cfg.General
		settings := &BazarrSettings{
			MinScoreMovie:          g.MinimumScoreMovie,
			MinScoreEpisode:        g.MinimumScore,
			UTF8Encode:             g.UTF8Encode,
			UseEmbeddedSubtitles:   g.UseEmbeddedSubs,
			SingleLanguageNoSuffix: g.SingleLanguage,
		}
		if g.SubzeroMods.Present {
			hasHI := g.SubzeroMods.hasMod("remove_hi")
			settings.StripHearingImpaired = &hasHI
		}
		if g.MovieDefaultEnabled != nil {
			if !*g.MovieDefaultEnabled {
				settings.DefaultMovieProfileSet = true
				settings.DefaultMovieProfile = 0
			} else if pid, ok := parseFlexInt64(g.MovieDefaultProfile); ok && pid > 0 {
				settings.DefaultMovieProfileSet = true
				settings.DefaultMovieProfile = pid
			} else {
				recognized = true
				snap.Warnings = append(snap.Warnings, "Bazarr movie_default_enabled is true but movie_default_profile is missing or invalid; kept existing Telecine default movie subtitle profile")
			}
		}
		if g.SerieDefaultEnabled != nil {
			if !*g.SerieDefaultEnabled {
				settings.DefaultSeriesProfileSet = true
				settings.DefaultSeriesProfile = 0
			} else if pid, ok := parseFlexInt64(g.SerieDefaultProfile); ok && pid > 0 {
				settings.DefaultSeriesProfileSet = true
				settings.DefaultSeriesProfile = pid
			} else {
				recognized = true
				snap.Warnings = append(snap.Warnings, "Bazarr serie_default_enabled is true but serie_default_profile is missing or invalid; kept existing Telecine default series subtitle profile")
			}
		}
		if hasAnySettingValue(settings) {
			snap.Settings = settings
			recognized = true
		}

		// Only synthesize provider enable/disable rows when general.enabled_providers is explicitly present.
		if g.EnabledProviders != nil {
			recognized = true
			enabledLower := make([]string, 0, len(*g.EnabledProviders))
			for _, raw := range *g.EnabledProviders {
				p := strings.ToLower(strings.TrimSpace(raw))
				if p != "" && !slices.Contains(enabledLower, p) {
					enabledLower = append(enabledLower, p)
				}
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

			supportedKinds := []subtitle.ProviderKind{
				subtitle.ProviderKindOpenSubtitles,
				subtitle.ProviderKindGestdown,
				subtitle.ProviderKindTVSubtitles,
			}
			priority := 1
			for _, kind := range supportedKinds {
				isEnabled := slices.Contains(enabledLower, string(kind))
				var patch *OpenSubtitlesPatch
				if kind == subtitle.ProviderKindOpenSubtitles && cfg.OpenSubtitlesCom != nil {
					patch = buildOpenSubtitlesPatch(cfg.OpenSubtitlesCom)
				}
				snap.Providers = append(snap.Providers, BazarrProvider{
					Kind:               kind,
					Enabled:            isEnabled,
					Priority:           priority,
					OpenSubtitlesPatch: patch,
				})
				priority++
			}
		}
	}

	if cfg.OpenSubtitlesCom != nil {
		recognized = true
		// If opensubtitlescom section is present without general.enabled_providers, update only
		// OpenSubtitles settings while preserving its current enabled state during applySnapshot.
		if cfg.General == nil || cfg.General.EnabledProviders == nil {
			patch := buildOpenSubtitlesPatch(cfg.OpenSubtitlesCom)
			if patch.APIKey != "" || patch.Username != "" || patch.Password != "" ||
				patch.UseHash != nil || patch.IncludeAITranslated != nil || patch.IncludeMachineTranslated != nil {
				snap.Providers = append(snap.Providers, BazarrProvider{
					Kind:               subtitle.ProviderKindOpenSubtitles,
					Enabled:            false, // sentinel ignored when Priority == 0
					Priority:           0,     // 0 means preserve existing enabled/priority
					OpenSubtitlesPatch: patch,
				})
			}
		}
	}

	return recognized, nil
}

func buildOpenSubtitlesPatch(osCfg *bazarrYAMLOpenSubtitles) *OpenSubtitlesPatch {
	return &OpenSubtitlesPatch{
		APIKey:                   strings.TrimSpace(osCfg.APIKey),
		Username:                 strings.TrimSpace(osCfg.Username),
		Password:                 osCfg.Password,
		UseHash:                  osCfg.UseHash,
		IncludeAITranslated:      osCfg.IncludeAITranslated,
		IncludeMachineTranslated: osCfg.IncludeMachineTranslated,
	}
}

func hasAnySettingValue(s *BazarrSettings) bool {
	if s == nil {
		return false
	}
	return s.MinScoreMovie != nil ||
		s.MinScoreEpisode != nil ||
		s.UTF8Encode != nil ||
		s.StripHearingImpaired != nil ||
		s.UseEmbeddedSubtitles != nil ||
		s.SingleLanguageNoSuffix != nil ||
		s.DefaultMovieProfileSet ||
		s.DefaultSeriesProfileSet
}

func tableExists(ctx context.Context, db *sql.DB, tableName string) (bool, error) {
	var name string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tableName).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return name != "", nil
}

func tableHasColumn(ctx context.Context, db *sql.DB, tableName, colName string) (bool, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%q)`, tableName))
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			dfltValue  sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &primaryKey); err != nil {
			return false, err
		}
		if strings.EqualFold(name, colName) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func loadBazarrProfilesSQLite(ctx context.Context, db *sql.DB, snap *Snapshot) error {
	exists, err := tableExists(ctx, db, "table_languages_profiles")
	if err != nil {
		return fmt.Errorf("check table_languages_profiles: %w", err)
	}
	if !exists {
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
		items, cutoffCode2, itemWarnings := parseBazarrProfileItems(name.String, itemsJSON.String, cutoffPtr)
		snap.Warnings = append(snap.Warnings, itemWarnings...)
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
	exists, err := tableExists(ctx, db, "table_movies")
	if err != nil {
		return refs, fmt.Errorf("check table_movies: %w", err)
	}
	if !exists {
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
	exists, err := tableExists(ctx, db, "table_shows")
	if err != nil {
		return refs, fmt.Errorf("check table_shows: %w", err)
	}
	if !exists {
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
	exists, err := tableExists(ctx, db, "table_episodes")
	if err != nil {
		return refs, fmt.Errorf("check table_episodes: %w", err)
	}
	if !exists {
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
	sourceLoc *time.Location,
	naiveCount *int,
) error {
	hasMovieBL, err := tableExists(ctx, db, "table_blacklist_movie")
	if err != nil {
		return fmt.Errorf("check table_blacklist_movie: %w", err)
	}
	if hasMovieBL {
		rows, err := db.QueryContext(ctx, `SELECT radarr_id, provider, subs_id, language, CAST(timestamp AS TEXT) FROM table_blacklist_movie`)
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
			parsedTS, validTS, wasNaive := parseBazarrTimestampInLocation(ts.String, sourceLoc)
			if wasNaive && naiveCount != nil {
				*naiveCount++
			}
			if !validTS && strings.TrimSpace(ts.String) != "" {
				snap.Warnings = append(snap.Warnings, fmt.Sprintf("Unrecognized timestamp %q on movie blocklist entry %s; stored with zero timestamp", ts.String, subsID.String))
			}
			snap.Blocklist = append(snap.Blocklist, BazarrBlocklistEntry{
				MediaType:     "movie",
				TMDBID:        mRef.TMDBID,
				IMDbID:        mRef.IMDbID,
				Provider:      strings.TrimSpace(provider.String),
				ProviderSubID: strings.TrimSpace(subsID.String),
				Language:      code2,
				Timestamp:     parsedTS,
			})
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			return fmt.Errorf("iterate table_blacklist_movie: %w", rowErr)
		}
	}

	hasEpBL, err := tableExists(ctx, db, "table_blacklist")
	if err != nil {
		return fmt.Errorf("check table_blacklist: %w", err)
	}
	if hasEpBL {
		rows, err := db.QueryContext(ctx, `SELECT sonarr_series_id, sonarr_episode_id, provider, subs_id, language, CAST(timestamp AS TEXT) FROM table_blacklist`)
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
			parsedTS, validTS, wasNaive := parseBazarrTimestampInLocation(ts.String, sourceLoc)
			if wasNaive && naiveCount != nil {
				*naiveCount++
			}
			if !validTS && strings.TrimSpace(ts.String) != "" {
				snap.Warnings = append(snap.Warnings, fmt.Sprintf("Unrecognized timestamp %q on episode blocklist entry %s; stored with zero timestamp", ts.String, subsID.String))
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
				Timestamp:     parsedTS,
			})
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			return fmt.Errorf("iterate table_blacklist: %w", rowErr)
		}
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
	sourceLoc *time.Location,
	naiveCount *int,
) error {
	hasMovieHist, err := tableExists(ctx, db, "table_history_movie")
	if err != nil {
		return fmt.Errorf("check table_history_movie: %w", err)
	}
	if hasMovieHist {
		hasScoreOutOf, err := tableHasColumn(ctx, db, "table_history_movie", "score_out_of")
		if err != nil {
			return fmt.Errorf("inspect table_history_movie columns: %w", err)
		}
		query := `SELECT radarrId, action, provider, language, score, NULL, subtitles_path, description, CAST(timestamp AS TEXT) FROM table_history_movie ORDER BY id ASC`
		if hasScoreOutOf {
			query = `SELECT radarrId, action, provider, language, score, score_out_of, subtitles_path, description, CAST(timestamp AS TEXT) FROM table_history_movie ORDER BY id ASC`
		}
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("query table_history_movie: %w", err)
		}
		for rows.Next() {
			var radarrID, action sql.NullInt64
			var score, scoreOutOf sql.NullFloat64
			var provider, lang, subPath, desc, ts sql.NullString
			if err := rows.Scan(&radarrID, &action, &provider, &lang, &score, &scoreOutOf, &subPath, &desc, &ts); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan bazarr movie history: %w", err)
			}
			mRef := movies[radarrID.Int64]
			code2, forced, hi := parseBazarrLangTag(lang.String)
			if code2 == "" {
				code2 = strings.TrimSpace(lang.String)
			}
			parsedTS, validTS, wasNaive := parseBazarrTimestampInLocation(ts.String, sourceLoc)
			if wasNaive && naiveCount != nil {
				*naiveCount++
			}
			if !validTS && strings.TrimSpace(ts.String) != "" {
				snap.Warnings = append(snap.Warnings, fmt.Sprintf("Unrecognized timestamp %q on movie history entry; stored with zero timestamp", ts.String))
			}
			sourceRef := ""
			if radarrID.Valid && radarrID.Int64 > 0 {
				sourceRef = fmt.Sprintf("radarr:%d", radarrID.Int64)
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
				Score:        normalizeBazarrHistoryScore(score, scoreOutOf, 120),
				SubtitlePath: strings.TrimSpace(subPath.String),
				Description:  strings.TrimSpace(desc.String),
				Timestamp:    parsedTS,
				SourceRef:    sourceRef,
			})
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			return fmt.Errorf("iterate table_history_movie: %w", rowErr)
		}
	}

	hasEpHist, err := tableExists(ctx, db, "table_history")
	if err != nil {
		return fmt.Errorf("check table_history: %w", err)
	}
	if hasEpHist {
		hasScoreOutOf, err := tableHasColumn(ctx, db, "table_history", "score_out_of")
		if err != nil {
			return fmt.Errorf("inspect table_history columns: %w", err)
		}
		query := `SELECT sonarrSeriesId, sonarrEpisodeId, action, provider, language, score, NULL, subtitles_path, description, CAST(timestamp AS TEXT) FROM table_history ORDER BY id ASC`
		if hasScoreOutOf {
			query = `SELECT sonarrSeriesId, sonarrEpisodeId, action, provider, language, score, score_out_of, subtitles_path, description, CAST(timestamp AS TEXT) FROM table_history ORDER BY id ASC`
		}
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("query table_history: %w", err)
		}
		for rows.Next() {
			var seriesID, epID, action sql.NullInt64
			var score, scoreOutOf sql.NullFloat64
			var provider, lang, subPath, desc, ts sql.NullString
			if err := rows.Scan(&seriesID, &epID, &action, &provider, &lang, &score, &scoreOutOf, &subPath, &desc, &ts); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan bazarr episode history: %w", err)
			}
			sRef := shows[seriesID.Int64]
			eRef := episodes[epID.Int64]
			code2, forced, hi := parseBazarrLangTag(lang.String)
			if code2 == "" {
				code2 = strings.TrimSpace(lang.String)
			}
			parsedTS, validTS, wasNaive := parseBazarrTimestampInLocation(ts.String, sourceLoc)
			if wasNaive && naiveCount != nil {
				*naiveCount++
			}
			if !validTS && strings.TrimSpace(ts.String) != "" {
				snap.Warnings = append(snap.Warnings, fmt.Sprintf("Unrecognized timestamp %q on episode history entry; stored with zero timestamp", ts.String))
			}
			sourceRef := ""
			if seriesID.Valid || epID.Valid {
				sourceRef = fmt.Sprintf("sonarr:%d:ep:%d", seriesID.Int64, epID.Int64)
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
				Score:         normalizeBazarrHistoryScore(score, scoreOutOf, 360),
				SubtitlePath:  strings.TrimSpace(subPath.String),
				Description:   strings.TrimSpace(desc.String),
				Timestamp:     parsedTS,
				SourceRef:     sourceRef,
			})
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			return fmt.Errorf("iterate table_history: %w", rowErr)
		}
	}
	return nil
}

// normalizeBazarrHistoryScore converts Bazarr raw scores to Telecine's 0..100 scale,
// preserving fractional percentages to two decimal places (e.g. 325/360 -> 90.28).
// When score_out_of is absent, legacy raw scores are consistently normalized by legacyMax
// (120 for movies, 360 for episodes).
func normalizeBazarrHistoryScore(score, scoreOutOf sql.NullFloat64, legacyMax float64) float64 {
	if !score.Valid || score.Float64 <= 0 {
		return 0
	}
	denom := legacyMax
	if scoreOutOf.Valid && scoreOutOf.Float64 > 0 {
		denom = scoreOutOf.Float64
	}
	if denom <= 0 {
		return math.Round(score.Float64*100) / 100
	}
	pct := math.Round(((score.Float64*100.0)/denom)*100) / 100
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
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
