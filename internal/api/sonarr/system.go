package sonarr

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func (s *Server) registerSystemRoutes() {
	s.mux.HandleFunc("GET /api/v3/system/status", s.handleSystemStatus)
	s.mux.HandleFunc("GET /api/v3/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v3/diskspace", s.handleDiskSpace)
	s.mux.HandleFunc("GET /api/v3/system/task", s.handleListTasks)
	s.mux.HandleFunc("GET /api/v3/system/task/{id}", s.handleGetTask)
	s.mux.HandleFunc("GET /api/v3/language", s.handleListLanguages)
	s.mux.HandleFunc("GET /api/v3/language/{id}", s.handleGetLanguage)
}

func (s *Server) handleSystemStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hostCfg, err := s.currentHostConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	instanceName := strings.TrimSpace(hostCfg.InstanceName)
	if instanceName == "" {
		instanceName = defaultInstanceName
	}

	startupPath, err := os.Getwd()
	if err != nil || strings.TrimSpace(startupPath) == "" {
		startupPath = s.cfg.DataDir
	}

	_, dockerErr := os.Stat("/.dockerenv")
	isDocker := dockerErr == nil

	nowTS := formatTimeUTC(s.startTime)

	writeJSON(w, http.StatusOK, SystemResource{
		AppName:                "Sonarr",
		InstanceName:           instanceName,
		Version:                s.version,
		BuildTime:              nowTS,
		IsDebug:                false,
		IsProduction:           true,
		IsAdmin:                false,
		IsUserInteractive:      false,
		StartupPath:            startupPath,
		AppData:                s.cfg.DataDir,
		OsName:                 runtime.GOOS,
		OsVersion:              runtime.GOARCH,
		IsNetCore:              true,
		IsLinux:                runtime.GOOS == "linux",
		IsOsx:                  runtime.GOOS == "darwin",
		IsWindows:              runtime.GOOS == "windows",
		IsDocker:               isDocker,
		IsContainerized:        isDocker,
		Mode:                   "console",
		Branch:                 "main",
		Authentication:         "none",
		SQLiteVersion:          "3",
		MigrationVersion:       1,
		URLBase:                s.urlBase,
		RuntimeVersion:         runtime.Version(),
		RuntimeName:            "go",
		StartTime:              nowTS,
		PackageVersion:         s.version,
		PackageAuthor:          "telecine",
		PackageUpdateMechanism: "builtIn",
		DatabaseVersion:        "3",
		DatabaseType:           "sqLite",
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	roots, err := s.store.ReadQueries().ListRootFoldersByMediaType(r.Context(), string(domain.MediaTypeSeries))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	checks := []HealthResource{}
	if len(roots) == 0 {
		checks = append(checks, HealthResource{
			ID:      1,
			Source:  "RootFolderCheck",
			Type:    "warning",
			Message: "No series root folders configured",
			WikiURL: "https://wiki.servarr.com/sonarr/system#missing-root-folder",
		})
		writeJSON(w, http.StatusOK, checks)
		return
	}

	for _, rf := range roots {
		if !isDirAccessible(rf.Path) {
			checks = append(checks, HealthResource{
				ID:      int64(len(checks) + 1),
				Source:  "RootFolderCheck",
				Type:    "error",
				Message: fmt.Sprintf("Missing or inaccessible root folder: %s", rf.Path),
				WikiURL: "https://wiki.servarr.com/sonarr/system#missing-root-folder",
			})
		}
	}

	writeJSON(w, http.StatusOK, checks)
}

func isDirAccessible(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	info, err := os.Stat(trimmed)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.Open(trimmed)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func (s *Server) handleDiskSpace(w http.ResponseWriter, r *http.Request) {
	roots, err := s.store.ReadQueries().ListRootFoldersByMediaType(r.Context(), string(domain.MediaTypeSeries))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	candidates := make([]string, 0, max(1, len(roots)))
	if len(roots) > 0 {
		for _, rf := range roots {
			candidates = append(candidates, rf.Path)
		}
	} else if strings.TrimSpace(s.cfg.DataDir) != "" {
		candidates = append(candidates, s.cfg.DataDir)
	}

	out := []DiskSpaceResource{}
	seenPaths := make(map[string]struct{}, len(candidates))
	seenDevs := make(map[uint64]struct{}, len(candidates))

	for _, rawPath := range candidates {
		trimmed := strings.TrimSpace(rawPath)
		if trimmed == "" {
			continue
		}
		clean := filepath.Clean(trimmed)
		if abs, aerr := filepath.Abs(clean); aerr == nil {
			clean = abs
		}
		if _, dup := seenPaths[clean]; dup {
			continue
		}
		seenPaths[clean] = struct{}{}

		info, serr := os.Stat(clean)
		if serr != nil {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			dev := uint64(st.Dev) //nolint:unconvert // Dev is int32 on darwin and uint64 on linux/amd64
			if _, dup := seenDevs[dev]; dup {
				continue
			}
			seenDevs[dev] = struct{}{}
		}

		var fs syscall.Statfs_t
		if ferr := syscall.Statfs(clean, &fs); ferr != nil {
			continue
		}
		bsize := uint64(fs.Bsize)
		freeSpace := clampMulUint64ToInt64(fs.Bavail, bsize)
		totalSpace := clampMulUint64ToInt64(fs.Blocks, bsize)

		label := filepath.Base(clean)
		if label == "" || label == "." || label == string(filepath.Separator) {
			label = clean
		}

		out = append(out, DiskSpaceResource{
			ID:         int64(len(out) + 1),
			Path:       clean,
			Label:      label,
			FreeSpace:  freeSpace,
			TotalSpace: totalSpace,
		})
	}

	writeJSON(w, http.StatusOK, out)
}

func clampMulUint64ToInt64(a, b uint64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return int64(a * b)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	if s.executor == nil {
		writeJSON(w, http.StatusOK, []TaskResource{})
		return
	}
	tasks := s.executor.ListTasks(r.Context())
	if tasks == nil {
		tasks = []TaskResource{}
	}
	writeJSON(w, http.StatusOK, tasks)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil || s.executor == nil {
		writeError(w, http.StatusNotFound, "Task not found", s.redactor)
		return
	}
	for _, t := range s.executor.ListTasks(r.Context()) {
		if t.ID == id {
			writeJSON(w, http.StatusOK, t)
			return
		}
	}
	writeError(w, http.StatusNotFound, "Task not found", s.redactor)
}

func (s *Server) handleListLanguages(w http.ResponseWriter, _ *http.Request) {
	langs := domain.AllLanguages()
	slices.SortFunc(langs, func(a, b domain.Language) int {
		aPos := a.ID > 0
		bPos := b.ID > 0
		if aPos != bPos {
			if !aPos {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	out := make([]LanguageResource, 0, len(langs))
	for _, l := range langs {
		out = append(out, LanguageResource{
			ID:        l.ID,
			Name:      l.Name,
			NameLower: strings.ToLower(l.Name),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetLanguage(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.PathValue("id"))
	id, err := strconv.Atoi(raw)
	if err != nil {
		writeError(w, http.StatusNotFound, "Language not found", s.redactor)
		return
	}
	lang, ok := domain.LanguageByID(id)
	if !ok {
		writeError(w, http.StatusNotFound, "Language not found", s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, LanguageResource{
		ID:        lang.ID,
		Name:      lang.Name,
		NameLower: strings.ToLower(lang.Name),
	})
}

func (s *Server) loadCustomFormatsList(ctx context.Context) ([]domain.CustomFormat, error) {
	rows, err := s.store.ReadQueries().ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil {
		return nil, fmt.Errorf("list custom formats: %w", err)
	}
	out := make([]domain.CustomFormat, 0, len(rows))
	for _, r := range rows {
		cf, err := customFormatFromSQLC(r)
		if err != nil {
			return nil, err
		}
		out = append(out, cf)
	}
	return out, nil
}

func (s *Server) loadCustomFormatNameMap(ctx context.Context) (map[int64]string, error) {
	cfs, err := s.loadCustomFormatsList(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(cfs))
	for _, cf := range cfs {
		out[cf.ID] = cf.Name
	}
	return out, nil
}

func (s *Server) loadQualityProfilesMap(ctx context.Context) (map[int64]domain.QualityProfile, error) {
	rows, err := s.store.ReadQueries().ListQualityProfiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list quality profiles: %w", err)
	}
	out := make(map[int64]domain.QualityProfile, len(rows))
	for _, r := range rows {
		qp, err := qualityProfileFromSQLC(r)
		if err != nil {
			return nil, err
		}
		out[qp.ID] = qp
	}
	return out, nil
}

func decodeTagSlice(tagsJSON string) ([]int64, error) {
	if strings.TrimSpace(tagsJSON) == "" {
		return []int64{}, nil
	}
	var tags []int64
	if err := json.Unmarshal([]byte(tagsJSON), &tags); err != nil {
		return nil, err
	}
	if tags == nil {
		tags = []int64{}
	}
	return tags, nil
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
