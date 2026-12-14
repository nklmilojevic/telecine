package v3

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var validTagLabelRegex = regexp.MustCompile(`^[a-z0-9-]+$`)

var specialUnmappedFolders = map[string]struct{}{
	"$recycle.bin":              {},
	"system volume information": {},
	"recycler":                  {},
	"lost+found":                {},
	".appledb":                  {},
	".appledesktop":             {},
	".appledouble":              {},
	"@eadir":                    {},
	".grab":                     {},
}

//nolint:unused // wired by Server.registerRoutes
func (s *Server) registerMovieRoutes() {
	s.mux.HandleFunc("GET /api/v3/movie", s.handleListMovies)
	s.mux.HandleFunc("GET /api/v3/calendar", s.handleCalendar)
	s.mux.HandleFunc("POST /api/v3/movie", s.handleAddMovie)
	s.mux.HandleFunc("PUT /api/v3/movie/editor", s.handleMovieEditorPut)
	s.mux.HandleFunc("DELETE /api/v3/movie/editor", s.handleMovieEditorDelete)
	s.mux.HandleFunc("GET /api/v3/movie/lookup", s.handleMovieLookup)
	s.mux.HandleFunc("GET /api/v3/movie/lookup/tmdb", s.handleMovieLookupTMDB)
	s.mux.HandleFunc("GET /api/v3/movie/lookup/imdb", s.handleMovieLookupIMDB)
	s.mux.HandleFunc("GET /api/v3/movie/{id}", s.handleGetMovie)
	s.mux.HandleFunc("PUT /api/v3/movie/{id}", s.handleUpdateMovie)
	s.mux.HandleFunc("DELETE /api/v3/movie/{id}", s.handleDeleteMovie)

	s.mux.HandleFunc("GET /api/v3/moviefile", s.handleListMovieFiles)
	s.mux.HandleFunc("PUT /api/v3/moviefile/bulk", s.handleBulkUpdateMovieFiles)
	s.mux.HandleFunc("DELETE /api/v3/moviefile/bulk", s.handleBulkDeleteMovieFiles)
	s.mux.HandleFunc("PUT /api/v3/moviefile/editor", s.handleEditorMovieFiles)
	s.mux.HandleFunc("GET /api/v3/moviefile/{id}", s.handleGetMovieFile)
	s.mux.HandleFunc("PUT /api/v3/moviefile/{id}", s.handleUpdateMovieFile)
	s.mux.HandleFunc("DELETE /api/v3/moviefile/{id}", s.handleDeleteMovieFile)

	s.mux.HandleFunc("GET /api/v3/rootfolder", s.handleListRootFolders)
	s.mux.HandleFunc("POST /api/v3/rootfolder", s.handleCreateRootFolder)
	s.mux.HandleFunc("GET /api/v3/rootfolder/{id}", s.handleGetRootFolder)
	s.mux.HandleFunc("DELETE /api/v3/rootfolder/{id}", s.handleDeleteRootFolder)

	s.mux.HandleFunc("GET /api/v3/tag", s.handleListTags)
	s.mux.HandleFunc("POST /api/v3/tag", s.handleCreateTag)
	s.mux.HandleFunc("GET /api/v3/tag/detail", s.handleListTagDetails)
	s.mux.HandleFunc("GET /api/v3/tag/detail/{id}", s.handleGetTagDetail)
	s.mux.HandleFunc("GET /api/v3/tag/{id}", s.handleGetTag)
	s.mux.HandleFunc("PUT /api/v3/tag/{id}", s.handleUpdateTag)
	s.mux.HandleFunc("DELETE /api/v3/tag/{id}", s.handleDeleteTag)

	s.mux.HandleFunc("GET /api/v3/exclusions", s.handleListExclusions)
	s.mux.HandleFunc("GET /api/v3/exclusions/paged", s.handleListExclusionsPaged)
	s.mux.HandleFunc("POST /api/v3/exclusions", s.handleCreateExclusion)
	s.mux.HandleFunc("POST /api/v3/exclusions/bulk", s.handleBulkCreateExclusions)
	s.mux.HandleFunc("DELETE /api/v3/exclusions/bulk", s.handleBulkDeleteExclusions)
	s.mux.HandleFunc("GET /api/v3/exclusions/{id}", s.handleGetExclusion)
	s.mux.HandleFunc("PUT /api/v3/exclusions/{id}", s.handleUpdateExclusion)
	s.mux.HandleFunc("DELETE /api/v3/exclusions/{id}", s.handleDeleteExclusion)
}

type movieFileListRequest struct {
	MovieFileIDs []int64               `json:"movieFileIds"`
	Languages    []LanguageDTO         `json:"languages,omitempty"`
	Quality      *QualityModelResource `json:"quality,omitempty"`
	Edition      *string               `json:"edition,omitempty"`
	ReleaseGroup *string               `json:"releaseGroup,omitempty"`
	SceneName    *string               `json:"sceneName,omitempty"`
	IndexerFlags *int                  `json:"indexerFlags,omitempty"`
}

type movieHydrationState struct {
	profiles      map[int64]domain.QualityProfile
	customFormats []domain.CustomFormat
	filesByMovie  map[int64]domain.MovieFile
	now           time.Time
}

func (s *Server) loadMovieHydrationState(ctx context.Context, includeAllFiles bool) (movieHydrationState, error) {
	profiles, err := s.loadQualityProfilesMap(ctx)
	if err != nil {
		return movieHydrationState{}, err
	}
	cfs, err := s.loadCustomFormatsList(ctx)
	if err != nil {
		return movieHydrationState{}, err
	}
	filesByMovie := make(map[int64]domain.MovieFile)
	if includeAllFiles {
		rows, err := s.store.ReadQueries().ListMovieFiles(ctx)
		if err != nil {
			return movieHydrationState{}, fmt.Errorf("list movie files: %w", err)
		}
		for _, row := range rows {
			mf, convErr := movieFileFromSQLC(row)
			if convErr != nil {
				return movieHydrationState{}, convErr
			}
			filesByMovie[mf.MovieID] = mf
		}
	}
	return movieHydrationState{
		profiles:      profiles,
		customFormats: cfs,
		filesByMovie:  filesByMovie,
		now:           s.nowFn().UTC(),
	}, nil
}

func (st movieHydrationState) evaluateFile(m domain.Movie, mf *domain.MovieFile) ([]domain.CustomFormat, int, bool) {
	if mf == nil {
		return nil, 0, false
	}
	input := customformat.NewInputFromMovieFile(m, *mf)
	matched, err := customformat.Calculate(st.customFormats, input)
	if err != nil {
		matched = nil
	}
	qp, ok := st.profiles[m.QualityProfileID]
	if !ok {
		return matched, 0, false
	}
	score := customformat.Score(qp, matched)
	cutoffNotMet := decision.CutoffNotMet(qp, mf.Quality, matched, nil)
	return matched, score, cutoffNotMet
}

func (s *Server) hydrateMovieResource(ctx context.Context, m domain.Movie, st *movieHydrationState) (MovieResource, error) {
	var state movieHydrationState
	if st != nil {
		state = *st
	} else {
		loaded, err := s.loadMovieHydrationState(ctx, false)
		if err != nil {
			return MovieResource{}, err
		}
		state = loaded
	}

	var mfPtr *domain.MovieFile
	if mf, ok := state.filesByMovie[m.ID]; ok {
		mfCopy := mf
		mfPtr = &mfCopy
	} else if m.ID > 0 {
		row, err := s.store.ReadQueries().GetMovieFileByMovieID(ctx, m.ID)
		if err == nil {
			mf, convErr := movieFileFromSQLC(row)
			if convErr != nil {
				return MovieResource{}, fmt.Errorf("decode movie file: %w", convErr)
			}
			mfPtr = &mf
		} else if !errors.Is(err, sql.ErrNoRows) {
			return MovieResource{}, fmt.Errorf("get movie file for movie %d: %w", m.ID, err)
		}
	}

	matched, score, cutoffNotMet := state.evaluateFile(m, mfPtr)
	return movieToResource(m, mfPtr, matched, score, cutoffNotMet, state.now), nil
}

// --- Movies ---

func (s *Server) handleListMovies(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}

	ctx := r.Context()
	if rawTMDB := strings.TrimSpace(r.URL.Query().Get("tmdbId")); rawTMDB != "" {
		tmdbID, err := strconv.Atoi(rawTMDB)
		if err != nil || tmdbID <= 0 {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "tmdbId",
				ErrorMessage:   "Invalid tmdbId",
				AttemptedValue: rawTMDB,
			}}, s.redactor)
			return
		}
		m, err := s.library.GetMovieByTMDB(ctx, tmdbID)
		if err != nil {
			if errors.Is(err, library.ErrMovieNotFound) {
				writeJSON(w, http.StatusOK, []MovieResource{})
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		res, err := s.hydrateMovieResource(ctx, *m, nil)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		writeJSON(w, http.StatusOK, []MovieResource{res})
		return
	}

	movies, err := s.library.ListMovies(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if len(movies) == 0 {
		writeJSON(w, http.StatusOK, []MovieResource{})
		return
	}

	state, err := s.loadMovieHydrationState(ctx, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	out := make([]MovieResource, 0, len(movies))
	for _, m := range movies {
		res, err := s.hydrateMovieResource(ctx, m, &state)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		out = append(out, res)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCalendar(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	ctx := r.Context()
	now := s.nowFn().UTC()
	start := now.Add(-24 * time.Hour)
	end := now.Add(30 * 24 * time.Hour)

	if rawStart := strings.TrimSpace(r.URL.Query().Get("start")); rawStart != "" {
		parsed, err := parseTimestampStr(rawStart)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid start timestamp", s.redactor)
			return
		}
		start = parsed.UTC()
	}
	if rawEnd := strings.TrimSpace(r.URL.Query().Get("end")); rawEnd != "" {
		parsed, err := parseTimestampStr(rawEnd)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid end timestamp", s.redactor)
			return
		}
		end = parsed.UTC()
	}

	unmonitored := parseBoolQuery(r, "unmonitored", false)
	tagFilter := parseInt64SetQuery(r, "tags")

	movies, err := s.library.ListMovies(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	inWindow := func(ts *time.Time) bool {
		if ts == nil || ts.IsZero() {
			return false
		}
		u := ts.UTC()
		return !u.Before(start) && !u.After(end)
	}

	var matched []domain.Movie
	for _, m := range movies {
		if !unmonitored && !m.Monitored {
			continue
		}
		if len(tagFilter) > 0 {
			hasTag := false
			for _, tid := range m.Tags {
				if _, ok := tagFilter[tid]; ok {
					hasTag = true
					break
				}
			}
			if !hasTag {
				continue
			}
		}
		if inWindow(m.InCinemas) || inWindow(m.DigitalRelease) || inWindow(m.PhysicalRelease) {
			matched = append(matched, m)
		}
	}
	if len(matched) == 0 {
		writeJSON(w, http.StatusOK, []MovieResource{})
		return
	}

	state, err := s.loadMovieHydrationState(ctx, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]MovieResource, 0, len(matched))
	for _, m := range matched {
		res, err := s.hydrateMovieResource(ctx, m, &state)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		out = append(out, res)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAddMovie(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}

	var res MovieResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	rootFolder := strings.TrimSpace(res.RootFolderPath)
	moviePath := strings.TrimSpace(res.Path)
	if rootFolder == "" && moviePath != "" {
		rootFolder = filepath.Dir(filepath.Clean(moviePath))
	}

	var failures []ValidationFailure
	if res.TMDBID <= 0 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "tmdbId",
			ErrorMessage:   "TMDB ID must be positive",
			AttemptedValue: res.TMDBID,
		})
	}
	if res.QualityProfileID <= 0 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "qualityProfileId",
			ErrorMessage:   "QualityProfileId must be positive",
			AttemptedValue: res.QualityProfileID,
		})
	}
	if rootFolder == "" {
		failures = append(failures, ValidationFailure{
			PropertyName: "rootFolderPath",
			ErrorMessage: "RootFolderPath is required",
		})
	}
	minAvail := domain.MovieStatus(strings.TrimSpace(res.MinimumAvailability))
	if minAvail == "" {
		minAvail = domain.MovieStatusAnnounced
	} else if !minAvail.Valid() {
		failures = append(failures, ValidationFailure{
			PropertyName:   "minimumAvailability",
			ErrorMessage:   fmt.Sprintf("Invalid minimumAvailability %q", res.MinimumAvailability),
			AttemptedValue: res.MinimumAvailability,
		})
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	ctx := r.Context()
	created, err := s.library.AddMovie(ctx, library.AddMovieRequest{
		TMDBID:              res.TMDBID,
		QualityProfileID:    res.QualityProfileID,
		RootFolderPath:      rootFolder,
		Path:                moviePath,
		MinimumAvailability: minAvail,
		Monitored:           res.Monitored,
		Tags:                res.Tags,
	})
	if err != nil {
		s.writeMovieMutationError(w, err, res)
		return
	}

	if res.AddOptions != nil && res.AddOptions.SearchForMovie && s.commandRunner != nil {
		if _, err := s.commandRunner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
			Name:    scheduler.CommandMoviesSearch,
			Body:    scheduler.MoviesSearchBody{MovieIDs: []int64{created.ID}},
			Trigger: domain.CommandTriggerManual,
		}); err != nil {
			s.logger.Warn("failed to enqueue MoviesSearch after add",
				slog.Int64("movie_id", created.ID),
				slog.String("error", err.Error()),
			)
		}
	}

	hydrated, err := s.hydrateMovieResource(ctx, *created, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, hydrated)
}

func (s *Server) handleGetMovie(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	m, err := s.library.GetMovie(r.Context(), id)
	if err != nil {
		if errors.Is(err, library.ErrMovieNotFound) {
			writeError(w, http.StatusNotFound, "Movie not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	res, err := s.hydrateMovieResource(r.Context(), *m, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateMovie(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var res MovieResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if res.ID == 0 {
		res.ID = id
	} else if res.ID != id {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "id",
			ErrorMessage:   "ID in body does not match path ID",
			AttemptedValue: res.ID,
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	existing, err := s.library.GetMovie(ctx, id)
	if err != nil {
		if errors.Is(err, library.ErrMovieNotFound) {
			writeError(w, http.StatusNotFound, "Movie not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	updated := *existing
	updated.Monitored = res.Monitored
	if res.QualityProfileID > 0 {
		updated.QualityProfileID = res.QualityProfileID
	}
	if trimmedAvail := strings.TrimSpace(res.MinimumAvailability); trimmedAvail != "" {
		avail := domain.MovieStatus(trimmedAvail)
		if !avail.Valid() {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "minimumAvailability",
				ErrorMessage:   fmt.Sprintf("Invalid minimumAvailability %q", res.MinimumAvailability),
				AttemptedValue: res.MinimumAvailability,
			}}, s.redactor)
			return
		}
		updated.MinimumAvailability = avail
	}
	if strings.TrimSpace(res.RootFolderPath) != "" {
		updated.RootFolderPath = filepath.Clean(res.RootFolderPath)
	}
	if strings.TrimSpace(res.Path) != "" {
		updated.Path = filepath.Clean(res.Path)
	}
	if res.Tags != nil {
		updated.Tags = res.Tags
	}

	moveFiles := parseBoolQuery(r, "moveFiles", false)
	saved, _, err := s.updateMovieWithOptionalMove(ctx, existing.Path, updated, moveFiles)
	if err != nil {
		if errors.Is(err, errMovieDirMoveFailed) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		s.writeMovieMutationError(w, err, res)
		return
	}

	hydrated, err := s.hydrateMovieResource(ctx, *saved, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, hydrated)
}

const (
	pendingMovieMoveSettingPrefix = "pending_movie_move:"
	pendingMoveModeCrossDevice    = "cross_device"
	pendingMoveModeDirect         = "direct_rename"
)

var (
	errMovieDirMoveFailed = errors.New("move movie directory")
	renameMovieDirFn      = os.Rename
	removeStagedSourceFn  = removeMovieMoveTree
	removeCopiedDestFn    = removeMovieMoveTree
	chtimesFileFn         = os.Chtimes
	syncFileFn            = func(f *os.File) error { return f.Sync() }
	syncDirFileFn         = func(f *os.File) error { return f.Sync() }
	syncDirFn             = syncDirPath
	sameMountBoundaryFn   func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error)
)

// Direct moves journal the directory identity before renaming and recover without deleting copies.
// Cross-device moves record the source before staging, the destination stage before copying,
// and the publication identity before renaming the copy. The persisted movie path selects rollback
// or committed source cleanup. A failed cleanup or parent sync leaves the journal for retry.
type pendingMovieMoveRecord struct {
	MovieID              int64  `json:"movieId"`
	Mode                 string `json:"mode,omitempty"`
	OriginalPath         string `json:"originalPath"`
	StagingPath          string `json:"stagingPath,omitempty"`
	DestStagingPath      string `json:"destStagingPath,omitempty"`
	DestPath             string `json:"destPath"`
	RequestedDestPath    string `json:"requestedDestPath,omitempty"`
	DestExistingAncestor string `json:"destExistingAncestor,omitempty"`
	SourceDev            uint64 `json:"sourceDev,omitempty"`
	SourceIno            uint64 `json:"sourceIno,omitempty"`
	HasSourceIdentity    bool   `json:"hasSourceIdentity,omitempty"`
	DestDev              uint64 `json:"destDev,omitempty"`
	DestIno              uint64 `json:"destIno,omitempty"`
	HasDestIdentity      bool   `json:"hasDestIdentity,omitempty"`
	DestStageDev         uint64 `json:"destStageDev,omitempty"`
	DestStageIno         uint64 `json:"destStageIno,omitempty"`
	HasDestStageIdentity bool   `json:"hasDestStageIdentity,omitempty"`
	DestCleanupPending   bool   `json:"destCleanupPending,omitempty"`
	SourceCleanupAttempt uint64 `json:"sourceCleanupAttempt,omitempty"`
	CreatedAt            string `json:"createdAt"`
}

func dirIdentity(path string) (dev uint64, ino uint64, ok bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return 0, 0, false, nil
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, false, nil
	}
	return uint64(st.Dev), uint64(st.Ino), true, nil //nolint:unconvert // Dev/Ino widths differ across darwin and linux
}

func dirMatchesIdentity(path string, wantDev, wantIno uint64) (bool, error) {
	dev, ino, ok, err := dirIdentity(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !ok {
		return false, nil
	}
	return dev == wantDev && ino == wantIno, nil
}

func requireDirIdentity(path string, dev, ino uint64, known bool) error {
	if !known {
		return fmt.Errorf("cannot verify directory %q without recorded identity", path)
	}
	matches, err := dirMatchesIdentity(path, dev, ino)
	if err != nil {
		return fmt.Errorf("verify directory identity for %q: %w", path, err)
	}
	if !matches {
		return fmt.Errorf("directory %q does not match recorded identity", path)
	}
	return nil
}

func restoreMovieDir(from, to string, dev, ino uint64, known bool) error {
	if err := requireDirIdentity(from, dev, ino, known); err != nil {
		return err
	}
	if exists, err := pathExistsLstat(to); err != nil {
		return err
	} else if exists {
		if !caseOnlyMovieDirRename(from, to) {
			return fmt.Errorf("cannot restore movie directory: %q already exists", to)
		}
		if err := requireDirIdentity(to, dev, ino, known); err != nil {
			return err
		}
	}
	if err := renameMovieDirFn(from, to); err != nil {
		return fmt.Errorf("restore movie directory %q to %q: %w", from, to, err)
	}
	return syncMovieRenameParents(from, to)
}

func caseOnlyMovieDirRename(oldPath, newPath string) bool {
	return oldPath != newPath && filepath.Dir(oldPath) == filepath.Dir(newPath) &&
		strings.EqualFold(filepath.Base(oldPath), filepath.Base(newPath))
}

func pendingMovieMoveSettingKey(movieID int64) string {
	return pendingMovieMoveSettingPrefix + strconv.FormatInt(movieID, 10)
}

func (s *Server) savePendingMovieMove(ctx context.Context, rec pendingMovieMoveRecord) error {
	if s.store == nil || rec.MovieID <= 0 {
		return nil
	}
	return s.savePendingMovieMoveAtKey(ctx, pendingMovieMoveSettingKey(rec.MovieID), rec)
}

func (s *Server) savePendingMovieMoveAtKey(ctx context.Context, key string, rec pendingMovieMoveRecord) error {
	return s.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		return s.saveSettingJSONTx(ctx, q, key, rec)
	})
}

func (s *Server) deletePendingMovieMove(ctx context.Context, movieID int64) error {
	if s.store == nil || movieID <= 0 {
		return nil
	}
	return s.store.WriteQueries().DeleteSetting(ctx, pendingMovieMoveSettingKey(movieID))
}

func (s *Server) reconcilePendingMovieMoves(ctx context.Context) {
	if s.store == nil {
		return
	}
	rows, err := s.store.ReadQueries().ListSettings(ctx)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("failed to list settings while reconciling pending movie moves", slog.Any("err", err))
		}
		return
	}
	for _, row := range rows {
		if !strings.HasPrefix(row.Key, pendingMovieMoveSettingPrefix) {
			continue
		}
		var rec pendingMovieMoveRecord
		if err := json.Unmarshal([]byte(row.ValueJson), &rec); err != nil {
			if s.logger != nil {
				s.logger.Warn("failed to decode pending movie move journal", slog.String("key", row.Key), slog.Any("err", err))
			}
			continue
		}
		var lock *fsjournal.MediaLock
		if s.library != nil && rec.MovieID > 0 {
			var lerr error
			lock, lerr = s.library.LockMovie(ctx, rec.MovieID)
			if lerr != nil {
				if s.logger != nil {
					s.logger.Warn("failed to lock movie during pending move reconciliation", slog.Int64("movie_id", rec.MovieID), slog.Any("err", lerr))
				}
				continue
			}
		}
		rerr := s.reconcilePendingMovieMoveRecord(ctx, row.Key, rec)
		if lock != nil {
			lock.Unlock()
		}
		if rerr != nil && s.logger != nil {
			s.logger.Warn("failed to reconcile pending movie move",
				slog.Int64("movie_id", rec.MovieID),
				slog.String("staging_path", rec.StagingPath),
				slog.Any("err", rerr))
		}
	}
}

func (s *Server) reconcilePendingMovieMoveLocked(ctx context.Context, movieID int64) error {
	if s.store == nil || movieID <= 0 {
		return nil
	}
	key := pendingMovieMoveSettingKey(movieID)
	row, err := s.store.ReadQueries().GetSetting(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load pending movie move journal: %w", err)
	}
	var rec pendingMovieMoveRecord
	if err := json.Unmarshal([]byte(row.ValueJson), &rec); err != nil {
		return fmt.Errorf("decode pending movie move journal: %w", err)
	}
	return s.reconcilePendingMovieMoveRecord(ctx, key, rec)
}

func pathExistsLstat(path string) (bool, error) {
	if _, err := os.Lstat(path); err == nil {
		return true, nil
	} else if os.IsNotExist(err) {
		return false, nil
	} else {
		return false, err
	}
}

func pathsMatchPendingMove(moviePath, resolvedDest, requestedDest string) bool {
	if strings.TrimSpace(moviePath) == "" {
		return false
	}
	cleanMovie := filepath.Clean(moviePath)
	if requestedDest != "" && cleanMovie == filepath.Clean(requestedDest) {
		return true
	}
	cleanResolvedDest := filepath.Clean(resolvedDest)
	if cleanMovie == cleanResolvedDest {
		return true
	}
	if eval, err := filepath.EvalSymlinks(cleanMovie); err == nil && filepath.Clean(eval) == cleanResolvedDest {
		return true
	}
	return false
}

func (s *Server) reconcilePendingMovieMoveRecord(ctx context.Context, key string, rec pendingMovieMoveRecord) error {
	if rec.Mode == pendingMoveModeDirect {
		return s.reconcilePendingDirectMovieMoveRecord(ctx, key, rec)
	}
	if rec.Mode != "" && rec.Mode != pendingMoveModeCrossDevice {
		return fmt.Errorf("unknown pending movie move mode %q for movie %d", rec.Mode, rec.MovieID)
	}

	origPath := filepath.Clean(rec.OriginalPath)
	stagingPath := filepath.Clean(rec.StagingPath)
	destPath := filepath.Clean(rec.DestPath)
	if rec.OriginalPath == "" || rec.StagingPath == "" || rec.DestPath == "" ||
		!filepath.IsAbs(origPath) || !filepath.IsAbs(stagingPath) || !filepath.IsAbs(destPath) ||
		filepath.Dir(stagingPath) != filepath.Dir(origPath) ||
		!strings.HasPrefix(filepath.Base(stagingPath), ".telecine-moving-") {
		return fmt.Errorf("invalid pending movie move journal record for movie %d", rec.MovieID)
	}
	destStagingPath := ""
	if rec.DestStagingPath != "" {
		destStagingPath = filepath.Clean(rec.DestStagingPath)
		if !filepath.IsAbs(destStagingPath) ||
			filepath.Dir(destStagingPath) != filepath.Dir(destPath) ||
			!strings.HasPrefix(filepath.Base(destStagingPath), ".telecine-dest-") {
			return fmt.Errorf("invalid pending movie move destination staging path for movie %d", rec.MovieID)
		}
	}

	origExists, err := pathExistsLstat(origPath)
	if err != nil {
		return fmt.Errorf("stat original movie directory %q: %w", origPath, err)
	}
	stagingExists, err := pathExistsLstat(stagingPath)
	if err != nil {
		return fmt.Errorf("stat staged movie directory %q: %w", stagingPath, err)
	}
	destExists, err := pathExistsLstat(destPath)
	if err != nil {
		return fmt.Errorf("stat destination movie directory %q: %w", destPath, err)
	}
	destStagingExists := false
	if destStagingPath != "" {
		destStagingExists, err = pathExistsLstat(destStagingPath)
		if err != nil {
			return fmt.Errorf("stat destination staging directory %q: %w", destStagingPath, err)
		}
	}

	movie, err := s.store.ReadQueries().GetMovie(ctx, rec.MovieID)
	if errors.Is(err, sql.ErrNoRows) {
		if !stagingExists && !destStagingExists {
			return s.store.WriteQueries().DeleteSetting(ctx, key)
		}
		return fmt.Errorf("movie %d no longer exists while staged move directories remain on disk", rec.MovieID)
	}
	if err != nil {
		return fmt.Errorf("load movie %d for move reconciliation: %w", rec.MovieID, err)
	}

	if pathsMatchPendingMove(movie.Path, destPath, rec.RequestedDestPath) {
		if !destExists {
			return fmt.Errorf("committed move destination %q is missing for movie %d", destPath, rec.MovieID)
		}
		if err := requireDirIdentity(destPath, rec.DestDev, rec.DestIno, rec.HasDestIdentity); err != nil {
			return fmt.Errorf("verify committed move destination: %w", err)
		}
		// Publication vacated the staging name. Leave any later arrival untouched.
		if destStagingExists && s.logger != nil {
			s.logger.Warn("unexpected entry at vacated destination staging path; leaving untouched",
				slog.Int64("movie_id", rec.MovieID), slog.String("dest_staging_path", destStagingPath))
		}
		if stagingExists {
			// The staged source is the only other copy. Retire it only when every
			// file it holds is present at the destination with the same size.
			if err := destinationHoldsStagedFiles(stagingPath, destPath); err != nil {
				return fmt.Errorf("keep staged source %q: %w", stagingPath, err)
			}
			// A recovered journal value does not prove the WAL was synced. Change the row on every attempt.
			rec.SourceCleanupAttempt++
			if err := s.savePendingMovieMoveAtKey(ctx, key, rec); err != nil {
				return fmt.Errorf("make committed movie path durable before source cleanup: %w", err)
			}
			stagedSource := movieMoveCleanupTarget{path: stagingPath, dev: rec.SourceDev, ino: rec.SourceIno, known: rec.HasSourceIdentity}
			if err := cleanupMovieMoveDirs(removeStagedSourceFn, stagedSource); err != nil {
				return fmt.Errorf("remove committed staged source %q: %w", stagingPath, err)
			}
		}
		if err := syncMovieRenameParents(stagingPath, origPath); err != nil {
			return err
		}
		return s.store.WriteQueries().DeleteSetting(ctx, key)
	}

	// Make sure the source is back and durable before discarding any copies. After
	// a failed cleanup, the next recovery can continue from the restored source.
	if stagingExists {
		if err := restoreMovieDir(stagingPath, origPath, rec.SourceDev, rec.SourceIno, rec.HasSourceIdentity); err != nil {
			return err
		}
	} else if !origExists {
		return fmt.Errorf("cannot reconcile movie %d: original %q and staged source %q are missing", rec.MovieID, origPath, stagingPath)
	} else {
		if rec.HasSourceIdentity || rec.HasDestStageIdentity || rec.HasDestIdentity {
			if err := requireDirIdentity(origPath, rec.SourceDev, rec.SourceIno, rec.HasSourceIdentity); err != nil {
				return fmt.Errorf("verify restored source: %w", err)
			}
		}
		// A prior restoration may have renamed the source back but failed its sync.
		if err := syncMovieRenameParents(stagingPath, origPath); err != nil {
			return err
		}
	}

	var cleanupTargets []movieMoveCleanupTarget
	if destStagingExists {
		if rec.HasDestStageIdentity || rec.DestCleanupPending {
			cleanupTargets = append(cleanupTargets, movieMoveCleanupTarget{
				path: destStagingPath, dev: rec.DestStageDev, ino: rec.DestStageIno, known: rec.HasDestStageIdentity,
			})
		} else if s.logger != nil {
			s.logger.Warn("no recorded destination staging identity; leaving untouched",
				slog.Int64("movie_id", rec.MovieID), slog.String("dest_staging_path", destStagingPath))
		}
	}
	if destExists && rec.HasDestIdentity {
		cleanupTargets = append(cleanupTargets, movieMoveCleanupTarget{path: destPath, dev: rec.DestDev, ino: rec.DestIno, known: true})
	}
	if err := cleanupMovieMoveDirs(removeCopiedDestFn, cleanupTargets...); err != nil {
		return fmt.Errorf("remove uncommitted movie move copies: %w", err)
	}
	if rec.HasDestStageIdentity || rec.HasDestIdentity || rec.DestCleanupPending {
		if err := syncDirFn(filepath.Dir(destPath)); err != nil {
			return fmt.Errorf("sync destination after rollback: %w", err)
		}
	}
	return s.store.WriteQueries().DeleteSetting(ctx, key)
}

func (s *Server) reconcilePendingDirectMovieMoveRecord(ctx context.Context, key string, rec pendingMovieMoveRecord) error {
	origPath := filepath.Clean(rec.OriginalPath)
	destPath := filepath.Clean(rec.DestPath)
	if rec.OriginalPath == "" || rec.DestPath == "" || !filepath.IsAbs(origPath) || !filepath.IsAbs(destPath) {
		return fmt.Errorf("invalid pending direct movie move journal record for movie %d", rec.MovieID)
	}

	origExists, err := pathExistsLstat(origPath)
	if err != nil {
		return fmt.Errorf("stat original movie directory %q: %w", origPath, err)
	}
	destExists, err := pathExistsLstat(destPath)
	if err != nil {
		return fmt.Errorf("stat destination movie directory %q: %w", destPath, err)
	}

	movie, err := s.store.ReadQueries().GetMovie(ctx, rec.MovieID)
	if errors.Is(err, sql.ErrNoRows) {
		return s.store.WriteQueries().DeleteSetting(ctx, key)
	}
	if err != nil {
		return fmt.Errorf("load movie %d for direct move reconciliation: %w", rec.MovieID, err)
	}

	if filepath.Clean(movie.Path) != origPath && pathsMatchPendingMove(movie.Path, destPath, rec.RequestedDestPath) {
		if err := requireDirIdentity(destPath, rec.DestDev, rec.DestIno, rec.HasDestIdentity); err != nil {
			return fmt.Errorf("verify committed direct move destination: %w", err)
		}
		return s.store.WriteQueries().DeleteSetting(ctx, key)
	}
	if destExists && rec.HasDestIdentity {
		matches, err := dirMatchesIdentity(destPath, rec.DestDev, rec.DestIno)
		if err != nil {
			return fmt.Errorf("verify uncommitted direct move destination: %w", err)
		}
		if matches {
			if err := restoreMovieDir(destPath, origPath, rec.DestDev, rec.DestIno, true); err != nil {
				return err
			}
			return s.store.WriteQueries().DeleteSetting(ctx, key)
		}
	}
	if !origExists && !destExists {
		return fmt.Errorf("cannot reconcile direct move for movie %d: original and destination paths are both missing", rec.MovieID)
	}
	if err := requireDirIdentity(origPath, rec.DestDev, rec.DestIno, rec.HasDestIdentity); err != nil {
		return fmt.Errorf("verify restored direct move source: %w", err)
	}
	// A failed ancestor sync leaves the direct journal in place even if no rename ran.
	destAncestor, err := existingMovieMoveAncestor(filepath.Dir(destPath))
	if err != nil {
		return err
	}
	if rec.DestExistingAncestor != "" {
		if err := syncMovieMoveAncestors(destAncestor, rec.DestExistingAncestor); err != nil {
			return err
		}
	}
	// Recovery can reach this branch after the rollback rename but before its sync.
	if err := syncMovieMoveDirs(filepath.Dir(origPath), destAncestor); err != nil {
		return err
	}
	return s.store.WriteQueries().DeleteSetting(ctx, key)
}

func newWalkMountChecker(rootPath string, rootInfo fs.FileInfo, requireLive bool) (movieMoveMountCheck, error) {
	if sameMountBoundaryFn != nil {
		hook := sameMountBoundaryFn
		return func(entryPath string, entryInfo fs.FileInfo) (bool, error) {
			return hook(rootPath, rootInfo, entryPath, entryInfo)
		}, nil
	}
	checker, err := newMountBoundaryChecker(rootPath, rootInfo, requireLive)
	if err != nil {
		return nil, err
	}
	return checker.sameMount, nil
}

type moveDirResult struct {
	moved         bool
	sameDir       bool
	stagedOldPath string
}

func isStrictSubpath(parent, child string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (s *Server) updateMovieWithOptionalMove(ctx context.Context, oldPath string, updated domain.Movie, moveFiles bool) (*domain.Movie, bool, error) {
	return s.updateMovieWithEdit(ctx, oldPath, updated, moveFiles, nil)
}

func (s *Server) updateMovieWithEdit(ctx context.Context, oldPath string, updated domain.Movie, moveFiles bool, edit func(domain.Movie) domain.Movie) (*domain.Movie, bool, error) {
	var moved, diskMoved bool
	reconcile := func(string) error {
		if !diskMoved {
			return nil
		}
		return s.reconcilePendingMovieMoveLocked(context.WithoutCancel(ctx), updated.ID)
	}
	saved, err := s.library.UpdateMovieWithMove(ctx, updated, library.MovieMoveHooks{
		ExpectedOldPath: &oldPath,
		Edit:            edit,
		MoveDir: func(newPath string) (bool, error) {
			if err := s.reconcilePendingMovieMoveLocked(ctx, updated.ID); err != nil {
				return false, fmt.Errorf("%w: %w", errMovieDirMoveFailed, err)
			}
			if !moveFiles || oldPath == "" || newPath == "" || filepath.Clean(oldPath) == filepath.Clean(newPath) {
				return false, nil
			}
			resolvedOld, resolvedNew, err := s.library.ValidateStoredMovieMove(ctx, updated.ID, oldPath, newPath)
			if err != nil {
				return false, err
			}
			if isStrictSubpath(resolvedOld, resolvedNew) {
				return false, fmt.Errorf("%w: destination path %q cannot be inside source path %q", library.ErrInvalidRootFolder, newPath, oldPath)
			}
			createdAt := formatTimeUTC(s.nowFn())
			res, err := moveDirOnDiskWithJournal(ctx, resolvedOld, resolvedNew, movieMoveJournalHooks{
				save: func(ctx context.Context, rec pendingMovieMoveRecord) error {
					rec.MovieID = updated.ID
					rec.RequestedDestPath = newPath
					rec.CreatedAt = createdAt
					return s.savePendingMovieMove(ctx, rec)
				},
				clear: func() error {
					return s.deletePendingMovieMove(context.WithoutCancel(ctx), updated.ID)
				},
			})
			if err != nil {
				return false, fmt.Errorf("%w: %w", errMovieDirMoveFailed, err)
			}
			diskMoved = res.moved
			moved = res.moved || res.sameDir
			return moved, nil
		},
		RollbackDir: reconcile,
		CleanupDir: func(path string) error {
			err := reconcile(path)
			if err != nil && s.logger != nil {
				s.logger.Warn("failed to clean up committed movie move",
					slog.Int64("movie_id", updated.ID), slog.Any("err", err))
			}
			return err
		},
	})
	if err != nil {
		return nil, false, err
	}
	return saved, moved, nil
}

type movieMoveJournalHooks struct {
	save  func(context.Context, pendingMovieMoveRecord) error
	clear func() error
}

func moveDirOnDiskWithJournal(
	ctx context.Context,
	oldPath, newPath string,
	hooks movieMoveJournalHooks,
) (moveDirResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if isStrictSubpath(oldPath, newPath) {
		return moveDirResult{}, fmt.Errorf("destination directory %q cannot be inside source directory %q", newPath, oldPath)
	}
	oldInfo, err := os.Lstat(oldPath)
	if err != nil {
		if os.IsNotExist(err) {
			return moveDirResult{}, nil
		}
		return moveDirResult{}, fmt.Errorf("stat source directory: %w", err)
	}
	if !oldInfo.IsDir() {
		return moveDirResult{}, fmt.Errorf("source %q is not a directory", oldPath)
	}
	oldPath, newPath = filepath.Clean(oldPath), filepath.Clean(newPath)
	if oldPath == newPath {
		return moveDirResult{sameDir: true}, nil
	}
	if newInfo, err := os.Lstat(newPath); err == nil {
		if !os.SameFile(oldInfo, newInfo) {
			return moveDirResult{}, fmt.Errorf("destination directory %q already exists", newPath)
		}
		if !caseOnlyMovieDirRename(oldPath, newPath) {
			return moveDirResult{sameDir: true}, nil
		}
	} else if !os.IsNotExist(err) {
		return moveDirResult{}, fmt.Errorf("stat destination directory: %w", err)
	}

	srcDev, srcIno, hasSrcID, err := dirIdentity(oldPath)
	if err != nil {
		return moveDirResult{}, fmt.Errorf("capture source directory identity: %w", err)
	}
	if !hasSrcID {
		return moveDirResult{}, fmt.Errorf("cannot capture identity of source directory %q", oldPath)
	}
	destParent := filepath.Dir(newPath)
	ancestor, err := existingMovieMoveAncestor(destParent)
	if err != nil {
		return moveDirResult{}, err
	}
	rec := pendingMovieMoveRecord{
		Mode: pendingMoveModeDirect, OriginalPath: oldPath, DestPath: newPath,
		SourceDev: srcDev, SourceIno: srcIno, HasSourceIdentity: true,
		DestDev: srcDev, DestIno: srcIno, HasDestIdentity: true,
	}
	if ancestor != destParent {
		rec.DestExistingAncestor = ancestor
	}
	save := func(ctx context.Context) error {
		if hooks.save != nil {
			return hooks.save(ctx, rec)
		}
		return nil
	}
	clear := func(cause error) error {
		if hooks.clear != nil {
			if err := hooks.clear(); err != nil {
				return fmt.Errorf("%w (clear movie move journal: %w)", cause, err)
			}
		}
		return cause
	}
	if err := save(ctx); err != nil {
		return moveDirResult{}, fmt.Errorf("journal direct move: %w", err)
	}
	if rec.DestExistingAncestor != "" {
		if err := os.MkdirAll(destParent, 0o750); err != nil {
			return moveDirResult{}, fmt.Errorf("create destination parent: %w", err)
		}
		if err := syncMovieMoveAncestors(destParent, ancestor); err != nil {
			return moveDirResult{}, err
		}
	}
	if err := requireDirIdentity(oldPath, srcDev, srcIno, true); err != nil {
		return moveDirResult{}, err
	}
	if err := renameMovieDirFn(oldPath, newPath); err == nil {
		if err := syncMovieRenameParents(oldPath, newPath); err != nil {
			if rerr := restoreMovieDir(newPath, oldPath, srcDev, srcIno, true); rerr != nil {
				return moveDirResult{}, fmt.Errorf("%w (restore direct move: %w)", err, rerr)
			}
			return moveDirResult{}, clear(err)
		}
		if err := requireDirIdentity(newPath, srcDev, srcIno, true); err != nil {
			return moveDirResult{}, err
		}
		return moveDirResult{moved: true}, nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return moveDirResult{}, clear(fmt.Errorf("rename directory: %w", err))
	}

	moveErr := func(err error) (moveDirResult, error) {
		return moveDirResult{}, fmt.Errorf("cross-device move directory: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return moveErr(clear(err))
	}
	if err := validateSourceTreeForCrossDeviceMove(ctx, oldPath, oldInfo); err != nil {
		return moveErr(clear(err))
	}
	stagedPath, err := allocateStagingPath(oldPath)
	if err != nil {
		return moveErr(clear(fmt.Errorf("allocate staging path: %w", err)))
	}
	destStagePath, err := allocateDestStagingPath(newPath)
	if err != nil {
		return moveErr(clear(fmt.Errorf("allocate destination staging path: %w", err)))
	}
	rec.Mode = pendingMoveModeCrossDevice
	rec.StagingPath, rec.DestStagingPath = stagedPath, destStagePath
	rec.DestDev, rec.DestIno, rec.HasDestIdentity = 0, 0, false
	if err := save(ctx); err != nil {
		return moveErr(clear(fmt.Errorf("journal staged move: %w", err)))
	}
	if err := requireDirIdentity(oldPath, srcDev, srcIno, true); err != nil {
		return moveErr(err)
	}
	if err := renameMovieDirFn(oldPath, stagedPath); err != nil {
		return moveErr(clear(fmt.Errorf("stage source: %w", err)))
	}

	restoreSource := func(cause error, cleanupPending bool) error {
		if cleanupPending {
			rec.DestCleanupPending = true
			if err := save(context.WithoutCancel(ctx)); err != nil {
				cause = fmt.Errorf("%w (record pending destination cleanup: %w)", cause, err)
			}
		}
		if err := restoreMovieDir(stagedPath, oldPath, srcDev, srcIno, true); err != nil {
			return fmt.Errorf("%w (restore staged source: %w)", cause, err)
		}
		if !cleanupPending {
			return clear(cause)
		}
		return cause
	}
	if err := syncMovieRenameParents(oldPath, stagedPath); err != nil {
		return moveErr(restoreSource(err, false))
	}
	if err := requireDirIdentity(stagedPath, srcDev, srcIno, true); err != nil {
		return moveErr(err)
	}

	copyRes, err := copyDirPreservingModesWithHooks(ctx, stagedPath, destStagePath, func(dev, ino uint64) error {
		rec.DestStageDev, rec.DestStageIno, rec.HasDestStageIdentity = dev, ino, true
		return save(ctx)
	})
	if err != nil {
		return moveErr(restoreSource(err, copyRes.destCleanupFailed))
	}
	destDev, destIno := rec.DestStageDev, rec.DestStageIno
	cleanupStageAndRestore := func(cause error) (moveDirResult, error) {
		if err := requireDirIdentity(stagedPath, srcDev, srcIno, true); err != nil {
			return moveErr(fmt.Errorf("%w (verify staged source: %w)", cause, err))
		}
		err := removeMovieMoveCopy(destStagePath, destDev, destIno)
		if err != nil {
			cause = fmt.Errorf("%w (cleanup destination staging %q failed: %w)", cause, destStagePath, err)
		}
		return moveErr(restoreSource(cause, err != nil))
	}
	if err := ctx.Err(); err != nil {
		return cleanupStageAndRestore(err)
	}
	rec.DestDev, rec.DestIno, rec.HasDestIdentity = destDev, destIno, true
	if err := save(ctx); err != nil {
		return cleanupStageAndRestore(fmt.Errorf("journal publish identity: %w", err))
	}
	if err := requireDirIdentity(stagedPath, srcDev, srcIno, true); err != nil {
		return moveErr(err)
	}
	if exists, err := pathExistsLstat(newPath); err != nil {
		return cleanupStageAndRestore(fmt.Errorf("stat destination directory: %w", err))
	} else if exists {
		return cleanupStageAndRestore(fmt.Errorf("destination directory %q already exists", newPath))
	}
	if err := requireDirIdentity(destStagePath, destDev, destIno, true); err != nil {
		return moveErr(restoreSource(err, true))
	}
	if err := renameMovieDirFn(destStagePath, newPath); err != nil {
		return cleanupStageAndRestore(fmt.Errorf("publish destination directory: %w", err))
	}
	if err := syncMovieRenameParents(destStagePath, newPath); err != nil {
		// Keep the journal until both the original name and removal of the copy are durable.
		if rerr := restoreMovieDir(stagedPath, oldPath, srcDev, srcIno, true); rerr != nil {
			return moveErr(fmt.Errorf("%w (restore staged source: %w)", err, rerr))
		}
		if cerr := removeMovieMoveCopy(newPath, destDev, destIno); cerr != nil {
			return moveErr(fmt.Errorf("%w (cleanup published destination: %w)", err, cerr))
		}
		return moveErr(clear(err))
	}
	if err := requireDirIdentity(newPath, destDev, destIno, true); err != nil {
		return moveErr(restoreSource(err, true))
	}
	return moveDirResult{moved: true, stagedOldPath: stagedPath}, nil
}

func syncMovieRenameParents(from, to string) error {
	return syncMovieMoveDirs(filepath.Dir(from), filepath.Dir(to))
}

func syncMovieMoveDirs(fromDir, toDir string) error {
	if err := syncDirFn(toDir); err != nil {
		return fmt.Errorf("sync movie move directory %q: %w", toDir, err)
	}
	if fromDir != toDir {
		if err := syncDirFn(fromDir); err != nil {
			return fmt.Errorf("sync movie move directory %q: %w", fromDir, err)
		}
	}
	return nil
}

func existingMovieMoveAncestor(path string) (string, error) {
	for {
		if info, err := os.Stat(path); err == nil {
			if !info.IsDir() {
				return "", fmt.Errorf("destination ancestor %q is not a directory", path)
			}
			return path, nil
		} else if !os.IsNotExist(err) || path == filepath.Dir(path) {
			return "", fmt.Errorf("stat destination ancestor %q: %w", path, err)
		}
		path = filepath.Dir(path)
	}
}

func syncMovieMoveAncestors(dir, ancestor string) error {
	if !filepath.IsAbs(ancestor) || (dir != ancestor && !isStrictSubpath(ancestor, dir)) {
		return fmt.Errorf("invalid journaled destination ancestor %q for %q", ancestor, dir)
	}
	// Each newly created entry must reach disk in its parent, including the first existing ancestor.
	for parent := dir; ; parent = filepath.Dir(parent) {
		if err := syncDirFn(parent); err != nil {
			return fmt.Errorf("sync destination ancestor %q: %w", parent, err)
		}
		if parent == ancestor {
			return nil
		}
	}
}

func validateSourceTreeForCrossDeviceMove(ctx context.Context, root string, rootInfo fs.FileInfo) error {
	if rootInfo == nil {
		var err error
		rootInfo, err = os.Lstat(root)
		if err != nil {
			return fmt.Errorf("stat source directory: %w", err)
		}
	}
	if !rootInfo.IsDir() {
		return fmt.Errorf("source %q is not a directory", root)
	}
	checkMount, err := newWalkMountChecker(root, rootInfo, false)
	if err != nil {
		return fmt.Errorf("verify mount boundary for root %q: %w", root, err)
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sameMount, err := checkMount(path, info)
		if err != nil {
			return fmt.Errorf("verify mount boundary for %q: %w", rel, err)
		}
		if !sameMount {
			return fmt.Errorf("refusing to traverse nested mount point %q", rel)
		}
		mode := info.Mode()
		switch {
		case mode&fs.ModeSymlink != 0:
			return fmt.Errorf("refusing to copy symlink %q", rel)
		case mode.IsDir(), mode.IsRegular():
			return nil
		default:
			return fmt.Errorf("refusing to copy unsupported non-regular file %q (%s)", rel, mode.Type())
		}
	})
}

func allocateStagingPath(oldPath string) (string, error) {
	return allocatePrefixedSiblingPath(oldPath, ".telecine-moving-")
}

func allocateDestStagingPath(newPath string) (string, error) {
	return allocatePrefixedSiblingPath(newPath, ".telecine-dest-")
}

func allocatePrefixedSiblingPath(targetPath, prefix string) (string, error) {
	parent := filepath.Dir(targetPath)
	for range 8 {
		var buf [8]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return "", fmt.Errorf("generate staging suffix: %w", err)
		}
		candidate := filepath.Join(parent, prefix+hex.EncodeToString(buf[:]))
		if _, err := os.Lstat(candidate); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("check staging path: %w", err)
		}
		return candidate, nil
	}
	return "", errors.New("failed to allocate unique staging path")
}

const dirModeMask = fs.ModePerm | fs.ModeSetgid | fs.ModeSticky

var dirModePermFn = func(info fs.FileInfo) fs.FileMode {
	return info.Mode() & dirModeMask
}

type copyDirResult struct {
	destCleanupFailed bool
}

func syncDirPath(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := syncDirFileFn(f)
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func verifyMovieCopyDirectoryAccess(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Open(dst)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	return checkMovieCopyAccess(in, out)
}

func checkMovieCopyAccess(src, dst *os.File) error {
	if err := verifyMovieCopyAccess(src, dst); err != nil {
		return fmt.Errorf("cannot copy %q without preserving filesystem metadata; use a same-filesystem move: %w", src.Name(), err)
	}
	return nil
}

func syncAndChmodDir(path string, perm fs.FileMode) error {
	df, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open directory %q: %w", path, err)
	}
	if err := df.Chmod(perm); err != nil {
		_ = df.Close()
		return fmt.Errorf("chmod directory %q: %w", path, err)
	}
	if err := syncDirFileFn(df); err != nil {
		_ = df.Close()
		return fmt.Errorf("sync directory %q: %w", path, err)
	}
	if err := df.Close(); err != nil {
		return fmt.Errorf("close directory %q: %w", path, err)
	}
	return nil
}

func copyDirPreservingModes(ctx context.Context, src, dst string) error {
	_, err := copyDirPreservingModesWithHooks(ctx, src, dst, nil)
	return err
}

func copyDirPreservingModesWithHooks(
	ctx context.Context,
	src, dst string,
	onDestCreated func(destDev, destIno uint64) error,
) (copyDirResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return copyDirResult{}, err
	}
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return copyDirResult{}, fmt.Errorf("stat source directory: %w", err)
	}
	if !srcInfo.IsDir() {
		return copyDirResult{}, fmt.Errorf("source %q is not a directory", src)
	}
	checkMount, err := newWalkMountChecker(src, srcInfo, false)
	if err != nil {
		return copyDirResult{}, fmt.Errorf("verify mount boundary for root %q: %w", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return copyDirResult{}, fmt.Errorf("create destination parent: %w", err)
	}
	rootPerm := dirModePermFn(srcInfo)
	// Exclusively reserve dst with temporary owner-writable permissions so children can be populated
	// even if src has read-only directory permissions; exact modes are applied in postorder below.
	if err := os.Mkdir(dst, 0o700); err != nil {
		return copyDirResult{}, fmt.Errorf("reserve destination directory: %w", err)
	}

	destDev, destIno, hasDestID, err := dirIdentity(dst)
	if err != nil {
		return copyDirResult{destCleanupFailed: true}, fmt.Errorf("capture destination staging directory identity for %q: %w", dst, err)
	}
	if !hasDestID {
		return copyDirResult{destCleanupFailed: true}, fmt.Errorf("cannot capture destination staging directory identity for %q", dst)
	}

	type dirPerm struct {
		path string
		perm fs.FileMode
	}
	dirPerms := []dirPerm{{path: dst, perm: rootPerm}}
	cleanupDst := func(cause error) (copyDirResult, error) {
		currentSource, err := os.Lstat(src)
		if err != nil {
			return copyDirResult{destCleanupFailed: true}, fmt.Errorf("%w (verify copy source %q: %w)", cause, src, err)
		}
		if !os.SameFile(srcInfo, currentSource) {
			return copyDirResult{destCleanupFailed: true}, fmt.Errorf("%w (copy source %q changed before cleanup)", cause, src)
		}
		if err := removeMovieMoveCopy(dst, destDev, destIno); err != nil {
			return copyDirResult{destCleanupFailed: true}, fmt.Errorf("%w (cleanup copied destination %q failed: %w)", cause, dst, err)
		}
		return copyDirResult{}, cause
	}

	if onDestCreated != nil {
		if err := onDestCreated(destDev, destIno); err != nil {
			return cleanupDst(fmt.Errorf("journal destination staging identity: %w", err))
		}
	}

	if err := verifyMovieCopyDirectoryAccess(src, dst); err != nil {
		return cleanupDst(err)
	}

	if err := filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		sameMount, merr := checkMount(path, info)
		if merr != nil {
			return fmt.Errorf("verify mount boundary for %q: %w", rel, merr)
		}
		if !sameMount {
			return fmt.Errorf("refusing to traverse nested mount point %q", rel)
		}
		mode := info.Mode()
		switch {
		case mode&fs.ModeSymlink != 0:
			return fmt.Errorf("refusing to copy symlink %q", rel)
		case mode.IsDir():
			if err := os.Mkdir(target, 0o700); err != nil {
				return err
			}
			if err := verifyMovieCopyDirectoryAccess(path, target); err != nil {
				return err
			}
			dirPerms = append(dirPerms, dirPerm{path: target, perm: dirModePermFn(info)})
			return nil
		case mode.IsRegular():
			return copyFileContents(ctx, path, target, mode.Perm(), info.ModTime())
		default:
			return fmt.Errorf("refusing to copy unsupported non-regular file %q (%s)", rel, mode.Type())
		}
	}); err != nil {
		return cleanupDst(err)
	}

	if err := ctx.Err(); err != nil {
		return cleanupDst(err)
	}

	// Restore exact directory modes and sync directory entries bottom-up so read-only parent
	// modes do not block child chmods or directory opens.
	for i := len(dirPerms) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return cleanupDst(err)
		}
		if err := syncAndChmodDir(dirPerms[i].path, dirPerms[i].perm); err != nil {
			return cleanupDst(err)
		}
	}
	return copyDirResult{}, nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr contextReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

type writerOnly struct {
	io.Writer
}

func copyFileContents(ctx context.Context, src, dst string, mode fs.FileMode, modTime time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	if info, serr := in.Stat(); serr != nil {
		return serr
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("source %q is not a regular file", src)
	} else if modTime.IsZero() {
		modTime = info.ModTime()
	}

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := checkMovieCopyAccess(in, out); err != nil {
		_ = out.Close()
		return err
	}
	buf := make([]byte, 128*1024)
	if _, err := io.CopyBuffer(writerOnly{out}, contextReader{ctx: ctx, r: in}, buf); err != nil {
		_ = out.Close()
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(mode); err != nil {
		_ = out.Close()
		return fmt.Errorf("chmod file %q: %w", dst, err)
	}
	if !modTime.IsZero() {
		if err := chtimesFileFn(dst, modTime, modTime); err != nil {
			_ = out.Close()
			return fmt.Errorf("restore modification time for %q: %w", dst, err)
		}
	}
	if err := syncFileFn(out); err != nil {
		_ = out.Close()
		return fmt.Errorf("sync file %q: %w", dst, err)
	}
	if err := out.Close(); err != nil {
		return err
	}
	return nil
}

func (s *Server) handleDeleteMovie(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	opts := library.DeleteOptions{
		DeleteFiles:        parseBoolQuery(r, "deleteFiles", false),
		AddImportExclusion: parseBoolQuery(r, "addImportExclusion", false),
		BeforeDelete:       s.reconcilePendingMovieMoveLocked,
	}
	if err := s.library.DeleteMovie(r.Context(), id, opts); err != nil {
		if errors.Is(err, library.ErrMovieNotFound) {
			writeError(w, http.StatusNotFound, "Movie not found", s.redactor)
			return
		}
		if errors.Is(err, library.ErrInvalidRootFolder) || errors.Is(err, importer.ErrPathTraversal) || errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName: "path",
				ErrorMessage: err.Error(),
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleMovieEditorPut(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	var req MovieEditorResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.MovieIDs) == 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "movieIds",
			ErrorMessage: "movieIds must not be empty",
		}}, s.redactor)
		return
	}
	if req.MinimumAvailability != nil && strings.TrimSpace(*req.MinimumAvailability) != "" {
		if !domain.MovieStatus(strings.TrimSpace(*req.MinimumAvailability)).Valid() {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "minimumAvailability",
				ErrorMessage:   fmt.Sprintf("Invalid minimumAvailability %q", *req.MinimumAvailability),
				AttemptedValue: *req.MinimumAvailability,
			}}, s.redactor)
			return
		}
	}
	if req.QualityProfileID != nil && *req.QualityProfileID <= 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "qualityProfileId",
			ErrorMessage:   "QualityProfileId must be positive",
			AttemptedValue: *req.QualityProfileID,
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	moveFiles := req.MoveFiles != nil && *req.MoveFiles
	results := make([]MovieResource, 0, len(req.MovieIDs))
	state, err := s.loadMovieHydrationState(ctx, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	type plannedEditorUpdate struct {
		existingPath string
		updated      domain.Movie
	}
	edit := func(updated domain.Movie) domain.Movie {
		if req.Monitored != nil {
			updated.Monitored = *req.Monitored
		}
		if req.QualityProfileID != nil {
			updated.QualityProfileID = *req.QualityProfileID
		}
		if req.MinimumAvailability != nil && strings.TrimSpace(*req.MinimumAvailability) != "" {
			updated.MinimumAvailability = domain.MovieStatus(strings.TrimSpace(*req.MinimumAvailability))
		}
		if req.RootFolderPath != nil && strings.TrimSpace(*req.RootFolderPath) != "" {
			newRoot := filepath.Clean(*req.RootFolderPath)
			updated.RootFolderPath = newRoot
			folderName := filepath.Base(updated.Path)
			if folderName == "" || folderName == "." || folderName == string(filepath.Separator) {
				folderName = fmt.Sprintf("%s (%d)", updated.Title, updated.Year)
			}
			updated.Path = filepath.Join(newRoot, folderName)
		}
		if req.Tags != nil {
			updated.Tags = applyEditorTags(updated.Tags, req.Tags, req.ApplyTags)
		}

		return updated
	}

	planned := make([]plannedEditorUpdate, 0, len(req.MovieIDs))
	seenMovieIDs := make(map[int64]struct{}, len(req.MovieIDs))
	for _, movieID := range req.MovieIDs {
		if _, dup := seenMovieIDs[movieID]; dup {
			continue
		}
		seenMovieIDs[movieID] = struct{}{}
		existing, err := s.library.GetMovie(ctx, movieID)
		if err != nil {
			if errors.Is(err, library.ErrMovieNotFound) {
				writeError(w, http.StatusNotFound, fmt.Sprintf("Movie %d not found", movieID), s.redactor)
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}

		updated := edit(*existing)

		shouldMove := moveFiles && existing.Path != "" && updated.Path != "" && filepath.Clean(existing.Path) != filepath.Clean(updated.Path)
		err = s.library.ValidateMovieUpdate(ctx, updated)
		if err == nil && shouldMove {
			_, _, err = s.library.ValidateStoredMovieMove(ctx, updated.ID, existing.Path, updated.Path)
		}
		if err != nil {
			s.writeMovieMutationError(w, err, MovieResource{
				ID:               updated.ID,
				TMDBID:           updated.TMDBID,
				QualityProfileID: updated.QualityProfileID,
				RootFolderPath:   updated.RootFolderPath,
				Path:             updated.Path,
			})
			return
		}

		planned = append(planned, plannedEditorUpdate{
			existingPath: existing.Path,
			updated:      updated,
		})
	}

	for _, item := range planned {
		saved, moved, err := s.updateMovieWithEdit(ctx, item.existingPath, item.updated, moveFiles, edit)
		if err != nil {
			if errors.Is(err, errMovieDirMoveFailed) {
				writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
				return
			}
			s.writeMovieMutationError(w, err, MovieResource{
				ID:               item.updated.ID,
				TMDBID:           item.updated.TMDBID,
				QualityProfileID: item.updated.QualityProfileID,
				RootFolderPath:   item.updated.RootFolderPath,
				Path:             item.updated.Path,
			})
			return
		}
		if moved {
			delete(state.filesByMovie, saved.ID)
		}

		hydrated, err := s.hydrateMovieResource(ctx, *saved, &state)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		results = append(results, hydrated)
	}

	writeJSON(w, http.StatusOK, results)
}

func (s *Server) handleMovieEditorDelete(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	var req MovieEditorResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.MovieIDs) == 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "movieIds",
			ErrorMessage: "movieIds must not be empty",
		}}, s.redactor)
		return
	}

	opts := library.DeleteOptions{
		DeleteFiles:        req.DeleteFiles != nil && *req.DeleteFiles,
		AddImportExclusion: req.AddImportExclusion != nil && *req.AddImportExclusion,
		BeforeDelete:       s.reconcilePendingMovieMoveLocked,
	}
	for _, movieID := range req.MovieIDs {
		if err := s.library.DeleteMovie(r.Context(), movieID, opts); err != nil && !errors.Is(err, library.ErrMovieNotFound) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleMovieLookup(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	term := strings.TrimSpace(r.URL.Query().Get("term"))
	if term == "" {
		writeJSON(w, http.StatusOK, []MovieResource{})
		return
	}

	movies, err := s.library.Lookup(r.Context(), term)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if len(movies) == 0 {
		writeJSON(w, http.StatusOK, []MovieResource{})
		return
	}

	state, err := s.loadMovieHydrationState(r.Context(), true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]MovieResource, 0, len(movies))
	for _, m := range movies {
		res, err := s.hydrateMovieResource(r.Context(), m, &state)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		out = append(out, res)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMovieLookupTMDB(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("tmdbId"))
	tmdbID, err := strconv.Atoi(raw)
	if raw == "" || err != nil || tmdbID <= 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "tmdbId",
			ErrorMessage:   "Invalid tmdbId",
			AttemptedValue: raw,
		}}, s.redactor)
		return
	}

	movies, err := s.library.Lookup(r.Context(), fmt.Sprintf("tmdb:%d", tmdbID))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if len(movies) == 0 {
		writeError(w, http.StatusNotFound, "Movie not found", s.redactor)
		return
	}
	res, err := s.hydrateMovieResource(r.Context(), movies[0], nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMovieLookupIMDB(w http.ResponseWriter, r *http.Request) {
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("imdbId"))
	if raw == "" {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "imdbId",
			ErrorMessage: "Invalid imdbId",
		}}, s.redactor)
		return
	}

	movies, err := s.library.Lookup(r.Context(), "imdb:"+raw)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "invalid imdb") {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "imdbId",
				ErrorMessage:   err.Error(),
				AttemptedValue: raw,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if len(movies) == 0 {
		writeError(w, http.StatusNotFound, "Movie not found", s.redactor)
		return
	}
	res, err := s.hydrateMovieResource(r.Context(), movies[0], nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) writeMovieMutationError(w http.ResponseWriter, err error, res MovieResource) {
	switch {
	case errors.Is(err, library.ErrMovieAlreadyExists):
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "tmdbId",
			ErrorMessage:   "This movie has already been added",
			AttemptedValue: res.TMDBID,
		}}, s.redactor)
	case errors.Is(err, library.ErrInvalidRootFolder),
		errors.Is(err, importer.ErrPathTraversal),
		errors.Is(err, importer.ErrPathOutsideAllowedRoot):
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "rootFolderPath",
			ErrorMessage:   err.Error(),
			AttemptedValue: res.RootFolderPath,
		}}, s.redactor)
	case errors.Is(err, library.ErrMoviePathConflict):
		writeError(w, http.StatusConflict, err.Error(), s.redactor)
	case errors.Is(err, library.ErrMovieNotFound), errors.Is(err, metadata.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error(), s.redactor)
	case strings.Contains(strings.ToLower(err.Error()), "foreign key constraint failed"):
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "qualityProfileId",
			ErrorMessage:   "QualityProfileId does not exist",
			AttemptedValue: res.QualityProfileID,
		}}, s.redactor)
	default:
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
	}
}

func applyEditorTags(existing, incoming []int64, mode string) []int64 {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "add":
		seen := make(map[int64]struct{}, len(existing)+len(incoming))
		out := make([]int64, 0, len(existing)+len(incoming))
		for _, id := range existing {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
		for _, id := range incoming {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
		return out
	case "remove":
		drop := make(map[int64]struct{}, len(incoming))
		for _, id := range incoming {
			drop[id] = struct{}{}
		}
		out := make([]int64, 0, len(existing))
		for _, id := range existing {
			if _, ok := drop[id]; !ok {
				out = append(out, id)
			}
		}
		return out
	default:
		return slices.Clone(incoming)
	}
}

// --- Movie Files ---

func (s *Server) handleListMovieFiles(w http.ResponseWriter, r *http.Request) {
	movieIDs, err := parseIDQueryList(r.URL.Query()["movieId"])
	if err != nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "movieId",
			ErrorMessage: err.Error(),
		}}, s.redactor)
		return
	}
	movieFileIDs, err := parseIDQueryList(r.URL.Query()["movieFileIds"])
	if err != nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "movieFileIds",
			ErrorMessage: err.Error(),
		}}, s.redactor)
		return
	}
	if len(movieIDs) == 0 && len(movieFileIDs) == 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "movieId",
			ErrorMessage: "movieId or movieFileIds must be provided",
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	q := s.store.ReadQueries()
	var rows []sqlc.MovieFile
	if len(movieIDs) > 0 {
		for _, mid := range movieIDs {
			items, lerr := q.ListMovieFilesByMovie(ctx, mid)
			if lerr != nil {
				writeError(w, http.StatusInternalServerError, lerr.Error(), s.redactor)
				return
			}
			rows = append(rows, items...)
		}
	} else {
		for _, fid := range movieFileIDs {
			item, gerr := q.GetMovieFile(ctx, fid)
			if gerr != nil {
				if errors.Is(gerr, sql.ErrNoRows) {
					continue
				}
				writeError(w, http.StatusInternalServerError, gerr.Error(), s.redactor)
				return
			}
			rows = append(rows, item)
		}
	}

	out, err := s.hydrateMovieFileResources(ctx, rows)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetMovieFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	row, err := s.store.ReadQueries().GetMovieFile(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Movie file not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	resList, err := s.hydrateMovieFileResources(r.Context(), []sqlc.MovieFile{row})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, resList[0])
}

func (s *Server) handleUpdateMovieFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var res MovieFileResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if res.ID == 0 {
		res.ID = id
	} else if res.ID != id {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "id",
			ErrorMessage:   "ID in body does not match path ID",
			AttemptedValue: res.ID,
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	existingRow, err := s.store.ReadQueries().GetMovieFile(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Movie file not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	mf, err := movieFileFromSQLC(existingRow)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	if res.Quality != nil {
		mf.Quality = qualityModelFromResource(*res.Quality)
	}
	if res.Languages != nil {
		mf.Languages = languagesFromDTO(res.Languages)
	}
	mf.IndexerFlags = domain.IndexerFlag(res.IndexerFlags)
	mf.Edition = res.Edition
	mf.ReleaseGroup = res.ReleaseGroup
	if res.SceneName != "" {
		mf.SceneName = res.SceneName
	}

	saved, err := s.persistMovieFileUpdate(ctx, s.store.WriteQueries(), mf)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	resList, err := s.hydrateMovieFileResources(ctx, []sqlc.MovieFile{saved})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, resList[0])
}

func (s *Server) handleBulkUpdateMovieFiles(w http.ResponseWriter, r *http.Request) {
	var items []MovieFileResource
	if err := decodeJSON(r, &items); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	ctx := r.Context()
	var savedRows []sqlc.MovieFile
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, res := range items {
			row, err := q.GetMovieFile(ctx, res.ID)
			if err != nil {
				return err
			}
			mf, err := movieFileFromSQLC(row)
			if err != nil {
				return err
			}
			if res.Quality != nil {
				mf.Quality = qualityModelFromResource(*res.Quality)
			}
			if res.Languages != nil {
				mf.Languages = languagesFromDTO(res.Languages)
			}
			mf.IndexerFlags = domain.IndexerFlag(res.IndexerFlags)
			mf.Edition = res.Edition
			mf.ReleaseGroup = res.ReleaseGroup
			if res.SceneName != "" {
				mf.SceneName = res.SceneName
			}
			saved, err := s.persistMovieFileUpdate(ctx, q, mf)
			if err != nil {
				return err
			}
			savedRows = append(savedRows, saved)
		}
		return nil
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Movie file not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	out, err := s.hydrateMovieFileResources(ctx, savedRows)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleEditorMovieFiles(w http.ResponseWriter, r *http.Request) {
	var req movieFileListRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.MovieFileIDs) == 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "movieFileIds",
			ErrorMessage: "movieFileIds must be provided",
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	var savedRows []sqlc.MovieFile
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range req.MovieFileIDs {
			row, err := q.GetMovieFile(ctx, id)
			if err != nil {
				return err
			}
			mf, err := movieFileFromSQLC(row)
			if err != nil {
				return err
			}
			if req.Quality != nil {
				mf.Quality = qualityModelFromResource(*req.Quality)
			}
			if req.Languages != nil {
				mf.Languages = languagesFromDTO(req.Languages)
			}
			if req.IndexerFlags != nil {
				mf.IndexerFlags = domain.IndexerFlag(*req.IndexerFlags)
			}
			if req.Edition != nil {
				mf.Edition = *req.Edition
			}
			if req.ReleaseGroup != nil {
				mf.ReleaseGroup = *req.ReleaseGroup
			}
			if req.SceneName != nil {
				mf.SceneName = *req.SceneName
			}
			saved, err := s.persistMovieFileUpdate(ctx, q, mf)
			if err != nil {
				return err
			}
			savedRows = append(savedRows, saved)
		}
		return nil
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Movie file not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	out, err := s.hydrateMovieFileResources(ctx, savedRows)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDeleteMovieFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if err := s.deleteMovieFileAndDisk(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Movie file not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleBulkDeleteMovieFiles(w http.ResponseWriter, r *http.Request) {
	var req movieFileListRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.MovieFileIDs) == 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "movieFileIds",
			ErrorMessage: "movieFileIds must be provided",
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	for _, id := range req.MovieFileIDs {
		if err := s.deleteMovieFileAndDisk(ctx, id); err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) deleteMovieFileAndDisk(ctx context.Context, id int64) error {
	q := s.store.ReadQueries()
	row, err := q.GetMovieFile(ctx, id)
	if err != nil {
		return err
	}
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Movie(row.MovieID))
	if err != nil {
		return err
	}
	defer lock.Unlock()

	// Finish or roll back an interrupted move first; until then the stored
	// path may name the staged copy rather than the only remaining one.
	if err := s.reconcilePendingMovieMoveLocked(ctx, row.MovieID); err != nil {
		return fmt.Errorf("recover pending move before deleting movie file %d: %w", id, err)
	}
	// A move may have updated the file path while deletion waited for the movie lock.
	row, err = q.GetMovieFile(ctx, id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(row.Path) != "" {
		if _, statErr := os.Lstat(row.Path); statErr == nil {
			var allowed []string
			if m, merr := s.store.ReadQueries().GetMovie(ctx, row.MovieID); merr == nil {
				if strings.TrimSpace(m.RootFolderPath) != "" {
					allowed = append(allowed, m.RootFolderPath)
				}
				if strings.TrimSpace(m.Path) != "" {
					allowed = append(allowed, m.Path)
				}
			}
			if roots, rerr := s.store.ReadQueries().ListRootFolders(ctx); rerr == nil {
				for _, rf := range roots {
					allowed = append(allowed, rf.Path)
				}
			}
			if len(allowed) > 0 {
				if resolved, _, cerr := importer.EnsureContainedInAny(allowed, row.Path); cerr == nil {
					if rerr := os.Remove(resolved); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
						return fmt.Errorf("remove movie file %q: %w", resolved, rerr)
					}
				} else {
					return cerr
				}
			}
		}
	}
	if err := s.store.WriteQueries().DeleteMovieFile(ctx, row.ID); err != nil {
		return fmt.Errorf("delete movie file row %d: %w", row.ID, err)
	}
	return nil
}

func (s *Server) persistMovieFileUpdate(ctx context.Context, q *sqlc.Queries, mf domain.MovieFile) (sqlc.MovieFile, error) {
	qBytes, err := json.Marshal(mf.Quality)
	if err != nil {
		return sqlc.MovieFile{}, fmt.Errorf("marshal quality: %w", err)
	}
	langs := mf.Languages
	if langs == nil {
		langs = []domain.Language{}
	}
	lBytes, err := json.Marshal(langs)
	if err != nil {
		return sqlc.MovieFile{}, fmt.Errorf("marshal languages: %w", err)
	}
	var miNull sql.NullString
	if mf.MediaInfo != nil {
		miBytes, err := json.Marshal(mf.MediaInfo)
		if err != nil {
			return sqlc.MovieFile{}, fmt.Errorf("marshal media info: %w", err)
		}
		miNull = sql.NullString{String: string(miBytes), Valid: true}
	}
	return q.UpdateMovieFile(ctx, sqlc.UpdateMovieFileParams{
		ID:               mf.ID,
		RelativePath:     mf.RelativePath,
		Path:             mf.Path,
		Size:             mf.Size,
		OriginalFilePath: mf.OriginalFilePath,
		SceneName:        mf.SceneName,
		ReleaseGroup:     mf.ReleaseGroup,
		Edition:          mf.Edition,
		QualityJson:      string(qBytes),
		LanguagesJson:    string(lBytes),
		IndexerFlags:     int64(mf.IndexerFlags),
		MediaInfoJson:    miNull,
	})
}

func (s *Server) hydrateMovieFileResources(ctx context.Context, rows []sqlc.MovieFile) ([]MovieFileResource, error) {
	out := make([]MovieFileResource, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	state, err := s.loadMovieHydrationState(ctx, false)
	if err != nil {
		return nil, err
	}
	moviesByID := make(map[int64]domain.Movie)
	if s.library != nil {
		if movies, lerr := s.library.ListMovies(ctx); lerr == nil {
			for _, m := range movies {
				moviesByID[m.ID] = m
			}
		}
	}

	for _, row := range rows {
		mf, convErr := movieFileFromSQLC(row)
		if convErr != nil {
			return nil, convErr
		}
		m := moviesByID[mf.MovieID]
		matched, score, cutoffNotMet := state.evaluateFile(m, &mf)
		out = append(out, movieFileToResource(mf, matched, &score, cutoffNotMet))
	}
	return out, nil
}

// --- Root Folders ---

func (s *Server) handleListRootFolders(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	moviePaths, err := s.loadMoviePathSet(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	out := make([]RootFolderResource, 0, len(rows))
	for _, row := range rows {
		if row.MediaType != "" && row.MediaType != string(domain.MediaTypeMovie) {
			continue
		}
		out = append(out, inspectRootFolder(row.ID, row.Path, moviePaths))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetRootFolder(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	row, err := s.store.ReadQueries().GetRootFolder(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Root folder not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	moviePaths, err := s.loadMoviePathSet(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, inspectRootFolder(row.ID, row.Path, moviePaths))
}

func (s *Server) handleCreateRootFolder(w http.ResponseWriter, r *http.Request) {
	var req RootFolderResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	trimmed := strings.TrimSpace(req.Path)
	if trimmed == "" || !filepath.IsAbs(filepath.Clean(trimmed)) || hasDotDotSegment(trimmed) {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "path",
			ErrorMessage:   "Path must be a valid absolute path",
			AttemptedValue: req.Path,
		}}, s.redactor)
		return
	}
	cleanPath := filepath.Clean(trimmed)

	info, statErr := os.Stat(cleanPath)
	if statErr != nil || !info.IsDir() {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "path",
			ErrorMessage:   "Folder does not exist",
			AttemptedValue: cleanPath,
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	if _, err := s.store.ReadQueries().GetRootFolderByPath(ctx, cleanPath); err == nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "path",
			ErrorMessage:   "Root folder already exists",
			AttemptedValue: cleanPath,
		}}, s.redactor)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	moviePaths, err := s.loadMoviePathSet(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	inspected := inspectRootFolder(0, cleanPath, moviePaths)
	var freeNull, totalNull sql.NullInt64
	if inspected.FreeSpace != nil {
		freeNull = sql.NullInt64{Int64: *inspected.FreeSpace, Valid: true}
	}
	if totalSpace, ok := statTotalSpace(cleanPath); ok {
		totalNull = sql.NullInt64{Int64: totalSpace, Valid: true}
	}

	nowStr := formatTimeUTC(s.nowFn())
	created, err := s.store.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       cleanPath,
		Accessible: boolToInt64(inspected.Accessible),
		FreeSpace:  freeNull,
		TotalSpace: totalNull,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "path",
				ErrorMessage:   "Root folder already exists",
				AttemptedValue: cleanPath,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	inspected.ID = created.ID
	writeJSON(w, http.StatusCreated, inspected)
}

func (s *Server) handleDeleteRootFolder(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetRootFolder(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Root folder not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteRootFolder(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) loadMoviePathSet(ctx context.Context) (map[string]struct{}, error) {
	movies, err := s.store.ReadQueries().ListMovies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movies for root folder unmapped check: %w", err)
	}
	paths := make(map[string]struct{}, len(movies))
	for _, m := range movies {
		if p := strings.TrimSpace(m.Path); p != "" {
			paths[filepath.Clean(p)] = struct{}{}
		}
	}
	return paths, nil
}

func inspectRootFolder(id int64, path string, moviePaths map[string]struct{}) RootFolderResource {
	cleanPath := filepath.Clean(path)
	unmapped := []UnmappedFolderResource{}

	info, err := os.Stat(cleanPath)
	accessible := err == nil && info.IsDir()
	var freeSpace *int64

	if accessible {
		var st syscall.Statfs_t
		if serr := syscall.Statfs(cleanPath, &st); serr == nil && st.Bsize > 0 {
			bsize := uint64(st.Bsize)
			free := int64(min(st.Bavail, uint64(math.MaxInt64)/bsize) * bsize)
			freeSpace = &free
		}
		if entries, derr := os.ReadDir(cleanPath); derr == nil {
			for _, ent := range entries {
				if !ent.IsDir() {
					continue
				}
				name := ent.Name()
				if strings.HasPrefix(name, ".") {
					continue
				}
				if _, skip := specialUnmappedFolders[strings.ToLower(name)]; skip {
					continue
				}
				full := filepath.Join(cleanPath, name)
				if _, mapped := moviePaths[filepath.Clean(full)]; mapped {
					continue
				}
				unmapped = append(unmapped, UnmappedFolderResource{
					Name:         name,
					Path:         full,
					RelativePath: name,
				})
			}
			sort.Slice(unmapped, func(i, j int) bool {
				return strings.ToLower(unmapped[i].Name) < strings.ToLower(unmapped[j].Name)
			})
		}
	}

	return RootFolderResource{
		ID:              id,
		Path:            cleanPath,
		Accessible:      accessible,
		FreeSpace:       freeSpace,
		UnmappedFolders: unmapped,
	}
}

func statTotalSpace(cleanPath string) (int64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(cleanPath, &st); err != nil || st.Bsize <= 0 {
		return 0, false
	}
	bsize := uint64(st.Bsize)
	total := int64(min(st.Blocks, uint64(math.MaxInt64)/bsize) * bsize)
	return total, true
}

// --- Tags ---

func (s *Server) handleListTags(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ReadQueries().ListTags(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]TagResource, 0, len(rows))
	for _, row := range rows {
		out = append(out, TagResource{ID: row.ID, Label: row.Label})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetTag(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	row, err := s.store.ReadQueries().GetTag(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Tag not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, TagResource{ID: row.ID, Label: row.Label})
}

func (s *Server) handleCreateTag(w http.ResponseWriter, r *http.Request) {
	var req TagResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	label := strings.ToLower(strings.TrimSpace(req.Label))
	if label == "" || !validTagLabelRegex.MatchString(label) {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "label",
			ErrorMessage:   "Allowed characters a-z, 0-9 and -",
			AttemptedValue: req.Label,
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	if existing, err := s.store.ReadQueries().GetTagByLabel(ctx, label); err == nil {
		writeJSON(w, http.StatusCreated, TagResource{ID: existing.ID, Label: existing.Label})
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	created, err := s.store.WriteQueries().CreateTag(ctx, label)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, TagResource{ID: created.ID, Label: created.Label})
}

func (s *Server) handleUpdateTag(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var req TagResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if req.ID == 0 {
		req.ID = id
	} else if req.ID != id {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "id",
			ErrorMessage:   "ID in body does not match path ID",
			AttemptedValue: req.ID,
		}}, s.redactor)
		return
	}

	label := strings.ToLower(strings.TrimSpace(req.Label))
	if label == "" || !validTagLabelRegex.MatchString(label) {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "label",
			ErrorMessage:   "Allowed characters a-z, 0-9 and -",
			AttemptedValue: req.Label,
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	if _, err := s.store.ReadQueries().GetTag(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Tag not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	updated, err := s.store.WriteQueries().UpdateTag(ctx, sqlc.UpdateTagParams{ID: id, Label: label})
	if err != nil {
		if isUniqueConstraintError(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "label",
				ErrorMessage:   "Tag label already exists",
				AttemptedValue: label,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, TagResource{ID: updated.ID, Label: updated.Label})
}

func (s *Server) handleDeleteTag(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetTag(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Tag not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteTag(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleListTagDetails(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tags, err := s.store.ReadQueries().ListTags(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	refs, err := s.loadTagReferences(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]TagDetailsResource, 0, len(tags))
	for _, t := range tags {
		out = append(out, buildTagDetailResource(t, refs))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetTagDetail(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	tag, err := s.store.ReadQueries().GetTag(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Tag not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	refs, err := s.loadTagReferences(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, buildTagDetailResource(tag, refs))
}

type tagReferences struct {
	movies          map[int64][]int64
	indexers        map[int64][]int64
	downloadClients map[int64][]int64
	notifications   map[int64][]int64
	importLists     map[int64][]int64
}

func (s *Server) loadTagReferences(ctx context.Context) (tagReferences, error) {
	q := s.store.ReadQueries()
	refs := tagReferences{
		movies:          make(map[int64][]int64),
		indexers:        make(map[int64][]int64),
		downloadClients: make(map[int64][]int64),
		notifications:   make(map[int64][]int64),
		importLists:     make(map[int64][]int64),
	}

	movieTags, err := q.ListAllMovieTags(ctx)
	if err != nil {
		return refs, fmt.Errorf("list movie tags: %w", err)
	}
	for _, mt := range movieTags {
		refs.movies[mt.TagID] = append(refs.movies[mt.TagID], mt.MovieID)
	}

	indexers, err := q.ListIndexers(ctx)
	if err != nil {
		return refs, fmt.Errorf("list indexers for tag details: %w", err)
	}
	for _, item := range indexers {
		appendTagRefs(refs.indexers, item.ID, item.TagsJson)
	}

	clients, err := q.ListDownloadClients(ctx)
	if err != nil {
		return refs, fmt.Errorf("list download clients for tag details: %w", err)
	}
	for _, item := range clients {
		appendTagRefs(refs.downloadClients, item.ID, item.TagsJson)
	}

	notifs, err := q.ListNotifications(ctx)
	if err != nil {
		return refs, fmt.Errorf("list notifications for tag details: %w", err)
	}
	for _, item := range notifs {
		appendTagRefs(refs.notifications, item.ID, item.TagsJson)
	}

	importLists, err := q.ListImportLists(ctx)
	if err != nil {
		return refs, fmt.Errorf("list import lists for tag details: %w", err)
	}
	for _, item := range importLists {
		appendTagRefs(refs.importLists, item.ID, item.TagsJson)
	}

	return refs, nil
}

func appendTagRefs(dst map[int64][]int64, ownerID int64, tagsJSON string) {
	trimmed := strings.TrimSpace(tagsJSON)
	if trimmed == "" || trimmed == "null" {
		return
	}
	var tagIDs []int64
	if err := json.Unmarshal([]byte(trimmed), &tagIDs); err != nil {
		return
	}
	for _, tagID := range tagIDs {
		dst[tagID] = append(dst[tagID], ownerID)
	}
}

func buildTagDetailResource(tag sqlc.Tag, refs tagReferences) TagDetailsResource {
	nonNil := func(s []int64) []int64 {
		if len(s) == 0 {
			return []int64{}
		}
		return slices.Clone(s)
	}
	return TagDetailsResource{
		ID:                tag.ID,
		Label:             tag.Label,
		DelayProfileIDs:   []int64{},
		ImportListIDs:     nonNil(refs.importLists[tag.ID]),
		NotificationIDs:   nonNil(refs.notifications[tag.ID]),
		ReleaseProfileIDs: []int64{},
		IndexerIDs:        nonNil(refs.indexers[tag.ID]),
		DownloadClientIDs: nonNil(refs.downloadClients[tag.ID]),
		AutoTagIDs:        []int64{},
		MovieIDs:          nonNil(refs.movies[tag.ID]),
	}
}

// --- Import List Exclusions ---

func (s *Server) handleListExclusions(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ReadQueries().ListImportExclusions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]ImportListExclusionResource, 0, len(rows))
	for _, row := range rows {
		out = append(out, exclusionToResource(row))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleListExclusionsPaged(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ReadQueries().ListImportExclusions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	items := make([]ImportListExclusionResource, 0, len(rows))
	for _, row := range rows {
		items = append(items, exclusionToResource(row))
	}

	pp := parsePagingParams(r)
	if pp.SortKey == "" {
		pp.SortKey = "id"
	}
	desc := pp.SortDirection == "descending"
	sort.Slice(items, func(i, j int) bool {
		var cmp int
		switch strings.ToLower(pp.SortKey) {
		case "movietitle":
			cmp = strings.Compare(strings.ToLower(items[i].MovieTitle), strings.ToLower(items[j].MovieTitle))
		case "movieyear":
			cmp = items[i].MovieYear - items[j].MovieYear
		case "tmdbid":
			cmp = items[i].TMDBID - items[j].TMDBID
		default:
			if items[i].ID < items[j].ID {
				cmp = -1
			} else if items[i].ID > items[j].ID {
				cmp = 1
			}
		}
		if desc {
			return cmp > 0
		}
		return cmp < 0
	})

	writeJSON(w, http.StatusOK, paginateSlice(items, pp))
}

func (s *Server) handleGetExclusion(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	row, err := s.store.ReadQueries().GetImportExclusion(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Import list exclusion not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, exclusionToResource(row))
}

func (s *Server) handleCreateExclusion(w http.ResponseWriter, r *http.Request) {
	var req ImportListExclusionResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	req.ID = 0
	if failures := validateExclusionResource(req); len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	ctx := r.Context()
	if _, err := s.store.ReadQueries().GetImportExclusionByTMDBID(ctx, int64(req.TMDBID)); err == nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "tmdbId",
			ErrorMessage:   "This exclusion has already been added.",
			AttemptedValue: req.TMDBID,
		}}, s.redactor)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	created, err := s.store.WriteQueries().CreateImportExclusion(ctx, sqlc.CreateImportExclusionParams{
		TmdbID:     int64(req.TMDBID),
		MovieTitle: strings.TrimSpace(req.MovieTitle),
		MovieYear:  int64(req.MovieYear),
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "tmdbId",
				ErrorMessage:   "This exclusion has already been added.",
				AttemptedValue: req.TMDBID,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, exclusionToResource(created))
}

func (s *Server) handleBulkCreateExclusions(w http.ResponseWriter, r *http.Request) {
	var reqs []ImportListExclusionResource
	if err := decodeJSON(r, &reqs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var failures []ValidationFailure
	for _, req := range reqs {
		failures = append(failures, validateExclusionResource(req)...)
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	ctx := r.Context()
	out := make([]ImportListExclusionResource, 0, len(reqs))
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, req := range reqs {
			existing, err := q.GetImportExclusionByTMDBID(ctx, int64(req.TMDBID))
			if err == nil {
				out = append(out, exclusionToResource(existing))
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			created, err := q.CreateImportExclusion(ctx, sqlc.CreateImportExclusionParams{
				TmdbID:     int64(req.TMDBID),
				MovieTitle: strings.TrimSpace(req.MovieTitle),
				MovieYear:  int64(req.MovieYear),
			})
			if err != nil {
				return err
			}
			out = append(out, exclusionToResource(created))
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUpdateExclusion(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var req ImportListExclusionResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if req.ID == 0 {
		req.ID = id
	} else if req.ID != id {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "id",
			ErrorMessage:   "ID in body does not match path ID",
			AttemptedValue: req.ID,
		}}, s.redactor)
		return
	}
	if failures := validateExclusionResource(req); len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	ctx := r.Context()
	if _, err := s.store.ReadQueries().GetImportExclusion(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Import list exclusion not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if existing, err := s.store.ReadQueries().GetImportExclusionByTMDBID(ctx, int64(req.TMDBID)); err == nil && existing.ID != id {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "tmdbId",
			ErrorMessage:   "This exclusion has already been added.",
			AttemptedValue: req.TMDBID,
		}}, s.redactor)
		return
	}

	updated, err := s.store.WriteQueries().UpdateImportExclusion(ctx, sqlc.UpdateImportExclusionParams{
		ID:         id,
		TmdbID:     int64(req.TMDBID),
		MovieTitle: strings.TrimSpace(req.MovieTitle),
		MovieYear:  int64(req.MovieYear),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, exclusionToResource(updated))
}

func (s *Server) handleDeleteExclusion(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetImportExclusion(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Import list exclusion not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteImportExclusion(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleBulkDeleteExclusions(w http.ResponseWriter, r *http.Request) {
	var req BulkDeleteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.IDs) == 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "ids",
			ErrorMessage: "ids must be provided",
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range req.IDs {
			if err := q.DeleteImportExclusion(ctx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func validateExclusionResource(req ImportListExclusionResource) []ValidationFailure {
	var failures []ValidationFailure
	if req.TMDBID <= 0 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "tmdbId",
			ErrorMessage:   "TMDB ID must be positive",
			AttemptedValue: req.TMDBID,
		})
	}
	if strings.TrimSpace(req.MovieTitle) == "" {
		failures = append(failures, ValidationFailure{
			PropertyName:   "movieTitle",
			ErrorMessage:   "MovieTitle is required",
			AttemptedValue: req.MovieTitle,
		})
	}
	if req.MovieYear < 0 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "movieYear",
			ErrorMessage:   "MovieYear must be non-negative",
			AttemptedValue: req.MovieYear,
		})
	}
	return failures
}

func exclusionToResource(row sqlc.ImportExclusion) ImportListExclusionResource {
	return ImportListExclusionResource{
		ID:                 row.ID,
		Fields:             []FieldResource{},
		ImplementationName: "Import List Exclusion",
		Implementation:     "ImportListExclusion",
		ConfigContract:     "ImportListExclusionSettings",
		Tags:               []int64{},
		TMDBID:             int(row.TmdbID),
		MovieTitle:         row.MovieTitle,
		MovieYear:          int(row.MovieYear),
	}
}

// --- Movie / MovieFile Helpers ---

func movieFileFromSQLC(row sqlc.MovieFile) (domain.MovieFile, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		if err := json.Unmarshal([]byte(row.QualityJson), &quality); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal quality JSON for movie_file %d: %w", row.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(row.LanguagesJson), &langs); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal languages JSON for movie_file %d: %w", row.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if row.MediaInfoJson.Valid && strings.TrimSpace(row.MediaInfoJson.String) != "" {
		var decoded domain.MediaInfo
		if err := json.Unmarshal([]byte(row.MediaInfoJson.String), &decoded); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal media_info JSON for movie_file %d: %w", row.ID, err)
		}
		mi = &decoded
	}
	addedAt, _ := parseTimeUTC(row.DateAdded)
	return domain.MovieFile{
		ID:               row.ID,
		MovieID:          row.MovieID,
		RelativePath:     row.RelativePath,
		Path:             row.Path,
		Size:             row.Size,
		DateAdded:        addedAt,
		OriginalFilePath: row.OriginalFilePath,
		SceneName:        row.SceneName,
		ReleaseGroup:     row.ReleaseGroup,
		Edition:          row.Edition,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(row.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}

func qualityModelFromResource(qm QualityModelResource) domain.QualityModel {
	q, ok := domain.QualityByID(qm.Quality.ID)
	if !ok {
		q = domain.Quality{
			ID:         qm.Quality.ID,
			Name:       qm.Quality.Name,
			Source:     domain.QualitySource(qm.Quality.Source),
			Resolution: qm.Quality.Resolution,
			Modifier:   domain.QualityModifier(qm.Quality.Modifier),
		}
	}
	rev := domain.Revision{
		Version:  qm.Revision.Version,
		Real:     qm.Revision.Real,
		IsRepack: qm.Revision.IsRepack,
	}
	return domain.NewQualityModel(q, rev)
}

func languagesFromDTO(dtos []LanguageDTO) []domain.Language {
	out := make([]domain.Language, 0, len(dtos))
	for _, dto := range dtos {
		if dto.ID == domain.LanguageAny.ID || dto.ID == domain.LanguageOriginal.ID {
			continue
		}
		if lang, ok := domain.LanguageByID(dto.ID); ok {
			out = append(out, lang)
		} else if dto.ID != 0 || dto.Name != "" {
			out = append(out, domain.Language{ID: dto.ID, Name: dto.Name})
		}
	}
	if len(out) == 0 {
		return []domain.Language{domain.LanguageUnknown}
	}
	return out
}

func parseTimeUTC(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	return t.UTC(), err
}

func parseIDQueryList(values []string) ([]int64, error) {
	var ids []int64
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			id, err := strconv.ParseInt(trimmed, 10, 64)
			if err != nil || id <= 0 {
				return nil, fmt.Errorf("invalid id %q", trimmed)
			}
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// destinationHoldsStagedFiles reports an error unless every regular file under
// staged exists under dest at the same relative path with the same size.
func destinationHoldsStagedFiles(staged, dest string) error {
	return filepath.WalkDir(staged, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(staged, path)
		if err != nil {
			return err
		}
		src, err := d.Info()
		if err != nil {
			return err
		}
		copied, err := os.Lstat(filepath.Join(dest, rel))
		if err != nil {
			return fmt.Errorf("destination is missing %q: %w", rel, err)
		}
		if !copied.Mode().IsRegular() || copied.Size() != src.Size() {
			return fmt.Errorf("destination copy of %q does not match the staged source", rel)
		}
		return nil
	})
}
