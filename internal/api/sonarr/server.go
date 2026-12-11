package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	defaultSonarrVersion   = "4.0.14.2939"
	defaultReleaseCacheTTL = 30 * time.Minute
	defaultReleaseCacheMax = 2048
)

var (
	// ErrCommandNotFound is returned when a command ID does not exist.
	ErrCommandNotFound = errors.New("command not found")
	// ErrUnknownCommand is returned when a command name is unrecognized.
	ErrUnknownCommand = errors.New("unknown command")
	// ErrCommandConflict is returned when an active command on the same target uses conflicting options.
	ErrCommandConflict = errors.New("conflicting active command")
	// ErrQueueItemNotFound is returned when a queue item ID does not exist.
	ErrQueueItemNotFound = errors.New("queue item not found")
)

// QueueEntry represents a tracked download item in Sonarr's queue.
type QueueEntry struct {
	ID                  int64
	DownloadClientID    int64
	Title               string
	Protocol            domain.Protocol
	Indexer             string
	OutputPath          string
	Size                int64
	SizeLeft            int64
	TimeLeft            *time.Duration
	EstimatedCompletion *time.Time
	Added               *time.Time
	State               domain.TrackedDownloadState
	Status              domain.TrackedDownloadStatus
	ClientStatus        string
	ClientStatusDetail  string
	StatusMessages      []domain.TrackedDownloadStatusMessage
	ErrorMessage        string
	DownloadID          string
	SeriesID            *int64
	EpisodeID           *int64
	SeasonNumber        *int
	Quality             *domain.QualityModel
}

// TVCommandExecutor decouples Sonarr HTTP routes from scheduler.Service.
// Wave 4D wires scheduler.Service via a thin adapter in cmd/telecine.
type TVCommandExecutor interface {
	EnqueueCommand(ctx context.Context, name string, body map[string]any) (CommandResource, error)
	ListCommands(ctx context.Context) ([]CommandResource, error)
	GetCommand(ctx context.Context, id int64) (CommandResource, error)
	AbortCommand(ctx context.Context, id int64) error
	ListTasks(ctx context.Context) []TaskResource
	ListQueue(ctx context.Context) ([]QueueEntry, error)
	RemoveQueueItem(ctx context.Context, id int64, removeFromClient, blocklist bool) error
}

// ReleaseGrabber handles grabbing a TV release to a download client.
type ReleaseGrabber func(ctx context.Context, series domain.Series, episodes []domain.Episode, release domain.ReleaseInfo) error

// HostCredentials selects the shared live key and serializes authorized host writes.
type HostCredentials interface {
	AuthorizedAPIKey(*http.Request) (string, bool)
	WithAuthorizedAPIKeyWrite(*http.Request, func(string)) bool
}

// ServerConfig configures the Sonarr v3 compatible HTTP API server.
type ServerConfig struct {
	Config          *config.Config
	URLBase         string
	APIKey          string
	APIKeyFunc      func() string
	Store           *store.Store
	Series          *library.SeriesService
	TVMetadata      metadata.TVProvider
	Importer        *importer.Importer
	Prober          mediainfo.Prober
	CommandExecutor TVCommandExecutor
	ReleaseGrabber  ReleaseGrabber
	StatsRecorder   indexer.StatsRecorder
	Redactor        *config.Redactor
	Logger          *slog.Logger
	UIHandler       http.Handler
	Version         string
	StartTime       time.Time
	Now             func() time.Time

	IndexerFactory        func(domain.IndexerConfig) (indexer.Client, error)
	DownloadClientFactory func(domain.DownloadClientConfig) (download.Client, error)
	NotifierFactory       func(domain.NotificationConfig) (notify.Notifier, error)
	SessionValidator      func(*http.Request) bool
	HostCredentials       HostCredentials
}

// Server serves the Sonarr /api/v3 HTTP contract.
type Server struct {
	cfg                   *config.Config
	urlBase               string
	apiKeyMu              sync.RWMutex
	apiKey                string
	apiKeyFunc            func() string
	hostCredentials       HostCredentials
	sessionValidator      func(*http.Request) bool
	store                 *store.Store
	series                *library.SeriesService
	tvMeta                metadata.TVProvider
	importer              *importer.Importer
	prober                mediainfo.Prober
	executor              TVCommandExecutor
	releaseGrabber        ReleaseGrabber
	stats                 indexer.StatsRecorder
	redactor              *config.Redactor
	logger                *slog.Logger
	uiHandler             http.Handler
	version               string
	startTime             time.Time
	nowFn                 func() time.Time
	indexerFactory        func(domain.IndexerConfig) (indexer.Client, error)
	customIndexerFactory  bool
	downloadClientFactory func(domain.DownloadClientConfig) (download.Client, error)
	notifierFactory       func(domain.NotificationConfig) (notify.Notifier, error)

	mux          *http.ServeMux
	handler      http.Handler
	releaseCache *releaseCache
}

// NewServer constructs a Sonarr API Server from cfg and registers all routes.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("sonarr api server requires store")
	}

	appCfg := cfg.Config
	if appCfg == nil {
		def := config.Default()
		appCfg = &def
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	startTime := cfg.StartTime
	if startTime.IsZero() {
		startTime = nowFn().UTC()
	}

	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = defaultSonarrVersion
	}

	urlBase := strings.TrimSpace(cfg.URLBase)
	if urlBase == "" {
		urlBase = strings.TrimSpace(appCfg.URLBase)
	}
	urlBase = config.NormalizeURLBase(urlBase)

	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(appCfg.APIKey)
	}

	redactor := cfg.Redactor
	if redactor == nil {
		secrets := appCfg.Secrets()
		if apiKey != "" {
			secrets = append(secrets, apiKey)
		}
		redactor = config.NewRedactor(secrets...)
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	prober := cfg.Prober
	if prober == nil {
		prober = mediainfo.NewFFProbe(mediainfo.WithBinary(appCfg.FFprobePath))
	}

	customIdxFactory := cfg.IndexerFactory != nil
	idxFactory := cfg.IndexerFactory
	if idxFactory == nil {
		idxFactory = func(c domain.IndexerConfig) (indexer.Client, error) {
			return indexer.NewClient(c)
		}
	}

	dlFactory := cfg.DownloadClientFactory
	if dlFactory == nil {
		dlFactory = func(c domain.DownloadClientConfig) (download.Client, error) {
			return download.NewClient(c)
		}
	}

	notifyFactory := cfg.NotifierFactory
	if notifyFactory == nil {
		notifyFactory = func(c domain.NotificationConfig) (notify.Notifier, error) {
			return notify.NewNotifier(c)
		}
	}

	seriesSvc := cfg.Series
	if seriesSvc == nil {
		seriesSvc = library.NewSeriesService(cfg.Store, cfg.TVMetadata, library.WithSeriesClock(nowFn))
	}

	stats := cfg.StatsRecorder
	if stats == nil {
		stats = indexer.NewStoreStatsRecorder(cfg.Store, indexer.WithStatsClock(nowFn), indexer.WithStatsRedactor(redactor))
	}

	s := &Server{
		cfg:                   appCfg,
		urlBase:               urlBase,
		apiKey:                apiKey,
		apiKeyFunc:            cfg.APIKeyFunc,
		hostCredentials:       cfg.HostCredentials,
		sessionValidator:      cfg.SessionValidator,
		store:                 cfg.Store,
		series:                seriesSvc,
		tvMeta:                cfg.TVMetadata,
		importer:              cfg.Importer,
		prober:                prober,
		executor:              cfg.CommandExecutor,
		releaseGrabber:        cfg.ReleaseGrabber,
		stats:                 stats,
		redactor:              redactor,
		logger:                logger,
		uiHandler:             cfg.UIHandler,
		version:               version,
		startTime:             startTime,
		nowFn:                 nowFn,
		indexerFactory:        idxFactory,
		customIndexerFactory:  customIdxFactory,
		downloadClientFactory: dlFactory,
		notifierFactory:       notifyFactory,
		mux:                   http.NewServeMux(),
		releaseCache:          newReleaseCache(defaultReleaseCacheTTL, defaultReleaseCacheMax, nowFn),
	}

	if s.executor == nil {
		s.executor = newDefaultTVCommandExecutor(s)
	}

	s.registerRoutes()
	s.handler = s.buildHandler()
	return s, nil
}

func (s *Server) newIndexerHub() *indexer.Hub {
	opts := []indexer.HubOption{
		indexer.WithHubStats(s.stats),
		indexer.WithHubClock(s.nowFn),
		indexer.WithHubRedactor(s.redactor),
	}
	if s.customIndexerFactory {
		opts = append(opts, indexer.WithHubClientFactory(func(cfg domain.IndexerConfig, _ *domain.IndexerProxyConfig) (indexer.Client, error) {
			return s.indexerFactory(cfg)
		}))
	}
	return indexer.NewHub(opts...)
}

// Handler returns the root HTTP handler including auth, logging, recovery, and URLBase middleware.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ServeHTTP delegates HTTP requests through the server's middleware stack.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) currentAPIKey() string {
	if s.apiKeyFunc != nil {
		if k := strings.TrimSpace(s.apiKeyFunc()); k != "" {
			return k
		}
	}
	s.apiKeyMu.RLock()
	defer s.apiKeyMu.RUnlock()
	return s.apiKey
}

func (s *Server) handlePing(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, PingResource{Status: "OK"})
}

func (s *Server) handleAPIInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, ApiInfoResource{
		Current:    "v3",
		Deprecated: []string{},
	})
}

func (s *Server) handleFallback(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/api" || strings.HasPrefix(p, "/api/") || s.uiHandler == nil {
		writeError(w, http.StatusNotFound, "NotFound", s.redactor)
		return
	}
	s.uiHandler.ServeHTTP(w, r)
}

func (s *Server) ensureQualityDefinitions(ctx context.Context) ([]domain.QualityDefinition, error) {
	rows, err := s.store.ReadQueries().ListQualityDefinitions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list quality definitions: %w", err)
	}
	if len(rows) == 0 {
		defaults := domain.DefaultQualityDefinitions()
		if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
			for _, d := range defaults {
				var maxNull, prefNull sql.NullFloat64
				if d.MaxSize != nil {
					maxNull = sql.NullFloat64{Float64: *d.MaxSize, Valid: true}
				}
				if d.PreferredSize != nil {
					prefNull = sql.NullFloat64{Float64: *d.PreferredSize, Valid: true}
				}
				if _, uerr := q.UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
					QualityID:     int64(d.Quality.ID),
					Title:         d.Title,
					GroupName:     d.GroupName,
					Weight:        int64(d.Weight),
					MinSize:       d.MinSize,
					MaxSize:       maxNull,
					PreferredSize: prefNull,
				}); uerr != nil {
					return fmt.Errorf("seed quality definition %d: %w", d.Quality.ID, uerr)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		rows, err = s.store.ReadQueries().ListQualityDefinitions(ctx)
		if err != nil {
			return nil, fmt.Errorf("list seeded quality definitions: %w", err)
		}
	}

	out := make([]domain.QualityDefinition, 0, len(rows))
	for _, r := range rows {
		out = append(out, qualityDefinitionFromSQLC(r))
	}
	return out, nil
}

func (s *Server) loadQualityDefinitionsMap(ctx context.Context) (map[int]domain.QualityDefinition, error) {
	defs, err := s.ensureQualityDefinitions(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int]domain.QualityDefinition, len(defs))
	for _, d := range defs {
		out[d.Quality.ID] = d
	}
	return out, nil
}

func (s *Server) currentTVNamingConfig(ctx context.Context) (domain.TVNamingConfig, error) {
	naming := domain.DefaultTVNamingConfig()
	row, err := s.store.ReadQueries().GetSetting(ctx, settingKeyTVNaming)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return naming, nil
		}
		return naming, fmt.Errorf("get tv_naming setting: %w", err)
	}
	if strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &naming); uerr != nil {
			return naming, fmt.Errorf("unmarshal tv_naming setting: %w", uerr)
		}
	}
	return naming, nil
}

func qualityDefinitionFromSQLC(r sqlc.QualityDefinition) domain.QualityDefinition {
	q, ok := domain.QualityByID(int(r.QualityID))
	if !ok {
		q = domain.Quality{ID: int(r.QualityID), Name: r.Title}
	}
	var maxPtr, prefPtr *float64
	if r.MaxSize.Valid {
		v := r.MaxSize.Float64
		maxPtr = &v
	}
	if r.PreferredSize.Valid {
		v := r.PreferredSize.Float64
		prefPtr = &v
	}
	return domain.QualityDefinition{
		ID:            r.ID,
		Quality:       q,
		Title:         r.Title,
		GroupName:     r.GroupName,
		Weight:        int(r.Weight),
		MinSize:       r.MinSize,
		MaxSize:       maxPtr,
		PreferredSize: prefPtr,
	}
}

type releaseCacheEntry struct {
	release   domain.ReleaseInfo
	attrs     indexer.ReleaseAttrs
	expiresAt time.Time
}

type releaseCache struct {
	mu      sync.RWMutex
	ttl     time.Duration
	maxSize int
	nowFn   func() time.Time
	entries map[string]releaseCacheEntry
}

func newReleaseCache(ttl time.Duration, maxSize int, nowFn func() time.Time) *releaseCache {
	if ttl <= 0 {
		ttl = defaultReleaseCacheTTL
	}
	if maxSize <= 0 {
		maxSize = defaultReleaseCacheMax
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &releaseCache{
		ttl:     ttl,
		maxSize: maxSize,
		nowFn:   nowFn,
		entries: make(map[string]releaseCacheEntry),
	}
}

func releaseCacheKey(indexerID int64, guid string) string {
	return fmt.Sprintf("%d:%s", indexerID, strings.TrimSpace(guid))
}

func (c *releaseCache) put(parsed []indexer.ParsedRelease) {
	if len(parsed) == 0 {
		return
	}
	now := c.nowFn().UTC()
	exp := now.Add(c.ttl)

	c.mu.Lock()
	defer c.mu.Unlock()

	for k, e := range c.entries {
		if !e.expiresAt.After(now) {
			delete(c.entries, k)
		}
	}
	for _, p := range parsed {
		r := p.Release
		if strings.TrimSpace(r.GUID) == "" {
			continue
		}
		if len(c.entries) >= c.maxSize {
			c.evictOldestLocked()
		}
		c.entries[releaseCacheKey(r.IndexerID, r.GUID)] = releaseCacheEntry{
			release:   r,
			attrs:     p.Attrs,
			expiresAt: exp,
		}
	}
}

func (c *releaseCache) get(indexerID int64, guid string) (domain.ReleaseInfo, indexer.ReleaseAttrs, bool) {
	trimmedGUID := strings.TrimSpace(guid)
	if trimmedGUID == "" {
		return domain.ReleaseInfo{}, indexer.ReleaseAttrs{}, false
	}
	now := c.nowFn().UTC()

	c.mu.RLock()
	defer c.mu.RUnlock()

	if indexerID > 0 {
		if e, ok := c.entries[releaseCacheKey(indexerID, trimmedGUID)]; ok && e.expiresAt.After(now) {
			return e.release, e.attrs, true
		}
		return domain.ReleaseInfo{}, indexer.ReleaseAttrs{}, false
	}

	suffix := ":" + trimmedGUID
	for k, e := range c.entries {
		if strings.HasSuffix(k, suffix) && e.expiresAt.After(now) {
			return e.release, e.attrs, true
		}
	}
	return domain.ReleaseInfo{}, indexer.ReleaseAttrs{}, false
}

func (c *releaseCache) evictOldestLocked() {
	if len(c.entries) == 0 {
		return
	}
	type kv struct {
		key string
		exp time.Time
	}
	list := make([]kv, 0, len(c.entries))
	for k, e := range c.entries {
		list = append(list, kv{key: k, exp: e.expiresAt})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].exp.Before(list[j].exp)
	})
	removeCount := max(1, len(list)/4)
	for i := range removeCount {
		delete(c.entries, list[i].key)
	}
}

func (s *Server) cacheParsedReleases(parsed []indexer.ParsedRelease) {
	if s.releaseCache != nil {
		s.releaseCache.put(parsed)
	}
}

func (s *Server) lookupCachedRelease(indexerID int64, guid string) (domain.ReleaseInfo, indexer.ReleaseAttrs, bool) {
	if s.releaseCache == nil {
		return domain.ReleaseInfo{}, indexer.ReleaseAttrs{}, false
	}
	return s.releaseCache.get(indexerID, guid)
}
