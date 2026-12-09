package prowlarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// IndexerProxyResource matches Prowlarr's /api/v1/indexerproxy JSON contract.
type IndexerProxyResource struct {
	ID             int64   `json:"id"`
	Name           string  `json:"name"`
	Kind           string  `json:"kind"`
	Host           string  `json:"host"`
	Port           int     `json:"port"`
	Username       string  `json:"username,omitempty"`
	Password       string  `json:"password,omitempty"`
	RequestTimeout int     `json:"requestTimeout,omitempty"`
	Tags           []int64 `json:"tags"`
}

type storedProxySettings struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	RequestTimeout int    `json:"requestTimeout,omitempty"`
}

func (s *Server) registerProxyRoutes() {
	s.mux.HandleFunc("GET /api/v1/indexerproxy", s.handleListProxies)
	s.mux.HandleFunc("POST /api/v1/indexerproxy", s.handleCreateProxy)
	s.mux.HandleFunc("GET /api/v1/indexerproxy/{id}", s.handleGetProxy)
	s.mux.HandleFunc("PUT /api/v1/indexerproxy/{id}", s.handleUpdateProxy)
	s.mux.HandleFunc("DELETE /api/v1/indexerproxy/{id}", s.handleDeleteProxy)
}

func (s *Server) handleListProxies(w http.ResponseWriter, r *http.Request) {
	proxies, err := s.loadProxies(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]IndexerProxyResource, 0, len(proxies))
	for _, p := range proxies {
		out = append(out, proxyToResource(p, true))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetProxy(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	p, err := s.getProxy(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer proxy not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, proxyToResource(p, true))
}

func (s *Server) handleCreateProxy(w http.ResponseWriter, r *http.Request) {
	var req IndexerProxyResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	req.ID = 0

	cfg, failures := proxyFromResource(req, nil)
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	settingsJSON, tagsJSON, err := marshalProxyPayloads(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	row, err := s.store.WriteQueries().CreateIndexerProxy(r.Context(), sqlc.CreateIndexerProxyParams{
		Kind:         string(cfg.Kind),
		Name:         cfg.Name,
		SettingsJson: settingsJSON,
		TagsJson:     tagsJSON,
	})
	if err != nil {
		if isUniqueConstraintErr(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "name",
				ErrorMessage:   "Should be unique",
				AttemptedValue: cfg.Name,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if s.redactor != nil {
		s.redactor.AddSecrets(cfg.Password)
	}

	created, err := proxyFromSQLC(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, proxyToResource(created, true))
}

func (s *Server) handleUpdateProxy(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	existing, err := s.getProxy(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer proxy not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var req IndexerProxyResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	req.ID = id

	cfg, failures := proxyFromResource(req, &existing)
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	settingsJSON, tagsJSON, err := marshalProxyPayloads(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	row, err := s.store.WriteQueries().UpdateIndexerProxy(r.Context(), sqlc.UpdateIndexerProxyParams{
		ID:           id,
		Kind:         string(cfg.Kind),
		Name:         cfg.Name,
		SettingsJson: settingsJSON,
		TagsJson:     tagsJSON,
	})
	if err != nil {
		if isUniqueConstraintErr(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "name",
				ErrorMessage:   "Should be unique",
				AttemptedValue: cfg.Name,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if s.redactor != nil {
		s.redactor.AddSecrets(cfg.Password)
	}

	updated, err := proxyFromSQLC(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, proxyToResource(updated, true))
}

func (s *Server) handleDeleteProxy(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetIndexerProxy(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer proxy not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteIndexerProxy(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) loadProxies(ctx context.Context) ([]domain.IndexerProxyConfig, error) {
	rows, err := s.store.ReadQueries().ListIndexerProxies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list indexer proxies: %w", err)
	}
	out := make([]domain.IndexerProxyConfig, 0, len(rows))
	for _, row := range rows {
		p, err := proxyFromSQLC(row)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *Server) getProxy(ctx context.Context, id int64) (domain.IndexerProxyConfig, error) {
	row, err := s.store.ReadQueries().GetIndexerProxy(ctx, id)
	if err != nil {
		return domain.IndexerProxyConfig{}, err
	}
	return proxyFromSQLC(row)
}

func proxyFromSQLC(row sqlc.IndexerProxy) (domain.IndexerProxyConfig, error) {
	var st storedProxySettings
	if row.SettingsJson != "" {
		if err := json.Unmarshal([]byte(row.SettingsJson), &st); err != nil {
			return domain.IndexerProxyConfig{}, fmt.Errorf("unmarshal proxy %d settings: %w", row.ID, err)
		}
	}
	var tags []int64
	if row.TagsJson != "" && row.TagsJson != "[]" {
		if err := json.Unmarshal([]byte(row.TagsJson), &tags); err != nil {
			return domain.IndexerProxyConfig{}, fmt.Errorf("unmarshal proxy %d tags: %w", row.ID, err)
		}
	}
	return domain.IndexerProxyConfig{
		ID:             row.ID,
		Kind:           domain.IndexerProxyKind(row.Kind),
		Name:           row.Name,
		Host:           st.Host,
		Port:           st.Port,
		Username:       st.Username,
		Password:       st.Password,
		RequestTimeout: st.RequestTimeout,
		Tags:           tags,
	}, nil
}

func proxyFromResource(req IndexerProxyResource, existing *domain.IndexerProxyConfig) (domain.IndexerProxyConfig, []ValidationFailure) {
	pw := req.Password
	if existing != nil {
		pw = preserveMaskedSecret(pw, existing.Password)
	}

	cfg := domain.IndexerProxyConfig{
		ID:             req.ID,
		Kind:           domain.IndexerProxyKind(strings.ToLower(strings.TrimSpace(req.Kind))),
		Name:           strings.TrimSpace(req.Name),
		Host:           strings.TrimSpace(req.Host),
		Port:           req.Port,
		Username:       req.Username,
		Password:       pw,
		RequestTimeout: req.RequestTimeout,
		Tags:           nonNilInt64s(req.Tags),
	}

	if err := cfg.Validate(); err != nil {
		return domain.IndexerProxyConfig{}, []ValidationFailure{{
			ErrorMessage: err.Error(),
		}}
	}
	return cfg, nil
}

func proxyToResource(cfg domain.IndexerProxyConfig, mask bool) IndexerProxyResource {
	return IndexerProxyResource{
		ID:             cfg.ID,
		Name:           cfg.Name,
		Kind:           string(cfg.Kind),
		Host:           cfg.Host,
		Port:           cfg.Port,
		Username:       cfg.Username,
		Password:       maskString(cfg.Password, mask),
		RequestTimeout: cfg.RequestTimeout,
		Tags:           nonNilInt64s(cfg.Tags),
	}
}

func marshalProxyPayloads(cfg domain.IndexerProxyConfig) (string, string, error) {
	st := storedProxySettings{
		Host:           cfg.Host,
		Port:           cfg.Port,
		Username:       cfg.Username,
		Password:       cfg.Password,
		RequestTimeout: cfg.RequestTimeout,
	}
	sb, err := json.Marshal(st)
	if err != nil {
		return "", "", fmt.Errorf("marshal proxy settings: %w", err)
	}
	tb, err := json.Marshal(nonNilInt64s(cfg.Tags))
	if err != nil {
		return "", "", fmt.Errorf("marshal proxy tags: %w", err)
	}
	return string(sb), string(tb), nil
}
