package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var (
	// ErrAlreadyExists is returned when adding a series whose TVDB ID is already in the library.
	ErrAlreadyExists = errors.New("series already exists in library")
	// ErrSeriesNotFound is returned when a requested series does not exist in the library.
	ErrSeriesNotFound = errors.New("series not found in library")
	// ErrEpisodeNotFound is returned when a requested episode does not exist in the library.
	ErrEpisodeNotFound = errors.New("episode not found in library")
	// ErrEpisodeFileNotFound is returned when a requested episode file does not exist in the library.
	ErrEpisodeFileNotFound = errors.New("episode file not found in library")
	// ErrEpisodeFileBusy is returned when a subtitle replacement kept at
	// startup is recorded for an episode file.
	ErrEpisodeFileBusy = errors.New("a subtitle replacement kept at startup is recorded for this episode file; resolve it as the startup report says before deleting the file")
	// ErrSeriesPathInUse is returned when a series would move into, onto, or
	// around another series' directory.
	ErrSeriesPathInUse = errors.New("series path overlaps another series")
)

// SeriesServiceOption configures a SeriesService.
type SeriesServiceOption func(*SeriesService)

// WithTVNamingConfig overrides the TV naming config used to compute series folder paths.
func WithTVNamingConfig(cfg domain.TVNamingConfig) SeriesServiceOption {
	return func(s *SeriesService) {
		s.namingConfig = cfg
	}
}

// WithSeriesClock overrides the clock used for timestamps and air-date comparisons.
func WithSeriesClock(now func() time.Time) SeriesServiceOption {
	return func(s *SeriesService) {
		if now != nil {
			s.nowFn = now
		}
	}
}

// WithSeriesFS sets the file system the series deletes go through; the
// operating system's by default.
func WithSeriesFS(fsys fsjournal.FS) SeriesServiceOption {
	return func(s *SeriesService) {
		if fsys != nil {
			s.fs = fsys
		}
	}
}

// AddSeriesRequest describes parameters for adding a TV series to the library.
type AddSeriesRequest struct {
	TVDBID                       int               `json:"tvdbId"`
	Title                        string            `json:"title,omitempty"`
	QualityProfileID             int64             `json:"qualityProfileId"`
	RootFolderPath               string            `json:"rootFolderPath"`
	Path                         string            `json:"path,omitempty"`
	SeriesType                   domain.SeriesType `json:"seriesType,omitempty"`
	Monitored                    bool              `json:"monitored"`
	SeasonFolder                 bool              `json:"seasonFolder"`
	UseSceneNumbering            bool              `json:"useSceneNumbering"`
	MonitorOption                string            `json:"monitorOption,omitempty"`
	Seasons                      []domain.Season   `json:"seasons,omitempty"`
	Tags                         []int64           `json:"tags,omitempty"`
	SearchForMissingEpisodes     bool              `json:"searchForMissingEpisodes,omitempty"`
	SearchForCutoffUnmetEpisodes bool              `json:"searchForCutoffUnmetEpisodes,omitempty"`
}

// CalendarSeriesSummary holds parent series fields joined onto calendar episodes.
type CalendarSeriesSummary struct {
	ID         int64               `json:"id"`
	TVDBID     int                 `json:"tvdbId"`
	Title      string              `json:"title"`
	TitleSlug  string              `json:"titleSlug,omitempty"`
	Status     domain.SeriesStatus `json:"status"`
	SeriesType domain.SeriesType   `json:"seriesType"`
	Network    string              `json:"network,omitempty"`
	Monitored  bool                `json:"monitored"`
	Images     []domain.Image      `json:"images,omitempty"`
}

// CalendarEpisode pairs an episode with its parent series summary for calendar views.
type CalendarEpisode struct {
	domain.Episode
	Series CalendarSeriesSummary `json:"series"`
}

// SeriesStatistics summarizes season, episode, and disk usage counts for a series.
type SeriesStatistics struct {
	SeasonCount       int     `json:"seasonCount"`
	EpisodeCount      int     `json:"episodeCount"`
	EpisodeFileCount  int     `json:"episodeFileCount"`
	TotalEpisodeCount int     `json:"totalEpisodeCount"`
	SizeOnDisk        int64   `json:"sizeOnDisk"`
	PercentComplete   float64 `json:"percentComplete"`
}

// SeriesService manages TV series, seasons, episodes, episode files, calendar, and stats.
type SeriesService struct {
	store        *store.Store
	tvMeta       metadata.TVProvider
	namingConfig domain.TVNamingConfig
	nowFn        func() time.Time
	fs           fsjournal.FS
}

// NewSeriesService constructs a SeriesService backed by st and tvMeta.
func NewSeriesService(st *store.Store, tvMeta metadata.TVProvider, opts ...SeriesServiceOption) *SeriesService {
	s := &SeriesService{
		store:        st,
		tvMeta:       tvMeta,
		namingConfig: domain.DefaultTVNamingConfig(),
		nowFn:        func() time.Time { return time.Now().UTC() },
		fs:           fsjournal.OS{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *SeriesService) ensureStore() error {
	if s == nil || s.store == nil {
		return errors.New("series service requires store")
	}
	return nil
}

// Lookup searches TV metadata (`tvdb:<id>`, `imdb:<tt...>`, bare `tt\d+`, or free-text)
// and annotates matches already present in the local library.
func (s *SeriesService) Lookup(ctx context.Context, term string) ([]domain.Series, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if s.tvMeta == nil {
		return nil, errors.New("tv metadata provider is not configured")
	}

	trimmed := strings.TrimSpace(term)
	if trimmed == "" {
		return nil, nil
	}

	results, err := s.lookupUpstream(ctx, trimmed)
	if err != nil {
		if errors.Is(err, metadata.ErrNotFound) {
			return []domain.Series{}, nil
		}
		return nil, err
	}
	if len(results) == 0 {
		return []domain.Series{}, nil
	}

	localRows, err := s.store.ReadQueries().ListSeries(ctx)
	if err != nil {
		return nil, fmt.Errorf("list local series for lookup annotation: %w", err)
	}
	byTVDB := make(map[int]sqlc.Series, len(localRows))
	for _, row := range localRows {
		byTVDB[int(row.TvdbID)] = row
	}

	for i := range results {
		if local, ok := byTVDB[results[i].TVDBID]; ok {
			annotateSeriesWithLocal(&results[i], local)
		}
	}
	return results, nil
}

func (s *SeriesService) lookupUpstream(ctx context.Context, term string) ([]domain.Series, error) {
	lower := strings.ToLower(term)
	switch {
	case strings.HasPrefix(lower, "tvdb:"):
		rawID := strings.TrimSpace(term[len("tvdb:"):])
		id, err := strconv.Atoi(rawID)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid tvdb lookup id %q", rawID)
		}
		details, err := s.tvMeta.LookupTVDB(ctx, id)
		if err != nil {
			return nil, err
		}
		if details == nil {
			return nil, nil
		}
		return []domain.Series{details.Series}, nil

	case strings.HasPrefix(lower, "imdb:"):
		rawID := strings.TrimSpace(term[len("imdb:"):])
		normalized := parser.NormalizeImdbID(rawID)
		if normalized == "" {
			return nil, fmt.Errorf("invalid imdb lookup id %q", rawID)
		}
		details, err := s.tvMeta.LookupIMDBSeries(ctx, normalized)
		if err != nil {
			return nil, err
		}
		if details == nil {
			return nil, nil
		}
		return []domain.Series{details.Series}, nil

	case bareIMDbRegex.MatchString(term):
		normalized := parser.NormalizeImdbID(term)
		details, err := s.tvMeta.LookupIMDBSeries(ctx, normalized)
		if err != nil {
			return nil, err
		}
		if details == nil {
			return nil, nil
		}
		return []domain.Series{details.Series}, nil

	default:
		return s.tvMeta.SearchSeries(ctx, term)
	}
}

func annotateSeriesWithLocal(dst *domain.Series, local sqlc.Series) {
	dst.ID = local.ID
	dst.Path = local.Path
	dst.RootFolderPath = local.RootFolderPath
	dst.Monitored = local.Monitored != 0
	dst.SeasonFolder = local.SeasonFolder != 0
	dst.UseSceneNumbering = local.UseSceneNumbering != 0
	dst.QualityProfileID = local.QualityProfileID
	if st := domain.SeriesType(local.SeriesType); st.Valid() {
		dst.SeriesType = st
	}
	if t, err := parseTimestamp(local.AddedAt); err == nil {
		dst.AddedAt = t
	}
}

// Add fetches TVDB metadata + episodes, applies MonitorOption rules, resolves the series folder path,
// and persists series, seasons, episodes, alternate titles, and tags atomically.
func (s *SeriesService) Add(ctx context.Context, req AddSeriesRequest) (*domain.Series, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if s.tvMeta == nil {
		return nil, errors.New("tv metadata provider is not configured")
	}
	if req.TVDBID <= 0 {
		return nil, fmt.Errorf("invalid tvdb_id %d", req.TVDBID)
	}
	if req.QualityProfileID <= 0 {
		return nil, fmt.Errorf("invalid quality_profile_id %d", req.QualityProfileID)
	}
	if req.SeriesType != "" && !req.SeriesType.Valid() {
		return nil, fmt.Errorf("invalid series_type %q", req.SeriesType)
	}
	if _, err := normalizeMonitorOption(req.MonitorOption); err != nil {
		return nil, err
	}
	if err := validateAddSeriesPathInputs(req.RootFolderPath, req.Path); err != nil {
		return nil, err
	}

	if _, err := s.store.ReadQueries().GetSeriesByTVDBID(ctx, int64(req.TVDBID)); err == nil {
		return nil, ErrAlreadyExists
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("check existing series by tvdb_id: %w", err)
	}

	details, err := s.tvMeta.LookupTVDB(ctx, req.TVDBID)
	if err != nil {
		return nil, err
	}
	if details == nil {
		return nil, metadata.ErrNotFound
	}

	now := s.nowFn().UTC()
	series := details.Series
	if series.TVDBID <= 0 {
		series.TVDBID = req.TVDBID
	}
	if titleOverride := strings.TrimSpace(req.Title); titleOverride != "" {
		series.Title = titleOverride
		series.TitleSlug = ""
	}
	series.Title = strings.TrimSpace(series.Title)
	if series.Title == "" {
		series.Title = fmt.Sprintf("Series %d", series.TVDBID)
	}
	series.CleanTitle = parser.CleanSeriesTitle(series.Title)
	series.SortTitle = strings.ToLower(organizer.TitleThe(series.Title))
	if strings.TrimSpace(series.TitleSlug) == "" {
		series.TitleSlug = slugifySeriesTitle(series.Title)
	}
	if !series.Status.Valid() {
		series.Status = domain.SeriesStatusContinuing
	}

	seriesType := req.SeriesType
	if seriesType == "" {
		if series.SeriesType.Valid() {
			seriesType = series.SeriesType
		} else {
			seriesType = domain.SeriesTypeStandard
		}
	}
	series.SeriesType = seriesType
	series.Monitored = req.Monitored
	series.SeasonFolder = req.SeasonFolder
	series.UseSceneNumbering = req.UseSceneNumbering
	series.QualityProfileID = req.QualityProfileID
	series.AddedAt = now
	series.LastInfoSync = &now

	rootFolder, seriesPath, err := resolveSeriesPaths(req.RootFolderPath, req.Path, series, s.namingConfig)
	if err != nil {
		return nil, err
	}
	series.RootFolderPath = rootFolder
	series.Path = seriesPath
	// A delete of another series that committed but has not finished may
	// still remove files here once replayed.
	if err := settleOpsUnder(ctx, s.store, s.fs, s.nowFn, seriesPath, fsjournal.Media{}); err != nil {
		return nil, err
	}

	seasons, episodes, err := applyMonitorOptions(details.Series.Seasons, details.Episodes, req.MonitorOption, req.Seasons, now)
	if err != nil {
		return nil, err
	}

	altTitles := dedupeSeriesAltTitles(series.AlternateTitles)
	tags := dedupeInt64s(req.Tags)

	var createdID int64
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		params, perr := toCreateSeriesParams(series)
		if perr != nil {
			return perr
		}
		created, cerr := q.CreateSeries(ctx, params)
		if cerr != nil {
			if isUniqueTVDBError(cerr) {
				return ErrAlreadyExists
			}
			return fmt.Errorf("create series: %w", cerr)
		}
		createdID = created.ID
		if err := refuseOpsUnder(ctx, q, seriesPath, fsjournal.Media{}); err != nil {
			return err
		}

		for _, season := range seasons {
			if _, serr := q.UpsertSeason(ctx, sqlc.UpsertSeasonParams{
				SeriesID:     createdID,
				SeasonNumber: int64(season.SeasonNumber),
				Monitored:    boolToInt64(season.Monitored),
			}); serr != nil {
				return fmt.Errorf("upsert season %d: %w", season.SeasonNumber, serr)
			}
		}

		for _, ep := range episodes {
			epParams := toUpsertEpisodeParams(createdID, ep)
			if _, eerr := q.UpsertEpisode(ctx, epParams); eerr != nil {
				return fmt.Errorf("upsert episode S%02dE%02d: %w", ep.SeasonNumber, ep.EpisodeNumber, eerr)
			}
		}

		if err := replaceSeriesAltTitles(ctx, q, createdID, altTitles); err != nil {
			return err
		}

		for _, tagID := range tags {
			if err := q.AddSeriesTag(ctx, sqlc.AddSeriesTagParams{
				SeriesID: createdID,
				TagID:    tagID,
			}); err != nil {
				return fmt.Errorf("add series tag %d: %w", tagID, err)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return s.Get(ctx, createdID)
}

// Get loads a series by ID with its seasons, alternate titles, and tags.
func (s *SeriesService) Get(ctx context.Context, id int64) (*domain.Series, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if id <= 0 {
		return nil, ErrSeriesNotFound
	}
	row, err := s.store.ReadQueries().GetSeries(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSeriesNotFound
		}
		return nil, fmt.Errorf("get series %d: %w", id, err)
	}
	return s.hydrateSeries(ctx, row)
}

// GetByTVDBID loads a series by TVDB ID with its seasons, alternate titles, and tags.
func (s *SeriesService) GetByTVDBID(ctx context.Context, tvdbID int) (*domain.Series, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if tvdbID <= 0 {
		return nil, ErrSeriesNotFound
	}
	row, err := s.store.ReadQueries().GetSeriesByTVDBID(ctx, int64(tvdbID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSeriesNotFound
		}
		return nil, fmt.Errorf("get series by tvdb %d: %w", tvdbID, err)
	}
	return s.hydrateSeries(ctx, row)
}

// List returns all series in the library hydrated with seasons, alternate titles, and tags.
func (s *SeriesService) List(ctx context.Context) ([]domain.Series, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	q := s.store.ReadQueries()

	rows, err := q.ListSeries(ctx)
	if err != nil {
		return nil, fmt.Errorf("list series: %w", err)
	}
	if len(rows) == 0 {
		return []domain.Series{}, nil
	}

	allSeasons, err := q.ListAllSeasons(ctx)
	if err != nil {
		return nil, fmt.Errorf("list series seasons: %w", err)
	}
	seasonsBySeries := make(map[int64][]domain.Season)
	for _, sr := range allSeasons {
		seasonsBySeries[sr.SeriesID] = append(seasonsBySeries[sr.SeriesID], seasonFromSQLC(sr))
	}

	allAlts, err := q.ListAllSeriesAltTitles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list series alt titles: %w", err)
	}
	altsBySeries := make(map[int64][]domain.SeriesAltTitle)
	for _, at := range allAlts {
		altsBySeries[at.SeriesID] = append(altsBySeries[at.SeriesID], seriesAltTitleFromSQLC(at))
	}

	allTags, err := q.ListAllSeriesTags(ctx)
	if err != nil {
		return nil, fmt.Errorf("list series tags: %w", err)
	}
	tagsBySeries := make(map[int64][]int64)
	for _, st := range allTags {
		tagsBySeries[st.SeriesID] = append(tagsBySeries[st.SeriesID], st.TagID)
	}

	out := make([]domain.Series, 0, len(rows))
	for _, row := range rows {
		ser, err := seriesFromSQLC(row)
		if err != nil {
			return nil, err
		}
		if seasons := seasonsBySeries[row.ID]; len(seasons) > 0 {
			ser.Seasons = seasons
		}
		if alts := altsBySeries[row.ID]; len(alts) > 0 {
			ser.AlternateTitles = alts
		}
		if tags := tagsBySeries[row.ID]; len(tags) > 0 {
			ser.Tags = tags
		}
		out = append(out, ser)
	}
	return out, nil
}

// Update updates monitored state, quality profile, path, season folder, series type,
// tags, and season monitored flags atomically.
func (s *SeriesService) Update(ctx context.Context, series domain.Series) (*domain.Series, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if series.ID <= 0 {
		return nil, ErrSeriesNotFound
	}
	if series.SeriesType != "" && !series.SeriesType.Valid() {
		return nil, fmt.Errorf("invalid series_type %q", series.SeriesType)
	}
	if series.Status != "" && !series.Status.Valid() {
		return nil, fmt.Errorf("invalid series status %q", series.Status)
	}

	if strings.TrimSpace(series.RootFolderPath) != "" {
		cleanedRoot, err := validateRootFolderPath(series.RootFolderPath)
		if err != nil {
			return nil, err
		}
		series.RootFolderPath = cleanedRoot
	}
	if strings.TrimSpace(series.Path) != "" {
		if hasDotDot(series.Path) {
			return nil, fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, series.Path)
		}
		cleanedPath := filepath.Clean(series.Path)
		if !filepath.IsAbs(cleanedPath) {
			return nil, fmt.Errorf("%w: series path %q must be absolute", ErrInvalidRootFolder, series.Path)
		}
		series.Path = cleanedPath
	}

	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(series.ID))
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()

	configuredRoots, err := configuredRootFolders(ctx, s.store)
	if err != nil {
		return nil, err
	}

	tags := dedupeInt64s(series.Tags)
	pathChanged := errors.New("series path changed during validation")
	var snapshot sqlc.Series
	var path, root string
	writeUpdate := func(q *sqlc.Queries) error {
		existingRow, err := q.GetSeries(ctx, series.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSeriesNotFound
			}
			return fmt.Errorf("load existing series %d: %w", series.ID, err)
		}
		if existingRow.Path != snapshot.Path || existingRow.RootFolderPath != snapshot.RootFolderPath {
			return pathChanged
		}
		existing, err := seriesFromSQLC(existingRow)
		if err != nil {
			return err
		}

		if filepath.Clean(path) != filepath.Clean(existingRow.Path) {
			if err := ensureSeriesPathUnused(ctx, q, series.ID, path); err != nil {
				return err
			}
		}
		merged := mergeSeriesForUpdate(existing, series)
		merged.Path = path
		merged.RootFolderPath = root
		if merged.QualityProfileID <= 0 {
			return fmt.Errorf("invalid quality_profile_id %d", merged.QualityProfileID)
		}

		params, err := toUpdateSeriesParams(merged)
		if err != nil {
			return err
		}
		if _, err := q.UpdateSeries(ctx, params); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSeriesNotFound
			}
			return fmt.Errorf("update series %d: %w", series.ID, err)
		}
		if filepath.Clean(path) != filepath.Clean(existingRow.Path) {
			if err := refuseOpsUnder(ctx, q, path, fsjournal.Series(series.ID)); err != nil {
				return err
			}
		}

		if err := q.ClearSeriesTags(ctx, series.ID); err != nil {
			return fmt.Errorf("clear series tags %d: %w", series.ID, err)
		}
		for _, tagID := range tags {
			if err := q.AddSeriesTag(ctx, sqlc.AddSeriesTagParams{
				SeriesID: series.ID,
				TagID:    tagID,
			}); err != nil {
				return fmt.Errorf("add series tag %d: %w", tagID, err)
			}
		}

		if len(series.Seasons) > 0 {
			existingSeasons, err := q.ListSeasonsBySeries(ctx, series.ID)
			if err != nil {
				return fmt.Errorf("list seasons for series %d: %w", series.ID, err)
			}
			prevMonitored := make(map[int]bool, len(existingSeasons))
			for _, sr := range existingSeasons {
				prevMonitored[int(sr.SeasonNumber)] = sr.Monitored != 0
			}

			for _, sec := range series.Seasons {
				if _, err := q.UpsertSeason(ctx, sqlc.UpsertSeasonParams{
					SeriesID:     series.ID,
					SeasonNumber: int64(sec.SeasonNumber),
					Monitored:    boolToInt64(sec.Monitored),
				}); err != nil {
					return fmt.Errorf("upsert season %d: %w", sec.SeasonNumber, err)
				}
				if oldMon, had := prevMonitored[sec.SeasonNumber]; !had || oldMon != sec.Monitored {
					if err := setSeasonEpisodesMonitoredTx(ctx, q, series.ID, sec.SeasonNumber, sec.Monitored); err != nil {
						return err
					}
				}
			}
		}

		return nil
	}

	for {
		snapshot, err = s.store.ReadQueries().GetSeries(ctx, series.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSeriesNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("load existing series %d: %w", series.ID, err)
		}
		path = series.Path
		root = series.RootFolderPath
		if strings.TrimSpace(path) == "" {
			path = snapshot.Path
		}
		if strings.TrimSpace(root) == "" {
			root = snapshot.RootFolderPath
		}
		// Catalog-only edits may retain the exact stored location, even after its root is removed.
		if (path != snapshot.Path || root != snapshot.RootFolderPath) && strings.TrimSpace(path) != "" {
			if strings.TrimSpace(root) != "" {
				path, err = validatedMediaPath([]string{root}, path)
				if err != nil {
					return nil, err
				}
			}
			if len(configuredRoots) > 0 {
				path, err = validatedMediaPath(configuredRoots, path)
				if err != nil {
					return nil, err
				}
			}
		}
		if filepath.Clean(path) != filepath.Clean(snapshot.Path) {
			// The caller holds this series' lock, so another media's
			// unfinished operations under the new path are refused rather
			// than settled here.
			if others, err := openOpsUnder(ctx, s.store, path, fsjournal.Series(series.ID)); err != nil {
				return nil, err
			} else if len(others) > 0 {
				return nil, fmt.Errorf("%w: unfinished file operations of %s still change files under %q", ErrInvalidRootFolder, others[0], path)
			}
		}
		if filepath.Clean(path) != filepath.Clean(snapshot.Path) || filepath.Clean(root) != filepath.Clean(snapshot.RootFolderPath) {
			pending, err := importer.SeriesCleanupPending(ctx, s.store, series.ID)
			if err != nil {
				return nil, err
			}
			if pending {
				return nil, fmt.Errorf("%w: retry pending import cleanup before changing the series path or root folder", ErrInvalidRootFolder)
			}
		}
		err = s.store.WithTx(ctx, writeUpdate)
		if errors.Is(err, pathChanged) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return s.Get(ctx, series.ID)
	}
}

// Delete removes a series from the database (cascading seasons, episodes, episode files,
// alt titles, and tags). With deleteFiles it also deletes series.Path, if safely contained
// in a root folder, or moves it into the recycle bin when one is configured: the catalog
// commit comes first, then the folder goes through the file journal.
func (s *SeriesService) Delete(ctx context.Context, id int64, deleteFiles bool) error {
	return s.DeleteSeries(ctx, id, SeriesDeleteOptions{DeleteFiles: deleteFiles})
}

// SeriesDeleteOptions says what DeleteSeries does besides forgetting the
// series.
type SeriesDeleteOptions struct {
	// DeleteFiles deletes the series folder too.
	DeleteFiles bool
	// AddImportExclusion records the series as an import list exclusion,
	// in the same transaction that forgets it.
	AddImportExclusion bool
}

// DeleteSeries is Delete with an import list exclusion written in the
// catalog commit, so a delete that commits but keeps a file still records
// it.
func (s *SeriesService) DeleteSeries(ctx context.Context, id int64, opts SeriesDeleteOptions) error {
	deleteFiles := opts.DeleteFiles
	if err := s.ensureStore(); err != nil {
		return err
	}
	if id <= 0 {
		return ErrSeriesNotFound
	}
	// Hold the series lock so a TV download removal proven against these
	// files cannot run between that proof and this deletion.
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(id))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	if err := s.settleSeries(ctx, lock); err != nil {
		return err
	}
	existing, err := s.Get(ctx, id)
	if err != nil {
		return err
	}

	commit := func(q *sqlc.Queries) error {
		if opts.AddImportExclusion && existing.TVDBID > 0 {
			if _, err := q.GetSeriesImportExclusionByTVDBID(ctx, int64(existing.TVDBID)); errors.Is(err, sql.ErrNoRows) {
				if _, err := q.CreateSeriesImportExclusion(ctx, sqlc.CreateSeriesImportExclusionParams{
					TvdbID: int64(existing.TVDBID),
					Title:  existing.Title,
				}); err != nil {
					return fmt.Errorf("create import exclusion: %w", err)
				}
			} else if err != nil {
				return fmt.Errorf("check import exclusion: %w", err)
			}
		}
		if err := q.DeleteSeries(ctx, id); err != nil {
			return fmt.Errorf("delete series %d: %w", id, err)
		}
		return nil
	}
	if !deleteFiles || strings.TrimSpace(existing.Path) == "" {
		return s.store.WithTx(ctx, commit)
	}
	target, err := s.seriesDirToDelete(ctx, *existing)
	if err != nil {
		return err
	}
	if target == "" {
		return s.store.WithDurableTx(ctx, commit)
	}
	return s.deletion(ctx, lock, seriesFolder{path: existing.Path, root: existing.RootFolderPath}, target, true, commit)
}

// settleSeries finishes or undoes the open journal groups of the series
// lock holds, so nothing half done is read as the series' state. It fails
// when the journal kept a file it could not finish or undo.
func (s *SeriesService) settleSeries(ctx context.Context, lock *fsjournal.MediaLock) error {
	roots, err := configuredRootFolders(ctx, s.store)
	if err != nil {
		return err
	}
	j := fsjournal.New(s.store, s.fs, fsjournal.WithRoots(roots...), fsjournal.WithClock(s.nowFn))
	report, err := j.Settle(ctx, lock)
	if err = errors.Join(err, problemsError(report.Problems)); err != nil {
		return fmt.Errorf("finish earlier file operations of %s: %w", lock.Media(), err)
	}
	return nil
}

// seriesFolder is the folder of a series and the root folder it names.
type seriesFolder struct{ path, root string }

// deletion commits commit and deletes target, a folder when folder is set,
// below the root folders the series' paths were validated against, moving
// it into the series recycle bin when one is set.
func (s *SeriesService) deletion(ctx context.Context, lock *fsjournal.MediaLock, series seriesFolder, target string, folder bool, commit func(q *sqlc.Queries) error) error {
	roots, _, err := deletionRootFolders(ctx, s.store, series.root)
	if err != nil {
		return err
	}
	bin := func() (string, error) {
		q := s.store.ReadQueries()
		movieBin, movieErr := importer.MovieRecycleBin(ctx, q)
		return recycleBin(importer.SeriesRecycleBin(ctx, q, movieBin, movieErr))
	}
	return deletion{st: s.store, fs: s.fs, clock: s.nowFn, lock: lock, roots: roots, bin: bin, media: series.path, target: target, folder: folder, commit: commit}.run(ctx)
}

// Refresh force-refreshes metadata and episodes from TVProvider while preserving
// existing user Monitored flags and EpisodeFileID links.
func (s *SeriesService) Refresh(ctx context.Context, id int64) (*domain.Series, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if s.tvMeta == nil {
		return nil, errors.New("tv metadata provider is not configured")
	}

	existing, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	details, err := s.tvMeta.LookupTVDB(metadata.WithForceRefresh(ctx), existing.TVDBID)
	if err != nil {
		return nil, err
	}
	if details == nil {
		return nil, metadata.ErrNotFound
	}

	now := s.nowFn().UTC()
	updated := mergeRefreshedSeries(*existing, details.Series, now)
	altTitles := dedupeSeriesAltTitles(details.Series.AlternateTitles)

	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		current, err := q.GetSeries(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSeriesNotFound
		}
		if err != nil {
			return fmt.Errorf("load series %d for refresh: %w", id, err)
		}
		params, err := toUpdateSeriesParams(updated)
		if err != nil {
			return err
		}
		params.Path, params.RootFolderPath = current.Path, current.RootFolderPath
		if _, err := q.UpdateSeries(ctx, params); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSeriesNotFound
			}
			return fmt.Errorf("update refreshed series %d: %w", updated.ID, err)
		}

		existingSeasons, err := q.ListSeasonsBySeries(ctx, updated.ID)
		if err != nil {
			return fmt.Errorf("list existing seasons for refresh: %w", err)
		}
		seasonMonitored := make(map[int]bool, len(existingSeasons))
		for _, sr := range existingSeasons {
			seasonMonitored[int(sr.SeasonNumber)] = sr.Monitored != 0
		}

		existingEpisodes, err := q.ListEpisodesBySeries(ctx, updated.ID)
		if err != nil {
			return fmt.Errorf("list existing episodes for refresh: %w", err)
		}
		type seasonEpKey struct {
			season  int
			episode int
		}
		epByKey := make(map[seasonEpKey]sqlc.Episode, len(existingEpisodes))
		for _, er := range existingEpisodes {
			epByKey[seasonEpKey{season: int(er.SeasonNumber), episode: int(er.EpisodeNumber)}] = er
		}

		seasonNums := collectSeasonNumbers(details.Series.Seasons, details.Episodes, nil)
		for _, sn := range seasonNums {
			monitored, ok := seasonMonitored[sn]
			if !ok {
				monitored = existing.Monitored && sn > 0
				seasonMonitored[sn] = monitored
			}
			if _, serr := q.UpsertSeason(ctx, sqlc.UpsertSeasonParams{
				SeriesID:     updated.ID,
				SeasonNumber: int64(sn),
				Monitored:    boolToInt64(monitored),
			}); serr != nil {
				return fmt.Errorf("upsert season %d during refresh: %w", sn, serr)
			}
		}

		for _, ep := range details.Episodes {
			key := seasonEpKey{season: ep.SeasonNumber, episode: ep.EpisodeNumber}
			epCopy := ep
			if prev, ok := epByKey[key]; ok {
				epCopy.Monitored = prev.Monitored != 0
				epCopy.Grabbed = prev.Grabbed != 0
				if prev.EpisodeFileID.Valid {
					fid := prev.EpisodeFileID.Int64
					epCopy.EpisodeFileID = &fid
				}
			} else {
				if sm, ok := seasonMonitored[ep.SeasonNumber]; ok {
					epCopy.Monitored = sm
				} else {
					epCopy.Monitored = existing.Monitored && ep.SeasonNumber > 0
				}
			}

			if _, eerr := q.UpsertEpisode(ctx, toUpsertEpisodeParams(updated.ID, epCopy)); eerr != nil {
				return fmt.Errorf("upsert episode S%02dE%02d during refresh: %w", ep.SeasonNumber, ep.EpisodeNumber, eerr)
			}
		}

		return replaceSeriesAltTitles(ctx, q, updated.ID, altTitles)
	}); err != nil {
		return nil, err
	}

	return s.Get(ctx, id)
}

// RefreshAll force-refreshes all tracked series and returns the count refreshed.
func (s *SeriesService) RefreshAll(ctx context.Context) (int, error) {
	if err := s.ensureStore(); err != nil {
		return 0, err
	}
	if s.tvMeta == nil {
		return 0, errors.New("tv metadata provider is not configured")
	}

	rows, err := s.store.ReadQueries().ListSeries(ctx)
	if err != nil {
		return 0, fmt.Errorf("list series for refresh all: %w", err)
	}

	refreshed := 0
	var errs []error
	for _, row := range rows {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if _, rerr := s.Refresh(ctx, row.ID); rerr != nil {
			errs = append(errs, fmt.Errorf("refresh series %d (%s): %w", row.ID, row.Title, rerr))
			continue
		}
		refreshed++
	}
	return refreshed, errors.Join(errs...)
}

// ListEpisodes lists episodes for a series, optionally filtered to a single seasonNumber.
func (s *SeriesService) ListEpisodes(ctx context.Context, seriesID int64, seasonNumber *int) ([]domain.Episode, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if seriesID <= 0 {
		return nil, ErrSeriesNotFound
	}
	q := s.store.ReadQueries()
	if _, err := q.GetSeries(ctx, seriesID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSeriesNotFound
		}
		return nil, fmt.Errorf("get series %d: %w", seriesID, err)
	}

	var (
		rows []sqlc.Episode
		err  error
	)
	if seasonNumber != nil {
		rows, err = q.ListEpisodesBySeason(ctx, sqlc.ListEpisodesBySeasonParams{
			SeriesID:     seriesID,
			SeasonNumber: int64(*seasonNumber),
		})
	} else {
		rows, err = q.ListEpisodesBySeries(ctx, seriesID)
	}
	if err != nil {
		return nil, fmt.Errorf("list episodes for series %d: %w", seriesID, err)
	}

	out := make([]domain.Episode, 0, len(rows))
	for _, r := range rows {
		out = append(out, episodeFromSQLC(r))
	}
	return out, nil
}

// GetEpisode returns a single episode by ID.
func (s *SeriesService) GetEpisode(ctx context.Context, episodeID int64) (*domain.Episode, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if episodeID <= 0 {
		return nil, ErrEpisodeNotFound
	}
	row, err := s.store.ReadQueries().GetEpisode(ctx, episodeID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrEpisodeNotFound
		}
		return nil, fmt.Errorf("get episode %d: %w", episodeID, err)
	}
	ep := episodeFromSQLC(row)
	return &ep, nil
}

// SetEpisodesMonitored updates the monitored flag on the specified episodes atomically.
func (s *SeriesService) SetEpisodesMonitored(ctx context.Context, episodeIDs []int64, monitored bool) error {
	if err := s.ensureStore(); err != nil {
		return err
	}
	ids := dedupeInt64s(episodeIDs)
	if len(ids) == 0 {
		return nil
	}

	mon := boolToInt64(monitored)
	return s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range ids {
			if _, err := q.UpdateEpisodeMonitored(ctx, sqlc.UpdateEpisodeMonitoredParams{
				Monitored: mon,
				ID:        id,
			}); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrEpisodeNotFound
				}
				return fmt.Errorf("update episode %d monitored: %w", id, err)
			}
		}
		return nil
	})
}

// SetSeasonMonitored sets the monitored flag on a season and all of its episodes atomically.
func (s *SeriesService) SetSeasonMonitored(ctx context.Context, seriesID int64, seasonNumber int, monitored bool) error {
	if err := s.ensureStore(); err != nil {
		return err
	}
	if seriesID <= 0 {
		return ErrSeriesNotFound
	}

	return s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if _, err := q.GetSeries(ctx, seriesID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSeriesNotFound
			}
			return fmt.Errorf("get series %d: %w", seriesID, err)
		}

		if _, err := q.UpsertSeason(ctx, sqlc.UpsertSeasonParams{
			SeriesID:     seriesID,
			SeasonNumber: int64(seasonNumber),
			Monitored:    boolToInt64(monitored),
		}); err != nil {
			return fmt.Errorf("upsert season %d monitored: %w", seasonNumber, err)
		}

		return setSeasonEpisodesMonitoredTx(ctx, q, seriesID, seasonNumber, monitored)
	})
}

func setSeasonEpisodesMonitoredTx(ctx context.Context, q *sqlc.Queries, seriesID int64, seasonNumber int, monitored bool) error {
	eps, err := q.ListEpisodesBySeason(ctx, sqlc.ListEpisodesBySeasonParams{
		SeriesID:     seriesID,
		SeasonNumber: int64(seasonNumber),
	})
	if err != nil {
		return fmt.Errorf("list episodes for season %d: %w", seasonNumber, err)
	}
	mon := boolToInt64(monitored)
	for _, ep := range eps {
		if _, err := q.UpdateEpisodeMonitored(ctx, sqlc.UpdateEpisodeMonitoredParams{
			Monitored: mon,
			ID:        ep.ID,
		}); err != nil {
			return fmt.Errorf("update episode %d monitored: %w", ep.ID, err)
		}
	}
	return nil
}

// ListEpisodeFiles returns all imported episode files belonging to seriesID.
func (s *SeriesService) ListEpisodeFiles(ctx context.Context, seriesID int64) ([]domain.EpisodeFile, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if seriesID <= 0 {
		return nil, ErrSeriesNotFound
	}
	q := s.store.ReadQueries()
	if _, err := q.GetSeries(ctx, seriesID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSeriesNotFound
		}
		return nil, fmt.Errorf("get series %d: %w", seriesID, err)
	}

	rows, err := q.ListEpisodeFilesBySeries(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("list episode files for series %d: %w", seriesID, err)
	}
	out := make([]domain.EpisodeFile, 0, len(rows))
	for _, row := range rows {
		ef, err := episodeFileFromSQLC(row)
		if err != nil {
			return nil, err
		}
		out = append(out, ef)
	}
	return out, nil
}

// DeleteEpisodeFile clears episode_file_id on linked episodes and removes the episode_files
// row. With deleteFromDisk it then deletes the file, or moves it into the recycle bin when one
// is configured, through the file journal.
func (s *SeriesService) DeleteEpisodeFile(ctx context.Context, fileID int64, deleteFromDisk bool) error {
	if err := s.ensureStore(); err != nil {
		return err
	}
	if fileID <= 0 {
		return ErrEpisodeFileNotFound
	}

	q := s.store.ReadQueries()
	efRow, err := q.GetEpisodeFile(ctx, fileID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEpisodeFileNotFound
		}
		return fmt.Errorf("get episode file %d: %w", fileID, err)
	}
	// Same lock as TV download removal; reload the row once it is held.
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(efRow.SeriesID))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	// An interrupted import or rename may still own this file.
	if err := s.settleSeries(ctx, lock); err != nil {
		return err
	}
	if efRow, err = q.GetEpisodeFile(ctx, fileID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEpisodeFileNotFound
		}
		return fmt.Errorf("get episode file %d: %w", fileID, err)
	}
	if bound, err := importer.EpisodeFileBoundToKeptCleanup(ctx, s.store, efRow.SeriesID, fileID); err != nil {
		return err
	} else if bound {
		return ErrEpisodeFileBusy
	}

	serRow, err := q.GetSeries(ctx, efRow.SeriesID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSeriesNotFound
		}
		return fmt.Errorf("get series %d for episode file %d: %w", efRow.SeriesID, fileID, err)
	}

	commit := func(q *sqlc.Queries) error {
		if err := q.ClearEpisodeFileID(ctx, sql.NullInt64{Int64: fileID, Valid: true}); err != nil {
			return fmt.Errorf("clear episode_file_id %d: %w", fileID, err)
		}
		if err := q.DeleteEpisodeFile(ctx, fileID); err != nil {
			return fmt.Errorf("delete episode file %d: %w", fileID, err)
		}
		return nil
	}
	if !deleteFromDisk {
		return s.store.WithTx(ctx, commit)
	}
	target, err := s.episodeFileToDelete(ctx, serRow, efRow)
	if err != nil {
		return err
	}
	if target == "" {
		return s.store.WithDurableTx(ctx, commit)
	}
	return s.deletion(ctx, lock, seriesFolder{path: serRow.Path, root: serRow.RootFolderPath}, target, false, commit)
}

// Calendar returns episodes airing in [start, end] joined with their parent series summary.
func (s *SeriesService) Calendar(ctx context.Context, start, end time.Time, includeUnmonitored bool) ([]CalendarEpisode, error) {
	if err := s.ensureStore(); err != nil {
		return nil, err
	}
	if end.Before(start) {
		return []CalendarEpisode{}, nil
	}

	startStr := sql.NullString{String: start.UTC().Format(time.RFC3339), Valid: true}
	endStr := sql.NullString{String: end.UTC().Format(time.RFC3339), Valid: true}
	q := s.store.ReadQueries()

	var (
		epRows []sqlc.Episode
		err    error
	)
	if includeUnmonitored {
		epRows, err = q.ListEpisodesByAirDateRange(ctx, sqlc.ListEpisodesByAirDateRangeParams{
			AirDateUtc:   startStr,
			AirDateUtc_2: endStr,
		})
	} else {
		epRows, err = q.ListMonitoredEpisodesByAirDateRange(ctx, sqlc.ListMonitoredEpisodesByAirDateRangeParams{
			AirDateUtc:   startStr,
			AirDateUtc_2: endStr,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("list calendar episodes: %w", err)
	}
	if len(epRows) == 0 {
		return []CalendarEpisode{}, nil
	}

	seriesRows, err := q.ListSeries(ctx)
	if err != nil {
		return nil, fmt.Errorf("list series for calendar: %w", err)
	}
	summaries := make(map[int64]CalendarSeriesSummary, len(seriesRows))
	for _, sr := range seriesRows {
		ser, err := seriesFromSQLC(sr)
		if err != nil {
			return nil, err
		}
		summaries[ser.ID] = CalendarSeriesSummary{
			ID:         ser.ID,
			TVDBID:     ser.TVDBID,
			Title:      ser.Title,
			TitleSlug:  ser.TitleSlug,
			Status:     ser.Status,
			SeriesType: ser.SeriesType,
			Network:    ser.Network,
			Monitored:  ser.Monitored,
			Images:     ser.Images,
		}
	}

	out := make([]CalendarEpisode, 0, len(epRows))
	for _, er := range epRows {
		out = append(out, CalendarEpisode{
			Episode: episodeFromSQLC(er),
			Series:  summaries[er.SeriesID],
		})
	}
	return out, nil
}

// MissingEpisodes returns monitored aired episodes without an EpisodeFileID and the total count.
func (s *SeriesService) MissingEpisodes(ctx context.Context, limit, offset int) ([]domain.Episode, int64, error) {
	if err := s.ensureStore(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	cutoff := sql.NullString{String: s.nowFn().UTC().Format(time.RFC3339), Valid: true}
	q := s.store.ReadQueries()

	total, err := q.CountMissingEpisodes(ctx, cutoff)
	if err != nil {
		return nil, 0, fmt.Errorf("count missing episodes: %w", err)
	}

	rows, err := q.ListMissingEpisodes(ctx, sqlc.ListMissingEpisodesParams{
		AirDateUtc: cutoff,
		Limit:      int64(limit),
		Offset:     int64(offset),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list missing episodes: %w", err)
	}

	out := make([]domain.Episode, 0, len(rows))
	for _, r := range rows {
		out = append(out, episodeFromSQLC(r))
	}
	return out, total, nil
}

// SeriesStats computes season, episode, file, disk size, and completion metrics for seriesID.
func (s *SeriesService) SeriesStats(ctx context.Context, seriesID int64) (SeriesStatistics, error) {
	if err := s.ensureStore(); err != nil {
		return SeriesStatistics{}, err
	}
	if seriesID <= 0 {
		return SeriesStatistics{}, ErrSeriesNotFound
	}
	q := s.store.ReadQueries()
	if _, err := q.GetSeries(ctx, seriesID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SeriesStatistics{}, ErrSeriesNotFound
		}
		return SeriesStatistics{}, fmt.Errorf("get series %d: %w", seriesID, err)
	}

	seasons, err := q.ListSeasonsBySeries(ctx, seriesID)
	if err != nil {
		return SeriesStatistics{}, fmt.Errorf("list seasons for stats: %w", err)
	}
	episodes, err := q.ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return SeriesStatistics{}, fmt.Errorf("list episodes for stats: %w", err)
	}
	files, err := q.ListEpisodeFilesBySeries(ctx, seriesID)
	if err != nil {
		return SeriesStatistics{}, fmt.Errorf("list episode files for stats: %w", err)
	}

	var stats SeriesStatistics
	for _, sec := range seasons {
		if sec.SeasonNumber > 0 {
			stats.SeasonCount++
		}
	}

	stats.EpisodeFileCount = len(files)
	for _, f := range files {
		stats.SizeOnDisk += f.Size
	}

	now := s.nowFn().UTC()
	episodesWithFile := 0
	for _, row := range episodes {
		ep := episodeFromSQLC(row)
		hasFile := ep.HasFile()
		if ep.SeasonNumber == 0 && !ep.Monitored && !hasFile {
			continue
		}
		stats.TotalEpisodeCount++
		if (ep.Monitored && hasEpisodeAired(ep, now)) || hasFile {
			stats.EpisodeCount++
			if hasFile {
				episodesWithFile++
			}
		}
	}

	if stats.EpisodeCount > 0 {
		pct := float64(episodesWithFile) / float64(stats.EpisodeCount) * 100
		if pct > 100 {
			pct = 100
		}
		stats.PercentComplete = pct
	}
	return stats, nil
}

// EpisodeStatRow holds the minimal episode fields needed to compute series and season statistics.
type EpisodeStatRow struct {
	SeriesID     int64
	SeasonNumber int
	Monitored    bool
	AirDateUTC   *time.Time
	HasFile      bool
}

// EpisodeFileStatRow holds the minimal episode-file fields needed to compute series and season statistics.
type EpisodeFileStatRow struct {
	SeriesID     int64
	SeasonNumber int
	Size         int64
	ReleaseGroup string
}

// ListBulkStats streams minimal episode and episode-file rows from SeriesService's backing store
// directly to the provided visitor callbacks without retaining library-wide row slices in memory.
// When filterSeriesID is non-nil, only rows for that series are visited.
func (s *SeriesService) ListBulkStats(
	ctx context.Context,
	filterSeriesID *int64,
	onEpisode func(EpisodeStatRow),
	onFile func(EpisodeFileStatRow),
) error {
	if err := s.ensureStore(); err != nil {
		return err
	}

	if onEpisode != nil {
		var (
			epRows *sql.Rows
			err    error
		)
		if filterSeriesID != nil {
			epRows, err = s.store.ReaderDB().QueryContext(ctx, `
				SELECT series_id, season_number, monitored, air_date_utc, episode_file_id
				FROM episodes
				WHERE series_id = ?
			`, *filterSeriesID)
		} else {
			epRows, err = s.store.ReaderDB().QueryContext(ctx, `
				SELECT series_id, season_number, monitored, air_date_utc, episode_file_id
				FROM episodes
			`)
		}
		if err != nil {
			return fmt.Errorf("list episode stats: %w", err)
		}
		for epRows.Next() {
			var (
				seriesID      int64
				seasonNumber  int
				monitored     int64
				airDateUTC    sql.NullString
				episodeFileID sql.NullInt64
			)
			if err := epRows.Scan(&seriesID, &seasonNumber, &monitored, &airDateUTC, &episodeFileID); err != nil {
				_ = epRows.Close()
				return fmt.Errorf("scan episode stats: %w", err)
			}
			onEpisode(EpisodeStatRow{
				SeriesID:     seriesID,
				SeasonNumber: seasonNumber,
				Monitored:    monitored != 0,
				AirDateUTC:   parseNullTimestamp(airDateUTC),
				HasFile:      episodeFileID.Valid && episodeFileID.Int64 > 0,
			})
		}
		iterErr := epRows.Err()
		_ = epRows.Close()
		if iterErr != nil {
			return fmt.Errorf("iterate episode stats: %w", iterErr)
		}
	}

	if onFile != nil {
		var (
			fileRows *sql.Rows
			err      error
		)
		if filterSeriesID != nil {
			fileRows, err = s.store.ReaderDB().QueryContext(ctx, `
				SELECT series_id, season_number, size, release_group
				FROM episode_files
				WHERE series_id = ?
			`, *filterSeriesID)
		} else {
			fileRows, err = s.store.ReaderDB().QueryContext(ctx, `
				SELECT series_id, season_number, size, release_group
				FROM episode_files
			`)
		}
		if err != nil {
			return fmt.Errorf("list episode file stats: %w", err)
		}
		for fileRows.Next() {
			var (
				seriesID     int64
				seasonNumber int
				size         int64
				releaseGroup string
			)
			if err := fileRows.Scan(&seriesID, &seasonNumber, &size, &releaseGroup); err != nil {
				_ = fileRows.Close()
				return fmt.Errorf("scan episode file stats: %w", err)
			}
			onFile(EpisodeFileStatRow{
				SeriesID:     seriesID,
				SeasonNumber: seasonNumber,
				Size:         size,
				ReleaseGroup: releaseGroup,
			})
		}
		iterErr := fileRows.Err()
		_ = fileRows.Close()
		if iterErr != nil {
			return fmt.Errorf("iterate episode file stats: %w", iterErr)
		}
	}

	return nil
}

func (s *SeriesService) hydrateSeries(ctx context.Context, row sqlc.Series) (*domain.Series, error) {
	ser, err := seriesFromSQLC(row)
	if err != nil {
		return nil, err
	}
	q := s.store.ReadQueries()

	seasonRows, err := q.ListSeasonsBySeries(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("list seasons for series %d: %w", row.ID, err)
	}
	if len(seasonRows) > 0 {
		ser.Seasons = make([]domain.Season, 0, len(seasonRows))
		for _, sr := range seasonRows {
			ser.Seasons = append(ser.Seasons, seasonFromSQLC(sr))
		}
	}

	altRows, err := q.ListSeriesAltTitles(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("list alt titles for series %d: %w", row.ID, err)
	}
	if len(altRows) > 0 {
		ser.AlternateTitles = make([]domain.SeriesAltTitle, 0, len(altRows))
		for _, at := range altRows {
			ser.AlternateTitles = append(ser.AlternateTitles, seriesAltTitleFromSQLC(at))
		}
	}

	tagRows, err := q.ListSeriesTags(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("list tags for series %d: %w", row.ID, err)
	}
	if len(tagRows) > 0 {
		ser.Tags = make([]int64, 0, len(tagRows))
		for _, t := range tagRows {
			ser.Tags = append(ser.Tags, t.ID)
		}
	}

	return &ser, nil
}

// seriesDirToDelete validates the folder of series for deletion and
// returns its resolved path, or "" when there is no folder to delete.
func (s *SeriesService) seriesDirToDelete(ctx context.Context, series domain.Series) (string, error) {
	allowedRoots, protectedRoots, err := deletionRootFolders(ctx, s.store, series.RootFolderPath)
	if err != nil {
		return "", err
	}
	if len(allowedRoots) == 0 {
		return "", fmt.Errorf("%w: cannot delete files without a validated root folder", ErrInvalidRootFolder)
	}

	if strings.TrimSpace(series.Path) == "" {
		return "", validateMoviePathInRoots(allowedRoots, series.Path)
	}
	if hasDotDot(series.Path) {
		return "", fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, series.Path)
	}
	cleanSeriesPath := filepath.Clean(series.Path)
	linfo, lerr := os.Lstat(cleanSeriesPath)
	if errors.Is(lerr, os.ErrNotExist) {
		if err := validateMoviePathInRoots(allowedRoots, series.Path); err != nil {
			return "", err
		}
		return "", nil
	}
	if lerr != nil {
		return "", fmt.Errorf("lstat %q: %w", series.Path, lerr)
	}

	resolvedTarget, matchedBase, err := importer.EnsureContainedInAny(allowedRoots, series.Path)
	if err != nil {
		return "", err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: refusing to delete symlink %q", importer.ErrPathTraversal, series.Path)
	}
	if resolvedTarget == matchedBase {
		return "", fmt.Errorf("%w: refusing to delete root folder itself (%q)", importer.ErrPathOutsideAllowedRoot, resolvedTarget)
	}
	if err := ensureTargetDoesNotAffectAnyRoot(resolvedTarget, protectedRoots); err != nil {
		return "", err
	}
	return resolvedTarget, nil
}

// episodeFileToDelete validates the file of ef for deletion and returns
// its resolved path, or "" when there is no file to delete.
func (s *SeriesService) episodeFileToDelete(ctx context.Context, series sqlc.Series, ef sqlc.EpisodeFile) (string, error) {
	targetPath := ef.Path
	if (targetPath == "" || filepath.Clean(targetPath) == ".") && ef.RelativePath != "" && filepath.Clean(ef.RelativePath) != "." && series.Path != "" {
		rel := filepath.FromSlash(ef.RelativePath)
		if hasDotDot(ef.RelativePath) || filepath.IsAbs(rel) {
			return "", fmt.Errorf("%w: unsafe episode relative path %q", importer.ErrPathTraversal, ef.RelativePath)
		}
		targetPath = filepath.Join(series.Path, rel)
	}
	if targetPath == "" || filepath.Clean(targetPath) == "." {
		return "", nil
	}
	if hasDotDot(targetPath) {
		return "", fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, targetPath)
	}

	allowedRoots, protectedRoots, err := deletionRootFolders(ctx, s.store, series.RootFolderPath)
	if err != nil {
		return "", err
	}
	if len(allowedRoots) == 0 {
		return "", fmt.Errorf("%w: cannot delete episode file without a validated root folder", ErrInvalidRootFolder)
	}

	hasSeriesPath := strings.TrimSpace(series.Path) != ""
	var cleanSeriesPath string
	if hasSeriesPath {
		if hasDotDot(series.Path) {
			return "", fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, series.Path)
		}
		cleanSeriesPath = filepath.Clean(series.Path)
		seriesLinfo, seriesLerr := os.Lstat(cleanSeriesPath)
		if seriesLerr != nil && !errors.Is(seriesLerr, os.ErrNotExist) {
			return "", fmt.Errorf("lstat series path %q: %w", series.Path, seriesLerr)
		}
		if seriesLerr == nil && seriesLinfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: refusing to delete episode file under symlinked series path %q", importer.ErrPathTraversal, series.Path)
		}
		if err := validateMoviePathInRoots(allowedRoots, cleanSeriesPath); err != nil {
			return "", err
		}
	}

	cleanTarget := filepath.Clean(targetPath)
	if !filepath.IsAbs(cleanTarget) {
		return "", fmt.Errorf("%w: episode file path %q must be absolute", ErrInvalidRootFolder, targetPath)
	}
	linfo, lerr := os.Lstat(cleanTarget)
	if errors.Is(lerr, os.ErrNotExist) {
		if err := validateMoviePathInRoots(allowedRoots, cleanTarget); err != nil {
			return "", err
		}
		if hasSeriesPath {
			if err := validateMoviePathInRoots([]string{cleanSeriesPath}, cleanTarget); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	if lerr != nil {
		return "", fmt.Errorf("lstat %q: %w", targetPath, lerr)
	}

	resolvedTarget, matchedRoot, err := importer.EnsureContainedInAny(allowedRoots, cleanTarget)
	if err != nil {
		return "", err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: refusing to delete symlink %q", importer.ErrPathTraversal, targetPath)
	}
	if resolvedTarget == matchedRoot {
		return "", fmt.Errorf("%w: refusing to delete root folder itself (%q)", importer.ErrPathOutsideAllowedRoot, resolvedTarget)
	}
	if err := ensureTargetDoesNotAffectAnyRoot(resolvedTarget, protectedRoots); err != nil {
		return "", err
	}
	if hasSeriesPath {
		resolvedInSeries, matchedSeries, err := importer.EnsureContainedInAny([]string{cleanSeriesPath}, cleanTarget)
		if err != nil {
			return "", err
		}
		if resolvedInSeries == matchedSeries {
			return "", fmt.Errorf("%w: refusing to delete series folder itself (%q)", importer.ErrPathOutsideAllowedRoot, resolvedInSeries)
		}
	}
	return resolvedTarget, nil
}

func validateAddSeriesPathInputs(rawRoot, explicitPath string) error {
	trimmedRoot := strings.TrimSpace(rawRoot)
	trimmedPath := strings.TrimSpace(explicitPath)

	if trimmedRoot == "" {
		if trimmedPath == "" {
			return fmt.Errorf("%w: root_folder_path must not be empty", ErrInvalidRootFolder)
		}
		if hasDotDot(trimmedPath) {
			return fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, explicitPath)
		}
		cleanedPath := filepath.Clean(trimmedPath)
		if !filepath.IsAbs(cleanedPath) {
			return fmt.Errorf("%w: series path %q must be absolute", ErrInvalidRootFolder, explicitPath)
		}
		if filepath.Dir(cleanedPath) == cleanedPath {
			return fmt.Errorf("%w: series path %q must not be filesystem root", ErrInvalidRootFolder, explicitPath)
		}
		return nil
	}

	rootFolder, err := validateRootFolderPath(trimmedRoot)
	if err != nil {
		return err
	}
	if trimmedPath != "" {
		return validateContainedLexical(rootFolder, filepath.Clean(trimmedPath))
	}
	return nil
}

func resolveSeriesPaths(rawRoot, explicitPath string, series domain.Series, naming domain.TVNamingConfig) (string, string, error) {
	trimmedRoot := strings.TrimSpace(rawRoot)
	trimmedPath := strings.TrimSpace(explicitPath)

	if trimmedRoot == "" {
		if trimmedPath == "" {
			return "", "", fmt.Errorf("%w: root_folder_path must not be empty", ErrInvalidRootFolder)
		}
		if hasDotDot(trimmedPath) {
			return "", "", fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, explicitPath)
		}
		cleanedPath := filepath.Clean(trimmedPath)
		if !filepath.IsAbs(cleanedPath) {
			return "", "", fmt.Errorf("%w: series path %q must be absolute", ErrInvalidRootFolder, explicitPath)
		}
		parent := filepath.Dir(cleanedPath)
		if parent == cleanedPath {
			return "", "", fmt.Errorf("%w: series path %q must not be filesystem root", ErrInvalidRootFolder, explicitPath)
		}
		return parent, cleanedPath, nil
	}

	rootFolder, err := validateRootFolderPath(trimmedRoot)
	if err != nil {
		return "", "", err
	}

	if trimmedPath != "" {
		cleanedPath := filepath.Clean(trimmedPath)
		if err := validateContainedLexical(rootFolder, cleanedPath); err != nil {
			return "", "", err
		}
		return rootFolder, cleanedPath, nil
	}

	folderName := organizer.BuildSeriesFolderName(series, naming)
	if strings.TrimSpace(folderName) == "" {
		return "", "", fmt.Errorf("%w: could not build series folder name for %q", ErrInvalidRootFolder, series.Title)
	}
	joined := filepath.Join(rootFolder, folderName)
	if err := validateContainedLexical(rootFolder, joined); err != nil {
		return "", "", err
	}
	return rootFolder, joined, nil
}

func normalizeMonitorOption(raw string) (string, error) {
	opt := strings.ToLower(strings.TrimSpace(raw))
	if opt == "" {
		return "all", nil
	}
	switch opt {
	case "all", "future", "missing", "existing", "firstseason", "latestseason", "pilot", "none":
		return opt, nil
	default:
		return "", fmt.Errorf("invalid monitor_option %q", raw)
	}
}

func applyMonitorOptions(
	metaSeasons []domain.Season,
	metaEpisodes []domain.Episode,
	option string,
	overrides []domain.Season,
	now time.Time,
) ([]domain.Season, []domain.Episode, error) {
	opt, err := normalizeMonitorOption(option)
	if err != nil {
		return nil, nil, err
	}

	seasonNums := collectSeasonNumbers(metaSeasons, metaEpisodes, overrides)
	firstSeason, hasFirst := firstRegularSeason(seasonNums)
	latestSeason, hasLatest := latestRegularSeason(seasonNums)

	episodes := make([]domain.Episode, len(metaEpisodes))
	copy(episodes, metaEpisodes)

	pilotEpisodeNumber, hasPilot := firstEpisodeInSeason(episodes, firstSeason)

	seasonHasMonitoredEp := make(map[int]bool, len(seasonNums))
	seasonHasAnyEp := make(map[int]bool, len(seasonNums))

	for i := range episodes {
		ep := &episodes[i]
		seasonHasAnyEp[ep.SeasonNumber] = true

		monitored := false
		if ep.SeasonNumber > 0 {
			switch opt {
			case "all":
				monitored = true
			case "future":
				monitored = !hasEpisodeAired(*ep, now)
			case "missing":
				monitored = !ep.HasFile()
			case "existing":
				monitored = ep.HasFile()
			case "firstseason":
				monitored = hasFirst && ep.SeasonNumber == firstSeason
			case "latestseason":
				monitored = hasLatest && ep.SeasonNumber == latestSeason
			case "pilot":
				monitored = hasFirst && hasPilot && ep.SeasonNumber == firstSeason && ep.EpisodeNumber == pilotEpisodeNumber
			case "none":
				monitored = false
			}
		}
		ep.Monitored = monitored
		if monitored {
			seasonHasMonitoredEp[ep.SeasonNumber] = true
		}
	}

	seasonMonitored := make(map[int]bool, len(seasonNums))
	for _, sn := range seasonNums {
		if sn == 0 {
			seasonMonitored[sn] = false
			continue
		}
		if seasonHasAnyEp[sn] {
			seasonMonitored[sn] = seasonHasMonitoredEp[sn]
			continue
		}
		switch opt {
		case "all", "missing":
			seasonMonitored[sn] = true
		case "firstseason":
			seasonMonitored[sn] = hasFirst && sn == firstSeason
		case "latestseason":
			seasonMonitored[sn] = hasLatest && sn == latestSeason
		default:
			seasonMonitored[sn] = false
		}
	}

	restrictive := opt != "all"
	for _, ov := range overrides {
		if restrictive && ov.Monitored {
			continue
		}
		prev := seasonMonitored[ov.SeasonNumber]
		seasonMonitored[ov.SeasonNumber] = ov.Monitored
		if !ov.Monitored {
			for i := range episodes {
				if episodes[i].SeasonNumber == ov.SeasonNumber {
					episodes[i].Monitored = false
				}
			}
		} else if !prev {
			for i := range episodes {
				if episodes[i].SeasonNumber == ov.SeasonNumber {
					episodes[i].Monitored = true
				}
			}
		}
	}

	seasons := make([]domain.Season, 0, len(seasonNums))
	for _, sn := range seasonNums {
		seasons = append(seasons, domain.Season{
			SeasonNumber: sn,
			Monitored:    seasonMonitored[sn],
		})
	}
	return seasons, episodes, nil
}

func collectSeasonNumbers(metaSeasons []domain.Season, episodes []domain.Episode, overrides []domain.Season) []int {
	seen := make(map[int]struct{})
	for _, s := range metaSeasons {
		seen[s.SeasonNumber] = struct{}{}
	}
	for _, ep := range episodes {
		seen[ep.SeasonNumber] = struct{}{}
	}
	for _, ov := range overrides {
		seen[ov.SeasonNumber] = struct{}{}
	}
	out := make([]int, 0, len(seen))
	for sn := range seen {
		out = append(out, sn)
	}
	sort.Ints(out)
	return out
}

func firstRegularSeason(seasonNums []int) (int, bool) {
	for _, sn := range seasonNums {
		if sn > 0 {
			return sn, true
		}
	}
	return 0, false
}

func latestRegularSeason(seasonNums []int) (int, bool) {
	for i := len(seasonNums) - 1; i >= 0; i-- {
		if seasonNums[i] > 0 {
			return seasonNums[i], true
		}
	}
	return 0, false
}

func firstEpisodeInSeason(episodes []domain.Episode, seasonNumber int) (int, bool) {
	found := false
	minEp := 0
	for _, ep := range episodes {
		if ep.SeasonNumber != seasonNumber {
			continue
		}
		if !found || ep.EpisodeNumber < minEp {
			minEp = ep.EpisodeNumber
			found = true
		}
	}
	return minEp, found
}

func episodeAirTime(ep domain.Episode) *time.Time {
	if ep.AirDateUTC != nil && !ep.AirDateUTC.IsZero() {
		t := ep.AirDateUTC.UTC()
		return &t
	}
	raw := strings.TrimSpace(ep.AirDate)
	if raw == "" {
		return nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		utc := t.UTC()
		return &utc
	}
	if t, err := parseTimestamp(raw); err == nil {
		return &t
	}
	return nil
}

func hasEpisodeAired(ep domain.Episode, now time.Time) bool {
	t := episodeAirTime(ep)
	if t == nil {
		return false
	}
	return !t.UTC().After(now.UTC())
}

func mergeSeriesForUpdate(existing, incoming domain.Series) domain.Series {
	out := existing
	out.Monitored = incoming.Monitored
	out.SeasonFolder = incoming.SeasonFolder
	out.UseSceneNumbering = incoming.UseSceneNumbering
	if incoming.QualityProfileID > 0 {
		out.QualityProfileID = incoming.QualityProfileID
	}
	if incoming.SeriesType != "" {
		out.SeriesType = incoming.SeriesType
	}
	if incoming.Status != "" {
		out.Status = incoming.Status
	}
	if t := strings.TrimSpace(incoming.Title); t != "" {
		out.Title = t
		out.SortTitle = strings.ToLower(organizer.TitleThe(t))
		out.CleanTitle = parser.CleanSeriesTitle(t)
	}
	if strings.TrimSpace(incoming.TitleSlug) != "" {
		out.TitleSlug = strings.TrimSpace(incoming.TitleSlug)
	}
	if strings.TrimSpace(incoming.Overview) != "" {
		out.Overview = incoming.Overview
	}
	if incoming.Runtime > 0 {
		out.Runtime = incoming.Runtime
	}
	if strings.TrimSpace(incoming.Network) != "" {
		out.Network = incoming.Network
	}
	if strings.TrimSpace(incoming.AirTime) != "" {
		out.AirTime = incoming.AirTime
	}
	if strings.TrimSpace(incoming.Certification) != "" {
		out.Certification = incoming.Certification
	}
	if len(incoming.Genres) > 0 {
		out.Genres = incoming.Genres
	}
	if len(incoming.Images) > 0 {
		out.Images = incoming.Images
	}
	return out
}

func mergeRefreshedSeries(existing, fresh domain.Series, now time.Time) domain.Series {
	updated := existing
	if fresh.TMDBID > 0 {
		updated.TMDBID = fresh.TMDBID
	}
	if strings.TrimSpace(fresh.IMDbID) != "" {
		updated.IMDbID = fresh.IMDbID
	}
	if fresh.TVMazeID > 0 {
		updated.TVMazeID = fresh.TVMazeID
	}
	if title := strings.TrimSpace(fresh.Title); title != "" {
		updated.Title = title
		updated.SortTitle = strings.ToLower(organizer.TitleThe(title))
		updated.CleanTitle = parser.CleanSeriesTitle(title)
		if slug := strings.TrimSpace(fresh.TitleSlug); slug != "" {
			updated.TitleSlug = slug
		} else if updated.TitleSlug == "" {
			updated.TitleSlug = slugifySeriesTitle(title)
		}
	} else if strings.TrimSpace(fresh.TitleSlug) != "" {
		updated.TitleSlug = strings.TrimSpace(fresh.TitleSlug)
	}
	updated.OriginalTitle = fresh.OriginalTitle
	if fresh.Year > 0 {
		updated.Year = fresh.Year
	}
	updated.Overview = fresh.Overview
	if fresh.Runtime > 0 {
		updated.Runtime = fresh.Runtime
	}
	updated.Network = fresh.Network
	updated.AirTime = fresh.AirTime
	updated.Certification = fresh.Certification
	if fresh.Status.Valid() {
		updated.Status = fresh.Status
	}
	if fresh.OriginalLanguage.ID > 0 {
		updated.OriginalLanguage = fresh.OriginalLanguage
	}
	updated.Genres = fresh.Genres
	updated.Ratings = fresh.Ratings
	updated.Images = fresh.Images
	updated.FirstAired = fresh.FirstAired
	updated.LastInfoSync = &now
	return updated
}

func replaceSeriesAltTitles(ctx context.Context, q *sqlc.Queries, seriesID int64, alts []domain.SeriesAltTitle) error {
	if err := q.DeleteSeriesAltTitlesBySeries(ctx, seriesID); err != nil {
		return fmt.Errorf("delete old alt titles for series %d: %w", seriesID, err)
	}
	for _, at := range alts {
		clean := at.CleanTitle
		if clean == "" {
			clean = parser.CleanSeriesTitle(at.Title)
		}
		if _, err := q.AddSeriesAltTitle(ctx, sqlc.AddSeriesAltTitleParams{
			SeriesID:          seriesID,
			Title:             at.Title,
			CleanTitle:        clean,
			SeasonNumber:      nullIntPtr(at.SeasonNumber),
			SceneSeasonNumber: nullIntPtr(at.SceneSeasonNumber),
		}); err != nil {
			return fmt.Errorf("insert series alt title %q: %w", at.Title, err)
		}
	}
	return nil
}

func dedupeSeriesAltTitles(alts []domain.SeriesAltTitle) []domain.SeriesAltTitle {
	type altKey struct {
		title  string
		season int
		hasS   bool
	}
	seen := make(map[altKey]struct{}, len(alts))
	out := make([]domain.SeriesAltTitle, 0, len(alts))
	for _, at := range alts {
		title := strings.TrimSpace(at.Title)
		if title == "" {
			continue
		}
		var k altKey
		k.title = strings.ToLower(title)
		if at.SeasonNumber != nil {
			k.season = *at.SeasonNumber
			k.hasS = true
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		at.Title = title
		at.CleanTitle = parser.CleanSeriesTitle(title)
		out = append(out, at)
	}
	return out
}

func isUniqueTVDBError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") && strings.Contains(msg, "tvdb_id")
}

func slugifySeriesTitle(title string) string {
	trimmed := strings.TrimSpace(strings.ToLower(title))
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	lastDash := false
	for _, r := range trimmed {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

func boolToInt64(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

func nullIntPtr(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func intPtrFromNull(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

func marshalSeriesJSON(s domain.Series) (genresJSON, ratingsJSON, imagesJSON string, err error) {
	genres := s.Genres
	if genres == nil {
		genres = []string{}
	}
	gb, err := json.Marshal(genres)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal series genres: %w", err)
	}
	rb, err := json.Marshal(s.Ratings)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal series ratings: %w", err)
	}
	images := s.Images
	if images == nil {
		images = []domain.Image{}
	}
	ib, err := json.Marshal(images)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal series images: %w", err)
	}
	return string(gb), string(rb), string(ib), nil
}

func toCreateSeriesParams(s domain.Series) (sqlc.CreateSeriesParams, error) {
	genresJSON, ratingsJSON, imagesJSON, err := marshalSeriesJSON(s)
	if err != nil {
		return sqlc.CreateSeriesParams{}, err
	}
	addedAt := s.AddedAt.UTC()
	if addedAt.IsZero() {
		addedAt = time.Now().UTC()
	}
	origLangID := s.OriginalLanguage.ID
	if origLangID <= 0 {
		origLangID = domain.LanguageEnglish.ID
	}
	return sqlc.CreateSeriesParams{
		TvdbID:             int64(s.TVDBID),
		TmdbID:             int64(s.TMDBID),
		ImdbID:             s.IMDbID,
		TvmazeID:           int64(s.TVMazeID),
		Title:              s.Title,
		OriginalTitle:      s.OriginalTitle,
		SortTitle:          s.SortTitle,
		CleanTitle:         s.CleanTitle,
		TitleSlug:          s.TitleSlug,
		Year:               int64(s.Year),
		Overview:           s.Overview,
		Runtime:            int64(s.Runtime),
		Network:            s.Network,
		AirTime:            s.AirTime,
		Certification:      s.Certification,
		Status:             string(s.Status),
		SeriesType:         string(s.SeriesType),
		Monitored:          boolToInt64(s.Monitored),
		SeasonFolder:       boolToInt64(s.SeasonFolder),
		UseSceneNumbering:  boolToInt64(s.UseSceneNumbering),
		Path:               s.Path,
		RootFolderPath:     s.RootFolderPath,
		QualityProfileID:   s.QualityProfileID,
		OriginalLanguageID: int64(origLangID),
		GenresJson:         genresJSON,
		RatingsJson:        ratingsJSON,
		ImagesJson:         imagesJSON,
		FirstAired:         nullTimeStr(s.FirstAired),
		AddedAt:            addedAt.Format(time.RFC3339),
		LastInfoSync:       nullTimeStr(s.LastInfoSync),
	}, nil
}

func toUpdateSeriesParams(s domain.Series) (sqlc.UpdateSeriesParams, error) {
	genresJSON, ratingsJSON, imagesJSON, err := marshalSeriesJSON(s)
	if err != nil {
		return sqlc.UpdateSeriesParams{}, err
	}
	origLangID := s.OriginalLanguage.ID
	if origLangID <= 0 {
		origLangID = domain.LanguageEnglish.ID
	}
	return sqlc.UpdateSeriesParams{
		TmdbID:             int64(s.TMDBID),
		ImdbID:             s.IMDbID,
		TvmazeID:           int64(s.TVMazeID),
		Title:              s.Title,
		OriginalTitle:      s.OriginalTitle,
		SortTitle:          s.SortTitle,
		CleanTitle:         s.CleanTitle,
		TitleSlug:          s.TitleSlug,
		Year:               int64(s.Year),
		Overview:           s.Overview,
		Runtime:            int64(s.Runtime),
		Network:            s.Network,
		AirTime:            s.AirTime,
		Certification:      s.Certification,
		Status:             string(s.Status),
		SeriesType:         string(s.SeriesType),
		Monitored:          boolToInt64(s.Monitored),
		SeasonFolder:       boolToInt64(s.SeasonFolder),
		UseSceneNumbering:  boolToInt64(s.UseSceneNumbering),
		Path:               s.Path,
		RootFolderPath:     s.RootFolderPath,
		QualityProfileID:   s.QualityProfileID,
		OriginalLanguageID: int64(origLangID),
		GenresJson:         genresJSON,
		RatingsJson:        ratingsJSON,
		ImagesJson:         imagesJSON,
		FirstAired:         nullTimeStr(s.FirstAired),
		LastInfoSync:       nullTimeStr(s.LastInfoSync),
		ID:                 s.ID,
	}, nil
}

func toUpsertEpisodeParams(seriesID int64, ep domain.Episode) sqlc.UpsertEpisodeParams {
	var fileID sql.NullInt64
	if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
		fileID = sql.NullInt64{Int64: *ep.EpisodeFileID, Valid: true}
	}
	airUTC := episodeAirTime(ep)
	return sqlc.UpsertEpisodeParams{
		SeriesID:                   seriesID,
		TvdbID:                     int64(ep.TVDBID),
		SeasonNumber:               int64(ep.SeasonNumber),
		EpisodeNumber:              int64(ep.EpisodeNumber),
		AbsoluteEpisodeNumber:      nullIntPtr(ep.AbsoluteEpisodeNumber),
		SceneSeasonNumber:          nullIntPtr(ep.SceneSeasonNumber),
		SceneEpisodeNumber:         nullIntPtr(ep.SceneEpisodeNumber),
		SceneAbsoluteEpisodeNumber: nullIntPtr(ep.SceneAbsoluteEpisodeNumber),
		Title:                      ep.Title,
		Overview:                   ep.Overview,
		AirDate:                    ep.AirDate,
		AirDateUtc:                 nullTimeStr(airUTC),
		Runtime:                    int64(ep.Runtime),
		Monitored:                  boolToInt64(ep.Monitored),
		EpisodeFileID:              fileID,
		FinaleType:                 ep.FinaleType,
		Grabbed:                    boolToInt64(ep.Grabbed),
	}
}

func seriesFromSQLC(row sqlc.Series) (domain.Series, error) {
	var genres []string
	if strings.TrimSpace(row.GenresJson) != "" {
		if err := json.Unmarshal([]byte(row.GenresJson), &genres); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal genres for series %d: %w", row.ID, err)
		}
	}
	var ratings domain.Ratings
	if strings.TrimSpace(row.RatingsJson) != "" {
		if err := json.Unmarshal([]byte(row.RatingsJson), &ratings); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal ratings for series %d: %w", row.ID, err)
		}
	}
	var images []domain.Image
	if strings.TrimSpace(row.ImagesJson) != "" {
		if err := json.Unmarshal([]byte(row.ImagesJson), &images); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal images for series %d: %w", row.ID, err)
		}
	}

	origLang, ok := domain.LanguageByID(int(row.OriginalLanguageID))
	if !ok {
		origLang = domain.LanguageUnknown
	}
	addedAt, _ := parseTimestamp(row.AddedAt)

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
		OriginalLanguage:  origLang,
		Genres:            genres,
		Ratings:           ratings,
		Images:            images,
		FirstAired:        parseNullTimestamp(row.FirstAired),
		AddedAt:           addedAt,
		LastInfoSync:      parseNullTimestamp(row.LastInfoSync),
	}, nil
}

func seasonFromSQLC(row sqlc.Season) domain.Season {
	return domain.Season{
		ID:           row.ID,
		SeriesID:     row.SeriesID,
		SeasonNumber: int(row.SeasonNumber),
		Monitored:    row.Monitored != 0,
	}
}

func seriesAltTitleFromSQLC(row sqlc.SeriesAltTitle) domain.SeriesAltTitle {
	return domain.SeriesAltTitle{
		ID:                row.ID,
		SeriesID:          row.SeriesID,
		Title:             row.Title,
		CleanTitle:        row.CleanTitle,
		SeasonNumber:      intPtrFromNull(row.SeasonNumber),
		SceneSeasonNumber: intPtrFromNull(row.SceneSeasonNumber),
	}
}

func episodeFromSQLC(row sqlc.Episode) domain.Episode {
	var fileID *int64
	if row.EpisodeFileID.Valid {
		v := row.EpisodeFileID.Int64
		fileID = &v
	}
	return domain.Episode{
		ID:                         row.ID,
		SeriesID:                   row.SeriesID,
		TVDBID:                     int(row.TvdbID),
		SeasonNumber:               int(row.SeasonNumber),
		EpisodeNumber:              int(row.EpisodeNumber),
		AbsoluteEpisodeNumber:      intPtrFromNull(row.AbsoluteEpisodeNumber),
		SceneSeasonNumber:          intPtrFromNull(row.SceneSeasonNumber),
		SceneEpisodeNumber:         intPtrFromNull(row.SceneEpisodeNumber),
		SceneAbsoluteEpisodeNumber: intPtrFromNull(row.SceneAbsoluteEpisodeNumber),
		Title:                      row.Title,
		Overview:                   row.Overview,
		AirDate:                    row.AirDate,
		AirDateUTC:                 parseNullTimestamp(row.AirDateUtc),
		Runtime:                    int(row.Runtime),
		Monitored:                  row.Monitored != 0,
		EpisodeFileID:              fileID,
		FinaleType:                 row.FinaleType,
		Grabbed:                    row.Grabbed != 0,
	}
}

func episodeFileFromSQLC(row sqlc.EpisodeFile) (domain.EpisodeFile, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		if err := json.Unmarshal([]byte(row.QualityJson), &quality); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal quality for episode file %d: %w", row.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(row.LanguagesJson), &langs); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal languages for episode file %d: %w", row.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if row.MediaInfoJson.Valid && strings.TrimSpace(row.MediaInfoJson.String) != "" {
		var parsed domain.MediaInfo
		if err := json.Unmarshal([]byte(row.MediaInfoJson.String), &parsed); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal mediaInfo for episode file %d: %w", row.ID, err)
		}
		mi = &parsed
	}
	dateAdded, _ := parseTimestamp(row.DateAdded)

	return domain.EpisodeFile{
		ID:               row.ID,
		SeriesID:         row.SeriesID,
		SeasonNumber:     int(row.SeasonNumber),
		RelativePath:     row.RelativePath,
		Path:             row.Path,
		Size:             row.Size,
		DateAdded:        dateAdded,
		OriginalFilePath: row.OriginalFilePath,
		SceneName:        row.SceneName,
		ReleaseGroup:     row.ReleaseGroup,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(row.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}

// ensureSeriesPathUnused rejects a series path that equals, contains, or lies
// inside another series' directory, so a move or rename cannot merge two
// series' files. Comparison ignores case to stay safe on case-insensitive
// filesystems.
func ensureSeriesPathUnused(ctx context.Context, q *sqlc.Queries, seriesID int64, path string) error {
	rows, err := q.ListSeries(ctx)
	if err != nil {
		return fmt.Errorf("list series for path check: %w", err)
	}
	for _, other := range rows {
		if other.ID == seriesID || strings.TrimSpace(other.Path) == "" {
			continue
		}
		if pathsOverlap(path, other.Path) {
			return fmt.Errorf("%w: %q and %q (%s)", ErrSeriesPathInUse, path, other.Path, other.Title)
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	a = strings.ToLower(filepath.Clean(a))
	b = strings.ToLower(filepath.Clean(b))
	sep := string(filepath.Separator)
	return a == b || strings.HasPrefix(a, strings.TrimSuffix(b, sep)+sep) || strings.HasPrefix(b, strings.TrimSuffix(a, sep)+sep)
}
