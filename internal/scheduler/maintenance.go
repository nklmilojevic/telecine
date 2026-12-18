package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/notify"
)

// HousekeepingResult summarizes cleanup actions performed by Housekeeping.
type HousekeepingResult struct {
	ExpiredCacheDeleted int64 `json:"expiredCacheDeleted"`
	OldCommandsPruned   int64 `json:"oldCommandsPruned"`
}

// DownloadedMoviesScan imports completed downloads for a given path or across download clients.
func (s *Service) DownloadedMoviesScan(ctx context.Context, scanPath string, downloadClientID int64, importMode ...string) (int, error) {
	if strings.TrimSpace(scanPath) == "" {
		res, err := s.pollDownloadClients(ctx, downloadClientID)
		return res.Imported, err
	}

	movies, movieByID, movieFiles, err := s.loadMovies(ctx)
	if err != nil {
		return 0, err
	}
	mappings, err := s.loadRemotePathMappings(ctx)
	if err != nil {
		return 0, err
	}
	allowedDirs := s.collectAllowedDirs("", mappings, s.allDiscoveredClientRoots(ctx, mappings))
	resolvedPath, _, err := importer.EnsureContainedInAny(allowedDirs, scanPath)
	if err != nil {
		return 0, err
	}

	title := filepath.Base(resolvedPath)
	movie := matchTitleToMovie(title, movies)
	if movie == nil {
		return 0, fmt.Errorf("unable to match %q to any library movie", title)
	}

	settings, err := s.loadSettings(ctx)
	if err != nil {
		return 0, err
	}
	// The importer is built from the settings the placement check uses, so
	// one import never mixes two versions of them.
	imp := s.customImporter
	if imp == nil {
		inputs, err := s.loadImporterInputs(ctx, mappings, true, settings, true, domain.MediaTypeMovie)
		if err != nil {
			return 0, err
		}
		imp = s.buildImporterWithInputs(inputs, domain.MediaTypeMovie)
	}
	_, hadExistingFile := movieFiles[movie.ID]

	var mode importer.TransferMode
	if len(importMode) > 0 {
		switch strings.ToLower(strings.TrimSpace(importMode[0])) {
		case "move":
			mode = importer.TransferModeMove
		case "copy":
			mode = importer.TransferModeCopy
		case "hardlink":
			mode = importer.TransferModeHardlink
		}
	}

	res, err := imp.ImportDownload(ctx, importer.ImportRequest{
		Title:               title,
		SourcePath:          resolvedPath,
		SourcePathIsLocal:   true,
		AllowedDownloadDirs: allowedDirs,
		MovieID:             movie.ID,
		Protocol:            domain.ProtocolTorrent,
		TransferMode:        mode,
		CheckPlacement:      s.moviePlacementSpace(settings.mediaManagement),
	})
	if res == nil || res.MovieFile.ID <= 0 || (err != nil && res.AlreadyImported) {
		return 0, err
	}

	if !res.AlreadyImported {
		mCopy := movieByID[movie.ID]
		mfCopy := res.MovieFile
		mCopy.MovieFileID = &mfCopy.ID
		evType := notify.EventDownload
		if hadExistingFile {
			evType = notify.EventUpgrade
		}
		s.dispatchNotification(ctx, notify.Event{
			Type:           evType,
			InstanceName:   s.instanceName,
			ApplicationURL: s.applicationURL,
			Movie:          &mCopy,
			MovieFile:      &mfCopy,
			IsUpgrade:      hadExistingFile,
			Timestamp:      s.nowFn().UTC(),
		})
		s.publishEvent(EventMovieFile, EventActionCreated, mfCopy)
		s.triggerMovieImported(movie.ID)
	}

	return 1, err
}

// RefreshMovies refreshes TMDB/provider metadata for the given movie IDs, or all movies when empty.
func (s *Service) RefreshMovies(ctx context.Context, movieIDs []int64) (int, error) {
	if s.library == nil {
		return 0, errors.New("library service is not configured")
	}
	if len(movieIDs) == 0 {
		all, err := s.library.ListMovies(ctx)
		if err != nil {
			return 0, err
		}
		movieIDs = make([]int64, 0, len(all))
		for _, m := range all {
			movieIDs = append(movieIDs, m.ID)
		}
	}

	refreshed := 0
	for _, id := range movieIDs {
		updated, err := s.library.RefreshMovie(ctx, id)
		if err != nil {
			return refreshed, err
		}
		refreshed++
		s.publishEvent(EventMovie, EventActionUpdated, updated)
	}
	return refreshed, nil
}

// RescanMovies reconciles disk files and MediaInfo for the given movie IDs, or all movies when empty.
func (s *Service) RescanMovies(ctx context.Context, movieIDs []int64) (int, error) {
	imp, err := s.buildImporter(ctx)
	if err != nil {
		return 0, err
	}

	if len(movieIDs) == 0 {
		rows, lerr := s.store.ReadQueries().ListMovies(ctx)
		if lerr != nil {
			return 0, fmt.Errorf("list movies for rescan: %w", lerr)
		}
		movieIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			movieIDs = append(movieIDs, r.ID)
		}
	}

	rescanned := 0
	var skipped []error
	var kept []string
	for _, id := range movieIDs {
		res, rerr := imp.RescanMovie(ctx, id)
		if errors.Is(rerr, importer.ErrLegacyCleanupPending) {
			// Left for the user and reported; the others are still rescanned.
			skipped = append(skipped, fmt.Errorf("movie %d: %w", id, rerr))
			continue
		}
		if rerr != nil {
			return rescanned, rescanOutcome(append(skipped, rerr), kept)
		}
		rescanned++
		for _, p := range res.Kept {
			kept = append(kept, fmt.Sprintf("movie %d: kept %s", id, keptProblem(p)))
		}
		if len(res.Added) > 0 || len(res.Updated) > 0 || len(res.Removed) > 0 {
			s.publishEvent(EventMovieFile, EventActionSync, res)
		}
	}
	return rescanned, rescanOutcome(skipped, kept)
}

// RescanKept is what a rescan that otherwise succeeded kept on purpose and
// tells the user about: files it left, such as pre-journal backups. It is
// not a failure.
type RescanKept struct{ Notes []string }

func (k *RescanKept) Error() string { return strings.Join(k.Notes, "; ") }

// rescanOutcome is a rescan's error: its failures with what it kept, or,
// with no failures, only the *RescanKept.
func rescanOutcome(failures []error, kept []string) error {
	var k error
	if len(kept) > 0 {
		k = &RescanKept{Notes: kept}
	}
	if len(failures) == 0 {
		return k
	}
	return errors.Join(append(failures, k)...)
}

// rescanResult is a rescan command's result: its count, and what it kept,
// for a rescan that succeeded; how many it rescanned and why not all, for
// one that skipped some or stopped.
func rescanResult(count int, noun string, err error) (string, error) {
	msg := fmt.Sprintf("Rescanned %d %s", count, noun)
	var kept *RescanKept
	if errors.As(err, &kept) && error(kept) == err {
		return msg + "; " + kept.Error(), nil
	}
	if err != nil {
		return "", fmt.Errorf("rescanned %d %s; not all were rescanned: %w", count, noun, err)
	}
	return msg, nil
}

// Housekeeping purges expired metadata cache entries and prunes old terminal
// commands. The root-wide temp-file sweep runs at startup instead of during
// Housekeeping, so it does not race with an active import.
func (s *Service) Housekeeping(ctx context.Context) (HousekeepingResult, error) {
	now := s.nowFn().UTC()
	var res HousekeepingResult

	deletedCache, err := s.store.WriteQueries().DeleteExpiredMetadataCache(ctx, now.Format(time.RFC3339))
	if err != nil {
		return res, fmt.Errorf("purge expired metadata cache: %w", err)
	}
	res.ExpiredCacheDeleted = deletedCache

	cutoff := now.Add(-s.commandRetention)
	prunedCmds, err := s.store.WriteQueries().PruneCompletedCommands(ctx, sql.NullString{
		String: cutoff.Format(time.RFC3339Nano),
		Valid:  true,
	})
	if err != nil {
		return res, fmt.Errorf("prune old commands: %w", err)
	}
	res.OldCommandsPruned = prunedCmds
	return res, nil
}

// RefreshSeries refreshes metadata and episodes for seriesIDs, or all series when empty.
func (s *Service) RefreshSeries(ctx context.Context, seriesIDs []int64) (int, error) {
	if s.seriesService == nil {
		if len(seriesIDs) == 0 {
			return 0, nil
		}
		return 0, errors.New("series service is not configured")
	}

	if len(seriesIDs) == 0 {
		rows, err := s.store.ReadQueries().ListSeries(ctx)
		if err != nil {
			return 0, fmt.Errorf("list series for refresh: %w", err)
		}
		seriesIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			seriesIDs = append(seriesIDs, r.ID)
		}
	}

	refreshed := 0
	for _, id := range seriesIDs {
		updated, err := s.seriesService.Refresh(ctx, id)
		if err != nil {
			return refreshed, err
		}
		refreshed++
		s.publishEvent(EventSeriesUpdated, EventActionUpdated, updated)
	}
	return refreshed, nil
}

// RescanSeries reconciles disk episode files and MediaInfo for seriesIDs, or all series when empty.
func (s *Service) RescanSeries(ctx context.Context, seriesIDs []int64) (int, error) {
	imp, err := s.buildTVImporter(ctx)
	if err != nil {
		return 0, err
	}

	if len(seriesIDs) == 0 {
		rows, lerr := s.store.ReadQueries().ListSeries(ctx)
		if lerr != nil {
			return 0, fmt.Errorf("list series for rescan: %w", lerr)
		}
		seriesIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			seriesIDs = append(seriesIDs, r.ID)
		}
	}

	rescanned := 0
	var failures []error
	var kept []string
	for _, id := range seriesIDs {
		row, gerr := s.store.ReadQueries().GetSeries(ctx, id)
		if gerr != nil {
			if errors.Is(gerr, sql.ErrNoRows) {
				return rescanned, rescanOutcome(append(failures, fmt.Errorf("series %d not found", id)), kept)
			}
			return rescanned, rescanOutcome(append(failures, fmt.Errorf("get series %d: %w", id, gerr)), kept)
		}
		ser, cerr := seriesFromSQLC(row)
		if cerr != nil {
			return rescanned, rescanOutcome(append(failures, cerr), kept)
		}
		res, rerr := imp.RescanSeries(ctx, ser)
		if errors.Is(rerr, importer.ErrLegacyCleanupPending) {
			// Left for the user and reported; the others are still rescanned.
			failures = append(failures, fmt.Errorf("series %d: %w", id, rerr))
			continue
		}
		if rerr != nil {
			return rescanned, rescanOutcome(append(failures, rerr), kept)
		}
		rescanned++
		for _, p := range res.Kept {
			kept = append(kept, fmt.Sprintf("series %d: kept %s", id, keptProblem(p)))
		}
		if res.Added > 0 || res.Removed > 0 || res.Updated > 0 {
			s.publishEvent(EventEpisodeFile, EventActionSync, res)
			s.publishEvent(EventSeriesUpdated, EventActionSync, res)
		}
	}
	return rescanned, rescanOutcome(failures, kept)
}

// DownloadedEpisodesScan imports completed TV downloads for a given path or across download clients.
func (s *Service) DownloadedEpisodesScan(ctx context.Context, scanPath string, downloadClientID int64, importMode ...string) (int, error) {
	if strings.TrimSpace(scanPath) == "" {
		res, err := s.pollDownloadClients(ctx, downloadClientID)
		return res.Imported, err
	}

	_, seriesList, err := s.loadAllSeries(ctx)
	if err != nil {
		return 0, err
	}
	mappings, err := s.loadRemotePathMappings(ctx)
	if err != nil {
		return 0, err
	}
	allowedDirs := s.collectAllowedDirs("", mappings, s.allDiscoveredClientRoots(ctx, mappings))
	resolvedPath, _, err := importer.EnsureContainedInAny(allowedDirs, scanPath)
	if err != nil {
		return 0, err
	}

	title := filepath.Base(resolvedPath)
	series := matchTitleToSeries(title, seriesList)
	if series == nil {
		return 0, fmt.Errorf("unable to match %q to any library series", title)
	}

	settings, err := s.loadSettings(ctx)
	if err != nil {
		return 0, err
	}
	cfs, err := s.loadCustomFormatsByMediaType(ctx, domain.MediaTypeSeries)
	if err != nil {
		return 0, err
	}
	imp, err := s.buildTVImporter(ctx)
	if err != nil {
		return 0, err
	}

	var mode importer.TransferMode
	if len(importMode) > 0 {
		switch strings.ToLower(strings.TrimSpace(importMode[0])) {
		case "move":
			mode = importer.TransferModeMove
		case "copy":
			mode = importer.TransferModeCopy
		case "hardlink":
			mode = importer.TransferModeHardlink
		}
	}

	seriesDir := s.resolveTVSeriesDir(ctx, *series, settings.tvNaming)

	validateCandidates := func(candidates []importer.EpisodeCandidateAssessment) error {
		return s.validateTVImportFreeSpace(*series, seriesDir, settings.tvMediaManagement, mode, domain.ProtocolTorrent, false, candidates)
	}

	impRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:              *series,
		SourcePath:          resolvedPath,
		SourcePathIsLocal:   true,
		SceneName:           title,
		Mode:                mode,
		Naming:              settings.tvNaming,
		CustomFormats:       cfs,
		ExtraFileExtensions: settings.tvMediaManagement.extraFileExtensions,
		AllowedDownloadDirs: allowedDirs,
		Protocol:            domain.ProtocolTorrent,
		ValidateCandidates:  validateCandidates,
	})
	// What the committed videos left (subtitles not installed, files the
	// journal kept) is reported with any error, which comes first; with
	// none, the scan succeeded and says what it left (*ScanNotices).
	var notices []string
	for _, msg := range notInstalledNotices(impRes) {
		notices = append(notices, msg.Messages...)
	}
	if err != nil {
		if impRes != nil && len(impRes.ImportedFiles) > 0 {
			s.emitTVImportEffects(ctx, *series, impRes, "", "", s.nowFn().UTC())
		}
		errs := []error{err}
		for _, n := range notices {
			errs = append(errs, errors.New(n))
		}
		return 0, errors.Join(errs...)
	}

	if !impRes.AlreadyImported {
		s.emitTVImportEffects(ctx, *series, impRes, "", "", s.nowFn().UTC())
	}
	if len(notices) > 0 {
		return len(impRes.ImportedFiles), &ScanNotices{Notes: notices}
	}
	return len(impRes.ImportedFiles), nil
}

// keptProblem describes a file a rescan kept: the journal op that kept it,
// or, for a file no op names, its path and why.
func keptProblem(p fsjournal.Problem) string {
	if p.GroupID == "" {
		return fmt.Sprintf("%q: %s", p.Path, p.Reason)
	}
	return p.String()
}

// ScanNotices is what a downloaded-episodes scan that succeeded left in the
// download and tells the user about: subtitles it could not install and
// files the journal kept. It is not a failure.
type ScanNotices struct{ Notes []string }

func (n *ScanNotices) Error() string { return strings.Join(n.Notes, "; ") }
