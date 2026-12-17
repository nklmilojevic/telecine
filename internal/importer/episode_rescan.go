package importer

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// RescanSeries reconciles a series directory on disk with SQLite episode_files and episodes,
// removing vanished episode_files (and clearing episodes.episode_file_id), lazily probing missing
// MediaInfo on existing files, and indexing newly discovered episode files on disk.
func (imp *Importer) RescanSeries(ctx context.Context, series domain.Series) (_ *RescanSeriesResult, retErr error) {
	if imp.store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidConfiguration)
	}
	if series.ID <= 0 {
		return nil, fmt.Errorf("%w: invalid series id %d", ErrSeriesNotFound, series.ID)
	}

	lock, lockErr := fsjournal.LockMedia(ctx, imp.store, fsjournal.Series(series.ID))
	if lockErr != nil {
		return nil, lockErr
	}
	defer lock.Unlock()

	now := imp.cfg.Clock().UTC()

	seriesRow, err := imp.store.ReadQueries().GetSeries(ctx, series.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %d", ErrSeriesNotFound, series.ID)
		}
		return nil, fmt.Errorf("get series %d: %w", series.ID, err)
	}
	mergedSeries := mergeSeriesWithDB(seriesFromSQLC(seriesRow), series)
	if err := imp.checkLegacyCleanupConverted(ctx, fsjournal.Series(mergedSeries.ID)); err != nil {
		return nil, err
	}

	seriesDir, matchedRoot, err := imp.resolveSeriesDestinationDir(ctx, mergedSeries, domain.DefaultTVNamingConfig())
	if err != nil {
		return nil, err
	}

	existingRows, err := imp.store.ReadQueries().ListEpisodeFilesBySeries(ctx, mergedSeries.ID)
	if err != nil {
		return nil, fmt.Errorf("list episode files: %w", err)
	}
	episodeRows, err := imp.store.ReadQueries().ListEpisodesBySeries(ctx, mergedSeries.ID)
	if err != nil {
		return nil, fmt.Errorf("list episodes: %w", err)
	}
	episodes := make([]domain.Episode, 0, len(episodeRows))
	for _, r := range episodeRows {
		episodes = append(episodes, episodeFromSQLC(r))
	}

	// Finish any interrupted import first, so no half-applied group is
	// mistaken for library content.
	settled, err := imp.journal([]string{matchedRoot}).Settle(ctx, lock)
	if err != nil {
		return nil, settleFailed(settled, err)
	}
	// Settling closed what it refused, so no later rescan reports it: a
	// rescan that fails from here on reports it with its failure.
	defer func() {
		if retErr != nil {
			retErr = settleFailed(settled, retErr)
		}
	}()

	diskFiles := make(map[string]os.FileInfo)
	if _, statErr := os.Stat(seriesDir); statErr == nil {
		walkErr := filepath.WalkDir(seriesDir, func(entryPath string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			resolved, cerr := EnsureContained(seriesDir, entryPath)
			if cerr != nil {
				return cerr
			}
			if d.IsDir() {
				if fsjournal.IsHoldDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), fsjournal.TempFileSuffix) || strings.HasSuffix(d.Name(), BackupFileSuffix) || !IsVideoFile(resolved) {
				return nil
			}
			info, serr := os.Stat(resolved)
			if serr != nil {
				return serr
			}
			diskFiles[filepath.Clean(resolved)] = info
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("stat series dir %q: %w", seriesDir, statErr)
	}

	type pendingCreate struct {
		file     domain.EpisodeFile
		episodes []domain.Episode
	}

	seenDisk := make(map[string]bool)
	var toDelete []int64
	var toUpdate []domain.EpisodeFile
	var toCreate []pendingCreate
	existingCount := 0
	kept := slices.Clone(settled.Problems)

	backupsOf := make(recoveryBackups)
	for _, row := range existingRows {
		existingPath := storedRowPath(row.Path, row.RelativePath, seriesDir)
		// A pre-journal backup beside the row's path means an old import
		// stopped half way: the row's file may be the backup. Neither it
		// nor the row is touched; the user is told (I6).
		if existingPath != "" {
			backups, berr := backupsOf.of(existingPath)
			if berr != nil {
				return nil, fmt.Errorf("look for legacy backups of %q: %w", existingPath, berr)
			}
			if len(backups) > 0 {
				seenDisk[filepath.Clean(existingPath)] = true
				for _, b := range backups {
					kept = append(kept, fsjournal.Problem{Path: b.path, Reason: fmt.Sprintf("pre-journal backup of %q (episode file %d); left for the user", existingPath, row.ID)})
				}
				continue
			}
		}
		var info os.FileInfo
		var onDisk bool
		var resolvedExisting string
		if existingPath != "" {
			if resolved, cerr := EnsureContained(seriesDir, existingPath); cerr == nil {
				resolvedExisting = resolved
				info, onDisk = diskFiles[filepath.Clean(resolvedExisting)]
				if onDisk {
					seenDisk[filepath.Clean(resolvedExisting)] = true
				}
			}
		}

		if !onDisk {
			toDelete = append(toDelete, row.ID)
			continue
		}

		existingCount++
		ef, convErr := episodeFileFromSQLC(row)
		if convErr != nil {
			return nil, convErr
		}
		needsProbe := ef.MediaInfo == nil ||
			!row.MediaInfoJson.Valid ||
			strings.TrimSpace(row.MediaInfoJson.String) == "" ||
			ef.MediaInfo.SchemaRevision < mediainfo.CurrentSchemaRevision
		if imp.prober != nil && (needsProbe || ef.Size != info.Size()) {
			mi, perr := imp.prober.Probe(ctx, resolvedExisting)
			if perr != nil {
				return nil, fmt.Errorf("probe existing episode file %q: %w", resolvedExisting, perr)
			}
			ef.MediaInfo = mi
			ef.Size = info.Size()
			ef.Path = resolvedExisting
			if rel, rerr := filepath.Rel(seriesDir, resolvedExisting); rerr == nil {
				ef.RelativePath = filepath.ToSlash(rel)
			}
			toUpdate = append(toUpdate, ef)
		}
	}

	subtitleBackups, err := missingFileBackups(existingRows, seriesDir, kept)
	if err != nil {
		return nil, err
	}
	kept = append(kept, subtitleBackups...)

	untrackedPaths := make([]string, 0, len(diskFiles))
	for diskPath := range diskFiles {
		if !seenDisk[diskPath] {
			untrackedPaths = append(untrackedPaths, diskPath)
		}
	}
	sort.Strings(untrackedPaths)

	for _, diskPath := range untrackedPaths {
		info := diskFiles[diskPath]
		parsed := parser.ParseEpisodePath(diskPath)
		if parsed == nil || !hasParsedEpisodeTarget(parsed) {
			continue
		}
		matched := matchEpisodes(mergedSeries, episodes, parsed, decision.PreferCanonicalNumbering)
		if len(matched) == 0 {
			continue
		}

		var mi *domain.MediaInfo
		if imp.prober != nil {
			probed, perr := imp.prober.Probe(ctx, diskPath)
			if perr != nil {
				return nil, fmt.Errorf("probe discovered episode file %q: %w", diskPath, perr)
			}
			mi = probed
		}

		rel, rerr := filepath.Rel(seriesDir, diskPath)
		if rerr != nil {
			return nil, rerr
		}
		ef := parseMetadataForEpisodeFile(mergedSeries.ID, matched[0].SeasonNumber, diskPath, rel, info.Size(), mi, parsed, now)
		toCreate = append(toCreate, pendingCreate{
			file:     ef,
			episodes: matched,
		})
	}

	result := &RescanSeriesResult{
		SeriesID: mergedSeries.ID,
		Added:    len(toCreate),
		Removed:  len(toDelete),
		Existing: existingCount,
		Updated:  len(toUpdate),
		Kept:     kept,
	}

	if len(toDelete) == 0 && len(toUpdate) == 0 && len(toCreate) == 0 {
		return result, nil
	}

	err = imp.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range toDelete {
			if cerr := q.ClearEpisodeFileID(ctx, sql.NullInt64{Int64: id, Valid: true}); cerr != nil {
				return fmt.Errorf("clear episode_file_id for vanished file %d: %w", id, cerr)
			}
			if derr := q.DeleteEpisodeFile(ctx, id); derr != nil {
				return fmt.Errorf("delete vanished episode file %d: %w", id, derr)
			}
		}
		for _, ef := range toUpdate {
			params, perr := updateEpisodeFileParams(ef)
			if perr != nil {
				return perr
			}
			if _, uerr := q.UpdateEpisodeFile(ctx, params); uerr != nil {
				return fmt.Errorf("update episode file %d: %w", ef.ID, uerr)
			}
		}
		for _, item := range toCreate {
			params, perr := createEpisodeFileParams(item.file)
			if perr != nil {
				return perr
			}
			created, cerr := q.CreateEpisodeFile(ctx, params)
			if cerr != nil {
				return fmt.Errorf("create discovered episode file %q: %w", item.file.Path, cerr)
			}
			for _, ep := range item.episodes {
				if serr := q.SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
					EpisodeFileID: sql.NullInt64{Int64: created.ID, Valid: true},
					ID:            ep.ID,
				}); serr != nil {
					return fmt.Errorf("link episode %d to discovered episode_file %d: %w", ep.ID, created.ID, serr)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (imp *Importer) resolveSeriesDestinationDir(ctx context.Context, series domain.Series, naming domain.TVNamingConfig) (seriesDir string, matchedRoot string, err error) {
	if hasDotDotSegment(series.RootFolderPath) {
		return "", "", fmt.Errorf("%w: series root folder path %q", ErrPathTraversal, series.RootFolderPath)
	}
	if hasDotDotSegment(series.Path) {
		return "", "", fmt.Errorf("%w: series path %q", ErrPathTraversal, series.Path)
	}

	roots, err := imp.effectiveSeriesRootFolders(ctx, series)
	if err != nil {
		return "", "", err
	}

	candidatePath := strings.TrimSpace(series.Path)
	if candidatePath == "" {
		baseRoot := strings.TrimSpace(series.RootFolderPath)
		if baseRoot == "" && len(roots) > 0 {
			baseRoot = roots[0]
		}
		folder := organizer.BuildSeriesFolderName(series, effectiveTVNaming(naming))
		if folder == "" {
			return "", "", fmt.Errorf("%w: cannot build series folder for series %d", ErrInvalidConfiguration, series.ID)
		}
		candidatePath = filepath.Join(baseRoot, folder)
	}

	if hasDotDotSegment(candidatePath) {
		return "", "", fmt.Errorf("%w: series path %q", ErrPathTraversal, candidatePath)
	}

	resolvedDir, matchedRoot, err := EnsureContainedInAny(roots, candidatePath)
	if err != nil {
		return "", "", err
	}
	return resolvedDir, matchedRoot, nil
}

func (imp *Importer) effectiveSeriesRootFolders(ctx context.Context, series domain.Series) ([]string, error) {
	rows, err := imp.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}

	var seriesRoots []string
	var allRoots []string
	seenAll := make(map[string]struct{})
	seenSeries := make(map[string]struct{})

	addUnique := func(dst *[]string, seen map[string]struct{}, p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		cleaned := filepath.Clean(p)
		if _, dup := seen[cleaned]; dup {
			return
		}
		seen[cleaned] = struct{}{}
		*dst = append(*dst, cleaned)
	}

	for _, r := range rows {
		addUnique(&allRoots, seenAll, r.Path)
		if strings.EqualFold(r.MediaType, string(domain.MediaTypeSeries)) {
			addUnique(&seriesRoots, seenSeries, r.Path)
		}
	}
	for _, p := range imp.cfg.RootFolders {
		addUnique(&allRoots, seenAll, p)
		addUnique(&seriesRoots, seenSeries, p)
	}

	if len(seriesRoots) > 0 {
		return seriesRoots, nil
	}
	if strings.TrimSpace(series.RootFolderPath) != "" {
		addUnique(&allRoots, seenAll, series.RootFolderPath)
	}
	if len(allRoots) == 0 {
		return nil, fmt.Errorf("%w: no root folders configured for series", ErrInvalidConfiguration)
	}
	return allRoots, nil
}

func parseMetadataForEpisodeFile(
	seriesID int64,
	seasonNumber int,
	diskPath string,
	relPath string,
	size int64,
	mi *domain.MediaInfo,
	parsed *domain.ParsedEpisodeInfo,
	now time.Time,
) domain.EpisodeFile {
	quality := domain.QualityModel{Quality: domain.QualityUnknown}
	langs := []domain.Language{domain.LanguageUnknown}
	var releaseGroup string
	if parsed != nil {
		quality = parsed.Quality
		if len(parsed.Languages) > 0 {
			langs = parsed.Languages
		}
		releaseGroup = parsed.ReleaseGroup
	}
	return domain.EpisodeFile{
		SeriesID:     seriesID,
		SeasonNumber: seasonNumber,
		RelativePath: filepath.ToSlash(relPath),
		Path:         diskPath,
		Size:         size,
		DateAdded:    now,
		SceneName:    strings.TrimSuffix(filepath.Base(diskPath), filepath.Ext(diskPath)),
		ReleaseGroup: releaseGroup,
		Quality:      quality,
		Languages:    langs,
		MediaInfo:    mi,
	}
}

func mergeSeriesWithDB(dbSeries, reqSeries domain.Series) domain.Series {
	out := dbSeries
	if reqSeries.TVDBID != 0 {
		out.TVDBID = reqSeries.TVDBID
	}
	if reqSeries.TMDBID != 0 {
		out.TMDBID = reqSeries.TMDBID
	}
	if reqSeries.IMDbID != "" {
		out.IMDbID = reqSeries.IMDbID
	}
	if reqSeries.TVMazeID != 0 {
		out.TVMazeID = reqSeries.TVMazeID
	}
	if strings.TrimSpace(reqSeries.Title) != "" {
		out.Title = reqSeries.Title
	}
	if reqSeries.OriginalTitle != "" {
		out.OriginalTitle = reqSeries.OriginalTitle
	}
	if reqSeries.Year != 0 {
		out.Year = reqSeries.Year
	}
	if reqSeries.Runtime != 0 {
		out.Runtime = reqSeries.Runtime
	}
	if reqSeries.SeriesType.Valid() {
		out.SeriesType = reqSeries.SeriesType
	}
	if strings.TrimSpace(reqSeries.Path) != "" {
		out.Path = reqSeries.Path
	}
	if strings.TrimSpace(reqSeries.RootFolderPath) != "" {
		out.RootFolderPath = reqSeries.RootFolderPath
	}
	if len(reqSeries.AlternateTitles) > 0 {
		out.AlternateTitles = reqSeries.AlternateTitles
	}
	return out
}

func seriesFromSQLC(row sqlc.Series) domain.Series {
	var firstAired *time.Time
	if row.FirstAired.Valid && strings.TrimSpace(row.FirstAired.String) != "" {
		if t, err := time.Parse(time.RFC3339Nano, row.FirstAired.String); err == nil {
			firstAired = &t
		}
	}
	addedAt, _ := time.Parse(time.RFC3339Nano, row.AddedAt)
	return domain.Series{
		ID:                row.ID,
		TVDBID:            int(row.TvdbID),
		TMDBID:            int(row.TmdbID),
		IMDbID:            row.ImdbID,
		TVMazeID:          int(row.TvmazeID),
		Title:             row.Title,
		OriginalTitle:     row.OriginalTitle,
		SortTitle:         row.SortTitle,
		CleanTitle:        row.CleanTitle,
		TitleSlug:         row.TitleSlug,
		Year:              int(row.Year),
		Overview:          row.Overview,
		Runtime:           int(row.Runtime),
		Network:           row.Network,
		AirTime:           row.AirTime,
		Certification:     row.Certification,
		Status:            domain.SeriesStatus(row.Status),
		SeriesType:        domain.SeriesType(row.SeriesType),
		Monitored:         row.Monitored != 0,
		SeasonFolder:      row.SeasonFolder != 0,
		UseSceneNumbering: row.UseSceneNumbering != 0,
		Path:              row.Path,
		RootFolderPath:    row.RootFolderPath,
		QualityProfileID:  row.QualityProfileID,
		FirstAired:        firstAired,
		AddedAt:           addedAt,
	}
}

func episodeFromSQLC(row sqlc.Episode) domain.Episode {
	var absNum *int
	if row.AbsoluteEpisodeNumber.Valid {
		v := int(row.AbsoluteEpisodeNumber.Int64)
		absNum = &v
	}
	var sceneSeason *int
	if row.SceneSeasonNumber.Valid {
		v := int(row.SceneSeasonNumber.Int64)
		sceneSeason = &v
	}
	var sceneEp *int
	if row.SceneEpisodeNumber.Valid {
		v := int(row.SceneEpisodeNumber.Int64)
		sceneEp = &v
	}
	var sceneAbs *int
	if row.SceneAbsoluteEpisodeNumber.Valid {
		v := int(row.SceneAbsoluteEpisodeNumber.Int64)
		sceneAbs = &v
	}
	var epFileID *int64
	if row.EpisodeFileID.Valid {
		v := row.EpisodeFileID.Int64
		epFileID = &v
	}
	var airDateUTC *time.Time
	if row.AirDateUtc.Valid && strings.TrimSpace(row.AirDateUtc.String) != "" {
		if t, err := time.Parse(time.RFC3339Nano, row.AirDateUtc.String); err == nil {
			airDateUTC = &t
		}
	}
	return domain.Episode{
		ID:                         row.ID,
		SeriesID:                   row.SeriesID,
		TVDBID:                     int(row.TvdbID),
		SeasonNumber:               int(row.SeasonNumber),
		EpisodeNumber:              int(row.EpisodeNumber),
		AbsoluteEpisodeNumber:      absNum,
		SceneSeasonNumber:          sceneSeason,
		SceneEpisodeNumber:         sceneEp,
		SceneAbsoluteEpisodeNumber: sceneAbs,
		Title:                      row.Title,
		Overview:                   row.Overview,
		AirDate:                    row.AirDate,
		AirDateUTC:                 airDateUTC,
		Runtime:                    int(row.Runtime),
		Monitored:                  row.Monitored != 0,
		EpisodeFileID:              epFileID,
		FinaleType:                 row.FinaleType,
		Grabbed:                    row.Grabbed != 0,
	}
}

func marshalFileMetadataJSON(quality domain.QualityModel, langs []domain.Language, mi *domain.MediaInfo) (qualJSON, langJSON string, miNull sql.NullString, err error) {
	qualBytes, err := json.Marshal(quality)
	if err != nil {
		return "", "", sql.NullString{}, fmt.Errorf("marshal quality JSON: %w", err)
	}
	langBytes, err := json.Marshal(langs)
	if err != nil {
		return "", "", sql.NullString{}, fmt.Errorf("marshal languages JSON: %w", err)
	}
	if mi != nil {
		miBytes, err := json.Marshal(mi)
		if err != nil {
			return "", "", sql.NullString{}, fmt.Errorf("marshal media_info JSON: %w", err)
		}
		miNull = sql.NullString{String: string(miBytes), Valid: true}
	}
	return string(qualBytes), string(langBytes), miNull, nil
}

func createEpisodeFileParams(ef domain.EpisodeFile) (sqlc.CreateEpisodeFileParams, error) {
	qualJSON, langJSON, miNull, err := marshalFileMetadataJSON(ef.Quality, ef.Languages, ef.MediaInfo)
	if err != nil {
		return sqlc.CreateEpisodeFileParams{}, err
	}
	return sqlc.CreateEpisodeFileParams{
		SeriesID:         ef.SeriesID,
		SeasonNumber:     int64(ef.SeasonNumber),
		RelativePath:     ef.RelativePath,
		Path:             ef.Path,
		Size:             ef.Size,
		DateAdded:        ef.DateAdded.UTC().Format(time.RFC3339Nano),
		OriginalFilePath: ef.OriginalFilePath,
		SceneName:        ef.SceneName,
		ReleaseGroup:     ef.ReleaseGroup,
		QualityJson:      qualJSON,
		LanguagesJson:    langJSON,
		IndexerFlags:     int64(ef.IndexerFlags),
		MediaInfoJson:    miNull,
	}, nil
}

func updateEpisodeFileParams(ef domain.EpisodeFile) (sqlc.UpdateEpisodeFileParams, error) {
	qualJSON, langJSON, miNull, err := marshalFileMetadataJSON(ef.Quality, ef.Languages, ef.MediaInfo)
	if err != nil {
		return sqlc.UpdateEpisodeFileParams{}, err
	}
	return sqlc.UpdateEpisodeFileParams{
		SeasonNumber:     int64(ef.SeasonNumber),
		RelativePath:     ef.RelativePath,
		Path:             ef.Path,
		Size:             ef.Size,
		OriginalFilePath: ef.OriginalFilePath,
		SceneName:        ef.SceneName,
		ReleaseGroup:     ef.ReleaseGroup,
		QualityJson:      qualJSON,
		LanguagesJson:    langJSON,
		IndexerFlags:     int64(ef.IndexerFlags),
		MediaInfoJson:    miNull,
		ID:               ef.ID,
	}, nil
}

func episodeFileFromSQLC(row sqlc.EpisodeFile) (domain.EpisodeFile, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		if err := json.Unmarshal([]byte(row.QualityJson), &quality); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal quality JSON for episode_file %d: %w", row.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(row.LanguagesJson), &langs); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal languages JSON for episode_file %d: %w", row.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if row.MediaInfoJson.Valid && strings.TrimSpace(row.MediaInfoJson.String) != "" {
		var decoded domain.MediaInfo
		if err := json.Unmarshal([]byte(row.MediaInfoJson.String), &decoded); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal media_info JSON for episode_file %d: %w", row.ID, err)
		}
		mi = &decoded
	}
	addedAt, _ := time.Parse(time.RFC3339Nano, row.DateAdded)
	return domain.EpisodeFile{
		ID:               row.ID,
		SeriesID:         row.SeriesID,
		SeasonNumber:     int(row.SeasonNumber),
		RelativePath:     row.RelativePath,
		Path:             row.Path,
		Size:             row.Size,
		DateAdded:        addedAt,
		OriginalFilePath: row.OriginalFilePath,
		SceneName:        row.SceneName,
		ReleaseGroup:     row.ReleaseGroup,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(row.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}

// missingFileBackups lists the pre-journal backups, such as a subtitle's,
// beside the series' catalogued videos whose original file is missing: an
// old replacement stopped after moving it aside. Only a backup named after
// a catalogued video beside it is listed; a backup reported already is not
// listed again. Neither is touched; the user is told (I6).
func missingFileBackups(rows []sqlc.EpisodeFile, seriesDir string, reported []fsjournal.Problem) ([]fsjournal.Problem, error) {
	seen := make(map[string]bool, len(reported))
	for _, p := range reported {
		seen[resolvedBackupKey(p.Path)] = true
	}
	stems := make(map[string][]string)
	for _, row := range rows {
		if p := storedRowPath(row.Path, row.RelativePath, seriesDir); p != "" {
			if dir, err := EnsureContained(seriesDir, filepath.Dir(p)); err == nil {
				stems[dir] = append(stems[dir], strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)))
			}
		}
	}
	var kept []fsjournal.Problem
	for _, dir := range slices.Sorted(maps.Keys(stems)) {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("look for legacy backups in %q: %w", dir, err)
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), BackupFileSuffix)
			if !ok || !e.Type().IsRegular() || IsVideoFile(untaggedBackupName(name)) {
				continue
			}
			// dir is resolved already, as EnsureContained returned it.
			backup := filepath.Join(dir, e.Name())
			if seen[backup] {
				continue
			}
			if prefix, shortened := shortenedBackupPrefix(e.Name()); shortened {
				// The name kept only the start of the original's and a
				// digest of it, so the original's name is not known.
				if slices.ContainsFunc(stems[dir], func(stem string) bool { return sharesStem(stem, prefix) }) {
					kept = append(kept, fsjournal.Problem{Path: backup,
						Reason: "pre-journal backup whose name was shortened, so the name of the file it backs up is not known; move it back beside its video under that name if it belongs there"})
				}
				continue
			}
			original := filepath.Join(dir, name)
			originalStem := strings.TrimSuffix(name, filepath.Ext(name))
			if !slices.ContainsFunc(stems[dir], func(stem string) bool { return ownsSidecar(stem, originalStem) }) {
				continue
			}
			if _, err := os.Lstat(original); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			kept = append(kept, fsjournal.Problem{Path: backup,
				Reason: fmt.Sprintf("pre-journal backup of the missing %q; rename it back if it belongs there", original)})
		}
	}
	return kept, nil
}

// resolvedBackupKey is path with its directory resolved, so two spellings
// of one backup's path compare equal.
func resolvedBackupKey(path string) string {
	path = filepath.Clean(path)
	if dir, err := resolvePathWithMissingTail(filepath.Dir(path)); err == nil {
		return filepath.Join(dir, filepath.Base(path))
	}
	return path
}

// shortenedBackupPrefix reports whether name is a backup name a released
// version shortened to fit the file name limit, as suffixedPathForDest
// does, and the start of the original name it kept: the original's name
// cut short, a dot and 16 hexadecimal digits of its digest.
func shortenedBackupPrefix(name string) (string, bool) {
	rest, ok := strings.CutSuffix(name, BackupFileSuffix)
	if !ok || len(name) <= maxTempNameLen-utf8.UTFMax {
		return "", false
	}
	i := strings.LastIndexByte(rest, '.')
	if i < 0 {
		return "", false
	}
	digest := rest[i+1:]
	if len(digest) != 16 || strings.ToLower(digest) != digest {
		return "", false
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", false
	}
	return rest[:i], true
}

// sharesStem reports whether a shortened name prefix could belong to a
// video named stem, case-folded: prefix is cut inside stem, or it is longer
// and names one of stem's sidecars, with a dot after the stem.
func sharesStem(stem, prefix string) bool {
	return prefix != "" && (hasCaseFoldPrefix(stem, prefix) || ownsSidecar(stem, prefix))
}

// hasCaseFoldPrefix reports whether s starts with prefix under the simple
// case folding sidecar association uses.
func hasCaseFoldPrefix(s, prefix string) bool {
	si := 0
	for _, pr := range prefix {
		if si >= len(s) {
			return false
		}
		sr, size := utf8.DecodeRuneInString(s[si:])
		if !equalFoldRune(sr, pr) {
			return false
		}
		si += size
	}
	return true
}

// untaggedBackupName drops the catalog row tag a released version put after
// a video's name in its backup's name.
func untaggedBackupName(name string) string {
	if i := strings.LastIndex(name, backupRowTagPrefix); i > 0 {
		if _, ok := parsePositiveRowID(name[i+len(backupRowTagPrefix):]); ok {
			return name[:i]
		}
	}
	return name
}
