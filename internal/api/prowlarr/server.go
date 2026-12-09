package prowlarr

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store"
)

const (
	defaultVersion      = "1.32.2.4987"
	defaultInstanceName = "Telecine"
	defaultSearchTTL    = 30 * time.Minute
	maskedSecretValue   = "********"
)

// SearchGrabRequest is the body sent to POST /api/v1/search to grab a release.
type SearchGrabRequest struct {
	GUID        string `json:"guid"`
	IndexerID   int64  `json:"indexerId"`
	Title       string `json:"title,omitempty"`
	DownloadURL string `json:"downloadUrl,omitempty"`
	MagnetURL   string `json:"magnetUrl,omitempty"`
	InfoHash    string `json:"infoHash,omitempty"`
	Protocol    string `json:"protocol,omitempty"`
	MediaType   string `json:"mediaType,omitempty"`
	Categories  []int  `json:"categories,omitempty"`
}

// GrabReleaseFunc submits a grabbed release to an external target (e.g. a download client).
type GrabReleaseFunc func(ctx context.Context, req SearchGrabRequest) error

// ServerConfig configures the Prowlarr v1 HTTP server.
type ServerConfig struct {
	Store                 *store.Store
	APIKey                string
	APIKeyFunc            func() string
	URLBase               string
	Version               string
	InstanceName          string
	Logger                *slog.Logger
	Redactor              *config.Redactor
	StartTime             time.Time
	Now                   func() time.Time
	Hub                   *indexer.Hub
	StatsRecorder         indexer.StatsRecorder
	IndexerClientFactory  indexer.ClientFactory
	DownloadClientFactory func(domain.DownloadClientConfig) (download.Client, error)
	GrabRelease           GrabReleaseFunc
	SessionValidator      func(*http.Request) bool
}

// Server implements Prowlarr's /api/v1 and Torznab proxy (/{id}/api) HTTP endpoints.
type Server struct {
	store                 *store.Store
	apiKey                string
	apiKeyFunc            func() string
	sessionValidator      func(*http.Request) bool
	urlBase               string
	version               string
	instanceName          string
	logger                *slog.Logger
	redactor              *config.Redactor
	startTime             time.Time
	now                   func() time.Time
	hub                   *indexer.Hub
	statsRecorder         indexer.StatsRecorder
	indexerClientFactory  indexer.ClientFactory
	downloadClientFactory func(domain.DownloadClientConfig) (download.Client, error)
	grabRelease           GrabReleaseFunc

	mux     *http.ServeMux
	handler http.Handler
	cache   *searchCache
}

// NewServer creates a Prowlarr API v1 server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("prowlarr server requires a store")
	}

	urlBase := normalizeURLBase(cfg.URLBase)
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = defaultVersion
	}
	instanceName := strings.TrimSpace(cfg.InstanceName)
	if instanceName == "" {
		instanceName = defaultInstanceName
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	redactor := cfg.Redactor
	if redactor == nil {
		redactor = config.NewRedactor()
	}
	if cfg.APIKey != "" {
		redactor.AddSecrets(cfg.APIKey)
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	startTime := cfg.StartTime
	if startTime.IsZero() {
		startTime = nowFn()
	}

	stats := cfg.StatsRecorder
	if stats == nil {
		stats = indexer.NewStoreStatsRecorder(
			cfg.Store,
			indexer.WithStatsClock(nowFn),
			indexer.WithStatsRedactor(redactor),
		)
	}

	hub := cfg.Hub
	if hub == nil {
		opts := []indexer.HubOption{
			indexer.WithHubStats(stats),
			indexer.WithHubClock(nowFn),
			indexer.WithHubRedactor(redactor),
		}
		if cfg.IndexerClientFactory != nil {
			opts = append(opts, indexer.WithHubClientFactory(cfg.IndexerClientFactory))
		}
		hub = indexer.NewHub(opts...)
	}

	s := &Server{
		store:                 cfg.Store,
		apiKey:                cfg.APIKey,
		apiKeyFunc:            cfg.APIKeyFunc,
		sessionValidator:      cfg.SessionValidator,
		urlBase:               urlBase,
		version:               version,
		instanceName:          instanceName,
		logger:                logger,
		redactor:              redactor,
		startTime:             startTime,
		now:                   nowFn,
		hub:                   hub,
		statsRecorder:         stats,
		indexerClientFactory:  cfg.IndexerClientFactory,
		downloadClientFactory: cfg.DownloadClientFactory,
		grabRelease:           cfg.GrabRelease,
		mux:                   http.NewServeMux(),
		cache:                 newSearchCache(nowFn),
	}

	if s.indexerClientFactory == nil {
		s.indexerClientFactory = defaultIndexerClientFactory(redactor, nowFn)
	}
	if s.grabRelease == nil {
		s.grabRelease = s.defaultGrabRelease
	}

	s.registerRoutes()
	s.handler = s.buildHandler()
	return s, nil
}

// ServeHTTP handles incoming HTTP requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func defaultIndexerClientFactory(redactor *config.Redactor, nowFn func() time.Time) indexer.ClientFactory {
	return func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (indexer.Client, error) {
		httpClient, err := indexer.NewProxyHTTPClient(proxy, 30*time.Second)
		if err != nil {
			return nil, err
		}
		opts := []indexer.Option{
			indexer.WithHTTPClient(httpClient),
			indexer.WithClock(nowFn),
		}
		if redactor != nil {
			opts = append(opts, indexer.WithRedactor(redactor))
		}
		return indexer.NewClient(cfg, opts...)
	}
}

func (s *Server) currentAPIKey() string {
	if s.apiKeyFunc != nil {
		return s.apiKeyFunc()
	}
	return s.apiKey
}

func normalizeURLBase(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	return strings.TrimRight(trimmed, "/")
}

type cachedSearchEntry struct {
	release    domain.ReleaseInfo
	categories []int
	storedAt   time.Time
}

type searchCache struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]cachedSearchEntry
}

func newSearchCache(now func() time.Time) *searchCache {
	return &searchCache{
		now:     now,
		entries: make(map[string]cachedSearchEntry),
	}
}

func cacheKey(indexerID int64, guid string) string {
	return fmt.Sprintf("%d::%s", indexerID, guid)
}

func (c *searchCache) put(parsed []indexer.ParsedRelease) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	for k, e := range c.entries {
		if now.Sub(e.storedAt) > defaultSearchTTL {
			delete(c.entries, k)
		}
	}
	for _, p := range parsed {
		if p.Release.GUID == "" {
			continue
		}
		cats := make([]int, len(p.Attrs.Categories))
		copy(cats, p.Attrs.Categories)
		c.entries[cacheKey(p.Release.IndexerID, p.Release.GUID)] = cachedSearchEntry{
			release:    p.Release,
			categories: cats,
			storedAt:   now,
		}
	}
}

func (c *searchCache) get(indexerID int64, guid string) (cachedSearchEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[cacheKey(indexerID, guid)]
	if !ok {
		return cachedSearchEntry{}, false
	}
	if c.now().Sub(entry.storedAt) > defaultSearchTTL {
		delete(c.entries, cacheKey(indexerID, guid))
		return cachedSearchEntry{}, false
	}
	return entry, true
}
