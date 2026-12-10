package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ProviderTestAllFailure matches Sonarr's ValidationFailure inside testall responses.
type ProviderTestAllFailure struct {
	PropertyName   string `json:"propertyName"`
	ErrorMessage   string `json:"errorMessage"`
	AttemptedValue any    `json:"attemptedValue,omitempty"`
	Severity       string `json:"severity"`
}

// ProviderTestAllResult matches Sonarr's testall response item.
type ProviderTestAllResult struct {
	ID                 int64                    `json:"id"`
	IsValid            bool                     `json:"isValid"`
	ValidationFailures []ProviderTestAllFailure `json:"validationFailures"`
}

// IndexerBulkResource matches Sonarr's IndexerBulkResource schema.
type IndexerBulkResource struct {
	IDs                     []int64 `json:"ids"`
	Tags                    []int64 `json:"tags"`
	ApplyTags               string  `json:"applyTags"`
	EnableRss               *bool   `json:"enableRss,omitempty"`
	EnableAutomaticSearch   *bool   `json:"enableAutomaticSearch,omitempty"`
	EnableInteractiveSearch *bool   `json:"enableInteractiveSearch,omitempty"`
	Priority                *int    `json:"priority,omitempty"`
}

// DownloadClientBulkResource matches Sonarr's DownloadClientBulkResource schema.
type DownloadClientBulkResource struct {
	IDs                      []int64 `json:"ids"`
	Tags                     []int64 `json:"tags"`
	ApplyTags                string  `json:"applyTags"`
	Enable                   *bool   `json:"enable,omitempty"`
	Priority                 *int    `json:"priority,omitempty"`
	RemoveCompletedDownloads *bool   `json:"removeCompletedDownloads,omitempty"`
	RemoveFailedDownloads    *bool   `json:"removeFailedDownloads,omitempty"`
}

func (s *Server) registerProviderRoutes() {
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

	s.mux.HandleFunc("GET /api/v3/downloadclient", s.handleListDownloadClients)
	s.mux.HandleFunc("POST /api/v3/downloadclient", s.handleCreateDownloadClient)
	s.mux.HandleFunc("GET /api/v3/downloadclient/schema", s.handleDownloadClientSchema)
	s.mux.HandleFunc("POST /api/v3/downloadclient/test", s.handleTestDownloadClient)
	s.mux.HandleFunc("POST /api/v3/downloadclient/testall", s.handleTestAllDownloadClients)
	s.mux.HandleFunc("PUT /api/v3/downloadclient/bulk", s.handleBulkUpdateDownloadClients)
	s.mux.HandleFunc("DELETE /api/v3/downloadclient/bulk", s.handleBulkDeleteDownloadClients)
	s.mux.HandleFunc("GET /api/v3/downloadclient/{id}", s.handleGetDownloadClient)
	s.mux.HandleFunc("PUT /api/v3/downloadclient/{id}", s.handleUpdateDownloadClient)
	s.mux.HandleFunc("DELETE /api/v3/downloadclient/{id}", s.handleDeleteDownloadClient)

	s.mux.HandleFunc("GET /api/v3/notification", s.handleListNotifications)
	s.mux.HandleFunc("POST /api/v3/notification", s.handleCreateNotification)
	s.mux.HandleFunc("GET /api/v3/notification/schema", s.handleNotificationSchema)
	s.mux.HandleFunc("POST /api/v3/notification/test", s.handleTestNotification)
	s.mux.HandleFunc("POST /api/v3/notification/testall", s.handleTestAllNotifications)
	s.mux.HandleFunc("GET /api/v3/notification/{id}", s.handleGetNotification)
	s.mux.HandleFunc("PUT /api/v3/notification/{id}", s.handleUpdateNotification)
	s.mux.HandleFunc("DELETE /api/v3/notification/{id}", s.handleDeleteNotification)
}

func writeProviderError(w http.ResponseWriter, err error, redactor *config.Redactor) {
	var pve *ProviderValidationError
	if errors.As(err, &pve) {
		writeValidationErrors(w, http.StatusBadRequest, pve.Failures, redactor)
		return
	}
	writeError(w, http.StatusBadRequest, err.Error(), redactor)
}

func marshalProviderPayloads(settings any, tags []int64) (settingsJSON, tagsJSON string, err error) {
	sb, err := json.Marshal(settings)
	if err != nil {
		return "", "", fmt.Errorf("marshal settings: %w", err)
	}
	if tags == nil {
		tags = []int64{}
	}
	tb, err := json.Marshal(tags)
	if err != nil {
		return "", "", fmt.Errorf("marshal tags: %w", err)
	}
	return string(sb), string(tb), nil
}

func runTestAllEntry(id int64, err error, redactor *config.Redactor) ProviderTestAllResult {
	if err == nil {
		return ProviderTestAllResult{ID: id, IsValid: true, ValidationFailures: []ProviderTestAllFailure{}}
	}
	return ProviderTestAllResult{
		ID:      id,
		IsValid: false,
		ValidationFailures: []ProviderTestAllFailure{{
			ErrorMessage: redactSafeError(err, redactor),
			Severity:     "error",
		}},
	}
}

// --- Indexers ---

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
		if ex, err := s.getIndexer(r.Context(), req.ID); err == nil {
			existing = &ex
		} else if !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}
	cfg, err := indexerFromResource(req, existing)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}
	test, err := s.newIndexerTester(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := test(cfg); err != nil {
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
	test, err := s.newIndexerTester(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	results := make([]ProviderTestAllResult, 0, len(items))
	for _, cfg := range items {
		results = append(results, runTestAllEntry(cfg.ID, test(cfg), s.redactor))
	}
	writeJSON(w, http.StatusOK, results)
}

func (s *Server) newIndexerTester(ctx context.Context) (func(domain.IndexerConfig) error, error) {
	var proxies []domain.IndexerProxyConfig
	if !s.customIndexerFactory {
		var err error
		proxies, err = s.loadIndexerProxies(ctx)
		if err != nil {
			return nil, err
		}
	}
	hub := s.newIndexerHub()
	return func(cfg domain.IndexerConfig) error { return hub.TestIndexer(ctx, cfg, proxies) }, nil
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
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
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
			if req.Priority != nil && *req.Priority > 0 {
				cfg.Priority = *req.Priority
			}
			if req.ApplyTags != "" || len(req.Tags) > 0 {
				cfg.Tags = applyTagsUpdate(cfg.Tags, req.Tags, req.ApplyTags)
			}
			cfg.Enabled = cfg.EnableRSS || cfg.EnableAutomaticSearch || cfg.EnableInteractiveSearch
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
	}); err != nil {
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

// --- Download Clients ---

func (s *Server) handleListDownloadClients(w http.ResponseWriter, r *http.Request) {
	items, _, err := s.loadDownloadClients(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]DownloadClientResource, 0, len(items))
	for _, cfg := range items {
		out = append(out, downloadClientToResource(cfg))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetDownloadClient(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	cfg, err := s.getDownloadClient(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Download client not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, downloadClientToResource(cfg))
}

func (s *Server) handleCreateDownloadClient(w http.ResponseWriter, r *http.Request) {
	var req DownloadClientResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	cfg, err := downloadClientFromResource(req, nil)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}
	settingsJSON, tagsJSON, err := marshalProviderPayloads(cfg.Settings, cfg.Tags)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	created, err := s.store.WriteQueries().CreateDownloadClient(r.Context(), sqlc.CreateDownloadClientParams{
		Kind:                     string(cfg.Kind),
		Name:                     cfg.Name,
		Enabled:                  boolToInt64(cfg.Enabled),
		Priority:                 int64(cfg.Priority),
		RemoveCompletedDownloads: boolToInt64(cfg.RemoveCompletedDownloads),
		RemoveFailedDownloads:    boolToInt64(cfg.RemoveFailedDownloads),
		SettingsJson:             settingsJSON,
		TagsJson:                 tagsJSON,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	outCfg, err := downloadClientFromSQLC(created)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, downloadClientToResource(outCfg))
}

func (s *Server) handleUpdateDownloadClient(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	existing, err := s.getDownloadClient(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Download client not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	var req DownloadClientResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	req.ID = id
	cfg, err := downloadClientFromResource(req, &existing)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}
	settingsJSON, tagsJSON, err := marshalProviderPayloads(cfg.Settings, cfg.Tags)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	updated, err := s.store.WriteQueries().UpdateDownloadClient(r.Context(), sqlc.UpdateDownloadClientParams{
		Kind:                     string(cfg.Kind),
		Name:                     cfg.Name,
		Enabled:                  boolToInt64(cfg.Enabled),
		Priority:                 int64(cfg.Priority),
		RemoveCompletedDownloads: boolToInt64(cfg.RemoveCompletedDownloads),
		RemoveFailedDownloads:    boolToInt64(cfg.RemoveFailedDownloads),
		SettingsJson:             settingsJSON,
		TagsJson:                 tagsJSON,
		ID:                       id,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	outCfg, err := downloadClientFromSQLC(updated)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, downloadClientToResource(outCfg))
}

func (s *Server) handleDeleteDownloadClient(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetDownloadClient(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Download client not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteDownloadClient(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) handleDownloadClientSchema(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, downloadClientSchemaResources())
}

func (s *Server) handleTestDownloadClient(w http.ResponseWriter, r *http.Request) {
	var req DownloadClientResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var existing *domain.DownloadClientConfig
	if req.ID > 0 {
		if ex, err := s.getDownloadClient(r.Context(), req.ID); err == nil {
			existing = &ex
		} else if !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}
	cfg, err := downloadClientFromResource(req, existing)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}
	if err := s.testDownloadClientConfig(r.Context(), cfg); err != nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			ErrorMessage: err.Error(),
			Severity:     "error",
		}}, s.redactor)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestAllDownloadClients(w http.ResponseWriter, r *http.Request) {
	items, _, err := s.loadDownloadClients(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	results := make([]ProviderTestAllResult, 0, len(items))
	for _, cfg := range items {
		results = append(results, runTestAllEntry(cfg.ID, s.testDownloadClientConfig(r.Context(), cfg), s.redactor))
	}
	writeJSON(w, http.StatusOK, results)
}

func (s *Server) testDownloadClientConfig(ctx context.Context, cfg domain.DownloadClientConfig) error {
	client, err := s.downloadClientFactory(cfg)
	if err != nil {
		return err
	}
	_, err = client.Test(ctx)
	return err
}

func (s *Server) handleBulkUpdateDownloadClients(w http.ResponseWriter, r *http.Request) {
	var req DownloadClientBulkResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.IDs) == 0 {
		writeJSON(w, http.StatusOK, []DownloadClientResource{})
		return
	}
	updated := make([]DownloadClientResource, 0, len(req.IDs))
	ctx := r.Context()
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range req.IDs {
			row, err := q.GetDownloadClient(ctx, id)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			cfg, err := downloadClientFromSQLC(row)
			if err != nil {
				return err
			}
			if req.Enable != nil {
				cfg.Enabled = *req.Enable
			}
			if req.Priority != nil && *req.Priority > 0 {
				cfg.Priority = *req.Priority
			}
			if req.RemoveCompletedDownloads != nil {
				cfg.RemoveCompletedDownloads = *req.RemoveCompletedDownloads
			}
			if req.RemoveFailedDownloads != nil {
				cfg.RemoveFailedDownloads = *req.RemoveFailedDownloads
			}
			if req.ApplyTags != "" || len(req.Tags) > 0 {
				cfg.Tags = applyTagsUpdate(cfg.Tags, req.Tags, req.ApplyTags)
			}
			settingsJSON, tagsJSON, err := marshalProviderPayloads(cfg.Settings, cfg.Tags)
			if err != nil {
				return err
			}
			saved, err := q.UpdateDownloadClient(ctx, sqlc.UpdateDownloadClientParams{
				Kind:                     string(cfg.Kind),
				Name:                     cfg.Name,
				Enabled:                  boolToInt64(cfg.Enabled),
				Priority:                 int64(cfg.Priority),
				RemoveCompletedDownloads: boolToInt64(cfg.RemoveCompletedDownloads),
				RemoveFailedDownloads:    boolToInt64(cfg.RemoveFailedDownloads),
				SettingsJson:             settingsJSON,
				TagsJson:                 tagsJSON,
				ID:                       id,
			})
			if err != nil {
				return err
			}
			outCfg, err := downloadClientFromSQLC(saved)
			if err != nil {
				return err
			}
			updated = append(updated, downloadClientToResource(outCfg))
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleBulkDeleteDownloadClients(w http.ResponseWriter, r *http.Request) {
	var req BulkDeleteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range req.IDs {
			if err := q.DeleteDownloadClient(ctx, id); err != nil {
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

// --- Notifications ---

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	items, err := s.loadNotifications(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]NotificationResource, 0, len(items))
	for _, cfg := range items {
		out = append(out, notificationToResource(cfg))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetNotification(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	cfg, err := s.getNotification(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Notification not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, notificationToResource(cfg))
}

func (s *Server) handleCreateNotification(w http.ResponseWriter, r *http.Request) {
	var req NotificationResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	cfg, err := notificationFromResource(req, nil)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}
	triggersJSON, settingsJSON, tagsJSON, err := marshalNotificationPayloads(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	created, err := s.store.WriteQueries().CreateNotification(r.Context(), sqlc.CreateNotificationParams{
		Kind:         string(cfg.Kind),
		Name:         cfg.Name,
		Enabled:      boolToInt64(cfg.Enabled),
		MediaScope:   string(cfg.MediaScope),
		TriggersJson: triggersJSON,
		SettingsJson: settingsJSON,
		TagsJson:     tagsJSON,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	outCfg, err := notificationFromSQLC(created)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, notificationToResource(outCfg))
}

func (s *Server) handleUpdateNotification(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	existing, err := s.getNotification(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Notification not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	var req NotificationResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	req.ID = id
	cfg, err := notificationFromResource(req, &existing)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}
	triggersJSON, settingsJSON, tagsJSON, err := marshalNotificationPayloads(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	updated, err := s.store.WriteQueries().UpdateNotification(r.Context(), sqlc.UpdateNotificationParams{
		Kind:         string(cfg.Kind),
		Name:         cfg.Name,
		Enabled:      boolToInt64(cfg.Enabled),
		MediaScope:   string(cfg.MediaScope),
		TriggersJson: triggersJSON,
		SettingsJson: settingsJSON,
		TagsJson:     tagsJSON,
		ID:           id,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	outCfg, err := notificationFromSQLC(updated)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, notificationToResource(outCfg))
}

func (s *Server) handleDeleteNotification(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetNotification(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Notification not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteNotification(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) handleNotificationSchema(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, notificationSchemaResources())
}

func (s *Server) handleTestNotification(w http.ResponseWriter, r *http.Request) {
	var req NotificationResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var existing *domain.NotificationConfig
	if req.ID > 0 {
		if ex, err := s.getNotification(r.Context(), req.ID); err == nil {
			existing = &ex
		} else if !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}
	cfg, err := notificationFromResource(req, existing)
	if err != nil {
		writeProviderError(w, err, s.redactor)
		return
	}
	if err := s.testNotificationConfig(r.Context(), cfg); err != nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			ErrorMessage: err.Error(),
			Severity:     "error",
		}}, s.redactor)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestAllNotifications(w http.ResponseWriter, r *http.Request) {
	items, err := s.loadNotifications(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	results := make([]ProviderTestAllResult, 0, len(items))
	for _, cfg := range items {
		results = append(results, runTestAllEntry(cfg.ID, s.testNotificationConfig(r.Context(), cfg), s.redactor))
	}
	writeJSON(w, http.StatusOK, results)
}

func (s *Server) testNotificationConfig(ctx context.Context, cfg domain.NotificationConfig) error {
	notifier, err := s.notifierFactory(cfg)
	if err != nil {
		return err
	}
	return notifier.Test(ctx)
}

// --- Loaders ---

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

func (s *Server) loadIndexerProxies(ctx context.Context) ([]domain.IndexerProxyConfig, error) {
	rows, err := s.store.ReadQueries().ListIndexerProxies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list indexer proxies: %w", err)
	}
	out := make([]domain.IndexerProxyConfig, 0, len(rows))
	for _, r := range rows {
		var p struct {
			Host           string `json:"host"`
			Port           int    `json:"port"`
			Username       string `json:"username"`
			Password       string `json:"password"`
			RequestTimeout int    `json:"requestTimeout"`
		}
		_ = json.Unmarshal([]byte(r.SettingsJson), &p)
		tags, _ := decodeTagSlice(r.TagsJson)
		out = append(out, domain.IndexerProxyConfig{
			ID:             r.ID,
			Kind:           domain.IndexerProxyKind(r.Kind),
			Name:           r.Name,
			Host:           p.Host,
			Port:           p.Port,
			Username:       p.Username,
			Password:       p.Password,
			RequestTimeout: p.RequestTimeout,
			Tags:           tags,
		})
	}
	return out, nil
}

func (s *Server) loadDownloadClients(ctx context.Context) ([]domain.DownloadClientConfig, map[int64]domain.DownloadClientConfig, error) {
	rows, err := s.store.ReadQueries().ListDownloadClients(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list download clients: %w", err)
	}
	list := make([]domain.DownloadClientConfig, 0, len(rows))
	byID := make(map[int64]domain.DownloadClientConfig, len(rows))
	for _, r := range rows {
		cfg, cerr := downloadClientFromSQLC(r)
		if cerr != nil {
			return nil, nil, cerr
		}
		list = append(list, cfg)
		byID[cfg.ID] = cfg
	}
	return list, byID, nil
}

func (s *Server) getDownloadClient(ctx context.Context, id int64) (domain.DownloadClientConfig, error) {
	row, err := s.store.ReadQueries().GetDownloadClient(ctx, id)
	if err != nil {
		return domain.DownloadClientConfig{}, err
	}
	return downloadClientFromSQLC(row)
}

func downloadClientFromSQLC(r sqlc.DownloadClient) (domain.DownloadClientConfig, error) {
	kind := domain.DownloadClientKind(r.Kind)
	settings, err := domain.UnmarshalDownloadClientSettings(kind, []byte(r.SettingsJson))
	if err != nil {
		return domain.DownloadClientConfig{}, fmt.Errorf("unmarshal download client %d settings: %w", r.ID, err)
	}
	tags, err := decodeTagSlice(r.TagsJson)
	if err != nil {
		return domain.DownloadClientConfig{}, fmt.Errorf("unmarshal download client %d tags: %w", r.ID, err)
	}
	return domain.DownloadClientConfig{
		ID:                       r.ID,
		Kind:                     kind,
		Name:                     r.Name,
		Enabled:                  r.Enabled != 0,
		Priority:                 int(r.Priority),
		RemoveCompletedDownloads: r.RemoveCompletedDownloads != 0,
		RemoveFailedDownloads:    r.RemoveFailedDownloads != 0,
		Tags:                     tags,
		Settings:                 settings,
	}, nil
}

func marshalNotificationPayloads(cfg domain.NotificationConfig) (triggersJSON, settingsJSON, tagsJSON string, err error) {
	trigBytes, err := json.Marshal(cfg.Triggers)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal notification triggers: %w", err)
	}
	settingsJSON, tagsJSON, err = marshalProviderPayloads(cfg.Settings, cfg.Tags)
	if err != nil {
		return "", "", "", err
	}
	return string(trigBytes), settingsJSON, tagsJSON, nil
}

func (s *Server) loadNotifications(ctx context.Context) ([]domain.NotificationConfig, error) {
	rows, err := s.store.ReadQueries().ListNotifications(ctx)
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	out := make([]domain.NotificationConfig, 0, len(rows))
	for _, r := range rows {
		cfg, cerr := notificationFromSQLC(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, cfg)
	}
	return out, nil
}

func (s *Server) getNotification(ctx context.Context, id int64) (domain.NotificationConfig, error) {
	row, err := s.store.ReadQueries().GetNotification(ctx, id)
	if err != nil {
		return domain.NotificationConfig{}, err
	}
	return notificationFromSQLC(row)
}

func notificationFromSQLC(r sqlc.Notification) (domain.NotificationConfig, error) {
	kind := domain.NotificationKind(r.Kind)
	settings, err := domain.UnmarshalNotificationSettings(kind, []byte(r.SettingsJson))
	if err != nil {
		return domain.NotificationConfig{}, fmt.Errorf("unmarshal notification %d settings: %w", r.ID, err)
	}
	var triggers domain.NotificationTriggers
	if strings.TrimSpace(r.TriggersJson) != "" {
		if err := json.Unmarshal([]byte(r.TriggersJson), &triggers); err != nil {
			return domain.NotificationConfig{}, fmt.Errorf("unmarshal notification %d triggers: %w", r.ID, err)
		}
	}
	tags, err := decodeTagSlice(r.TagsJson)
	if err != nil {
		return domain.NotificationConfig{}, fmt.Errorf("unmarshal notification %d tags: %w", r.ID, err)
	}
	return domain.NotificationConfig{
		ID:         r.ID,
		Kind:       kind,
		Name:       r.Name,
		Enabled:    r.Enabled != 0,
		MediaScope: domain.MediaType(r.MediaScope),
		Triggers:   triggers,
		Tags:       tags,
		Settings:   settings,
	}, nil
}

func slicesOverlapInt64(a, b []int64) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}
