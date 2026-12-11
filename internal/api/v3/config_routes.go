package v3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	settingKeyNaming          = "naming"
	settingKeyMediaManagement = "mediamanagement"
	settingKeyHost            = "host"
	defaultInstanceName       = "Telecine"
)

func (s *Server) registerConfigRoutes() {
	s.mux.HandleFunc("GET /api/v3/config/naming", s.handleGetNamingConfig)
	s.mux.HandleFunc("GET /api/v3/config/naming/{id}", s.handleGetNamingConfigByID)
	s.mux.HandleFunc("PUT /api/v3/config/naming", s.handleUpdateNamingConfig)
	s.mux.HandleFunc("PUT /api/v3/config/naming/{id}", s.handleUpdateNamingConfigByID)
	s.mux.HandleFunc("GET /api/v3/config/naming/examples", s.handleGetNamingExamples)

	s.mux.HandleFunc("GET /api/v3/config/mediamanagement", s.handleGetMediaManagementConfig)
	s.mux.HandleFunc("GET /api/v3/config/mediamanagement/{id}", s.handleGetMediaManagementConfigByID)
	s.mux.HandleFunc("PUT /api/v3/config/mediamanagement", s.handleUpdateMediaManagementConfig)
	s.mux.HandleFunc("PUT /api/v3/config/mediamanagement/{id}", s.handleUpdateMediaManagementConfigByID)

	s.mux.HandleFunc("GET /api/v3/config/host", s.handleGetHostConfig)
	s.mux.HandleFunc("GET /api/v3/config/host/{id}", s.handleGetHostConfigByID)
	s.mux.HandleFunc("PUT /api/v3/config/host", s.handleUpdateHostConfig)
	s.mux.HandleFunc("PUT /api/v3/config/host/{id}", s.handleUpdateHostConfigByID)
}

// --- Naming Config ---

func (s *Server) handleGetNamingConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.currentNamingConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, namingConfigToResource(cfg))
}

func (s *Server) handleGetNamingConfigByID(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil || id != 1 {
		writeError(w, http.StatusNotFound, "Naming config not found", s.redactor)
		return
	}
	s.handleGetNamingConfig(w, r)
}

func (s *Server) handleUpdateNamingConfig(w http.ResponseWriter, r *http.Request) {
	s.updateNamingConfig(w, r)
}

func (s *Server) handleUpdateNamingConfigByID(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil || id != 1 {
		writeError(w, http.StatusNotFound, "Naming config not found", s.redactor)
		return
	}
	s.updateNamingConfig(w, r)
}

func (s *Server) updateNamingConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	current, err := s.currentNamingConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	res := namingConfigToResource(current)
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res.ID = 1

	colonFmt, ok := parseOpenAPIColonReplacementFormat(res.ColonReplacementFormat)
	if !ok {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "colonReplacementFormat",
			ErrorMessage:   "colonReplacementFormat must be one of: delete, dash, spaceDash, spaceDashSpace, smart",
			AttemptedValue: res.ColonReplacementFormat,
			Severity:       "error",
		}}, s.redactor)
		return
	}

	updated := organizer.NamingConfig{
		RenameMovies:                 res.RenameMovies,
		ReplaceIllegalCharacters:     res.ReplaceIllegalCharacters,
		ColonReplacementFormat:       colonFmt,
		CustomColonReplacementFormat: current.CustomColonReplacementFormat,
		StandardMovieFormat:          res.StandardMovieFormat,
		MovieFolderFormat:            res.MovieFolderFormat,
	}

	if err := s.saveSettingJSON(ctx, settingKeyNaming, updated); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	writeJSON(w, http.StatusAccepted, namingConfigToResource(updated))
}

func (s *Server) handleGetNamingExamples(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg, err := s.currentNamingConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	q := r.URL.Query()
	if q.Has("renameMovies") {
		if b, berr := strconv.ParseBool(strings.TrimSpace(q.Get("renameMovies"))); berr == nil {
			cfg.RenameMovies = b
		}
	}
	if q.Has("replaceIllegalCharacters") {
		if b, berr := strconv.ParseBool(strings.TrimSpace(q.Get("replaceIllegalCharacters"))); berr == nil {
			cfg.ReplaceIllegalCharacters = b
		}
	}
	if q.Has("colonReplacementFormat") {
		rawFmt := strings.TrimSpace(q.Get("colonReplacementFormat"))
		if f, ok := parseOpenAPIColonReplacementFormat(rawFmt); ok {
			cfg.ColonReplacementFormat = f
		} else if num, nerr := strconv.Atoi(rawFmt); nerr == nil && organizer.ColonReplacementFormat(num).Valid() {
			cfg.ColonReplacementFormat = organizer.ColonReplacementFormat(num)
		}
	}
	if q.Has("standardMovieFormat") {
		cfg.StandardMovieFormat = q.Get("standardMovieFormat")
	}
	if q.Has("movieFolderFormat") {
		cfg.MovieFolderFormat = q.Get("movieFolderFormat")
	}

	qDefs, err := s.loadQualityDefinitionsMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	builder := organizer.NewBuilder(cfg, organizer.Options{
		QualityDefinitions: qDefs,
	})

	sampleMovie, sampleFile, sampleCFs := namingSampleFixtures()
	movieExample := ""
	if strings.TrimSpace(cfg.StandardMovieFormat) != "" {
		movieExample = builder.BuildFileName(sampleMovie, sampleFile, sampleCFs)
	}
	movieFolderExample := ""
	if strings.TrimSpace(cfg.MovieFolderFormat) != "" {
		movieFolderExample = builder.BuildFolderName(sampleMovie)
	}

	writeJSON(w, http.StatusOK, NamingExampleResource{
		MovieExample:       movieExample,
		MovieFolderExample: movieFolderExample,
	})
}

func namingSampleFixtures() (domain.Movie, domain.MovieFile, []domain.CustomFormat) {
	movie := domain.Movie{
		ID:            1,
		Title:         "The Movie: Title",
		OriginalTitle: "The Original Movie Title",
		CleanTitle:    organizer.CleanTitle("The Movie: Title"),
		Year:          2010,
		Certification: "R",
		IMDbID:        "tt0066921",
		TMDBID:        345691,
		Collection: &domain.Collection{
			TMDBID: 123654,
			Title:  "The Movie Collection",
		},
	}
	movieFile := domain.MovieFile{
		Quality:      domain.NewQualityModel(domain.QualityBluray1080p, domain.Revision{Version: 2}),
		RelativePath: "The.Movie.Title.2010.1080p.BluRay.DTS.x264-EVOLVE.mkv",
		SceneName:    "The.Movie.Title.2010.1080p.BluRay.DTS.x264-EVOLVE",
		ReleaseGroup: "EVOLVE",
		Edition:      "Ultimate extended edition",
		Languages:    []domain.Language{domain.LanguageEnglish},
		MediaInfo: &domain.MediaInfo{
			SchemaRevision:               16,
			VideoFormat:                  "AVC",
			VideoBitDepth:                10,
			VideoMultiViewCount:          2,
			VideoColourPrimaries:         "bt2020",
			VideoTransferCharacteristics: "HLG",
			VideoHDRFormat:               domain.HDRFormatHLG10,
			AudioCodec:                   "dts",
			AudioChannels:                6,
			AudioLanguages:               []string{"ger"},
			Subtitles:                    []string{"eng", "ger"},
			AudioStreams: []domain.AudioStream{
				{
					Language:         "ger",
					Format:           "dts",
					Channels:         6,
					ChannelPositions: "5.1",
				},
			},
			SubtitleStreams: []domain.SubtitleStream{
				{Language: "eng"},
				{Language: "ger"},
			},
		},
	}
	cfs := []domain.CustomFormat{
		{Name: "Surround Sound", IncludeCustomFormatWhenRenaming: true},
		{Name: "x264", IncludeCustomFormatWhenRenaming: true},
	}
	return movie, movieFile, cfs
}

func namingConfigToResource(cfg organizer.NamingConfig) NamingConfigResource {
	return NamingConfigResource{
		ID:                       1,
		RenameMovies:             cfg.RenameMovies,
		ReplaceIllegalCharacters: cfg.ReplaceIllegalCharacters,
		ColonReplacementFormat:   colonReplacementFormatToOpenAPI(cfg.ColonReplacementFormat),
		StandardMovieFormat:      cfg.StandardMovieFormat,
		MovieFolderFormat:        cfg.MovieFolderFormat,
	}
}

func colonReplacementFormatToOpenAPI(c organizer.ColonReplacementFormat) string {
	switch c {
	case organizer.ColonReplacementDelete:
		return "delete"
	case organizer.ColonReplacementDash:
		return "dash"
	case organizer.ColonReplacementSpaceDash:
		return "spaceDash"
	case organizer.ColonReplacementSpaceDashSpace:
		return "spaceDashSpace"
	case organizer.ColonReplacementSmart:
		return "smart"
	default:
		return "smart"
	}
}

func parseOpenAPIColonReplacementFormat(raw string) (organizer.ColonReplacementFormat, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "smart":
		return organizer.ColonReplacementSmart, true
	case "delete":
		return organizer.ColonReplacementDelete, true
	case "dash":
		return organizer.ColonReplacementDash, true
	case "spacedash", "space_dash", "space-dash":
		return organizer.ColonReplacementSpaceDash, true
	case "spacedashspace", "space_dash_space", "space-dash-space":
		return organizer.ColonReplacementSpaceDashSpace, true
	default:
		return 0, false
	}
}

// --- MediaManagement Config ---

// storedMediaManagement bridges MediaManagementConfigResource (Radarr API v3) and
// scheduler.Service's mediaManagementStored / decision.MediaManagementConfig keys.
type storedMediaManagement struct {
	MediaManagementConfigResource
	HardlinkEnabled                 *bool    `json:"hardlinkEnabled,omitempty"`
	UseHardlinks                    *bool    `json:"useHardlinks,omitempty"`
	RecycleBinPath                  string   `json:"recycleBinPath,omitempty"`
	EnableCompletedDownloadHandling *bool    `json:"enableCompletedDownloadHandling,omitempty"`
	PreferIndexerFlags              bool     `json:"preferIndexerFlags,omitempty"`
	MaximumSize                     int      `json:"maximumSize,omitempty"`
	MinimumAge                      int      `json:"minimumAge,omitempty"`
	Retention                       int      `json:"retention,omitempty"`
	AvailabilityDelay               int      `json:"availabilityDelay,omitempty"`
	AllowHardcodedSubs              bool     `json:"allowHardcodedSubs,omitempty"`
	WhitelistedHardcodedSubs        []string `json:"whitelistedHardcodedSubs,omitempty"`
}

func defaultMediaManagementStored() storedMediaManagement {
	hardlink := true
	cdh := true
	return storedMediaManagement{
		MediaManagementConfigResource: MediaManagementConfigResource{
			ID:                                      1,
			AutoUnmonitorPreviouslyDownloadedMovies: false,
			RecycleBin:                              "",
			RecycleBinCleanupDays:                   7,
			DownloadPropersAndRepacks:               string(decision.ProperDownloadPreferAndUpgrade),
			CreateEmptyMovieFolders:                 false,
			DeleteEmptyFolders:                      false,
			FileDate:                                "none",
			RescanAfterRefresh:                      "always",
			AutoRenameFolders:                       false,
			PathsDefaultStatic:                      false,
			SetPermissionsLinux:                     false,
			ChmodFolder:                             "755",
			ChownGroup:                              "",
			SkipFreeSpaceCheckWhenImporting:         false,
			MinimumFreeSpaceWhenImporting:           100,
			CopyUsingHardlinks:                      true,
			UseScriptImport:                         false,
			ScriptImportPath:                        "",
			ImportExtraFiles:                        false,
			ExtraFileExtensions:                     "srt",
			EnableMediaInfo:                         true,
		},
		HardlinkEnabled:                 &hardlink,
		EnableCompletedDownloadHandling: &cdh,
	}
}

func (s *Server) currentMediaManagementStored(ctx context.Context) (storedMediaManagement, error) {
	stored := defaultMediaManagementStored()
	row, err := s.store.ReadQueries().GetSetting(ctx, settingKeyMediaManagement)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return stored, nil
		}
		return stored, fmt.Errorf("get mediamanagement setting: %w", err)
	}
	if strings.TrimSpace(row.ValueJson) != "" {
		// Detect whether copyUsingHardlinks was explicitly present in JSON.
		var rawMap map[string]json.RawMessage
		_ = json.Unmarshal([]byte(row.ValueJson), &rawMap)
		if uerr := json.Unmarshal([]byte(row.ValueJson), &stored); uerr != nil {
			return stored, fmt.Errorf("unmarshal mediamanagement setting: %w", uerr)
		}
		if _, hasCopy := rawMap["copyUsingHardlinks"]; !hasCopy {
			if stored.HardlinkEnabled != nil {
				stored.CopyUsingHardlinks = *stored.HardlinkEnabled
			} else if stored.UseHardlinks != nil {
				stored.CopyUsingHardlinks = *stored.UseHardlinks
			}
		}
		if strings.TrimSpace(stored.RecycleBin) == "" && strings.TrimSpace(stored.RecycleBinPath) != "" {
			stored.RecycleBin = strings.TrimSpace(stored.RecycleBinPath)
		}
	}
	stored.ID = 1
	normalizeMediaManagementEnums(&stored.MediaManagementConfigResource)
	return stored, nil
}

func normalizeMediaManagementEnums(res *MediaManagementConfigResource) {
	if v, ok := normalizeEnum(res.DownloadPropersAndRepacks, "preferAndUpgrade", "doNotUpgrade", "doNotPrefer"); ok {
		res.DownloadPropersAndRepacks = v
	} else {
		res.DownloadPropersAndRepacks = string(decision.ProperDownloadPreferAndUpgrade)
	}
	if v, ok := normalizeEnum(res.FileDate, "none", "cinemas", "release"); ok {
		res.FileDate = v
	} else {
		res.FileDate = "none"
	}
	if v, ok := normalizeEnum(res.RescanAfterRefresh, "always", "afterManual", "never"); ok {
		res.RescanAfterRefresh = v
	} else {
		res.RescanAfterRefresh = "always"
	}
}

func (s *Server) handleGetMediaManagementConfig(w http.ResponseWriter, r *http.Request) {
	stored, err := s.currentMediaManagementStored(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, stored.MediaManagementConfigResource)
}

func (s *Server) handleGetMediaManagementConfigByID(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil || id != 1 {
		writeError(w, http.StatusNotFound, "Media management config not found", s.redactor)
		return
	}
	s.handleGetMediaManagementConfig(w, r)
}

func (s *Server) handleUpdateMediaManagementConfig(w http.ResponseWriter, r *http.Request) {
	s.updateMediaManagementConfig(w, r)
}

func (s *Server) handleUpdateMediaManagementConfigByID(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil || id != 1 {
		writeError(w, http.StatusNotFound, "Media management config not found", s.redactor)
		return
	}
	s.updateMediaManagementConfig(w, r)
}

func (s *Server) updateMediaManagementConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	stored, err := s.currentMediaManagementStored(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	res := stored.MediaManagementConfigResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res.ID = 1

	var failures []ValidationFailure
	if v, ok := normalizeEnumDefault(res.DownloadPropersAndRepacks, string(decision.ProperDownloadPreferAndUpgrade), "preferAndUpgrade", "doNotUpgrade", "doNotPrefer"); ok {
		res.DownloadPropersAndRepacks = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "downloadPropersAndRepacks",
			ErrorMessage:   "downloadPropersAndRepacks must be one of: preferAndUpgrade, doNotUpgrade, doNotPrefer",
			AttemptedValue: res.DownloadPropersAndRepacks,
			Severity:       "error",
		})
	}
	if v, ok := normalizeEnumDefault(res.FileDate, "none", "none", "cinemas", "release"); ok {
		res.FileDate = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "fileDate",
			ErrorMessage:   "fileDate must be one of: none, cinemas, release",
			AttemptedValue: res.FileDate,
			Severity:       "error",
		})
	}
	if v, ok := normalizeEnumDefault(res.RescanAfterRefresh, "always", "always", "afterManual", "never"); ok {
		res.RescanAfterRefresh = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "rescanAfterRefresh",
			ErrorMessage:   "rescanAfterRefresh must be one of: always, afterManual, never",
			AttemptedValue: res.RescanAfterRefresh,
			Severity:       "error",
		})
	}
	if res.RecycleBinCleanupDays < 0 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "recycleBinCleanupDays",
			ErrorMessage:   "recycleBinCleanupDays must be >= 0",
			AttemptedValue: res.RecycleBinCleanupDays,
			Severity:       "error",
		})
	}
	if res.MinimumFreeSpaceWhenImporting < 0 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "minimumFreeSpaceWhenImporting",
			ErrorMessage:   "minimumFreeSpaceWhenImporting must be >= 0",
			AttemptedValue: res.MinimumFreeSpaceWhenImporting,
			Severity:       "error",
		})
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	hardlink := res.CopyUsingHardlinks
	stored.MediaManagementConfigResource = res
	stored.HardlinkEnabled = &hardlink
	stored.UseHardlinks = nil
	stored.RecycleBinPath = strings.TrimSpace(res.RecycleBin)

	if err := s.saveSettingJSON(ctx, settingKeyMediaManagement, stored); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	writeJSON(w, http.StatusAccepted, res)
}

// --- Host Config ---

func (s *Server) defaultHostConfig() HostConfigResource {
	bind := strings.TrimSpace(s.cfg.Host)
	if bind == "" || bind == "0.0.0.0" {
		bind = "*"
	}
	logLevel := strings.TrimSpace(s.cfg.LogLevel)
	if logLevel == "" {
		logLevel = "info"
	}
	return HostConfigResource{
		ID:                        1,
		BindAddress:               bind,
		Port:                      s.cfg.Port,
		SSLPort:                   9898,
		EnableSSL:                 false,
		LaunchBrowser:             false,
		AuthenticationMethod:      config.AuthMethodNone,
		AuthenticationRequired:    "enabled",
		AllowedHosts:              "*",
		AnalyticsEnabled:          false,
		LogLevel:                  logLevel,
		LogSizeLimit:              1,
		ConsoleLogLevel:           logLevel,
		Branch:                    "master",
		URLBase:                   s.cfg.URLBase,
		InstanceName:              defaultInstanceName,
		UpdateAutomatically:       false,
		UpdateMechanism:           "builtIn",
		ProxyEnabled:              false,
		ProxyType:                 "http",
		ProxyPort:                 8080,
		ProxyBypassLocalAddresses: true,
		CertificateValidation:     "enabled",
		BackupFolder:              "Backups",
		BackupInterval:            7,
		BackupRetention:           28,
		TrustCgnatIPAddresses:     false,
	}
}

func (s *Server) currentHostConfig(ctx context.Context) (HostConfigResource, error) {
	cfg := s.defaultHostConfig()
	row, err := s.store.ReadQueries().GetSetting(ctx, settingKeyHost)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("get host setting: %w", err)
	}
	if strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &cfg); uerr != nil {
			return cfg, fmt.Errorf("unmarshal host setting: %w", uerr)
		}
	}
	cfg.ID = 1
	if strings.TrimSpace(cfg.InstanceName) == "" {
		cfg.InstanceName = defaultInstanceName
	}
	cfg.APIKey = ""
	normalizeHostEnums(&cfg)
	return cfg, nil
}

func normalizeHostEnums(cfg *HostConfigResource) {
	if v, ok := normalizeEnum(cfg.AuthenticationMethod, "none", "basic", "forms", "external", "oidc"); ok {
		cfg.AuthenticationMethod = v
	} else {
		cfg.AuthenticationMethod = "none"
	}
	if v, ok := normalizeEnum(cfg.AuthenticationRequired, "enabled", "disabledForLocalAddresses", "disabledForLocalhost"); ok {
		cfg.AuthenticationRequired = v
	} else {
		cfg.AuthenticationRequired = "enabled"
	}
	if v, ok := normalizeEnum(cfg.UpdateMechanism, "builtIn", "script", "external", "apt", "docker"); ok {
		cfg.UpdateMechanism = v
	} else {
		cfg.UpdateMechanism = "builtIn"
	}
	if v, ok := normalizeEnum(cfg.ProxyType, "http", "socks4", "socks5"); ok {
		cfg.ProxyType = v
	} else {
		cfg.ProxyType = "http"
	}
	if v, ok := normalizeEnum(cfg.CertificateValidation, "enabled", "disabledForLocalAddresses", "disabled"); ok {
		cfg.CertificateValidation = v
	} else {
		cfg.CertificateValidation = "enabled"
	}
}

func maskHostSecrets(cfg HostConfigResource) HostConfigResource {
	if cfg.Password != "" {
		cfg.Password = maskedSecret
	}
	if cfg.PasswordConfirmation != "" {
		cfg.PasswordConfirmation = maskedSecret
	}
	if cfg.OIDCClientSecret != "" {
		cfg.OIDCClientSecret = maskedSecret
	}
	if cfg.ProxyPassword != "" {
		cfg.ProxyPassword = maskedSecret
	}
	if cfg.SSLCertPassword != "" {
		cfg.SSLCertPassword = maskedSecret
	}
	return cfg
}

func (s *Server) handleGetHostConfig(w http.ResponseWriter, r *http.Request) {
	state, ok := s.authorizedCredentials(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "Unauthorized", s.redactor)
		return
	}
	cfg, err := s.currentHostConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	cfg.APIKey = state.apiKey
	cfg.AuthenticationMethod = state.Method
	writeJSON(w, http.StatusOK, maskHostSecrets(cfg))
}

func (s *Server) handleGetHostConfigByID(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil || id != 1 {
		writeError(w, http.StatusNotFound, "Host config not found", s.redactor)
		return
	}
	s.handleGetHostConfig(w, r)
}

func (s *Server) handleUpdateHostConfig(w http.ResponseWriter, r *http.Request) {
	s.updateHostConfig(w, r)
}

func (s *Server) handleUpdateHostConfigByID(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil || id != 1 {
		writeError(w, http.StatusNotFound, "Host config not found", s.redactor)
		return
	}
	s.updateHostConfig(w, r)
}

func (s *Server) updateHostConfig(w http.ResponseWriter, r *http.Request) {
	rawBody, err := readJSONBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if !s.withCredentialWrite(r, func(state credentialSnapshot) {
		s.updateAuthorizedHostConfig(w, r, rawBody, state)
	}) {
		writeError(w, http.StatusUnauthorized, "Unauthorized", s.redactor)
	}
}

func (s *Server) updateAuthorizedHostConfig(w http.ResponseWriter, r *http.Request, rawBody []byte, state credentialSnapshot) {
	ctx := r.Context()
	existing, err := s.currentHostConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	existing.APIKey = state.apiKey
	existing.AuthenticationMethod = state.Method

	type hostConfigUpdateRequest struct {
		HostConfigResource
		RotateAPIKey          bool `json:"rotateApiKey,omitempty"`
		AllowAPIKeyChange     bool `json:"allowApiKeyChange,omitempty"`
		AllowSupersededAPIKey bool `json:"allowSupersededApiKey,omitempty"`
	}

	req := &hostConfigUpdateRequest{HostConfigResource: existing}
	if err := unmarshalStrictJSON(rawBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if req == nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: expected object", s.redactor)
		return
	}
	reqCfg := &req.HostConfigResource
	reqCfg.ID = 1

	var failures []ValidationFailure
	if v, ok := normalizeEnumDefault(reqCfg.AuthenticationMethod, "none", "none", "basic", "forms", "external", "oidc"); ok {
		reqCfg.AuthenticationMethod = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "authenticationMethod",
			ErrorMessage:   "authenticationMethod must be one of: none, basic, forms, external, oidc",
			AttemptedValue: reqCfg.AuthenticationMethod,
			Severity:       "error",
		})
	}
	if v, ok := normalizeEnumDefault(reqCfg.AuthenticationRequired, "enabled", "enabled", "disabledForLocalAddresses", "disabledForLocalhost"); ok {
		reqCfg.AuthenticationRequired = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "authenticationRequired",
			ErrorMessage:   "authenticationRequired must be one of: enabled, disabledForLocalAddresses, disabledForLocalhost",
			AttemptedValue: reqCfg.AuthenticationRequired,
			Severity:       "error",
		})
	}
	if v, ok := normalizeEnumDefault(reqCfg.UpdateMechanism, "builtIn", "builtIn", "script", "external", "apt", "docker"); ok {
		reqCfg.UpdateMechanism = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "updateMechanism",
			ErrorMessage:   "updateMechanism must be one of: builtIn, script, external, apt, docker",
			AttemptedValue: reqCfg.UpdateMechanism,
			Severity:       "error",
		})
	}
	if v, ok := normalizeEnumDefault(reqCfg.ProxyType, "http", "http", "socks4", "socks5"); ok {
		reqCfg.ProxyType = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "proxyType",
			ErrorMessage:   "proxyType must be one of: http, socks4, socks5",
			AttemptedValue: reqCfg.ProxyType,
			Severity:       "error",
		})
	}
	if v, ok := normalizeEnumDefault(reqCfg.CertificateValidation, "enabled", "enabled", "disabledForLocalAddresses", "disabled"); ok {
		reqCfg.CertificateValidation = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "certificateValidation",
			ErrorMessage:   "certificateValidation must be one of: enabled, disabledForLocalAddresses, disabled",
			AttemptedValue: reqCfg.CertificateValidation,
			Severity:       "error",
		})
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	if reqCfg.Password == maskedSecret {
		reqCfg.Password = existing.Password
	}
	reqCfg.PasswordConfirmation = ""
	if reqCfg.OIDCClientSecret == maskedSecret {
		reqCfg.OIDCClientSecret = existing.OIDCClientSecret
	}
	if reqCfg.ProxyPassword == maskedSecret {
		reqCfg.ProxyPassword = existing.ProxyPassword
	}
	if reqCfg.SSLCertPassword == maskedSecret {
		reqCfg.SSLCertPassword = existing.SSLCertPassword
	}
	if strings.TrimSpace(reqCfg.InstanceName) == "" {
		reqCfg.InstanceName = defaultInstanceName
	}

	allowSuperseded := req.AllowSupersededAPIKey || parseBoolQuery(r, "allowSupersededApiKey", false)
	explicitRotate := req.RotateAPIKey || req.AllowAPIKeyChange ||
		parseBoolQuery(r, "rotateApiKey", false) || parseBoolQuery(r, "allowApiKeyChange", false)

	currentKey := state.apiKey
	wantsRotation := false
	targetKey := currentKey
	if submittedAPIKey := strings.TrimSpace(reqCfg.APIKey); submittedAPIKey != "" && submittedAPIKey != currentKey {
		if s.isAPIKeyManagedByEnv() {
			writeError(w, http.StatusConflict, "API key is managed by TELECINE_API_KEY; update TELECINE_API_KEY and restart instead", s.redactor)
			return
		}
		if s.isSupersededAPIKey(submittedAPIKey) {
			if !allowSuperseded {
				writeError(w, http.StatusConflict, "API key was superseded by a newer key; reload host config or pass allowSupersededApiKey=true to explicitly restore it", s.redactor)
				return
			}
		} else if !explicitRotate {
			writeError(w, http.StatusConflict, "changing API key requires explicit rotation intent (rotateApiKey=true); omit apiKey when updating other host settings", s.redactor)
			return
		}
		wantsRotation = true
		targetKey = submittedAPIKey
	}
	if wantsRotation && reqCfg.rotationSecrets() != existing.rotationSecrets() {
		writeError(w, http.StatusBadRequest, "save host credential changes separately before rotating the API key", s.redactor)
		return
	}
	reqCfg.APIKey = targetKey

	reqCfg.AuthenticationMethod = state.Method

	persistedHostCfg := *reqCfg
	persistedHostCfg.APIKey = ""
	if s.redactor != nil {
		secrets := make([]string, 0, 5)
		for _, sec := range []string{reqCfg.Password, reqCfg.OIDCClientSecret, reqCfg.ProxyPassword, reqCfg.SSLCertPassword, reqCfg.APIKey} {
			if strings.TrimSpace(sec) != "" {
				secrets = append(secrets, sec)
			}
		}
		s.redactor.AddSecrets(secrets...)
	}
	if wantsRotation {
		if err := s.rotateAPIKey(w, r, state, targetKey, &persistedHostCfg); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, store.ErrAPIKeyRotationPending) {
				status = http.StatusConflict
			}
			writeError(w, status, err.Error(), s.redactor)
			return
		}
	} else if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if err := store.CheckNoPendingAPIKeyRotation(ctx, q); err != nil {
			return err
		}
		return s.saveSettingJSONTx(ctx, q, settingKeyHost, persistedHostCfg)
	}); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrAPIKeyRotationPending) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error(), s.redactor)
		return
	}

	writeJSON(w, http.StatusAccepted, maskHostSecrets(*reqCfg))
}

func (s *Server) isAPIKeyManagedByEnv() bool {
	s.authMu.RLock()
	managed := s.cfg != nil && s.cfg.APIKeyManagedByEnv()
	s.authMu.RUnlock()
	return managed
}

// --- Shared Setting Helpers ---

func (s *Server) saveSettingJSON(ctx context.Context, key string, val any) error {
	return s.saveSettingJSONTx(ctx, s.store.WriteQueries(), key, val)
}

func (s *Server) saveSettingJSONTx(ctx context.Context, q *sqlc.Queries, key string, val any) error {
	encoded, err := json.Marshal(val)
	if err != nil {
		return fmt.Errorf("marshal %s setting: %w", key, err)
	}
	now := formatTimeUTC(s.nowFn())
	if _, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       key,
		ValueJson: string(encoded),
		UpdatedAt: now,
	}); err != nil {
		return fmt.Errorf("upsert %s setting: %w", key, err)
	}
	return nil
}

func normalizeEnum(raw string, allowed ...string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	for _, opt := range allowed {
		if strings.EqualFold(trimmed, opt) {
			return opt, true
		}
	}
	return "", false
}

func normalizeEnumDefault(raw, def string, allowed ...string) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return def, true
	}
	return normalizeEnum(raw, allowed...)
}
