package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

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
	// ErrMovieAlreadyExists is returned when adding a movie whose TMDB ID is already in the library.
	ErrMovieAlreadyExists = errors.New("movie already exists in library")
	// ErrMovieNotFound is returned when a requested movie does not exist in the library.
	ErrMovieNotFound = errors.New("movie not found in library")
	// ErrInvalidRootFolder is returned when a root folder or destination path fails validation.
	ErrInvalidRootFolder = errors.New("invalid root folder or movie path")
	// ErrMoviePathConflict is returned when a movie's persisted path changed concurrently before a move.
	ErrMoviePathConflict = errors.New("movie path changed concurrently")
)

var bareIMDbRegex = regexp.MustCompile(`(?i)^tt\d{6,10}$`)

// ServiceConfig configures a library Service.
type ServiceConfig struct {
	Store     *store.Store
	Provider  metadata.Provider
	Organizer *organizer.Builder
	Enricher  metadata.RatingEnricher
	Now       func() time.Time
	// FS is the filesystem movie moves run on through the file journal;
	// nil is the operating system's.
	FS fsjournal.FS
}

// AddMovieRequest describes parameters for adding a movie to the library.
type AddMovieRequest struct {
	TMDBID              int                `json:"tmdbId"`
	QualityProfileID    int64              `json:"qualityProfileId"`
	RootFolderPath      string             `json:"rootFolderPath"`
	Path                string             `json:"path,omitempty"`
	MinimumAvailability domain.MovieStatus `json:"minimumAvailability,omitempty"`
	Monitored           bool               `json:"monitored"`
	Tags                []int64            `json:"tags,omitempty"`
}

// DeleteOptions controls side effects when deleting a movie from the library.
type DeleteOptions struct {
	DeleteFiles        bool `json:"deleteFiles"`
	AddImportExclusion bool `json:"addImportExclusion"`
}

// MovieUpdateOptions controls UpdateMovieWithMove.
type MovieUpdateOptions struct {
	// ExpectedOldPath, when non-nil, must match the movie's current persisted path under
	// the per-movie lock; otherwise ErrMoviePathConflict is returned.
	ExpectedOldPath *string
	// Edit reapplies a partial update to the current movie under the lock.
	Edit func(domain.Movie) domain.Movie
	// MoveFiles moves the movie's folder on disk to the updated path, in
	// the same journal group as the catalog update.
	MoveFiles bool
}

// Service manages movie lookup, persistence, refresh, and deletion.
type Service struct {
	store     *store.Store
	provider  metadata.Provider
	organizer *organizer.Builder
	enricher  metadata.RatingEnricher
	nowFn     func() time.Time
	fs        fsjournal.FS
}

// NewService constructs a library Service.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("library service requires store")
	}
	org := cfg.Organizer
	if org == nil {
		org = organizer.NewBuilder(organizer.DefaultNamingConfig())
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	fsys := cfg.FS
	if fsys == nil {
		fsys = fsjournal.OS{}
	}
	return &Service{
		store:     cfg.Store,
		provider:  cfg.Provider,
		organizer: org,
		enricher:  cfg.Enricher,
		nowFn:     nowFn,
		fs:        fsys,
	}, nil
}

// LockMovie acquires the per-movie mutation lock for a positive movieID.
// The caller must call Unlock on the returned lock. LockMovie returns an error
// for a nonpositive movieID or if ctx ends before the lock is acquired.
func (s *Service) LockMovie(ctx context.Context, movieID int64) (*fsjournal.MediaLock, error) {
	return fsjournal.LockMedia(ctx, s.store, fsjournal.Movie(movieID))
}

// Lookup searches metadata for term (`tmdb:<id>`, `imdb:<tt...>`, bare `tt\d+`, or free-text)
// and annotates matches that already exist in the local database.
func (s *Service) Lookup(ctx context.Context, term string) ([]domain.Movie, error) {
	if s.provider == nil {
		return nil, errors.New("metadata provider is not configured")
	}

	trimmed := strings.TrimSpace(term)
	if trimmed == "" {
		return nil, nil
	}

	results, err := s.lookupUpstream(ctx, trimmed)
	if err != nil {
		if errors.Is(err, metadata.ErrNotFound) {
			return []domain.Movie{}, nil
		}
		return nil, err
	}
	if len(results) == 0 {
		return []domain.Movie{}, nil
	}

	localRows, err := s.store.ReadQueries().ListMovies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list local movies for lookup annotation: %w", err)
	}
	byTMDB := make(map[int]sqlc.Movie, len(localRows))
	for _, row := range localRows {
		byTMDB[int(row.TmdbID)] = row
	}

	for i := range results {
		if local, ok := byTMDB[results[i].TMDBID]; ok {
			annotateWithLocal(&results[i], local)
		}
	}
	return results, nil
}

func (s *Service) lookupUpstream(ctx context.Context, term string) ([]domain.Movie, error) {
	lower := strings.ToLower(term)
	switch {
	case strings.HasPrefix(lower, "tmdb:"):
		rawID := strings.TrimSpace(term[len("tmdb:"):])
		id, err := strconv.Atoi(rawID)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid tmdb lookup id %q", rawID)
		}
		movie, err := s.provider.LookupTMDB(ctx, id)
		if err != nil {
			return nil, err
		}
		if movie == nil {
			return nil, nil
		}
		return []domain.Movie{*movie}, nil

	case strings.HasPrefix(lower, "imdb:"):
		rawID := strings.TrimSpace(term[len("imdb:"):])
		normalized := parser.NormalizeImdbID(rawID)
		if normalized == "" {
			return nil, fmt.Errorf("invalid imdb lookup id %q", rawID)
		}
		movie, err := s.provider.LookupIMDB(ctx, normalized)
		if err != nil {
			return nil, err
		}
		if movie == nil {
			return nil, nil
		}
		return []domain.Movie{*movie}, nil

	case bareIMDbRegex.MatchString(term):
		normalized := parser.NormalizeImdbID(term)
		movie, err := s.provider.LookupIMDB(ctx, normalized)
		if err != nil {
			return nil, err
		}
		if movie == nil {
			return nil, nil
		}
		return []domain.Movie{*movie}, nil

	default:
		return s.provider.Search(ctx, term)
	}
}

func annotateWithLocal(m *domain.Movie, local sqlc.Movie) {
	m.ID = local.ID
	m.Path = local.Path
	m.RootFolderPath = local.RootFolderPath
	m.Monitored = local.Monitored != 0
	m.QualityProfileID = local.QualityProfileID
	m.MinimumAvailability = domain.MovieStatus(local.MinimumAvailability)
	if t, err := parseTimestamp(local.AddedAt); err == nil {
		m.AddedAt = t
	}
}

// AddMovie fetches TMDB metadata, computes derived fields and folder path, and atomically
// persists the movie, its alternate titles, and tags.
func (s *Service) AddMovie(ctx context.Context, req AddMovieRequest) (*domain.Movie, error) {
	if s.provider == nil {
		return nil, errors.New("metadata provider is not configured")
	}
	if req.TMDBID <= 0 {
		return nil, fmt.Errorf("invalid tmdb_id %d", req.TMDBID)
	}
	if req.QualityProfileID <= 0 {
		return nil, fmt.Errorf("invalid quality_profile_id %d", req.QualityProfileID)
	}

	minAvail := req.MinimumAvailability
	if minAvail == "" {
		minAvail = domain.MovieStatusAnnounced
	}
	if !minAvail.Valid() {
		return nil, fmt.Errorf("invalid minimum_availability %q", minAvail)
	}

	rootFolder, err := validateRootFolderPath(req.RootFolderPath)
	if err != nil {
		return nil, err
	}

	if _, err := s.store.ReadQueries().GetMovieByTMDBID(ctx, int64(req.TMDBID)); err == nil {
		return nil, ErrMovieAlreadyExists
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("check existing movie by tmdb_id: %w", err)
	}

	meta, err := s.provider.LookupTMDB(ctx, req.TMDBID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, metadata.ErrNotFound
	}
	if s.enricher != nil {
		_ = s.enricher.Enrich(ctx, meta)
	}

	now := s.nowFn().UTC()
	movie := *meta
	movie.MinimumAvailability = minAvail
	movie.Monitored = req.Monitored
	movie.QualityProfileID = req.QualityProfileID
	movie.RootFolderPath = rootFolder
	movie.Status = CalculateStatus(movie.InCinemas, movie.DigitalRelease, movie.PhysicalRelease, now)
	movie.CleanTitle = parser.CleanMovieTitle(movie.Title)
	movie.SortTitle = strings.ToLower(organizer.TitleThe(movie.Title))
	movie.AddedAt = now
	movie.LastInfoSync = &now

	moviePath, err := s.resolveMoviePath(rootFolder, req.Path, movie)
	if err != nil {
		return nil, err
	}
	movie.Path = moviePath
	// A delete of another movie that committed but has not finished may
	// still remove files here once replayed.
	if err := settleOpsUnder(ctx, s.store, s.fs, s.nowFn, moviePath, fsjournal.Media{}); err != nil {
		return nil, err
	}

	tags := dedupeInt64s(req.Tags)
	altTitles := dedupeAltTitles(movie.AlternateTitles)

	var createdID int64
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		params, perr := toCreateMovieParams(movie)
		if perr != nil {
			return perr
		}
		created, cerr := q.CreateMovie(ctx, params)
		if cerr != nil {
			if isUniqueTMDBError(cerr) {
				return ErrMovieAlreadyExists
			}
			return fmt.Errorf("create movie: %w", cerr)
		}
		createdID = created.ID
		if err := refuseOpsUnder(ctx, q, moviePath, fsjournal.Media{}); err != nil {
			return err
		}

		if err := insertAltTitles(ctx, q, createdID, altTitles); err != nil {
			return err
		}
		for _, tagID := range tags {
			if err := q.AddMovieTag(ctx, sqlc.AddMovieTagParams{
				MovieID: createdID,
				TagID:   tagID,
			}); err != nil {
				return fmt.Errorf("add movie tag %d: %w", tagID, err)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return s.GetMovie(ctx, createdID)
}

// GetMovie loads a movie by primary ID along with its tags, alternate titles, and movie file ID.
func (s *Service) GetMovie(ctx context.Context, id int64) (*domain.Movie, error) {
	row, err := s.store.ReadQueries().GetMovie(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrMovieNotFound
		}
		return nil, fmt.Errorf("get movie %d: %w", id, err)
	}
	return s.hydrateMovie(ctx, row)
}

// GetMovieByTMDB loads a movie by TMDB ID along with its tags, alternate titles, and movie file ID.
func (s *Service) GetMovieByTMDB(ctx context.Context, tmdbID int) (*domain.Movie, error) {
	row, err := s.store.ReadQueries().GetMovieByTMDBID(ctx, int64(tmdbID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrMovieNotFound
		}
		return nil, fmt.Errorf("get movie by tmdb %d: %w", tmdbID, err)
	}
	return s.hydrateMovie(ctx, row)
}

// ListMovies returns all movies in the library ordered by sort title, hydrated with tags,
// alternate titles, and linked movie file IDs.
func (s *Service) ListMovies(ctx context.Context) ([]domain.Movie, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListMovies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movies: %w", err)
	}
	if len(rows) == 0 {
		return []domain.Movie{}, nil
	}

	files, err := q.ListMovieFiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movie files: %w", err)
	}
	fileByMovie := make(map[int64]int64, len(files))
	for _, f := range files {
		fileByMovie[f.MovieID] = f.ID
	}

	allAlts, err := q.ListAllMovieAltTitles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movie alt titles: %w", err)
	}
	altsByMovie := make(map[int64][]domain.MovieAltTitle)
	for _, at := range allAlts {
		altsByMovie[at.MovieID] = append(altsByMovie[at.MovieID], altTitleFromSQLC(at))
	}

	allTags, err := q.ListAllMovieTags(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movie tags: %w", err)
	}
	tagsByMovie := make(map[int64][]int64)
	for _, mt := range allTags {
		tagsByMovie[mt.MovieID] = append(tagsByMovie[mt.MovieID], mt.TagID)
	}

	out := make([]domain.Movie, 0, len(rows))
	for _, row := range rows {
		m, err := movieFromSQLC(row)
		if err != nil {
			return nil, err
		}
		if fid, ok := fileByMovie[row.ID]; ok {
			m.MovieFileID = &fid
		}
		if alts := altsByMovie[row.ID]; len(alts) > 0 {
			m.AlternateTitles = alts
		}
		if tags := tagsByMovie[row.ID]; len(tags) > 0 {
			m.Tags = tags
		}
		out = append(out, m)
	}
	return out, nil
}

// UpdateMovie updates an existing movie record and its tag associations atomically.
func (s *Service) UpdateMovie(ctx context.Context, movie domain.Movie) (*domain.Movie, error) {
	return s.UpdateMovieWithMove(ctx, movie, MovieUpdateOptions{})
}

// UpdateMovieWithMove serializes updates for movie.ID, validates the updated movie,
// optionally verifies the expected persisted path, and commits the movie record and
// tag associations. With MoveFiles it moves the movie's folder to the updated path as
// one journal group whose commit also rewrites the movie file paths, so a crash at
// any point leaves the folder and the catalog agreeing.
func (s *Service) UpdateMovieWithMove(
	ctx context.Context,
	movie domain.Movie,
	opts MovieUpdateOptions,
) (*domain.Movie, error) {
	if movie.ID <= 0 {
		return nil, ErrMovieNotFound
	}
	lock, err := s.LockMovie(ctx, movie.ID)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	if err := s.SettleMovie(ctx, lock); err != nil {
		return nil, err
	}

	curRow, err := s.store.ReadQueries().GetMovie(ctx, movie.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMovieNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get movie %d before update: %w", movie.ID, err)
	}
	if opts.ExpectedOldPath != nil && filepath.Clean(curRow.Path) != filepath.Clean(*opts.ExpectedOldPath) {
		return nil, fmt.Errorf("%w: expected %q, found %q", ErrMoviePathConflict, *opts.ExpectedOldPath, curRow.Path)
	}
	if opts.Edit != nil {
		current, err := s.GetMovie(ctx, movie.ID)
		if err != nil {
			return nil, err
		}
		movie = opts.Edit(*current)
		movie.ID = curRow.ID
	}
	cleaned, err := s.validateMovieUpdate(ctx, movie)
	if err != nil {
		return nil, err
	}
	if err := s.checkMovieImportCleanupBeforePathChange(ctx, cleaned.ID, curRow.Path, cleaned.Path); err != nil {
		return nil, err
	}

	tags := dedupeInt64s(cleaned.Tags)
	write := func(moved bool) func(q *sqlc.Queries) error {
		return func(q *sqlc.Queries) error {
			if err := writeMovieUpdate(ctx, q, cleaned, tags, moved); err != nil {
				return err
			}
			if filepath.Clean(curRow.Path) == filepath.Clean(cleaned.Path) {
				return nil
			}
			return refuseOpsUnder(ctx, q, cleaned.Path, fsjournal.Movie(cleaned.ID))
		}
	}
	if opts.MoveFiles {
		moved, err := s.moveMovie(ctx, lock, cleaned.ID, curRow.Path, cleaned.Path, write(true))
		if err != nil {
			return nil, err
		}
		if moved {
			return s.GetMovie(ctx, cleaned.ID)
		}
	}
	if err := s.store.WithTx(ctx, write(false)); err != nil {
		return nil, err
	}
	return s.GetMovie(ctx, cleaned.ID)
}

// writeMovieUpdate writes the movie record and its tags and, when its
// folder moved, the paths of its files below the new folder.
func writeMovieUpdate(ctx context.Context, q *sqlc.Queries, cleaned domain.Movie, tags []int64, moved bool) error {
	params, err := toUpdateMovieParams(cleaned)
	if err != nil {
		return err
	}
	if _, err := q.UpdateMovie(ctx, params); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMovieNotFound
		}
		return fmt.Errorf("update movie %d: %w", cleaned.ID, err)
	}
	if err := q.ClearMovieTags(ctx, cleaned.ID); err != nil {
		return fmt.Errorf("clear movie tags %d: %w", cleaned.ID, err)
	}
	for _, tagID := range tags {
		if err := q.AddMovieTag(ctx, sqlc.AddMovieTagParams{
			MovieID: cleaned.ID,
			TagID:   tagID,
		}); err != nil {
			return fmt.Errorf("add movie tag %d: %w", tagID, err)
		}
	}
	if moved {
		mfs, err := q.ListMovieFilesByMovie(ctx, cleaned.ID)
		if err != nil {
			return fmt.Errorf("list movie files: %w", err)
		}
		for _, mf := range mfs {
			if !filepath.IsLocal(mf.RelativePath) || filepath.Clean(mf.RelativePath) == "." || hasDotDot(mf.RelativePath) {
				return fmt.Errorf("cannot move movie file %d: invalid relative path %q", mf.ID, mf.RelativePath)
			}
			newFilePath := filepath.Join(cleaned.Path, mf.RelativePath)
			if _, err := q.UpdateMovieFile(ctx, sqlc.UpdateMovieFileParams{
				ID:               mf.ID,
				RelativePath:     mf.RelativePath,
				Path:             newFilePath,
				Size:             mf.Size,
				OriginalFilePath: mf.OriginalFilePath,
				SceneName:        mf.SceneName,
				ReleaseGroup:     mf.ReleaseGroup,
				Edition:          mf.Edition,
				QualityJson:      mf.QualityJson,
				LanguagesJson:    mf.LanguagesJson,
				IndexerFlags:     mf.IndexerFlags,
				MediaInfoJson:    mf.MediaInfoJson,
			}); err != nil {
				return fmt.Errorf("update movie file %d path: %w", mf.ID, err)
			}
		}
	}
	return nil
}

func (s *Service) validateMovieUpdate(ctx context.Context, movie domain.Movie) (domain.Movie, error) {
	if movie.ID <= 0 {
		return domain.Movie{}, ErrMovieNotFound
	}
	if movie.MinimumAvailability != "" && !movie.MinimumAvailability.Valid() {
		return domain.Movie{}, fmt.Errorf("invalid minimum_availability %q", movie.MinimumAvailability)
	}
	if strings.TrimSpace(movie.RootFolderPath) != "" {
		cleanedRoot, err := validateRootFolderPath(movie.RootFolderPath)
		if err != nil {
			return domain.Movie{}, err
		}
		movie.RootFolderPath = cleanedRoot
		if strings.TrimSpace(movie.Path) != "" {
			if movie.Path, err = validatedMediaPath([]string{cleanedRoot}, movie.Path); err != nil {
				return domain.Movie{}, err
			}
		}
	} else if strings.TrimSpace(movie.Path) != "" {
		if hasDotDot(movie.Path) {
			return domain.Movie{}, fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, movie.Path)
		}
		cleanedPath := filepath.Clean(movie.Path)
		if !filepath.IsAbs(cleanedPath) {
			return domain.Movie{}, fmt.Errorf("%w: movie path %q must be absolute", ErrInvalidRootFolder, movie.Path)
		}
		movie.Path = cleanedPath
	}

	if strings.TrimSpace(movie.Path) != "" {
		roots, err := configuredRootFolders(ctx, s.store)
		if err != nil {
			return domain.Movie{}, err
		}
		if len(roots) > 0 {
			if movie.Path, err = validatedMediaPath(roots, movie.Path); err != nil {
				return domain.Movie{}, err
			}
		}
	}
	return movie, nil
}

// ValidateMovieUpdate checks an editor item before any item in its batch is
// saved. With moveFiles it also checks the move the update would make,
// decided as UpdateMovieWithMove decides it: on the validated path against
// the stored one, so an alias of the current folder moves nothing.
func (s *Service) ValidateMovieUpdate(ctx context.Context, movie domain.Movie, moveFiles bool) error {
	cleaned, err := s.validateMovieUpdate(ctx, movie)
	if err != nil {
		return err
	}
	lock, err := s.LockMovie(ctx, cleaned.ID)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	if err := s.SettleMovie(ctx, lock); err != nil {
		return err
	}
	current, err := s.store.ReadQueries().GetMovie(ctx, cleaned.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMovieNotFound
	}
	if err != nil {
		return err
	}
	if err := s.checkMovieImportCleanupBeforePathChange(ctx, cleaned.ID, current.Path, cleaned.Path); err != nil {
		return err
	}
	if !moveFiles || strings.TrimSpace(current.Path) == "" || strings.TrimSpace(cleaned.Path) == "" || filepath.Clean(current.Path) == filepath.Clean(cleaned.Path) {
		return nil
	}
	from, to, err := s.ValidateStoredMovieMove(ctx, cleaned.ID, current.Path, cleaned.Path)
	if err != nil {
		return err
	}
	if _, _, err := checkMovieFolders(from, to); err != nil {
		return err
	}
	// A refusal checked only once the batch runs would stop it after
	// earlier movies had already moved.
	return RefuseUnverifiedMovieFolder(ctx, s.store.ReadQueries(), cleaned.ID, current.Path, cleaned.Path)
}

func (s *Service) checkMovieImportCleanupBeforePathChange(ctx context.Context, movieID int64, oldPath, newPath string) error {
	if filepath.Clean(oldPath) == filepath.Clean(newPath) {
		return nil
	}
	// The caller holds this movie's lock, so another media's unfinished
	// operations under the new path are refused rather than settled here.
	if others, err := openOpsUnder(ctx, s.store, newPath, fsjournal.Movie(movieID)); err != nil {
		return err
	} else if len(others) > 0 {
		return fmt.Errorf("%w: unfinished file operations of %s still change files under %q", ErrInvalidRootFolder, others[0], newPath)
	}
	pending, err := importer.MovieCleanupPending(ctx, s.store, movieID)
	if err != nil {
		return err
	}
	if !pending {
		return nil
	}
	oldDir, oldErr := filepath.EvalSymlinks(oldPath)
	newDir, newErr := filepath.EvalSymlinks(newPath)
	if oldErr == nil && newErr == nil && oldDir == newDir {
		return nil // A spelling-only edit does not invalidate absolute journal paths.
	}
	return fmt.Errorf("%w: retry pending import cleanup before changing the movie path", ErrInvalidRootFolder)
}

// DeleteMovie removes a movie from the database, optionally recording an
// import exclusion. With DeleteFiles it also deletes the movie's folder,
// strictly contained inside a root folder, or moves it into the recycle bin
// when one is configured: the catalog commit comes first, then the folder
// goes through the file journal.
func (s *Service) DeleteMovie(ctx context.Context, id int64, opts DeleteOptions) error {
	if id <= 0 {
		return ErrMovieNotFound
	}
	lock, err := s.LockMovie(ctx, id)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	// An interrupted move must finish before the folder is deleted: its
	// source removal needs the destination it copied to.
	if err := s.SettleMovie(ctx, lock); err != nil {
		return err
	}

	existing, err := s.GetMovie(ctx, id)
	if err != nil {
		return err
	}

	commit := func(q *sqlc.Queries) error {
		if opts.AddImportExclusion {
			if _, err := q.GetImportExclusionByTMDBID(ctx, int64(existing.TMDBID)); errors.Is(err, sql.ErrNoRows) {
				if _, err := q.CreateImportExclusion(ctx, sqlc.CreateImportExclusionParams{
					TmdbID:     int64(existing.TMDBID),
					MovieTitle: existing.Title,
					MovieYear:  int64(existing.Year),
				}); err != nil {
					return fmt.Errorf("create import exclusion: %w", err)
				}
			} else if err != nil {
				return fmt.Errorf("check import exclusion: %w", err)
			}
		}

		if err := q.DeleteMovie(ctx, id); err != nil {
			return fmt.Errorf("delete movie %d: %w", id, err)
		}
		return nil
	}
	if !opts.DeleteFiles || strings.TrimSpace(existing.Path) == "" {
		return s.store.WithTx(ctx, commit)
	}
	if err := RefuseUnverifiedMovieFolder(ctx, s.store.ReadQueries(), existing.ID, existing.Path); err != nil {
		return err
	}
	target, err := s.movieDirToDelete(ctx, *existing)
	if err != nil {
		return err
	}
	if target == "" {
		return s.store.WithDurableTx(ctx, commit)
	}
	// The roots movieDirToDelete validated the folder against, the stored
	// root included once no root folder is configured.
	roots, _, err := deletionRootFolders(ctx, s.store, existing.RootFolderPath)
	if err != nil {
		return err
	}
	bin := func() (string, error) { return recycleBin(importer.MovieRecycleBin(ctx, s.store.ReadQueries())) }
	return deletion{st: s.store, fs: s.fs, clock: s.nowFn, lock: lock, roots: roots, bin: bin, target: target, folder: true, commit: commit}.run(ctx)
}

// RefuseUnverifiedMovieFolder refuses to delete or move the files of
// movie id, whose catalog row names path, while a move the API left before
// the journal is still recorded, while recovery of such a move of this
// movie kept a folder it could not verify when the catalog named path, or
// while path or any of targets is, holds or lies inside a path that
// recovery of any movie's move kept (I6). The refusal by movie clears once
// the movie's path changes; the one by kept path stays. A destination
// recovery verified is no other movie's concern.
func RefuseUnverifiedMovieFolder(ctx context.Context, q *sqlc.Queries, id int64, path string, targets ...string) error {
	if _, err := q.GetSetting(ctx, fmt.Sprintf("pending_movie_move:%d", id)); err == nil {
		return fmt.Errorf("%w: an interrupted move of movie %d is not yet recovered", ErrInvalidRootFolder, id)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load pending movie move: %w", err)
	}
	// Any movie's: two catalog rows may name the folder recovery kept.
	kept, err := q.ListKeptByLegacyRecovery(ctx, string(fsjournal.MediaMovie))
	if err != nil {
		return fmt.Errorf("list paths recovery kept: %w", err)
	}
	type checkedPath struct {
		path   string
		folder bool // the movie's own folder, not a target
	}
	var checked []checkedPath
	for i, p := range append([]string{path}, targets...) {
		if strings.TrimSpace(p) == "" {
			continue
		}
		checked = append(checked, checkedPath{filepath.Clean(p), i == 0})
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			checked = append(checked, checkedPath{resolved, i == 0})
		}
	}
	for _, k := range kept {
		if k.MediaID == id && k.Kind == string(fsjournal.KindRemoveDir) && k.Dst != "" && (k.Dst == filepath.Clean(path) || sameFile(k.Dst, path)) {
			return fmt.Errorf("%w: recovery of an interrupted move of movie %d to %q kept %q, which it could not verify, while movie %d's catalog folder is still %q; change movie %d's path once it is resolved", ErrInvalidRootFolder, k.MediaID, k.Dst, k.Src, id, path, id)
		}
		for _, p := range checked {
			if !overlaps(p.path, k.Src) {
				continue
			}
			if p.folder {
				return fmt.Errorf("%w: movie %d's folder %q overlaps %q, which recovery of an interrupted move of movie %d kept and could not verify; change movie %d's path once it is resolved", ErrInvalidRootFolder, id, path, k.Src, k.MediaID, id)
			}
			return fmt.Errorf("%w: recovery of an interrupted move of movie %d kept %q, which it could not verify", ErrInvalidRootFolder, k.MediaID, k.Src)
		}
	}
	return nil
}

// overlaps reports whether a and b are the same path or one lies inside the
// other, comparing whole components, or, where both exist, whether one is or
// holds the other on disk, which also catches a path a case-insensitive or
// normalizing filesystem spells differently.
func overlaps(a, b string) bool {
	within := func(path, dir string) bool {
		rel, err := filepath.Rel(dir, path)
		return err == nil && filepath.IsLocal(rel)
	}
	return within(a, b) || within(b, a) || withinOnDisk(a, b) || withinOnDisk(b, a)
}

// withinOnDisk reports whether the file at dir, as it exists now, is path
// or one of its parent folders.
func withinOnDisk(path, dir string) bool {
	d, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		if info, err := os.Stat(p); err == nil && os.SameFile(info, d) {
			return true
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}

// sameFile reports whether a and b both exist and are the same file.
func sameFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// RefreshMovie forces a metadata refresh from the provider, applies optional rating enrichment,
// recalculates Status, and atomically updates the movie and replaces its alternate titles.
func (s *Service) RefreshMovie(ctx context.Context, id int64) (*domain.Movie, error) {
	if s.provider == nil {
		return nil, errors.New("metadata provider is not configured")
	}
	if id <= 0 {
		return nil, ErrMovieNotFound
	}

	initialRow, err := s.store.ReadQueries().GetMovie(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrMovieNotFound
		}
		return nil, fmt.Errorf("get movie %d: %w", id, err)
	}

	fresh, err := s.provider.LookupTMDB(metadata.WithForceRefresh(ctx), int(initialRow.TmdbID))
	if err != nil {
		return nil, err
	}
	if fresh == nil {
		return nil, metadata.ErrNotFound
	}
	if s.enricher != nil {
		_ = s.enricher.Enrich(ctx, fresh)
	}

	// Coordinate the read-modify-write with per-movie mutations so a concurrent move,
	// edit, or delete cannot have its persisted path/state clobbered by a pre-lookup snapshot.
	lock, err := s.LockMovie(ctx, id)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()

	existing, err := s.GetMovie(ctx, id)
	if err != nil {
		return nil, err
	}

	now := s.nowFn().UTC()
	updated := *existing
	updated.IMDbID = fresh.IMDbID
	updated.Title = fresh.Title
	updated.OriginalTitle = fresh.OriginalTitle
	updated.SortTitle = strings.ToLower(organizer.TitleThe(fresh.Title))
	updated.CleanTitle = parser.CleanMovieTitle(fresh.Title)
	updated.Year = fresh.Year
	updated.SecondaryYear = fresh.SecondaryYear
	updated.Overview = fresh.Overview
	updated.Runtime = fresh.Runtime
	updated.Collection = fresh.Collection
	updated.OriginalLanguage = fresh.OriginalLanguage
	updated.Genres = fresh.Genres
	updated.Certification = fresh.Certification
	updated.Studio = fresh.Studio
	updated.Website = fresh.Website
	updated.YouTubeTrailerID = fresh.YouTubeTrailerID
	updated.Popularity = fresh.Popularity
	updated.Ratings = fresh.Ratings
	updated.Images = fresh.Images
	updated.InCinemas = fresh.InCinemas
	updated.DigitalRelease = fresh.DigitalRelease
	updated.PhysicalRelease = fresh.PhysicalRelease
	updated.Status = CalculateStatus(fresh.InCinemas, fresh.DigitalRelease, fresh.PhysicalRelease, now)
	updated.LastInfoSync = &now

	altTitles := dedupeAltTitles(fresh.AlternateTitles)

	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		current, err := q.GetMovie(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMovieNotFound
		}
		if err != nil {
			return fmt.Errorf("load movie %d for refresh: %w", id, err)
		}
		params, err := toUpdateMovieParams(updated)
		if err != nil {
			return err
		}
		params.Path, params.RootFolderPath = current.Path, current.RootFolderPath
		if _, err := q.UpdateMovie(ctx, params); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrMovieNotFound
			}
			return fmt.Errorf("update refreshed movie %d: %w", updated.ID, err)
		}
		if err := q.DeleteMovieAltTitlesByMovie(ctx, updated.ID); err != nil {
			return fmt.Errorf("delete old alt titles for movie %d: %w", updated.ID, err)
		}
		return insertAltTitles(ctx, q, updated.ID, altTitles)
	}); err != nil {
		return nil, err
	}

	return s.GetMovie(ctx, id)
}

func (s *Service) resolveMoviePath(rootFolder, explicitPath string, movie domain.Movie) (string, error) {
	if strings.TrimSpace(explicitPath) != "" {
		cleaned := filepath.Clean(explicitPath)
		if err := validateContainedLexical(rootFolder, cleaned); err != nil {
			return "", err
		}
		return cleaned, nil
	}

	folderName := s.organizer.BuildFolderName(movie)
	if strings.TrimSpace(folderName) == "" {
		return "", fmt.Errorf("%w: could not build movie folder name for %q", ErrInvalidRootFolder, movie.Title)
	}
	joined := filepath.Join(rootFolder, folderName)
	if err := validateContainedLexical(rootFolder, joined); err != nil {
		return "", err
	}
	return joined, nil
}

func configuredRootFolders(ctx context.Context, st *store.Store) ([]string, error) {
	roots, err := st.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	var paths []string
	for _, rf := range roots {
		if strings.TrimSpace(rf.Path) != "" {
			paths = append(paths, rf.Path)
		}
	}
	return paths, nil
}

// The stored root stays protected even when only configured roots may authorize deletion.
func deletionRootFolders(ctx context.Context, st *store.Store, storedRoot string) (allowed, protected []string, err error) {
	configured, err := configuredRootFolders(ctx, st)
	if err != nil {
		return nil, nil, err
	}
	protected = protectedMediaRoots(configured, storedRoot)
	if len(configured) == 0 {
		return protected, protected, nil
	}
	return configured, protected, nil
}

func protectedMediaRoots(configured []string, storedRoot string) []string {
	if strings.TrimSpace(storedRoot) == "" || slices.Contains(configured, storedRoot) {
		return configured
	}
	return append(configured, storedRoot)
}

// ValidateMovieMove resolves symlinks (including missing destination tails) on both oldPath
// and newPath, verifying strict containment within configured root folders and ensuring neither
// path equals or contains any configured root.
func (s *Service) ValidateMovieMove(ctx context.Context, oldPath, newPath string) (resolvedOld, resolvedNew string, err error) {
	return s.validateMovieMove(ctx, oldPath, newPath, "")
}

// ValidateStoredMovieMove also protects the movie's old root after it is unconfigured.
func (s *Service) ValidateStoredMovieMove(ctx context.Context, movieID int64, oldPath, newPath string) (string, string, error) {
	movie, err := s.store.ReadQueries().GetMovie(ctx, movieID)
	if err != nil {
		return "", "", err
	}
	return s.validateMovieMove(ctx, oldPath, newPath, movie.RootFolderPath)
}

func (s *Service) validateMovieMove(ctx context.Context, oldPath, newPath, storedRoot string) (resolvedOld, resolvedNew string, err error) {
	if hasDotDot(oldPath) {
		return "", "", fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, oldPath)
	}
	if hasDotDot(newPath) {
		return "", "", fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, newPath)
	}
	cleanOld := filepath.Clean(oldPath)
	if strings.TrimSpace(oldPath) == "" || !filepath.IsAbs(cleanOld) {
		return "", "", fmt.Errorf("%w: source movie path %q must be absolute", ErrInvalidRootFolder, oldPath)
	}
	cleanNew := filepath.Clean(newPath)
	if strings.TrimSpace(newPath) == "" || !filepath.IsAbs(cleanNew) {
		return "", "", fmt.Errorf("%w: destination movie path %q must be absolute", ErrInvalidRootFolder, newPath)
	}

	// Reject a symlink at the source leaf so os.Rename cannot relocate another directory's target
	// while still allowing validated parent-directory aliases.
	if linfo, lerr := os.Lstat(cleanOld); lerr == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("%w: refusing to move symlink movie directory %q", importer.ErrPathTraversal, oldPath)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", "", fmt.Errorf("lstat source movie directory %q: %w", oldPath, lerr)
	}

	candidateRoots, err := configuredRootFolders(ctx, s.store)
	if err != nil {
		return "", "", err
	}
	if len(candidateRoots) == 0 {
		return "", "", fmt.Errorf("%w: cannot move movie files without a configured root folder", ErrInvalidRootFolder)
	}
	protectedRoots := protectedMediaRoots(candidateRoots, storedRoot)

	resolvedOld, oldBase, err := importer.EnsureContainedInAny(candidateRoots, cleanOld)
	if err != nil {
		return "", "", fmt.Errorf("validate source movie directory: %w", err)
	}
	if resolvedOld == oldBase {
		return "", "", fmt.Errorf("%w: refusing to move root folder itself (%q)", importer.ErrPathOutsideAllowedRoot, resolvedOld)
	}
	if err := ensureTargetDoesNotAffectAnyRoot(resolvedOld, protectedRoots); err != nil {
		return "", "", err
	}

	resolvedNew, newBase, err := importer.EnsureContainedInAny(candidateRoots, cleanNew)
	if err != nil {
		return "", "", fmt.Errorf("validate destination movie directory: %w", err)
	}
	if resolvedNew == newBase {
		return "", "", fmt.Errorf("%w: destination path %q must be a strict subdirectory of root folder", importer.ErrPathOutsideAllowedRoot, resolvedNew)
	}
	if err := ensureTargetDoesNotAffectAnyRoot(resolvedNew, protectedRoots); err != nil {
		return "", "", err
	}

	oldInfo, _ := os.Stat(resolvedOld)
	for ancestor := filepath.Dir(resolvedNew); ; ancestor = filepath.Dir(ancestor) {
		if ancestor == resolvedOld {
			return "", "", fmt.Errorf("%w: destination %q is inside source movie directory %q", importer.ErrPathOutsideAllowedRoot, resolvedNew, resolvedOld)
		}
		if oldInfo != nil {
			if info, err := os.Stat(ancestor); err == nil && os.SameFile(oldInfo, info) {
				return "", "", fmt.Errorf("%w: destination %q is inside source movie directory %q", importer.ErrPathOutsideAllowedRoot, resolvedNew, resolvedOld)
			}
		}
		if filepath.Dir(ancestor) == ancestor {
			break
		}
	}
	return resolvedOld, resolvedNew, nil
}

// movieDirToDelete validates the folder of movie for deletion and returns
// its resolved path, or "" when there is no folder to delete.
func (s *Service) movieDirToDelete(ctx context.Context, movie domain.Movie) (string, error) {
	allowedRoots, protectedRoots, err := deletionRootFolders(ctx, s.store, movie.RootFolderPath)
	if err != nil {
		return "", err
	}
	if len(allowedRoots) == 0 {
		return "", fmt.Errorf("%w: cannot delete files without a validated root folder", ErrInvalidRootFolder)
	}

	// If the movie directory does not exist on disk, still reject unsafe paths
	// while avoiding unnecessary I/O failures on already-removed folders.
	if strings.TrimSpace(movie.Path) == "" {
		return "", validateMoviePathInRoots(allowedRoots, movie.Path)
	}
	if hasDotDot(movie.Path) {
		return "", fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, movie.Path)
	}
	cleanMoviePath := filepath.Clean(movie.Path)
	linfo, lerr := os.Lstat(cleanMoviePath)
	if errors.Is(lerr, os.ErrNotExist) {
		if err := validateMoviePathInRoots(allowedRoots, movie.Path); err != nil {
			return "", err
		}
		return "", nil
	}
	if lerr != nil {
		return "", fmt.Errorf("lstat %q: %w", movie.Path, lerr)
	}

	resolvedTarget, matchedBase, err := importer.EnsureContainedInAny(allowedRoots, movie.Path)
	if err != nil {
		return "", err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: refusing to delete symlink %q", importer.ErrPathTraversal, movie.Path)
	}
	if resolvedTarget == matchedBase {
		return "", fmt.Errorf("%w: refusing to delete root folder itself (%q)", importer.ErrPathOutsideAllowedRoot, resolvedTarget)
	}
	if err := ensureTargetDoesNotAffectAnyRoot(resolvedTarget, protectedRoots); err != nil {
		return "", err
	}
	return resolvedTarget, nil
}

func validateMoviePathInRoots(roots []string, targetPath string) error {
	_, err := validatedMediaPath(roots, targetPath)
	return err
}

// validatedMediaPath retains the configured root spelling for paths below it.
// A path accepted only through its resolved target must be stored resolved.
func validatedMediaPath(roots []string, targetPath string) (string, error) {
	if hasDotDot(targetPath) {
		return "", fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, targetPath)
	}
	if strings.TrimSpace(targetPath) == "" {
		return "", fmt.Errorf("%w: movie path %q must be absolute", ErrInvalidRootFolder, targetPath)
	}
	cleanTarget := filepath.Clean(targetPath)
	if !filepath.IsAbs(cleanTarget) {
		return "", fmt.Errorf("%w: movie path %q must be absolute", ErrInvalidRootFolder, targetPath)
	}

	var existingRoots []string
	var lastErr error
	for _, root := range roots {
		info, statErr := os.Stat(root)
		switch {
		case statErr == nil && info.IsDir():
			existingRoots = append(existingRoots, root)
		case statErr == nil:
			if validateContainedLexical(root, cleanTarget) == nil {
				lastErr = fmt.Errorf("%w: root folder %q is not a directory", ErrInvalidRootFolder, root)
			}
			continue
		case errors.Is(statErr, os.ErrNotExist):
			// Missing root: allow lexical fallback only when root genuinely does not exist.
		default:
			if validateContainedLexical(root, cleanTarget) == nil || lastErr == nil {
				lastErr = fmt.Errorf("stat root folder %q: %w", root, statErr)
			}
			continue
		}

		if lerr := validateContainedLexical(root, cleanTarget); lerr != nil {
			continue
		}
		if errors.Is(statErr, os.ErrNotExist) {
			if err := ensureTargetDoesNotAffectAnyRoot(cleanTarget, roots); err != nil {
				lastErr = err
				continue
			}
			return cleanTarget, nil
		}
		resolvedTarget, cerr := importer.EnsureContained(root, cleanTarget)
		if cerr != nil {
			if errors.Is(cerr, importer.ErrPathTraversal) {
				return "", cerr
			}
			lastErr = cerr
			continue
		}
		realRoot, rerr := resolveRootForCompare(root)
		if rerr != nil {
			lastErr = rerr
			continue
		}
		if resolvedTarget == realRoot {
			lastErr = fmt.Errorf("%w: %q resolves to root folder %q", importer.ErrPathOutsideAllowedRoot, targetPath, realRoot)
			continue
		}
		if err := ensureTargetDoesNotAffectAnyRoot(resolvedTarget, roots); err != nil {
			lastErr = err
			continue
		}
		return cleanTarget, nil
	}

	if len(existingRoots) > 0 {
		info, err := os.Lstat(cleanTarget)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			if lastErr != nil {
				return "", lastErr
			}
			return "", fmt.Errorf("%w: refusing to canonicalize symlink media path %q", importer.ErrPathTraversal, targetPath)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("lstat media path %q: %w", targetPath, err)
		}
		resolvedTarget, matchedBase, cerr := importer.EnsureContainedInAny(existingRoots, cleanTarget)
		if cerr == nil {
			if resolvedTarget == matchedBase {
				return "", fmt.Errorf("%w: %q resolves to root folder %q", importer.ErrPathOutsideAllowedRoot, targetPath, matchedBase)
			}
			if err := ensureTargetDoesNotAffectAnyRoot(resolvedTarget, roots); err != nil {
				return "", err
			}
			return resolvedTarget, nil
		}
		if errors.Is(cerr, importer.ErrPathTraversal) {
			return "", cerr
		}
		if lastErr == nil {
			lastErr = cerr
		}
	}

	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("%w: movie path %q is outside configured root folders", importer.ErrPathOutsideAllowedRoot, targetPath)
}

func ensureTargetDoesNotAffectAnyRoot(resolvedTarget string, roots []string) error {
	cleanTarget := filepath.Clean(resolvedTarget)
	targetStat, targetStatErr := os.Stat(cleanTarget)
	targetLstat, targetLstatErr := os.Lstat(cleanTarget)

	isPathWithinTarget := func(candidate string) bool {
		cleanCand := filepath.Clean(candidate)
		if cleanCand == cleanTarget {
			return true
		}
		rel, rerr := filepath.Rel(cleanTarget, cleanCand)
		return rerr == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
	}

	sameIdentityAsTarget := func(candidate string) bool {
		if targetStatErr == nil {
			if ci, err := os.Stat(candidate); err == nil && os.SameFile(targetStat, ci) {
				return true
			}
		}
		if targetLstatErr == nil {
			if ci, err := os.Lstat(candidate); err == nil && os.SameFile(targetLstat, ci) {
				return true
			}
		}
		return false
	}

	checked := make(map[string]struct{})
	checkPathAndAncestors := func(candidatePath, rootDesc string) error {
		cur := filepath.Clean(candidatePath)
		for {
			if _, ok := checked[cur]; ok {
				return nil
			}
			if isPathWithinTarget(cur) || sameIdentityAsTarget(cur) {
				return fmt.Errorf("%w: refusing to target configured root folder %q via %q", importer.ErrPathOutsideAllowedRoot, rootDesc, cleanTarget)
			}
			parent := filepath.Dir(cur)
			if parent != cur {
				if resolvedParent, ok := resolveExistingPrefix(parent); ok {
					entryLoc := filepath.Join(resolvedParent, filepath.Base(cur))
					if isPathWithinTarget(entryLoc) {
						return fmt.Errorf("%w: refusing to target configured root folder %q via %q", importer.ErrPathOutsideAllowedRoot, rootDesc, cleanTarget)
					}
				}
			}
			checked[cur] = struct{}{}
			if parent == cur {
				break
			}
			cur = parent
		}
		return nil
	}

	for _, root := range roots {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			return fmt.Errorf("resolve root folder %q: %w", root, err)
		}
		resolvedRoot, err := resolveRootForCompare(root)
		if err != nil {
			return err
		}
		chainPaths, err := collectRootResolutionPaths(absRoot)
		if err != nil {
			return err
		}
		// Check the final resolved root directory, the configured root path, and every
		// intermediate link/component traversed along the root's symlink chain (protecting
		// multi-hop symlinks, dangling chains, and case-insensitive aliases).
		if err := checkPathAndAncestors(resolvedRoot, resolvedRoot); err != nil {
			return err
		}
		if err := checkPathAndAncestors(absRoot, root); err != nil {
			return err
		}
		for _, chainPath := range chainPaths {
			if err := checkPathAndAncestors(chainPath, root); err != nil {
				return err
			}
		}
	}
	return nil
}

// collectRootResolutionPaths resolves absRoot one path component and one symlink hop at a time,
// returning every intermediate link and directory component traversed along the chain.
func collectRootResolutionPaths(absRoot string) ([]string, error) {
	const maxSymlinks = 255
	current, queue := splitPathComponents(filepath.Clean(absRoot))
	if current == "" {
		return nil, fmt.Errorf("root folder %q must be absolute", absRoot)
	}

	paths := make([]string, 0, len(queue)+2)
	seen := make(map[string]struct{}, len(queue)+2)
	record := func(p string) {
		c := filepath.Clean(p)
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			paths = append(paths, c)
		}
	}
	record(current)

	linksFollowed := 0
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			current = filepath.Dir(current)
			record(current)
			continue
		}

		next := filepath.Join(current, comp)
		record(next)

		info, lerr := os.Lstat(next)
		if errors.Is(lerr, os.ErrNotExist) {
			current = next
			for _, rem := range queue {
				if rem == "" || rem == "." {
					continue
				}
				if rem == ".." {
					current = filepath.Dir(current)
				} else {
					current = filepath.Join(current, rem)
				}
				record(current)
			}
			break
		}
		if lerr != nil {
			return nil, fmt.Errorf("lstat root path component %q for %q: %w", next, absRoot, lerr)
		}

		if info.Mode()&os.ModeSymlink != 0 {
			linksFollowed++
			if linksFollowed > maxSymlinks {
				return nil, fmt.Errorf("too many symlinks resolving root folder %q", absRoot)
			}
			linkTarget, rerr := os.Readlink(next)
			if rerr != nil {
				return nil, fmt.Errorf("readlink %q for root folder %q: %w", next, absRoot, rerr)
			}
			linkRoot, linkParts := splitPathComponents(linkTarget)
			if filepath.IsAbs(linkTarget) {
				current = linkRoot
			}
			newQueue := make([]string, 0, len(linkParts)+len(queue))
			newQueue = append(newQueue, linkParts...)
			newQueue = append(newQueue, queue...)
			queue = newQueue
			continue
		}

		current = next
	}

	return paths, nil
}

func splitPathComponents(p string) (string, []string) {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	var rootPrefix string
	if len(rest) > 0 && os.IsPathSeparator(rest[0]) {
		rootPrefix = vol + string(filepath.Separator)
		for len(rest) > 0 && os.IsPathSeparator(rest[0]) {
			rest = rest[1:]
		}
	} else {
		rootPrefix = vol
	}
	var parts []string
	start := 0
	for i := 0; i < len(rest); i++ {
		if os.IsPathSeparator(rest[i]) {
			if i > start {
				parts = append(parts, rest[start:i])
			}
			start = i + 1
		}
	}
	if start < len(rest) {
		parts = append(parts, rest[start:])
	}
	return rootPrefix, parts
}

func resolveExistingPrefix(p string) (string, bool) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			out := filepath.Clean(resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return out, true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func resolveRootForCompare(root string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root folder %q: %w", root, err)
	}
	if realRoot, serr := filepath.EvalSymlinks(absRoot); serr == nil {
		return filepath.Clean(realRoot), nil
	} else if !errors.Is(serr, os.ErrNotExist) {
		return "", fmt.Errorf("evaluate symlinks on root folder %q: %w", root, serr)
	}
	return filepath.Clean(absRoot), nil
}

func validateRootFolderPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: root_folder_path must not be empty", ErrInvalidRootFolder)
	}
	if hasDotDot(trimmed) {
		return "", fmt.Errorf("%w: root_folder_path must not contain '..'", ErrInvalidRootFolder)
	}
	cleaned := filepath.Clean(trimmed)
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("%w: root_folder_path %q must be absolute", ErrInvalidRootFolder, raw)
	}
	return cleaned, nil
}

func validateContainedLexical(rootDir, targetPath string) error {
	if hasDotDot(targetPath) {
		return fmt.Errorf("%w: '..' segment in %q", importer.ErrPathTraversal, targetPath)
	}
	cleanRoot := filepath.Clean(rootDir)
	cleanTarget := filepath.Clean(targetPath)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRootFolder, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: %q must be a strict subdirectory of %q", importer.ErrPathOutsideAllowedRoot, cleanTarget, cleanRoot)
	}
	return nil
}

func hasDotDot(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

func (s *Service) hydrateMovie(ctx context.Context, row sqlc.Movie) (*domain.Movie, error) {
	m, err := movieFromSQLC(row)
	if err != nil {
		return nil, err
	}
	q := s.store.ReadQueries()

	if mf, err := q.GetMovieFileByMovieID(ctx, row.ID); err == nil {
		m.MovieFileID = &mf.ID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get movie file for movie %d: %w", row.ID, err)
	}

	altRows, err := q.ListMovieAltTitles(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("list alt titles for movie %d: %w", row.ID, err)
	}
	if len(altRows) > 0 {
		m.AlternateTitles = make([]domain.MovieAltTitle, 0, len(altRows))
		for _, at := range altRows {
			m.AlternateTitles = append(m.AlternateTitles, altTitleFromSQLC(at))
		}
	}

	tagRows, err := q.ListMovieTags(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("list tags for movie %d: %w", row.ID, err)
	}
	if len(tagRows) > 0 {
		m.Tags = make([]int64, 0, len(tagRows))
		for _, t := range tagRows {
			m.Tags = append(m.Tags, t.ID)
		}
	}

	return &m, nil
}

func insertAltTitles(ctx context.Context, q *sqlc.Queries, movieID int64, alts []domain.MovieAltTitle) error {
	for _, at := range alts {
		src := at.SourceType
		if src == "" {
			src = domain.AltTitleSourceTMDB
		}
		clean := at.CleanTitle
		if clean == "" {
			clean = parser.CleanMovieTitle(at.Title)
		}
		if _, err := q.AddMovieAltTitle(ctx, sqlc.AddMovieAltTitleParams{
			MovieID:    movieID,
			SourceType: string(src),
			Title:      at.Title,
			CleanTitle: clean,
		}); err != nil {
			return fmt.Errorf("insert alt title %q: %w", at.Title, err)
		}
	}
	return nil
}

func dedupeAltTitles(alts []domain.MovieAltTitle) []domain.MovieAltTitle {
	seen := make(map[string]struct{}, len(alts))
	out := make([]domain.MovieAltTitle, 0, len(alts))
	for _, at := range alts {
		title := strings.TrimSpace(at.Title)
		if title == "" {
			continue
		}
		key := strings.ToLower(title)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		at.Title = title
		if at.CleanTitle == "" {
			at.CleanTitle = parser.CleanMovieTitle(title)
		}
		if at.SourceType == "" {
			at.SourceType = domain.AltTitleSourceTMDB
		}
		out = append(out, at)
	}
	return out
}

func dedupeInt64s(vals []int64) []int64 {
	if len(vals) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(vals))
	out := make([]int64, 0, len(vals))
	for _, v := range vals {
		if v <= 0 {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func isUniqueTMDBError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") && strings.Contains(msg, "tmdb_id")
}

type encodedMovieFields struct {
	secYear    sql.NullInt64
	colID      sql.NullInt64
	colTitle   string
	monitored  int64
	genres     string
	ratings    string
	images     string
	inCinemas  sql.NullString
	physical   sql.NullString
	digital    sql.NullString
	lastSync   sql.NullString
	lastSearch sql.NullString
}

func encodeMovieFields(m domain.Movie) (encodedMovieFields, error) {
	genresJSON, ratingsJSON, imagesJSON, err := marshalMovieJSON(m)
	if err != nil {
		return encodedMovieFields{}, err
	}
	var secYear sql.NullInt64
	if m.SecondaryYear != nil {
		secYear = sql.NullInt64{Int64: int64(*m.SecondaryYear), Valid: true}
	}
	var colID sql.NullInt64
	var colTitle string
	if m.Collection != nil && m.Collection.TMDBID > 0 {
		colID = sql.NullInt64{Int64: int64(m.Collection.TMDBID), Valid: true}
		colTitle = m.Collection.Title
	}
	monitored := int64(0)
	if m.Monitored {
		monitored = 1
	}
	return encodedMovieFields{
		secYear:    secYear,
		colID:      colID,
		colTitle:   colTitle,
		monitored:  monitored,
		genres:     genresJSON,
		ratings:    ratingsJSON,
		images:     imagesJSON,
		inCinemas:  nullTimeStr(m.InCinemas),
		physical:   nullTimeStr(m.PhysicalRelease),
		digital:    nullTimeStr(m.DigitalRelease),
		lastSync:   nullTimeStr(m.LastInfoSync),
		lastSearch: nullTimeStr(m.LastSearchTime),
	}, nil
}

func toCreateMovieParams(m domain.Movie) (sqlc.CreateMovieParams, error) {
	enc, err := encodeMovieFields(m)
	if err != nil {
		return sqlc.CreateMovieParams{}, err
	}
	addedAt := m.AddedAt.UTC()
	if addedAt.IsZero() {
		addedAt = time.Now().UTC()
	}

	return sqlc.CreateMovieParams{
		TmdbID:              int64(m.TMDBID),
		ImdbID:              m.IMDbID,
		Title:               m.Title,
		OriginalTitle:       m.OriginalTitle,
		SortTitle:           m.SortTitle,
		CleanTitle:          m.CleanTitle,
		Year:                int64(m.Year),
		SecondaryYear:       enc.secYear,
		Overview:            m.Overview,
		Runtime:             int64(m.Runtime),
		Status:              string(m.Status),
		MinimumAvailability: string(m.MinimumAvailability),
		Monitored:           enc.monitored,
		Path:                m.Path,
		RootFolderPath:      m.RootFolderPath,
		QualityProfileID:    m.QualityProfileID,
		CollectionTmdbID:    enc.colID,
		CollectionTitle:     enc.colTitle,
		OriginalLanguageID:  int64(m.OriginalLanguage.ID),
		GenresJson:          enc.genres,
		Certification:       m.Certification,
		Studio:              m.Studio,
		Website:             m.Website,
		YoutubeTrailerID:    m.YouTubeTrailerID,
		Popularity:          m.Popularity,
		RatingsJson:         enc.ratings,
		ImagesJson:          enc.images,
		InCinemas:           enc.inCinemas,
		PhysicalRelease:     enc.physical,
		DigitalRelease:      enc.digital,
		AddedAt:             addedAt.Format(time.RFC3339),
		LastInfoSync:        enc.lastSync,
		LastSearchTime:      enc.lastSearch,
	}, nil
}

func toUpdateMovieParams(m domain.Movie) (sqlc.UpdateMovieParams, error) {
	enc, err := encodeMovieFields(m)
	if err != nil {
		return sqlc.UpdateMovieParams{}, err
	}

	return sqlc.UpdateMovieParams{
		ImdbID:              m.IMDbID,
		Title:               m.Title,
		OriginalTitle:       m.OriginalTitle,
		SortTitle:           m.SortTitle,
		CleanTitle:          m.CleanTitle,
		Year:                int64(m.Year),
		SecondaryYear:       enc.secYear,
		Overview:            m.Overview,
		Runtime:             int64(m.Runtime),
		Status:              string(m.Status),
		MinimumAvailability: string(m.MinimumAvailability),
		Monitored:           enc.monitored,
		Path:                m.Path,
		RootFolderPath:      m.RootFolderPath,
		QualityProfileID:    m.QualityProfileID,
		CollectionTmdbID:    enc.colID,
		CollectionTitle:     enc.colTitle,
		OriginalLanguageID:  int64(m.OriginalLanguage.ID),
		GenresJson:          enc.genres,
		Certification:       m.Certification,
		Studio:              m.Studio,
		Website:             m.Website,
		YoutubeTrailerID:    m.YouTubeTrailerID,
		Popularity:          m.Popularity,
		RatingsJson:         enc.ratings,
		ImagesJson:          enc.images,
		InCinemas:           enc.inCinemas,
		PhysicalRelease:     enc.physical,
		DigitalRelease:      enc.digital,
		LastInfoSync:        enc.lastSync,
		LastSearchTime:      enc.lastSearch,
		ID:                  m.ID,
	}, nil
}

func marshalMovieJSON(m domain.Movie) (genresJSON, ratingsJSON, imagesJSON string, err error) {
	genres := m.Genres
	if genres == nil {
		genres = []string{}
	}
	gb, err := json.Marshal(genres)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal genres: %w", err)
	}
	rb, err := json.Marshal(m.Ratings)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal ratings: %w", err)
	}
	images := m.Images
	if images == nil {
		images = []domain.Image{}
	}
	ib, err := json.Marshal(images)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal images: %w", err)
	}
	return string(gb), string(rb), string(ib), nil
}

func movieFromSQLC(row sqlc.Movie) (domain.Movie, error) {
	var genres []string
	if strings.TrimSpace(row.GenresJson) != "" {
		if err := json.Unmarshal([]byte(row.GenresJson), &genres); err != nil {
			return domain.Movie{}, fmt.Errorf("unmarshal genres for movie %d: %w", row.ID, err)
		}
	}
	var ratings domain.Ratings
	if strings.TrimSpace(row.RatingsJson) != "" {
		if err := json.Unmarshal([]byte(row.RatingsJson), &ratings); err != nil {
			return domain.Movie{}, fmt.Errorf("unmarshal ratings for movie %d: %w", row.ID, err)
		}
	}
	var images []domain.Image
	if strings.TrimSpace(row.ImagesJson) != "" {
		if err := json.Unmarshal([]byte(row.ImagesJson), &images); err != nil {
			return domain.Movie{}, fmt.Errorf("unmarshal images for movie %d: %w", row.ID, err)
		}
	}

	var secYear *int
	if row.SecondaryYear.Valid {
		v := int(row.SecondaryYear.Int64)
		secYear = &v
	}

	var col *domain.Collection
	if row.CollectionTmdbID.Valid {
		col = &domain.Collection{
			TMDBID: int(row.CollectionTmdbID.Int64),
			Title:  row.CollectionTitle,
		}
	}

	origLang, ok := domain.LanguageByID(int(row.OriginalLanguageID))
	if !ok {
		origLang = domain.LanguageUnknown
	}

	addedAt, _ := parseTimestamp(row.AddedAt)

	return domain.Movie{
		ID:                  row.ID,
		TMDBID:              int(row.TmdbID),
		IMDbID:              row.ImdbID,
		Title:               row.Title,
		OriginalTitle:       row.OriginalTitle,
		SortTitle:           row.SortTitle,
		CleanTitle:          row.CleanTitle,
		Year:                int(row.Year),
		SecondaryYear:       secYear,
		Overview:            row.Overview,
		Runtime:             int(row.Runtime),
		Status:              domain.MovieStatus(row.Status),
		MinimumAvailability: domain.MovieStatus(row.MinimumAvailability),
		Monitored:           row.Monitored != 0,
		Path:                row.Path,
		RootFolderPath:      row.RootFolderPath,
		QualityProfileID:    row.QualityProfileID,
		Collection:          col,
		OriginalLanguage:    origLang,
		Genres:              genres,
		Certification:       row.Certification,
		Studio:              row.Studio,
		Website:             row.Website,
		YouTubeTrailerID:    row.YoutubeTrailerID,
		Popularity:          row.Popularity,
		Ratings:             ratings,
		Images:              images,
		InCinemas:           parseNullTimestamp(row.InCinemas),
		PhysicalRelease:     parseNullTimestamp(row.PhysicalRelease),
		DigitalRelease:      parseNullTimestamp(row.DigitalRelease),
		AddedAt:             addedAt,
		LastInfoSync:        parseNullTimestamp(row.LastInfoSync),
		LastSearchTime:      parseNullTimestamp(row.LastSearchTime),
	}, nil
}

func altTitleFromSQLC(row sqlc.MovieAltTitle) domain.MovieAltTitle {
	return domain.MovieAltTitle{
		ID:         row.ID,
		MovieID:    row.MovieID,
		SourceType: domain.AltTitleSource(row.SourceType),
		Title:      row.Title,
		CleanTitle: row.CleanTitle,
	}
}

func nullTimeStr(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format(time.RFC3339), Valid: true}
}

func parseNullTimestamp(ns sql.NullString) *time.Time {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil
	}
	t, err := parseTimestamp(ns.String)
	if err != nil {
		return nil
	}
	return &t
}

func parseTimestamp(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	return t.UTC(), err
}
