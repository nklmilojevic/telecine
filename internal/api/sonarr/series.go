package sonarr

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/metadata"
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

func (s *Server) registerSeriesRoutes() {
	s.mux.HandleFunc("GET /api/v3/series", s.handleListSeries)
	s.mux.HandleFunc("POST /api/v3/series", s.handleAddSeries)
	s.mux.HandleFunc("GET /api/v3/series/lookup", s.handleSeriesLookup)
	s.mux.HandleFunc("GET /api/v3/series/{id}", s.handleGetSeries)
	s.mux.HandleFunc("PUT /api/v3/series/{id}", s.handleUpdateSeries)
	s.mux.HandleFunc("DELETE /api/v3/series/{id}", s.handleDeleteSeries)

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

	s.mux.HandleFunc("GET /api/v3/importlistexclusion", s.handleListImportExclusions)
	s.mux.HandleFunc("POST /api/v3/importlistexclusion", s.handleCreateImportExclusion)
	s.mux.HandleFunc("GET /api/v3/importlistexclusion/{id}", s.handleGetImportExclusion)
	s.mux.HandleFunc("PUT /api/v3/importlistexclusion/{id}", s.handleUpdateImportExclusion)
	s.mux.HandleFunc("DELETE /api/v3/importlistexclusion/{id}", s.handleDeleteImportExclusion)
}

func (s *Server) hydrateSeriesResource(ctx context.Context, ser domain.Series, profiles map[int64]domain.QualityProfile, now time.Time) (SeriesResource, error) {
	profName := ""
	if p, ok := profiles[ser.QualityProfileID]; ok {
		profName = p.Name
	}
	statsBySeries, err := s.loadSeriesStats(ctx, &ser.ID, now)
	if err != nil {
		return SeriesResource{}, err
	}
	return seriesToResourceFromStats(ser, profName, statsBySeries[ser.ID]), nil
}

func (s *Server) handleListSeries(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	profiles, err := s.loadQualityProfilesMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	now := s.nowFn().UTC()

	if rawTVDB := strings.TrimSpace(r.URL.Query().Get("tvdbId")); rawTVDB != "" {
		tvdbID, perr := strconv.Atoi(rawTVDB)
		if perr != nil || tvdbID <= 0 {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "tvdbId",
				ErrorMessage:   "Invalid tvdbId",
				AttemptedValue: rawTVDB,
			}}, s.redactor)
			return
		}
		ser, gerr := s.series.GetByTVDBID(ctx, tvdbID)
		if gerr != nil {
			if errors.Is(gerr, library.ErrSeriesNotFound) {
				writeJSON(w, http.StatusOK, []SeriesResource{})
				return
			}
			writeError(w, http.StatusInternalServerError, gerr.Error(), s.redactor)
			return
		}
		res, herr := s.hydrateSeriesResource(ctx, *ser, profiles, now)
		if herr != nil {
			writeError(w, http.StatusInternalServerError, herr.Error(), s.redactor)
			return
		}
		writeJSON(w, http.StatusOK, []SeriesResource{res})
		return
	}

	all, err := s.series.List(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if len(all) == 0 {
		writeJSON(w, http.StatusOK, []SeriesResource{})
		return
	}
	statsBySeries, err := s.loadSeriesStats(ctx, nil, now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]SeriesResource, 0, len(all))
	for _, ser := range all {
		profName := ""
		if p, ok := profiles[ser.QualityProfileID]; ok {
			profName = p.Name
		}
		out = append(out, seriesToResourceFromStats(ser, profName, statsBySeries[ser.ID]))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) loadSeriesStats(ctx context.Context, filterSeriesID *int64, now time.Time) (map[int64]*seriesStatsAccumulator, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}

	accBySeries := make(map[int64]*seriesStatsAccumulator)
	getAcc := func(seriesID int64) *seriesStatsAccumulator {
		acc, ok := accBySeries[seriesID]
		if !ok {
			acc = &seriesStatsAccumulator{}
			accBySeries[seriesID] = acc
		}
		return acc
	}

	err := s.series.ListBulkStats(
		ctx,
		filterSeriesID,
		func(ep library.EpisodeStatRow) {
			getAcc(ep.SeriesID).addEpisode(ep.SeasonNumber, ep.Monitored, ep.AirDateUTC, ep.HasFile, now)
		},
		func(f library.EpisodeFileStatRow) {
			getAcc(f.SeriesID).addFile(f.SeasonNumber, f.Size, f.ReleaseGroup)
		},
	)
	if err != nil {
		return nil, err
	}

	return accBySeries, nil
}

func (s *Server) handleGetSeries(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	ser, err := s.series.Get(ctx, id)
	if err != nil {
		if errors.Is(err, library.ErrSeriesNotFound) {
			writeError(w, http.StatusNotFound, "Series not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	profiles, err := s.loadQualityProfilesMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	res, err := s.hydrateSeriesResource(ctx, *ser, profiles, s.nowFn().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAddSeries(w http.ResponseWriter, r *http.Request) {
	var res SeriesResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	rootFolder := strings.TrimSpace(res.RootFolderPath)
	seriesPath := strings.TrimSpace(res.Path)
	if rootFolder == "" && seriesPath != "" {
		rootFolder = filepath.Dir(filepath.Clean(seriesPath))
	}

	var failures []ValidationFailure
	if res.TVDBID <= 0 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "tvdbId",
			ErrorMessage:   "TVDB ID must be positive",
			AttemptedValue: res.TVDBID,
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
	serType := domain.SeriesType(strings.ToLower(strings.TrimSpace(res.SeriesType)))
	if serType != "" && !serType.Valid() {
		failures = append(failures, ValidationFailure{
			PropertyName:   "seriesType",
			ErrorMessage:   fmt.Sprintf("Invalid seriesType %q", res.SeriesType),
			AttemptedValue: res.SeriesType,
		})
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	ctx := r.Context()
	if _, err := s.store.ReadQueries().GetQualityProfile(ctx, res.QualityProfileID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "qualityProfileId",
				ErrorMessage:   "Quality profile does not exist",
				AttemptedValue: res.QualityProfileID,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	monitorOpt := ""
	searchMissing := false
	searchCutoff := false
	if res.AddOptions != nil {
		monitorOpt = strings.TrimSpace(res.AddOptions.Monitor)
		searchMissing = res.AddOptions.SearchForMissingEpisodes
		searchCutoff = res.AddOptions.SearchForCutoffUnmetEpisodes
	}

	seasons := make([]domain.Season, 0, len(res.Seasons))
	for _, sr := range res.Seasons {
		seasons = append(seasons, domain.Season{
			SeasonNumber: sr.SeasonNumber,
			Monitored:    sr.Monitored,
		})
	}

	created, err := s.series.Add(ctx, library.AddSeriesRequest{
		TVDBID:                       res.TVDBID,
		Title:                        res.Title,
		QualityProfileID:             res.QualityProfileID,
		RootFolderPath:               rootFolder,
		Path:                         seriesPath,
		SeriesType:                   serType,
		Monitored:                    res.Monitored,
		SeasonFolder:                 res.SeasonFolder,
		UseSceneNumbering:            res.UseSceneNumbering,
		MonitorOption:                monitorOpt,
		Seasons:                      seasons,
		Tags:                         res.Tags,
		SearchForMissingEpisodes:     searchMissing,
		SearchForCutoffUnmetEpisodes: searchCutoff,
	})
	if err != nil {
		switch {
		case errors.Is(err, library.ErrAlreadyExists):
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "tvdbId",
				ErrorMessage:   "This series has already been added",
				AttemptedValue: res.TVDBID,
			}}, s.redactor)
		case errors.Is(err, metadata.ErrNotFound):
			writeError(w, http.StatusNotFound, "Series not found in metadata provider", s.redactor)
		default:
			writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		}
		return
	}

	if (searchMissing || searchCutoff) && s.executor != nil {
		_, _ = s.executor.EnqueueCommand(ctx, "SeriesSearch", map[string]any{
			"seriesId": created.ID,
		})
	}

	profiles, err := s.loadQualityProfilesMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out, err := s.hydrateSeriesResource(ctx, *created, profiles, s.nowFn().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleUpdateSeries(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var res SeriesResource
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
	if res.QualityProfileID > 0 {
		if _, err := s.store.ReadQueries().GetQualityProfile(ctx, res.QualityProfileID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
					PropertyName:   "qualityProfileId",
					ErrorMessage:   "Quality profile does not exist",
					AttemptedValue: res.QualityProfileID,
				}}, s.redactor)
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}

	seasons := make([]domain.Season, 0, len(res.Seasons))
	for _, sr := range res.Seasons {
		seasons = append(seasons, domain.Season{
			SeasonNumber: sr.SeasonNumber,
			Monitored:    sr.Monitored,
		})
	}

	updated, err := s.series.Update(ctx, domain.Series{
		ID:                id,
		Title:             res.Title,
		QualityProfileID:  res.QualityProfileID,
		SeriesType:        domain.SeriesType(strings.ToLower(strings.TrimSpace(res.SeriesType))),
		Monitored:         res.Monitored,
		SeasonFolder:      res.SeasonFolder,
		UseSceneNumbering: res.UseSceneNumbering,
		Path:              res.Path,
		RootFolderPath:    res.RootFolderPath,
		Tags:              res.Tags,
		Seasons:           seasons,
	})
	if err != nil {
		if errors.Is(err, library.ErrSeriesNotFound) {
			writeError(w, http.StatusNotFound, "Series not found", s.redactor)
			return
		}
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	profiles, err := s.loadQualityProfilesMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out, err := s.hydrateSeriesResource(ctx, *updated, profiles, s.nowFn().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, out)
}

func (s *Server) handleDeleteSeries(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	deleteFiles := parseBoolQuery(r, "deleteFiles", false)
	addExclusion := parseBoolQuery(r, "addImportListExclusion", false)

	ctx := r.Context()
	var existing *domain.Series
	if addExclusion {
		ser, gerr := s.series.Get(ctx, id)
		if gerr != nil {
			if errors.Is(gerr, library.ErrSeriesNotFound) {
				writeError(w, http.StatusNotFound, "Series not found", s.redactor)
				return
			}
			writeError(w, http.StatusInternalServerError, gerr.Error(), s.redactor)
			return
		}
		existing = ser
	}

	if err := s.series.Delete(ctx, id, deleteFiles); err != nil {
		if errors.Is(err, library.ErrSeriesNotFound) {
			writeError(w, http.StatusNotFound, "Series not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	if addExclusion && existing != nil && existing.TVDBID > 0 {
		if _, gerr := s.store.ReadQueries().GetSeriesImportExclusionByTVDBID(ctx, int64(existing.TVDBID)); errors.Is(gerr, sql.ErrNoRows) {
			_, _ = s.store.WriteQueries().CreateSeriesImportExclusion(ctx, sqlc.CreateSeriesImportExclusionParams{
				TvdbID: int64(existing.TVDBID),
				Title:  existing.Title,
			})
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleSeriesLookup(w http.ResponseWriter, r *http.Request) {
	term := strings.TrimSpace(r.URL.Query().Get("term"))
	if term == "" {
		writeJSON(w, http.StatusOK, []SeriesResource{})
		return
	}
	ctx := r.Context()
	results, err := s.series.Lookup(ctx, term)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error(), s.redactor)
		return
	}
	now := s.nowFn().UTC()
	out := make([]SeriesResource, 0, len(results))
	for _, ser := range results {
		out = append(out, seriesToResource(ser, "", nil, nil, now))
	}
	writeJSON(w, http.StatusOK, out)
}

// --- Root Folders (media_type = 'series') ---

func (s *Server) handleListRootFolders(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.store.ReadQueries().ListRootFoldersByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	seriesPaths, err := s.loadSeriesPathSet(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]RootFolderResource, 0, len(rows))
	for _, row := range rows {
		out = append(out, inspectRootFolder(row.ID, row.Path, seriesPaths))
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
	if !strings.EqualFold(row.MediaType, string(domain.MediaTypeSeries)) {
		writeError(w, http.StatusNotFound, "Root folder not found", s.redactor)
		return
	}
	seriesPaths, err := s.loadSeriesPathSet(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, inspectRootFolder(row.ID, row.Path, seriesPaths))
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

	seriesPaths, err := s.loadSeriesPathSet(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	inspected := inspectRootFolder(0, cleanPath, seriesPaths)
	var freeNull, totalNull sql.NullInt64
	if inspected.FreeSpace != nil {
		freeNull = sql.NullInt64{Int64: *inspected.FreeSpace, Valid: true}
	}
	if totalSpace, ok := statTotalSpace(cleanPath); ok {
		totalNull = sql.NullInt64{Int64: totalSpace, Valid: true}
		inspected.TotalSpace = &totalSpace
	}

	nowStr := formatTimeUTC(s.nowFn())
	created, err := s.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       cleanPath,
		Accessible: boolToInt64(inspected.Accessible),
		FreeSpace:  freeNull,
		TotalSpace: totalNull,
		MediaType:  string(domain.MediaTypeSeries),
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
	row, err := s.store.ReadQueries().GetRootFolder(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Root folder not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if !strings.EqualFold(row.MediaType, string(domain.MediaTypeSeries)) {
		writeError(w, http.StatusNotFound, "Root folder not found", s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteRootFolder(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) loadSeriesPathSet(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.store.ReadQueries().ListSeries(ctx)
	if err != nil {
		return nil, fmt.Errorf("list series for root folder check: %w", err)
	}
	paths := make(map[string]struct{}, len(rows))
	for _, ser := range rows {
		if p := strings.TrimSpace(ser.Path); p != "" {
			paths[filepath.Clean(p)] = struct{}{}
		}
	}
	return paths, nil
}

func inspectRootFolder(id int64, path string, seriesPaths map[string]struct{}) RootFolderResource {
	cleanPath := filepath.Clean(path)
	unmapped := []UnmappedFolderResource{}

	info, err := os.Stat(cleanPath)
	accessible := err == nil && info.IsDir()
	var freeSpace, totalSpace *int64

	if accessible {
		var st syscall.Statfs_t
		if serr := syscall.Statfs(cleanPath, &st); serr == nil && st.Bsize > 0 {
			bsize := uint64(st.Bsize)
			free := int64(min(st.Bavail, uint64(math.MaxInt64)/bsize) * bsize)
			tot := int64(min(st.Blocks, uint64(math.MaxInt64)/bsize) * bsize)
			freeSpace = &free
			totalSpace = &tot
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
				if _, mapped := seriesPaths[filepath.Clean(full)]; mapped {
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
		TotalSpace:      totalSpace,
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

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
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
	series          map[int64][]int64
	indexers        map[int64][]int64
	downloadClients map[int64][]int64
	notifications   map[int64][]int64
}

func (s *Server) loadTagReferences(ctx context.Context) (tagReferences, error) {
	q := s.store.ReadQueries()
	refs := tagReferences{
		series:          make(map[int64][]int64),
		indexers:        make(map[int64][]int64),
		downloadClients: make(map[int64][]int64),
		notifications:   make(map[int64][]int64),
	}

	seriesTags, err := q.ListAllSeriesTags(ctx)
	if err != nil {
		return refs, fmt.Errorf("list series tags: %w", err)
	}
	for _, st := range seriesTags {
		refs.series[st.TagID] = append(refs.series[st.TagID], st.SeriesID)
	}

	indexers, err := q.ListIndexers(ctx)
	if err != nil {
		return refs, fmt.Errorf("list indexers: %w", err)
	}
	for _, item := range indexers {
		appendTagRefs(refs.indexers, item.ID, item.TagsJson)
	}

	clients, err := q.ListDownloadClients(ctx)
	if err != nil {
		return refs, fmt.Errorf("list download clients: %w", err)
	}
	for _, item := range clients {
		appendTagRefs(refs.downloadClients, item.ID, item.TagsJson)
	}

	notifs, err := q.ListNotifications(ctx)
	if err != nil {
		return refs, fmt.Errorf("list notifications: %w", err)
	}
	for _, item := range notifs {
		appendTagRefs(refs.notifications, item.ID, item.TagsJson)
	}

	return refs, nil
}

func appendTagRefs(dst map[int64][]int64, ownerID int64, tagsJSON string) {
	tags, err := decodeTagSlice(tagsJSON)
	if err != nil {
		return
	}
	for _, tid := range tags {
		dst[tid] = append(dst[tid], ownerID)
	}
}

func buildTagDetailResource(tag sqlc.Tag, refs tagReferences) TagDetailsResource {
	nonNil := func(s []int64) []int64 {
		if s == nil {
			return []int64{}
		}
		return s
	}
	return TagDetailsResource{
		ID:                        tag.ID,
		Label:                     tag.Label,
		DelayProfileIDs:           []int64{},
		ImportListIDs:             []int64{},
		NotificationIDs:           nonNil(refs.notifications[tag.ID]),
		RestrictionIDs:            []int64{},
		ExcludedReleaseProfileIDs: []int64{},
		IndexerIDs:                nonNil(refs.indexers[tag.ID]),
		DownloadClientIDs:         nonNil(refs.downloadClients[tag.ID]),
		AutoTagIDs:                []int64{},
		SeriesIDs:                 nonNil(refs.series[tag.ID]),
	}
}

// --- Series Import List Exclusions ---

func (s *Server) handleListImportExclusions(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ReadQueries().ListSeriesImportExclusions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]ImportListExclusionResource, 0, len(rows))
	for _, row := range rows {
		out = append(out, ImportListExclusionResource{
			ID:     row.ID,
			TVDBID: int(row.TvdbID),
			Title:  row.Title,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetImportExclusion(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	row, err := s.store.ReadQueries().GetSeriesImportExclusion(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Import exclusion not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, ImportListExclusionResource{
		ID:     row.ID,
		TVDBID: int(row.TvdbID),
		Title:  row.Title,
	})
}

func (s *Server) handleCreateImportExclusion(w http.ResponseWriter, r *http.Request) {
	var req ImportListExclusionResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if req.TVDBID <= 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "tvdbId",
			ErrorMessage:   "tvdbId must be positive",
			AttemptedValue: req.TVDBID,
		}}, s.redactor)
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "title",
			ErrorMessage:   "title is required",
			AttemptedValue: req.Title,
		}}, s.redactor)
		return
	}

	ctx := r.Context()
	if existing, err := s.store.ReadQueries().GetSeriesImportExclusionByTVDBID(ctx, int64(req.TVDBID)); err == nil {
		writeJSON(w, http.StatusCreated, ImportListExclusionResource{
			ID:     existing.ID,
			TVDBID: int(existing.TvdbID),
			Title:  existing.Title,
		})
		return
	}

	created, err := s.store.WriteQueries().CreateSeriesImportExclusion(ctx, sqlc.CreateSeriesImportExclusionParams{
		TvdbID: int64(req.TVDBID),
		Title:  title,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, ImportListExclusionResource{
		ID:     created.ID,
		TVDBID: int(created.TvdbID),
		Title:  created.Title,
	})
}

func (s *Server) handleUpdateImportExclusion(w http.ResponseWriter, r *http.Request) {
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
	if req.TVDBID <= 0 || strings.TrimSpace(req.Title) == "" {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "tvdbId",
			ErrorMessage: "tvdbId and title are required",
		}}, s.redactor)
		return
	}
	ctx := r.Context()
	updated, err := s.store.WriteQueries().UpdateSeriesImportExclusion(ctx, sqlc.UpdateSeriesImportExclusionParams{
		TvdbID: int64(req.TVDBID),
		Title:  strings.TrimSpace(req.Title),
		ID:     id,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Import exclusion not found", s.redactor)
			return
		}
		if isUniqueConstraintError(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "tvdbId",
				ErrorMessage:   "Import exclusion already exists for this TVDB ID",
				AttemptedValue: req.TVDBID,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, ImportListExclusionResource{
		ID:     updated.ID,
		TVDBID: int(updated.TvdbID),
		Title:  updated.Title,
	})
}

func (s *Server) handleDeleteImportExclusion(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetSeriesImportExclusion(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Import exclusion not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteSeriesImportExclusion(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}
