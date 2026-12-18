package v3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	saved, err := s.updateMovieWithOptionalMove(ctx, existing.Path, updated, moveFiles)
	if err != nil {
		if errors.Is(err, library.ErrMovieMoveFailed) {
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

func (s *Server) updateMovieWithOptionalMove(ctx context.Context, oldPath string, updated domain.Movie, moveFiles bool) (*domain.Movie, error) {
	return s.updateMovieWithEdit(ctx, oldPath, updated, moveFiles, nil)
}

func (s *Server) updateMovieWithEdit(ctx context.Context, oldPath string, updated domain.Movie, moveFiles bool, edit func(domain.Movie) domain.Movie) (*domain.Movie, error) {
	return s.library.UpdateMovieWithMove(ctx, updated, library.MovieUpdateOptions{
		ExpectedOldPath: &oldPath,
		Edit:            edit,
		MoveFiles:       moveFiles,
	})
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
	}
	if err := s.library.DeleteMovie(r.Context(), id, opts); errors.Is(err, library.ErrDeleteUnfinished) {
		s.writeDeleteUnfinished(w, err)
		return
	} else if err != nil {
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
	destinations := make(map[string]int64, len(req.MovieIDs))
	destinationKeys := library.NewDestinationKeys()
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

		if err := s.library.ValidateMovieUpdate(ctx, updated, moveFiles); err != nil {
			if errors.Is(err, library.ErrMovieMoveFailed) {
				// Refused before anything moved: the request, not the server.
				writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
				return
			}
			s.writeMovieMutationError(w, err, MovieResource{
				ID:               updated.ID,
				TMDBID:           updated.TMDBID,
				QualityProfileID: updated.QualityProfileID,
				RootFolderPath:   updated.RootFolderPath,
				Path:             updated.Path,
			})
			return
		}

		// Two moves to one folder pass each check alone; the second would
		// fail only after the first moved. Spellings the destination's
		// filesystem tells apart are different folders.
		if moveFiles && filepath.Clean(updated.Path) != filepath.Clean(existing.Path) {
			key := destinationKeys.Key(updated.Path)
			if other, taken := destinations[key]; taken {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("Movies %d and %d would both move to %q", other, updated.ID, updated.Path), s.redactor)
				return
			}
			destinations[key] = updated.ID
		}

		planned = append(planned, plannedEditorUpdate{
			existingPath: existing.Path,
			updated:      updated,
		})
	}

	for _, item := range planned {
		saved, err := s.updateMovieWithEdit(ctx, item.existingPath, item.updated, moveFiles, edit)
		if err != nil {
			if errors.Is(err, library.ErrMovieMoveFailed) {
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
		if moveFiles && filepath.Clean(saved.Path) != filepath.Clean(item.existingPath) {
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
	}
	var deleted []string
	var unfinished []error
	for _, movieID := range req.MovieIDs {
		err := s.library.DeleteMovie(r.Context(), movieID, opts)
		switch {
		case err == nil:
			deleted = append(deleted, fmt.Sprintf("movie %d", movieID))
		case errors.Is(err, library.ErrDeleteUnfinished):
			unfinished = append(unfinished, fmt.Errorf("movie %d: %w", movieID, err))
		case !errors.Is(err, library.ErrMovieNotFound):
			writeError(w, http.StatusInternalServerError, batchFailure(fmt.Sprintf("movie %d", movieID), err, deleted, unfinished), s.redactor)
			return
		}
	}
	if len(unfinished) > 0 {
		s.writeDeleteUnfinished(w, errors.Join(unfinished...))
		return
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
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}
	if err := s.library.DeleteMovieFile(r.Context(), id); errors.Is(err, library.ErrDeleteUnfinished) {
		s.writeDeleteUnfinished(w, err)
		return
	} else if err != nil {
		if errors.Is(err, library.ErrMovieFileNotFound) {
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
	if s.library == nil {
		writeError(w, http.StatusInternalServerError, "library service is not configured", s.redactor)
		return
	}

	ctx := r.Context()
	var deleted []string
	var unfinished []error
	for _, id := range req.MovieFileIDs {
		err := s.library.DeleteMovieFile(ctx, id)
		switch {
		case err == nil:
			deleted = append(deleted, fmt.Sprintf("movie file %d", id))
		case errors.Is(err, library.ErrDeleteUnfinished):
			unfinished = append(unfinished, fmt.Errorf("movie file %d: %w", id, err))
		case !errors.Is(err, library.ErrMovieFileNotFound):
			writeError(w, http.StatusInternalServerError, batchFailure(fmt.Sprintf("movie file %d", id), err, deleted, unfinished), s.redactor)
			return
		}
	}
	if len(unfinished) > 0 {
		s.writeDeleteUnfinished(w, errors.Join(unfinished...))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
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

// writeDeleteUnfinished answers a delete whose catalog change committed
// but whose files are not all off disk: the record is gone, so the client
// must refresh, and message says what was kept or is still pending.
func (s *Server) writeDeleteUnfinished(w http.ResponseWriter, err error) {
	msg := err.Error()
	if s.redactor != nil {
		msg = s.redactor.RedactString(msg)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"message": msg})
}

// batchFailure is the message of a batch delete that stopped at item with
// err, naming the earlier items it deleted and those it removed from the
// catalog without finishing on disk.
func batchFailure(item string, err error, deleted []string, unfinished []error) string {
	msg := fmt.Sprintf("%s: %v", item, err)
	if len(deleted) > 0 {
		msg += "; deleted before it: " + strings.Join(deleted, ", ")
	}
	if len(unfinished) > 0 {
		msg += "; deleted from the catalog before it, but not yet from disk: " + errors.Join(unfinished...).Error()
	}
	return msg
}
