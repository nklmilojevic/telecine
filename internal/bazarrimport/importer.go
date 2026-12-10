package bazarrimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

var urlUserinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@"]+)@`)

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string        { return e.msg }
func (e *redactedError) Is(target error) bool { return errors.Is(e.cause, target) }

func prepareRedactor(opts Options) *config.Redactor {
	r := opts.Redactor.Clone()
	if key := strings.TrimSpace(opts.FromAPIKey); key != "" {
		r.AddSecrets(key)
	}
	if rawURL := strings.TrimSpace(opts.FromURL); rawURL != "" {
		if u, err := url.Parse(rawURL); err == nil && u.User != nil {
			if pass, ok := u.User.Password(); ok && pass != "" {
				r.AddSecrets(pass, u.User.String())
			}
		}
	}
	return r
}

func scrubString(r *config.Redactor, s string) string {
	if s == "" {
		return ""
	}
	out := urlUserinfoPattern.ReplaceAllString(s, "${1}[REDACTED]@")
	if r != nil {
		out = r.RedactString(out)
	}
	return out
}

func redactError(r *config.Redactor, err error) error {
	if err == nil {
		return nil
	}
	return &redactedError{
		msg:   scrubString(r, err.Error()),
		cause: err,
	}
}

func scrubReport(rep *Report, r *config.Redactor) {
	if rep == nil {
		return
	}
	rep.Source = scrubString(r, rep.Source)
	for i := range rep.SkippedProviders {
		rep.SkippedProviders[i].Name = scrubString(r, rep.SkippedProviders[i].Name)
		rep.SkippedProviders[i].Implementation = scrubString(r, rep.SkippedProviders[i].Implementation)
		rep.SkippedProviders[i].ConfigContract = scrubString(r, rep.SkippedProviders[i].ConfigContract)
		rep.SkippedProviders[i].Reason = scrubString(r, rep.SkippedProviders[i].Reason)
	}
	for i := range rep.MaskedSecretFields {
		rep.MaskedSecretFields[i].Name = scrubString(r, rep.MaskedSecretFields[i].Name)
		rep.MaskedSecretFields[i].Implementation = scrubString(r, rep.MaskedSecretFields[i].Implementation)
	}
	for i, w := range rep.Warnings {
		rep.Warnings[i] = scrubString(r, w)
	}
}

// Import migrates Bazarr language profiles, providers, global subtitle settings,
// movie/series profile assignments, blocklist, and history into Telecine.
func Import(ctx context.Context, opts Options) (Report, error) {
	redactor := prepareRedactor(opts)
	rep, err := importUnredacted(ctx, opts)
	scrubReport(&rep, redactor)
	if err != nil {
		return rep, redactError(redactor, err)
	}
	return rep, nil
}

func importUnredacted(ctx context.Context, opts Options) (Report, error) {
	// Reject identical source and target DB before opening any writer or running migrations.
	if opts.TargetStore == nil && strings.TrimSpace(opts.FromDB) != "" && strings.TrimSpace(opts.TargetDB) != "" {
		same, err := isSameSQLiteFile(opts.FromDB, opts.TargetDB)
		if err != nil {
			return Report{}, fmt.Errorf("compare source and target DB paths: %w", err)
		}
		if same {
			return Report{}, fmt.Errorf("%w: source Bazarr DB and target Telecine DB refer to the same file", ErrInvalidInput)
		}
	}

	snap, err := extractSnapshot(ctx, opts)
	if err != nil {
		return Report{}, err
	}

	st := opts.TargetStore
	var cleanup func()
	if st == nil {
		if strings.TrimSpace(opts.TargetDB) == "" {
			return Report{}, fmt.Errorf("%w: target store or target DB path is required", ErrInvalidInput)
		}
		if opts.DryRun {
			// Preview against a consistent SQLite snapshot in a temp dir so --dry-run
			// never creates target directories or runs schema migrations on the live DB.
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

func isSameSQLiteFile(a, b string) (bool, error) {
	absA, err := filepath.Abs(strings.TrimSpace(a))
	if err != nil {
		return false, err
	}
	absB, err := filepath.Abs(strings.TrimSpace(b))
	if err != nil {
		return false, err
	}
	if filepath.Clean(absA) == filepath.Clean(absB) {
		return true, nil
	}
	fiA, errA := os.Stat(absA)
	fiB, errB := os.Stat(absB)
	if errA == nil && errB == nil {
		return os.SameFile(fiA, fiB), nil
	}
	return false, nil
}

func openDryRunTargetStore(ctx context.Context, targetDBPath string) (*store.Store, func(), error) {
	tmpDir, err := os.MkdirTemp("", "telecine-bazarr-dryrun-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create dry-run temp dir: %w", err)
	}
	tmpDB := filepath.Join(tmpDir, "telecine-preview.db")

	_, statErr := os.Stat(targetDBPath)
	switch {
	case statErr == nil:
		if err := sqlitesnap.SnapshotConsistent(ctx, targetDBPath, tmpDB); err != nil {
			_ = os.RemoveAll(tmpDir)
			return nil, nil, fmt.Errorf("snapshot target DB for dry-run: %w", err)
		}
	case errors.Is(statErr, os.ErrNotExist):
		// Target does not exist yet: preview against a fresh empty temp DB without touching targetDBPath.
	default:
		_ = os.RemoveAll(tmpDir)
		return nil, nil, fmt.Errorf("inspect target DB %q: %w", targetDBPath, statErr)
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
		return nil, fmt.Errorf("%w: must specify one of BackupZip, FromDB/ConfigYAML, or FromURL", ErrInvalidInput)
	}
	if groups > 1 {
		return nil, fmt.Errorf("%w: specify only one of BackupZip, FromDB/ConfigYAML, or FromURL", ErrInvalidInput)
	}

	var sourceLoc *time.Location
	if tz := strings.TrimSpace(opts.SourceTimezone); tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid source timezone %q: %w", ErrInvalidInput, tz, err)
		}
		sourceLoc = loc
	}

	switch {
	case hasZip:
		return extractFromBackupZip(ctx, opts.BackupZip, opts.IncludeHistory, sourceLoc)
	case hasLocal:
		var yamlBytes []byte
		if strings.TrimSpace(opts.ConfigYAML) != "" {
			data, err := os.ReadFile(opts.ConfigYAML)
			if err != nil {
				return nil, fmt.Errorf("read bazarr config.yaml: %w", err)
			}
			yamlBytes = data
		}
		return extractFromSQLiteAndYAML(ctx, opts.FromDB, yamlBytes, opts.IncludeHistory, sourceLoc)
	default:
		return extractFromLiveAPI(ctx, opts.FromURL, opts.FromAPIKey, opts.IncludeHistory, opts.HTTPClient)
	}
}

func applySnapshot(ctx context.Context, st *store.Store, snap *Snapshot, dryRun bool) (Report, error) {
	report := Report{
		Source:             snap.Source,
		DryRun:             dryRun,
		SkippedProviders:   make([]SkippedProvider, 0, len(snap.SkippedProviders)),
		MaskedSecretFields: make([]MaskedCredentialProvider, 0, len(snap.MaskedSecretFields)),
		Warnings:           append([]string(nil), snap.Warnings...),
	}
	report.SkippedProviders = append(report.SkippedProviders, snap.SkippedProviders...)
	report.MaskedSecretFields = append(report.MaskedSecretFields, snap.MaskedSecretFields...)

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
	// Use negative synthetic IDs during dry-run so they never collide with real SQLite autoincrement IDs.
	var syntheticID int64

	// Preflight distinct source Bazarr profile IDs sharing the same normalized name so
	// assignments for different Bazarr profiles never collapse onto a single profile.
	nameToIDs := make(map[string]map[int64]struct{}, len(snap.Profiles))
	for _, bp := range snap.Profiles {
		key := strings.ToLower(strings.TrimSpace(bp.Name))
		if key == "" {
			continue
		}
		if nameToIDs[key] == nil {
			nameToIDs[key] = make(map[int64]struct{})
		}
		nameToIDs[key][bp.BazarrID] = struct{}{}
	}
	collidingNames := make(map[string]bool)
	for key, ids := range nameToIDs {
		if len(ids) > 1 {
			collidingNames[key] = true
		}
	}

	plannedCollisionKeys := make(map[string]struct{})

	for _, bp := range snap.Profiles {
		report.Counts.LanguageProfiles.Total++
		trimmedName := strings.TrimSpace(bp.Name)
		key := strings.ToLower(trimmedName)
		if key == "" {
			report.Counts.LanguageProfiles.Skipped++
			continue
		}
		if collidingNames[key] {
			baseName := fmt.Sprintf("%s (Bazarr #%d)", trimmedName, bp.BazarrID)
			candidate := baseName
			for suffix := 2; ; suffix++ {
				candKey := strings.ToLower(candidate)
				if _, used := plannedCollisionKeys[candKey]; !used {
					if prev, exists := byName[candKey]; !exists {
						break
					} else if normCand, nerr := subtitle.NormalizeProfile(subtitle.Profile{
						Name:           candidate,
						Items:          bp.Items,
						CutoffCode2:    bp.CutoffCode2,
						MustContain:    bp.MustContain,
						MustNotContain: bp.MustNotContain,
					}); nerr == nil && profilesEqual(prev, normCand) {
						// Matches an already-imported profile with identical content (idempotent rerun).
						break
					}
				}
				candidate = fmt.Sprintf("%s (%d)", baseName, suffix)
			}
			trimmedName = candidate
			key = strings.ToLower(trimmedName)
			plannedCollisionKeys[key] = struct{}{}
			report.Warnings = append(report.Warnings, fmt.Sprintf("Bazarr profile ID %d collided on normalized name %q; imported as %q to preserve separate assignments", bp.BazarrID, bp.Name, trimmedName))
		}
		desired, nerr := subtitle.NormalizeProfile(subtitle.Profile{
			Name:           trimmedName,
			Items:          bp.Items,
			CutoffCode2:    bp.CutoffCode2,
			MustContain:    bp.MustContain,
			MustNotContain: bp.MustNotContain,
		})
		if nerr != nil {
			report.Counts.LanguageProfiles.Skipped++
			report.Warnings = append(report.Warnings, fmt.Sprintf("Skipped profile %q: %v", bp.Name, nerr))
			continue
		}
		if prev, exists := byName[key]; exists {
			if profilesEqual(prev, desired) {
				profileIDMap[bp.BazarrID] = prev.ID
				report.Counts.LanguageProfiles.Unchanged++
				continue
			}
			if dryRun {
				desired.ID = prev.ID
				byName[key] = desired
				profileIDMap[bp.BazarrID] = prev.ID
				report.Counts.LanguageProfiles.Updated++
				continue
			}
			updated, uerr := subSvc.UpdateProfile(ctx, prev.ID, desired)
			if uerr != nil {
				report.Counts.LanguageProfiles.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("Failed to update profile %q: %v", bp.Name, uerr))
				continue
			}
			byName[key] = updated
			profileIDMap[bp.BazarrID] = updated.ID
			report.Counts.LanguageProfiles.Updated++
		} else {
			if dryRun {
				syntheticID--
				desired.ID = syntheticID
				byName[key] = desired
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

	// 2. Subtitle Providers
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
			if exists {
				nextEnabled = prev.Enabled != 0
				nextPriority = int(prev.Priority)
			} else {
				nextEnabled = false
				nextPriority = 1
			}
		}

		settingsToSave, osEffectiveAPIKey, allowed := overlayProviderSettings(bp.Kind, prev.SettingsJson, exists, bp.OpenSubtitlesPatch)
		if !allowed {
			report.Counts.Providers.Skipped++
			report.Warnings = append(report.Warnings, "Skipped OpenSubtitles.com provider: stored credentials cannot be bound to the imported endpoint and account.")
			continue
		}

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
			nextCfg.MinScoreMovie = clampSubtitleScore(*snap.Settings.MinScoreMovie)
		}
		if snap.Settings.MinScoreEpisode != nil {
			nextCfg.MinScoreEpisode = clampSubtitleScore(*snap.Settings.MinScoreEpisode)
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
			} else {
				report.Warnings = append(report.Warnings, fmt.Sprintf("Could not map Bazarr default movie profile ID %d (include bazarr.db alongside config.yaml to migrate language profiles).", snap.Settings.DefaultMovieProfile))
			}
		}
		if snap.Settings.DefaultSeriesProfileSet {
			if snap.Settings.DefaultSeriesProfile == 0 {
				nextCfg.DefaultSeriesProfileID = 0
			} else if mapped, ok := profileIDMap[snap.Settings.DefaultSeriesProfile]; ok {
				nextCfg.DefaultSeriesProfileID = mapped
			} else {
				report.Warnings = append(report.Warnings, fmt.Sprintf("Could not map Bazarr default series profile ID %d (include bazarr.db alongside config.yaml to migrate language profiles).", snap.Settings.DefaultSeriesProfile))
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

	// Early return for settings/provider-only imports so we don't scan the full library unnecessarily.
	if len(snap.MovieAssignments) == 0 && len(snap.SeriesAssignments) == 0 && len(snap.Blocklist) == 0 && len(snap.History) == 0 {
		return report, nil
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

	// Helper for episode lookup by (telecineSeriesID, season, episode) propagating non-ErrNoRows errors.
	epCache := make(map[string]int64)
	lookupEpisodeID := func(seriesID int64, season, episode int) (int64, bool, error) {
		key := fmt.Sprintf("%d:%d:%d", seriesID, season, episode)
		if id, ok := epCache[key]; ok {
			return id, id > 0, nil
		}
		ep, err := st.ReadQueries().GetEpisodeBySeriesSeasonEpisode(ctx, sqlc.GetEpisodeBySeriesSeasonEpisodeParams{
			SeriesID:      seriesID,
			SeasonNumber:  int64(season),
			EpisodeNumber: int64(episode),
		})
		if errors.Is(err, sql.ErrNoRows) {
			epCache[key] = 0
			return 0, false, nil
		}
		if err != nil {
			return 0, false, fmt.Errorf("lookup episode S%02dE%02d for series %d: %w", season, episode, seriesID, err)
		}
		epCache[key] = ep.ID
		return ep.ID, true, nil
	}

	// 6. Subtitle Blocklist (deduplicates within preview AND checks destination DB)
	type blocklistKey struct {
		mediaType     string
		targetID      int64
		provider      string
		providerSubID string
	}
	seenBlocklist := make(map[blocklistKey]struct{}, len(snap.Blocklist))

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
			bk := blocklistKey{mediaType: "movie", targetID: m.ID, provider: bl.Provider, providerSubID: bl.ProviderSubID}
			if _, dup := seenBlocklist[bk]; dup {
				report.Counts.Blocklist.Unchanged++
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
				seenBlocklist[bk] = struct{}{}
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
			seenBlocklist[bk] = struct{}{}
			report.Counts.Blocklist.Created++
		} else {
			ser, found := lookupSeries(seriesByTVDB, seriesByIMDb, bl.TVDBID, bl.IMDbID)
			if !found {
				report.Counts.Blocklist.Skipped++
				continue
			}
			epID, ok, err := lookupEpisodeID(ser.ID, bl.SeasonNumber, bl.EpisodeNumber)
			if err != nil {
				return report, err
			}
			if !ok {
				report.Counts.Blocklist.Skipped++
				continue
			}
			bk := blocklistKey{mediaType: "series", targetID: epID, provider: bl.Provider, providerSubID: bl.ProviderSubID}
			if _, dup := seenBlocklist[bk]; dup {
				report.Counts.Blocklist.Unchanged++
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
				seenBlocklist[bk] = struct{}{}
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
			seenBlocklist[bk] = struct{}{}
			report.Counts.Blocklist.Created++
		}
	}

	// 7. Subtitle History (loads complete target history; keeps unmatched source media out of zero-ID bucket)
	if len(snap.History) > 0 {
		seenHist, err := loadAllHistoryKeys(ctx, st)
		if err != nil {
			return report, fmt.Errorf("load existing subtitle history: %w", err)
		}
		for _, h := range snap.History {
			report.Counts.History.Total++
			var movieID, seriesID, episodeID sql.NullInt64
			var unmatchedRef string
			var priorUnmatchedRefs []string
			if h.MediaType == "movie" {
				if h.TMDBID > 0 || h.IMDbID != "" {
					priorUnmatchedRefs = append(priorUnmatchedRefs, fmt.Sprintf("movie:%d:%s", h.TMDBID, strings.ToLower(strings.TrimSpace(h.IMDbID))))
				}
				if h.SourceRef != "" {
					priorUnmatchedRefs = append(priorUnmatchedRefs, h.SourceRef)
				}
				if m, ok := lookupMovie(movieByTMDB, movieByIMDb, h.TMDBID, h.IMDbID); ok {
					movieID = sql.NullInt64{Int64: m.ID, Valid: true}
				} else if len(priorUnmatchedRefs) > 0 {
					unmatchedRef = priorUnmatchedRefs[0]
				}
			} else {
				if h.TVDBID > 0 || h.IMDbID != "" {
					priorUnmatchedRefs = append(priorUnmatchedRefs, fmt.Sprintf("series:%d:%s:s%de%d", h.TVDBID, strings.ToLower(strings.TrimSpace(h.IMDbID)), h.SeasonNumber, h.EpisodeNumber))
				}
				if h.SourceRef != "" {
					priorUnmatchedRefs = append(priorUnmatchedRefs, h.SourceRef)
				}
				if ser, ok := lookupSeries(seriesByTVDB, seriesByIMDb, h.TVDBID, h.IMDbID); ok {
					seriesID = sql.NullInt64{Int64: ser.ID, Valid: true}
					epRef := fmt.Sprintf("ep:%d:s%de%d", ser.ID, h.SeasonNumber, h.EpisodeNumber)
					epID, okEp, err := lookupEpisodeID(ser.ID, h.SeasonNumber, h.EpisodeNumber)
					if err != nil {
						return report, err
					}
					if okEp {
						episodeID = sql.NullInt64{Int64: epID, Valid: true}
						priorUnmatchedRefs = append(priorUnmatchedRefs, epRef)
					} else {
						unmatchedRef = epRef
					}
				} else if len(priorUnmatchedRefs) > 0 {
					unmatchedRef = priorUnmatchedRefs[0]
				}
			}

			tsStr := formatTimestampCanonical(h.Timestamp)
			desc := appendUnmatchedRefTag(h.Description, unmatchedRef)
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
				desc,
				tsStr,
			)
			if _, dup := seenHist[key]; dup {
				report.Counts.History.Unchanged++
				continue
			}
			// If this event was previously imported before the movie/series/episode existed in
			// Telecine (with movieID/seriesID/episodeID = 0 and a source identity tag in description),
			// recognize it as already imported so re-running after library import stays idempotent.
			alreadyImportedUnmatched := false
			if movieID.Valid || seriesID.Valid || episodeID.Valid {
				for _, prevRef := range priorUnmatchedRefs {
					prevDesc := appendUnmatchedRefTag(h.Description, prevRef)
					var prevSeriesID int64
					if strings.HasPrefix(prevRef, "ep:") {
						prevSeriesID = seriesID.Int64
					}
					prevKey := historyDedupeKey(
						h.MediaType,
						0,
						prevSeriesID,
						0,
						h.Action,
						h.Provider,
						h.Language,
						h.Forced,
						h.HI,
						h.SubtitlePath,
						prevDesc,
						tsStr,
					)
					if _, dup := seenHist[prevKey]; dup {
						alreadyImportedUnmatched = true
						break
					}
				}
			}
			if alreadyImportedUnmatched {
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
					Description:  desc,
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

func clampSubtitleScore(score int) int {
	if score < 0 {
		return 0
	}
	if score > 100 {
		return 100
	}
	return score
}

func appendUnmatchedRefTag(desc, ref string) string {
	if ref == "" {
		return desc
	}
	tag := "[" + ref + "]"
	switch {
	case desc == "":
		return tag
	case strings.Contains(desc, tag):
		return desc
	default:
		return desc + " " + tag
	}
}

func overlayProviderSettings(kind subtitle.ProviderKind, prevJSON string, exists bool, osPatch *OpenSubtitlesPatch) (json.RawMessage, string, bool) {
	switch kind {
	case subtitle.ProviderKindOpenSubtitles:
		stored := subtitle.OpenSubtitlesSettings{UseHash: true}
		unreadable := exists && json.Unmarshal([]byte(prevJSON), &stored) != nil
		merged := stored
		merged.APIKey, merged.Password = "", ""
		if osPatch != nil {
			merged.APIKey, merged.Password = osPatch.APIKey, osPatch.Password
			if osPatch.Username != "" {
				merged.Username = osPatch.Username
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
		merged, allowed := migrationcred.MergeOpenSubtitlesSecrets(merged, stored, unreadable)
		if !allowed {
			return nil, "", false
		}
		out, _ := json.Marshal(merged)
		return out, merged.APIKey, true
	case subtitle.ProviderKindGestdown:
		var merged subtitle.GestdownSettings
		if exists && strings.TrimSpace(prevJSON) != "" {
			_ = json.Unmarshal([]byte(prevJSON), &merged)
		}
		out, _ := json.Marshal(merged)
		return out, "", true
	case subtitle.ProviderKindTVSubtitles:
		var merged subtitle.TVSubtitlesSettings
		if exists && strings.TrimSpace(prevJSON) != "" {
			_ = json.Unmarshal([]byte(prevJSON), &merged)
		}
		out, _ := json.Marshal(merged)
		return out, "", true
	default:
		if exists && strings.TrimSpace(prevJSON) != "" {
			return json.RawMessage(prevJSON), "", true
		}
		return json.RawMessage(`{}`), "", true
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
