package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

type appriseNotifier struct {
	cfg       domain.NotificationConfig
	settings  domain.AppriseSettings
	serverURL string
	client    *http.Client
	baseRed   *config.Redactor
	ownRed    *config.Redactor
	opts      options
}

func newAppriseNotifier(cfg domain.NotificationConfig, settings domain.AppriseSettings, o options) (*appriseNotifier, error) {
	u, err := validateHTTPURL(settings.ServerURL)
	if err != nil {
		return nil, fmt.Errorf("apprise %q: %w", cfg.Name, err)
	}
	if strings.TrimSpace(settings.ConfigurationKey) == "" && strings.TrimSpace(settings.StatelessURLs) == "" {
		return nil, fmt.Errorf("apprise %q: configurationKey or statelessUrls is required", cfg.Name)
	}

	secrets := make([]string, 0, 4)
	if settings.AuthPassword != "" {
		secrets = append(secrets, settings.AuthPassword)
	}
	if settings.ConfigurationKey != "" {
		secrets = append(secrets, settings.ConfigurationKey)
	}
	if settings.StatelessURLs != "" {
		secrets = append(secrets, settings.StatelessURLs)
	}
	if u.User != nil {
		if pass, ok := u.User.Password(); ok && pass != "" {
			secrets = append(secrets, pass)
		}
	}

	return &appriseNotifier{
		cfg:       cfg,
		settings:  settings,
		serverURL: strings.TrimRight(strings.TrimSpace(settings.ServerURL), "/"),
		client:    o.resolvedHTTPClient(),
		baseRed:   o.redactor,
		ownRed:    newSecretRedactor(secrets...),
		opts:      o,
	}, nil
}

func (a *appriseNotifier) Config() domain.NotificationConfig {
	return a.cfg
}

func (a *appriseNotifier) Test(ctx context.Context) error {
	return a.Notify(ctx, Event{Type: EventTest})
}

func (a *appriseNotifier) Notify(ctx context.Context, event Event) error {
	ev := a.opts.normalizeEvent(event)
	targetURL, payload, err := a.buildRequest(ev)
	if err != nil {
		return combineRedactor(a.baseRed, a.ownRed, fmt.Errorf("apprise %q: %w", a.cfg.Name, err))
	}

	status, body, err := doJSONRequest(
		ctx,
		a.client,
		http.MethodPost,
		targetURL,
		payload,
		nil,
		a.settings.AuthUsername,
		a.settings.AuthPassword,
	)
	if err != nil {
		return combineRedactor(a.baseRed, a.ownRed, fmt.Errorf("apprise %q request failed: %w", a.cfg.Name, err))
	}
	if err := checkHTTPStatus(status, body); err != nil {
		return combineRedactor(a.baseRed, a.ownRed, fmt.Errorf("apprise %q: %w", a.cfg.Name, err))
	}
	return nil
}

type apprisePayload struct {
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Type   string   `json:"type"`
	Tag    string   `json:"tag,omitempty"`
	URLs   string   `json:"urls,omitempty"`
	Attach []string `json:"attach,omitempty"`
}

func (a *appriseNotifier) buildRequest(ev Event) (string, apprisePayload, error) {
	title, body := formatEventTitleAndBody(ev)
	payload := apprisePayload{
		Title: title,
		Body:  body,
		Type:  resolveAppriseType(a.settings.NotificationType, ev),
	}

	if a.settings.IncludePoster {
		if poster := eventPosterRemoteURL(ev); poster != "" {
			payload.Attach = []string{poster}
		}
	}

	configKey := strings.TrimSpace(a.settings.ConfigurationKey)
	if configKey != "" {
		if len(a.settings.Tags) > 0 {
			payload.Tag = strings.Join(a.settings.Tags, ",")
		}
		return a.serverURL + "/notify/" + url.PathEscape(configKey), payload, nil
	}

	stateless := strings.TrimSpace(a.settings.StatelessURLs)
	if stateless == "" {
		return "", apprisePayload{}, errors.New("configurationKey or statelessUrls is required")
	}
	payload.URLs = stateless
	return a.serverURL + "/notify", payload, nil
}

func resolveAppriseType(configured string, ev Event) string {
	switch strings.ToLower(strings.TrimSpace(configured)) {
	case "info", "success", "warning", "failure":
		return strings.ToLower(strings.TrimSpace(configured))
	}

	switch ev.Type {
	case EventDownload, EventUpgrade, EventHealthRestored:
		return "success"
	case EventHealthIssue:
		if isHealthWarning(ev.HealthLevel) {
			return "warning"
		}
		return "failure"
	case EventManualInteractionRequired:
		return "warning"
	default:
		return "info"
	}
}
