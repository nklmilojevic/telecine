package bazarrimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// Import migrates Bazarr language profiles, providers, global subtitle settings,
// movie/series profile assignments, blocklist, and history into Telecine.
func Import(ctx context.Context, opts Options) (Report, error) {
	snap, err := extractSnapshot(ctx, opts)
	if err != nil {
		return Report{}, err
	}

	st := opts.TargetStore
	var cleanup func()
	if st == nil {
		if strings.TrimSpace(opts.TargetDB) == "" {
			return Report{}, errors.New("target store or target DB path is required")
		}
		if opts.DryRun {
			// Preview against an isolated temporary database so --dry-run never creates
			// target directories or runs schema migrations on the live database file.
			tmpStore, tmpCleanup, err := openDryRunTargetStore(ctx, opts.TargetDB)
			if err != nil {
				return Report{}, err
			}
			st = tmpStore
			cleanup = tmpCleanup
		} else {
			opened, err := store.Open(ctx, opts.TargetDB)
			if err != nil {
				return Report{}, fmt.Errorf("open target store: %w", err)
			}
			st = opened
			cleanup = func() { _ = opened.Close() }
		}
	}
	if cleanup != nil {
		defer cleanup()
	}

	return applySnapshot(ctx, st, snap, opts.DryRun)
}

func openDryRunTargetStore(ctx context.Context, targetDBPath string) (*store.Store, func(), error) {
	tmpDir, err := os.MkdirTemp("", "telecine-bazarr-dryrun-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create dry-run temp dir: %w", err)
	}
	tmpDB := filepath.Join(tmpDir, "telecine-preview.db")

	if _, statErr := os.Stat(targetDBPath); statErr == nil {
		if err := copySQLiteFile(targetDBPath, tmpDB); err != nil {
			_ = os.RemoveAll(tmpDir)
			return nil, nil, fmt.Errorf("snapshot target DB for dry-run: %w", err)
		}
		// Copy sidecar WAL/SHM if present so uncommitted WAL pages are visible in preview.
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(targetDBPath + suffix); err == nil {
				_ = copySQLiteFile(targetDBPath+suffix, tmpDB+suffix)
			}
		}
	}

	st, err := store.Open(ctx, tmpDB)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, nil, fmt.Errorf("open dry-run preview store: %w", err)
	}
	cleanup := func() {
		_ = st.Close()
		_ = os.RemoveAll(tmpDir)
	}
	return st, cleanup, nil
}

func copySQLiteFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func extractSnapshot(ctx context.Context, opts Options) (*Snapshot, error) {
	hasZip := strings.TrimSpace(opts.BackupZip) != ""
	hasLocal := strings.TrimSpace(opts.FromDB) != "" || strings.TrimSpace(opts.ConfigYAML) != ""
	hasURL := strings.TrimSpace(opts.FromURL) != ""

	groups := 0
	if hasZip {
		groups++
	}
	if hasLocal {
		groups++
	}
	if hasURL {
		groups++
	}
	if groups == 0 {
		return nil, errors.New("must specify one of BackupZip, FromDB/ConfigYAML, or FromURL")
	}
	if groups > 1 {
		return nil, errors.New("specify only one of BackupZip, FromDB/ConfigYAML, or FromURL")
	}

	switch {
	case hasZip:
		return extractFromBackupZip(ctx, opts.BackupZip, opts.IncludeHistory)
	case hasLocal:
		var yamlBytes []byte
		if strings.TrimSpace(opts.ConfigYAML) != "" {
			data, err := os.ReadFile(opts.ConfigYAML)
			if err != nil {
				return nil, fmt.Errorf("read bazarr config.yaml: %w", err)
			}
			yamlBytes = data
		}
		return extractFromSQLiteAndYAML(ctx, opts.FromDB, yamlBytes, opts.IncludeHistory)
	default:
		return extractFromLiveAPI(ctx, opts.FromURL, opts.FromAPIKey, opts.IncludeHistory, opts.HTTPClient)
	}
}

func applySnapshot(ctx context.Context, st *store.Store, snap *Snapshot, dryRun bool) (Report, error) {
	report := Report{
		Source:             snap.Source,
		DryRun:             dryRun,
		SkippedProviders:   append([]SkippedProvider(nil), snap.SkippedProviders...),
		MaskedSecretFields: append([]MaskedCredentialProvider(nil), snap.MaskedSecretFields...),
		Warnings:           append([]string(nil), snap.Warnings...),
	}

	subSvc := subtitle.NewService(st, nil, nil, nil)

	// 1. Language Profiles
	existingProfiles, err := subSvc.ListProfiles(ctx)
	if err != nil {
		return report, fmt.Errorf("list existing subtitle profiles: %w", err)
	}
	byName := make(map[string]subtitle.Profile, len(existingProfiles))
	for _, p := range existingProfiles {
		byName[strings.ToLower(strings.TrimSpace(p.Name))] = p
	}
	profileIDMap := make(map[int64]int64, len(snap.Profiles))
	var syntheticID int64 = 100000

	for _, bp := range snap.Profiles {
		report.Counts.LanguageProfiles.Total++
		key := strings.ToLower(strings.TrimSpace(bp.Name))
		if key == "" {
			report.Counts.LanguageProfiles.Skipped++
			continue
		}
		desired := subtitle.Profile{
			Name:           bp.Name,
			Items:          bp.Items,
			CutoffCode2:    bp.CutoffCode2,
			MustContain:    bp.MustContain,
			MustNotContain: bp.MustNotContain,
		}
		if prev, exists := byName[key]; exists {
			profileIDMap[bp.BazarrID] = prev.ID
			if profilesEqual(prev, desired) {
				report.Counts.LanguageProfiles.Unchanged++
				continue
			}
			if !dryRun {
				updated, uerr := subSvc.UpdateProfile(ctx, prev.ID, desired)
				if uerr != nil {
					report.Counts.LanguageProfiles.Skipped++
					report.Warnings = append(report.Warnings, fmt.Sprintf("Failed to update profile %q: %v", bp.Name, uerr))
					continue
				}
				byName[key] = updated
			}
			report.Counts.LanguageProfiles.Updated++
		} else {
			if dryRun {
				syntheticID++
				profileIDMap[bp.BazarrID] = syntheticID
				report.Counts.LanguageProfiles.Created++
				continue
			}
			created, cerr := subSvc.CreateProfile(ctx, desired)
			if cerr != nil {
				report.Counts.LanguageProfiles.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("Failed to create profile %q: %v", bp.Name, cerr))
				continue
			}
			profileIDMap[bp.BazarrID] = created.ID
			byName[key] = created
			report.Counts.LanguageProfiles.Created++
		}
	}

	// 2. Subtitle Providers (overlay only Bazarr-mapped fields onto existing settings so
	// Telecine-specific baseUrl overrides and previously saved API keys are preserved)
	existingProviders, err := st.ReadQueries().ListSubtitleProviders(ctx)
	if err != nil {
		return report, fmt.Errorf("list existing subtitle providers: %w", err)
	}
	provByKind := make(map[string]sqlc.SubtitleProvider, len(existingProviders))
	for _, p := range existingProviders {
		provByKind[p.Kind] = p
	}

	for _, bp := range snap.Providers {
		report.Counts.Providers.Total++
		prev, exists := provByKind[string(bp.Kind)]

		nextEnabled := bp.Enabled
		nextPriority := bp.Priority
		if nextPriority == 0 {
			// Sentinel from opensubtitlescom-only section: preserve current enabled/priority.
			if exists {
				nextEnabled = prev.Enabled != 0
				nextPriority = int(prev.Priority)
			} else {
				nextEnabled = false
				nextPriority = 1
			}
		}

		settingsToSave, osEffectiveAPIKey := overlayProviderSettings(bp.Kind, prev.SettingsJson, exists, bp.OpenSubtitlesPatch)

		// Warn about missing OpenSubtitles API key ONLY after merging existing Telecine credentials.
		if bp.Kind == subtitle.ProviderKindOpenSubtitles && nextEnabled && strings.TrimSpace(osEffectiveAPIKey) == "" {
			report.MaskedSecretFields = append(report.MaskedSecretFields, MaskedCredentialProvider{
				Kind:           "subtitle_provider",
				Name:           "OpenSubtitles.com",
				Implementation: "opensubtitlescom",
				MaskedFields:   []string{"apiKey"},
			})
			report.Warnings = append(report.Warnings, "OpenSubtitles.com username/password were imported, but Bazarr does not store an OpenSubtitles API key in config.yaml; add your free API key under Settings -> Subtitles.")
		}

		if exists && (prev.Enabled != 0) == nextEnabled && int(prev.Priority) == nextPriority && prev.SettingsJson == string(settingsToSave) {
			report.Counts.Providers.Unchanged++
			continue
		}
		if !dryRun {
			if _, uerr := subSvc.UpdateProvider(ctx, bp.Kind, nextEnabled, nextPriority, settingsToSave); uerr != nil {
				report.Counts.Providers.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("Failed to save provider %s: %v", bp.Kind, uerr))
				continue
			}
		}
		if exists {
			report.Counts.Providers.Updated++
		} else {
			report.Counts.Providers.Created++
		}
	}

	// 3. Global Subtitle Settings
	if snap.Settings != nil {
		report.Counts.Settings.Total = 1
		currentCfg, err := subSvc.GetSettings(ctx)
		if err != nil {
			return report, fmt.Errorf("load existing subtitle settings: %w", err)
		}
		nextCfg := currentCfg
		if snap.Settings.MinScoreMovie != nil {
			nextCfg.MinScoreMovie = *snap.Settings.MinScoreMovie
		}
		if snap.Settings.MinScoreEpisode != nil {
			nextCfg.MinScoreEpisode = *snap.Settings.MinScoreEpisode
		}
		if snap.Settings.UTF8Encode != nil {
			nextCfg.UTF8Encode = *snap.Settings.UTF8Encode
		}
		if snap.Settings.StripHearingImpaired != nil {
			nextCfg.StripHearingImpaired = *snap.Settings.StripHearingImpaired
		}
		if snap.Settings.UseEmbeddedSubtitles != nil {
			nextCfg.UseEmbeddedSubtitles = *snap.Settings.UseEmbeddedSubtitles
		}
		if snap.Settings.SingleLanguageNoSuffix != nil {
			nextCfg.SingleLanguageNoSuffix = *snap.Settings.SingleLanguageNoSuffix
		}
		if snap.Settings.DefaultMovieProfileSet {
			if snap.Settings.DefaultMovieProfile == 0 {
				nextCfg.DefaultMovieProfileID = 0
			} else if mapped, ok := profileIDMap[snap.Settings.DefaultMovieProfile]; ok {
				nextCfg.DefaultMovieProfileID = mapped
			}
		}
		if snap.Settings.DefaultSeriesProfileSet {
			if snap.Settings.DefaultSeriesProfile == 0 {
				nextCfg.DefaultSeriesProfileID = 0
			} else if mapped, ok := profileIDMap[snap.Settings.DefaultSeriesProfile]; ok {
				nextCfg.DefaultSeriesProfileID = mapped
			}
		}
		if nextCfg == currentCfg {
			report.Counts.Settings.Unchanged = 1
		} else {
			if !dryRun {
				if _, serr := subSvc.SaveSettings(ctx, nextCfg); serr != nil {
					return report, fmt.Errorf("save subtitle settings: %w", serr)
				}
			}
			report.Counts.Settings.Updated = 1
		}
	}

	// Build Telecine movie/series/episode lookup indexes.
	movies, err := st.ReadQueries().ListMovies(ctx)
	if err != nil {
		return report, fmt.Errorf("list movies: %w", err)
	}
	movieByTMDB := make(map[int64]sqlc.Movie, len(movies))
	movieByIMDb := make(map[string]sqlc.Movie, len(movies))
	for _, m := range movies {
		if m.TmdbID > 0 {
			movieByTMDB[m.TmdbID] = m
		}
		if im := strings.ToLower(strings.TrimSpace(m.ImdbID)); im != "" {
			movieByIMDb[im] = m
		}
	}

	allSeries, err := st.ReadQueries().ListSeries(ctx)
	if err != nil {
		return report, fmt.Errorf("list series: %w", err)
	}
	seriesByTVDB := make(map[int64]sqlc.Series, len(allSeries))
	seriesByIMDb := make(map[string]sqlc.Series, len(allSeries))
	for _, s := range allSeries {
		if s.TvdbID > 0 {
			seriesByTVDB[s.TvdbID] = s
		}
		if im := strings.ToLower(strings.TrimSpace(s.ImdbID)); im != "" {
			seriesByIMDb[im] = s
		}
	}

	// 4. Movie Profile Assignments
	for _, ma := range snap.MovieAssignments {
		report.Counts.MovieAssignments.Total++
		mappedProfileID, hasProf := profileIDMap[ma.BazarrProfileID]
		if !hasProf {
			report.Counts.MovieAssignments.Skipped++
			continue
		}
		m, found := lookupMovie(movieByTMDB, movieByIMDb, ma.TMDBID, ma.IMDbID)
		if !found {
			report.Counts.MovieAssignments.Skipped++
			continue
		}
		if m.SubtitleProfileID.Valid && m.SubtitleProfileID.Int64 == mappedProfileID {
			report.Counts.MovieAssignments.Unchanged++
			continue
		}
		if !dryRun {
			if err := st.WriteQueries().UpdateMovieSubtitleProfile(ctx, sqlc.UpdateMovieSubtitleProfileParams{
				ID:                m.ID,
				SubtitleProfileID: sql.NullInt64{Int64: mappedProfileID, Valid: true},
			}); err != nil {
				return report, fmt.Errorf("assign movie %d subtitle profile: %w", m.ID, err)
			}
		}
		report.Counts.MovieAssignments.Updated++
	}

	// 5. Series Profile Assignments
	for _, sa := range snap.SeriesAssignments {
		report.Counts.SeriesAssignments.Total++
		mappedProfileID, hasProf := profileIDMap[sa.BazarrProfileID]
		if !hasProf {
			report.Counts.SeriesAssignments.Skipped++
			continue
		}
		ser, found := lookupSeries(seriesByTVDB, seriesByIMDb, sa.TVDBID, sa.IMDbID)
		if !found {
			report.Counts.SeriesAssignments.Skipped++
			continue
		}
		if ser.SubtitleProfileID.Valid && ser.SubtitleProfileID.Int64 == mappedProfileID {
			report.Counts.SeriesAssignments.Unchanged++
			continue
		}
		if !dryRun {
			if err := st.WriteQueries().UpdateSeriesSubtitleProfile(ctx, sqlc.UpdateSeriesSubtitleProfileParams{
				ID:                ser.ID,
				SubtitleProfileID: sql.NullInt64{Int64: mappedProfileID, Valid: true},
			}); err != nil {
				return report, fmt.Errorf("assign series %d subtitle profile: %w", ser.ID, err)
			}
		}
		report.Counts.SeriesAssignments.Updated++
	}

	// Helper for episode lookup by (telecineSeriesID, season, episode).
	epCache := make(map[string]int64)
	lookupEpisodeID := func(seriesID int64, season, episode int) (int64, bool) {
		key := fmt.Sprintf("%d:%d:%d", seriesID, season, episode)
		if id, ok := epCache[key]; ok {
			return id, id > 0
		}
		ep, err := st.ReadQueries().GetEpisodeBySeriesSeasonEpisode(ctx, sqlc.GetEpisodeBySeriesSeasonEpisodeParams{
			SeriesID:      seriesID,
			SeasonNumber:  int64(season),
			EpisodeNumber: int64(episode),
		})
		if err != nil {
			epCache[key] = 0
			return 0, false
		}
		epCache[key] = ep.ID
		return ep.ID, true
	}

	// 6. Subtitle Blocklist (propagates membership & insert errors cleanly)
	for _, bl := range snap.Blocklist {
		report.Counts.Blocklist.Total++
		if bl.Provider == "" || bl.ProviderSubID == "" {
			report.Counts.Blocklist.Skipped++
			continue
		}
		tsStr := formatTimestampCanonical(bl.Timestamp)
		if bl.MediaType == "movie" {
			m, found := lookupMovie(movieByTMDB, movieByIMDb, bl.TMDBID, bl.IMDbID)
			if !found {
				report.Counts.Blocklist.Skipped++
				continue
			}
			cnt, err := st.ReadQueries().IsSubtitleBlocklistedForMovie(ctx, sqlc.IsSubtitleBlocklistedForMovieParams{
				MovieID:       sql.NullInt64{Int64: m.ID, Valid: true},
				Provider:      bl.Provider,
				ProviderSubID: bl.ProviderSubID,
			})
			if err != nil {
				return report, fmt.Errorf("check movie subtitle blocklist: %w", err)
			}
			if cnt > 0 {
				report.Counts.Blocklist.Unchanged++
				continue
			}
			if !dryRun {
				if _, err := st.WriteQueries().CreateSubtitleBlocklist(ctx, sqlc.CreateSubtitleBlocklistParams{
					MediaType:     "movie",
					MovieID:       sql.NullInt64{Int64: m.ID, Valid: true},
					Provider:      bl.Provider,
					ProviderSubID: bl.ProviderSubID,
					Language:      bl.Language,
					CreatedAt:     tsStr,
				}); err != nil {
					return report, fmt.Errorf("insert movie subtitle blocklist: %w", err)
				}
			}
			report.Counts.Blocklist.Created++
		} else {
			ser, found := lookupSeries(seriesByTVDB, seriesByIMDb, bl.TVDBID, bl.IMDbID)
			if !found {
				report.Counts.Blocklist.Skipped++
				continue
			}
			epID, ok := lookupEpisodeID(ser.ID, bl.SeasonNumber, bl.EpisodeNumber)
			if !ok {
				report.Counts.Blocklist.Skipped++
				continue
			}
			cnt, err := st.ReadQueries().IsSubtitleBlocklistedForEpisode(ctx, sqlc.IsSubtitleBlocklistedForEpisodeParams{
				EpisodeID:     sql.NullInt64{Int64: epID, Valid: true},
				Provider:      bl.Provider,
				ProviderSubID: bl.ProviderSubID,
			})
			if err != nil {
				return report, fmt.Errorf("check episode subtitle blocklist: %w", err)
			}
			if cnt > 0 {
				report.Counts.Blocklist.Unchanged++
				continue
			}
			if !dryRun {
				if _, err := st.WriteQueries().CreateSubtitleBlocklist(ctx, sqlc.CreateSubtitleBlocklistParams{
					MediaType:     "series",
					EpisodeID:     sql.NullInt64{Int64: epID, Valid: true},
					Provider:      bl.Provider,
					ProviderSubID: bl.ProviderSubID,
					Language:      bl.Language,
					CreatedAt:     tsStr,
				}); err != nil {
					return report, fmt.Errorf("insert episode subtitle blocklist: %w", err)
				}
			}
			report.Counts.Blocklist.Created++
		}
	}

	// 7. Subtitle History (loads complete target history with checked paging & full structured key)
	if len(snap.History) > 0 {
		seenHist, err := loadAllHistoryKeys(ctx, st)
		if err != nil {
			return report, fmt.Errorf("load existing subtitle history: %w", err)
		}
		for _, h := range snap.History {
			report.Counts.History.Total++
			var movieID, seriesID, episodeID sql.NullInt64
			if h.MediaType == "movie" {
				if m, ok := lookupMovie(movieByTMDB, movieByIMDb, h.TMDBID, h.IMDbID); ok {
					movieID = sql.NullInt64{Int64: m.ID, Valid: true}
				}
			} else if ser, ok := lookupSeries(seriesByTVDB, seriesByIMDb, h.TVDBID, h.IMDbID); ok {
				seriesID = sql.NullInt64{Int64: ser.ID, Valid: true}
				if epID, okEp := lookupEpisodeID(ser.ID, h.SeasonNumber, h.EpisodeNumber); okEp {
					episodeID = sql.NullInt64{Int64: epID, Valid: true}
				}
			}

			tsStr := formatTimestampCanonical(h.Timestamp)
			key := historyDedupeKey(
				h.MediaType,
				movieID.Int64,
				seriesID.Int64,
				episodeID.Int64,
				h.Action,
				h.Provider,
				h.Language,
				h.Forced,
				h.HI,
				h.SubtitlePath,
				h.Description,
				tsStr,
			)
			if _, dup := seenHist[key]; dup {
				report.Counts.History.Unchanged++
				continue
			}
			if !dryRun {
				if _, err := st.WriteQueries().CreateSubtitleHistory(ctx, sqlc.CreateSubtitleHistoryParams{
					MediaType:    h.MediaType,
					MovieID:      movieID,
					SeriesID:     seriesID,
					EpisodeID:    episodeID,
					Action:       h.Action,
					Provider:     h.Provider,
					Language:     h.Language,
					Forced:       boolToInt64(h.Forced),
					Hi:           boolToInt64(h.HI),
					Score:        h.Score,
					SubtitlePath: h.SubtitlePath,
					Description:  h.Description,
					CreatedAt:    tsStr,
				}); err != nil {
					return report, fmt.Errorf("insert subtitle history: %w", err)
				}
			}
			seenHist[key] = struct{}{}
			report.Counts.History.Created++
		}
	}

	return report, nil
}

func overlayProviderSettings(kind subtitle.ProviderKind, prevJSON string, exists bool, osPatch *OpenSubtitlesPatch) (json.RawMessage, string) {
	switch kind {
	case subtitle.ProviderKindOpenSubtitles:
		merged := subtitle.OpenSubtitlesSettings{UseHash: true}
		if exists && strings.TrimSpace(prevJSON) != "" {
			_ = json.Unmarshal([]byte(prevJSON), &merged)
		}
		if osPatch != nil {
			if osPatch.APIKey != "" {
				merged.APIKey = osPatch.APIKey
			}
			if osPatch.Username != "" {
				merged.Username = osPatch.Username
			}
			if osPatch.Password != "" {
				merged.Password = osPatch.Password
			}
			if osPatch.UseHash != nil {
				merged.UseHash = *osPatch.UseHash
			}
			if osPatch.IncludeAITranslated != nil {
				merged.IncludeAITranslated = *osPatch.IncludeAITranslated
			}
			if osPatch.IncludeMachineTranslated != nil {
				merged.IncludeMachineTranslated = *osPatch.IncludeMachineTranslated
			}
		}
		out, _ := json.Marshal(merged)
		return out, merged.APIKey
	case subtitle.ProviderKindGestdown:
		var merged subtitle.GestdownSettings
		if exists && strings.TrimSpace(prevJSON) != "" {
			_ = json.Unmarshal([]byte(prevJSON), &merged)
		}
		out, _ := json.Marshal(merged)
		return out, ""
	case subtitle.ProviderKindTVSubtitles:
		var merged subtitle.TVSubtitlesSettings
		if exists && strings.TrimSpace(prevJSON) != "" {
			_ = json.Unmarshal([]byte(prevJSON), &merged)
		}
		out, _ := json.Marshal(merged)
		return out, ""
	default:
		if exists && strings.TrimSpace(prevJSON) != "" {
			return json.RawMessage(prevJSON), ""
		}
		return json.RawMessage(`{}`), ""
	}
}

type historyKey struct {
	mediaType    string
	movieID      int64
	seriesID     int64
	episodeID    int64
	action       string
	provider     string
	language     string
	forced       bool
	hi           bool
	subtitlePath string
	description  string
	createdAt    string
}

func historyDedupeKey(
	mediaType string,
	movieID, seriesID, episodeID int64,
	action, provider, lang string,
	forced, hi bool,
	subPath, desc, ts string,
) historyKey {
	return historyKey{
		mediaType:    mediaType,
		movieID:      movieID,
		seriesID:     seriesID,
		episodeID:    episodeID,
		action:       action,
		provider:     provider,
		language:     lang,
		forced:       forced,
		hi:           hi,
		subtitlePath: subPath,
		description:  desc,
		createdAt:    ts,
	}
}

func loadAllHistoryKeys(ctx context.Context, st *store.Store) (map[historyKey]struct{}, error) {
	const pageSize int64 = 1000
	seen := make(map[historyKey]struct{})
	var offset int64
	for {
		rows, err := st.ReadQueries().ListSubtitleHistory(ctx, sqlc.ListSubtitleHistoryParams{
			Limit:  pageSize,
			Offset: offset,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			k := historyDedupeKey(
				r.MediaType,
				r.MovieID.Int64,
				r.SeriesID.Int64,
				r.EpisodeID.Int64,
				r.Action,
				r.Provider,
				r.Language,
				r.Forced != 0,
				r.Hi != 0,
				r.SubtitlePath,
				r.Description,
				r.CreatedAt,
			)
			seen[k] = struct{}{}
		}
		if int64(len(rows)) < pageSize {
			break
		}
		offset += pageSize
	}
	return seen, nil
}

func lookupMovie(byTMDB map[int64]sqlc.Movie, byIMDb map[string]sqlc.Movie, tmdbID int64, imdbID string) (sqlc.Movie, bool) {
	if tmdbID > 0 {
		if m, ok := byTMDB[tmdbID]; ok {
			return m, true
		}
	}
	if im := strings.ToLower(strings.TrimSpace(imdbID)); im != "" {
		if m, ok := byIMDb[im]; ok {
			return m, true
		}
	}
	return sqlc.Movie{}, false
}

func lookupSeries(byTVDB map[int64]sqlc.Series, byIMDb map[string]sqlc.Series, tvdbID int64, imdbID string) (sqlc.Series, bool) {
	if tvdbID > 0 {
		if s, ok := byTVDB[tvdbID]; ok {
			return s, true
		}
	}
	if im := strings.ToLower(strings.TrimSpace(imdbID)); im != "" {
		if s, ok := byIMDb[im]; ok {
			return s, true
		}
	}
	return sqlc.Series{}, false
}

func profilesEqual(a, b subtitle.Profile) bool {
	if a.Name != b.Name || a.CutoffCode2 != b.CutoffCode2 || len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		if a.Items[i].Code2 != b.Items[i].Code2 || a.Items[i].Forced != b.Items[i].Forced || a.Items[i].HI != b.Items[i].HI {
			return false
		}
	}
	if len(a.MustContain) != len(b.MustContain) || len(a.MustNotContain) != len(b.MustNotContain) {
		return false
	}
	for i := range a.MustContain {
		if a.MustContain[i] != b.MustContain[i] {
			return false
		}
	}
	for i := range a.MustNotContain {
		if a.MustNotContain[i] != b.MustNotContain[i] {
			return false
		}
	}
	return true
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
