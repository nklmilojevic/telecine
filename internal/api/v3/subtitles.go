package v3

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

func (s *Server) registerSubtitleRoutes() {
	s.mux.HandleFunc("GET /api/v3/subtitles/config", s.handleSubtitleConfigGet)
	s.mux.HandleFunc("PUT /api/v3/subtitles/config", s.handleSubtitleConfigUpdate)
	s.mux.HandleFunc("GET /api/v3/subtitles/languages", s.handleSubtitleLanguagesList)

	s.mux.HandleFunc("GET /api/v3/subtitles/profile", s.handleSubtitleProfilesList)
	s.mux.HandleFunc("POST /api/v3/subtitles/profile", s.handleSubtitleProfileCreate)
	s.mux.HandleFunc("PUT /api/v3/subtitles/profile/{id}", s.handleSubtitleProfileUpdate)
	s.mux.HandleFunc("DELETE /api/v3/subtitles/profile/{id}", s.handleSubtitleProfileDelete)

	s.mux.HandleFunc("GET /api/v3/subtitles/provider", s.handleSubtitleProvidersList)
	s.mux.HandleFunc("PUT /api/v3/subtitles/provider/{kind}", s.handleSubtitleProviderUpdate)
	s.mux.HandleFunc("POST /api/v3/subtitles/provider/{kind}/test", s.handleSubtitleProviderTest)

	s.mux.HandleFunc("GET /api/v3/subtitles/wanted", s.handleSubtitleWantedList)
	s.mux.HandleFunc("GET /api/v3/subtitles/history", s.handleSubtitleHistoryList)
	s.mux.HandleFunc("GET /api/v3/subtitles/blocklist", s.handleSubtitleBlocklistList)
	s.mux.HandleFunc("POST /api/v3/subtitles/blocklist", s.handleSubtitleBlocklistAdd)
	s.mux.HandleFunc("DELETE /api/v3/subtitles/blocklist/{id}", s.handleSubtitleBlocklistDelete)

	s.mux.HandleFunc("GET /api/v3/subtitles/movie/{id}", s.handleMovieSubtitlesGet)
	s.mux.HandleFunc("DELETE /api/v3/subtitles/movie/{id}", s.handleMovieSubtitleDelete)
	s.mux.HandleFunc("GET /api/v3/subtitles/movie/{id}/search", s.handleMovieSubtitlesSearch)
	s.mux.HandleFunc("POST /api/v3/subtitles/movie/{id}/download", s.handleMovieSubtitleDownload)
	s.mux.HandleFunc("POST /api/v3/subtitles/movie/{id}/auto", s.handleMovieSubtitlesAuto)
	s.mux.HandleFunc("PUT /api/v3/subtitles/movie/{id}/profile", s.handleMovieSubtitleProfileSet)

	s.mux.HandleFunc("GET /api/v3/subtitles/episode/{id}", s.handleEpisodeSubtitlesGet)
	s.mux.HandleFunc("DELETE /api/v3/subtitles/episode/{id}", s.handleEpisodeSubtitleDelete)
	s.mux.HandleFunc("GET /api/v3/subtitles/episode/{id}/search", s.handleEpisodeSubtitlesSearch)
	s.mux.HandleFunc("POST /api/v3/subtitles/episode/{id}/download", s.handleEpisodeSubtitleDownload)
	s.mux.HandleFunc("POST /api/v3/subtitles/episode/{id}/auto", s.handleEpisodeSubtitlesAuto)

	s.mux.HandleFunc("PUT /api/v3/subtitles/series/{id}/profile", s.handleSeriesSubtitleProfileSet)
	s.mux.HandleFunc("POST /api/v3/subtitles/search-wanted", s.handleSubtitlesSearchWanted)
}

func (s *Server) writeSubtitleErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, subtitle.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error(), s.redactor)
	case errors.Is(err, subtitle.ErrStaleMediaFile):
		writeError(w, http.StatusConflict, err.Error(), s.redactor)
	case errors.Is(err, fsjournal.ErrOutsideRoots):
		writeError(w, http.StatusConflict, "the media's folder must be under a configured root folder: "+err.Error(), s.redactor)
	case errors.Is(err, subtitle.ErrNoMediaFile), errors.Is(err, subtitle.ErrInvalidSubtitlePath), errors.Is(err, subtitle.ErrInvalidDownloadURL), errors.Is(err, subtitle.ErrProviderNotConfigured):
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
	case errors.Is(err, subtitle.ErrUnauthorized):
		writeError(w, http.StatusBadGateway, err.Error(), s.redactor)
	case errors.Is(err, subtitle.ErrRateLimited), errors.Is(err, subtitle.ErrDownloadLimitReached):
		writeError(w, http.StatusTooManyRequests, err.Error(), s.redactor)
	default:
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
	}
}

func (s *Server) handleSubtitleConfigGet(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.subtitles.GetSettings(r.Context())
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleSubtitleConfigUpdate(w http.ResponseWriter, r *http.Request) {
	var in subtitle.Settings
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	saved, err := s.subtitles.SaveSettings(r.Context(), in)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleSubtitleLanguagesList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, subtitle.SupportedLanguages())
}

func (s *Server) handleSubtitleProfilesList(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.subtitles.ListProfiles(r.Context())
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, profiles)
}

func (s *Server) handleSubtitleProfileCreate(w http.ResponseWriter, r *http.Request) {
	var in subtitle.Profile
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	created, err := s.subtitles.CreateProfile(r.Context(), in)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleSubtitleProfileUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var in subtitle.Profile
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	updated, err := s.subtitles.UpdateProfile(r.Context(), id, in)
	if err != nil {
		if errors.Is(err, subtitle.ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error(), s.redactor)
			return
		}
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleSubtitleProfileDelete(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if err := s.subtitles.DeleteProfile(r.Context(), id); err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleSubtitleProvidersList(w http.ResponseWriter, r *http.Request) {
	providers, err := s.subtitles.ListProviders(r.Context())
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, providers)
}

func (s *Server) handleSubtitleProviderUpdate(w http.ResponseWriter, r *http.Request) {
	kind := subtitle.ProviderKind(strings.TrimSpace(r.PathValue("kind")))
	if !kind.Valid() {
		writeError(w, http.StatusNotFound, "unknown subtitle provider", s.redactor)
		return
	}
	var in struct {
		Enabled  bool            `json:"enabled"`
		Priority int             `json:"priority"`
		Settings json.RawMessage `json:"settings"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	updated, err := s.subtitles.UpdateProvider(r.Context(), kind, in.Enabled, in.Priority, in.Settings)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleSubtitleProviderTest(w http.ResponseWriter, r *http.Request) {
	kind := subtitle.ProviderKind(strings.TrimSpace(r.PathValue("kind")))
	if !kind.Valid() {
		writeError(w, http.StatusNotFound, "unknown subtitle provider", s.redactor)
		return
	}
	var in struct {
		Settings json.RawMessage `json:"settings"`
	}
	// Body is optional for provider test (empty body tests saved credentials).
	if r.Body != nil {
		_ = decodeJSON(r, &in)
	}
	if err := s.subtitles.TestProvider(r.Context(), kind, in.Settings); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"isValid": false,
			"message": s.redactor.RedactString(err.Error()),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"isValid": true,
		"message": "Connection verified",
	})
}

func parseSubtitlePaging(r *http.Request) (page, pageSize int, paginated bool, err error) {
	q, qerr := url.ParseQuery(r.URL.RawQuery)
	if qerr != nil {
		return 0, 0, false, fmt.Errorf("invalid query string: %w", qerr)
	}
	hasPage := q.Has("page")
	hasPageSize := q.Has("pageSize")
	paginated = hasPage || hasPageSize

	page = 1
	if hasPage {
		raw := strings.TrimSpace(q.Get("page"))
		v, perr := strconv.Atoi(raw)
		if perr != nil || v < 1 {
			return 0, 0, paginated, fmt.Errorf("invalid page query parameter %q: must be an integer >= 1", raw)
		}
		page = v
	}

	pageSize = subtitle.DefaultPageSize
	if hasPageSize {
		raw := strings.TrimSpace(q.Get("pageSize"))
		v, perr := strconv.Atoi(raw)
		if perr != nil || v < 1 {
			return 0, 0, paginated, fmt.Errorf("invalid pageSize query parameter %q: must be an integer >= 1", raw)
		}
		pageSize = v
	}

	page, pageSize = subtitle.NormalizePageParams(page, pageSize)
	return page, pageSize, paginated, nil
}

func (s *Server) handleSubtitleWantedList(w http.ResponseWriter, r *http.Request) {
	page, pageSize, paginated, err := parseSubtitlePaging(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	mediaType := strings.TrimSpace(r.URL.Query().Get("mediaType"))
	forceRefresh := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("refresh")), "true") || strings.TrimSpace(r.URL.Query().Get("refresh")) == "1"
	if !paginated {
		items, err := s.subtitles.ListWanted(r.Context(), mediaType)
		if err != nil {
			s.writeSubtitleErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, items)
		return
	}
	records, total, err := s.subtitles.ListWantedPage(r.Context(), mediaType, page, pageSize, forceRefresh)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"page":         page,
		"pageSize":     pageSize,
		"totalRecords": total,
		"records":      records,
	})
}

func (s *Server) handleSubtitleHistoryList(w http.ResponseWriter, r *http.Request) {
	page, pageSize, _, err := parseSubtitlePaging(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if pageSize > 200 {
		pageSize = 200
	}
	records, total, err := s.subtitles.ListHistory(r.Context(), page, pageSize)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"page":         page,
		"pageSize":     pageSize,
		"totalRecords": total,
		"records":      records,
	})
}

func (s *Server) handleSubtitleBlocklistList(w http.ResponseWriter, r *http.Request) {
	page, pageSize, paginated, err := parseSubtitlePaging(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if !paginated {
		items, err := s.subtitles.ListBlocklist(r.Context())
		if err != nil {
			s.writeSubtitleErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, items)
		return
	}
	records, total, err := s.subtitles.ListBlocklistPage(r.Context(), page, pageSize)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"page":         page,
		"pageSize":     pageSize,
		"totalRecords": total,
		"records":      records,
	})
}

func (s *Server) handleSubtitleBlocklistAdd(w http.ResponseWriter, r *http.Request) {
	var in subtitle.BlocklistItem
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	created, err := s.subtitles.BlocklistAdd(r.Context(), in)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleSubtitleBlocklistDelete(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if err := s.subtitles.DeleteBlocklist(r.Context(), id); err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleMovieSubtitlesGet(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res, err := s.subtitles.GetMovieSubtitles(r.Context(), id)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMovieSubtitleDelete(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	subPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if subPath == "" {
		var body struct {
			Path string `json:"path"`
		}
		if err := decodeJSON(r, &body); err == nil {
			subPath = strings.TrimSpace(body.Path)
		}
	}
	if err := s.subtitles.DeleteMovieSubtitle(r.Context(), id, subPath); err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleMovieSubtitlesSearch(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	lang := strings.TrimSpace(r.URL.Query().Get("language"))
	cands, err := s.subtitles.SearchMovie(r.Context(), id, lang)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cands)
}

func (s *Server) handleMovieSubtitleDownload(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var cand subtitle.Candidate
	if err := decodeJSON(r, &cand); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	dl, err := s.subtitles.DownloadForMovie(r.Context(), id, cand)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dl)
}

func (s *Server) handleMovieSubtitlesAuto(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res, err := s.subtitles.AutoSearchMovie(r.Context(), id)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMovieSubtitleProfileSet(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var body struct {
		ProfileID int64 `json:"profileId"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if err := s.subtitles.SetMovieProfile(r.Context(), id, body.ProfileID); err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"movieId": id, "profileId": body.ProfileID})
}

func (s *Server) handleEpisodeSubtitlesGet(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res, err := s.subtitles.GetEpisodeSubtitles(r.Context(), id)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleEpisodeSubtitleDelete(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	subPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if subPath == "" {
		var body struct {
			Path string `json:"path"`
		}
		if err := decodeJSON(r, &body); err == nil {
			subPath = strings.TrimSpace(body.Path)
		}
	}
	if err := s.subtitles.DeleteEpisodeSubtitle(r.Context(), id, subPath); err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleEpisodeSubtitlesSearch(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	lang := strings.TrimSpace(r.URL.Query().Get("language"))
	cands, err := s.subtitles.SearchEpisode(r.Context(), id, lang)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cands)
}

func (s *Server) handleEpisodeSubtitleDownload(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var cand subtitle.Candidate
	if err := decodeJSON(r, &cand); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	dl, err := s.subtitles.DownloadForEpisode(r.Context(), id, cand)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dl)
}

func (s *Server) handleEpisodeSubtitlesAuto(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res, err := s.subtitles.AutoSearchEpisode(r.Context(), id)
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSeriesSubtitleProfileSet(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var body struct {
		ProfileID int64 `json:"profileId"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if err := s.subtitles.SetSeriesProfile(r.Context(), id, body.ProfileID); err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seriesId": id, "profileId": body.ProfileID})
}

func (s *Server) handleSubtitlesSearchWanted(w http.ResponseWriter, r *http.Request) {
	summary, err := s.subtitles.ScanWantedAndDownload(r.Context())
	if err != nil {
		s.writeSubtitleErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}
