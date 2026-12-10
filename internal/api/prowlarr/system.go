package prowlarr

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// SystemStatusResource matches Prowlarr's /api/v1/system/status payload.
type SystemStatusResource struct {
	AppName                string `json:"appName"`
	InstanceName           string `json:"instanceName"`
	Version                string `json:"version"`
	BuildTime              string `json:"buildTime"`
	IsDebug                bool   `json:"isDebug"`
	IsProduction           bool   `json:"isProduction"`
	IsAdmin                bool   `json:"isAdmin"`
	IsUserInteractive      bool   `json:"isUserInteractive"`
	StartupPath            string `json:"startupPath"`
	AppData                string `json:"appData"`
	OSName                 string `json:"osName"`
	OSVersion              string `json:"osVersion"`
	IsNetCore              bool   `json:"isNetCore"`
	IsLinux                bool   `json:"isLinux"`
	IsOsx                  bool   `json:"isOsx"`
	IsWindows              bool   `json:"isWindows"`
	IsDocker               bool   `json:"isDocker"`
	Mode                   string `json:"mode"`
	Branch                 string `json:"branch"`
	DatabaseType           string `json:"databaseType"`
	DatabaseVersion        string `json:"databaseVersion"`
	Authentication         string `json:"authentication"`
	MigrationVersion       int    `json:"migrationVersion"`
	URLBase                string `json:"urlBase"`
	RuntimeVersion         string `json:"runtimeVersion"`
	RuntimeName            string `json:"runtimeName"`
	StartTime              string `json:"startTime"`
	PackageVersion         string `json:"packageVersion"`
	PackageAuthor          string `json:"packageAuthor"`
	PackageUpdateMechanism string `json:"packageUpdateMechanism"`
	AppDataWritable        bool   `json:"appDataWritable"`
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /ping", s.handlePing)
	s.mux.HandleFunc("HEAD /ping", s.handlePing)
	s.mux.HandleFunc("GET /api/v1/system/status", s.handleSystemStatus)
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/tag", s.handleListTags)
	s.mux.HandleFunc("POST /api/v1/tag", s.handleCreateTag)
	s.mux.HandleFunc("DELETE /api/v1/tag/{id}", s.handleDeleteTag)

	s.registerIndexerRoutes()
	s.registerProxyRoutes()
	s.registerSearchAndTorznabRoutes()

	s.mux.HandleFunc("/", s.handleFallback)
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "OK"})
}

func (s *Server) handleSystemStatus(w http.ResponseWriter, _ *http.Request) {
	wd, err := os.Getwd()
	if err != nil {
		wd = "/"
	}
	res := SystemStatusResource{
		AppName:                "Prowlarr",
		InstanceName:           s.instanceName,
		Version:                s.version,
		BuildTime:              s.startTime.UTC().Format("2006-01-02T15:04:05Z"),
		IsDebug:                false,
		IsProduction:           true,
		IsAdmin:                true,
		IsUserInteractive:      false,
		StartupPath:            wd,
		AppData:                wd,
		OSName:                 runtime.GOOS,
		OSVersion:              runtime.GOOS + "-" + runtime.GOARCH,
		IsNetCore:              true,
		IsLinux:                runtime.GOOS == "linux",
		IsOsx:                  runtime.GOOS == "darwin",
		IsWindows:              runtime.GOOS == "windows",
		IsDocker:               false,
		Mode:                   "console",
		Branch:                 "master",
		DatabaseType:           "sqlite",
		DatabaseVersion:        "3.45.0",
		Authentication:         "forms",
		MigrationVersion:       1,
		URLBase:                s.urlBase,
		RuntimeVersion:         "8.0.0",
		RuntimeName:            ".NET",
		StartTime:              s.startTime.UTC().Format("2006-01-02T15:04:05Z"),
		PackageVersion:         s.version,
		PackageAuthor:          "Telecine",
		PackageUpdateMechanism: "builtIn",
		AppDataWritable:        true,
	}
	writeJSON(w, http.StatusOK, res)
}

type tagResource struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []map[string]any{})
}

func (s *Server) handleListTags(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ReadQueries().ListTags(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]tagResource, 0, len(rows))
	for _, row := range rows {
		out = append(out, tagResource{ID: row.ID, Label: row.Label})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateTag(w http.ResponseWriter, r *http.Request) {
	var req tagResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	label := strings.ToLower(strings.TrimSpace(req.Label))
	if label == "" {
		writeError(w, http.StatusBadRequest, "tag label is required", s.redactor)
		return
	}
	if existing, err := s.store.ReadQueries().GetTagByLabel(r.Context(), label); err == nil {
		writeJSON(w, http.StatusCreated, tagResource{ID: existing.ID, Label: existing.Label})
		return
	}
	created, err := s.store.WriteQueries().CreateTag(r.Context(), label)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, tagResource{ID: created.ID, Label: created.Label})
}

func (s *Server) handleDeleteTag(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid tag id", s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetTag(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "tag not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteTag(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) handleFallback(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api") {
		writeError(w, http.StatusNotFound, "Not found", s.redactor)
		return
	}
	writeError(w, http.StatusNotFound, "Not found", s.redactor)
}
