package download

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

var (
	// ErrInvalidConfig indicates invalid or incomplete download client configuration or request parameters.
	ErrInvalidConfig = errors.New("invalid download client configuration")
	// ErrAuth indicates authentication or authorization failed against the download client.
	ErrAuth = errors.New("download client authentication failed")
	// ErrNotFound indicates the requested download item was not found.
	ErrNotFound = errors.New("download item not found")
	// ErrReadOnly indicates a mutating operation was attempted on a read-only download client.
	ErrReadOnly = errors.New("download client is read-only")
	// ErrItemNotReady indicates an item the client still has is not ready
	// to remove: it is being written to again. It stays where it is.
	ErrItemNotReady = errors.New("download item is not ready")
	// ErrRequestFailed indicates an unexpected protocol, network, or remote API error.
	ErrRequestFailed = errors.New("download client request failed")
)

// ItemStatus represents the normalized lifecycle state of a download client item.
type ItemStatus string

const (
	ItemStatusQueued      ItemStatus = "queued"
	ItemStatusDownloading ItemStatus = "downloading"
	ItemStatusPaused      ItemStatus = "paused"
	ItemStatusCompleted   ItemStatus = "completed"
	ItemStatusWarning     ItemStatus = "warning"
	ItemStatusFailed      ItemStatus = "failed"
)

// DownloadItem represents a single download entry returned by a download client.
type DownloadItem struct {
	DownloadID         string
	Title              string
	Category           string
	Protocol           domain.Protocol
	TotalSize          int64
	RemainingSize      int64
	RemainingTime      *time.Duration
	OutputPath         string
	Status             ItemStatus
	ClientStatus       string
	ClientStatusDetail string
	Message            string
	CanMoveFiles       bool
	CanBeRemoved       bool
	IsEncrypted        bool
	SeedRatio          float64
	AddedAt            *time.Time
}

// AddRequest describes a torrent or NZB submission to a download client.
type AddRequest struct {
	Title       string
	DownloadURL string // magnet URI or remote URL
	Filename    string // e.g. "Movie.2024.torrent" or "Movie.2024.nzb"
	Data        []byte // raw .torrent or .nzb bytes (preferred when present)
	Category    string
	MediaType   domain.MediaType // optional media type used when Category is empty
	Paused      bool
	InfoHash    string // optional hint
}

// ClientInfo describes a verified download client connection and its output roots.
type ClientInfo struct {
	Name        string
	Version     string
	OutputRoots []string
}

// Client defines the unified contract for interacting with supported download clients.
type Client interface {
	Config() domain.DownloadClientConfig
	Protocol() domain.Protocol
	Test(ctx context.Context) (*ClientInfo, error)
	Add(ctx context.Context, req AddRequest) (downloadID string, err error)
	GetItems(ctx context.Context) ([]DownloadItem, error)
	RemoveItem(ctx context.Context, downloadID string, deleteData bool) error
	MarkItemAsImported(ctx context.Context, downloadID string) error
}

// Option customizes download client construction.
type Option func(*clientOptions)

type clientOptions struct {
	httpClient    *http.Client
	redactor      *config.Redactor
	timeout       time.Duration
	userAgent     string
	now           func() time.Time
	movieCategory string
	tvCategory    string
}

func defaultClientOptions() clientOptions {
	return clientOptions{
		timeout:   defaultHTTPTimeout,
		userAgent: defaultUserAgent,
		now:       func() time.Time { return time.Now().UTC() },
	}
}

// WithHTTPClient sets a custom HTTP client for HTTP-based download clients.
func WithHTTPClient(hc *http.Client) Option {
	return func(o *clientOptions) {
		if hc != nil {
			o.httpClient = hc
		}
	}
}

// WithRedactor supplies an additional secret redactor applied to all returned errors.
func WithRedactor(r *config.Redactor) Option {
	return func(o *clientOptions) {
		if r != nil {
			o.redactor = r
		}
	}
}

// WithTimeout configures the default HTTP client timeout when no custom HTTP client is supplied.
func WithTimeout(d time.Duration) Option {
	return func(o *clientOptions) {
		if d > 0 {
			o.timeout = d
		}
	}
}

// WithUserAgent sets the User-Agent header sent on HTTP requests.
func WithUserAgent(ua string) Option {
	return func(o *clientOptions) {
		if ua != "" {
			o.userAgent = ua
		}
	}
}

// WithNow overrides the clock function used by clients (primarily for testing).
func WithNow(fn func() time.Time) Option {
	return func(o *clientOptions) {
		if fn != nil {
			o.now = fn
		}
	}
}

// WithMovieCategory configures the category used for movie downloads.
func WithMovieCategory(category string) Option {
	return func(o *clientOptions) {
		o.movieCategory = category
	}
}

// WithTVCategory configures the category used for TV series downloads.
func WithTVCategory(category string) Option {
	return func(o *clientOptions) {
		o.tvCategory = category
	}
}

// WithCategories configures separate movie and TV categories on a download client.
func WithCategories(movieCategory, tvCategory string) Option {
	return func(o *clientOptions) {
		o.movieCategory = movieCategory
		o.tvCategory = tvCategory
	}
}

// NewClient constructs a download Client for the configured DownloadClientKind.
func NewClient(cfg domain.DownloadClientConfig, opts ...Option) (Client, error) {
	if isNilSettings(cfg.Settings) {
		return nil, fmt.Errorf("%w: download client %q requires settings", ErrInvalidConfig, cfg.Name)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidConfig, err.Error())
	}

	options := defaultClientOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}

	switch cfg.Kind {
	case domain.DownloadClientKindQBittorrent:
		s, ok := extractQBittorrentSettings(cfg.Settings)
		if !ok {
			return nil, fmt.Errorf("%w: invalid qbittorrent settings", ErrInvalidConfig)
		}
		return newQBittorrentClient(cfg, s, options)
	case domain.DownloadClientKindTransmission:
		s, ok := extractTransmissionSettings(cfg.Settings)
		if !ok {
			return nil, fmt.Errorf("%w: invalid transmission settings", ErrInvalidConfig)
		}
		return newTransmissionClient(cfg, s, options)
	case domain.DownloadClientKindSABnzbd:
		s, ok := extractSABnzbdSettings(cfg.Settings)
		if !ok {
			return nil, fmt.Errorf("%w: invalid sabnzbd settings", ErrInvalidConfig)
		}
		return newSABnzbdClient(cfg, s, options)
	case domain.DownloadClientKindNZBGet:
		s, ok := extractNZBGetSettings(cfg.Settings)
		if !ok {
			return nil, fmt.Errorf("%w: invalid nzbget settings", ErrInvalidConfig)
		}
		return newNZBGetClient(cfg, s, options)
	case domain.DownloadClientKindBlackhole:
		s, ok := extractBlackholeSettings(cfg.Settings)
		if !ok {
			return nil, fmt.Errorf("%w: invalid blackhole settings", ErrInvalidConfig)
		}
		return newBlackholeClient(cfg, s, options)
	default:
		return nil, fmt.Errorf("%w: unknown download client kind %q", ErrInvalidConfig, cfg.Kind)
	}
}

func isNilSettings(raw domain.DownloadClientSettings) bool {
	if raw == nil {
		return true
	}
	switch v := raw.(type) {
	case *domain.QBittorrentSettings:
		return v == nil
	case *domain.TransmissionSettings:
		return v == nil
	case *domain.SABnzbdSettings:
		return v == nil
	case *domain.NZBGetSettings:
		return v == nil
	case *domain.BlackholeSettings:
		return v == nil
	default:
		return false
	}
}

func extractQBittorrentSettings(raw domain.DownloadClientSettings) (domain.QBittorrentSettings, bool) {
	switch v := raw.(type) {
	case domain.QBittorrentSettings:
		return v, true
	case *domain.QBittorrentSettings:
		if v == nil {
			return domain.QBittorrentSettings{}, false
		}
		return *v, true
	default:
		return domain.QBittorrentSettings{}, false
	}
}

func extractTransmissionSettings(raw domain.DownloadClientSettings) (domain.TransmissionSettings, bool) {
	switch v := raw.(type) {
	case domain.TransmissionSettings:
		return v, true
	case *domain.TransmissionSettings:
		if v == nil {
			return domain.TransmissionSettings{}, false
		}
		return *v, true
	default:
		return domain.TransmissionSettings{}, false
	}
}

func extractSABnzbdSettings(raw domain.DownloadClientSettings) (domain.SABnzbdSettings, bool) {
	switch v := raw.(type) {
	case domain.SABnzbdSettings:
		return v, true
	case *domain.SABnzbdSettings:
		if v == nil {
			return domain.SABnzbdSettings{}, false
		}
		return *v, true
	default:
		return domain.SABnzbdSettings{}, false
	}
}

func extractNZBGetSettings(raw domain.DownloadClientSettings) (domain.NZBGetSettings, bool) {
	switch v := raw.(type) {
	case domain.NZBGetSettings:
		return v, true
	case *domain.NZBGetSettings:
		if v == nil {
			return domain.NZBGetSettings{}, false
		}
		return *v, true
	default:
		return domain.NZBGetSettings{}, false
	}
}

func extractBlackholeSettings(raw domain.DownloadClientSettings) (domain.BlackholeSettings, bool) {
	switch v := raw.(type) {
	case domain.BlackholeSettings:
		return v, true
	case *domain.BlackholeSettings:
		if v == nil {
			return domain.BlackholeSettings{}, false
		}
		return *v, true
	default:
		return domain.BlackholeSettings{}, false
	}
}

// ImportMarker is a client that says what telling it an import finished
// (MarkItemAsImported) does: it moves the item to PostImportCategory, out
// of the categories Telecine lists. "" is a client for which telling it
// does nothing.
type ImportMarker interface {
	PostImportCategory() string
}

// ErrNothingRemoved marks a removal that failed before deleting anything
// of the item, whatever else the error says: a removal that fails without
// it may have deleted part of the item.
var ErrNothingRemoved = errors.New("nothing of the item was removed")

// nothingRemoved is err, marked ErrNothingRemoved, with err's message.
type nothingRemoved struct{ err error }

func (e nothingRemoved) Error() string   { return e.err.Error() }
func (e nothingRemoved) Unwrap() []error { return []error{ErrNothingRemoved, e.err} }

// NothingRemoved marks err as a removal that deleted nothing.
func NothingRemoved(err error) error {
	if err == nil || errors.Is(err, ErrNothingRemoved) {
		return err
	}
	return nothingRemoved{err}
}

// RemovalRefused reports a removal the client refused for an item it
// keeps: a blackhole watching the library, or an item not ready to remove.
// The item stays; the user resolves it there or asks again later.
func RemovalRefused(err error) bool {
	return errors.Is(err, ErrWatchFolderInLibrary) || errors.Is(err, ErrItemNotReady)
}

var (
	_ ImportMarker = (*qBittorrentClient)(nil)
	_ ImportMarker = (*transmissionClient)(nil)
	_ ImportMarker = (*blackholeClient)(nil)
	_ ImportMarker = (*nzbgetClient)(nil)
	_ ImportMarker = (*sabnzbdClient)(nil)
)
