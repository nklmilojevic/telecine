package indexer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

var (
	// ErrUnauthorized indicates the indexer rejected credentials or API key.
	ErrUnauthorized = errors.New("indexer unauthorized")
	// ErrRateLimited indicates the indexer throttled requests (HTTP 429 or Newznab limit error).
	ErrRateLimited = errors.New("indexer rate limited")
	// ErrTransient indicates a temporary upstream or transport failure safe for retry/backoff.
	ErrTransient = errors.New("indexer transient error")
	// ErrInvalidResponse indicates malformed XML or unexpected response structure from an indexer.
	ErrInvalidResponse = errors.New("invalid indexer response")
)

// IndexerError represents a structured error from an indexer HTTP or XML API call.
type IndexerError struct {
	Kind       error
	StatusCode int
	APICode    int
	Message    string
	RetryAfter time.Duration
	Err        error
}

// Error returns a redacted human-readable error message.
func (e *IndexerError) Error() string {
	var parts []string
	if e.Kind != nil {
		parts = append(parts, e.Kind.Error())
	} else {
		parts = append(parts, "indexer error")
	}
	if e.StatusCode > 0 {
		parts = append(parts, fmt.Sprintf("http %d", e.StatusCode))
	}
	if e.APICode > 0 {
		parts = append(parts, fmt.Sprintf("code %d", e.APICode))
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	} else if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	return strings.Join(parts, ": ")
}

// Unwrap exposes the sentinel error kind and wrapped underlying error for errors.Is / errors.As.
func (e *IndexerError) Unwrap() []error {
	var errs []error
	if e.Kind != nil {
		errs = append(errs, e.Kind)
	}
	if e.Err != nil {
		errs = append(errs, e.Err)
	}
	return errs
}

// Category describes an indexer search category and its subcategories from t=caps.
type Category struct {
	ID            int        `json:"id"`
	Name          string     `json:"name"`
	Subcategories []Category `json:"subcategories,omitempty"`
}

// Capabilities describes what search operations and parameters an indexer advertises via t=caps.
type Capabilities struct {
	SearchAvailable      bool       `json:"searchAvailable"`
	MovieSearchAvailable bool       `json:"movieSearchAvailable"`
	TVSearchAvailable    bool       `json:"tvSearchAvailable"`
	SupportsTMDBID       bool       `json:"supportsTmdbId"`
	SupportsIMDbID       bool       `json:"supportsImdbId"`
	SupportsTVDBID       bool       `json:"supportsTvdbId"`
	SupportsRageID       bool       `json:"supportsRageId"`
	SupportsTVMazeID     bool       `json:"supportsTvMazeId"`
	SupportedParams      []string   `json:"supportedParams,omitempty"`
	MovieSupportedParams []string   `json:"movieSupportedParams,omitempty"`
	TVSupportedParams    []string   `json:"tvSupportedParams,omitempty"`
	Categories           []Category `json:"categories,omitempty"`
}

// QueryType identifies a Newznab/Torznab search action (t=...).
type QueryType string

const (
	QueryTypeSearch   QueryType = "search"
	QueryTypeMovie    QueryType = "movie"
	QueryTypeTVSearch QueryType = "tvsearch"
)

// MovieQuery specifies criteria for searching a movie on an indexer.
type MovieQuery struct {
	Title  string
	Year   int
	TMDBID int
	IMDbID string
}

// TVSearchQuery specifies criteria for searching a TV series or episode via t=tvsearch.
type TVSearchQuery struct {
	Title      string
	TVDBID     int
	IMDbID     string
	Season     *int
	Episode    *int
	Categories []int
}

// SearchQuery specifies unified search criteria across t=search, t=movie, and t=tvsearch.
type SearchQuery struct {
	Type       QueryType        `json:"type,omitempty"`
	MediaType  domain.MediaType `json:"mediaType,omitempty"`
	Query      string           `json:"query,omitempty"`
	Year       int              `json:"year,omitempty"`
	TMDBID     int              `json:"tmdbId,omitempty"`
	IMDbID     string           `json:"imdbId,omitempty"`
	TVDBID     int              `json:"tvdbId,omitempty"`
	Season     *int             `json:"season,omitempty"`
	Episode    *int             `json:"episode,omitempty"`
	Categories []int            `json:"categories,omitempty"`
	Limit      int              `json:"limit,omitempty"`
	Offset     int              `json:"offset,omitempty"`
}

// ReleaseAttrs holds parsed Torznab/Newznab attributes not stored directly on domain.ReleaseInfo.
type ReleaseAttrs struct {
	TVDBID     int   `json:"tvdbId,omitempty"`
	Season     *int  `json:"season,omitempty"`
	Episode    *int  `json:"episode,omitempty"`
	RageID     int   `json:"rageId,omitempty"`
	TVMazeID   int   `json:"tvMazeId,omitempty"`
	Grabs      *int  `json:"grabs,omitempty"`
	Categories []int `json:"categories,omitempty"`
}

// ParsedRelease pairs a domain.ReleaseInfo with its extended Newznab/Torznab attributes.
type ParsedRelease struct {
	Release domain.ReleaseInfo `json:"release"`
	Attrs   ReleaseAttrs       `json:"attrs,omitempty"`
}

// DownloadedPayload contains a downloaded .torrent, .nzb, or resolved magnet: URI.
type DownloadedPayload struct {
	Protocol    domain.Protocol `json:"protocol"`
	Filename    string          `json:"filename,omitempty"`
	ContentType string          `json:"contentType,omitempty"`
	Data        []byte          `json:"-"`
	MagnetURL   string          `json:"magnetUrl,omitempty"`
	Torrent     *TorrentMeta    `json:"torrent,omitempty"`
	Magnet      *MagnetMeta     `json:"magnet,omitempty"`
}

// Client interacts with a configured Torznab or Newznab indexer.
type Client interface {
	Config() domain.IndexerConfig
	Test(ctx context.Context) (*Capabilities, error)
	FetchRSS(ctx context.Context) ([]domain.ReleaseInfo, error)
	SearchMovie(ctx context.Context, query MovieQuery) ([]domain.ReleaseInfo, error)
	FetchDownload(ctx context.Context, downloadURL string) (*DownloadedPayload, error)
}

// SearchClient extends Client with TV search, general search, and extended attribute parsing.
type SearchClient interface {
	Client
	FetchRSSTV(ctx context.Context) ([]domain.ReleaseInfo, error)
	SearchTV(ctx context.Context, query TVSearchQuery) ([]domain.ReleaseInfo, error)
	SearchGeneral(ctx context.Context, query SearchQuery) ([]domain.ReleaseInfo, error)
	SearchParsed(ctx context.Context, query SearchQuery) ([]ParsedRelease, error)
	FetchRSSParsed(ctx context.Context, mediaType domain.MediaType) ([]ParsedRelease, error)
}

// Option configures a Client constructed via NewClient.
type Option func(*clientOptions)

type clientOptions struct {
	httpClient *http.Client
	timeout    time.Duration
	redactor   *config.Redactor
	userAgent  string
	nowFn      func() time.Time
}

// WithHTTPClient sets the underlying HTTP client used for indexer requests.
func WithHTTPClient(c *http.Client) Option {
	return func(o *clientOptions) {
		if c != nil {
			o.httpClient = c
		}
	}
}

// WithTimeout sets the request timeout when no custom HTTP client is supplied.
func WithTimeout(d time.Duration) Option {
	return func(o *clientOptions) {
		if d > 0 {
			o.timeout = d
		}
	}
}

// WithRedactor attaches an additional secret redactor to scrub errors.
func WithRedactor(r *config.Redactor) Option {
	return func(o *clientOptions) {
		if r != nil {
			o.redactor = r
		}
	}
}

// WithUserAgent overrides the User-Agent header sent on indexer requests.
func WithUserAgent(ua string) Option {
	return func(o *clientOptions) {
		if strings.TrimSpace(ua) != "" {
			o.userAgent = strings.TrimSpace(ua)
		}
	}
}

// WithClock overrides the clock used for parsing HTTP-date Retry-After headers.
func WithClock(now func() time.Time) Option {
	return func(o *clientOptions) {
		if now != nil {
			o.nowFn = now
		}
	}
}

// NewClient constructs a Torznab or Newznab Client from cfg.
func NewClient(cfg domain.IndexerConfig, opts ...Option) (Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	var (
		baseURL              string
		apiPath              string
		apiKey               string
		categories           []int
		additionalParameters string
		removeYear           bool
	)

	switch s := cfg.Settings.(type) {
	case domain.TorznabSettings:
		baseURL = s.BaseURL
		apiPath = s.APIPath
		apiKey = s.APIKey
		categories = append([]int(nil), s.Categories...)
		additionalParameters = s.AdditionalParameters
		removeYear = s.RemoveYear
	case domain.NewznabSettings:
		baseURL = s.BaseURL
		apiPath = s.APIPath
		apiKey = s.APIKey
		categories = append([]int(nil), s.Categories...)
		additionalParameters = s.AdditionalParameters
		removeYear = s.RemoveYear
	default:
		return nil, fmt.Errorf("unsupported indexer settings type %T", cfg.Settings)
	}

	options := clientOptions{
		timeout:   defaultIndexerTimeout,
		userAgent: defaultUserAgent,
		nowFn:     func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}

	ownRedactor := config.NewRedactor(apiKey)
	redact := func(s string) string {
		out := ownRedactor.RedactString(s)
		if options.redactor != nil {
			out = options.redactor.RedactString(out)
		}
		return out
	}

	endpointURL, err := buildAPIEndpoint(baseURL, apiPath)
	if err != nil {
		return nil, fmt.Errorf("%s", redact(err.Error()))
	}

	httpClient := options.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: options.timeout}
	}

	return &nabClient{
		cfg:                  cfg,
		endpointURL:          endpointURL,
		apiKey:               apiKey,
		categories:           categories,
		additionalParameters: additionalParameters,
		removeYear:           removeYear,
		httpClient:           httpClient,
		userAgent:            options.userAgent,
		nowFn:                options.nowFn,
		redact:               redact,
	}, nil
}

func buildAPIEndpoint(rawBase, rawAPIPath string) (*url.URL, error) {
	base := strings.TrimSpace(rawBase)
	if base == "" {
		return nil, errors.New("indexer baseUrl is required")
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("invalid indexer baseUrl: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("indexer baseUrl must use http or https scheme, got %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("indexer baseUrl must include a host")
	}

	apiPath := strings.TrimSpace(rawAPIPath)
	if apiPath == "" {
		apiPath = "/api"
	}
	basePath := strings.TrimRight(u.Path, "/")
	cleanAPIPath := strings.TrimLeft(apiPath, "/")
	if cleanAPIPath != "" {
		u.Path = basePath + "/" + cleanAPIPath
	} else if basePath == "" {
		u.Path = "/"
	} else {
		u.Path = basePath
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u, nil
}
