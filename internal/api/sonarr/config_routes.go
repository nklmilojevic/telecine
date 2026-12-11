package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	settingKeyTVNaming          = "tv_naming"
	settingKeyTVMediaManagement = "tv_mediamanagement"
	settingKeyHost              = "host"
	defaultInstanceName         = "Telecine"
)

func (s *Server) registerConfigRoutes() {
	s.mux.HandleFunc("GET /api/v3/config/naming", s.handleGetNamingConfig)
	s.mux.HandleFunc("GET /api/v3/config/naming/{id}", s.handleGetNamingConfigByID)
	s.mux.HandleFunc("PUT /api/v3/config/naming", s.handleUpdateNamingConfig)
	s.mux.HandleFunc("PUT /api/v3/config/naming/{id}", s.handleUpdateNamingConfigByID)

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
	cfg, err := s.currentTVNamingConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, tvNamingToResource(cfg))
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
	current, err := s.currentTVNamingConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	res := tvNamingToResource(current)
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res.ID = 1

	colonFmt, ok := colonReplacementFromSonarrInt(res.ColonReplacementFormat)
	if !ok {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "colonReplacementFormat",
			ErrorMessage:   "colonReplacementFormat must be between 0 and 5",
			AttemptedValue: res.ColonReplacementFormat,
		}}, s.redactor)
		return
	}
	multiStyle, ok := multiEpisodeStyleFromSonarrInt(res.MultiEpisodeStyle)
	if !ok {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "multiEpisodeStyle",
			ErrorMessage:   "multiEpisodeStyle must be between 0 and 5",
			AttemptedValue: res.MultiEpisodeStyle,
		}}, s.redactor)
		return
	}

	updated := domain.TVNamingConfig{
		RenameEpisodes:               res.RenameEpisodes,
		ReplaceIllegalCharacters:     res.ReplaceIllegalCharacters,
		ColonReplacementFormat:       colonFmt,
		CustomColonReplacementFormat: res.CustomColonReplacementFormat,
		MultiEpisodeStyle:            multiStyle,
		StandardEpisodeFormat:        res.StandardEpisodeFormat,
		DailyEpisodeFormat:           res.DailyEpisodeFormat,
		AnimeEpisodeFormat:           res.AnimeEpisodeFormat,
		SeriesFolderFormat:           res.SeriesFolderFormat,
		SeasonFolderFormat:           res.SeasonFolderFormat,
		SpecialsFolderFormat:         res.SpecialsFolderFormat,
	}

	if err := s.saveSettingJSON(ctx, settingKeyTVNaming, updated); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	writeJSON(w, http.StatusAccepted, tvNamingToResource(updated))
}

func tvNamingToResource(cfg domain.TVNamingConfig) NamingConfigResource {
	return NamingConfigResource{
		ID:                           1,
		RenameEpisodes:               cfg.RenameEpisodes,
		ReplaceIllegalCharacters:     cfg.ReplaceIllegalCharacters,
		ColonReplacementFormat:       colonReplacementToSonarrInt(cfg.ColonReplacementFormat),
		CustomColonReplacementFormat: cfg.CustomColonReplacementFormat,
		MultiEpisodeStyle:            multiEpisodeStyleToSonarrInt(cfg.MultiEpisodeStyle),
		StandardEpisodeFormat:        cfg.StandardEpisodeFormat,
		DailyEpisodeFormat:           cfg.DailyEpisodeFormat,
		AnimeEpisodeFormat:           cfg.AnimeEpisodeFormat,
		SeriesFolderFormat:           cfg.SeriesFolderFormat,
		SeasonFolderFormat:           cfg.SeasonFolderFormat,
		SpecialsFolderFormat:         cfg.SpecialsFolderFormat,
	}
}

func colonReplacementToSonarrInt(c domain.ColonReplacementStyle) int {
	switch c {
	case domain.ColonReplacementStyleDelete:
		return 0
	case domain.ColonReplacementStyleDash:
		return 1
	case domain.ColonReplacementStyleSpaceDash:
		return 2
	case domain.ColonReplacementStyleSpaceDashSpace:
		return 3
	case domain.ColonReplacementStyleSmart:
		return 4
	case domain.ColonReplacementStyleCustom:
		return 5
	default:
		return 4
	}
}

func colonReplacementFromSonarrInt(v int) (domain.ColonReplacementStyle, bool) {
	switch v {
	case 0:
		return domain.ColonReplacementStyleDelete, true
	case 1:
		return domain.ColonReplacementStyleDash, true
	case 2:
		return domain.ColonReplacementStyleSpaceDash, true
	case 3:
		return domain.ColonReplacementStyleSpaceDashSpace, true
	case 4:
		return domain.ColonReplacementStyleSmart, true
	case 5:
		return domain.ColonReplacementStyleCustom, true
	default:
		return "", false
	}
}

func multiEpisodeStyleToSonarrInt(m domain.MultiEpisodeStyle) int {
	switch m {
	case domain.MultiEpisodeStyleExtend:
		return 0
	case domain.MultiEpisodeStyleDuplicate:
		return 1
	case domain.MultiEpisodeStyleRepeat:
		return 2
	case domain.MultiEpisodeStyleScene:
		return 3
	case domain.MultiEpisodeStyleRange:
		return 4
	case domain.MultiEpisodeStylePrefixedRange:
		return 5
	default:
		return 0
	}
}

func multiEpisodeStyleFromSonarrInt(v int) (domain.MultiEpisodeStyle, bool) {
	switch v {
	case 0:
		return domain.MultiEpisodeStyleExtend, true
	case 1:
		return domain.MultiEpisodeStyleDuplicate, true
	case 2:
		return domain.MultiEpisodeStyleRepeat, true
	case 3:
		return domain.MultiEpisodeStyleScene, true
	case 4:
		return domain.MultiEpisodeStyleRange, true
	case 5:
		return domain.MultiEpisodeStylePrefixedRange, true
	default:
		return "", false
	}
}

// --- MediaManagement Config ---

func defaultMediaManagementConfig() MediaManagementConfigResource {
	return MediaManagementConfigResource{
		ID: 1,
		AutoUnmonitorPreviouslyDownloadedEpisodes: false,
		RecycleBin:                      "",
		RecycleBinCleanupDays:           7,
		DownloadPropersAndRepacks:       string(decision.ProperDownloadPreferAndUpgrade),
		CreateEmptySeriesFolders:        false,
		DeleteEmptyFolders:              false,
		FileDate:                        "none",
		RescanAfterRefresh:              "always",
		SetPermissionsLinux:             false,
		ChmodFolder:                     "755",
		ChownGroup:                      "",
		EpisodeTitleRequired:            "always",
		SkipFreeSpaceCheckWhenGrabbing:  false,
		SkipFreeSpaceCheckWhenImporting: false,
		MinimumFreeSpaceWhenImporting:   100,
		CopyUsingHardlinks:              true,
		UseScriptImport:                 false,
		ScriptImportPath:                "",
		ImportExtraFiles:                false,
		ExtraFileExtensions:             "srt",
		EnableMediaInfo:                 true,
		SeasonPackUpgrade:               "all",
		SeasonPackUpgradeThreshold:      100.0,
	}
}

func (s *Server) currentMediaManagementConfig(ctx context.Context) (MediaManagementConfigResource, error) {
	cfg := defaultMediaManagementConfig()
	row, err := s.store.ReadQueries().GetSetting(ctx, settingKeyTVMediaManagement)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("get tv_mediamanagement setting: %w", err)
	}
	if strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &cfg); uerr != nil {
			return cfg, fmt.Errorf("unmarshal tv_mediamanagement setting: %w", uerr)
		}
	}
	cfg.ID = 1
	normalizeMediaManagementEnums(&cfg)
	return cfg, nil
}

func normalizeMediaManagementEnums(res *MediaManagementConfigResource) {
	if v, ok := normalizeEnum(res.DownloadPropersAndRepacks, "preferAndUpgrade", "doNotUpgrade", "doNotPrefer"); ok {
		res.DownloadPropersAndRepacks = v
	} else {
		res.DownloadPropersAndRepacks = string(decision.ProperDownloadPreferAndUpgrade)
	}
	if v, ok := normalizeEnum(res.FileDate, "none", "localAirDate", "utcAirDate"); ok {
		res.FileDate = v
	} else {
		res.FileDate = "none"
	}
	if v, ok := normalizeEnum(res.RescanAfterRefresh, "always", "afterManual", "never"); ok {
		res.RescanAfterRefresh = v
	} else {
		res.RescanAfterRefresh = "always"
	}
	if v, ok := normalizeEnum(res.EpisodeTitleRequired, "always", "bulkSeasonReleases", "never"); ok {
		res.EpisodeTitleRequired = v
	} else {
		res.EpisodeTitleRequired = "always"
	}
	if v, ok := normalizeEnum(res.SeasonPackUpgrade, "all", "threshold", "any"); ok {
		res.SeasonPackUpgrade = v
	} else {
		res.SeasonPackUpgrade = "all"
	}
}

func (s *Server) handleGetMediaManagementConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.currentMediaManagementConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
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
	res, err := s.currentMediaManagementConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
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
		})
	}
	if v, ok := normalizeEnumDefault(res.FileDate, "none", "none", "localAirDate", "utcAirDate"); ok {
		res.FileDate = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "fileDate",
			ErrorMessage:   "fileDate must be one of: none, localAirDate, utcAirDate",
			AttemptedValue: res.FileDate,
		})
	}
	if v, ok := normalizeEnumDefault(res.RescanAfterRefresh, "always", "always", "afterManual", "never"); ok {
		res.RescanAfterRefresh = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "rescanAfterRefresh",
			ErrorMessage:   "rescanAfterRefresh must be one of: always, afterManual, never",
			AttemptedValue: res.RescanAfterRefresh,
		})
	}
	if v, ok := normalizeEnumDefault(res.EpisodeTitleRequired, "always", "always", "bulkSeasonReleases", "never"); ok {
		res.EpisodeTitleRequired = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "episodeTitleRequired",
			ErrorMessage:   "episodeTitleRequired must be one of: always, bulkSeasonReleases, never",
			AttemptedValue: res.EpisodeTitleRequired,
		})
	}
	if v, ok := normalizeEnumDefault(res.SeasonPackUpgrade, "all", "all", "threshold", "any"); ok {
		res.SeasonPackUpgrade = v
	} else {
		failures = append(failures, ValidationFailure{
			PropertyName:   "seasonPackUpgrade",
			ErrorMessage:   "seasonPackUpgrade must be one of: all, threshold, any",
			AttemptedValue: res.SeasonPackUpgrade,
		})
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	if err := s.saveSettingJSON(ctx, settingKeyTVMediaManagement, res); err != nil {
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
		AuthenticationMethod:      "none",
		AuthenticationRequired:    "enabled",
		AllowedHosts:              "*",
		AnalyticsEnabled:          false,
		LogLevel:                  logLevel,
		LogSizeLimit:              1,
		ConsoleLogLevel:           logLevel,
		Branch:                    "main",
		URLBase:                   s.urlBase,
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

func (s *Server) authorizedHostAPIKey(r *http.Request) (string, bool) {
	if s.hostCredentials != nil {
		return s.hostCredentials.AuthorizedAPIKey(r)
	}
	apiKey := s.currentAPIKey()
	return apiKey, config.VerifyAPIKey(extractAPIKey(r), apiKey) || (s.sessionValidator != nil && s.sessionValidator(r))
}

func (s *Server) handleGetHostConfig(w http.ResponseWriter, r *http.Request) {
	apiKey, ok := s.authorizedHostAPIKey(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "Unauthorized", s.redactor)
		return
	}
	cfg, err := s.currentHostConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	cfg.APIKey = apiKey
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
	var rawBody json.RawMessage
	if err := decodeJSON(r, &rawBody); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var result hostConfigUpdateResult
	update := func(apiKey string) { result = s.updateAuthorizedHostConfig(r.Context(), rawBody, apiKey) }
	var authorized bool
	if s.hostCredentials != nil {
		authorized = s.hostCredentials.WithAuthorizedAPIKeyWrite(r, update)
	} else if apiKey, ok := s.authorizedHostAPIKey(r); ok {
		update(apiKey)
		authorized = true
	}
	switch {
	case !authorized:
		writeError(w, http.StatusUnauthorized, "Unauthorized", s.redactor)
	case result.err != nil:
		writeError(w, result.status, result.err.Error(), s.redactor)
	case len(result.failures) > 0:
		writeValidationErrors(w, result.status, result.failures, s.redactor)
	default:
		writeJSON(w, result.status, result.host)
	}
}

type hostConfigUpdateResult struct {
	status   int
	host     HostConfigResource
	failures []ValidationFailure
	err      error
}

func (s *Server) updateAuthorizedHostConfig(ctx context.Context, rawBody []byte, apiKey string) hostConfigUpdateResult {
	existing, err := s.currentHostConfig(ctx)
	if err != nil {
		return hostConfigUpdateResult{status: http.StatusInternalServerError, err: err}
	}
	existing.APIKey = apiKey

	reqCfg := existing
	if err := json.Unmarshal(rawBody, &reqCfg); err != nil {
		return hostConfigUpdateResult{status: http.StatusBadRequest, err: fmt.Errorf("invalid JSON: %w", err)}
	}
	reqCfg.ID = 1

	var failures []ValidationFailure
	if v, ok := normalizeEnumDefault(reqCfg.AuthenticationMethod, "none", "none", "basic", "forms", "external", "oidc"); ok {
		reqCfg.AuthenticationMethod = v
	} else {
		failures = append(failures, ValidationFailure{PropertyName: "authenticationMethod", ErrorMessage: "invalid authenticationMethod", AttemptedValue: reqCfg.AuthenticationMethod})
	}
	if v, ok := normalizeEnumDefault(reqCfg.AuthenticationRequired, "enabled", "enabled", "disabledForLocalAddresses", "disabledForLocalhost"); ok {
		reqCfg.AuthenticationRequired = v
	} else {
		failures = append(failures, ValidationFailure{PropertyName: "authenticationRequired", ErrorMessage: "invalid authenticationRequired", AttemptedValue: reqCfg.AuthenticationRequired})
	}
	if v, ok := normalizeEnumDefault(reqCfg.UpdateMechanism, "builtIn", "builtIn", "script", "external", "apt", "docker"); ok {
		reqCfg.UpdateMechanism = v
	} else {
		failures = append(failures, ValidationFailure{PropertyName: "updateMechanism", ErrorMessage: "invalid updateMechanism", AttemptedValue: reqCfg.UpdateMechanism})
	}
	if v, ok := normalizeEnumDefault(reqCfg.ProxyType, "http", "http", "socks4", "socks5"); ok {
		reqCfg.ProxyType = v
	} else {
		failures = append(failures, ValidationFailure{PropertyName: "proxyType", ErrorMessage: "invalid proxyType", AttemptedValue: reqCfg.ProxyType})
	}
	if v, ok := normalizeEnumDefault(reqCfg.CertificateValidation, "enabled", "enabled", "disabledForLocalAddresses", "disabled"); ok {
		reqCfg.CertificateValidation = v
	} else {
		failures = append(failures, ValidationFailure{PropertyName: "certificateValidation", ErrorMessage: "invalid certificateValidation", AttemptedValue: reqCfg.CertificateValidation})
	}
	requestedKey := strings.TrimSpace(reqCfg.APIKey)
	if requestedKey != "" && !config.VerifyAPIKey(requestedKey, apiKey) {
		failures = append(failures, ValidationFailure{
			PropertyName: "apiKey",
			ErrorMessage: "API key cannot be changed via Sonarr host config; use the shared host config endpoint to rotate the API key",
		})
	}
	if len(failures) > 0 {
		return hostConfigUpdateResult{status: http.StatusBadRequest, failures: failures}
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
	reqCfg.APIKey = apiKey

	toStore := reqCfg
	toStore.APIKey = ""
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if err := store.CheckNoPendingAPIKeyRotation(ctx, q); err != nil {
			return err
		}
		return s.saveSettingJSONTx(ctx, q, settingKeyHost, toStore)
	}); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrAPIKeyRotationPending) {
			status = http.StatusConflict
		}
		return hostConfigUpdateResult{status: status, err: err}
	}

	return hostConfigUpdateResult{status: http.StatusAccepted, host: maskHostSecrets(reqCfg)}
}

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
