package v3

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

func (s *Server) registerCommandRoutes() {
	s.mux.HandleFunc("GET /api/v3/command", s.handleListCommands)
	s.mux.HandleFunc("POST /api/v3/command", s.handlePostCommand)
	s.mux.HandleFunc("GET /api/v3/command/{id}", s.handleGetCommand)
	s.mux.HandleFunc("DELETE /api/v3/command/{id}", s.handleDeleteCommand)
}

func (s *Server) handleListCommands(w http.ResponseWriter, r *http.Request) {
	if s.commandRunner == nil {
		writeJSON(w, http.StatusOK, []CommandResource{})
		return
	}
	cmds, err := s.commandRunner.ListCommands(r.Context(), 100, 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]CommandResource, 0, len(cmds))
	for _, cmd := range cmds {
		out = append(out, commandToResource(cmd))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetCommand(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusNotFound, "Command not found", s.redactor)
		return
	}
	if s.commandRunner == nil {
		writeError(w, http.StatusNotFound, "Command not found", s.redactor)
		return
	}
	cmd, err := s.commandRunner.GetCommand(r.Context(), id)
	if err != nil {
		if errors.Is(err, scheduler.ErrCommandNotFound) {
			writeError(w, http.StatusNotFound, "Command not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, commandToResource(cmd))
}

func (s *Server) handlePostCommand(w http.ResponseWriter, r *http.Request) {
	if s.commandRunner == nil {
		writeError(w, http.StatusServiceUnavailable, "Command runner is not configured", s.redactor)
		return
	}

	rawBytes, err := readJSONBodyBytes(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	var req CommandPostRequest
	if err := json.Unmarshal(rawBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err), s.redactor)
		return
	}
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &rawObj); err != nil || rawObj == nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object", s.redactor)
		return
	}

	trimmedName := strings.TrimSpace(req.Name)
	if trimmedName == "" {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "name",
			ErrorMessage: "Name must not be empty",
			Severity:     "error",
		}}, s.redactor)
		return
	}

	canonicalName, body, ok := buildCommandPayload(trimmedName, req, rawObj)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("unknown command %q", trimmedName), s.redactor)
		return
	}

	cmd, err := s.commandRunner.Enqueue(r.Context(), scheduler.EnqueueCommandRequest{
		Name:    canonicalName,
		Body:    body,
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		if errors.Is(err, scheduler.ErrUnknownCommand) {
			writeError(w, http.StatusNotFound, err.Error(), s.redactor)
			return
		}
		if errors.Is(err, scheduler.ErrCommandConflict) {
			writeError(w, http.StatusConflict, err.Error(), s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	w.Header().Set("Location", fmt.Sprintf("/api/v3/command/%d", cmd.ID))
	writeJSON(w, http.StatusCreated, commandToResource(cmd))
}

func (s *Server) handleDeleteCommand(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusNotFound, "Command not found", s.redactor)
		return
	}
	if s.commandRunner == nil {
		writeError(w, http.StatusNotFound, "Command not found", s.redactor)
		return
	}
	if _, err := s.commandRunner.AbortCommand(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, scheduler.ErrCommandNotFound):
			writeError(w, http.StatusNotFound, "Command not found", s.redactor)
		case errors.Is(err, domain.ErrInvalidStateTransition):
			writeError(w, http.StatusConflict, err.Error(), s.redactor)
		default:
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		}
		return
	}
	w.WriteHeader(http.StatusOK)
}

func readJSONBodyBytes(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("request body is empty")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}
	if int64(len(body)) > maxJSONBodyBytes {
		return nil, fmt.Errorf("request body exceeds %d bytes", maxJSONBodyBytes)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("request body is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var anyVal any
	if err := dec.Decode(&anyVal); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens after JSON value")
	}
	return trimmed, nil
}

func buildCommandPayload(name string, req CommandPostRequest, rawObj map[string]json.RawMessage) (string, any, bool) {
	_ = rawObj
	movieIDs := append([]int64(nil), req.MovieIDs...)
	if len(movieIDs) == 0 && req.MovieID > 0 {
		movieIDs = []int64{req.MovieID}
	}

	switch strings.ToLower(strings.TrimSpace(name)) {
	case strings.ToLower(scheduler.CommandMoviesSearch):
		return scheduler.CommandMoviesSearch, scheduler.MoviesSearchBody{
			MovieIDs: movieIDs,
		}, true
	case strings.ToLower(scheduler.CommandRefreshMovie):
		return scheduler.CommandRefreshMovie, scheduler.RefreshMovieBody{
			MovieID:  req.MovieID,
			MovieIDs: req.MovieIDs,
		}, true
	case strings.ToLower(scheduler.CommandRescanMovie):
		return scheduler.CommandRescanMovie, scheduler.RescanMovieBody{
			MovieID:  req.MovieID,
			MovieIDs: req.MovieIDs,
		}, true
	case strings.ToLower(scheduler.CommandRssSync):
		return scheduler.CommandRssSync, nil, true
	case strings.ToLower(scheduler.CommandRenameFiles):
		return scheduler.CommandRenameFiles, scheduler.RenameFilesBody{
			MovieID: req.MovieID,
			Files:   append([]int64(nil), req.Files...),
		}, true
	case strings.ToLower(scheduler.CommandRenameMovie):
		return scheduler.CommandRenameMovie, scheduler.RenameMovieBody{
			MovieIDs: movieIDs,
		}, true
	case strings.ToLower(scheduler.CommandDownloadedMoviesScan):
		return scheduler.CommandDownloadedMoviesScan, scheduler.DownloadedMoviesScanBody{
			Path:             strings.TrimSpace(req.Path),
			DownloadClientID: req.DownloadClientID,
			ImportMode:       strings.TrimSpace(req.ImportMode),
		}, true
	case strings.ToLower(scheduler.CommandRefreshMonitoredDownloads):
		return scheduler.CommandRefreshMonitoredDownloads, nil, true
	case strings.ToLower(scheduler.CommandHousekeeping):
		return scheduler.CommandHousekeeping, nil, true
	default:
		return "", nil, false
	}
}
