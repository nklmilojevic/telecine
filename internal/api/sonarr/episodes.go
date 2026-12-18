package sonarr

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func (s *Server) registerEpisodeRoutes() {
	s.mux.HandleFunc("GET /api/v3/episode", s.handleListEpisodes)
	s.mux.HandleFunc("PUT /api/v3/episode/monitor", s.handleMonitorEpisodes)
	s.mux.HandleFunc("GET /api/v3/episode/{id}", s.handleGetEpisode)
	s.mux.HandleFunc("PUT /api/v3/episode/{id}", s.handleUpdateEpisode)

	s.mux.HandleFunc("GET /api/v3/episodefile", s.handleListEpisodeFiles)
	s.mux.HandleFunc("GET /api/v3/episodefile/{id}", s.handleGetEpisodeFile)
	s.mux.HandleFunc("PUT /api/v3/episodefile/{id}", s.handleUpdateEpisodeFile)
	s.mux.HandleFunc("DELETE /api/v3/episodefile/{id}", s.handleDeleteEpisodeFile)

	s.mux.HandleFunc("GET /api/v3/calendar", s.handleCalendar)
	s.mux.HandleFunc("GET /api/v3/wanted/missing", s.handleWantedMissing)
	s.mux.HandleFunc("GET /api/v3/wanted/cutoff", s.handleWantedCutoff)
}

type episodeHydrationState struct {
	seriesByID map[int64]domain.Series
	profiles   map[int64]domain.QualityProfile
	cfs        []domain.CustomFormat
	filesByID  map[int64]domain.EpisodeFile
	epCounts   map[int64]int
	now        time.Time
}

func (s *Server) loadEpisodeHydrationState(ctx context.Context, includeSeries bool, includeFiles bool, fileIDs []int64) (episodeHydrationState, error) {
	st := episodeHydrationState{
		seriesByID: make(map[int64]domain.Series),
		profiles:   make(map[int64]domain.QualityProfile),
		filesByID:  make(map[int64]domain.EpisodeFile),
		epCounts:   make(map[int64]int),
		now:        s.nowFn().UTC(),
	}
	if includeSeries || includeFiles {
		allSeries, err := s.series.List(ctx)
		if err != nil {
			return st, err
		}
		for _, ser := range allSeries {
			st.seriesByID[ser.ID] = ser
		}
	}
	if includeFiles {
		profiles, err := s.loadQualityProfilesMap(ctx)
		if err != nil {
			return st, err
		}
		st.profiles = profiles
		cfs, err := s.loadCustomFormatsList(ctx)
		if err != nil {
			return st, err
		}
		st.cfs = cfs

		efRows, err := s.store.ReadQueries().ListEpisodeFiles(ctx)
		if err != nil {
			return st, fmt.Errorf("list episode files: %w", err)
		}
		for _, row := range efRows {
			ef, cerr := episodeFileFromSQLCRow(row)
			if cerr != nil {
				return st, cerr
			}
			st.filesByID[ef.ID] = ef
		}

		counts, err := s.loadEpisodeFileCounts(ctx, fileIDs)
		if err != nil {
			return st, err
		}
		st.epCounts = counts
	}
	return st, nil
}

// loadEpisodeFileCounts counts linked episodes per episode_file_id.
// A nil fileIDs slice runs a whole-library aggregate; a non-nil slice restricts the query to those IDs.
func (s *Server) loadEpisodeFileCounts(ctx context.Context, fileIDs []int64) (map[int64]int, error) {
	counts := make(map[int64]int)
	if fileIDs == nil {
		rows, err := s.store.ReadQueries().CountEpisodesByFile(ctx)
		if err != nil {
			return nil, fmt.Errorf("count episodes by file: %w", err)
		}
		for _, row := range rows {
			counts[row.EpisodeFileID.Int64] = int(row.EpisodeCount)
		}
		return counts, nil
	}

	unique := make([]sql.NullInt64, 0, len(fileIDs))
	seen := make(map[int64]struct{}, len(fileIDs))
	for _, id := range fileIDs {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, sql.NullInt64{Int64: id, Valid: true})
	}
	if len(unique) == 0 {
		return counts, nil
	}

	const batchSize = 500
	for start := 0; start < len(unique); start += batchSize {
		end := min(start+batchSize, len(unique))
		rows, err := s.store.ReadQueries().CountEpisodesByFileIDs(ctx, unique[start:end])
		if err != nil {
			return nil, fmt.Errorf("count episodes by file batch: %w", err)
		}
		for _, row := range rows {
			counts[row.EpisodeFileID.Int64] = int(row.EpisodeCount)
		}
	}
	return counts, nil
}

func episodeFileIDsFromEpisodes(eps []domain.Episode) []int64 {
	ids := make([]int64, 0, len(eps))
	for _, ep := range eps {
		if ep.HasFile() {
			ids = append(ids, *ep.EpisodeFileID)
		}
	}
	return ids
}

func episodeFileIDsFromFiles(files []domain.EpisodeFile) []int64 {
	ids := make([]int64, 0, len(files))
	for _, ef := range files {
		ids = append(ids, ef.ID)
	}
	return ids
}

func (st episodeHydrationState) hydrateEpisodeFile(ef domain.EpisodeFile) EpisodeFileResource {
	ser := st.seriesByID[ef.SeriesID]
	var matched []domain.CustomFormat
	var score int
	var cutoffNotMet bool
	if qp, ok := st.profiles[ser.QualityProfileID]; ok {
		if len(st.cfs) > 0 {
			input := newInputFromEpisodeFile(ser, ef)
			if calc, err := customformat.Calculate(st.cfs, input); err == nil {
				matched = calc
				score = customformat.Score(qp, calc)
			}
		}
		cutoffNotMet = decision.CutoffNotMet(qp, ef.Quality, matched, nil)
	}
	epCount := st.epCounts[ef.ID]
	if epCount <= 0 {
		epCount = 1
	}
	return episodeFileToResource(ef, matched, score, cutoffNotMet, epCount)
}

func (s *Server) hydrateEpisode(ep domain.Episode, st episodeHydrationState, includeSeries, includeEpisodeFile bool) EpisodeResource {
	var efRes *EpisodeFileResource
	if includeEpisodeFile && ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
		if ef, ok := st.filesByID[*ep.EpisodeFileID]; ok {
			converted := st.hydrateEpisodeFile(ef)
			efRes = &converted
		}
	}
	var serRes *SeriesResource
	if includeSeries {
		if ser, ok := st.seriesByID[ep.SeriesID]; ok {
			profName := ""
			if qp, pOk := st.profiles[ser.QualityProfileID]; pOk {
				profName = qp.Name
			}
			sr := seriesToResource(ser, profName, nil, nil, st.now)
			serRes = &sr
		}
	}
	return episodeToResource(ep, efRes, serRes)
}

func (s *Server) handleListEpisodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	includeSeries := parseBoolQuery(r, "includeSeries", false)
	includeEpisodeFile := parseBoolQuery(r, "includeEpisodeFile", false)

	var eps []domain.Episode
	epIDs := parseInt64SliceQuery(r, "episodeIds")
	rawSeriesID := strings.TrimSpace(q.Get("seriesId"))
	rawEpisodeFileID := strings.TrimSpace(q.Get("episodeFileId"))

	switch {
	case rawSeriesID != "":
		seriesID, err := strconv.ParseInt(rawSeriesID, 10, 64)
		if err != nil || seriesID <= 0 {
			writeError(w, http.StatusBadRequest, "invalid seriesId", s.redactor)
			return
		}
		var seasonPtr *int
		if rawSeason := strings.TrimSpace(q.Get("seasonNumber")); rawSeason != "" {
			sn, serr := strconv.Atoi(rawSeason)
			if serr != nil || sn < 0 {
				writeError(w, http.StatusBadRequest, "invalid seasonNumber", s.redactor)
				return
			}
			seasonPtr = &sn
		}
		list, err := s.series.ListEpisodes(ctx, seriesID, seasonPtr)
		if err != nil {
			if errors.Is(err, library.ErrSeriesNotFound) {
				writeError(w, http.StatusNotFound, "Series not found", s.redactor)
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		eps = list
	case rawEpisodeFileID != "":
		efID, err := strconv.ParseInt(rawEpisodeFileID, 10, 64)
		if err != nil || efID <= 0 {
			writeError(w, http.StatusBadRequest, "invalid episodeFileId", s.redactor)
			return
		}
		rows, err := s.store.ReadQueries().ListEpisodesByEpisodeFile(ctx, sql.NullInt64{Int64: efID, Valid: true})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		for _, row := range rows {
			eps = append(eps, episodeFromSQLCRow(row))
		}
	case len(epIDs) > 0:
		for _, id := range epIDs {
			ep, err := s.series.GetEpisode(ctx, id)
			if err == nil {
				eps = append(eps, *ep)
			}
		}
	default:
		writeError(w, http.StatusBadRequest, "seriesId, episodeFileId, or episodeIds is required", s.redactor)
		return
	}

	if len(epIDs) > 0 && rawSeriesID != "" {
		want := make(map[int64]struct{}, len(epIDs))
		for _, id := range epIDs {
			want[id] = struct{}{}
		}
		filtered := make([]domain.Episode, 0, len(eps))
		for _, ep := range eps {
			if _, ok := want[ep.ID]; ok {
				filtered = append(filtered, ep)
			}
		}
		eps = filtered
	}

	var epFileIDs []int64
	if includeEpisodeFile {
		epFileIDs = episodeFileIDsFromEpisodes(eps)
	}
	st, err := s.loadEpisodeHydrationState(ctx, includeSeries, includeEpisodeFile, epFileIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]EpisodeResource, 0, len(eps))
	for _, ep := range eps {
		out = append(out, s.hydrateEpisode(ep, st, includeSeries, includeEpisodeFile))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetEpisode(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	ep, err := s.series.GetEpisode(ctx, id)
	if err != nil {
		if errors.Is(err, library.ErrEpisodeNotFound) {
			writeError(w, http.StatusNotFound, "Episode not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	var epFileIDs []int64
	if ep.HasFile() {
		epFileIDs = []int64{*ep.EpisodeFileID}
	}
	st, err := s.loadEpisodeHydrationState(ctx, true, ep.HasFile(), epFileIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, s.hydrateEpisode(*ep, st, true, ep.HasFile()))
}

func (s *Server) handleUpdateEpisode(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var req EpisodeResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	if _, err := s.series.GetEpisode(ctx, id); err != nil {
		if errors.Is(err, library.ErrEpisodeNotFound) {
			writeError(w, http.StatusNotFound, "Episode not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.series.SetEpisodesMonitored(ctx, []int64{id}, req.Monitored); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	updated, err := s.series.GetEpisode(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	var updatedFileIDs []int64
	if updated.HasFile() {
		updatedFileIDs = []int64{*updated.EpisodeFileID}
	}
	st, err := s.loadEpisodeHydrationState(ctx, false, updated.HasFile(), updatedFileIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, s.hydrateEpisode(*updated, st, false, updated.HasFile()))
}

func (s *Server) handleMonitorEpisodes(w http.ResponseWriter, r *http.Request) {
	var req EpisodesMonitoredResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.EpisodeIDs) == 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "episodeIds",
			ErrorMessage: "episodeIds must not be empty",
		}}, s.redactor)
		return
	}
	ctx := r.Context()
	if err := s.series.SetEpisodesMonitored(ctx, req.EpisodeIDs, req.Monitored); err != nil {
		if errors.Is(err, library.ErrEpisodeNotFound) {
			writeError(w, http.StatusNotFound, "Episode not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	st, err := s.loadEpisodeHydrationState(ctx, false, false, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]EpisodeResource, 0, len(req.EpisodeIDs))
	for _, id := range req.EpisodeIDs {
		if ep, err := s.series.GetEpisode(ctx, id); err == nil {
			out = append(out, s.hydrateEpisode(*ep, st, false, false))
		}
	}
	writeJSON(w, http.StatusAccepted, out)
}

func (s *Server) handleListEpisodeFiles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	rawSeriesID := strings.TrimSpace(q.Get("seriesId"))
	efIDs := parseInt64SliceQuery(r, "episodeFileIds")

	var files []domain.EpisodeFile
	switch {
	case rawSeriesID != "":
		seriesID, err := strconv.ParseInt(rawSeriesID, 10, 64)
		if err != nil || seriesID <= 0 {
			writeError(w, http.StatusBadRequest, "invalid seriesId", s.redactor)
			return
		}
		list, err := s.series.ListEpisodeFiles(ctx, seriesID)
		if err != nil {
			if errors.Is(err, library.ErrSeriesNotFound) {
				writeError(w, http.StatusNotFound, "Series not found", s.redactor)
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		files = list
	case len(efIDs) > 0:
		for _, id := range efIDs {
			row, err := s.store.ReadQueries().GetEpisodeFile(ctx, id)
			if err == nil {
				if ef, cerr := episodeFileFromSQLCRow(row); cerr == nil {
					files = append(files, ef)
				}
			}
		}
	default:
		rows, err := s.store.ReadQueries().ListEpisodeFiles(ctx)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		for _, row := range rows {
			ef, cerr := episodeFileFromSQLCRow(row)
			if cerr != nil {
				writeError(w, http.StatusInternalServerError, cerr.Error(), s.redactor)
				return
			}
			files = append(files, ef)
		}
	}

	var countScope []int64
	if rawSeriesID != "" || len(efIDs) > 0 {
		countScope = episodeFileIDsFromFiles(files)
	}
	st, err := s.loadEpisodeHydrationState(ctx, true, true, countScope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]EpisodeFileResource, 0, len(files))
	for _, ef := range files {
		out = append(out, st.hydrateEpisodeFile(ef))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetEpisodeFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	row, err := s.store.ReadQueries().GetEpisodeFile(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Episode file not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	ef, err := episodeFileFromSQLCRow(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	st, err := s.loadEpisodeHydrationState(ctx, true, true, []int64{ef.ID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, st.hydrateEpisodeFile(ef))
}

func (s *Server) handleUpdateEpisodeFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var req EpisodeFileResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	ctx := r.Context()
	row, err := s.store.ReadQueries().GetEpisodeFile(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Episode file not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	ef, err := episodeFileFromSQLCRow(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	if req.Quality != nil {
		ef.Quality = qualityModelFromResource(*req.Quality)
	}
	if req.Languages != nil {
		ef.Languages = languagesFromDTO(req.Languages)
	}
	if req.IndexerFlags != nil {
		ef.IndexerFlags = domain.IndexerFlag(*req.IndexerFlags)
	}
	if req.ReleaseGroup != "" {
		ef.ReleaseGroup = req.ReleaseGroup
	}
	if req.SceneName != "" {
		ef.SceneName = req.SceneName
	}

	qBytes, err := json.Marshal(ef.Quality)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	langs := ef.Languages
	if langs == nil {
		langs = []domain.Language{}
	}
	lBytes, err := json.Marshal(langs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	var miNull sql.NullString
	if ef.MediaInfo != nil {
		miBytes, merr := json.Marshal(ef.MediaInfo)
		if merr == nil {
			miNull = sql.NullString{String: string(miBytes), Valid: true}
		}
	}

	saved, err := s.store.WriteQueries().UpdateEpisodeFile(ctx, sqlc.UpdateEpisodeFileParams{
		ID:               ef.ID,
		SeasonNumber:     int64(ef.SeasonNumber),
		RelativePath:     ef.RelativePath,
		Path:             ef.Path,
		Size:             ef.Size,
		OriginalFilePath: ef.OriginalFilePath,
		SceneName:        ef.SceneName,
		ReleaseGroup:     ef.ReleaseGroup,
		QualityJson:      string(qBytes),
		LanguagesJson:    string(lBytes),
		IndexerFlags:     int64(ef.IndexerFlags),
		MediaInfoJson:    miNull,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	updatedEF, err := episodeFileFromSQLCRow(saved)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	st, err := s.loadEpisodeHydrationState(ctx, true, true, []int64{updatedEF.ID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, st.hydrateEpisodeFile(updatedEF))
}

func (s *Server) handleDeleteEpisodeFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if err := s.series.DeleteEpisodeFile(r.Context(), id, true); errors.Is(err, library.ErrDeleteUnfinished) {
		s.writeDeleteUnfinished(w, err)
		return
	} else if err != nil {
		if errors.Is(err, library.ErrEpisodeFileNotFound) {
			writeError(w, http.StatusNotFound, "Episode file not found", s.redactor)
			return
		}
		if errors.Is(err, library.ErrEpisodeFileBusy) {
			writeError(w, http.StatusConflict, err.Error(), s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleCalendar(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.nowFn().UTC()
	start := now.Add(-24 * time.Hour)
	end := now.Add(7 * 24 * time.Hour)

	if rawStart := strings.TrimSpace(r.URL.Query().Get("start")); rawStart != "" {
		parsed, err := parseFlexibleTime(rawStart)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid start timestamp", s.redactor)
			return
		}
		start = parsed
	}
	if rawEnd := strings.TrimSpace(r.URL.Query().Get("end")); rawEnd != "" {
		parsed, err := parseFlexibleTime(rawEnd)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid end timestamp", s.redactor)
			return
		}
		end = parsed
	}

	unmonitored := parseBoolQuery(r, "unmonitored", false)
	includeSeries := parseBoolQuery(r, "includeSeries", true)
	includeEpisodeFile := parseBoolQuery(r, "includeEpisodeFile", false)

	calEps, err := s.series.Calendar(ctx, start, end, unmonitored)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var calFileIDs []int64
	if includeEpisodeFile {
		calFileIDs = make([]int64, 0, len(calEps))
		for _, ce := range calEps {
			if ce.HasFile() {
				calFileIDs = append(calFileIDs, *ce.EpisodeFileID)
			}
		}
	}
	st, err := s.loadEpisodeHydrationState(ctx, includeSeries, includeEpisodeFile, calFileIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]EpisodeResource, 0, len(calEps))
	for _, ce := range calEps {
		out = append(out, s.hydrateEpisode(ce.Episode, st, includeSeries, includeEpisodeFile))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleWantedMissing(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	monitored := parseBoolQuery(r, "monitored", true)
	includeSeries := parseBoolQuery(r, "includeSeries", false)

	allSeries, err := s.series.List(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	st, err := s.loadEpisodeHydrationState(ctx, includeSeries, false, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	now := s.nowFn().UTC()
	var missing []EpisodeResource
	for _, ser := range allSeries {
		if monitored && !ser.Monitored {
			continue
		}
		eps, err := s.series.ListEpisodes(ctx, ser.ID, nil)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		for _, ep := range eps {
			if ep.HasFile() {
				continue
			}
			if monitored && !ep.Monitored {
				continue
			}
			if !monitored && (ser.Monitored && ep.Monitored) {
				continue
			}
			if ep.AirDateUTC == nil || ep.AirDateUTC.After(now) {
				continue
			}
			missing = append(missing, s.hydrateEpisode(ep, st, includeSeries, false))
		}
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "airDateUtc"
	}
	if paging.SortDirection == "default" {
		paging.SortDirection = "descending"
	}
	sortEpisodeResources(missing, paging.SortKey, paging.SortDirection)
	writeJSON(w, http.StatusOK, paginateSlice(missing, paging))
}

func (s *Server) handleWantedCutoff(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	monitored := parseBoolQuery(r, "monitored", true)
	includeSeries := parseBoolQuery(r, "includeSeries", false)

	st, err := s.loadEpisodeHydrationState(ctx, true, true, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	cfEval := customformat.NewEvaluator()
	var unmet []EpisodeResource
	for _, ser := range st.seriesByID {
		if monitored && !ser.Monitored {
			continue
		}
		prof, hasProf := st.profiles[ser.QualityProfileID]
		if !hasProf {
			continue
		}
		eps, err := s.series.ListEpisodes(ctx, ser.ID, nil)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		for _, ep := range eps {
			if !ep.HasFile() {
				continue
			}
			if monitored && !ep.Monitored {
				continue
			}
			if !monitored && (ser.Monitored && ep.Monitored) {
				continue
			}
			ef, hasEF := st.filesByID[*ep.EpisodeFileID]
			if !hasEF {
				continue
			}
			matchedCFs, cerr := cfEval.Calculate(st.cfs, newInputFromEpisodeFile(ser, ef))
			if cerr != nil {
				matchedCFs = nil
			}
			if !decision.CutoffNotMet(prof, ef.Quality, matchedCFs, nil) {
				continue
			}
			unmet = append(unmet, s.hydrateEpisode(ep, st, includeSeries, true))
		}
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "airDateUtc"
	}
	if paging.SortDirection == "default" {
		paging.SortDirection = "descending"
	}
	sortEpisodeResources(unmet, paging.SortKey, paging.SortDirection)
	writeJSON(w, http.StatusOK, paginateSlice(unmet, paging))
}

func sortEpisodeResources(items []EpisodeResource, sortKey, sortDir string) {
	desc := sortDir == "descending"
	key := strings.ToLower(strings.TrimSpace(sortKey))
	slices.SortStableFunc(items, func(a, b EpisodeResource) int {
		var c int
		switch key {
		case "title", "episodes.title":
			c = strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
		case "episodenumber":
			c = cmp.Compare(a.SeasonNumber, b.SeasonNumber)
			if c == 0 {
				c = cmp.Compare(a.EpisodeNumber, b.EpisodeNumber)
			}
		default: // airDateUtc
			c = strings.Compare(derefStr(a.AirDateUTC), derefStr(b.AirDateUTC))
		}
		if c == 0 {
			c = cmp.Compare(a.ID, b.ID)
		}
		if desc {
			return -c
		}
		return c
	})
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func parseFlexibleTime(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q", raw)
}

func newInputFromEpisodeFile(ser domain.Series, ef domain.EpisodeFile) customformat.Input {
	var releaseTitle string
	switch {
	case strings.TrimSpace(ef.SceneName) != "":
		releaseTitle = ef.SceneName
	case strings.TrimSpace(ef.OriginalFilePath) != "":
		releaseTitle = filepath.Base(ef.OriginalFilePath)
	case strings.TrimSpace(ef.RelativePath) != "":
		releaseTitle = filepath.Base(ef.RelativePath)
	}
	return customformat.Input{
		SimpleReleaseTitle: parser.SimplifyTitle(releaseTitle),
		Filename:           filepath.Base(ef.RelativePath),
		ReleaseGroup:       ef.ReleaseGroup,
		Quality:            ef.Quality,
		Languages:          ef.Languages,
		OriginalLanguage:   ser.OriginalLanguage,
		IndexerFlags:       ef.IndexerFlags,
		Size:               ef.Size,
		Year:               ser.Year,
	}
}

func newInputFromEpisodeRelease(ser domain.Series, parsed domain.ParsedEpisodeInfo, release domain.ReleaseInfo) customformat.Input {
	simpleTitle := parsed.SimpleReleaseTitle
	if simpleTitle == "" {
		if parsed.ReleaseTitle != "" {
			simpleTitle = parser.SimplifyTitle(parsed.ReleaseTitle)
		} else if release.Title != "" {
			simpleTitle = parser.SimplifyTitle(release.Title)
		}
	}
	langs := parsed.Languages
	if len(langs) == 0 {
		langs = release.Languages
	}
	return customformat.Input{
		SimpleReleaseTitle: simpleTitle,
		ReleaseGroup:       parsed.ReleaseGroup,
		Quality:            parsed.Quality,
		Languages:          langs,
		OriginalLanguage:   ser.OriginalLanguage,
		IndexerFlags:       release.IndexerFlags,
		Size:               release.Size,
		Year:               ser.Year,
	}
}

func episodeFromSQLCRow(r sqlc.Episode) domain.Episode {
	var airUTC *time.Time
	if r.AirDateUtc.Valid && strings.TrimSpace(r.AirDateUtc.String) != "" {
		if t, err := parseFlexibleTime(r.AirDateUtc.String); err == nil {
			airUTC = &t
		}
	}
	return domain.Episode{
		ID:                         r.ID,
		SeriesID:                   r.SeriesID,
		TVDBID:                     int(r.TvdbID),
		SeasonNumber:               int(r.SeasonNumber),
		EpisodeNumber:              int(r.EpisodeNumber),
		AbsoluteEpisodeNumber:      nullInt64ToIntPtr(r.AbsoluteEpisodeNumber),
		SceneSeasonNumber:          nullInt64ToIntPtr(r.SceneSeasonNumber),
		SceneEpisodeNumber:         nullInt64ToIntPtr(r.SceneEpisodeNumber),
		SceneAbsoluteEpisodeNumber: nullInt64ToIntPtr(r.SceneAbsoluteEpisodeNumber),
		Title:                      r.Title,
		Overview:                   r.Overview,
		AirDate:                    r.AirDate,
		AirDateUTC:                 airUTC,
		Runtime:                    int(r.Runtime),
		Monitored:                  r.Monitored != 0,
		EpisodeFileID:              nullInt64ToInt64Ptr(r.EpisodeFileID),
		FinaleType:                 r.FinaleType,
		Grabbed:                    r.Grabbed != 0,
	}
}

func episodeFileFromSQLCRow(r sqlc.EpisodeFile) (domain.EpisodeFile, error) {
	var qm domain.QualityModel
	if strings.TrimSpace(r.QualityJson) != "" {
		if err := json.Unmarshal([]byte(r.QualityJson), &qm); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal episode file %d quality: %w", r.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(r.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal episode file %d languages: %w", r.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if r.MediaInfoJson.Valid && strings.TrimSpace(r.MediaInfoJson.String) != "" {
		var decoded domain.MediaInfo
		if err := json.Unmarshal([]byte(r.MediaInfoJson.String), &decoded); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal episode file %d media_info: %w", r.ID, err)
		}
		mi = &decoded
	}
	dateAdded, _ := parseFlexibleTime(r.DateAdded)
	return domain.EpisodeFile{
		ID:               r.ID,
		SeriesID:         r.SeriesID,
		SeasonNumber:     int(r.SeasonNumber),
		RelativePath:     r.RelativePath,
		Path:             r.Path,
		Size:             r.Size,
		DateAdded:        dateAdded,
		OriginalFilePath: r.OriginalFilePath,
		SceneName:        r.SceneName,
		ReleaseGroup:     r.ReleaseGroup,
		Quality:          qm,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(r.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}

func nullInt64ToIntPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

func nullInt64ToInt64Ptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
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
