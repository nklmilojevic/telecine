package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// RenameFiles renames the specified movie file IDs (or all files of movieID when fileIDs is empty)
// using the configured organizer StandardMovieFormat.
func (s *Service) RenameFiles(ctx context.Context, movieID int64, fileIDs []int64) (int, error) {
	if movieID <= 0 {
		return 0, errors.New("movieId is required")
	}

	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Movie(movieID))
	if err != nil {
		return 0, err
	}
	defer lock.Unlock()
	_, movieByID, _, err := s.loadMovies(ctx)
	if err != nil {
		return 0, err
	}
	movie, ok := movieByID[movieID]
	if !ok {
		return 0, fmt.Errorf("movie %d not found", movieID)
	}

	_, roots, seriesRoots, err := s.loadRootFolderLists(ctx)
	if err != nil {
		return 0, err
	}
	settings, err := s.loadSettings(ctx)
	if err != nil {
		return 0, err
	}
	qDefs, err := s.loadQualityDefinitions(ctx)
	if err != nil {
		return 0, err
	}
	cfs, err := s.loadCustomFormats(ctx)
	if err != nil {
		return 0, err
	}

	naming := settings.naming
	naming.RenameMovies = true
	builder := organizer.NewBuilder(naming, organizer.Options{
		QualityDefinitions: qDefs,
	})

	movieDir := strings.TrimSpace(movie.Path)
	if movieDir == "" {
		baseRoot := strings.TrimSpace(movie.RootFolderPath)
		if baseRoot == "" && len(roots) > 0 {
			baseRoot = roots[0]
		}
		movieDir = filepath.Join(baseRoot, builder.BuildFolderName(movie))
	}
	resolvedMovieDir, matchedRoot, err := importer.EnsureContainedInMovieRoots(roots, seriesRoots, movieDir)
	if err != nil {
		return 0, err
	}

	imp, err := s.buildImporter(ctx)
	if err != nil {
		return 0, err
	}
	j := imp.Journal(matchedRoot)
	// A rename whose group did not finish is completed first, so its files
	// are read where it left them.
	if err := settleRenames(ctx, j, lock); err != nil {
		return 0, err
	}
	fileRows, err := s.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return 0, fmt.Errorf("list movie files for movie %d: %w", movieID, err)
	}

	wanted := make(map[int64]struct{}, len(fileIDs))
	for _, id := range fileIDs {
		wanted[id] = struct{}{}
	}

	cfEval := customformat.NewEvaluator()
	renamed := 0
	var failure error
	var renamedFiles []domain.MovieFile

	for _, row := range fileRows {
		if len(wanted) > 0 {
			if _, ok := wanted[row.ID]; !ok {
				continue
			}
		}

		mf, convErr := movieFileFromSQLC(row)
		if convErr != nil {
			failure = convErr
			break
		}

		currentPath := strings.TrimSpace(mf.Path)
		if currentPath == "" && mf.RelativePath != "" {
			currentPath = filepath.Join(resolvedMovieDir, filepath.FromSlash(mf.RelativePath))
		}
		resolvedCurrent, cerr := importer.EnsureContained(matchedRoot, currentPath)
		if cerr != nil {
			failure = cerr
			break
		}
		// The file may be in a series root below the movie's folder: it
		// is classified, as its folder and its destination are, so it is
		// never moved out of that root.
		if _, _, cerr := importer.EnsureContainedInMovieRoots(roots, seriesRoots, resolvedCurrent); cerr != nil {
			failure = cerr
			break
		}

		var matchedCFs []domain.CustomFormat
		if len(cfs) > 0 {
			input := customformat.Input{
				SimpleReleaseTitle: parser.SimplifyTitle(mf.SceneName),
				Quality:            mf.Quality,
				Languages:          mf.Languages,
				OriginalLanguage:   movie.OriginalLanguage,
				Year:               movie.Year,
				ReleaseGroup:       mf.ReleaseGroup,
				Edition:            mf.Edition,
				IndexerFlags:       mf.IndexerFlags,
				Size:               mf.Size,
			}
			if m, eerr := cfEval.Calculate(cfs, input); eerr == nil {
				matchedCFs = m
			}
		}

		movieForBuild := movie
		movieForBuild.Path = resolvedMovieDir
		ext := filepath.Ext(resolvedCurrent)
		subs, conflict, linked, dependent, serr := ownedSubtitles(resolvedCurrent)
		if serr != nil {
			failure = serr
			break
		}
		budget := nameBudget(ext, subs)
		// The movie's folder is always in the path: a name with no room
		// left beside its subtitles is the file name withExtension finds
		// empty.
		rawDest, derr := withExtension(builder.BuildFilePath(movieForBuild, mf, budget, matchedCFs), budget, ext)
		if derr != nil {
			failure = derr
			break
		}
		resolvedDest, derr := importer.EnsureContained(matchedRoot, rawDest)
		if derr != nil {
			failure = derr
			break
		}
		// Naming may put the file in a series root below the movie's
		// folder: the file is classified, as its folder was.
		if _, _, derr := importer.EnsureContainedInMovieRoots(roots, seriesRoots, resolvedDest); derr != nil {
			failure = derr
			break
		}
		if filepath.Clean(resolvedDest) == filepath.Clean(resolvedCurrent) {
			continue
		}
		if conflict := renameConflict(resolvedCurrent, resolvedDest, conflict, linked, dependent); conflict != nil {
			failure = conflict
			break
		}

		rel, err := filepath.Rel(resolvedMovieDir, resolvedDest)
		if err != nil {
			failure = err
			break
		}
		oldRel := mf.RelativePath
		mf.Path = resolvedDest
		mf.RelativePath = filepath.ToSlash(rel)

		now := s.nowFn().UTC()
		committed, err := renameWithSubtitles(ctx, j, lock, resolvedCurrent, resolvedDest, subs, func(q *sqlc.Queries) error {
			qualJSON, merr := json.Marshal(mf.Quality)
			if merr != nil {
				return merr
			}
			langJSON, merr := json.Marshal(mf.Languages)
			if merr != nil {
				return merr
			}
			var miNull sql.NullString
			if mf.MediaInfo != nil {
				miBytes, merr := json.Marshal(mf.MediaInfo)
				if merr != nil {
					return merr
				}
				miNull = sql.NullString{String: string(miBytes), Valid: true}
			}

			updatedRow, uerr := q.UpdateMovieFile(ctx, sqlc.UpdateMovieFileParams{
				RelativePath:     mf.RelativePath,
				Path:             mf.Path,
				Size:             mf.Size,
				OriginalFilePath: mf.OriginalFilePath,
				SceneName:        mf.SceneName,
				ReleaseGroup:     mf.ReleaseGroup,
				Edition:          mf.Edition,
				QualityJson:      string(qualJSON),
				LanguagesJson:    string(langJSON),
				IndexerFlags:     int64(mf.IndexerFlags),
				MediaInfoJson:    miNull,
				ID:               mf.ID,
			})
			if uerr != nil {
				return fmt.Errorf("update renamed movie_file %d: %w", mf.ID, uerr)
			}
			umf, convErr := movieFileFromSQLC(updatedRow)
			if convErr != nil {
				return convErr
			}
			mf = umf

			dataBytes, merr := json.Marshal(map[string]string{
				"sourcePath":         resolvedCurrent,
				"sourceRelativePath": oldRel,
				"path":               resolvedDest,
				"relativePath":       mf.RelativePath,
			})
			if merr != nil {
				return merr
			}
			sourceTitle := mf.SceneName
			if strings.TrimSpace(sourceTitle) == "" {
				sourceTitle = filepath.Base(resolvedCurrent)
			}
			_, herr := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
				MovieID:       sql.NullInt64{Int64: movie.ID, Valid: true},
				SourceTitle:   sourceTitle,
				QualityJson:   string(qualJSON),
				LanguagesJson: string(langJSON),
				EventType:     string(domain.HistoryEventRenamed),
				DownloadID:    "",
				DataJson:      string(dataBytes),
				Date:          now.Format(time.RFC3339Nano),
			})
			return herr
		})
		if committed {
			renamed++
			renamedFiles = append(renamedFiles, mf)
			s.publishEvent(EventMovieFile, EventActionUpdated, mf)
		}
		if err != nil {
			failure = err
			break
		}
	}
	// Notifiers may be slow; nothing below changes files.
	lock.Unlock()

	if renamed > 0 {
		mCopy := movie
		mfCopy := renamedFiles[len(renamedFiles)-1]
		s.dispatchNotification(ctx, notify.Event{
			Type:           notify.EventRename,
			InstanceName:   s.instanceName,
			ApplicationURL: s.applicationURL,
			Movie:          &mCopy,
			MovieFile:      &mfCopy,
			Timestamp:      s.nowFn().UTC(),
		})
	}

	return renamed, failure
}

// RenameMovies renames all files for the specified movie IDs, or all movies when empty.
func (s *Service) RenameMovies(ctx context.Context, movieIDs []int64) (int, error) {
	if len(movieIDs) == 0 {
		rows, err := s.store.ReadQueries().ListMovies(ctx)
		if err != nil {
			return 0, fmt.Errorf("list movies for rename: %w", err)
		}
		movieIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			movieIDs = append(movieIDs, r.ID)
		}
	}

	total := 0
	for _, id := range movieIDs {
		n, err := s.RenameFiles(ctx, id, nil)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// RenameSeries renames episode files for seriesIDs (or all series when empty), optionally restricted to fileIDs.
func (s *Service) RenameSeries(ctx context.Context, seriesIDs []int64, fileIDs []int64) (int, error) {
	if len(seriesIDs) == 0 {
		rows, err := s.store.ReadQueries().ListSeries(ctx)
		if err != nil {
			return 0, fmt.Errorf("list series for rename: %w", err)
		}
		seriesIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			seriesIDs = append(seriesIDs, r.ID)
		}
	}

	total := 0
	for _, id := range seriesIDs {
		n, err := s.renameSeriesFiles(ctx, id, fileIDs)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *Service) renameSeriesFiles(ctx context.Context, seriesID int64, fileIDs []int64) (int, error) {
	if seriesID <= 0 {
		return 0, errors.New("seriesId is required")
	}
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(seriesID))
	if err != nil {
		return 0, err
	}
	defer lock.Unlock()

	seriesByID, _, err := s.loadAllSeries(ctx)
	if err != nil {
		return 0, err
	}
	series, ok := seriesByID[seriesID]
	if !ok {
		return 0, fmt.Errorf("series %d not found", seriesID)
	}

	roots, err := s.loadSeriesRootFolders(ctx, series)
	if err != nil {
		return 0, err
	}
	settings, err := s.loadSettings(ctx)
	if err != nil {
		return 0, err
	}
	qDefs, err := s.loadQualityDefinitions(ctx)
	if err != nil {
		return 0, err
	}
	cfs, err := s.loadCustomFormatsByMediaType(ctx, domain.MediaTypeSeries)
	if err != nil {
		return 0, err
	}

	naming := settings.tvNaming
	naming.RenameEpisodes = true
	tvBuilder := organizer.NewTVBuilder(naming, organizer.TVOptions{
		QualityDefinitions: qDefs,
	})

	seriesDir := strings.TrimSpace(series.Path)
	if seriesDir == "" {
		baseRoot := strings.TrimSpace(series.RootFolderPath)
		if baseRoot == "" && len(roots) > 0 {
			baseRoot = roots[0]
		}
		seriesDir = filepath.Join(baseRoot, tvBuilder.GetSeriesFolder(series))
	}
	resolvedSeriesDir, matchedRoot, err := importer.EnsureContainedInAny(roots, seriesDir)
	if err != nil {
		return 0, err
	}

	imp, err := s.buildTVImporter(ctx)
	if err != nil {
		return 0, err
	}
	j := imp.Journal(matchedRoot)
	// A rename whose group did not finish is completed first, so its files
	// are read where it left them.
	if err := settleRenames(ctx, j, lock); err != nil {
		return 0, err
	}
	fileRows, err := s.store.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesID)
	if err != nil {
		return 0, fmt.Errorf("list episode files for series %d: %w", seriesID, err)
	}
	epRows, err := s.store.ReadQueries().ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return 0, fmt.Errorf("list episodes for series %d: %w", seriesID, err)
	}
	epsByFileID := make(map[int64][]domain.Episode)
	for _, er := range epRows {
		ep := episodeFromSQLC(er)
		if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
			epsByFileID[*ep.EpisodeFileID] = append(epsByFileID[*ep.EpisodeFileID], ep)
		}
	}

	wanted := make(map[int64]struct{}, len(fileIDs))
	for _, id := range fileIDs {
		wanted[id] = struct{}{}
	}

	cfEval := customformat.NewEvaluator()
	renamed := 0
	var failure error
	var renamedFiles []domain.EpisodeFile

	for _, row := range fileRows {
		if len(wanted) > 0 {
			if _, ok := wanted[row.ID]; !ok {
				continue
			}
		}

		ef, convErr := episodeFileFromSQLC(row)
		if convErr != nil {
			failure = convErr
			break
		}
		linkedEps := epsByFileID[ef.ID]
		if len(linkedEps) == 0 {
			continue
		}

		currentPath := strings.TrimSpace(ef.Path)
		if currentPath == "" && ef.RelativePath != "" {
			currentPath = filepath.Join(resolvedSeriesDir, filepath.FromSlash(ef.RelativePath))
		}
		resolvedCurrent, cerr := importer.EnsureContained(matchedRoot, currentPath)
		if cerr != nil {
			failure = cerr
			break
		}

		var matchedCFs []domain.CustomFormat
		if len(cfs) > 0 {
			input := customformat.Input{
				SimpleReleaseTitle: parser.SimplifyTitle(ef.SceneName),
				Quality:            ef.Quality,
				Languages:          ef.Languages,
				OriginalLanguage:   series.OriginalLanguage,
				Year:               series.Year,
				ReleaseGroup:       ef.ReleaseGroup,
				IndexerFlags:       ef.IndexerFlags,
				Size:               ef.Size,
			}
			if m, eerr := cfEval.Calculate(cfs, input); eerr == nil {
				matchedCFs = m
			}
		}

		seriesForBuild := series
		seriesForBuild.Path = resolvedSeriesDir
		ext := filepath.Ext(resolvedCurrent)
		subs, conflict, linked, dependent, serr := ownedSubtitles(resolvedCurrent)
		if serr != nil {
			failure = serr
			break
		}
		budget := nameBudget(ext, subs)
		rawDest := tvBuilder.BuildFilePath(linkedEps, seriesForBuild, ef, budget, matchedCFs)
		if strings.TrimSpace(rawDest) == "" {
			if budget != ext && strings.TrimSpace(tvBuilder.BuildFilePath(linkedEps, seriesForBuild, ef, ext, matchedCFs)) != "" {
				// The name fits the video, not its longest subtitle.
				failure = fmt.Errorf("the naming format leaves no room for %q's name beside its subtitles", resolvedCurrent)
				break
			}
			continue
		}
		rawDest, derr := withExtension(rawDest, budget, ext)
		if derr != nil {
			failure = derr
			break
		}
		resolvedDest, derr := importer.EnsureContained(matchedRoot, rawDest)
		if derr != nil {
			failure = derr
			break
		}
		if filepath.Clean(resolvedDest) == filepath.Clean(resolvedCurrent) {
			continue
		}
		if conflict := renameConflict(resolvedCurrent, resolvedDest, conflict, linked, dependent); conflict != nil {
			failure = conflict
			break
		}

		rel, err := filepath.Rel(resolvedSeriesDir, resolvedDest)
		if err != nil {
			failure = err
			break
		}
		oldRel := ef.RelativePath
		ef.Path = resolvedDest
		ef.RelativePath = filepath.ToSlash(rel)

		now := s.nowFn().UTC()
		committed, err := renameWithSubtitles(ctx, j, lock, resolvedCurrent, resolvedDest, subs, func(q *sqlc.Queries) error {
			qualJSON, merr := json.Marshal(ef.Quality)
			if merr != nil {
				return merr
			}
			langJSON, merr := json.Marshal(ef.Languages)
			if merr != nil {
				return merr
			}
			var miNull sql.NullString
			if ef.MediaInfo != nil {
				miBytes, merr := json.Marshal(ef.MediaInfo)
				if merr != nil {
					return merr
				}
				miNull = sql.NullString{String: string(miBytes), Valid: true}
			}

			updatedRow, uerr := q.UpdateEpisodeFile(ctx, sqlc.UpdateEpisodeFileParams{
				SeasonNumber:     int64(ef.SeasonNumber),
				RelativePath:     ef.RelativePath,
				Path:             ef.Path,
				Size:             ef.Size,
				OriginalFilePath: ef.OriginalFilePath,
				SceneName:        ef.SceneName,
				ReleaseGroup:     ef.ReleaseGroup,
				QualityJson:      string(qualJSON),
				LanguagesJson:    string(langJSON),
				IndexerFlags:     int64(ef.IndexerFlags),
				MediaInfoJson:    miNull,
				ID:               ef.ID,
			})
			if uerr != nil {
				return fmt.Errorf("update renamed episode_file %d: %w", ef.ID, uerr)
			}
			uef, convErr := episodeFileFromSQLC(updatedRow)
			if convErr != nil {
				return convErr
			}
			ef = uef

			dataBytes, merr := json.Marshal(map[string]string{
				"sourcePath":         resolvedCurrent,
				"sourceRelativePath": oldRel,
				"path":               resolvedDest,
				"relativePath":       ef.RelativePath,
			})
			if merr != nil {
				return merr
			}
			sourceTitle := ef.SceneName
			if strings.TrimSpace(sourceTitle) == "" {
				sourceTitle = filepath.Base(resolvedCurrent)
			}
			for _, ep := range linkedEps {
				if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
					SeriesID:      sql.NullInt64{Int64: series.ID, Valid: true},
					EpisodeID:     sql.NullInt64{Int64: ep.ID, Valid: true},
					SourceTitle:   sourceTitle,
					QualityJson:   string(qualJSON),
					LanguagesJson: string(langJSON),
					EventType:     string(domain.HistoryEventRenamed),
					DownloadID:    "",
					DataJson:      string(dataBytes),
					Date:          now.Format(time.RFC3339Nano),
				}); herr != nil {
					return herr
				}
			}
			return nil
		})
		if committed {
			renamed++
			renamedFiles = append(renamedFiles, ef)
			s.publishEvent(EventEpisodeFile, EventActionUpdated, ef)
		}
		if err != nil {
			failure = err
			break
		}
	}
	// Notifiers may be slow; nothing below changes files. A failure above
	// still tells of the renames committed before it.
	lock.Unlock()

	if renamed > 0 {
		sCopy := series
		efCopy := renamedFiles[len(renamedFiles)-1]
		s.publishEvent(EventSeriesUpdated, EventActionUpdated, sCopy)
		s.dispatchNotification(ctx, notify.Event{
			Type:           notify.EventRename,
			InstanceName:   s.instanceName,
			ApplicationURL: s.applicationURL,
			Series:         &sCopy,
			EpisodeFile:    &efCopy,
			Timestamp:      s.nowFn().UTC(),
		})
	}

	return renamed, failure
}
