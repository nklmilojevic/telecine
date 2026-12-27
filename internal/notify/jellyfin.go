package notify

import (
	"context"
	"fmt"
	"net/http"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

type jellyfinNotifier struct {
	cfg      domain.NotificationConfig
	settings domain.JellyfinSettings
	baseURL  string
	client   *http.Client
	baseRed  *config.Redactor
	ownRed   *config.Redactor
	opts     options
}

func newJellyfinNotifier(cfg domain.NotificationConfig, settings domain.JellyfinSettings, o options) (*jellyfinNotifier, error) {
	baseURL, err := BuildBaseURL(settings.Host, settings.Port, settings.UseSSL, settings.URLBase)
	if err != nil {
		return nil, fmt.Errorf("jellyfin %q: %w", cfg.Name, err)
	}

	return &jellyfinNotifier{
		cfg:      cfg,
		settings: settings,
		baseURL:  baseURL,
		client:   o.resolvedHTTPClient(),
		baseRed:  o.redactor,
		ownRed:   newSecretRedactor(settings.APIKey),
		opts:     o,
	}, nil
}

func (j *jellyfinNotifier) Config() domain.NotificationConfig {
	return j.cfg
}

func (j *jellyfinNotifier) Test(ctx context.Context) error {
	targetURL := j.baseURL + "/System/Info"
	status, body, err := doJSONRequest(ctx, j.client, http.MethodGet, targetURL, nil, j.headers(), "", "")
	if err != nil {
		return combineRedactor(j.baseRed, j.ownRed, fmt.Errorf("jellyfin %q request failed: %w", j.cfg.Name, err))
	}
	if err := checkHTTPStatus(status, body); err != nil {
		return combineRedactor(j.baseRed, j.ownRed, fmt.Errorf("jellyfin %q: %w", j.cfg.Name, err))
	}
	return nil
}

func (j *jellyfinNotifier) Notify(ctx context.Context, event Event) error {
	if event.Type == EventTest {
		return j.Test(ctx)
	}
	if !j.settings.UpdateLibrary {
		return nil
	}
	if !isLibraryUpdateEvent(event.Type) {
		return nil
	}

	mappedPath := j.resolveMappedPath(event)
	if mappedPath == "" {
		return j.refreshLibrary(ctx)
	}

	payload := jellyfinMoviesUpdatedRequest{
		Updates: []jellyfinMovieUpdate{
			{
				Path:       mappedPath,
				UpdateType: jellyfinUpdateType(event),
			},
		},
	}

	targetURL := j.baseURL + "/Library/Media/Updated"
	status, body, err := doJSONRequest(ctx, j.client, http.MethodPost, targetURL, payload, j.headers(), "", "")
	if err != nil {
		return combineRedactor(j.baseRed, j.ownRed, fmt.Errorf("jellyfin %q update failed: %w", j.cfg.Name, err))
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		return j.refreshLibrary(ctx)
	}
	if err := checkHTTPStatus(status, body); err != nil {
		return combineRedactor(j.baseRed, j.ownRed, fmt.Errorf("jellyfin %q: %w", j.cfg.Name, err))
	}
	return nil
}

func (j *jellyfinNotifier) refreshLibrary(ctx context.Context) error {
	targetURL := j.baseURL + "/Library/Refresh"
	status, body, err := doJSONRequest(ctx, j.client, http.MethodPost, targetURL, nil, j.headers(), "", "")
	if err != nil {
		return combineRedactor(j.baseRed, j.ownRed, fmt.Errorf("jellyfin %q refresh failed: %w", j.cfg.Name, err))
	}
	if err := checkHTTPStatus(status, body); err != nil {
		return combineRedactor(j.baseRed, j.ownRed, fmt.Errorf("jellyfin %q refresh: %w", j.cfg.Name, err))
	}
	return nil
}

func (j *jellyfinNotifier) headers() map[string]string {
	if j.settings.APIKey == "" {
		return nil
	}
	return map[string]string{
		// Jellyfin 12 ignores X-Emby-Token by default; Emby still documents it.
		"Authorization": fmt.Sprintf("MediaBrowser Token=\"%s\"", j.settings.APIKey),
		"X-Emby-Token":  j.settings.APIKey,
	}
}

func (j *jellyfinNotifier) resolveMappedPath(event Event) string {
	rawPath := resolveEventMediaPath(event)
	return applyPathMapping(rawPath, j.settings.MapFrom, j.settings.MapTo)
}

func jellyfinUpdateType(event Event) string {
	switch event.Type {
	case EventDownload:
		if event.isUpgrade() {
			return "Modified"
		}
		return "Created"
	case EventUpgrade, EventRename:
		return "Modified"
	case EventMovieDelete, EventMovieFileDelete, EventSeriesDelete, EventEpisodeFileDelete, EventEpisodeFileDeleteForUpgrade:
		return "Deleted"
	default:
		return "Modified"
	}
}

type jellyfinMoviesUpdatedRequest struct {
	Updates []jellyfinMovieUpdate `json:"Updates"`
}

type jellyfinMovieUpdate struct {
	Path       string `json:"Path"`
	UpdateType string `json:"UpdateType"`
}
