package v3

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

const (
	defaultRadarrVersion        = "5.20.0.9600"
	defaultKeepalivePeriod      = 15 * time.Second
	defaultReleaseCacheTTL      = 30 * time.Minute
	defaultReleaseCacheMax      = 2048
	settingKeySupersededAPIKeys = "superseded_api_key_fingerprints"
)

// ServerConfig configures the Radarr v3 compatible HTTP API server.
type ServerConfig struct {
	Config               *config.Config
	ConfigPath           string
	Store                *store.Store
	Library              *library.Service
	Metadata             metadata.Provider
	Importer             *importer.Importer
	Service              *scheduler.Service
	CommandRunner        *scheduler.CommandRunner
	Scheduler            *scheduler.Scheduler
	EventBus             *scheduler.EventBus
	Organizer            *organizer.Builder
	Prober               mediainfo.Prober
	Subtitles            *subtitle.Service
	Redactor             *config.Redactor
	Logger               *slog.Logger
	UIHandler            http.Handler
	Version              string
	StartTime            time.Time
	SSEKeepaliveInterval time.Duration
	Now                  func() time.Time

	IndexerFactory        func(domain.IndexerConfig) (indexer.Client, error)
	DownloadClientFactory func(domain.DownloadClientConfig) (download.Client, error)
	NotifierFactory       func(domain.NotificationConfig) (notify.Notifier, error)
	SessionValidator      func(*http.Request) bool
}

// Server serves the Radarr /api/v3 HTTP contract and SSE live events stream.
type Server struct {
	cfg                   *config.Config
	configPath            string
	syncConfigDir         func(string) error
	apiKeyMu              sync.RWMutex
	apiKey                string
	sessionGeneration     string
	supersededAPIKeys     map[string]struct{}
	authMu                sync.RWMutex
	authWriteMu           sync.Mutex
	authMethod            string
	authUsername          string
	authPasswordHash      string
	sessionValidator      func(*http.Request) bool
	loginLimiter          *loginRateLimiter
	store                 *store.Store
	library               *library.Service
	metadata              metadata.Provider
	importer              *importer.Importer
	service               *scheduler.Service
	commandRunner         *scheduler.CommandRunner
	scheduler             *scheduler.Scheduler
	eventBus              *scheduler.EventBus
	organizer             *organizer.Builder
	prober                mediainfo.Prober
	subtitles             *subtitle.Service
	redactor              *config.Redactor
	logger                *slog.Logger
	uiHandler             http.Handler
	version               string
	startTime             time.Time
	sseKeepaliveInterval  time.Duration
	nowFn                 func() time.Time
	indexerFactory        func(domain.IndexerConfig) (indexer.Client, error)
	downloadClientFactory func(domain.DownloadClientConfig) (download.Client, error)
	notifierFactory       func(domain.NotificationConfig) (notify.Notifier, error)

	mux          *http.ServeMux
	handler      http.Handler
	releaseCache *releaseCache
}

// NewServer constructs a Server from cfg and registers all configured routes.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("api server requires store")
	}
	if cfg.Config == nil {
		return nil, errors.New("api server requires config")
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
		version = defaultRadarrVersion
	}

	keepalive := cfg.SSEKeepaliveInterval
	if keepalive <= 0 {
		keepalive = defaultKeepalivePeriod
	}

	redactor := cfg.Redactor
	if redactor == nil {
		redactor = config.NewRedactor(cfg.Config.Secrets()...)
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	prober := cfg.Prober
	if prober == nil {
		prober = mediainfo.NewFFProbe(mediainfo.WithBinary(cfg.Config.FFprobePath))
	}

	bus := cfg.EventBus
	if bus == nil && cfg.Service != nil {
		bus = cfg.Service.EventBus()
	}

	subSvc := cfg.Subtitles
	if subSvc == nil {
		subSvc = subtitle.NewService(cfg.Store, nil, logger, nil)
	}
	if cfg.Library != nil {
		subSvc.SetMovieLocker(cfg.Library.LockMovie)
	}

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

	authMethod, ok := config.NormalizeAuthMethod(cfg.Config.AuthMethod)
	if !ok {
		return nil, fmt.Errorf("invalid auth_method %q", cfg.Config.AuthMethod)
	}

	s := &Server{
		cfg:                   cfg.Config,
		configPath:            strings.TrimSpace(cfg.ConfigPath),
		syncConfigDir:         config.SyncConfigDirectory,
		apiKey:                cfg.Config.APIKey,
		authMethod:            authMethod,
		authUsername:          strings.TrimSpace(cfg.Config.AuthUsername),
		authPasswordHash:      strings.TrimSpace(cfg.Config.AuthPasswordHash),
		sessionValidator:      cfg.SessionValidator,
		loginLimiter:          newLoginRateLimiter(nowFn),
		store:                 cfg.Store,
		library:               cfg.Library,
		metadata:              cfg.Metadata,
		importer:              cfg.Importer,
		service:               cfg.Service,
		commandRunner:         cfg.CommandRunner,
		scheduler:             cfg.Scheduler,
		eventBus:              bus,
		organizer:             cfg.Organizer,
		prober:                prober,
		subtitles:             subSvc,
		redactor:              redactor,
		logger:                logger,
		uiHandler:             cfg.UIHandler,
		version:               version,
		startTime:             startTime,
		sseKeepaliveInterval:  keepalive,
		nowFn:                 nowFn,
		indexerFactory:        idxFactory,
		downloadClientFactory: dlFactory,
		notifierFactory:       notifyFactory,
		mux:                   http.NewServeMux(),
		releaseCache:          newReleaseCache(defaultReleaseCacheTTL, defaultReleaseCacheMax, nowFn),
	}
	if s.authPasswordHash != "" && s.redactor != nil {
		s.redactor.AddSecrets(s.authPasswordHash)
	}
	if err := s.recoverAPIKeyRotation(context.Background()); err != nil {
		return nil, fmt.Errorf("recover API key rotation: %w", err)
	}
	if err := s.loadSessionGeneration(context.Background()); err != nil {
		return nil, fmt.Errorf("load browser session generation: %w", err)
	}
	if err := s.loadSupersededAPIKeys(context.Background()); err != nil {
		return nil, fmt.Errorf("load superseded api key fingerprints: %w", err)
	}
	if s.store != nil {
		s.reconcilePendingMovieMoves(context.Background())
	}

	s.registerRoutes()
	s.handler = s.buildHandler()
	return s, nil
}

// Handler returns the root HTTP handler including auth, logging, recovery, and URLBase middleware.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// CurrentAPIKey returns the live server API key in a concurrency-safe manner.
func (s *Server) CurrentAPIKey() string {
	return s.currentAPIKey()
}

func (s *Server) currentAPIKey() string {
	s.apiKeyMu.RLock()
	defer s.apiKeyMu.RUnlock()
	return s.apiKey
}

func apiKeyFingerprint(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

func (s *Server) loadSupersededAPIKeys(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	row, err := s.store.ReadQueries().GetSetting(ctx, settingKeySupersededAPIKeys)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	var fps []string
	if err := json.Unmarshal([]byte(row.ValueJson), &fps); err != nil {
		return fmt.Errorf("decode %s setting: %w", settingKeySupersededAPIKeys, err)
	}
	loaded := make(map[string]struct{}, len(fps))
	for _, fp := range fps {
		clean := strings.TrimSpace(fp)
		if clean != "" {
			loaded[clean] = struct{}{}
		}
	}
	if currentFP := apiKeyFingerprint(s.apiKey); currentFP != "" {
		delete(loaded, currentFP)
	}
	s.apiKeyMu.Lock()
	s.supersededAPIKeys = loaded
	s.apiKeyMu.Unlock()
	return nil
}

func (s *Server) nextSupersededAPIKeyFingerprints(prevKey, nextKey string) []string {
	prevFP := apiKeyFingerprint(prevKey)
	nextFP := apiKeyFingerprint(nextKey)

	s.apiKeyMu.RLock()
	merged := make(map[string]struct{}, len(s.supersededAPIKeys)+1)
	for fp := range s.supersededAPIKeys {
		merged[fp] = struct{}{}
	}
	s.apiKeyMu.RUnlock()

	if prevFP != "" && prevFP != nextFP {
		merged[prevFP] = struct{}{}
	}
	if nextFP != "" {
		delete(merged, nextFP)
	}

	out := make([]string, 0, len(merged))
	for fp := range merged {
		out = append(out, fp)
	}
	sort.Strings(out)
	return out
}

func (s *Server) setAPIKey(newKey, sessionGeneration string) {
	nextFP := apiKeyFingerprint(newKey)
	s.apiKeyMu.Lock()
	if prevFP := apiKeyFingerprint(s.apiKey); prevFP != "" && prevFP != nextFP {
		if s.supersededAPIKeys == nil {
			s.supersededAPIKeys = make(map[string]struct{})
		}
		s.supersededAPIKeys[prevFP] = struct{}{}
	}
	if nextFP != "" {
		delete(s.supersededAPIKeys, nextFP)
	}
	s.apiKey = newKey
	s.sessionGeneration = sessionGeneration
	s.apiKeyMu.Unlock()

	s.authMu.Lock()
	if s.cfg != nil {
		s.cfg.APIKey = newKey
	}
	s.authMu.Unlock()
}

func (s *Server) isSupersededAPIKey(candidate string) bool {
	fp := apiKeyFingerprint(candidate)
	if fp == "" {
		return false
	}
	s.apiKeyMu.RLock()
	defer s.apiKeyMu.RUnlock()
	_, found := s.supersededAPIKeys[fp]
	return found
}

// ServeHTTP delegates HTTP requests through the server's middleware stack.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, PingResource{Status: "OK"})
}

func (s *Server) handleAPIInfo(w http.ResponseWriter, r *http.Request) {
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

func (s *Server) currentNamingConfig(ctx context.Context) (organizer.NamingConfig, error) {
	naming := organizer.DefaultNamingConfig()
	row, err := s.store.ReadQueries().GetSetting(ctx, "naming")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return naming, nil
		}
		return naming, fmt.Errorf("get naming setting: %w", err)
	}
	if strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &naming); uerr != nil {
			return naming, fmt.Errorf("unmarshal naming setting: %w", uerr)
		}
	}
	return naming, nil
}

func (s *Server) currentNamingBuilder(ctx context.Context) (*organizer.Builder, error) {
	naming, err := s.currentNamingConfig(ctx)
	if err != nil {
		return nil, err
	}
	qDefs, err := s.loadQualityDefinitionsMap(ctx)
	if err != nil {
		return nil, err
	}
	return organizer.NewBuilder(naming, organizer.Options{
		QualityDefinitions: qDefs,
	}), nil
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

func (c *releaseCache) put(releases []domain.ReleaseInfo) {
	if len(releases) == 0 {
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
	for _, r := range releases {
		if strings.TrimSpace(r.GUID) == "" {
			continue
		}
		if len(c.entries) >= c.maxSize {
			c.evictOldestLocked()
		}
		c.entries[releaseCacheKey(r.IndexerID, r.GUID)] = releaseCacheEntry{
			release:   r,
			expiresAt: exp,
		}
	}
}

func (c *releaseCache) get(indexerID int64, guid string) (domain.ReleaseInfo, bool) {
	trimmedGUID := strings.TrimSpace(guid)
	if trimmedGUID == "" {
		return domain.ReleaseInfo{}, false
	}
	now := c.nowFn().UTC()

	c.mu.RLock()
	defer c.mu.RUnlock()

	if indexerID > 0 {
		if e, ok := c.entries[releaseCacheKey(indexerID, trimmedGUID)]; ok && e.expiresAt.After(now) {
			return e.release, true
		}
		return domain.ReleaseInfo{}, false
	}

	suffix := ":" + trimmedGUID
	for k, e := range c.entries {
		if strings.HasSuffix(k, suffix) && e.expiresAt.After(now) {
			return e.release, true
		}
	}
	return domain.ReleaseInfo{}, false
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

func (s *Server) cacheReleases(releases []domain.ReleaseInfo) {
	if s.releaseCache != nil {
		s.releaseCache.put(releases)
	}
}

func (s *Server) lookupCachedRelease(indexerID int64, guid string) (domain.ReleaseInfo, bool) {
	if s.releaseCache == nil {
		return domain.ReleaseInfo{}, false
	}
	return s.releaseCache.get(indexerID, guid)
}
