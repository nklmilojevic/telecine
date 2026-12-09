package v3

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

func (s *Server) registerNotificationRoutes() {
	s.mux.HandleFunc("GET /api/v3/notification", s.handleListNotifications)
	s.mux.HandleFunc("POST /api/v3/notification", s.handleCreateNotification)
	s.mux.HandleFunc("GET /api/v3/notification/schema", s.handleNotificationSchema)
	s.mux.HandleFunc("POST /api/v3/notification/test", s.handleTestNotification)
	s.mux.HandleFunc("POST /api/v3/notification/testall", s.handleTestAllNotifications)
	s.mux.HandleFunc("GET /api/v3/notification/{id}", s.handleGetNotification)
	s.mux.HandleFunc("PUT /api/v3/notification/{id}", s.handleUpdateNotification)
	s.mux.HandleFunc("DELETE /api/v3/notification/{id}", s.handleDeleteNotification)
}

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
		ex, err := s.getNotification(r.Context(), req.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		if err == nil {
			existing = &ex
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
