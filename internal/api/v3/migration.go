package v3

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/bazarrimport"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/prowlarrimport"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
	"github.com/nklmilojevic/telecine/internal/store"
)

const (
	maxRadarrBackupUploadBytes int64 = 256 << 20
	maxMigrationFormFieldBytes int64 = 1024
)

// RadarrMigrationResponse extends radarrimport.Report with the newly activated API key when preserved.
type RadarrMigrationResponse struct {
	radarrimport.Report
	NewAPIKey string `json:"newApiKey,omitempty"`
}

// SonarrMigrationResponse extends sonarrimport.Report with the newly activated API key when preserved.
type SonarrMigrationResponse struct {
	sonarrimport.Report
	NewAPIKey string `json:"newApiKey,omitempty"`
}

// ProwlarrMigrationResponse extends prowlarrimport.Report with the newly activated API key when preserved.
type ProwlarrMigrationResponse struct {
	prowlarrimport.Report
	NewAPIKey string `json:"newApiKey,omitempty"`
}

type radarrMigrationJSONRequest struct {
	URL            string `json:"url"`
	APIKey         string `json:"apiKey"`
	DryRun         bool   `json:"dryRun"`
	IncludeHistory bool   `json:"includeHistory"`
	PreserveAPIKey bool   `json:"preserveApiKey"`
	// SkipMissingFiles confirms skipping the files the dry run listed as missing.
	SkipMissingFiles bool `json:"skipMissingFiles"`
	// ReviewedMissingFiles is the dry run's missingFilesFingerprint: the
	// confirmation covers exactly the files that preview listed.
	ReviewedMissingFiles string `json:"reviewedMissingFiles"`
}

type appMigrationRequest struct {
	BackupZipPath        string
	FromURL              string
	FromAPIKey           string
	SourceTimezone       string
	DryRun               bool
	IncludeHistory       bool
	PreserveAPIKey       bool
	SkipMissingFiles     bool
	ReviewedMissingFiles string
}

type appMigrationJSONRequest struct {
	FromURL        string `json:"fromUrl"`
	URL            string `json:"url"`
	FromAPIKey     string `json:"fromApiKey"`
	APIKey         string `json:"apiKey"`
	SourceTimezone string `json:"sourceTimezone"`
	DryRun         bool   `json:"dryRun"`
	IncludeHistory bool   `json:"includeHistory"`
	PreserveAPIKey bool   `json:"preserveApiKey"`
}

// appMissingFilesJSONRequest is the JSON body of a route that reads the
// missing-file fields (Sonarr). Other routes decode appMigrationJSONRequest
// alone, so these fields stay unknown and ignored there.
type appMissingFilesJSONRequest struct {
	appMigrationJSONRequest
	// SkipMissingFiles confirms skipping the files the dry run listed as missing.
	SkipMissingFiles bool `json:"skipMissingFiles"`
	// ReviewedMissingFiles is the dry run's missingFilesFingerprint: the
	// confirmation covers exactly the files that preview listed.
	ReviewedMissingFiles string `json:"reviewedMissingFiles"`
}

func (s *Server) registerMigrationRoutes() {
	s.mux.HandleFunc("POST /api/v3/migration/radarr", s.handleRadarrMigration)
	s.mux.HandleFunc("POST /api/v3/migration/sonarr", s.handleSonarrMigration)
	s.mux.HandleFunc("POST /api/v3/migration/prowlarr", s.handleProwlarrMigration)
	s.mux.HandleFunc("POST /api/v3/migration/bazarr", s.handleBazarrMigration)
}

func (s *Server) handleRadarrMigration(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be multipart/form-data or application/json", s.redactor)
		return
	}

	var (
		opts         radarrimport.Options
		cleanupPath  string
		extraSecrets []string
		parseStatus  int
		parseErrMsg  string
	)
	defer func() {
		if cleanupPath != "" {
			_ = os.Remove(cleanupPath)
		}
	}()

	switch mediaType {
	case "multipart/form-data":
		opts, cleanupPath, parseStatus, parseErrMsg = s.parseRadarrMultipartRequest(w, r)
	case "application/json":
		opts, parseStatus, parseErrMsg = parseRadarrJSONRequest(r)
		if opts.APIKey != "" {
			extraSecrets = append(extraSecrets, opts.APIKey)
		}
	default:
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be multipart/form-data or application/json", s.redactor)
		return
	}

	if parseErrMsg != "" {
		writeError(w, parseStatus, redactWithExtra(s.redactor, parseErrMsg, extraSecrets...), nil)
		return
	}

	if !s.preflightMigrationAPIKeyPreservation(w, opts.DryRun, opts.PreserveAPIKey) {
		return
	}

	// The importer reports the extracted key even when it is not asked to persist it.
	preserveAPIKey := opts.PreserveAPIKey
	opts.PreserveAPIKey = false
	report, err := radarrimport.Import(r.Context(), s.store, opts)
	if err != nil {
		status := classifyMigrationError(err)
		writeError(w, status, redactWithExtra(s.redactor, err.Error(), extraSecrets...), nil)
		return
	}

	resp := RadarrMigrationResponse{Report: report}
	resp.PreservedAPIKey = preserveAPIKey && report.ExtractedAPIKey != ""
	if !opts.DryRun && resp.PreservedAPIKey {
		newKey, err := s.activatePreservedAPIKey(w, r, report.ExtractedAPIKey)
		if err != nil {
			s.writeAPIKeyActivationError(w, err)
			return
		}
		resp.NewAPIKey = newKey
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSonarrMigration(w http.ResponseWriter, r *http.Request) {
	req, cleanupPath, extraSecrets, parseStatus, parseErrMsg := s.parseAppMigrationRequest(w, r, true)
	defer func() {
		if cleanupPath != "" {
			_ = os.Remove(cleanupPath)
		}
	}()
	if parseErrMsg != "" {
		writeError(w, parseStatus, redactWithExtra(s.redactor, parseErrMsg, extraSecrets...), nil)
		return
	}
	if !s.preflightMigrationAPIKeyPreservation(w, req.DryRun, req.PreserveAPIKey) {
		return
	}

	report, err := sonarrimport.Run(r.Context(), sonarrimport.Options{
		BackupZip:   req.BackupZipPath,
		FromURL:     req.FromURL,
		FromAPIKey:  req.FromAPIKey,
		TargetStore: s.store,
		TargetDB:    s.cfg.DBPath,
		DryRun:      req.DryRun,
		Redactor:    s.redactor,

		SkipMissingFiles:     req.SkipMissingFiles,
		ReviewedMissingFiles: req.ReviewedMissingFiles,
	})
	if err != nil {
		status := classifyMigrationError(err)
		writeError(w, status, redactWithExtra(s.redactor, err.Error(), extraSecrets...), nil)
		return
	}

	resp := SonarrMigrationResponse{Report: *report}
	if req.PreserveAPIKey {
		if strings.TrimSpace(report.ExtractedAPIKey) == "" {
			resp.Warnings = append(resp.Warnings, "PreserveAPIKey was set, but no Sonarr ApiKey was found in config.xml or live host config")
		} else if !req.DryRun {
			newKey, err := s.activatePreservedAPIKey(w, r, report.ExtractedAPIKey)
			if err != nil {
				s.writeAPIKeyActivationError(w, err)
				return
			}
			resp.NewAPIKey = newKey
			resp.APIKeyPreserved = true
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleProwlarrMigration(w http.ResponseWriter, r *http.Request) {
	req, cleanupPath, extraSecrets, parseStatus, parseErrMsg := s.parseAppMigrationRequest(w, r, false)
	defer func() {
		if cleanupPath != "" {
			_ = os.Remove(cleanupPath)
		}
	}()
	if parseErrMsg != "" {
		writeError(w, parseStatus, redactWithExtra(s.redactor, parseErrMsg, extraSecrets...), nil)
		return
	}
	if !s.preflightMigrationAPIKeyPreservation(w, req.DryRun, req.PreserveAPIKey) {
		return
	}

	report, err := prowlarrimport.Run(r.Context(), prowlarrimport.Options{
		BackupZip:   req.BackupZipPath,
		FromURL:     req.FromURL,
		FromAPIKey:  req.FromAPIKey,
		TargetStore: s.store,
		TargetDB:    s.cfg.DBPath,
		DryRun:      req.DryRun,
		Redactor:    s.redactor,
	})
	if err != nil {
		status := classifyMigrationError(err)
		writeError(w, status, redactWithExtra(s.redactor, err.Error(), extraSecrets...), nil)
		return
	}

	resp := ProwlarrMigrationResponse{Report: *report}
	if !req.DryRun && req.PreserveAPIKey && report.ExtractedAPIKey != "" {
		newKey, err := s.activatePreservedAPIKey(w, r, report.ExtractedAPIKey)
		if err != nil {
			s.writeAPIKeyActivationError(w, err)
			return
		}
		resp.NewAPIKey = newKey
		resp.APIKeyPreserved = true
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBazarrMigration(w http.ResponseWriter, r *http.Request) {
	req, cleanupPath, extraSecrets, parseStatus, parseErrMsg := s.parseAppMigrationRequest(w, r, false)
	defer func() {
		if cleanupPath != "" {
			_ = os.Remove(cleanupPath)
		}
	}()
	if parseErrMsg != "" {
		writeError(w, parseStatus, redactWithExtra(s.redactor, parseErrMsg, extraSecrets...), nil)
		return
	}

	report, err := bazarrimport.Import(r.Context(), bazarrimport.Options{
		BackupZip:      req.BackupZipPath,
		FromURL:        req.FromURL,
		FromAPIKey:     req.FromAPIKey,
		TargetStore:    s.store,
		TargetDB:       s.cfg.DBPath,
		IncludeHistory: req.IncludeHistory,
		DryRun:         req.DryRun,
		SourceTimezone: req.SourceTimezone,
		Redactor:       s.redactor,
	})
	if err != nil {
		status := classifyMigrationError(err)
		writeError(w, status, redactWithExtra(s.redactor, err.Error(), extraSecrets...), nil)
		return
	}

	if !req.DryRun && s.subtitles != nil {
		s.subtitles.ResetProviderCache()
	}

	writeJSON(w, http.StatusOK, report)
}

var (
	errAPIKeyManagedByEnv           = errors.New("API key is managed by TELECINE_API_KEY; update TELECINE_API_KEY and restart instead")
	errAPIKeyActivationUnauthorized = errors.New("unauthorized")
)

func (s *Server) preflightMigrationAPIKeyPreservation(w http.ResponseWriter, dryRun, preserve bool) bool {
	if dryRun || !preserve {
		return true
	}
	if s.isAPIKeyManagedByEnv() {
		writeError(w, http.StatusConflict, errAPIKeyManagedByEnv.Error(), s.redactor)
		return false
	}
	if s.configPath != "" {
		if err := s.syncConfigDir(s.configPath); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("cannot import and preserve API key without durable config directory sync: %v", err), s.redactor)
			return false
		}
	}
	return true
}

func (s *Server) writeAPIKeyActivationError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, errAPIKeyActivationUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, errAPIKeyManagedByEnv), errors.Is(err, store.ErrAPIKeyRotationPending):
		status = http.StatusConflict
	}
	writeError(w, status, "data import committed, but API key activation failed: "+err.Error(), s.redactor)
}

func (s *Server) activatePreservedAPIKey(w http.ResponseWriter, r *http.Request, extractedKey string) (string, error) {
	trimmedKey := strings.TrimSpace(extractedKey)
	var err error
	if !s.withCredentialWrite(r, func(state credentialSnapshot) {
		switch {
		case s.isAPIKeyManagedByEnv():
			err = errAPIKeyManagedByEnv
		case trimmedKey != state.apiKey:
			err = s.rotateAPIKey(w, r, state, trimmedKey, nil)
		}
	}) {
		return "", errAPIKeyActivationUnauthorized
	}
	if err != nil {
		return "", err
	}
	return trimmedKey, nil
}

// parseAppMigrationRequest parses a Sonarr, Prowlarr or Bazarr migration
// request. Only a route that sets readsMissingFiles (Sonarr) reads
// skipMissingFiles; the others ignore the field, as before it existed.
func (s *Server) parseAppMigrationRequest(w http.ResponseWriter, r *http.Request, readsMissingFiles bool) (appMigrationRequest, string, []string, int, string) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return appMigrationRequest{}, "", nil, http.StatusUnsupportedMediaType, "Content-Type must be multipart/form-data, application/x-www-form-urlencoded, or application/json"
	}

	var (
		req          appMigrationRequest
		cleanupPath  string
		extraSecrets []string
		parseStatus  int
		parseErrMsg  string
	)

	switch mediaType {
	case "multipart/form-data":
		req, cleanupPath, parseStatus, parseErrMsg = s.parseAppMultipartRequest(w, r, readsMissingFiles)
	case "application/json":
		req, parseStatus, parseErrMsg = parseAppJSONRequest(r, readsMissingFiles)
	case "application/x-www-form-urlencoded":
		req, parseStatus, parseErrMsg = parseAppFormRequest(w, r, readsMissingFiles)
	default:
		return appMigrationRequest{}, "", nil, http.StatusUnsupportedMediaType, "Content-Type must be multipart/form-data, application/x-www-form-urlencoded, or application/json"
	}

	if req.FromAPIKey != "" {
		extraSecrets = append(extraSecrets, req.FromAPIKey)
	}
	return req, cleanupPath, extraSecrets, parseStatus, parseErrMsg
}

func (s *Server) parseAppMultipartRequest(w http.ResponseWriter, r *http.Request, readsMissingFiles bool) (appMigrationRequest, string, int, string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRadarrBackupUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		if isMaxBytesError(err) {
			return appMigrationRequest{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
		}
		return appMigrationRequest{}, "", http.StatusBadRequest, fmt.Sprintf("invalid multipart upload: %v", err)
	}

	var (
		req     appMigrationRequest
		tmpPath string
	)
	cleanup := func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
			tmpPath = ""
		}
	}

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanup()
			if isMaxBytesError(err) {
				return appMigrationRequest{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
			}
			return appMigrationRequest{}, "", http.StatusBadRequest, fmt.Sprintf("read multipart stream: %v", err)
		}

		name := part.FormName()
		if (name == "skipMissingFiles" || name == "reviewedMissingFiles") && !readsMissingFiles {
			name = "" // drained like any field this route does not read
		}
		switch name {
		case "file", "backup":
			if tmpPath != "" {
				_ = part.Close()
				cleanup()
				return appMigrationRequest{}, "", http.StatusBadRequest, "multiple backup files provided"
			}
			savedPath, status, msg := saveUploadedZipPart(part)
			if msg != "" {
				cleanup()
				return appMigrationRequest{}, "", status, msg
			}
			tmpPath = savedPath

		case "fromUrl", "url", "fromApiKey", "apiKey", "sourceTimezone", "reviewedMissingFiles":
			raw, rerr := readFormFieldString(part, maxMigrationFormFieldBytes)
			_ = part.Close()
			if rerr != nil {
				cleanup()
				if isMaxBytesError(rerr) {
					return appMigrationRequest{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
				}
				return appMigrationRequest{}, "", http.StatusBadRequest, fmt.Sprintf("read field %q: %v", name, rerr)
			}
			switch name {
			case "fromUrl":
				req.FromURL = raw
			case "url":
				if req.FromURL == "" {
					req.FromURL = raw
				}
			case "fromApiKey":
				req.FromAPIKey = raw
			case "apiKey":
				if req.FromAPIKey == "" {
					req.FromAPIKey = raw
				}
			case "sourceTimezone":
				req.SourceTimezone = strings.TrimSpace(raw)
			case "reviewedMissingFiles":
				req.ReviewedMissingFiles = strings.TrimSpace(raw)
			}

		case "dryRun", "preserveApiKey", "includeHistory", "skipMissingFiles":
			raw, rerr := readFormFieldString(part, maxMigrationFormFieldBytes)
			_ = part.Close()
			if rerr != nil {
				cleanup()
				if isMaxBytesError(rerr) {
					return appMigrationRequest{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
				}
				return appMigrationRequest{}, "", http.StatusBadRequest, fmt.Sprintf("read field %q: %v", name, rerr)
			}
			if raw == "" {
				continue
			}
			val, berr := strconv.ParseBool(raw)
			if berr != nil {
				cleanup()
				return appMigrationRequest{}, "", http.StatusBadRequest, fmt.Sprintf("invalid boolean for %q: %q", name, raw)
			}
			switch name {
			case "dryRun":
				req.DryRun = val
			case "preserveApiKey":
				req.PreserveAPIKey = val
			case "includeHistory":
				req.IncludeHistory = val
			case "skipMissingFiles":
				req.SkipMissingFiles = val
			}

		default:
			_, drainErr := io.Copy(io.Discard, part)
			_ = part.Close()
			if drainErr != nil && isMaxBytesError(drainErr) {
				cleanup()
				return appMigrationRequest{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
			}
		}
	}

	if tmpPath != "" && req.FromURL != "" {
		cleanup()
		return appMigrationRequest{}, "", http.StatusBadRequest, "provide either a backup zip file or fromUrl, not both"
	}
	if tmpPath == "" && req.FromURL == "" {
		return appMigrationRequest{}, "", http.StatusBadRequest, "missing backup zip file (form field \"file\") or fromUrl"
	}
	if tmpPath != "" {
		req.BackupZipPath = tmpPath
		return req, tmpPath, 0, ""
	}

	if errMsg := validateMigrationLiveParams(req.FromURL, req.FromAPIKey); errMsg != "" {
		return req, "", http.StatusBadRequest, errMsg
	}
	return req, "", 0, ""
}

func parseAppJSONRequest(r *http.Request, readsMissingFiles bool) (appMigrationRequest, int, string) {
	var body appMissingFilesJSONRequest
	var dst any = &body.appMigrationJSONRequest
	if readsMissingFiles {
		dst = &body
	}
	if err := decodeJSON(r, dst); err != nil {
		return appMigrationRequest{}, http.StatusBadRequest, err.Error()
	}
	fromURL := strings.TrimSpace(body.FromURL)
	if fromURL == "" {
		fromURL = strings.TrimSpace(body.URL)
	}
	fromKey := strings.TrimSpace(body.FromAPIKey)
	if fromKey == "" {
		fromKey = strings.TrimSpace(body.APIKey)
	}
	req := appMigrationRequest{
		FromURL:        fromURL,
		FromAPIKey:     fromKey,
		SourceTimezone: strings.TrimSpace(body.SourceTimezone),
		DryRun:         body.DryRun,
		IncludeHistory: body.IncludeHistory,
		PreserveAPIKey: body.PreserveAPIKey,

		SkipMissingFiles:     body.SkipMissingFiles,
		ReviewedMissingFiles: strings.TrimSpace(body.ReviewedMissingFiles),
	}
	if errMsg := validateMigrationLiveParams(req.FromURL, req.FromAPIKey); errMsg != "" {
		return req, http.StatusBadRequest, errMsg
	}
	return req, 0, ""
}

func parseAppFormRequest(w http.ResponseWriter, r *http.Request, readsMissingFiles bool) (appMigrationRequest, int, string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxMigrationFormFieldBytes*16)
	if err := r.ParseForm(); err != nil {
		if isMaxBytesError(err) {
			return appMigrationRequest{}, http.StatusRequestEntityTooLarge, "form payload exceeds limit"
		}
		return appMigrationRequest{}, http.StatusBadRequest, fmt.Sprintf("invalid form payload: %v", err)
	}
	fromURL := strings.TrimSpace(r.FormValue("fromUrl"))
	if fromURL == "" {
		fromURL = strings.TrimSpace(r.FormValue("url"))
	}
	fromKey := strings.TrimSpace(r.FormValue("fromApiKey"))
	if fromKey == "" {
		fromKey = strings.TrimSpace(r.FormValue("apiKey"))
	}
	req := appMigrationRequest{
		FromURL:        fromURL,
		FromAPIKey:     fromKey,
		SourceTimezone: strings.TrimSpace(r.FormValue("sourceTimezone")),
	}
	boolFields := []string{"dryRun", "preserveApiKey", "includeHistory"}
	if readsMissingFiles {
		boolFields = append(boolFields, "skipMissingFiles")
		req.ReviewedMissingFiles = strings.TrimSpace(r.FormValue("reviewedMissingFiles"))
	}
	for _, field := range boolFields {
		if raw := strings.TrimSpace(r.FormValue(field)); raw != "" {
			val, err := strconv.ParseBool(raw)
			if err != nil {
				return req, http.StatusBadRequest, fmt.Sprintf("invalid boolean for %q: %q", field, raw)
			}
			switch field {
			case "dryRun":
				req.DryRun = val
			case "preserveApiKey":
				req.PreserveAPIKey = val
			case "includeHistory":
				req.IncludeHistory = val
			case "skipMissingFiles":
				req.SkipMissingFiles = val
			}
		}
	}
	if errMsg := validateMigrationLiveParams(req.FromURL, req.FromAPIKey); errMsg != "" {
		return req, http.StatusBadRequest, errMsg
	}
	return req, 0, ""
}

func validateMigrationLiveParams(rawURL, apiKey string) string {
	if strings.TrimSpace(rawURL) == "" {
		return "fromUrl is required"
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return "fromUrl must be a valid http or https URL"
	}
	if strings.TrimSpace(apiKey) == "" {
		return "fromApiKey is required"
	}
	return ""
}

func saveUploadedZipPart(part io.ReadCloser) (string, int, string) {
	tmpFile, cerr := os.CreateTemp("", "telecine-upload-*.zip")
	if cerr != nil {
		_ = part.Close()
		return "", http.StatusInternalServerError, fmt.Sprintf("create temp upload file: %v", cerr)
	}
	tmpPath := tmpFile.Name()

	written, copyErr := io.Copy(tmpFile, part)
	closeFileErr := tmpFile.Close()
	_ = part.Close()

	if copyErr != nil {
		_ = os.Remove(tmpPath)
		if isMaxBytesError(copyErr) {
			return "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
		}
		return "", http.StatusBadRequest, fmt.Sprintf("read uploaded backup zip: %v", copyErr)
	}
	if closeFileErr != nil {
		_ = os.Remove(tmpPath)
		return "", http.StatusInternalServerError, fmt.Sprintf("close uploaded backup zip: %v", closeFileErr)
	}
	if written == 0 {
		_ = os.Remove(tmpPath)
		return "", http.StatusBadRequest, "backup zip file is empty"
	}
	return tmpPath, 0, ""
}

func (s *Server) parseRadarrMultipartRequest(w http.ResponseWriter, r *http.Request) (radarrimport.Options, string, int, string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRadarrBackupUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		if isMaxBytesError(err) {
			return radarrimport.Options{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
		}
		return radarrimport.Options{}, "", http.StatusBadRequest, fmt.Sprintf("invalid multipart upload: %v", err)
	}

	var (
		opts    radarrimport.Options
		tmpPath string
	)

	cleanup := func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
			tmpPath = ""
		}
	}

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanup()
			if isMaxBytesError(err) {
				return radarrimport.Options{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
			}
			return radarrimport.Options{}, "", http.StatusBadRequest, fmt.Sprintf("read multipart stream: %v", err)
		}

		name := part.FormName()
		switch name {
		case "backup":
			if tmpPath != "" {
				_ = part.Close()
				cleanup()
				return radarrimport.Options{}, "", http.StatusBadRequest, "multiple backup files provided"
			}
			savedPath, status, msg := saveUploadedZipPart(part)
			if msg != "" {
				cleanup()
				return radarrimport.Options{}, "", status, msg
			}
			tmpPath = savedPath

		case "reviewedMissingFiles":
			raw, rerr := readFormFieldString(part, maxMigrationFormFieldBytes)
			_ = part.Close()
			if rerr != nil {
				cleanup()
				return radarrimport.Options{}, "", http.StatusBadRequest, fmt.Sprintf("read field %q: %v", name, rerr)
			}
			opts.ReviewedMissingFiles = strings.TrimSpace(raw)

		case "dryRun", "includeHistory", "preserveApiKey", "skipMissingFiles":
			raw, rerr := readFormFieldString(part, maxMigrationFormFieldBytes)
			_ = part.Close()
			if rerr != nil {
				cleanup()
				if isMaxBytesError(rerr) {
					return radarrimport.Options{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
				}
				return radarrimport.Options{}, "", http.StatusBadRequest, fmt.Sprintf("read field %q: %v", name, rerr)
			}
			if raw == "" {
				continue
			}
			val, berr := strconv.ParseBool(raw)
			if berr != nil {
				cleanup()
				return radarrimport.Options{}, "", http.StatusBadRequest, fmt.Sprintf("invalid boolean for %q: %q", name, raw)
			}
			switch name {
			case "dryRun":
				opts.DryRun = val
			case "includeHistory":
				opts.IncludeHistory = val
			case "preserveApiKey":
				opts.PreserveAPIKey = val
			case "skipMissingFiles":
				opts.SkipMissingFiles = val
			}

		default:
			_, drainErr := io.Copy(io.Discard, part)
			_ = part.Close()
			if drainErr != nil && isMaxBytesError(drainErr) {
				cleanup()
				return radarrimport.Options{}, "", http.StatusRequestEntityTooLarge, "backup upload exceeds 256 MiB limit"
			}
		}
	}

	if tmpPath == "" {
		return radarrimport.Options{}, "", http.StatusBadRequest, "missing backup zip file (form field \"backup\")"
	}
	opts.BackupZipPath = tmpPath
	return opts, tmpPath, 0, ""
}

func parseRadarrJSONRequest(r *http.Request) (radarrimport.Options, int, string) {
	var req radarrMigrationJSONRequest
	if err := decodeJSON(r, &req); err != nil {
		return radarrimport.Options{}, http.StatusBadRequest, err.Error()
	}

	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" {
		return radarrimport.Options{}, http.StatusBadRequest, "url is required"
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return radarrimport.Options{}, http.StatusBadRequest, "url must be a valid http or https URL"
	}

	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		return radarrimport.Options{}, http.StatusBadRequest, "apiKey is required"
	}

	return radarrimport.Options{
		URL:            rawURL,
		APIKey:         apiKey,
		DryRun:         req.DryRun,
		IncludeHistory: req.IncludeHistory,
		PreserveAPIKey: req.PreserveAPIKey,

		SkipMissingFiles:     req.SkipMissingFiles,
		ReviewedMissingFiles: strings.TrimSpace(req.ReviewedMissingFiles),
	}, 0, ""
}

func readFormFieldString(r io.Reader, limit int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > limit {
		return "", fmt.Errorf("field exceeds %d bytes", limit)
	}
	return strings.TrimSpace(string(data)), nil
}

func isMaxBytesError(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

func redactWithExtra(base *config.Redactor, msg string, extraSecrets ...string) string {
	out := msg
	if base != nil {
		out = base.RedactString(out)
	}
	if len(extraSecrets) > 0 {
		out = config.NewRedactor(extraSecrets...).RedactString(out)
	}
	return out
}

func classifyMigrationError(err error) int {
	if errors.Is(err, migrationfiles.ErrUnconfirmed) || errors.Is(err, migrationfiles.ErrChangedSincePreview) || errors.Is(err, migrationfiles.ErrRemovalPending) {
		return http.StatusConflict
	}
	if errors.Is(err, bazarrimport.ErrInvalidInput) ||
		errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrAlgorithm) {
		return http.StatusBadRequest
	}
	msg := err.Error()
	for _, needle := range []string{
		"open radarr backup zip",
		"does not contain radarr.db",
		"extract radarr.db",
		"open radarr.db",
		"ping radarr.db",
		"radarr.db",
		"radarr URL",
		"radarr API key",
		"open sonarr backup zip",
		"does not contain sonarr.db",
		"extract sonarr.db",
		"open sonarr.db",
		"ping sonarr.db",
		"sonarr.db",
		"sonarr URL",
		"sonarr API key",
		"open prowlarr backup zip",
		"does not contain prowlarr.db",
		"extract prowlarr.db",
		"open prowlarr.db",
		"ping prowlarr.db",
		"prowlarr.db",
		"prowlarr URL",
		"prowlarr API key",
		"read config.xml",
		"parse config.xml",
		"zip entry",
		"GET /api/v3/",
		"decode /api/v3/",
		"GET /api/v1/",
		"decode /api/v1/",
	} {
		if strings.Contains(msg, needle) {
			return http.StatusBadRequest
		}
	}
	return http.StatusInternalServerError
}
