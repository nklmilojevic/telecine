package prowlarrimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
)

const maxAPIResponseBytes = 64 << 20 // 64 MiB safety limit per API response

var errHTTPNotFound = errors.New("http 404 not found")

type apiClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	redactor   *config.Redactor
}

// ReadLiveAPI fetches configuration and provider resources from a live Prowlarr /api/v1 instance.
func ReadLiveAPI(
	ctx context.Context,
	baseURL, apiKey string,
	httpClient *http.Client,
	redactor *config.Redactor,
) (Snapshot, error) {
	trimmedURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedURL == "" {
		return Snapshot{}, errors.New("prowlarr URL must not be empty")
	}
	u, err := url.Parse(trimmedURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Snapshot{}, errors.New("invalid prowlarr URL")
	}
	trimmedKey := strings.TrimSpace(apiKey)
	if trimmedKey == "" {
		return Snapshot{}, errors.New("prowlarr API key must not be empty")
	}

	c := &apiClient{
		baseURL:    trimmedURL,
		apiKey:     trimmedKey,
		httpClient: migrationcred.SameOriginClient(httpClient, u),
		redactor:   redactor,
	}

	snap := Snapshot{
		Source:         "live_api",
		ProwlarrAPIKey: trimmedKey,
	}

	if err := c.fetchTags(ctx, &snap); err != nil {
		return Snapshot{}, c.redactErr(err)
	}
	if err := c.fetchIndexers(ctx, &snap); err != nil {
		return Snapshot{}, c.redactErr(err)
	}
	if err := c.fetchIndexerProxies(ctx, &snap); err != nil {
		return Snapshot{}, c.redactErr(err)
	}
	if err := c.fetchDownloadClients(ctx, &snap); err != nil {
		return Snapshot{}, c.redactErr(err)
	}
	if err := c.fetchNotifications(ctx, &snap); err != nil {
		return Snapshot{}, c.redactErr(err)
	}
	c.tryFetchHostAPIKey(ctx, &snap)

	return snap, nil
}

func (c *apiClient) redactString(s string) string {
	if s == "" {
		return ""
	}
	out := s
	if c.apiKey != "" {
		out = strings.ReplaceAll(out, c.apiKey, "[REDACTED]")
	}
	if c.redactor != nil {
		out = c.redactor.RedactString(out)
	} else {
		out = config.NewRedactor().RedactString(out)
	}
	return out
}

func (c *apiClient) redactErr(err error) error {
	if err == nil {
		return nil
	}
	return &redactedError{message: c.redactString(err.Error()), cause: err}
}

type redactedError struct {
	message string
	cause   error
}

func (e *redactedError) Error() string        { return e.message }
func (e *redactedError) Is(target error) bool { return errors.Is(e.cause, target) }

func (c *apiClient) getJSON(ctx context.Context, endpoint string, dst any) error {
	reqURL := c.baseURL + endpoint
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return fmt.Errorf("build request %s: %w", endpoint, migrationcred.SafeRequestError(err))
	}
	req.Header.Set("X-Api-Key", c.apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", endpoint, migrationcred.SafeRequestError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("GET %s: %w", endpoint, errHTTPNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GET %s returned HTTP %d", endpoint, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read response %s: %w", endpoint, migrationcred.SafeRequestError(err))
	}
	if int64(len(body)) > maxAPIResponseBytes {
		return fmt.Errorf("response from %s exceeds %d bytes", endpoint, maxAPIResponseBytes)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("decode %s JSON: %w", endpoint, err)
	}
	return nil
}

type apiField struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

func propMapFromFields(fields []apiField) propMap {
	raw := make(map[string]any, len(fields))
	for _, f := range fields {
		if strings.TrimSpace(f.Name) != "" {
			raw[f.Name] = f.Value
		}
	}
	return newPropMapFromMap(raw)
}

func (c *apiClient) recordMasked(snap *Snapshot, mp *MaskedCredentialProvider) {
	if mp == nil {
		return
	}
	snap.MaskedSecretFields = append(snap.MaskedSecretFields, *mp)
	warn := fmt.Sprintf(
		"%s %q (%s) returned masked secret field(s) (%s); re-enter credentials in telecine (existing secrets preserved on update)",
		mp.Kind, mp.Name, mp.Implementation, strings.Join(mp.MaskedFields, ", "),
	)
	snap.Warnings = append(snap.Warnings, c.redactString(warn))
}

func (c *apiClient) fetchTags(ctx context.Context, snap *Snapshot) error {
	var rows []domain.Tag
	if err := c.getJSON(ctx, "/api/v1/tag", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		r.Label = strings.TrimSpace(r.Label)
		if r.Label == "" {
			continue
		}
		snap.Tags = append(snap.Tags, r)
	}
	return nil
}

func (c *apiClient) fetchIndexers(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                      int64      `json:"id"`
		Name                    string     `json:"name"`
		Fields                  []apiField `json:"fields"`
		Implementation          string     `json:"implementation"`
		ConfigContract          string     `json:"configContract"`
		Tags                    []int64    `json:"tags"`
		Enable                  bool       `json:"enable"`
		EnableRss               *bool      `json:"enableRss"`
		EnableAutomaticSearch   *bool      `json:"enableAutomaticSearch"`
		EnableInteractiveSearch *bool      `json:"enableInteractiveSearch"`
		Priority                int        `json:"priority"`
	}
	if err := c.getJSON(ctx, "/api/v1/indexer", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		enableRSS := r.Enable
		if r.EnableRss != nil {
			enableRSS = *r.EnableRss
		}
		enableAuto := r.Enable
		if r.EnableAutomaticSearch != nil {
			enableAuto = *r.EnableAutomaticSearch
		}
		enableInteractive := r.Enable
		if r.EnableInteractiveSearch != nil {
			enableInteractive = *r.EnableInteractiveSearch
		}

		cfg, sp, mp := convertIndexer(
			r.ID, r.Name, r.Implementation, r.ConfigContract,
			enableRSS, enableAuto, enableInteractive,
			r.Priority, r.Tags, propMapFromFields(r.Fields),
		)
		if sp != nil {
			snap.SkippedProviders = append(snap.SkippedProviders, *sp)
			continue
		}
		c.recordMasked(snap, mp)
		cfg = scrubIndexerMaskedSecrets(cfg)
		snap.Indexers = append(snap.Indexers, cfg)
	}
	return nil
}

func (c *apiClient) fetchIndexerProxies(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID             int64      `json:"id"`
		Name           string     `json:"name"`
		Fields         []apiField `json:"fields"`
		Implementation string     `json:"implementation"`
		ConfigContract string     `json:"configContract"`
		Tags           []int64    `json:"tags"`
	}
	if err := c.getJSON(ctx, "/api/v1/indexerproxy", &rows); err != nil {
		return err
	}
	for pos, r := range rows {
		cfg, sp, mp := convertIndexerProxy(
			r.ID, r.Name, r.Implementation, r.ConfigContract,
			r.Tags, propMapFromFields(r.Fields),
		)
		if sp != nil {
			snap.rejectedProxySelectors = append(snap.rejectedProxySelectors, rejectedProxySelector{pos, strings.TrimSpace(r.Name), r.Tags})
			snap.SkippedProviders = append(snap.SkippedProviders, *sp)
			continue
		}
		c.recordMasked(snap, mp)
		if strings.TrimSpace(cfg.Password) == maskedSecret {
			cfg.Password = ""
		}
		snap.IndexerProxies = append(snap.IndexerProxies, cfg)
	}
	return nil
}

func (c *apiClient) fetchDownloadClients(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                       int64      `json:"id"`
		Name                     string     `json:"name"`
		Fields                   []apiField `json:"fields"`
		Implementation           string     `json:"implementation"`
		ConfigContract           string     `json:"configContract"`
		Tags                     []int64    `json:"tags"`
		Enable                   bool       `json:"enable"`
		Priority                 int        `json:"priority"`
		RemoveCompletedDownloads *bool      `json:"removeCompletedDownloads"`
		RemoveFailedDownloads    *bool      `json:"removeFailedDownloads"`
	}
	if err := c.getJSON(ctx, "/api/v1/downloadclient", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		removeCompleted := true
		if r.RemoveCompletedDownloads != nil {
			removeCompleted = *r.RemoveCompletedDownloads
		}
		removeFailed := true
		if r.RemoveFailedDownloads != nil {
			removeFailed = *r.RemoveFailedDownloads
		}
		cfg, sp, mp := convertDownloadClient(
			r.ID, r.Name, r.Implementation, r.ConfigContract,
			r.Enable, r.Priority, removeCompleted, removeFailed,
			r.Tags, propMapFromFields(r.Fields),
		)
		if sp != nil {
			snap.SkippedProviders = append(snap.SkippedProviders, *sp)
			continue
		}
		c.recordMasked(snap, mp)
		cfg = scrubDownloadClientMaskedSecrets(cfg)
		snap.DownloadClients = append(snap.DownloadClients, cfg)
	}
	return nil
}

func (c *apiClient) fetchNotifications(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                          int64      `json:"id"`
		Name                        string     `json:"name"`
		Fields                      []apiField `json:"fields"`
		Implementation              string     `json:"implementation"`
		ConfigContract              string     `json:"configContract"`
		Tags                        []int64    `json:"tags"`
		OnGrab                      bool       `json:"onGrab"`
		OnDownload                  bool       `json:"onDownload"`
		OnUpgrade                   bool       `json:"onUpgrade"`
		OnRename                    bool       `json:"onRename"`
		OnMovieAdded                bool       `json:"onMovieAdded"`
		OnMovieDelete               bool       `json:"onMovieDelete"`
		OnMovieFileDelete           bool       `json:"onMovieFileDelete"`
		OnMovieFileDeleteForUpgrade bool       `json:"onMovieFileDeleteForUpgrade"`
		OnHealthIssue               bool       `json:"onHealthIssue"`
		IncludeHealthWarnings       bool       `json:"includeHealthWarnings"`
		OnHealthRestored            bool       `json:"onHealthRestored"`
		OnApplicationUpdate         bool       `json:"onApplicationUpdate"`
		OnManualInteractionRequired bool       `json:"onManualInteractionRequired"`
	}
	if err := c.getJSON(ctx, "/api/v1/notification", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		triggers := domain.NotificationTriggers{
			OnGrab:                      r.OnGrab,
			OnDownload:                  r.OnDownload,
			OnUpgrade:                   r.OnUpgrade,
			OnRename:                    r.OnRename,
			OnMovieAdded:                r.OnMovieAdded,
			OnMovieDelete:               r.OnMovieDelete,
			OnMovieFileDelete:           r.OnMovieFileDelete,
			OnMovieFileDeleteForUpgrade: r.OnMovieFileDeleteForUpgrade,
			OnHealthIssue:               r.OnHealthIssue,
			OnHealthRestored:            r.OnHealthRestored,
			OnApplicationUpdate:         r.OnApplicationUpdate,
			OnManualInteractionRequired: r.OnManualInteractionRequired,
			IncludeHealthWarnings:       r.IncludeHealthWarnings,
		}
		cfg, sp, mp := convertNotification(
			r.ID, r.Name, r.Implementation, r.ConfigContract,
			triggers, r.Tags, propMapFromFields(r.Fields),
		)
		if sp != nil {
			snap.SkippedProviders = append(snap.SkippedProviders, *sp)
			continue
		}
		c.recordMasked(snap, mp)
		cfg = scrubNotificationMaskedSecrets(cfg)
		snap.Notifications = append(snap.Notifications, cfg)
	}
	return nil
}

func (c *apiClient) tryFetchHostAPIKey(ctx context.Context, snap *Snapshot) {
	var host struct {
		APIKey string `json:"apiKey"`
	}
	err := c.getJSON(ctx, "/api/v1/config/host", &host)
	if err != nil {
		if errors.Is(err, errHTTPNotFound) {
			return
		}
		snap.Warnings = append(snap.Warnings, c.redactString(fmt.Sprintf("could not fetch /api/v1/config/host: %v", err)))
		return
	}
	k := strings.TrimSpace(host.APIKey)
	if k != "" && k != maskedSecret {
		snap.ProwlarrAPIKey = k
	}
}

func scrubIndexerMaskedSecrets(cfg domain.IndexerConfig) domain.IndexerConfig {
	switch s := cfg.Settings.(type) {
	case domain.TorznabSettings:
		if strings.TrimSpace(s.APIKey) == maskedSecret {
			s.APIKey = ""
			cfg.Settings = s
		}
	case domain.NewznabSettings:
		if strings.TrimSpace(s.APIKey) == maskedSecret {
			s.APIKey = ""
			cfg.Settings = s
		}
	}
	return cfg
}

func scrubDownloadClientMaskedSecrets(cfg domain.DownloadClientConfig) domain.DownloadClientConfig {
	switch s := cfg.Settings.(type) {
	case domain.QBittorrentSettings:
		if strings.TrimSpace(s.APIKey) == maskedSecret {
			s.APIKey = ""
		}
		if strings.TrimSpace(s.Password) == maskedSecret {
			s.Password = ""
		}
		cfg.Settings = s
	case domain.TransmissionSettings:
		if strings.TrimSpace(s.Password) == maskedSecret {
			s.Password = ""
			cfg.Settings = s
		}
	case domain.SABnzbdSettings:
		if strings.TrimSpace(s.APIKey) == maskedSecret {
			s.APIKey = ""
		}
		if strings.TrimSpace(s.Password) == maskedSecret {
			s.Password = ""
		}
		cfg.Settings = s
	case domain.NZBGetSettings:
		if strings.TrimSpace(s.Password) == maskedSecret {
			s.Password = ""
			cfg.Settings = s
		}
	}
	return cfg
}

func scrubNotificationMaskedSecrets(cfg domain.NotificationConfig) domain.NotificationConfig {
	switch s := cfg.Settings.(type) {
	case domain.WebhookSettings:
		if strings.TrimSpace(s.Password) == maskedSecret {
			s.Password = ""
			cfg.Settings = s
		}
	case domain.AppriseSettings:
		if strings.TrimSpace(s.AuthPassword) == maskedSecret {
			s.AuthPassword = ""
			cfg.Settings = s
		}
	case domain.PlexSettings:
		if strings.TrimSpace(s.AuthToken) == maskedSecret {
			s.AuthToken = ""
			cfg.Settings = s
		}
	case domain.JellyfinSettings:
		if strings.TrimSpace(s.APIKey) == maskedSecret {
			s.APIKey = ""
			cfg.Settings = s
		}
	}
	return cfg
}
