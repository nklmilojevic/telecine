package v3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ProviderTestAllFailure matches Radarr's ValidationFailure OpenAPI schema in ProviderTestAllResult.
type ProviderTestAllFailure struct {
	PropertyName   string `json:"propertyName"`
	ErrorMessage   string `json:"errorMessage"`
	AttemptedValue any    `json:"attemptedValue,omitempty"`
	Severity       string `json:"severity"`
}

// ProviderTestAllResult matches Radarr's ProviderTestAllResult schema.
type ProviderTestAllResult struct {
	ID                 int64                    `json:"id"`
	IsValid            bool                     `json:"isValid"`
	ValidationFailures []ProviderTestAllFailure `json:"validationFailures"`
}

// IndexerBulkResource matches Radarr's IndexerBulkResource schema.
type IndexerBulkResource struct {
	IDs                     []int64 `json:"ids"`
	Tags                    []int64 `json:"tags"`
	ApplyTags               string  `json:"applyTags"`
	EnableRss               *bool   `json:"enableRss,omitempty"`
	EnableAutomaticSearch   *bool   `json:"enableAutomaticSearch,omitempty"`
	EnableInteractiveSearch *bool   `json:"enableInteractiveSearch,omitempty"`
	Priority                *int    `json:"priority,omitempty"`
}

func (s *Server) registerIndexerRoutes() {
	s.mux.HandleFunc("GET /api/v3/indexer", s.handleListIndexers)
	s.mux.HandleFunc("POST /api/v3/indexer", s.handleCreateIndexer)
	s.mux.HandleFunc("GET /api/v3/indexer/schema", s.handleIndexerSchema)
	s.mux.HandleFunc("POST /api/v3/indexer/test", s.handleTestIndexer)
	s.mux.HandleFunc("POST /api/v3/indexer/testall", s.handleTestAllIndexers)
	s.mux.HandleFunc("PUT /api/v3/indexer/bulk", s.handleBulkUpdateIndexers)
	s.mux.HandleFunc("DELETE /api/v3/indexer/bulk", s.handleBulkDeleteIndexers)
	s.mux.HandleFunc("GET /api/v3/indexer/{id}", s.handleGetIndexer)
	s.mux.HandleFunc("PUT /api/v3/indexer/{id}", s.handleUpdateIndexer)
	s.mux.HandleFunc("DELETE /api/v3/indexer/{id}", s.handleDeleteIndexer)

	s.mux.HandleFunc("GET /api/v3/release", s.handleGetReleases)
	s.mux.HandleFunc("POST /api/v3/release", s.handleGrabRelease)
	s.mux.HandleFunc("POST /api/v3/release/push", s.handlePushRelease)

	s.mux.HandleFunc("GET /api/v3/indexerflag", s.handleListIndexerFlags)
}

func (s *Server) handleListIndexers(w http.ResponseWriter, r *http.Request) {
	items, _, err := s.loadIndexers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]IndexerResource, 0, len(items))
	for _, cfg := range items {
		out = append(out, indexerToResource(cfg))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetIndexer(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	cfg, err := s.getIndexer(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, indexerToResource(cfg))
}

func (s *Server) handleCreateIndexer(w http.ResponseWriter, r *http.Request) {
	var req IndexerResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	cfg, err := indexerFromResource(req, nil)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}

	settingsJSON, tagsJSON, err := marshalProviderPayloads(cfg.Settings, cfg.Tags)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	created, err := s.store.WriteQueries().CreateIndexer(r.Context(), sqlc.CreateIndexerParams{
		Kind:                    string(cfg.Kind),
		Name:                    cfg.Name,
		Enabled:                 boolToInt64(cfg.Enabled),
		EnableRss:               boolToInt64(cfg.EnableRSS),
		EnableAutomaticSearch:   boolToInt64(cfg.EnableAutomaticSearch),
		EnableInteractiveSearch: boolToInt64(cfg.EnableInteractiveSearch),
		Priority:                int64(cfg.Priority),
		SettingsJson:            settingsJSON,
		TagsJson:                tagsJSON,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	outCfg, err := indexerFromSQLC(created)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, indexerToResource(outCfg))
}

func (s *Server) handleUpdateIndexer(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	existing, err := s.getIndexer(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var req IndexerResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	req.ID = id

	cfg, err := indexerFromResource(req, &existing)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}

	settingsJSON, tagsJSON, err := marshalProviderPayloads(cfg.Settings, cfg.Tags)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	updated, err := s.store.WriteQueries().UpdateIndexer(r.Context(), sqlc.UpdateIndexerParams{
		Kind:                    string(cfg.Kind),
		Name:                    cfg.Name,
		Enabled:                 boolToInt64(cfg.Enabled),
		EnableRss:               boolToInt64(cfg.EnableRSS),
		EnableAutomaticSearch:   boolToInt64(cfg.EnableAutomaticSearch),
		EnableInteractiveSearch: boolToInt64(cfg.EnableInteractiveSearch),
		Priority:                int64(cfg.Priority),
		SettingsJson:            settingsJSON,
		TagsJson:                tagsJSON,
		ID:                      id,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	outCfg, err := indexerFromSQLC(updated)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, indexerToResource(outCfg))
}

func (s *Server) handleDeleteIndexer(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetIndexer(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteIndexer(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) handleIndexerSchema(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, indexerSchemaResources())
}

func (s *Server) handleTestIndexer(w http.ResponseWriter, r *http.Request) {
	var req IndexerResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var existing *domain.IndexerConfig
	if req.ID > 0 {
		ex, err := s.getIndexer(r.Context(), req.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		if err == nil {
			existing = &ex
		}
	}

	cfg, err := indexerFromResource(req, existing)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}

	if err := s.testIndexerConfig(r.Context(), cfg); err != nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			ErrorMessage: err.Error(),
			Severity:     "error",
		}}, s.redactor)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestAllIndexers(w http.ResponseWriter, r *http.Request) {
	items, _, err := s.loadIndexers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	results := make([]ProviderTestAllResult, 0, len(items))
	for _, cfg := range items {
		results = append(results, runTestAllEntry(cfg.ID, s.testIndexerConfig(r.Context(), cfg), s.redactor))
	}
	writeJSON(w, http.StatusOK, results)
}

func (s *Server) testIndexerConfig(ctx context.Context, cfg domain.IndexerConfig) error {
	client, err := s.indexerFactory(cfg)
	if err != nil {
		return err
	}
	_, err = client.Test(ctx)
	return err
}

func (s *Server) handleBulkUpdateIndexers(w http.ResponseWriter, r *http.Request) {
	var req IndexerBulkResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.IDs) == 0 {
		writeJSON(w, http.StatusOK, []IndexerResource{})
		return
	}

	updated := make([]IndexerResource, 0, len(req.IDs))
	ctx := r.Context()
	err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range req.IDs {
			row, err := q.GetIndexer(ctx, id)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			cfg, err := indexerFromSQLC(row)
			if err != nil {
				return err
			}
			if req.EnableRss != nil {
				cfg.EnableRSS = *req.EnableRss
			}
			if req.EnableAutomaticSearch != nil {
				cfg.EnableAutomaticSearch = *req.EnableAutomaticSearch
			}
			if req.EnableInteractiveSearch != nil {
				cfg.EnableInteractiveSearch = *req.EnableInteractiveSearch
			}
			cfg.Enabled = cfg.EnableRSS || cfg.EnableAutomaticSearch || cfg.EnableInteractiveSearch
			if req.Priority != nil && *req.Priority > 0 {
				cfg.Priority = *req.Priority
			}
			if req.ApplyTags != "" || len(req.Tags) > 0 {
				cfg.Tags = applyTagsUpdate(cfg.Tags, req.Tags, req.ApplyTags)
			}

			settingsJSON, tagsJSON, err := marshalProviderPayloads(cfg.Settings, cfg.Tags)
			if err != nil {
				return err
			}
			saved, err := q.UpdateIndexer(ctx, sqlc.UpdateIndexerParams{
				Kind:                    string(cfg.Kind),
				Name:                    cfg.Name,
				Enabled:                 boolToInt64(cfg.Enabled),
				EnableRss:               boolToInt64(cfg.EnableRSS),
				EnableAutomaticSearch:   boolToInt64(cfg.EnableAutomaticSearch),
				EnableInteractiveSearch: boolToInt64(cfg.EnableInteractiveSearch),
				Priority:                int64(cfg.Priority),
				SettingsJson:            settingsJSON,
				TagsJson:                tagsJSON,
				ID:                      id,
			})
			if err != nil {
				return err
			}
			outCfg, err := indexerFromSQLC(saved)
			if err != nil {
				return err
			}
			updated = append(updated, indexerToResource(outCfg))
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleBulkDeleteIndexers(w http.ResponseWriter, r *http.Request) {
	var req BulkDeleteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range req.IDs {
			if err := q.DeleteIndexer(ctx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) handleGetReleases(w http.ResponseWriter, r *http.Request) {
	rawMovieID := strings.TrimSpace(r.URL.Query().Get("movieId"))
	movieID, err := strconv.ParseInt(rawMovieID, 10, 64)
	if err != nil || movieID <= 0 {
		writeError(w, http.StatusBadRequest, "movieId query parameter must be a positive integer", s.redactor)
		return
	}

	ctx := r.Context()
	st, err := s.loadEvalState(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	movie, ok := st.movieByID[movieID]
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("movie %d not found", movieID), s.redactor)
		return
	}

	proxyTags := s.loadProxyTagSet(ctx)
	var allReleases []domain.ReleaseInfo
	for _, cfg := range st.indexerList {
		if !cfg.Enabled || !cfg.EnableInteractiveSearch {
			continue
		}
		if !indexerMatchesMediaTags(cfg.Tags, movie.Tags, proxyTags) {
			continue
		}
		client, cerr := s.indexerFactory(cfg)
		if cerr != nil {
			continue
		}
		found, serr := client.SearchMovie(ctx, indexer.MovieQuery{
			Title:  movie.Title,
			Year:   movie.Year,
			TMDBID: movie.TMDBID,
			IMDbID: movie.IMDbID,
		})
		if serr != nil {
			continue
		}
		for i := range found {
			if found[i].IndexerID == 0 {
				found[i].IndexerID = cfg.ID
			}
			if found[i].Indexer == "" {
				found[i].Indexer = cfg.Name
			}
			if found[i].IndexerPriority == 0 {
				found[i].IndexerPriority = cfg.Priority
			}
			allReleases = append(allReleases, found[i])
		}
	}

	s.cacheReleases(allReleases)

	evalCtx := st.buildEvalContext(true, true, true, false)
	mCopy := movie
	evalCtx.Movie = &mCopy
	evalCtx.SearchMovieID = movie.ID
	if mf, hasFile := st.movieFiles[movie.ID]; hasFile {
		populateExistingFileEvalContext(&evalCtx, movie, mf)
	}

	engine := decision.NewEngineWithMapper(matchReleaseToLibraryMovieAPI)
	decisions := engine.Evaluate(allReleases, evalCtx)
	ranked := decision.PrioritizeWithContext(decisions, evalCtx)

	now := s.nowFn().UTC()
	out := make([]ReleaseResource, 0, len(ranked))
	for idx, d := range ranked {
		out = append(out, decisionToReleaseResource(d, idx, st.definitions, st.historyByGUID, now))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGrabRelease(w http.ResponseWriter, r *http.Request) {
	if s.service == nil {
		writeError(w, http.StatusInternalServerError, "scheduler service is not configured", s.redactor)
		return
	}

	var req ReleaseResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	rel, ok := s.lookupCachedRelease(req.IndexerID, req.GUID)
	if !ok {
		dlURL := strings.TrimSpace(req.DownloadURL)
		magnetURL := strings.TrimSpace(req.MagnetURL)
		if dlURL == "" && magnetURL == "" {
			writeError(w, http.StatusNotFound, "Release not found in cache", s.redactor)
			return
		}
		if dlURL != "" && !isMagnetURL(dlURL) && !validateHTTPURL(dlURL) {
			writeError(w, http.StatusBadRequest, "downloadUrl must be a valid http, https, or magnet URL", s.redactor)
			return
		}
		if magnetURL != "" && !isMagnetURL(magnetURL) {
			writeError(w, http.StatusBadRequest, "magnetUrl must use the magnet: scheme", s.redactor)
			return
		}
		rel = releaseInfoFromResource(req)
	}

	ctx := r.Context()
	st, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	movie, ok := resolveMovieFromReleaseResource(req, rel, st)
	if !ok {
		writeError(w, http.StatusNotFound, "Movie not found for release", s.redactor)
		return
	}

	if _, err := s.service.GrabRelease(ctx, movie, rel); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	mid := movie.ID
	req.MovieID = &mid
	req.MappedMovieID = &mid
	req.Approved = true
	req.Rejected = false
	req.DownloadAllowed = true
	if req.CustomFormats == nil {
		req.CustomFormats = []CustomFormatResource{}
	}
	if req.MovieTitles == nil {
		req.MovieTitles = []string{}
	}
	if req.Languages == nil {
		req.Languages = []LanguageDTO{}
	}
	if req.Rejections == nil {
		req.Rejections = []string{}
	}
	writeJSON(w, http.StatusOK, req)
}

func (s *Server) handlePushRelease(w http.ResponseWriter, r *http.Request) {
	var req ReleaseResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	failures := validatePushRelease(req)
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	ctx := r.Context()
	st, err := s.loadEvalState(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	rel := releaseInfoFromResource(req)
	evalCtx := st.buildEvalContext(false, false, false, true)

	// Pre-resolve movie so ExistingFile context can be attached for accurate upgrade evaluation.
	var preMatched *domain.Movie
	if m, ok := resolveMovieFromReleaseResource(req, rel, st.librarySnapshot); ok {
		preMatched = &m
		mCopy := m
		evalCtx.Movie = &mCopy
		if mf, hasFile := st.movieFiles[m.ID]; hasFile {
			populateExistingFileEvalContext(&evalCtx, m, mf)
		}
	}

	mapper := matchReleaseToLibraryMovieAPI
	if preMatched != nil {
		matchedCopy := *preMatched
		mapper = func(_ domain.ParsedMovieInfo, _ domain.ReleaseInfo, _ decision.EvalContext) (*domain.Movie, error) {
			return &matchedCopy, nil
		}
	}

	engine := decision.NewEngineWithMapper(mapper)
	decisions := engine.Evaluate([]domain.ReleaseInfo{rel}, evalCtx)
	if len(decisions) == 0 {
		writeError(w, http.StatusBadRequest, "Unable to evaluate pushed release", s.redactor)
		return
	}

	d := decisions[0]
	override := req.ShouldOverride != nil && *req.ShouldOverride
	if (d.Approved || override) && d.Candidate.Movie != nil {
		if s.service == nil {
			writeError(w, http.StatusInternalServerError, "scheduler service is not configured", s.redactor)
			return
		}
		if _, err := s.service.GrabRelease(ctx, *d.Candidate.Movie, d.Candidate.Release); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}

	res := decisionToReleaseResource(d, 0, st.definitions, st.historyByGUID, s.nowFn().UTC())
	res.ShouldOverride = req.ShouldOverride
	writeJSON(w, http.StatusOK, []ReleaseResource{res})
}

func (s *Server) handleListIndexerFlags(w http.ResponseWriter, _ *http.Request) {
	opts := indexerFlagSelectOptions()
	out := make([]IndexerFlagResource, 0, len(opts))
	for _, opt := range opts {
		idVal, _ := opt.Value.(int)
		out = append(out, IndexerFlagResource{
			ID:        idVal,
			Name:      opt.Name,
			NameLower: strings.ToLower(opt.Name),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// --- Shared provider, library, and release helpers ---

func isMagnetURL(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "magnet:")
}

func validatePushRelease(req ReleaseResource) []ValidationFailure {
	var failures []ValidationFailure
	if strings.TrimSpace(req.Title) == "" {
		failures = append(failures, ValidationFailure{
			PropertyName:   "title",
			ErrorMessage:   "Title is required",
			AttemptedValue: req.Title,
		})
	}
	dlURL := strings.TrimSpace(req.DownloadURL)
	magURL := strings.TrimSpace(req.MagnetURL)
	if dlURL == "" && magURL == "" {
		failures = append(failures, ValidationFailure{
			PropertyName:   "downloadUrl",
			ErrorMessage:   "DownloadUrl or MagnetUrl is required",
			AttemptedValue: req.DownloadURL,
		})
	} else {
		if dlURL != "" && !isMagnetURL(dlURL) && !validateHTTPURL(dlURL) {
			failures = append(failures, ValidationFailure{
				PropertyName:   "downloadUrl",
				ErrorMessage:   "DownloadUrl must be a valid HTTP/HTTPS or magnet URL",
				AttemptedValue: req.DownloadURL,
			})
		}
		if magURL != "" && !isMagnetURL(magURL) {
			failures = append(failures, ValidationFailure{
				PropertyName:   "magnetUrl",
				ErrorMessage:   "MagnetUrl must use the magnet: scheme",
				AttemptedValue: req.MagnetURL,
			})
		}
	}

	proto := domain.Protocol(strings.ToLower(strings.TrimSpace(req.Protocol)))
	if proto != domain.ProtocolTorrent && proto != domain.ProtocolUsenet {
		failures = append(failures, ValidationFailure{
			PropertyName:   "protocol",
			ErrorMessage:   "Protocol must be 'torrent' or 'usenet'",
			AttemptedValue: req.Protocol,
		})
	}
	return failures
}

func releaseInfoFromResource(req ReleaseResource) domain.ReleaseInfo {
	proto := domain.Protocol(strings.ToLower(strings.TrimSpace(req.Protocol)))
	if !proto.Valid() {
		proto = domain.ProtocolUnknown
	}
	pubDate := time.Now().UTC()
	if strings.TrimSpace(req.PublishDate) != "" {
		if t, err := parseTimestampStr(req.PublishDate); err == nil {
			pubDate = t
		}
	}
	var imdbStr string
	if req.IMDbID > 0 {
		imdbStr = fmt.Sprintf("tt%07d", req.IMDbID)
	}
	langs := make([]domain.Language, 0, len(req.Languages))
	for _, l := range req.Languages {
		if found, ok := domain.LanguageByID(l.ID); ok {
			langs = append(langs, found)
		} else if l.ID != 0 || l.Name != "" {
			langs = append(langs, domain.Language{ID: l.ID, Name: l.Name})
		}
	}

	var peers *int
	if req.Leechers != nil {
		total := *req.Leechers
		if req.Seeders != nil {
			total += *req.Seeders
		}
		peers = &total
	}

	return domain.ReleaseInfo{
		GUID:         strings.TrimSpace(req.GUID),
		Title:        strings.TrimSpace(req.Title),
		Size:         req.Size,
		DownloadURL:  strings.TrimSpace(req.DownloadURL),
		InfoURL:      strings.TrimSpace(req.InfoURL),
		CommentURL:   strings.TrimSpace(req.CommentURL),
		IndexerID:    req.IndexerID,
		Indexer:      strings.TrimSpace(req.Indexer),
		Protocol:     proto,
		TMDBID:       req.TMDBID,
		IMDbID:       imdbStr,
		PublishDate:  pubDate,
		Languages:    langs,
		IndexerFlags: domain.IndexerFlag(req.IndexerFlags),
		MagnetURL:    strings.TrimSpace(req.MagnetURL),
		InfoHash:     strings.TrimSpace(req.InfoHash),
		Seeders:      req.Seeders,
		Peers:        peers,
	}
}

func decisionToReleaseResource(
	d decision.Decision,
	weight int,
	qDefs map[int]domain.QualityDefinition,
	historyByGUID map[string][]domain.HistoryEvent,
	now time.Time,
) ReleaseResource {
	rel := d.Candidate.Release
	qm := qualityModelToResource(d.Candidate.Parsed.Quality)

	qWeight := qm.Quality.ID
	if qd, ok := qDefs[qm.Quality.ID]; ok {
		qWeight = qd.Weight
	}

	cfs := make([]CustomFormatResource, 0, len(d.Candidate.MatchedCustomFormats))
	for _, cf := range d.Candidate.MatchedCustomFormats {
		cfs = append(cfs, customFormatToResource(cf))
	}

	movieTitles := make([]string, len(d.Candidate.Parsed.MovieTitles))
	copy(movieTitles, d.Candidate.Parsed.MovieTitles)

	langs := d.Candidate.EffectiveLanguages()
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}

	rejections := make([]string, 0, len(d.Rejections))
	for _, r := range d.Rejections {
		rejections = append(rejections, r.Reason)
	}

	var movieIDPtr *int64
	if d.Candidate.Movie != nil && d.Candidate.Movie.ID > 0 {
		id := d.Candidate.Movie.ID
		movieIDPtr = &id
	}

	var age int
	var ageHours, ageMinutes float64
	if !rel.PublishDate.IsZero() {
		dur := now.Sub(rel.PublishDate)
		if dur < 0 {
			dur = 0
		}
		age = int(dur.Hours() / 24)
		ageHours = dur.Hours()
		ageMinutes = dur.Minutes()
	}

	imdbInt := 0
	if normIMDb := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rel.IMDbID)), "tt"); normIMDb != "" {
		if v, err := strconv.Atoi(normIMDb); err == nil {
			imdbInt = v
		}
	}

	var leechers *int
	if rel.Peers != nil {
		l := *rel.Peers
		if rel.Seeders != nil {
			l -= *rel.Seeders
		}
		if l < 0 {
			l = 0
		}
		leechers = &l
	}

	proto := string(rel.Protocol)
	if !rel.Protocol.Valid() {
		proto = string(domain.ProtocolUnknown)
	}

	var relHist *ReleaseHistoryResource
	if rel.GUID != "" && len(historyByGUID) > 0 {
		if events := historyByGUID[rel.GUID]; len(events) > 0 {
			var grabbedAt, failedAt *time.Time
			for i := range events {
				ev := events[i]
				if ev.EventType == domain.HistoryEventGrabbed && (grabbedAt == nil || ev.Date.After(*grabbedAt)) {
					t := ev.Date
					grabbedAt = &t
				}
				if ev.EventType == domain.HistoryEventFailed && (failedAt == nil || ev.Date.After(*failedAt)) {
					t := ev.Date
					failedAt = &t
				}
			}
			if grabbedAt != nil || failedAt != nil {
				relHist = &ReleaseHistoryResource{
					Grabbed: formatTimePtrUTC(grabbedAt),
					Failed:  formatTimePtrUTC(failedAt),
				}
			}
		}
	}

	return ReleaseResource{
		GUID:                rel.GUID,
		Quality:             &qm,
		CustomFormats:       cfs,
		CustomFormatScore:   d.Candidate.CustomFormatScore,
		History:             relHist,
		QualityWeight:       qWeight,
		Age:                 age,
		AgeHours:            ageHours,
		AgeMinutes:          ageMinutes,
		Size:                rel.Size,
		IndexerID:           rel.IndexerID,
		Indexer:             rel.Indexer,
		ReleaseGroup:        d.Candidate.Parsed.ReleaseGroup,
		ReleaseHash:         d.Candidate.Parsed.ReleaseHash,
		Title:               rel.Title,
		MovieTitles:         movieTitles,
		Languages:           languagesToDTO(langs),
		MappedMovieID:       movieIDPtr,
		Approved:            d.Approved,
		TemporarilyRejected: d.TemporarilyRejected,
		Rejected:            !d.Approved,
		TMDBID:              rel.TMDBID,
		IMDbID:              imdbInt,
		Rejections:          rejections,
		PublishDate:         formatTimeUTC(rel.PublishDate),
		CommentURL:          rel.CommentURL,
		DownloadURL:         rel.DownloadURL,
		InfoURL:             rel.InfoURL,
		DownloadAllowed:     d.Candidate.DownloadAllowed,
		ReleaseWeight:       weight,
		Edition:             d.Candidate.Parsed.Edition,
		MagnetURL:           rel.MagnetURL,
		InfoHash:            rel.InfoHash,
		Seeders:             rel.Seeders,
		Leechers:            leechers,
		Protocol:            proto,
		IndexerFlags:        int(rel.IndexerFlags),
		MovieID:             movieIDPtr,
	}
}

func resolveMovieFromReleaseResource(req ReleaseResource, rel domain.ReleaseInfo, st librarySnapshot) (domain.Movie, bool) {
	if req.MovieID != nil && *req.MovieID > 0 {
		m, ok := st.movieByID[*req.MovieID]
		return m, ok
	}
	if req.MappedMovieID != nil && *req.MappedMovieID > 0 {
		m, ok := st.movieByID[*req.MappedMovieID]
		return m, ok
	}
	parsed := parser.ParseMovieTitle(rel.Title)
	var parsedVal domain.ParsedMovieInfo
	if parsed != nil {
		parsedVal = *parsed
	}
	m, _ := matchReleaseToLibraryMovieAPI(parsedVal, rel, decision.EvalContext{Movies: st.movies})
	if m == nil {
		return domain.Movie{}, false
	}
	return *m, true
}

func matchReleaseToLibraryMovieAPI(parsed domain.ParsedMovieInfo, release domain.ReleaseInfo, ctx decision.EvalContext) (*domain.Movie, error) {
	candidates := ctx.Movies
	if len(candidates) == 0 && ctx.Movie != nil {
		candidates = []domain.Movie{*ctx.Movie}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	tmdbID := release.TMDBID
	if tmdbID == 0 {
		tmdbID = parsed.TMDBID
	}
	imdbID := parser.NormalizeImdbID(release.IMDbID)
	if imdbID == "" {
		imdbID = parser.NormalizeImdbID(parsed.IMDbID)
	}

	for i := range candidates {
		m := candidates[i]
		if tmdbID > 0 && m.TMDBID == tmdbID {
			return &m, nil
		}
		if imdbID != "" && m.IMDbID != "" && strings.EqualFold(imdbID, parser.NormalizeImdbID(m.IMDbID)) {
			return &m, nil
		}
	}

	for i := range candidates {
		m := candidates[i]
		if movieMatchesTitleAndYearAPI(m, parsed) {
			return &m, nil
		}
	}
	return nil, nil
}

func movieMatchesTitleAndYearAPI(m domain.Movie, parsed domain.ParsedMovieInfo) bool {
	if parsed.Year > 0 && m.Year > 0 {
		diff := parsed.Year - m.Year
		secMatch := m.SecondaryYear != nil && absInt(parsed.Year-*m.SecondaryYear) <= 1
		if (diff < -1 || diff > 1) && !secMatch {
			return false
		}
	}

	targets := make([]string, 0, 3+len(m.AlternateTitles)*2)
	addTarget := func(t string) {
		norm := parser.NormalizeTitle(t)
		if norm != "" {
			targets = append(targets, norm)
		}
	}
	addTarget(m.Title)
	addTarget(m.OriginalTitle)
	addTarget(m.CleanTitle)
	for _, at := range m.AlternateTitles {
		addTarget(at.Title)
		addTarget(at.CleanTitle)
	}

	for _, pt := range parsed.MovieTitles {
		norm := parser.NormalizeTitle(pt)
		if norm != "" && slices.Contains(targets, norm) {
			return true
		}
	}
	return false
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func populateExistingFileEvalContext(evalCtx *decision.EvalContext, movie domain.Movie, mf domain.MovieFile) {
	mfCopy := mf
	evalCtx.ExistingFile = &mfCopy
	evalCtx.ExistingFileLanguages = mf.Languages
	if len(evalCtx.CustomFormats) > 0 {
		input := customformat.NewInputFromMovieFile(movie, mf)
		if matched, err := evalCtx.FormatEvaluator.Calculate(evalCtx.CustomFormats, input); err == nil {
			evalCtx.ExistingFileCustomFormats = matched
			if prof, ok := evalCtx.QualityProfiles[movie.QualityProfileID]; ok {
				evalCtx.ExistingFileCustomFormatScore = customformat.Score(prof, matched)
			}
		}
	}
}

type librarySnapshot struct {
	movies      []domain.Movie
	movieByID   map[int64]domain.Movie
	movieFiles  map[int64]domain.MovieFile
	profiles    map[int64]domain.QualityProfile
	definitions map[int]domain.QualityDefinition
	formats     []domain.CustomFormat
}

type evalState struct {
	librarySnapshot
	indexerList   []domain.IndexerConfig
	indexers      map[int64]domain.IndexerConfig
	history       []domain.HistoryEvent
	historyByGUID map[string][]domain.HistoryEvent
	blocklist     []domain.BlocklistItem
	mediaMgmt     decision.MediaManagementConfig
	delayProfiles []decision.DelayProfile
	releaseProfs  []decision.ReleaseProfile
	now           time.Time
	blocked       map[int64]time.Time
}

func (st evalState) buildEvalContext(isSearch, isUserInvoked, isInteractive, isPushed bool) decision.EvalContext {
	ctx := decision.DefaultEvalContext()
	ctx.QualityProfiles = st.profiles
	ctx.QualityDefinitions = st.definitions
	ctx.CustomFormats = st.formats
	ctx.FormatEvaluator = customformat.NewEvaluator()
	ctx.Movies = st.movies
	ctx.History = st.history
	ctx.Blocklist = st.blocklist
	ctx.Indexers = st.indexers
	ctx.BlockedIndexers = st.blocked
	ctx.MediaManagement = st.mediaMgmt
	if len(st.delayProfiles) > 0 {
		ctx.DelayProfiles = st.delayProfiles
	}
	if len(st.releaseProfs) > 0 {
		ctx.ReleaseRestrictions = st.releaseProfs
	}
	ctx.Now = st.now
	ctx.IsSearch = isSearch
	ctx.IsUserInvokedSearch = isUserInvoked
	ctx.IsInteractive = isInteractive
	ctx.IsPushedRelease = isPushed
	return ctx
}

func (s *Server) loadLibrarySnapshot(ctx context.Context) (librarySnapshot, error) {
	q := s.store.ReadQueries()

	movieRows, err := q.ListMovies(ctx)
	if err != nil {
		return librarySnapshot{}, fmt.Errorf("list movies: %w", err)
	}
	altRows, err := q.ListAllMovieAltTitles(ctx)
	if err != nil {
		return librarySnapshot{}, fmt.Errorf("list movie alt titles: %w", err)
	}
	tagRows, err := q.ListAllMovieTags(ctx)
	if err != nil {
		return librarySnapshot{}, fmt.Errorf("list movie tags: %w", err)
	}
	fileRows, err := q.ListMovieFiles(ctx)
	if err != nil {
		return librarySnapshot{}, fmt.Errorf("list movie files: %w", err)
	}
	profiles, err := s.loadQualityProfilesMap(ctx)
	if err != nil {
		return librarySnapshot{}, err
	}
	defs, err := s.loadQualityDefinitionsMap(ctx)
	if err != nil {
		return librarySnapshot{}, err
	}
	cfs, err := s.loadCustomFormatsList(ctx)
	if err != nil {
		return librarySnapshot{}, err
	}

	altsByMovie := make(map[int64][]domain.MovieAltTitle)
	for _, at := range altRows {
		altsByMovie[at.MovieID] = append(altsByMovie[at.MovieID], domain.MovieAltTitle{
			ID:         at.ID,
			MovieID:    at.MovieID,
			SourceType: domain.AltTitleSource(at.SourceType),
			Title:      at.Title,
			CleanTitle: at.CleanTitle,
		})
	}

	tagsByMovie := make(map[int64][]int64)
	for _, mt := range tagRows {
		tagsByMovie[mt.MovieID] = append(tagsByMovie[mt.MovieID], mt.TagID)
	}

	filesByMovie := make(map[int64]domain.MovieFile)
	for _, fr := range fileRows {
		mf, convErr := movieFileFromSQLCRow(fr)
		if convErr != nil {
			return librarySnapshot{}, convErr
		}
		filesByMovie[mf.MovieID] = mf
	}

	movies := make([]domain.Movie, 0, len(movieRows))
	movieByID := make(map[int64]domain.Movie, len(movieRows))
	for _, row := range movieRows {
		m, convErr := movieFromSQLCRow(row)
		if convErr != nil {
			return librarySnapshot{}, convErr
		}
		if alts := altsByMovie[row.ID]; len(alts) > 0 {
			m.AlternateTitles = alts
		}
		if tags := tagsByMovie[row.ID]; len(tags) > 0 {
			m.Tags = tags
		}
		if mf, ok := filesByMovie[row.ID]; ok {
			fid := mf.ID
			m.MovieFileID = &fid
		}
		movies = append(movies, m)
		movieByID[m.ID] = m
	}

	return librarySnapshot{
		movies:      movies,
		movieByID:   movieByID,
		movieFiles:  filesByMovie,
		profiles:    profiles,
		definitions: defs,
		formats:     cfs,
	}, nil
}

func (s *Server) loadEvalState(ctx context.Context) (evalState, error) {
	libSnap, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		return evalState{}, err
	}
	idxList, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return evalState{}, err
	}
	histList, err := s.loadHistoryList(ctx, 10000)
	if err != nil {
		return evalState{}, err
	}
	blkList, err := s.loadBlocklistList(ctx, 10000)
	if err != nil {
		return evalState{}, err
	}

	histByGUID := make(map[string][]domain.HistoryEvent)
	for _, ev := range histList {
		if g := strings.TrimSpace(ev.Data["guid"]); g != "" {
			histByGUID[g] = append(histByGUID[g], ev)
		}
	}

	mediaMgmt := decision.DefaultMediaManagementConfig()
	if row, err := s.store.ReadQueries().GetSetting(ctx, "mediamanagement"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		_ = json.Unmarshal([]byte(row.ValueJson), &mediaMgmt)
	}
	var delayProfiles []decision.DelayProfile
	if row, err := s.store.ReadQueries().GetSetting(ctx, "delay_profiles"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		_ = json.Unmarshal([]byte(row.ValueJson), &delayProfiles)
	}
	var releaseProfs []decision.ReleaseProfile
	if row, err := s.store.ReadQueries().GetSetting(ctx, "release_profiles"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		_ = json.Unmarshal([]byte(row.ValueJson), &releaseProfs)
	}

	blocked := make(map[int64]time.Time)
	if s.service != nil && s.service.BackoffTracker() != nil {
		bt := s.service.BackoffTracker()
		for id := range idxMap {
			if isBlocked, until := bt.IsBlocked(id); isBlocked {
				blocked[id] = until
			}
		}
	}

	return evalState{
		librarySnapshot: libSnap,
		indexerList:     idxList,
		indexers:        idxMap,
		history:         histList,
		historyByGUID:   histByGUID,
		blocklist:       blkList,
		mediaMgmt:       mediaMgmt,
		delayProfiles:   delayProfiles,
		releaseProfs:    releaseProfs,
		now:             s.nowFn().UTC(),
		blocked:         blocked,
	}, nil
}

func (s *Server) loadIndexers(ctx context.Context) ([]domain.IndexerConfig, map[int64]domain.IndexerConfig, error) {
	rows, err := s.store.ReadQueries().ListIndexers(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list indexers: %w", err)
	}
	list := make([]domain.IndexerConfig, 0, len(rows))
	byID := make(map[int64]domain.IndexerConfig, len(rows))
	for _, r := range rows {
		cfg, cerr := indexerFromSQLC(r)
		if cerr != nil {
			return nil, nil, cerr
		}
		list = append(list, cfg)
		byID[cfg.ID] = cfg
	}
	return list, byID, nil
}

func (s *Server) getIndexer(ctx context.Context, id int64) (domain.IndexerConfig, error) {
	row, err := s.store.ReadQueries().GetIndexer(ctx, id)
	if err != nil {
		return domain.IndexerConfig{}, err
	}
	return indexerFromSQLC(row)
}

func indexerFromSQLC(r sqlc.Indexer) (domain.IndexerConfig, error) {
	kind := domain.IndexerKind(r.Kind)
	settings, err := domain.UnmarshalIndexerSettings(kind, []byte(r.SettingsJson))
	if err != nil {
		return domain.IndexerConfig{}, fmt.Errorf("unmarshal indexer %d settings: %w", r.ID, err)
	}
	tags, err := decodeTagSlice(r.TagsJson)
	if err != nil {
		return domain.IndexerConfig{}, fmt.Errorf("unmarshal indexer %d tags: %w", r.ID, err)
	}
	return domain.IndexerConfig{
		ID:                      r.ID,
		Kind:                    kind,
		Name:                    r.Name,
		Enabled:                 r.Enabled != 0,
		EnableRSS:               r.EnableRss != 0,
		EnableAutomaticSearch:   r.EnableAutomaticSearch != 0,
		EnableInteractiveSearch: r.EnableInteractiveSearch != 0,
		Priority:                int(r.Priority),
		Tags:                    tags,
		Settings:                settings,
	}, nil
}

func movieFromSQLCRow(row sqlc.Movie) (domain.Movie, error) {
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
	addedAt, _ := parseTimestampStr(row.AddedAt)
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
		InCinemas:           parseNullTimestampStr(row.InCinemas),
		PhysicalRelease:     parseNullTimestampStr(row.PhysicalRelease),
		DigitalRelease:      parseNullTimestampStr(row.DigitalRelease),
		AddedAt:             addedAt,
		LastInfoSync:        parseNullTimestampStr(row.LastInfoSync),
		LastSearchTime:      parseNullTimestampStr(row.LastSearchTime),
	}, nil
}

func movieFileFromSQLCRow(row sqlc.MovieFile) (domain.MovieFile, error) {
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
	addedAt, _ := parseTimestampStr(row.DateAdded)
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

func writeProviderError(w http.ResponseWriter, err error, redactor *config.Redactor) {
	var pve *ProviderValidationError
	if errors.As(err, &pve) {
		writeValidationErrors(w, http.StatusBadRequest, pve.Failures, redactor)
		return
	}
	writeError(w, http.StatusBadRequest, err.Error(), redactor)
}

func runTestAllEntry(id int64, err error, redactor *config.Redactor) ProviderTestAllResult {
	if err == nil {
		return ProviderTestAllResult{
			ID:                 id,
			IsValid:            true,
			ValidationFailures: []ProviderTestAllFailure{},
		}
	}
	msg := err.Error()
	if redactor != nil {
		msg = redactor.RedactString(msg)
	}
	return ProviderTestAllResult{
		ID:      id,
		IsValid: false,
		ValidationFailures: []ProviderTestAllFailure{{
			ErrorMessage: msg,
			Severity:     "error",
		}},
	}
}

func marshalProviderPayloads(settings any, tags []int64) (string, string, error) {
	sBytes, err := json.Marshal(settings)
	if err != nil {
		return "", "", fmt.Errorf("marshal settings: %w", err)
	}
	if tags == nil {
		tags = []int64{}
	}
	tBytes, err := json.Marshal(tags)
	if err != nil {
		return "", "", fmt.Errorf("marshal tags: %w", err)
	}
	return string(sBytes), string(tBytes), nil
}

func decodeTagSlice(raw string) ([]int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return []int64{}, nil
	}
	var out []int64
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, err
	}
	if out == nil {
		return []int64{}, nil
	}
	return out, nil
}

func applyTagsUpdate(existing, incoming []int64, mode string) []int64 {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "add":
		seen := make(map[int64]struct{}, len(existing))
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
	default: // "replace"
		out := make([]int64, len(incoming))
		copy(out, incoming)
		return out
	}
}

func boolToInt64(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

func (s *Server) loadProxyTagSet(ctx context.Context) map[int64]struct{} {
	rows, err := s.store.ReadQueries().ListIndexerProxies(ctx)
	if err != nil || len(rows) == 0 {
		return nil
	}
	out := make(map[int64]struct{})
	for _, r := range rows {
		var tags []int64
		if strings.TrimSpace(r.TagsJson) != "" && json.Unmarshal([]byte(r.TagsJson), &tags) == nil {
			for _, tid := range tags {
				out[tid] = struct{}{}
			}
		}
	}
	return out
}

func indexerMatchesMediaTags(indexerTags, mediaTags []int64, proxyTags map[int64]struct{}) bool {
	if len(indexerTags) == 0 {
		return true
	}
	var restrict []int64
	for _, tid := range indexerTags {
		if _, isProxy := proxyTags[tid]; isProxy {
			continue
		}
		restrict = append(restrict, tid)
	}
	if len(restrict) == 0 {
		return true
	}
	return slicesOverlapInt64(restrict, mediaTags)
}

func slicesOverlapInt64(a, b []int64) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func parseTimestampStr(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	return t.UTC(), err
}

func parseNullTimestampStr(ns sql.NullString) *time.Time {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil
	}
	t, err := parseTimestampStr(ns.String)
	if err != nil {
		return nil
	}
	return &t
}
