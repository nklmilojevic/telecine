package v3

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// DownloadClientBulkResource matches Radarr's DownloadClientBulkResource schema.
type DownloadClientBulkResource struct {
	IDs                      []int64 `json:"ids"`
	Tags                     []int64 `json:"tags"`
	ApplyTags                string  `json:"applyTags"`
	Enable                   *bool   `json:"enable,omitempty"`
	Priority                 *int    `json:"priority,omitempty"`
	RemoveCompletedDownloads *bool   `json:"removeCompletedDownloads,omitempty"`
	RemoveFailedDownloads    *bool   `json:"removeFailedDownloads,omitempty"`
}

func (s *Server) registerDownloadRoutes() {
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

	s.mux.HandleFunc("GET /api/v3/remotepathmapping", s.handleListRemotePathMappings)
	s.mux.HandleFunc("POST /api/v3/remotepathmapping", s.handleCreateRemotePathMapping)
	s.mux.HandleFunc("GET /api/v3/remotepathmapping/{id}", s.handleGetRemotePathMapping)
	s.mux.HandleFunc("PUT /api/v3/remotepathmapping/{id}", s.handleUpdateRemotePathMapping)
	s.mux.HandleFunc("DELETE /api/v3/remotepathmapping/{id}", s.handleDeleteRemotePathMapping)
}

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
		ex, err := s.getDownloadClient(r.Context(), req.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		if err == nil {
			existing = &ex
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
	err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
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
	})
	if err != nil {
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

func (s *Server) handleListRemotePathMappings(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ReadQueries().ListRemotePathMappings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]RemotePathMappingResource, 0, len(rows))
	for _, row := range rows {
		out = append(out, remotePathMappingToResource(row))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetRemotePathMapping(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	row, err := s.store.ReadQueries().GetRemotePathMapping(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Remote path mapping not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, remotePathMappingToResource(row))
}

func (s *Server) handleCreateRemotePathMapping(w http.ResponseWriter, r *http.Request) {
	var req RemotePathMappingResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if failures := validateRemotePathMapping(req); len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}
	created, err := s.store.WriteQueries().CreateRemotePathMapping(r.Context(), sqlc.CreateRemotePathMappingParams{
		Host:       strings.TrimSpace(req.Host),
		RemotePath: strings.TrimSpace(req.RemotePath),
		LocalPath:  strings.TrimSpace(req.LocalPath),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, remotePathMappingToResource(created))
}

func (s *Server) handleUpdateRemotePathMapping(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetRemotePathMapping(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Remote path mapping not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var req RemotePathMappingResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if failures := validateRemotePathMapping(req); len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	updated, err := s.store.WriteQueries().UpdateRemotePathMapping(r.Context(), sqlc.UpdateRemotePathMappingParams{
		Host:       strings.TrimSpace(req.Host),
		RemotePath: strings.TrimSpace(req.RemotePath),
		LocalPath:  strings.TrimSpace(req.LocalPath),
		ID:         id,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, remotePathMappingToResource(updated))
}

func (s *Server) handleDeleteRemotePathMapping(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetRemotePathMapping(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Remote path mapping not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteRemotePathMapping(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func validateRemotePathMapping(req RemotePathMappingResource) []ValidationFailure {
	var failures []ValidationFailure
	if strings.TrimSpace(req.Host) == "" {
		failures = append(failures, ValidationFailure{
			PropertyName:   "host",
			ErrorMessage:   "Host is required",
			AttemptedValue: req.Host,
		})
	}
	if strings.TrimSpace(req.RemotePath) == "" {
		failures = append(failures, ValidationFailure{
			PropertyName:   "remotePath",
			ErrorMessage:   "RemotePath is required",
			AttemptedValue: req.RemotePath,
		})
	}
	if strings.TrimSpace(req.LocalPath) == "" {
		failures = append(failures, ValidationFailure{
			PropertyName:   "localPath",
			ErrorMessage:   "LocalPath is required",
			AttemptedValue: req.LocalPath,
		})
	}
	return failures
}

func remotePathMappingToResource(row sqlc.RemotePathMapping) RemotePathMappingResource {
	return RemotePathMappingResource{
		ID:         row.ID,
		Host:       row.Host,
		RemotePath: row.RemotePath,
		LocalPath:  row.LocalPath,
	}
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
