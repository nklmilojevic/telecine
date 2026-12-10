package notify

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	defaultHTTPTimeout    = 30 * time.Second
	defaultScriptTimeout  = 30 * time.Second
	defaultMaxOutputBytes = 64 << 10 // 64 KiB
	defaultInstanceName   = "Telecine"
	maxErrorBodyBytes     = 4 << 10 // 4 KiB
	maxResponseBodyBytes  = 2 << 20 // 2 MiB
)

// EventType identifies a lifecycle notification event.
type EventType string

const (
	EventTest                        EventType = "test"
	EventGrab                        EventType = "grab"
	EventDownload                    EventType = "download"
	EventUpgrade                     EventType = "upgrade"
	EventRename                      EventType = "rename"
	EventMovieAdded                  EventType = "movie_added"
	EventMovieDelete                 EventType = "movie_delete"
	EventMovieFileDelete             EventType = "movie_file_delete"
	EventSeriesAdd                   EventType = "series_add"
	EventSeriesDelete                EventType = "series_delete"
	EventEpisodeFileDelete           EventType = "episode_file_delete"
	EventEpisodeFileDeleteForUpgrade EventType = "episode_file_delete_for_upgrade"
	EventHealthIssue                 EventType = "health_issue"
	EventHealthRestored              EventType = "health_restored"
	EventApplicationUpdate           EventType = "application_update"
	EventManualInteractionRequired   EventType = "manual_interaction_required"
)

// Valid reports whether t is a supported EventType.
func (t EventType) Valid() bool {
	switch t {
	case EventTest,
		EventGrab,
		EventDownload,
		EventUpgrade,
		EventRename,
		EventMovieAdded,
		EventMovieDelete,
		EventMovieFileDelete,
		EventSeriesAdd,
		EventSeriesDelete,
		EventEpisodeFileDelete,
		EventEpisodeFileDeleteForUpgrade,
		EventHealthIssue,
		EventHealthRestored,
		EventApplicationUpdate,
		EventManualInteractionRequired:
		return true
	default:
		return false
	}
}

var arrEventTypes = map[EventType]string{
	EventTest:                        "Test",
	EventGrab:                        "Grab",
	EventDownload:                    "Download",
	EventUpgrade:                     "Download",
	EventRename:                      "Rename",
	EventMovieAdded:                  "MovieAdded",
	EventMovieDelete:                 "MovieDelete",
	EventMovieFileDelete:             "MovieFileDelete",
	EventSeriesAdd:                   "SeriesAdd",
	EventSeriesDelete:                "SeriesDelete",
	EventEpisodeFileDelete:           "EpisodeFileDelete",
	EventEpisodeFileDeleteForUpgrade: "EpisodeFileDelete",
	EventHealthIssue:                 "Health",
	EventHealthRestored:              "HealthRestored",
	EventApplicationUpdate:           "ApplicationUpdate",
	EventManualInteractionRequired:   "ManualInteractionRequired",
}

// RadarrEventType returns the Radarr-compatible eventType string.
func (t EventType) RadarrEventType() string {
	if s, ok := arrEventTypes[t]; ok {
		return s
	}
	return string(t)
}

// SonarrEventType returns the Sonarr-compatible eventType string.
func (t EventType) SonarrEventType() string {
	if s, ok := arrEventTypes[t]; ok {
		return s
	}
	return string(t)
}

// Event carries lifecycle payload data to notification connections.
type Event struct {
	Type                EventType
	InstanceName        string
	ApplicationURL      string
	Movie               *domain.Movie
	MovieFile           *domain.MovieFile
	DeletedFiles        []domain.MovieFile
	Series              *domain.Series
	Episodes            []domain.Episode
	EpisodeFile         *domain.EpisodeFile
	DeletedEpisodeFiles []domain.EpisodeFile
	Release             *domain.ReleaseInfo
	DownloadClient      string
	DownloadID          string
	IsUpgrade           bool
	HealthMessage       string
	HealthLevel         string
	Timestamp           time.Time
}

func (e Event) isUpgrade() bool {
	return e.IsUpgrade || e.Type == EventUpgrade || e.Type == EventEpisodeFileDeleteForUpgrade
}

func (e Event) isSeriesEvent() bool {
	return e.Series != nil ||
		e.EpisodeFile != nil ||
		len(e.Episodes) > 0 ||
		len(e.DeletedEpisodeFiles) > 0 ||
		e.Type == EventSeriesAdd ||
		e.Type == EventSeriesDelete ||
		e.Type == EventEpisodeFileDelete ||
		e.Type == EventEpisodeFileDeleteForUpgrade
}

func (e Event) isMovieEvent() bool {
	return e.Movie != nil ||
		e.MovieFile != nil ||
		len(e.DeletedFiles) > 0 ||
		e.Type == EventMovieAdded ||
		e.Type == EventMovieDelete ||
		e.Type == EventMovieFileDelete
}

func (e Event) mediaTags() []int64 {
	if e.Movie != nil {
		return e.Movie.Tags
	}
	if e.Series != nil {
		return e.Series.Tags
	}
	return nil
}

// Notifier delivers lifecycle notifications or library refresh triggers.
type Notifier interface {
	Config() domain.NotificationConfig
	Test(ctx context.Context) error
	Notify(ctx context.Context, event Event) error
}

type options struct {
	httpClient     *http.Client
	redactor       *config.Redactor
	timeout        time.Duration
	maxOutputBytes int64
	instanceName   string
	applicationURL string
	now            func() time.Time
}

func defaultOptions() options {
	return options{
		timeout:        defaultScriptTimeout,
		maxOutputBytes: defaultMaxOutputBytes,
		instanceName:   defaultInstanceName,
		now:            func() time.Time { return time.Now().UTC() },
	}
}

// Option customizes notifier construction.
type Option func(*options)

// WithHTTPClient overrides the HTTP client used by HTTP-based notifiers.
func WithHTTPClient(client *http.Client) Option {
	return func(o *options) {
		o.httpClient = client
	}
}

// WithRedactor sets a shared secret redactor for returned errors.
func WithRedactor(r *config.Redactor) Option {
	return func(o *options) {
		o.redactor = r
	}
}

// WithTimeout overrides the execution/request timeout for notifiers.
func WithTimeout(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.timeout = d
		}
	}
}

// WithMaxOutputBytes overrides the stdout/stderr capture limit for CustomScript.
func WithMaxOutputBytes(n int64) Option {
	return func(o *options) {
		if n > 0 {
			o.maxOutputBytes = n
		}
	}
}

// WithInstanceName sets the fallback instance name when Event.InstanceName is empty.
func WithInstanceName(name string) Option {
	return func(o *options) {
		o.instanceName = name
	}
}

// WithApplicationURL sets the fallback application URL when Event.ApplicationURL is empty.
func WithApplicationURL(rawURL string) Option {
	return func(o *options) {
		o.applicationURL = rawURL
	}
}

// WithNow overrides the clock used for event timestamps.
func WithNow(fn func() time.Time) Option {
	return func(o *options) {
		if fn != nil {
			o.now = fn
		}
	}
}

func (o options) resolvedHTTPClient() *http.Client {
	if o.httpClient != nil {
		return o.httpClient
	}
	timeout := o.timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &http.Client{Timeout: timeout}
}

func (o options) normalizeEvent(event Event) Event {
	if event.InstanceName == "" {
		event.InstanceName = o.instanceName
	}
	if event.InstanceName == "" {
		event.InstanceName = defaultInstanceName
	}
	if event.ApplicationURL == "" {
		event.ApplicationURL = o.applicationURL
	}
	if event.Timestamp.IsZero() && o.now != nil {
		event.Timestamp = o.now()
	}
	return event
}

// NewNotifier constructs the concrete Notifier for cfg.Kind.
func NewNotifier(cfg domain.NotificationConfig, opts ...Option) (Notifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	switch cfg.Kind {
	case domain.NotificationKindWebhook:
		settings, ok := cfg.Settings.(domain.WebhookSettings)
		if !ok {
			return nil, fmt.Errorf("invalid settings type %T for kind %q", cfg.Settings, cfg.Kind)
		}
		return newWebhookNotifier(cfg, settings, o)
	case domain.NotificationKindDiscord:
		settings, ok := cfg.Settings.(domain.DiscordSettings)
		if !ok {
			return nil, fmt.Errorf("invalid settings type %T for kind %q", cfg.Settings, cfg.Kind)
		}
		return newDiscordNotifier(cfg, settings, o)
	case domain.NotificationKindApprise:
		settings, ok := cfg.Settings.(domain.AppriseSettings)
		if !ok {
			return nil, fmt.Errorf("invalid settings type %T for kind %q", cfg.Settings, cfg.Kind)
		}
		return newAppriseNotifier(cfg, settings, o)
	case domain.NotificationKindPlex:
		settings, ok := cfg.Settings.(domain.PlexSettings)
		if !ok {
			return nil, fmt.Errorf("invalid settings type %T for kind %q", cfg.Settings, cfg.Kind)
		}
		return newPlexNotifier(cfg, settings, o)
	case domain.NotificationKindJellyfin:
		settings, ok := cfg.Settings.(domain.JellyfinSettings)
		if !ok {
			return nil, fmt.Errorf("invalid settings type %T for kind %q", cfg.Settings, cfg.Kind)
		}
		return newJellyfinNotifier(cfg, settings, o)
	case domain.NotificationKindCustomScript:
		settings, ok := cfg.Settings.(domain.CustomScriptSettings)
		if !ok {
			return nil, fmt.Errorf("invalid settings type %T for kind %q", cfg.Settings, cfg.Kind)
		}
		return newCustomScriptNotifier(cfg, settings, o)
	default:
		return nil, fmt.Errorf("unsupported notification kind %q", cfg.Kind)
	}
}
