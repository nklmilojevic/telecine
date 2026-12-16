package scheduler

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/store"
)

const defaultCommandRetention = 7 * 24 * time.Hour

// ErrTrackedDownloadNotFound is returned when a queue item ID does not match an active tracked download.
var ErrTrackedDownloadNotFound = errors.New("tracked download not found")

// ErrTrackedDownloadAmbiguous is returned when a queue item names more than
// one download, because a client reused an ID while its older item still
// shows; nothing is removed.
var ErrTrackedDownloadAmbiguous = errors.New("tracked download is ambiguous")

// ServiceConfig wires dependencies for the automation Service.
type ServiceConfig struct {
	Store                 *store.Store
	Library               *library.Service
	SeriesService         *library.SeriesService
	Metadata              metadata.Provider
	TVMetadata            metadata.TVProvider
	Prober                mediainfo.Prober
	Importer              *importer.Importer
	DecisionEngine        *decision.Engine
	EpisodeEngine         *decision.EpisodeEngine
	IndexerHub            *indexer.Hub
	StatsRecorder         indexer.StatsRecorder
	Backoff               *indexer.BackoffTracker
	EventBus              *EventBus
	IndexerFactory        func(domain.IndexerConfig) (indexer.Client, error)
	DownloadClientFactory func(domain.DownloadClientConfig) (download.Client, error)
	NotifierFactory       func(domain.NotificationConfig) (notify.Notifier, error)
	AllowedDownloadDirs   []string
	RootFolders           []string
	ReadinessAge          time.Duration
	SampleMinDuration     time.Duration
	CommandRetention      time.Duration
	InstanceName          string
	ApplicationURL        string
	Clock                 func() time.Time
}

// Service coordinates RSS sync, movie and TV search, release grabbing, download polling,
// file importing, failed download handling, renaming, and housekeeping.
type Service struct {
	store                   *store.Store
	library                 *library.Service
	seriesService           *library.SeriesService
	tvMetadata              metadata.TVProvider
	prober                  mediainfo.Prober
	customImporter          *importer.Importer
	engine                  *decision.Engine
	episodeEngine           *decision.EpisodeEngine
	indexerHub              *indexer.Hub
	statsRecorder           indexer.StatsRecorder
	backoff                 *indexer.BackoffTracker
	bus                     *EventBus
	indexerFactory          func(domain.IndexerConfig) (indexer.Client, error)
	hasCustomIndexerFactory bool
	downloadClientFactory   func(domain.DownloadClientConfig) (download.Client, error)
	hasCustomDownloadClient bool
	notifierFactory         func(domain.NotificationConfig) (notify.Notifier, error)
	allowedDownloadDirs     []string
	rootFolders             []string
	readinessAge            time.Duration
	sampleMinDuration       time.Duration
	commandRetention        time.Duration
	instanceName            string
	applicationURL          string
	nowFn                   func() time.Time
	progress                *progressOverlay
	pollGate                chan struct{}
	livePollMu              sync.Mutex
	lastLivePoll            time.Time
	livePollInFlight        bool
	clientRootsMu           sync.Mutex
	clientRoots             map[int64]cachedClientRoots
	bgMu                    sync.Mutex
	bgCtx                   context.Context
	bgCancel                context.CancelFunc
	bgWG                    sync.WaitGroup
	stopped                 bool
	onMovieImported         func(context.Context, int64)
	onEpisodesImported      func(context.Context, []int64)
	subtitleSearcher        func(context.Context) (string, error)
	freeSpaceProvider       func(path string) (int64, error)
	sameFilesystemProvider  func(srcPath, dstPath string) (bool, error)
	sameCapacityProvider    func(pathA, pathB string) (bool, error)
}

// WithFreeSpaceProvider overrides how available disk space (in bytes) is measured for a path.
func WithFreeSpaceProvider(fn func(path string) (int64, error)) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.freeSpaceProvider = fn
		}
	}
}

// WithSameFilesystemProvider overrides how same-filesystem checks are performed when planning
// TV import transfers (links/renames vs cross-device fallback copies).
func WithSameFilesystemProvider(fn func(srcPath, dstPath string) (bool, error)) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.sameFilesystemProvider = fn
		}
	}
}

// WithSameCapacityProvider overrides how shared free-space capacity grouping compares
// destination paths (e.g. separate bind mounts of the same underlying storage device).
func WithSameCapacityProvider(fn func(pathA, pathB string) (bool, error)) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.sameCapacityProvider = fn
		}
	}
}

// WithOnMovieImported registers an asynchronous callback invoked after a movie file is imported.
func WithOnMovieImported(fn func(context.Context, int64)) ServiceOption {
	return func(s *Service) {
		s.onMovieImported = fn
	}
}

// WithOnEpisodesImported registers an asynchronous callback invoked after episode files are imported.
func WithOnEpisodesImported(fn func(context.Context, []int64)) ServiceOption {
	return func(s *Service) {
		s.onEpisodesImported = fn
	}
}

// WithSubtitleSearcher wires the periodic SubtitleSearch command implementation.
func WithSubtitleSearcher(fn func(context.Context) (string, error)) ServiceOption {
	return func(s *Service) {
		s.subtitleSearcher = fn
	}
}

// SearchWantedSubtitles runs the configured subtitle wanted search callback.
func (s *Service) SearchWantedSubtitles(ctx context.Context) (string, error) {
	if s.subtitleSearcher == nil {
		return "Subtitle search not configured", nil
	}
	return s.subtitleSearcher(ctx)
}

// Stop cancels and waits for any detached background post-import goroutines.
func (s *Service) Stop() {
	s.bgMu.Lock()
	if s.stopped {
		s.bgMu.Unlock()
		s.bgWG.Wait()
		return
	}
	s.stopped = true
	cancel := s.bgCancel
	s.bgMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.bgWG.Wait()
}

func (s *Service) triggerMovieImported(movieID int64) {
	if s.onMovieImported == nil || movieID <= 0 {
		return
	}
	fn := s.onMovieImported
	s.bgMu.Lock()
	if s.stopped {
		s.bgMu.Unlock()
		return
	}
	baseCtx := s.bgCtx
	s.bgWG.Add(1)
	s.bgMu.Unlock()

	go func() {
		defer s.bgWG.Done()
		ctx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
		defer cancel()
		fn(ctx, movieID)
	}()
}

func (s *Service) triggerEpisodesImported(episodeIDs []int64) {
	if s.onEpisodesImported == nil || len(episodeIDs) == 0 {
		return
	}
	fn := s.onEpisodesImported
	ids := append([]int64(nil), episodeIDs...)
	s.bgMu.Lock()
	if s.stopped {
		s.bgMu.Unlock()
		return
	}
	baseCtx := s.bgCtx
	s.bgWG.Add(1)
	s.bgMu.Unlock()

	go func() {
		defer s.bgWG.Done()
		ctx, cancel := context.WithTimeout(baseCtx, 2*time.Minute)
		defer cancel()
		fn(ctx, ids)
	}()
}

// NewService constructs a Service from cfg and optional ServiceOptions.
func NewService(cfg ServiceConfig, opts ...ServiceOption) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("scheduler service requires store")
	}

	prober := cfg.Prober
	if prober == nil {
		prober = mediainfo.NewFFProbe()
	}

	libSvc := cfg.Library
	if libSvc == nil && cfg.Metadata != nil {
		var err error
		libSvc, err = library.NewService(library.ServiceConfig{
			Store:    cfg.Store,
			Provider: cfg.Metadata,
			Now:      cfg.Clock,
		})
		if err != nil {
			return nil, err
		}
	}

	backoff := cfg.Backoff
	if backoff == nil {
		backoff = indexer.NewBackoffTracker()
	}

	bus := cfg.EventBus
	if bus == nil {
		bus = NewEventBus(WithEventBusClock(cfg.Clock))
	}

	hasCustomIdx := cfg.IndexerFactory != nil
	idxFactory := cfg.IndexerFactory
	if idxFactory == nil {
		idxFactory = func(c domain.IndexerConfig) (indexer.Client, error) {
			return indexer.NewClient(c)
		}
	}

	hasCustomDL := cfg.DownloadClientFactory != nil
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

	nowFn := cfg.Clock
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	retention := cfg.CommandRetention
	if retention <= 0 {
		retention = defaultCommandRetention
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())

	s := &Service{
		store:                   cfg.Store,
		library:                 libSvc,
		seriesService:           cfg.SeriesService,
		tvMetadata:              cfg.TVMetadata,
		prober:                  prober,
		customImporter:          cfg.Importer,
		episodeEngine:           cfg.EpisodeEngine,
		indexerHub:              cfg.IndexerHub,
		statsRecorder:           cfg.StatsRecorder,
		backoff:                 backoff,
		bus:                     bus,
		indexerFactory:          idxFactory,
		hasCustomIndexerFactory: hasCustomIdx,
		downloadClientFactory:   dlFactory,
		hasCustomDownloadClient: hasCustomDL,
		notifierFactory:         notifyFactory,
		allowedDownloadDirs:     append([]string(nil), cfg.AllowedDownloadDirs...),
		rootFolders:             append([]string(nil), cfg.RootFolders...),
		readinessAge:            cfg.ReadinessAge,
		sampleMinDuration:       cfg.SampleMinDuration,
		commandRetention:        retention,
		instanceName:            cfg.InstanceName,
		applicationURL:          cfg.ApplicationURL,
		nowFn:                   nowFn,
		progress:                newProgressOverlay(),
		pollGate:                make(chan struct{}, 1),
		clientRoots:             make(map[int64]cachedClientRoots),
		bgCtx:                   bgCtx,
		bgCancel:                bgCancel,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	if s.seriesService == nil && s.tvMetadata != nil {
		s.seriesService = library.NewSeriesService(cfg.Store, s.tvMetadata, library.WithSeriesClock(nowFn))
	}
	if s.statsRecorder == nil {
		s.statsRecorder = indexer.NewStoreStatsRecorder(cfg.Store, indexer.WithStatsClock(nowFn))
	}
	if s.indexerHub == nil {
		hubOpts := []indexer.HubOption{
			indexer.WithHubBackoff(backoff),
			indexer.WithHubStats(s.statsRecorder),
			indexer.WithHubClock(nowFn),
		}
		if cfg.IndexerFactory != nil {
			hubOpts = append(hubOpts, indexer.WithHubClientFactory(func(c domain.IndexerConfig, _ *domain.IndexerProxyConfig) (indexer.Client, error) {
				return idxFactory(c)
			}))
		}
		s.indexerHub = indexer.NewHub(hubOpts...)
	}

	if cfg.DecisionEngine != nil {
		s.engine = cfg.DecisionEngine
	} else {
		s.engine = decision.NewEngineWithMapper(matchReleaseToLibraryMovie)
	}
	if s.episodeEngine == nil {
		s.episodeEngine = decision.NewEpisodeEngineWithMapper(matchReleaseToLibrarySeries)
	}

	return s, nil
}

// EventBus returns the service's live event bus.
func (s *Service) EventBus() *EventBus {
	return s.bus
}

// BackoffTracker returns the service's indexer backoff tracker.
func (s *Service) BackoffTracker() *indexer.BackoffTracker {
	return s.backoff
}

func (s *Service) dispatchNotification(ctx context.Context, event notify.Event) {
	configs, err := s.loadNotifications(ctx)
	if err != nil || len(configs) == 0 {
		return
	}

	notifiers := make([]notify.Notifier, 0, len(configs))
	for _, cfg := range configs {
		if !cfg.Enabled {
			continue
		}
		n, nerr := s.notifierFactory(cfg)
		if nerr != nil {
			continue
		}
		notifiers = append(notifiers, n)
	}
	if len(notifiers) == 0 {
		return
	}
	dispatcher := notify.NewDispatcher(notifiers)
	_ = dispatcher.Dispatch(ctx, event)
}

func (s *Service) publishEvent(typ EventType, action EventAction, resource any) {
	if s.bus != nil {
		s.bus.Publish(Event{
			Type:     typ,
			Action:   action,
			Resource: resource,
		})
	}
}

func (s *Service) recordIndexerFailure(indexerID int64, err error) {
	var retryAfter time.Duration
	var idxErr *indexer.IndexerError
	if errors.As(err, &idxErr) && idxErr.RetryAfter > 0 {
		retryAfter = idxErr.RetryAfter
	}
	s.backoff.RecordFailure(indexerID, retryAfter)
}

// ServiceOption customizes optional Service dependencies while preserving NewService(ServiceConfig) compatibility.
type ServiceOption func(*Service)

// WithSeriesService wires a library.SeriesService for RefreshSeries commands.
func WithSeriesService(svc *library.SeriesService) ServiceOption {
	return func(s *Service) {
		if svc != nil {
			s.seriesService = svc
		}
	}
}

// WithTVMetadata wires a metadata.TVProvider used when SeriesService is not explicitly provided.
func WithTVMetadata(provider metadata.TVProvider) ServiceOption {
	return func(s *Service) {
		if provider != nil {
			s.tvMetadata = provider
		}
	}
}

// WithEpisodeEngine overrides the decision.EpisodeEngine used for TV release evaluation.
func WithEpisodeEngine(engine *decision.EpisodeEngine) ServiceOption {
	return func(s *Service) {
		if engine != nil {
			s.episodeEngine = engine
		}
	}
}

// WithIndexerHub overrides the indexer.Hub used for multi-indexer TV searches and RSS.
func WithIndexerHub(hub *indexer.Hub) ServiceOption {
	return func(s *Service) {
		if hub != nil {
			s.indexerHub = hub
		}
	}
}

// WithStatsRecorder overrides the indexer.StatsRecorder used to record indexer grab/query stats.
func WithStatsRecorder(stats indexer.StatsRecorder) ServiceOption {
	return func(s *Service) {
		if stats != nil {
			s.statsRecorder = stats
		}
	}
}
