package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const defaultCommandRetention = 7 * 24 * time.Hour

// ErrTrackedDownloadNotFound is returned when a queue item ID does not match an active tracked download.
var ErrTrackedDownloadNotFound = errors.New("tracked download not found")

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

// RssSyncResult summarizes one RSS sync cycle.
type RssSyncResult struct {
	IndexersQueried   int      `json:"indexersQueried"`
	ReleasesEvaluated int      `json:"releasesEvaluated"`
	Grabbed           int      `json:"grabbed"`
	GrabErrors        []string `json:"grabErrors,omitempty"`
}

// DownloadPollResult summarizes one RefreshMonitoredDownloads cycle.
type DownloadPollResult struct {
	Polled   int `json:"polled"`
	Imported int `json:"imported"`
	Blocked  int `json:"blocked"`
	Failed   int `json:"failed"`
	Retried  int `json:"retried"`
}

// HousekeepingResult summarizes cleanup actions performed by Housekeeping.
type HousekeepingResult struct {
	ExpiredCacheDeleted int64    `json:"expiredCacheDeleted"`
	OldCommandsPruned   int64    `json:"oldCommandsPruned"`
	TempFilesRemoved    []string `json:"tempFilesRemoved,omitempty"`
}

type mediaManagementStored struct {
	decision.MediaManagementConfig
	CopyUsingHardlinks *bool  `json:"copyUsingHardlinks,omitempty"`
	HardlinkEnabled    *bool  `json:"hardlinkEnabled,omitempty"`
	UseHardlinks       *bool  `json:"useHardlinks,omitempty"`
	RecycleBin         string `json:"recycleBin,omitempty"`
	RecycleBinPath     string `json:"recycleBinPath,omitempty"`
}

type tvMediaManagementStored struct {
	AutoUnmonitorPreviouslyDownloadedEpisodes *bool    `json:"autoUnmonitorPreviouslyDownloadedEpisodes,omitempty"`
	RecycleBin                                *string  `json:"recycleBin,omitempty"`
	RecycleBinPath                            *string  `json:"recycleBinPath,omitempty"`
	DownloadPropersAndRepacks                 *string  `json:"downloadPropersAndRepacks,omitempty"`
	SkipFreeSpaceCheckWhenGrabbing            *bool    `json:"skipFreeSpaceCheckWhenGrabbing,omitempty"`
	SkipFreeSpaceCheckWhenImporting           *bool    `json:"skipFreeSpaceCheckWhenImporting,omitempty"`
	MinimumFreeSpaceWhenImporting             *int64   `json:"minimumFreeSpaceWhenImporting,omitempty"`
	CopyUsingHardlinks                        *bool    `json:"copyUsingHardlinks,omitempty"`
	HardlinkEnabled                           *bool    `json:"hardlinkEnabled,omitempty"`
	UseHardlinks                              *bool    `json:"useHardlinks,omitempty"`
	ImportExtraFiles                          *bool    `json:"importExtraFiles,omitempty"`
	ExtraFileExtensions                       *string  `json:"extraFileExtensions,omitempty"`
	SeasonPackUpgrade                         *string  `json:"seasonPackUpgrade,omitempty"`
	SeasonPackUpgradeThreshold                *float64 `json:"seasonPackUpgradeThreshold,omitempty"`
	EnableCompletedDownloadHandling           *bool    `json:"enableCompletedDownloadHandling,omitempty"`
}

type tvMediaManagementSettings struct {
	downloadPropersAndRepacks            decision.ProperDownloadType
	seasonPackUpgrade                    decision.SeasonPackUpgradeType
	seasonPackUpgradeThreshold           float64
	hardlinkEnabled                      bool
	recycleBinPath                       string
	importExtraFiles                     bool
	extraFileExtensions                  []string
	autoUnmonitorPreviouslyDownloadedEps bool
	skipFreeSpaceCheckWhenGrabbing       bool
	skipFreeSpaceCheckWhenImporting      bool
	minimumFreeSpaceWhenImporting        int64
	enableCompletedDownloadHandling      bool
}

// Service coordinates RSS sync, movie and TV search, release grabbing, download polling,
// file importing, failed download handling, renaming, and housekeeping.
type cachedClientRoots struct {
	signature string
	host      string
	roots     []string
	expiresAt time.Time
}

const clientOutputRootsCacheTTL = 10 * time.Minute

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
	tracked                 *trackedDownloadStore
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
		tracked:                 newTrackedDownloadStore(),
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

// TrackedDownloads returns a thread-safe snapshot of tracked downloads for /api/v3/queue.
func (s *Service) TrackedDownloads() []domain.TrackedDownload {
	return s.tracked.Snapshot()
}

// HasActiveDownloads reports whether any tracked movie or TV download is non-terminal.
func (s *Service) HasActiveDownloads() bool {
	return s.tracked.HasActive()
}

// RefreshActiveDownloadsIfStale polls download clients for live progress/status updates
// at most once per minInterval when non-terminal tracked downloads exist. It never executes
// disk imports inside the short HTTP refresh timeout and skips immediately if a full poll
// already holds the poll gate.
func (s *Service) RefreshActiveDownloadsIfStale(ctx context.Context, minInterval time.Duration) {
	if !s.HasActiveDownloads() {
		return
	}

	s.livePollMu.Lock()
	now := s.nowFn().UTC()
	if s.livePollInFlight || (minInterval > 0 && !s.lastLivePoll.IsZero() && now.Sub(s.lastLivePoll) < minInterval) {
		s.livePollMu.Unlock()
		return
	}
	select {
	case s.pollGate <- struct{}{}:
	default:
		s.livePollMu.Unlock()
		return
	}
	s.livePollInFlight = true
	s.livePollMu.Unlock()

	defer func() {
		<-s.pollGate
		s.livePollMu.Lock()
		s.livePollInFlight = false
		s.lastLivePoll = s.nowFn().UTC()
		s.livePollMu.Unlock()
	}()

	pollCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	s.refreshActiveDownloadStatus(pollCtx)
}

func (s *Service) refreshActiveDownloadStatus(ctx context.Context) {
	clients, err := s.loadDownloadClientEntries(ctx)
	if err != nil {
		return
	}

	var (
		moviesLoaded bool
		movies       []domain.Movie
		seriesLoaded bool
		tvState      = tvDecisionState{
			episodesBySeries: make(map[int64][]domain.Episode),
			episodesByID:     make(map[int64]domain.Episode),
		}
		loadedSeriesEpisodes = make(map[int64]bool)
		historyByNormID      = make(map[string][]historyRecord)
	)

	ensureMovies := func() error {
		if moviesLoaded {
			return nil
		}
		loaded, merr := s.loadMoviesForTitleMatching(ctx)
		if merr != nil {
			return merr
		}
		movies = loaded
		moviesLoaded = true
		return nil
	}

	ensureSeries := func() error {
		if seriesLoaded {
			return nil
		}
		byID, list, serr := s.loadSeriesForTitleMatching(ctx)
		if serr != nil {
			return serr
		}
		tvState.seriesByID = byID
		tvState.series = list
		seriesLoaded = true
		return nil
	}

	ensureSeriesEpisodes := func(seriesID int64) error {
		if seriesID <= 0 || loadedSeriesEpisodes[seriesID] {
			return nil
		}
		epRows, eerr := s.store.ReadQueries().ListEpisodesBySeries(ctx, seriesID)
		if eerr != nil {
			return eerr
		}
		eps := make([]domain.Episode, 0, len(epRows))
		for _, er := range epRows {
			ep := episodeFromSQLC(er)
			eps = append(eps, ep)
			tvState.episodesByID[ep.ID] = ep
		}
		tvState.episodesBySeries[seriesID] = eps
		loadedSeriesEpisodes[seriesID] = true
		return nil
	}

	loadItemHistory := func(downloadID string) ([]historyRecord, error) {
		norm := strings.ToUpper(strings.TrimSpace(downloadID))
		if norm == "" {
			return nil, nil
		}
		if cached, ok := historyByNormID[norm]; ok {
			return cached, nil
		}
		recs, herr := s.loadHistoryRecordsByDownloadID(ctx, downloadID)
		if herr != nil {
			return nil, herr
		}
		historyByNormID[norm] = recs
		return recs, nil
	}

	var (
		queueChanged   bool
		tvQueueChanged bool
	)

	for _, entry := range clients {
		if ctx.Err() != nil {
			break
		}
		clientCfg := entry.cfg
		if !clientCfg.Enabled {
			continue
		}
		client, cerr := s.buildDownloadClient(entry)
		if cerr != nil {
			continue
		}
		items, gerr := s.listClientItems(ctx, client, entry)
		if gerr != nil {
			continue
		}

		activeIDs := make(map[string]struct{}, len(items))
		for _, item := range items {
			normID := strings.ToUpper(strings.TrimSpace(item.DownloadID))
			if normID != "" {
				activeIDs[normID] = struct{}{}
			}
			now := s.nowFn().UTC()
			rawRecords, herr := loadItemHistory(item.DownloadID)
			if herr != nil {
				continue
			}
			dlRecords, serr := s.scopeHistoryRecordsForClient(ctx, clientCfg.ID, clientCfg.Name, item.DownloadID, rawRecords)
			if serr != nil {
				continue
			}

			existing, hasExisting := s.tracked.GetEntry(clientCfg.ID, item.DownloadID)
			if hasExisting && existing.mediaType == domain.MediaTypeSeries && existing.seriesID > 0 {
				td := existing.td
				prevSnap := snapshotTrackedChange(td)
				baseHistory := unwrapHistoryEvents(dlRecords)
				complete, merr := s.isTVDownloadImportComplete(ctx, clientCfg.ID, item.DownloadID, existing.seriesID, dlRecords)
				if merr != nil {
					continue
				}
				if td.State == domain.TrackedDownloadStateImported || complete {
					fastForwardTrackedState(&td, domain.TrackedDownloadStateImported, now)
					td.SizeLeft = 0
					td.TimeLeft = nil
				} else if hasHistoryEventType(baseHistory, domain.HistoryEventFailed) {
					fastForwardTrackedState(&td, domain.TrackedDownloadStateFailed, now)
				} else {
					syncTrackedDownloadProgressFromItem(&td, item, now)
				}
				s.tracked.UpsertTV(td, existing.seriesID, existing.episodeIDs, existing.seasonNumber)
				if prevSnap.changed(td) {
					tvQueueChanged = true
				}
				continue
			}
			if hasExisting && existing.mediaType != domain.MediaTypeSeries && existing.td.MovieID != nil && *existing.td.MovieID > 0 {
				td := existing.td
				prevSnap := snapshotTrackedChange(td)
				dlHistory := unwrapHistoryEvents(dlRecords)
				complete, merr := s.isMovieDownloadImportComplete(ctx, clientCfg.ID, item.DownloadID, *existing.td.MovieID, dlRecords)
				if merr != nil {
					continue
				}
				if td.State == domain.TrackedDownloadStateImported || complete {
					fastForwardTrackedState(&td, domain.TrackedDownloadStateImported, now)
					td.SizeLeft = 0
					td.TimeLeft = nil
				} else if hasHistoryEventType(dlHistory, domain.HistoryEventFailed) {
					fastForwardTrackedState(&td, domain.TrackedDownloadStateFailed, now)
				} else {
					syncTrackedDownloadProgressFromItem(&td, item, now)
				}
				s.tracked.Upsert(td)
				if prevSnap.changed(td) {
					queueChanged = true
				}
				continue
			}

			mediaType, mtOK := resolveDownloadMediaTypeFast(existing, hasExisting, item, entry, dlRecords)
			if !mtOK {
				if serr := ensureSeries(); serr != nil {
					continue
				}
				if len(tvState.series) > 0 && matchTitleToSeries(item.Title, tvState.series) != nil {
					mediaType = domain.MediaTypeSeries
				} else {
					if merr := ensureMovies(); merr != nil {
						continue
					}
					mediaType = domain.MediaTypeMovie
				}
			}

			if mediaType == domain.MediaTypeSeries {
				if serr := ensureSeries(); serr != nil {
					continue
				}
				targetSeriesID := resolveTVSeriesIDForDownload(item, tvState, dlRecords)
				if targetSeriesID > 0 {
					if eerr := ensureSeriesEpisodes(targetSeriesID); eerr != nil {
						continue
					}
				}
				td, seriesID, epIDs, seasonNum := s.reconcileTrackedTVDownload(clientCfg.ID, item, tvState, dlRecords, now)
				prevSnap := snapshotTrackedChange(td)
				baseHistory := unwrapHistoryEvents(dlRecords)
				complete, merr := s.isTVDownloadImportComplete(ctx, clientCfg.ID, item.DownloadID, seriesID, dlRecords)
				if merr != nil {
					continue
				}
				if td.State == domain.TrackedDownloadStateImported || complete {
					fastForwardTrackedState(&td, domain.TrackedDownloadStateImported, now)
					td.SizeLeft = 0
					td.TimeLeft = nil
				} else if hasHistoryEventType(baseHistory, domain.HistoryEventFailed) {
					fastForwardTrackedState(&td, domain.TrackedDownloadStateFailed, now)
				} else {
					syncTrackedDownloadProgressFromItem(&td, item, now)
				}
				s.tracked.UpsertTV(td, seriesID, epIDs, seasonNum)
				if prevSnap.changed(td) {
					tvQueueChanged = true
				}
				continue
			}

			dlHistory := unwrapHistoryEvents(dlRecords)
			hasHistoryMovieID := false
			for _, ev := range dlHistory {
				if ev.MovieID != nil && *ev.MovieID > 0 {
					hasHistoryMovieID = true
					break
				}
			}
			if !hasHistoryMovieID {
				if merr := ensureMovies(); merr != nil {
					continue
				}
			}
			td := s.reconcileTrackedDownload(clientCfg.ID, item, movies, dlHistory, now)
			prevSnap := snapshotTrackedChange(td)
			var movieID int64
			if td.MovieID != nil {
				movieID = *td.MovieID
			}
			complete, merr := s.isMovieDownloadImportComplete(ctx, clientCfg.ID, item.DownloadID, movieID, dlRecords)
			if merr != nil {
				continue
			}
			if td.State == domain.TrackedDownloadStateImported || complete {
				fastForwardTrackedState(&td, domain.TrackedDownloadStateImported, now)
				td.SizeLeft = 0
				td.TimeLeft = nil
			} else if hasHistoryEventType(dlHistory, domain.HistoryEventFailed) {
				fastForwardTrackedState(&td, domain.TrackedDownloadStateFailed, now)
			} else {
				syncTrackedDownloadProgressFromItem(&td, item, now)
			}
			s.tracked.Upsert(td)
			if prevSnap.changed(td) {
				queueChanged = true
			}
		}

		moviePruned, tvPruned := s.tracked.PruneClientMissing(clientCfg.ID, activeIDs)
		if moviePruned {
			queueChanged = true
		}
		if tvPruned {
			tvQueueChanged = true
		}
	}

	if queueChanged {
		s.publishEvent(EventQueue, EventActionSync, s.tracked.Snapshot())
	}
	if tvQueueChanged {
		s.publishEvent(EventQueueUpdated, EventActionSync, s.ListTVQueue())
	}
}

func resolveDownloadMediaTypeFast(
	existing trackedEntry,
	hasExisting bool,
	item download.DownloadItem,
	entry downloadClientEntry,
	dlRecords []historyRecord,
) (domain.MediaType, bool) {
	if hasExisting && existing.mediaType != "" {
		return existing.mediaType, true
	}
	for _, ev := range dlRecords {
		if ev.SeriesID != nil && *ev.SeriesID > 0 {
			return domain.MediaTypeSeries, true
		}
		if ev.MovieID != nil && *ev.MovieID > 0 {
			return domain.MediaTypeMovie, true
		}
	}
	cat := strings.TrimSpace(item.Category)
	if cat != "" && !strings.EqualFold(entry.tvCategory, entry.movieCategory) {
		if entry.tvCategory != "" && strings.EqualFold(cat, entry.tvCategory) {
			return domain.MediaTypeSeries, true
		}
		if entry.movieCategory != "" && strings.EqualFold(cat, entry.movieCategory) {
			return domain.MediaTypeMovie, true
		}
	}
	return "", false
}

// TrackedDownloadByQueueID looks up a tracked download by its deterministic queue ID.
func (s *Service) TrackedDownloadByQueueID(queueID int64) (domain.TrackedDownload, bool) {
	return s.tracked.FindByQueueID(queueID)
}

// RemoveTrackedDownload removes a tracked download from the queue, optionally recording a blocklist
// entry, deleting it from the download client, and triggering a replacement movie search.
func (s *Service) RemoveTrackedDownload(ctx context.Context, queueID int64, removeFromClient, blocklist, skipRedownload bool) error {
	td, ok := s.tracked.FindByQueueID(queueID)
	if !ok {
		return fmt.Errorf("%w: %d", ErrTrackedDownloadNotFound, queueID)
	}

	now := s.nowFn().UTC()
	var movieID int64
	if td.MovieID != nil && *td.MovieID > 0 {
		movieID = *td.MovieID
	}

	if blocklist && movieID > 0 {
		records, err := s.loadClientGrabHistoryByDownloadID(ctx, td.DownloadClientID, td.ID)
		if err != nil {
			return err
		}
		var dlHistory []domain.HistoryEvent
		for _, hr := range records {
			if hr.MovieID != nil && *hr.MovieID == movieID {
				dlHistory = append(dlHistory, hr.HistoryEvent)
			}
		}
		meta := buildBlocklistMetadata(td.ID, td.Title, td.Protocol, td.Indexer, td.Quality, dlHistory)
		qualJSON, qerr := json.Marshal(meta.quality)
		if qerr != nil {
			return fmt.Errorf("marshal blocklist quality: %w", qerr)
		}
		langJSON, lerr := json.Marshal(meta.languages)
		if lerr != nil {
			return fmt.Errorf("marshal blocklist languages: %w", lerr)
		}
		if _, berr := s.store.WriteQueries().CreateBlocklistItem(ctx, sqlc.CreateBlocklistItemParams{
			MovieID:         movieID,
			SourceTitle:     meta.sourceTitle,
			QualityJson:     string(qualJSON),
			LanguagesJson:   string(langJSON),
			Protocol:        string(td.Protocol),
			Indexer:         meta.indexerName,
			IndexerFlags:    0,
			TorrentInfohash: meta.infoHash,
			Message:         "Manually blocklisted from queue",
			PublishedDate:   meta.pubDateNull,
			Date:            now.Format(time.RFC3339Nano),
		}); berr != nil {
			return fmt.Errorf("record blocklist item: %w", berr)
		}
	}

	if removeFromClient {
		if cerr := s.removeItemFromClient(ctx, td.DownloadClientID, td.ID); cerr != nil {
			return cerr
		}
	}

	removed, existed := s.tracked.Remove(td.DownloadClientID, td.ID)
	if existed {
		s.publishEvent(EventQueue, EventActionDeleted, removed)
	}

	if !skipRedownload && blocklist && movieID > 0 {
		_, _ = s.SearchMovies(ctx, []int64{movieID}, true)
	}

	return nil
}

// RssSync fetches RSS feeds from enabled, non-backed-off indexers, evaluates releases against
// the movie and TV libraries and decision engines, and grabs the highest-ranked approved releases.
func (s *Service) RssSync(ctx context.Context) (RssSyncResult, error) {
	indexers, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return RssSyncResult{}, err
	}
	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		return RssSyncResult{}, err
	}

	state, err := s.loadDecisionState(ctx, idxMap)
	if err != nil {
		return RssSyncResult{}, err
	}
	tvState, err := s.loadTVDecisionState(ctx, idxMap, proxies)
	if err != nil {
		return RssSyncResult{}, err
	}

	var (
		res           RssSyncResult
		movieReleases []domain.ReleaseInfo
		fetchErrs     []error
		queriedIDs    = make(map[int64]struct{})
	)

	if len(state.movies) > 0 || len(tvState.series) == 0 {
		var eligible []domain.IndexerConfig
		for _, cfg := range indexers {
			if !cfg.Enabled || !cfg.EnableRSS {
				continue
			}
			if blocked, _ := s.backoff.IsBlocked(cfg.ID); blocked {
				continue
			}
			eligible = append(eligible, cfg)
			queriedIDs[cfg.ID] = struct{}{}
		}
		if len(eligible) > 0 {
			hubRes := s.indexerHub.FetchRSS(ctx, eligible, proxies)
			for _, e := range hubRes.Errors {
				if e.Blocked {
					continue
				}
				fetchErrs = append(fetchErrs, fmt.Errorf("indexer %q: %s", e.IndexerName, e.Error))
			}
			for _, pr := range hubParsedForGrab(hubRes) {
				movieReleases = append(movieReleases, pr.Release)
			}
		}
	}

	res.ReleasesEvaluated = len(movieReleases)
	if len(movieReleases) > 0 && len(state.movies) > 0 {
		evalCtx := s.buildEvalContext(state, false, false)
		grouped, gerr := s.groupReleasesByMovie(movieReleases, evalCtx)
		if gerr != nil {
			res.IndexersQueried = len(queriedIDs)
			return res, gerr
		}

		for _, movie := range state.movies {
			mReleases := grouped[movie.ID]
			if len(mReleases) == 0 {
				continue
			}

			movieCtx := evalCtx
			mCopy := movie
			movieCtx.Movie = &mCopy
			movieCtx.Movies = []domain.Movie{mCopy}
			if mf, ok := state.movieFiles[movie.ID]; ok {
				mfCopy := mf
				movieCtx.ExistingFile = &mfCopy
			}
			movieCtx.Queue = s.tracked.ToQueuedReleases(state.movieByID)

			decisions := s.engine.Evaluate(mReleases, movieCtx)
			ranked := decision.PrioritizeWithContext(decisions, movieCtx)
			for _, d := range ranked {
				if !d.Approved || d.Candidate.Movie == nil {
					continue
				}
				if _, grabErr := s.GrabRelease(ctx, *d.Candidate.Movie, d.Candidate.Release); grabErr == nil {
					res.Grabbed++
					break
				} else {
					res.GrabErrors = append(res.GrabErrors, grabErr.Error())
				}
			}
		}
	}

	tvFetchedCount := s.rssSyncTV(ctx, indexers, proxies, tvState, &res, queriedIDs, &fetchErrs)
	res.IndexersQueried = len(queriedIDs)

	if res.IndexersQueried > 0 && len(movieReleases) == 0 && tvFetchedCount == 0 && len(fetchErrs) >= res.IndexersQueried {
		return res, errors.Join(fetchErrs...)
	}

	return res, nil
}

func hubParsedForGrab(hubRes indexer.HubSearchResult) []indexer.ParsedRelease {
	if len(hubRes.AllParsed) > 0 {
		return hubRes.AllParsed
	}
	return hubRes.Parsed
}

// SearchMovies searches automatic-search-enabled indexers for each movie ID and grabs
// the highest-ranked approved release when found.
func (s *Service) SearchMovies(ctx context.Context, movieIDs []int64, isUserInvoked bool) (int, error) {
	if len(movieIDs) == 0 {
		return 0, nil
	}

	indexers, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return 0, err
	}
	state, err := s.loadDecisionState(ctx, idxMap)
	if err != nil {
		return 0, err
	}

	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		return 0, err
	}
	proxyTags := buildProxyTagSet(proxies)

	grabbed := 0
	for _, movieID := range movieIDs {
		movie, ok := state.movieByID[movieID]
		if !ok {
			return grabbed, fmt.Errorf("movie %d not found", movieID)
		}

		var matchingIdx []domain.IndexerConfig
		for _, cfg := range indexers {
			if !cfg.Enabled || !cfg.EnableAutomaticSearch {
				continue
			}
			if !indexerMatchesMediaTags(cfg.Tags, movie.Tags, proxyTags) {
				continue
			}
			if blocked, _ := s.backoff.IsBlocked(cfg.ID); blocked {
				continue
			}
			matchingIdx = append(matchingIdx, cfg)
		}

		var releases []domain.ReleaseInfo
		if len(matchingIdx) > 0 {
			hubRes := s.indexerHub.SearchMovies(ctx, matchingIdx, proxies, indexer.MovieQuery{
				Title:  movie.Title,
				Year:   movie.Year,
				TMDBID: movie.TMDBID,
				IMDbID: movie.IMDbID,
			})
			for _, pr := range hubParsedForGrab(hubRes) {
				releases = append(releases, pr.Release)
			}
		}

		now := s.nowFn().UTC()
		_ = s.store.WriteQueries().UpdateMovieLastSearchTime(ctx, sqlc.UpdateMovieLastSearchTimeParams{
			LastSearchTime: sql.NullString{String: now.Format(time.RFC3339Nano), Valid: true},
			ID:             movie.ID,
		})

		if len(releases) == 0 {
			continue
		}

		evalCtx := s.buildEvalContext(state, true, isUserInvoked)
		mCopy := movie
		evalCtx.Movie = &mCopy
		evalCtx.Movies = []domain.Movie{mCopy}
		evalCtx.SearchMovieID = movie.ID
		if mf, hasFile := state.movieFiles[movie.ID]; hasFile {
			mfCopy := mf
			evalCtx.ExistingFile = &mfCopy
		}
		evalCtx.Queue = s.tracked.ToQueuedReleases(state.movieByID)

		decisions := s.engine.Evaluate(releases, evalCtx)
		ranked := decision.PrioritizeWithContext(decisions, evalCtx)
		for _, d := range ranked {
			if !d.Approved || d.Candidate.Movie == nil {
				continue
			}
			if _, gerr := s.GrabRelease(ctx, *d.Candidate.Movie, d.Candidate.Release); gerr == nil {
				grabbed++
				break
			}
		}
	}

	return grabbed, nil
}

// GrabRelease fetches the release payload from its indexer, submits it to the highest-priority
// matching download client, records a grabbed history event, tracks it in the queue,
// and dispatches EventGrab notifications.
func (s *Service) GrabRelease(ctx context.Context, movie domain.Movie, release domain.ReleaseInfo) (domain.TrackedDownload, error) {
	fetchURL := strings.TrimSpace(release.DownloadURL)
	if fetchURL == "" {
		fetchURL = strings.TrimSpace(release.MagnetURL)
	}
	if fetchURL == "" {
		return domain.TrackedDownload{}, fmt.Errorf("release %q has no downloadUrl or magnetUrl", release.Title)
	}

	_, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return domain.TrackedDownload{}, err
	}

	var payload *indexer.DownloadedPayload
	if idxCfg, ok := idxMap[release.IndexerID]; ok {
		proxies, perr := s.loadIndexerProxies(ctx)
		if perr != nil {
			return domain.TrackedDownload{}, perr
		}
		idxClient, cerr := s.buildIndexerClient(idxCfg, proxies)
		if cerr != nil {
			return domain.TrackedDownload{}, cerr
		}
		payload, err = idxClient.FetchDownload(ctx, fetchURL)
		if err != nil {
			s.recordIndexerFailure(idxCfg.ID, err)
			return domain.TrackedDownload{}, fmt.Errorf("fetch release %q from indexer %q: %w", release.Title, idxCfg.Name, err)
		}
		s.backoff.RecordSuccess(idxCfg.ID)
	} else {
		// Fallback for synthetic/pushed releases without an indexer ID in DB.
		payload = &indexer.DownloadedPayload{
			Protocol:  release.Protocol,
			MagnetURL: release.MagnetURL,
		}
	}

	if release.Protocol == "" || release.Protocol == domain.ProtocolUnknown {
		release.Protocol = payload.Protocol
	}

	client, entry, err := s.selectDownloadClientEntry(ctx, release.Protocol, movie.Tags)
	if err != nil {
		return domain.TrackedDownload{}, err
	}
	clientCfg := entry.cfg
	movieCategory := strings.TrimSpace(download.CategoryForMedia(client, domain.MediaTypeMovie))
	if entry.movieCategory != "" && (movieCategory == "" || (entry.tvCategory != "" && strings.EqualFold(movieCategory, entry.tvCategory) && !strings.EqualFold(entry.movieCategory, entry.tvCategory))) {
		movieCategory = entry.movieCategory
	}

	infoHash := extractReleaseInfoHash(release, payload)
	filename := strings.TrimSpace(payload.Filename)
	if filename == "" {
		ext := ".torrent"
		if release.Protocol == domain.ProtocolUsenet {
			ext = ".nzb"
		}
		filename = organizer.CleanFileNameWithConfig(release.Title, organizer.DefaultNamingConfig()) + ext
	}

	addURL := fetchURL
	if payload.MagnetURL != "" {
		addURL = payload.MagnetURL
	}

	downloadID, err := client.Add(ctx, download.AddRequest{
		Title:       release.Title,
		DownloadURL: addURL,
		Filename:    filename,
		Data:        payload.Data,
		Category:    movieCategory,
		MediaType:   domain.MediaTypeMovie,
		InfoHash:    infoHash,
	})
	if err != nil {
		return domain.TrackedDownload{}, fmt.Errorf("submit release %q to download client %q: %w", release.Title, clientCfg.Name, err)
	}

	downloadID = strings.TrimSpace(downloadID)
	if downloadID == "" && infoHash != "" {
		downloadID = strings.ToUpper(infoHash)
	}
	if infoHash == "" && release.Protocol == domain.ProtocolTorrent && isHexHash(downloadID) {
		infoHash = strings.ToUpper(downloadID)
	}

	parsed := parser.ParseMovieTitle(release.Title)
	quality := parser.ParseQuality(release.Title)
	langs := release.Languages
	if parsed != nil {
		if parsed.Quality.Quality.ID != 0 {
			quality = parsed.Quality
		}
		if len(langs) == 0 {
			langs = parsed.Languages
		}
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}

	now := s.nowFn().UTC()
	qualJSON, err := json.Marshal(quality)
	if err != nil {
		return domain.TrackedDownload{}, fmt.Errorf("marshal grabbed quality: %w", err)
	}
	langJSON, err := json.Marshal(langs)
	if err != nil {
		return domain.TrackedDownload{}, fmt.Errorf("marshal grabbed languages: %w", err)
	}

	dataMap := map[string]string{
		"indexer":          release.Indexer,
		"downloadClient":   clientCfg.Name,
		"downloadClientId": strconv.FormatInt(clientCfg.ID, 10),
		"guid":             release.GUID,
		"protocol":         string(release.Protocol),
	}
	if infoHash != "" {
		dataMap["torrentInfoHash"] = strings.ToUpper(infoHash)
	}
	if !release.PublishDate.IsZero() {
		dataMap["publishedDate"] = release.PublishDate.UTC().Format(time.RFC3339)
	}
	dataJSON, err := json.Marshal(dataMap)
	if err != nil {
		return domain.TrackedDownload{}, fmt.Errorf("marshal grabbed history data: %w", err)
	}

	if _, err := s.store.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
		MovieID:       sql.NullInt64{Int64: movie.ID, Valid: true},
		SourceTitle:   release.Title,
		QualityJson:   string(qualJSON),
		LanguagesJson: string(langJSON),
		EventType:     string(domain.HistoryEventGrabbed),
		DownloadID:    downloadID,
		DataJson:      string(dataJSON),
		Date:          now.Format(time.RFC3339Nano),
	}); err != nil {
		return domain.TrackedDownload{}, fmt.Errorf("record grabbed history event: %w", err)
	}

	td := domain.NewTrackedDownload(downloadID, clientCfg.ID, release.Title, release.Protocol, now)
	movieID := movie.ID
	td.MovieID = &movieID
	td.Indexer = release.Indexer
	td.Size = release.Size
	if release.Size > 0 {
		td.SizeLeft = release.Size
	}
	td.Quality = &quality
	s.tracked.Upsert(td)

	s.publishEvent(EventQueue, EventActionUpdated, s.tracked.Snapshot())
	s.dispatchNotification(ctx, notify.Event{
		Type:           notify.EventGrab,
		InstanceName:   s.instanceName,
		ApplicationURL: s.applicationURL,
		Movie:          &movie,
		Release:        &release,
		DownloadClient: clientCfg.Name,
		DownloadID:     downloadID,
		Timestamp:      now,
	})

	return td, nil
}

// RefreshMonitoredDownloads polls all enabled download clients, reconciles items against
// TrackedDownload and SQLite history, imports completed downloads, and handles failures
// by blocklisting and triggering an automatic retry search.
func (s *Service) RefreshMonitoredDownloads(ctx context.Context) (DownloadPollResult, error) {
	return s.pollDownloadClients(ctx, 0)
}

// DownloadedMoviesScan imports completed downloads for a given path or across download clients.
func (s *Service) DownloadedMoviesScan(ctx context.Context, scanPath string, downloadClientID int64, importMode ...string) (int, error) {
	if strings.TrimSpace(scanPath) == "" {
		res, err := s.pollDownloadClients(ctx, downloadClientID)
		return res.Imported, err
	}

	movies, movieByID, movieFiles, err := s.loadMovies(ctx)
	if err != nil {
		return 0, err
	}
	mappings, err := s.loadRemotePathMappings(ctx)
	if err != nil {
		return 0, err
	}
	allowedDirs := s.collectAllowedDirs("", mappings, s.allDiscoveredClientRoots(ctx, mappings))
	resolvedPath, _, err := importer.EnsureContainedInAny(allowedDirs, scanPath)
	if err != nil {
		return 0, err
	}

	title := filepath.Base(resolvedPath)
	movie := matchTitleToMovie(title, movies)
	if movie == nil {
		return 0, fmt.Errorf("unable to match %q to any library movie", title)
	}

	imp, err := s.buildImporter(ctx)
	if err != nil {
		return 0, err
	}
	_, hadExistingFile := movieFiles[movie.ID]

	var mode importer.TransferMode
	if len(importMode) > 0 {
		switch strings.ToLower(strings.TrimSpace(importMode[0])) {
		case "move":
			mode = importer.TransferModeMove
		case "copy":
			mode = importer.TransferModeCopy
		case "hardlink":
			mode = importer.TransferModeHardlink
		}
	}

	res, err := imp.ImportDownload(ctx, importer.ImportRequest{
		Title:               title,
		SourcePath:          resolvedPath,
		SourcePathIsLocal:   true,
		AllowedDownloadDirs: allowedDirs,
		MovieID:             movie.ID,
		Protocol:            domain.ProtocolTorrent,
		TransferMode:        mode,
	})
	if err != nil {
		return 0, err
	}

	if !res.AlreadyImported {
		mCopy := movieByID[movie.ID]
		mfCopy := res.MovieFile
		mCopy.MovieFileID = &mfCopy.ID
		evType := notify.EventDownload
		if hadExistingFile {
			evType = notify.EventUpgrade
		}
		s.dispatchNotification(ctx, notify.Event{
			Type:           evType,
			InstanceName:   s.instanceName,
			ApplicationURL: s.applicationURL,
			Movie:          &mCopy,
			MovieFile:      &mfCopy,
			IsUpgrade:      hadExistingFile,
			Timestamp:      s.nowFn().UTC(),
		})
		s.publishEvent(EventMovieFile, EventActionCreated, mfCopy)
		s.triggerMovieImported(movie.ID)
	}

	return 1, nil
}

func (s *Service) pollDownloadClients(ctx context.Context, onlyClientID int64) (DownloadPollResult, error) {
	select {
	case <-ctx.Done():
		return DownloadPollResult{}, ctx.Err()
	case s.pollGate <- struct{}{}:
	}
	pollLocked := true
	defer func() {
		if pollLocked {
			<-s.pollGate
		}
	}()

	clients, err := s.loadDownloadClientEntries(ctx)
	if err != nil {
		return DownloadPollResult{}, err
	}
	movies, movieByID, movieFiles, err := s.loadMovies(ctx)
	if err != nil {
		return DownloadPollResult{}, err
	}
	tvState, err := s.loadTVDecisionState(ctx, nil, nil)
	if err != nil {
		return DownloadPollResult{}, err
	}
	historyRecords, err := s.loadHistoryRecords(ctx)
	if err != nil {
		return DownloadPollResult{}, err
	}
	mappings, err := s.loadRemotePathMappings(ctx)
	if err != nil {
		return DownloadPollResult{}, err
	}
	settings, err := s.loadSettings(ctx)
	if err != nil {
		return DownloadPollResult{}, err
	}
	imp, tvImp, err := s.buildPollImporters(ctx, mappings, settings)
	if err != nil {
		return DownloadPollResult{}, err
	}

	historyByDownload := indexHistoryRecordsByDownloadID(historyRecords)

	var (
		res              DownloadPollResult
		failedMovies     []int64
		seenFailed       = make(map[int64]struct{})
		failedTVTargets  []failedTVRetryTarget
		seenFailedSeries = make(map[int64]struct{})
		queueChanged     bool
		tvQueueChanged   bool
		pollErrors       []error
	)

	for _, entry := range clients {
		clientCfg := entry.cfg
		if !clientCfg.Enabled {
			continue
		}
		if onlyClientID > 0 && clientCfg.ID != onlyClientID {
			continue
		}

		client, cerr := s.buildDownloadClient(entry)
		if cerr != nil {
			pollErrors = append(pollErrors, cerr)
			continue
		}
		items, gerr := s.listClientItems(ctx, client, entry)
		if gerr != nil {
			pollErrors = append(pollErrors, fmt.Errorf("poll download client %q: %w", clientCfg.Name, gerr))
			continue
		}

		clientHost := downloadClientHost(clientCfg)
		localRoots := downloadClientLocalRoots(clientCfg)
		hasCompleted := false
		for _, item := range items {
			if item.Status == download.ItemStatusCompleted {
				hasCompleted = true
				break
			}
		}
		if hasCompleted {
			for _, root := range s.discoverClientOutputRoots(ctx, client, clientCfg) {
				localRoots = append(localRoots, importer.ApplyRemotePathMappings(clientHost, root, mappings))
			}
		}
		allowedDirs := s.collectAllowedDirs(clientHost, mappings, localRoots)
		activeIDs := make(map[string]struct{}, len(items))

		for _, item := range items {
			res.Polled++
			normID := strings.ToUpper(strings.TrimSpace(item.DownloadID))
			if normID != "" {
				activeIDs[normID] = struct{}{}
			}

			now := s.nowFn().UTC()
			dlRecords, serr := s.scopeHistoryRecordsForClient(ctx, clientCfg.ID, clientCfg.Name, item.DownloadID, historyByDownload[normID])
			if serr != nil {
				pollErrors = append(pollErrors, serr)
				continue
			}
			if s.resolveDownloadMediaType(clientCfg.ID, item, entry, dlRecords, movies, tvState) == domain.MediaTypeSeries {
				s.processPolledTVItem(
					ctx,
					client,
					entry,
					clientHost,
					allowedDirs,
					item,
					&tvState,
					dlRecords,
					settings,
					tvImp,
					now,
					&res,
					&failedTVTargets,
					seenFailedSeries,
					&tvQueueChanged,
					&pollErrors,
				)
				continue
			}

			dlHistory := unwrapHistoryEvents(dlRecords)
			td := s.reconcileTrackedDownload(clientCfg.ID, item, movies, dlHistory, now)
			prevSnap := snapshotTrackedChange(td)

			var movieID int64
			if td.MovieID != nil {
				movieID = *td.MovieID
			}
			// Already durably completed (including post-commit cleanup): reconcile queue state and optionally clean client.
			complete, merr := s.isMovieDownloadImportComplete(ctx, clientCfg.ID, item.DownloadID, movieID, dlRecords)
			if merr != nil {
				pollErrors = append(pollErrors, merr)
				continue
			}
			if complete {
				fastForwardTrackedState(&td, domain.TrackedDownloadStateImported, now)
				td.SizeLeft = 0
				td.TimeLeft = nil
				s.tracked.Upsert(td)
				if prevSnap.changed(td) {
					queueChanged = true
				}
				if clientCfg.RemoveCompletedDownloads && item.CanBeRemoved {
					_ = client.RemoveItem(ctx, item.DownloadID, true)
				}
				continue
			}
			if hasHistoryEventType(dlHistory, domain.HistoryEventFailed) {
				fastForwardTrackedState(&td, domain.TrackedDownloadStateFailed, now)
				s.tracked.Upsert(td)
				if prevSnap.changed(td) {
					queueChanged = true
				}
				continue
			}

			syncTrackedDownloadFromItem(&td, item, now)

			switch item.Status {
			case download.ItemStatusFailed:
				movieID, ferr := s.handleFailedDownload(ctx, client, clientCfg, item, &td, dlHistory, now)
				if ferr != nil {
					pollErrors = append(pollErrors, ferr)
				} else {
					res.Failed++
					if movieID > 0 {
						if _, ok := seenFailed[movieID]; !ok {
							seenFailed[movieID] = struct{}{}
							failedMovies = append(failedMovies, movieID)
						}
					}
				}
			case download.ItemStatusCompleted:
				if !settings.mediaManagement.EnableCompletedDownloadHandling {
					s.tracked.Upsert(td)
					if prevSnap.changed(td) {
						queueChanged = true
					}
					continue
				}
				if td.MovieID == nil {
					if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
						_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
					}
					td.Warn("Unknown movie", fmt.Sprintf("Could not match %q to any movie in library", item.Title))
					res.Blocked++
					s.tracked.Upsert(td)
					if prevSnap.changed(td) {
						queueChanged = true
					}
					continue
				}

				movie, exists := movieByID[*td.MovieID]
				if !exists {
					if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
						_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
					}
					td.Warn("Movie missing", fmt.Sprintf("Movie ID %d no longer exists", *td.MovieID))
					res.Blocked++
					s.tracked.Upsert(td)
					if prevSnap.changed(td) {
						queueChanged = true
					}
					continue
				}

				sourceTitle := item.Title
				if grabbed := latestHistoryEventOfType(dlHistory, domain.HistoryEventGrabbed); grabbed != nil && strings.TrimSpace(grabbed.SourceTitle) != "" {
					sourceTitle = grabbed.SourceTitle
				}
				existingFile, hadExistingFile := movieFiles[movie.ID]

				// Downgrade protection: if this completed download was NOT explicitly grabbed by Telecine
				// (e.g., an old seeding torrent in qBittorrent) and the movie already has a file on disk,
				// block import unless it is an upgrade under the movie's quality profile or retrying
				// post-commit cleanup for an already-committed import of this download.
				if hadExistingFile && !hasHistoryEventType(dlHistory, domain.HistoryEventGrabbed) && !hasHistoryEventType(dlHistory, domain.HistoryEventImported) {
					if reason := s.checkCompletedMovieUpgrade(ctx, movie, existingFile, sourceTitle, td.Quality, settings.mediaManagement); reason != decision.UpgradeRejectNone {
						if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
							_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
						}
						td.Warn("Not an upgrade", fmt.Sprintf("Not an upgrade for existing movie file (%s)", reason))
						res.Blocked++
						s.tracked.Upsert(td)
						if prevSnap.changed(td) {
							queueChanged = true
						}
						continue
					}
				}

				tdCopy := td
				impRes, impErr := imp.ImportDownload(ctx, importer.ImportRequest{
					DownloadID:          item.DownloadID,
					DownloadClientID:    clientCfg.ID,
					Host:                clientHost,
					Title:               sourceTitle,
					SourcePath:          item.OutputPath,
					AllowedDownloadDirs: allowedDirs,
					MovieID:             movie.ID,
					Protocol:            item.Protocol,
					CanMoveFiles:        item.CanMoveFiles,
					Indexer:             td.Indexer,
					TrackedDownload:     &tdCopy,
				})
				if impRes != nil && impRes.TrackedDownload != nil {
					td = *impRes.TrackedDownload
				}

				// Emit import effects and refresh in-memory movie state whenever a new movie file
				// committed, even if post-commit cleanup returned an error (retries see AlreadyImported=true).
				if impRes != nil && impRes.MovieFile.ID > 0 && !impRes.AlreadyImported {
					mCopy := movie
					mfCopy := impRes.MovieFile
					mCopy.MovieFileID = &mfCopy.ID
					movieFiles[movie.ID] = mfCopy
					movieByID[movie.ID] = mCopy

					evType := notify.EventDownload
					if hadExistingFile {
						evType = notify.EventUpgrade
					}
					s.dispatchNotification(ctx, notify.Event{
						Type:           evType,
						InstanceName:   s.instanceName,
						ApplicationURL: s.applicationURL,
						Movie:          &mCopy,
						MovieFile:      &mfCopy,
						DownloadClient: clientCfg.Name,
						DownloadID:     item.DownloadID,
						IsUpgrade:      hadExistingFile,
						Timestamp:      now,
					})
					s.publishEvent(EventMovieFile, EventActionCreated, mfCopy)
					s.triggerMovieImported(movie.ID)
				}

				markerFailed := false
				if impErr == nil {
					if merr := s.markMovieDownloadImportComplete(ctx, clientCfg.ID, movie.ID, item.DownloadID, now); merr != nil {
						impErr = merr
						markerFailed = true
					}
				}

				if impErr == nil {
					fastForwardTrackedState(&td, domain.TrackedDownloadStateImported, now)
					td.SizeLeft = 0
					td.TimeLeft = nil
					res.Imported++
					_ = client.MarkItemAsImported(ctx, item.DownloadID)
					if clientCfg.RemoveCompletedDownloads && item.CanBeRemoved {
						_ = client.RemoveItem(ctx, item.DownloadID, true)
					}
				} else {
					if impRes != nil && impRes.MovieFile.ID > 0 {
						if perr := s.markMovieDownloadImportPending(ctx, clientCfg.ID, movie.ID, item.DownloadID, now); perr != nil {
							pollErrors = append(pollErrors, perr)
						}
					}
					// Completed download import failures (including post-commit completion-marker
					// write failures after ImportMovie transitioned td to Imported) must block
					// import for retry/inspection rather than showing Imported or deleting a download.
					if td.State == domain.TrackedDownloadStateFailed || td.State == domain.TrackedDownloadStateImported {
						td.State = domain.TrackedDownloadStateImportBlocked
					} else if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
						_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
					}
					if len(td.StatusMessages) == 0 || markerFailed {
						td.Warn("Import failed", impErr.Error())
					}
					res.Blocked++
				}
			}

			s.tracked.Upsert(td)
			if prevSnap.changed(td) {
				queueChanged = true
			}
		}

		moviePruned, tvPruned := s.tracked.PruneClientMissing(clientCfg.ID, activeIDs)
		if moviePruned {
			queueChanged = true
		}
		if tvPruned {
			tvQueueChanged = true
		}
	}

	if queueChanged {
		s.publishEvent(EventQueue, EventActionSync, s.tracked.Snapshot())
	}
	if tvQueueChanged {
		s.publishEvent(EventQueueUpdated, EventActionSync, s.ListTVQueue())
	}

	pollLocked = false
	<-s.pollGate

	if len(failedMovies) > 0 {
		grabbed, serr := s.SearchMovies(ctx, failedMovies, false)
		if serr != nil {
			pollErrors = append(pollErrors, serr)
		} else {
			res.Retried += grabbed
		}
	}
	if len(failedTVTargets) > 0 {
		retried, rerrs := s.retryFailedTVTargets(ctx, failedTVTargets)
		res.Retried += retried
		pollErrors = append(pollErrors, rerrs...)
	}

	return res, errors.Join(append(pollErrors, ctx.Err())...)
}

const (
	movieDownloadCompleteCachePrefix = "movie:download_import_complete:"
	movieDownloadPendingCachePrefix  = "movie:download_import_pending:"
)

type movieDownloadCompleteMarker struct {
	ClientID    int64  `json:"clientId"`
	MovieID     int64  `json:"movieId"`
	DownloadID  string `json:"downloadId"`
	CompletedAt string `json:"completedAt"`
}

func movieDownloadCompleteCacheKey(clientID int64, downloadID string) string {
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	if clientID <= 0 || norm == "" {
		return ""
	}
	return fmt.Sprintf("%s%d:%s", movieDownloadCompleteCachePrefix, clientID, norm)
}

func movieDownloadPendingCacheKey(clientID int64, downloadID string) string {
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	if clientID <= 0 || norm == "" {
		return ""
	}
	return fmt.Sprintf("%s%d:%s", movieDownloadPendingCachePrefix, clientID, norm)
}

func historyRecordClientID(hr historyRecord) (int64, bool) {
	raw := strings.TrimSpace(hr.Data["downloadClientId"])
	if raw == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (s *Service) hasMetadataCacheKey(ctx context.Context, key string) (bool, error) {
	if key == "" {
		return false, nil
	}
	if _, err := s.store.ReadQueries().GetMetadataCache(ctx, key); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Service) hasOtherClientMetadataMarker(ctx context.Context, prefix string, clientID int64, normDownloadID string) (bool, error) {
	if prefix == "" || clientID <= 0 || normDownloadID == "" {
		return false, nil
	}
	ownKey := fmt.Sprintf("%s%d:%s", prefix, clientID, normDownloadID)
	restStart := len(prefix) + 1
	var exists int
	err := s.store.ReaderDB().QueryRowContext(
		ctx,
		`SELECT EXISTS(
			SELECT 1 FROM metadata_cache
			WHERE cache_key >= ? AND cache_key < ?
			  AND cache_key != ?
			  AND instr(substr(cache_key, ?), ':') > 0
			  AND substr(substr(cache_key, ?), instr(substr(cache_key, ?), ':') + 1) = ?
		)`,
		prefix,
		prefix+"\xff",
		ownKey,
		restStart,
		restStart,
		restStart,
		normDownloadID,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check other client metadata marker %q: %w", prefix, err)
	}
	return exists != 0, nil
}

// scopeHistoryRecordsForClient removes history rows that belong to a different download client
// when multiple clients reuse client-local numeric IDs (such as NZBGet NZBIDs).
func (s *Service) scopeHistoryRecordsForClient(
	ctx context.Context,
	clientID int64,
	clientName string,
	downloadID string,
	records []historyRecord,
) ([]historyRecord, error) {
	if len(records) == 0 || clientID <= 0 {
		return records, nil
	}
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	trimmedClientName := strings.TrimSpace(clientName)

	var (
		hasOwnGrab               bool
		hasOtherGrab             bool
		hasUnattributedMovieImp  bool
		hasUnattributedSeriesImp bool
	)
	for _, hr := range records {
		cid, hasCID := historyRecordClientID(hr)
		if hr.EventType == domain.HistoryEventGrabbed && hasCID {
			if cid == clientID {
				hasOwnGrab = true
			} else {
				hasOtherGrab = true
			}
		}
		if hr.EventType == domain.HistoryEventImported && !hasCID {
			if hr.SeriesID != nil && *hr.SeriesID > 0 {
				hasUnattributedSeriesImp = true
			} else if hr.MovieID != nil && *hr.MovieID > 0 {
				hasUnattributedMovieImp = true
			}
		}
	}

	dropUnattributedMovie := false
	if hasUnattributedMovieImp && norm != "" {
		ownComplete, err := s.hasMetadataCacheKey(ctx, movieDownloadCompleteCacheKey(clientID, norm))
		if err != nil {
			return nil, fmt.Errorf("check own movie completion marker %q: %w", downloadID, err)
		}
		ownPending, err := s.hasMetadataCacheKey(ctx, movieDownloadPendingCacheKey(clientID, norm))
		if err != nil {
			return nil, fmt.Errorf("check own movie pending marker %q: %w", downloadID, err)
		}
		if !ownComplete && !ownPending {
			if hasOtherGrab && !hasOwnGrab {
				dropUnattributedMovie = true
			} else {
				otherComplete, err := s.hasOtherClientMetadataMarker(ctx, movieDownloadCompleteCachePrefix, clientID, norm)
				if err != nil {
					return nil, err
				}
				if otherComplete {
					dropUnattributedMovie = true
				} else {
					otherPending, err := s.hasOtherClientMetadataMarker(ctx, movieDownloadPendingCachePrefix, clientID, norm)
					if err != nil {
						return nil, err
					}
					if otherPending {
						dropUnattributedMovie = true
					}
				}
			}
		}
	}

	dropUnattributedSeries := false
	if hasUnattributedSeriesImp && norm != "" {
		ownComplete, err := s.hasMetadataCacheKey(ctx, tvDownloadCompleteCacheKey(clientID, norm))
		if err != nil {
			return nil, fmt.Errorf("check own tv completion marker %q: %w", downloadID, err)
		}
		if !ownComplete {
			if hasOtherGrab && !hasOwnGrab {
				dropUnattributedSeries = true
			} else {
				otherComplete, err := s.hasOtherClientMetadataMarker(ctx, tvDownloadCompleteCachePrefix, clientID, norm)
				if err != nil {
					return nil, err
				}
				if otherComplete {
					dropUnattributedSeries = true
				}
			}
		}
	}

	out := make([]historyRecord, 0, len(records))
	for _, hr := range records {
		cid, hasCID := historyRecordClientID(hr)
		if hasCID && cid != clientID {
			continue
		}
		if !hasCID {
			switch hr.EventType {
			case domain.HistoryEventImported:
				if hr.SeriesID != nil && *hr.SeriesID > 0 && dropUnattributedSeries {
					continue
				}
				if hr.MovieID != nil && *hr.MovieID > 0 && dropUnattributedMovie {
					continue
				}
			case domain.HistoryEventFailed:
				if hasOtherGrab && !hasOwnGrab {
					continue
				}
				if dcName := strings.TrimSpace(hr.Data["downloadClient"]); dcName != "" {
					if trimmedClientName == "" || !strings.EqualFold(dcName, trimmedClientName) {
						continue
					}
				} else if !hasOwnGrab || hasOtherGrab {
					continue
				}
			}
		}
		out = append(out, hr)
	}
	return out, nil
}

func (s *Service) markMovieDownloadImportComplete(ctx context.Context, clientID, movieID int64, downloadID string, now time.Time) error {
	key := movieDownloadCompleteCacheKey(clientID, downloadID)
	if key == "" || movieID <= 0 {
		return nil
	}
	payload, err := json.Marshal(movieDownloadCompleteMarker{
		ClientID:    clientID,
		MovieID:     movieID,
		DownloadID:  strings.ToUpper(strings.TrimSpace(downloadID)),
		CompletedAt: now.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("marshal movie download completion marker: %w", err)
	}
	return s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if _, err := q.UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
			CacheKey:    key,
			PayloadJson: string(payload),
			Etag:        "",
			FetchedAt:   now.UTC().Format(time.RFC3339Nano),
			ExpiresAt:   "9999-12-31T23:59:59Z",
		}); err != nil {
			return fmt.Errorf("persist movie download completion marker for %q: %w", downloadID, err)
		}
		if err := q.DeleteMetadataCache(ctx, movieDownloadPendingCacheKey(clientID, downloadID)); err != nil {
			return fmt.Errorf("clear movie download pending marker for %q: %w", downloadID, err)
		}
		return nil
	})
}

func (s *Service) markMovieDownloadImportPending(ctx context.Context, clientID, movieID int64, downloadID string, now time.Time) error {
	key := movieDownloadPendingCacheKey(clientID, downloadID)
	if key == "" || movieID <= 0 {
		return nil
	}
	payload, err := json.Marshal(movieDownloadCompleteMarker{
		ClientID:    clientID,
		MovieID:     movieID,
		DownloadID:  strings.ToUpper(strings.TrimSpace(downloadID)),
		CompletedAt: now.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("marshal movie download pending marker: %w", err)
	}
	if _, err := s.store.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    key,
		PayloadJson: string(payload),
		Etag:        "",
		FetchedAt:   now.UTC().Format(time.RFC3339Nano),
		ExpiresAt:   "9999-12-31T23:59:59Z",
	}); err != nil {
		return fmt.Errorf("persist movie download pending marker for %q: %w", downloadID, err)
	}
	return nil
}

func (s *Service) hasPendingMovieImporterCleanup(ctx context.Context, movieID int64) (bool, error) {
	if movieID <= 0 {
		return false, nil
	}
	row, err := s.store.ReadQueries().GetSetting(ctx, fmt.Sprintf("importer:pending_cleanup:movie:%d", movieID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("read movie pending cleanup state for movie %d: %w", movieID, err)
	}
	trimmed := strings.TrimSpace(row.ValueJson)
	if trimmed == "" || trimmed == "[]" || trimmed == "{}" || trimmed == "null" {
		return false, nil
	}
	return true, nil
}

// isMovieDownloadImportComplete checks for durable whole-download completion persisted only after
// ImportDownload returns nil (including post-commit cleanup). Legacy HistoryEventImported rows
// are honored only when no client-scoped completion/pending marker conflicts and no importer
// pending cleanup remains for the movie.
func (s *Service) isMovieDownloadImportComplete(
	ctx context.Context,
	clientID int64,
	downloadID string,
	movieID int64,
	dlRecords []historyRecord,
) (bool, error) {
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	if clientID <= 0 || norm == "" || movieID <= 0 {
		return false, nil
	}

	if key := movieDownloadCompleteCacheKey(clientID, norm); key != "" {
		row, err := s.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil {
			var marker movieDownloadCompleteMarker
			if uerr := json.Unmarshal([]byte(row.PayloadJson), &marker); uerr != nil {
				return false, fmt.Errorf("decode movie download completion marker %q: %w", downloadID, uerr)
			}
			if marker.ClientID <= 0 || marker.MovieID <= 0 || strings.TrimSpace(marker.DownloadID) == "" {
				return false, fmt.Errorf("incomplete movie download completion marker %q", downloadID)
			}
			if marker.ClientID != clientID || strings.ToUpper(strings.TrimSpace(marker.DownloadID)) != norm {
				return false, fmt.Errorf("mismatched movie download completion marker %q", downloadID)
			}
			if marker.MovieID != movieID {
				return false, nil
			}
			return s.movieCompletionMatchesLibrary(ctx, movieID)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("read movie download completion marker %q: %w", downloadID, err)
		}
	}

	hasMatchedImport := false
	hasOwnClientImport := false
	for _, ev := range dlRecords {
		if ev.EventType != domain.HistoryEventImported {
			continue
		}
		cid, hasCID := historyRecordClientID(ev)
		if hasCID && cid != clientID {
			continue
		}
		if ev.MovieID == nil || *ev.MovieID != movieID {
			continue
		}
		hasMatchedImport = true
		if hasCID {
			hasOwnClientImport = true
		}
	}
	if !hasMatchedImport {
		return false, nil
	}

	if pendKey := movieDownloadPendingCacheKey(clientID, norm); pendKey != "" {
		hasPending, err := s.hasMetadataCacheKey(ctx, pendKey)
		if err != nil {
			return false, fmt.Errorf("read movie download pending marker %q: %w", downloadID, err)
		}
		if hasPending {
			return false, nil
		}
	}

	hasCleanup, err := s.hasPendingMovieImporterCleanup(ctx, movieID)
	if err != nil || hasCleanup {
		return false, err
	}

	if !hasOwnClientImport {
		otherComplete, err := s.hasOtherClientMetadataMarker(ctx, movieDownloadCompleteCachePrefix, clientID, norm)
		if err != nil {
			return false, err
		}
		if otherComplete {
			return false, nil
		}
		otherPending, err := s.hasOtherClientMetadataMarker(ctx, movieDownloadPendingCachePrefix, clientID, norm)
		if err != nil {
			return false, err
		}
		if otherPending {
			return false, nil
		}
	}

	return s.movieCompletionMatchesLibrary(ctx, movieID)
}

func (s *Service) movieCompletionMatchesLibrary(ctx context.Context, movieID int64) (bool, error) {
	if _, err := s.store.ReadQueries().GetMovie(ctx, movieID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("verify completion marker movie %d: %w", movieID, err)
	}
	return true, nil
}

func (s *Service) reconcileTrackedDownload(
	clientID int64,
	item download.DownloadItem,
	movies []domain.Movie,
	events []domain.HistoryEvent,
	now time.Time,
) domain.TrackedDownload {
	if existing, ok := s.tracked.Get(clientID, item.DownloadID); ok {
		if existing.MovieID == nil {
			s.linkTrackedDownloadMetadata(&existing, item, movies, events)
		}
		return existing
	}

	addedAt := now
	if item.AddedAt != nil && !item.AddedAt.IsZero() {
		addedAt = item.AddedAt.UTC()
	}
	td := domain.NewTrackedDownload(item.DownloadID, clientID, item.Title, item.Protocol, addedAt)
	td.OutputPath = item.OutputPath
	td.Size = item.TotalSize
	s.linkTrackedDownloadMetadata(&td, item, movies, events)
	return td
}

func (s *Service) linkTrackedDownloadMetadata(
	td *domain.TrackedDownload,
	item download.DownloadItem,
	movies []domain.Movie,
	events []domain.HistoryEvent,
) {
	for _, ev := range events {
		if ev.MovieID != nil && *ev.MovieID > 0 {
			mid := *ev.MovieID
			td.MovieID = &mid
		}
		if ev.Quality.Quality.ID != 0 {
			q := ev.Quality
			td.Quality = &q
		}
		if idx := ev.Data["indexer"]; idx != "" {
			td.Indexer = idx
		}
		if td.MovieID != nil {
			break
		}
	}
	if td.MovieID == nil {
		if m := matchTitleToMovie(item.Title, movies); m != nil {
			mid := m.ID
			td.MovieID = &mid
		}
	}
	if td.Quality == nil {
		q := parser.ParseQuality(item.Title)
		if q.Quality.ID != 0 {
			td.Quality = &q
		}
	}
}

func (s *Service) handleFailedDownload(
	ctx context.Context,
	client download.Client,
	clientCfg domain.DownloadClientConfig,
	item download.DownloadItem,
	td *domain.TrackedDownload,
	dlHistory []domain.HistoryEvent,
	now time.Time,
) (int64, error) {
	if td.State != domain.TrackedDownloadStateFailed && !td.State.IsTerminal() {
		_ = td.Transition(domain.TrackedDownloadStateFailed)
	}
	failMsg := strings.TrimSpace(item.Message)
	if failMsg == "" && len(td.StatusMessages) > 0 {
		last := td.StatusMessages[len(td.StatusMessages)-1]
		if len(last.Messages) > 0 {
			failMsg = strings.Join(last.Messages, "; ")
		}
	}
	if failMsg == "" {
		failMsg = "Download failed"
	}

	grabbed := latestHistoryEventOfType(dlHistory, domain.HistoryEventGrabbed)
	var movieID int64
	if td.MovieID != nil && *td.MovieID > 0 {
		movieID = *td.MovieID
	} else if grabbed != nil && grabbed.MovieID != nil {
		movieID = *grabbed.MovieID
	}

	meta := buildBlocklistMetadata(item.DownloadID, item.Title, item.Protocol, td.Indexer, td.Quality, dlHistory)

	qualJSON, err := json.Marshal(meta.quality)
	if err != nil {
		return 0, fmt.Errorf("marshal failed quality: %w", err)
	}
	langJSON, err := json.Marshal(meta.languages)
	if err != nil {
		return 0, fmt.Errorf("marshal failed languages: %w", err)
	}
	dataMap := map[string]string{
		"message":        failMsg,
		"downloadClient": clientCfg.Name,
		"indexer":        meta.indexerName,
	}
	if clientCfg.ID > 0 {
		dataMap["downloadClientId"] = strconv.FormatInt(clientCfg.ID, 10)
	}
	dataJSON, err := json.Marshal(dataMap)
	if err != nil {
		return 0, fmt.Errorf("marshal failed history data: %w", err)
	}

	err = s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if movieID > 0 {
			if _, berr := q.CreateBlocklistItem(ctx, sqlc.CreateBlocklistItemParams{
				MovieID:         movieID,
				SourceTitle:     meta.sourceTitle,
				QualityJson:     string(qualJSON),
				LanguagesJson:   string(langJSON),
				Protocol:        string(item.Protocol),
				Indexer:         meta.indexerName,
				IndexerFlags:    0,
				TorrentInfohash: meta.infoHash,
				Message:         failMsg,
				PublishedDate:   meta.pubDateNull,
				Date:            now.Format(time.RFC3339Nano),
			}); berr != nil {
				return fmt.Errorf("insert blocklist item: %w", berr)
			}
		}

		var movieNull sql.NullInt64
		if movieID > 0 {
			movieNull = sql.NullInt64{Int64: movieID, Valid: true}
		}
		if _, herr := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			MovieID:       movieNull,
			SourceTitle:   meta.sourceTitle,
			QualityJson:   string(qualJSON),
			LanguagesJson: string(langJSON),
			EventType:     string(domain.HistoryEventFailed),
			DownloadID:    item.DownloadID,
			DataJson:      string(dataJSON),
			Date:          now.Format(time.RFC3339Nano),
		}); herr != nil {
			return fmt.Errorf("insert failed history event: %w", herr)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	if clientCfg.RemoveFailedDownloads {
		if rerr := client.RemoveItem(ctx, item.DownloadID, true); rerr != nil && !errors.Is(rerr, download.ErrReadOnly) {
			return movieID, fmt.Errorf("remove failed download %q from %q: %w", item.DownloadID, clientCfg.Name, rerr)
		}
	}
	return movieID, nil
}

// RefreshMovies refreshes TMDB/provider metadata for the given movie IDs, or all movies when empty.
func (s *Service) RefreshMovies(ctx context.Context, movieIDs []int64) (int, error) {
	if s.library == nil {
		return 0, errors.New("library service is not configured")
	}
	if len(movieIDs) == 0 {
		all, err := s.library.ListMovies(ctx)
		if err != nil {
			return 0, err
		}
		movieIDs = make([]int64, 0, len(all))
		for _, m := range all {
			movieIDs = append(movieIDs, m.ID)
		}
	}

	refreshed := 0
	for _, id := range movieIDs {
		updated, err := s.library.RefreshMovie(ctx, id)
		if err != nil {
			return refreshed, err
		}
		refreshed++
		s.publishEvent(EventMovie, EventActionUpdated, updated)
	}
	return refreshed, nil
}

// RescanMovies reconciles disk files and MediaInfo for the given movie IDs, or all movies when empty.
func (s *Service) RescanMovies(ctx context.Context, movieIDs []int64) (int, error) {
	imp, err := s.buildImporter(ctx)
	if err != nil {
		return 0, err
	}

	if len(movieIDs) == 0 {
		rows, lerr := s.store.ReadQueries().ListMovies(ctx)
		if lerr != nil {
			return 0, fmt.Errorf("list movies for rescan: %w", lerr)
		}
		movieIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			movieIDs = append(movieIDs, r.ID)
		}
	}

	rescanned := 0
	for _, id := range movieIDs {
		res, rerr := imp.RescanMovie(ctx, id)
		if rerr != nil {
			return rescanned, rerr
		}
		rescanned++
		if len(res.Added) > 0 || len(res.Updated) > 0 || len(res.Removed) > 0 {
			s.publishEvent(EventMovieFile, EventActionSync, res)
		}
	}
	return rescanned, nil
}

// RenameFiles renames the specified movie file IDs (or all files of movieID when fileIDs is empty)
// using the configured organizer StandardMovieFormat.
func (s *Service) RenameFiles(ctx context.Context, movieID int64, fileIDs []int64) (int, error) {
	if movieID <= 0 {
		return 0, errors.New("movieId is required")
	}

	_, movieByID, _, err := s.loadMovies(ctx)
	if err != nil {
		return 0, err
	}
	movie, ok := movieByID[movieID]
	if !ok {
		return 0, fmt.Errorf("movie %d not found", movieID)
	}

	roots, err := s.loadRootFolders(ctx)
	if err != nil {
		return 0, err
	}
	settings, err := s.loadSettings(ctx)
	if err != nil {
		return 0, err
	}
	qDefs, err := s.loadQualityDefinitions(ctx)
	if err != nil {
		return 0, err
	}
	cfs, err := s.loadCustomFormats(ctx)
	if err != nil {
		return 0, err
	}

	naming := settings.naming
	naming.RenameMovies = true
	builder := organizer.NewBuilder(naming, organizer.Options{
		QualityDefinitions: qDefs,
	})

	movieDir := strings.TrimSpace(movie.Path)
	if movieDir == "" {
		baseRoot := strings.TrimSpace(movie.RootFolderPath)
		if baseRoot == "" && len(roots) > 0 {
			baseRoot = roots[0]
		}
		movieDir = filepath.Join(baseRoot, builder.BuildFolderName(movie))
	}
	resolvedMovieDir, matchedRoot, err := importer.EnsureContainedInAny(roots, movieDir)
	if err != nil {
		return 0, err
	}

	fileRows, err := s.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return 0, fmt.Errorf("list movie files for movie %d: %w", movieID, err)
	}

	wanted := make(map[int64]struct{}, len(fileIDs))
	for _, id := range fileIDs {
		wanted[id] = struct{}{}
	}

	cfEval := customformat.NewEvaluator()
	renamed := 0
	var renamedFiles []domain.MovieFile

	for _, row := range fileRows {
		if len(wanted) > 0 {
			if _, ok := wanted[row.ID]; !ok {
				continue
			}
		}

		mf, convErr := movieFileFromSQLC(row)
		if convErr != nil {
			return renamed, convErr
		}

		currentPath := strings.TrimSpace(mf.Path)
		if currentPath == "" && mf.RelativePath != "" {
			currentPath = filepath.Join(resolvedMovieDir, filepath.FromSlash(mf.RelativePath))
		}
		resolvedCurrent, cerr := importer.EnsureContained(matchedRoot, currentPath)
		if cerr != nil {
			return renamed, cerr
		}

		var matchedCFs []domain.CustomFormat
		if len(cfs) > 0 {
			input := customformat.Input{
				SimpleReleaseTitle: parser.SimplifyTitle(mf.SceneName),
				Quality:            mf.Quality,
				Languages:          mf.Languages,
				OriginalLanguage:   movie.OriginalLanguage,
				Year:               movie.Year,
				ReleaseGroup:       mf.ReleaseGroup,
				Edition:            mf.Edition,
				IndexerFlags:       mf.IndexerFlags,
				Size:               mf.Size,
			}
			if m, eerr := cfEval.Calculate(cfs, input); eerr == nil {
				matchedCFs = m
			}
		}

		movieForBuild := movie
		movieForBuild.Path = resolvedMovieDir
		ext := filepath.Ext(resolvedCurrent)
		rawDest := builder.BuildFilePath(movieForBuild, mf, ext, matchedCFs)
		if strings.TrimSpace(rawDest) == "" {
			continue
		}
		if _, derr := importer.EnsureContained(matchedRoot, rawDest); derr != nil {
			return renamed, derr
		}
		if err := os.MkdirAll(filepath.Dir(rawDest), 0o750); err != nil {
			return renamed, fmt.Errorf("create target dir: %w", err)
		}
		resolvedDest, derr := importer.EnsureContained(matchedRoot, rawDest)
		if derr != nil {
			return renamed, derr
		}

		if filepath.Clean(resolvedDest) == filepath.Clean(resolvedCurrent) {
			continue
		}
		if _, serr := os.Lstat(resolvedDest); serr == nil {
			return renamed, fmt.Errorf("%w: %q", importer.ErrDestinationExists, resolvedDest)
		}

		if err := os.Rename(resolvedCurrent, resolvedDest); err != nil {
			return renamed, fmt.Errorf("rename %q -> %q: %w", resolvedCurrent, resolvedDest, err)
		}

		rel, err := filepath.Rel(resolvedMovieDir, resolvedDest)
		if err != nil {
			return renamed, err
		}
		oldRel := mf.RelativePath
		mf.Path = resolvedDest
		mf.RelativePath = filepath.ToSlash(rel)

		now := s.nowFn().UTC()
		err = s.store.WithTx(ctx, func(q *sqlc.Queries) error {
			qualJSON, merr := json.Marshal(mf.Quality)
			if merr != nil {
				return merr
			}
			langJSON, merr := json.Marshal(mf.Languages)
			if merr != nil {
				return merr
			}
			var miNull sql.NullString
			if mf.MediaInfo != nil {
				miBytes, merr := json.Marshal(mf.MediaInfo)
				if merr != nil {
					return merr
				}
				miNull = sql.NullString{String: string(miBytes), Valid: true}
			}

			updatedRow, uerr := q.UpdateMovieFile(ctx, sqlc.UpdateMovieFileParams{
				RelativePath:     mf.RelativePath,
				Path:             mf.Path,
				Size:             mf.Size,
				OriginalFilePath: mf.OriginalFilePath,
				SceneName:        mf.SceneName,
				ReleaseGroup:     mf.ReleaseGroup,
				Edition:          mf.Edition,
				QualityJson:      string(qualJSON),
				LanguagesJson:    string(langJSON),
				IndexerFlags:     int64(mf.IndexerFlags),
				MediaInfoJson:    miNull,
				ID:               mf.ID,
			})
			if uerr != nil {
				return fmt.Errorf("update renamed movie_file %d: %w", mf.ID, uerr)
			}
			umf, convErr := movieFileFromSQLC(updatedRow)
			if convErr != nil {
				return convErr
			}
			mf = umf

			dataBytes, merr := json.Marshal(map[string]string{
				"sourcePath":         resolvedCurrent,
				"sourceRelativePath": oldRel,
				"path":               resolvedDest,
				"relativePath":       mf.RelativePath,
			})
			if merr != nil {
				return merr
			}
			sourceTitle := mf.SceneName
			if strings.TrimSpace(sourceTitle) == "" {
				sourceTitle = filepath.Base(resolvedCurrent)
			}
			_, herr := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
				MovieID:       sql.NullInt64{Int64: movie.ID, Valid: true},
				SourceTitle:   sourceTitle,
				QualityJson:   string(qualJSON),
				LanguagesJson: string(langJSON),
				EventType:     string(domain.HistoryEventRenamed),
				DownloadID:    "",
				DataJson:      string(dataBytes),
				Date:          now.Format(time.RFC3339Nano),
			})
			return herr
		})
		if err != nil {
			_ = os.Rename(resolvedDest, resolvedCurrent)
			return renamed, err
		}

		renamed++
		renamedFiles = append(renamedFiles, mf)
		s.publishEvent(EventMovieFile, EventActionUpdated, mf)
	}

	if renamed > 0 {
		mCopy := movie
		mfCopy := renamedFiles[len(renamedFiles)-1]
		s.dispatchNotification(ctx, notify.Event{
			Type:           notify.EventRename,
			InstanceName:   s.instanceName,
			ApplicationURL: s.applicationURL,
			Movie:          &mCopy,
			MovieFile:      &mfCopy,
			Timestamp:      s.nowFn().UTC(),
		})
	}

	return renamed, nil
}

// RenameMovies renames all files for the specified movie IDs, or all movies when empty.
func (s *Service) RenameMovies(ctx context.Context, movieIDs []int64) (int, error) {
	if len(movieIDs) == 0 {
		rows, err := s.store.ReadQueries().ListMovies(ctx)
		if err != nil {
			return 0, fmt.Errorf("list movies for rename: %w", err)
		}
		movieIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			movieIDs = append(movieIDs, r.ID)
		}
	}

	total := 0
	for _, id := range movieIDs {
		n, err := s.RenameFiles(ctx, id, nil)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// Housekeeping purges expired metadata cache entries, prunes old terminal commands,
// and cleans up leftover *.telecine.tmp files across configured root folders.
func (s *Service) Housekeeping(ctx context.Context) (HousekeepingResult, error) {
	now := s.nowFn().UTC()
	var res HousekeepingResult

	deletedCache, err := s.store.WriteQueries().DeleteExpiredMetadataCache(ctx, now.Format(time.RFC3339))
	if err != nil {
		return res, fmt.Errorf("purge expired metadata cache: %w", err)
	}
	res.ExpiredCacheDeleted = deletedCache

	cutoff := now.Add(-s.commandRetention)
	prunedCmds, err := s.store.WriteQueries().PruneCompletedCommands(ctx, sql.NullString{
		String: cutoff.Format(time.RFC3339Nano),
		Valid:  true,
	})
	if err != nil {
		return res, fmt.Errorf("prune old commands: %w", err)
	}
	res.OldCommandsPruned = prunedCmds

	roots, err := s.loadRootFolders(ctx)
	if err != nil {
		return res, err
	}
	if len(roots) > 0 {
		removed, cerr := importer.CleanupStaleTempFiles(ctx, roots)
		if cerr != nil {
			return res, fmt.Errorf("cleanup stale temp files: %w", cerr)
		}
		res.TempFilesRemoved = removed
	}

	return res, nil
}

type decisionState struct {
	movies      []domain.Movie
	movieByID   map[int64]domain.Movie
	movieFiles  map[int64]domain.MovieFile
	profiles    map[int64]domain.QualityProfile
	definitions map[int]domain.QualityDefinition
	formats     []domain.CustomFormat
	history     []domain.HistoryEvent
	blocklist   []domain.BlocklistItem
	indexers    map[int64]domain.IndexerConfig
	settings    loadedSettings
}

type loadedSettings struct {
	naming            organizer.NamingConfig
	tvNaming          domain.TVNamingConfig
	mediaManagement   decision.MediaManagementConfig
	tvMediaManagement tvMediaManagementSettings
	hardlinkEnabled   bool
	recycleBinPath    string
	delayProfiles     []decision.DelayProfile
	releaseProfiles   []decision.ReleaseProfile
}

func (s *Service) loadDecisionState(ctx context.Context, idxMap map[int64]domain.IndexerConfig) (decisionState, error) {
	movies, movieByID, movieFiles, err := s.loadMovies(ctx)
	if err != nil {
		return decisionState{}, err
	}
	profiles, err := s.loadQualityProfiles(ctx)
	if err != nil {
		return decisionState{}, err
	}
	defs, err := s.loadQualityDefinitions(ctx)
	if err != nil {
		return decisionState{}, err
	}
	cfs, err := s.loadCustomFormats(ctx)
	if err != nil {
		return decisionState{}, err
	}
	history, err := s.loadHistory(ctx)
	if err != nil {
		return decisionState{}, err
	}
	blocklist, err := s.loadBlocklist(ctx)
	if err != nil {
		return decisionState{}, err
	}
	settings, err := s.loadSettings(ctx)
	if err != nil {
		return decisionState{}, err
	}

	return decisionState{
		movies:      movies,
		movieByID:   movieByID,
		movieFiles:  movieFiles,
		profiles:    profiles,
		definitions: defs,
		formats:     cfs,
		history:     history,
		blocklist:   blocklist,
		indexers:    idxMap,
		settings:    settings,
	}, nil
}

func (s *Service) buildEvalContext(st decisionState, isSearch, isUserInvoked bool) decision.EvalContext {
	blocked := make(map[int64]time.Time)
	for id := range st.indexers {
		if isBlocked, until := s.backoff.IsBlocked(id); isBlocked {
			blocked[id] = until
		}
	}

	ctx := decision.DefaultEvalContext()
	ctx.QualityProfiles = st.profiles
	ctx.QualityDefinitions = st.definitions
	ctx.CustomFormats = st.formats
	ctx.FormatEvaluator = customformat.NewEvaluator()
	ctx.Movies = st.movies
	ctx.History = st.history
	ctx.Blocklist = st.blocklist
	ctx.Indexers = st.indexers
	ctx.BlockedIndexers = blocked
	ctx.MediaManagement = st.settings.mediaManagement
	if len(st.settings.delayProfiles) > 0 {
		ctx.DelayProfiles = st.settings.delayProfiles
	}
	if len(st.settings.releaseProfiles) > 0 {
		ctx.ReleaseRestrictions = st.settings.releaseProfiles
	}
	ctx.Now = s.nowFn().UTC()
	ctx.IsSearch = isSearch
	ctx.IsUserInvokedSearch = isUserInvoked
	return ctx
}

func (s *Service) groupReleasesByMovie(releases []domain.ReleaseInfo, evalCtx decision.EvalContext) (map[int64][]domain.ReleaseInfo, error) {
	grouped := make(map[int64][]domain.ReleaseInfo)
	for _, rel := range releases {
		parsed := parser.ParseMovieTitle(rel.Title)
		var parsedVal domain.ParsedMovieInfo
		if parsed != nil {
			parsedVal = *parsed
		} else {
			parsedVal = domain.ParsedMovieInfo{
				ReleaseTitle: rel.Title,
				Quality:      parser.ParseQuality(rel.Title),
				Languages:    parser.ParseLanguages(rel.Title),
			}
		}

		movie, err := matchReleaseToLibraryMovie(parsedVal, rel, evalCtx)
		if err != nil {
			return nil, err
		}
		if movie == nil {
			continue
		}
		grouped[movie.ID] = append(grouped[movie.ID], rel)
	}
	return grouped, nil
}

func (s *Service) buildIndexerClient(cfg domain.IndexerConfig, proxies []domain.IndexerProxyConfig) (indexer.Client, error) {
	if s.hasCustomIndexerFactory {
		return s.indexerFactory(cfg)
	}
	proxy := indexer.ResolveProxy(cfg.Tags, proxies)
	httpClient, err := indexer.NewProxyHTTPClient(proxy, 30*time.Second)
	if err != nil {
		return nil, err
	}
	return indexer.NewClient(cfg, indexer.WithHTTPClient(httpClient), indexer.WithClock(s.nowFn))
}

type importerInputs struct {
	roots       []string
	mappings    []domain.RemotePathMapping
	settings    loadedSettings
	qDefs       map[int]domain.QualityDefinition
	cfs         []domain.CustomFormat
	allowedDirs []string
}

func (s *Service) loadImporterInputs(
	ctx context.Context,
	mappings []domain.RemotePathMapping,
	hasMappings bool,
	settings loadedSettings,
	hasSettings bool,
) (importerInputs, error) {
	roots, err := s.loadRootFolders(ctx)
	if err != nil {
		return importerInputs{}, err
	}
	if !hasMappings {
		mappings, err = s.loadRemotePathMappings(ctx)
		if err != nil {
			return importerInputs{}, err
		}
	}
	if !hasSettings {
		settings, err = s.loadSettings(ctx)
		if err != nil {
			return importerInputs{}, err
		}
	}
	qDefs, err := s.loadQualityDefinitions(ctx)
	if err != nil {
		return importerInputs{}, err
	}
	cfs, err := s.loadCustomFormats(ctx)
	if err != nil {
		return importerInputs{}, err
	}
	return importerInputs{
		roots:       roots,
		mappings:    mappings,
		settings:    settings,
		qDefs:       qDefs,
		cfs:         cfs,
		allowedDirs: s.collectAllowedDirs("", mappings, s.cachedClientOutputRoots(mappings)),
	}, nil
}

func (s *Service) buildImporterWithInputs(inputs importerInputs, mediaType domain.MediaType) *importer.Importer {
	builder := organizer.NewBuilder(inputs.settings.naming, organizer.Options{
		QualityDefinitions: inputs.qDefs,
	})
	cfg := importer.DefaultConfig()
	if mediaType == domain.MediaTypeSeries {
		cfg.HardlinkEnabled = inputs.settings.tvMediaManagement.hardlinkEnabled
		cfg.RecycleBinPath = inputs.settings.tvMediaManagement.recycleBinPath
	} else {
		cfg.HardlinkEnabled = inputs.settings.hardlinkEnabled
		cfg.RecycleBinPath = inputs.settings.recycleBinPath
	}
	cfg.RootFolders = inputs.roots
	cfg.AllowedDownloadDirs = inputs.allowedDirs
	cfg.RemotePathMappings = inputs.mappings
	cfg.NamingConfig = inputs.settings.naming
	cfg.CustomFormats = inputs.cfs
	cfg.Clock = s.nowFn
	if s.readinessAge > 0 {
		cfg.ReadinessAge = s.readinessAge
	}
	if s.sampleMinDuration > 0 {
		cfg.SampleMinDuration = s.sampleMinDuration
	}

	return importer.New(s.store, s.prober, builder, cfg)
}

func (s *Service) buildPollImporters(
	ctx context.Context,
	mappings []domain.RemotePathMapping,
	settings loadedSettings,
) (*importer.Importer, *importer.Importer, error) {
	if s.customImporter != nil {
		return s.customImporter, s.customImporter, nil
	}
	inputs, err := s.loadImporterInputs(ctx, mappings, true, settings, true)
	if err != nil {
		return nil, nil, err
	}
	return s.buildImporterWithInputs(inputs, domain.MediaTypeMovie),
		s.buildImporterWithInputs(inputs, domain.MediaTypeSeries),
		nil
}

func (s *Service) buildImporter(ctx context.Context) (*importer.Importer, error) {
	return s.buildImporterForMediaType(ctx, domain.MediaTypeMovie)
}

func (s *Service) buildTVImporter(ctx context.Context) (*importer.Importer, error) {
	return s.buildImporterForMediaType(ctx, domain.MediaTypeSeries)
}

func (s *Service) buildImporterForMediaType(ctx context.Context, mediaType domain.MediaType) (*importer.Importer, error) {
	if s.customImporter != nil {
		return s.customImporter, nil
	}
	inputs, err := s.loadImporterInputs(ctx, nil, false, loadedSettings{}, false)
	if err != nil {
		return nil, err
	}
	return s.buildImporterWithInputs(inputs, mediaType), nil
}

func (s *Service) selectDownloadClientEntry(ctx context.Context, protocol domain.Protocol, mediaTags []int64) (download.Client, downloadClientEntry, error) {
	entries, err := s.loadDownloadClientEntries(ctx)
	if err != nil {
		return nil, downloadClientEntry{}, err
	}

	var fallbackClient download.Client
	var fallbackEntry downloadClientEntry

	for _, entry := range entries {
		cfg := entry.cfg
		if !cfg.Enabled {
			continue
		}
		client, cerr := s.buildDownloadClient(entry)
		if cerr != nil {
			continue
		}
		if protocol != "" && protocol != domain.ProtocolUnknown && client.Protocol() != protocol {
			continue
		}
		if len(cfg.Tags) > 0 {
			if hasAnyTagOverlap(cfg.Tags, mediaTags) {
				return client, entry, nil
			}
			continue
		}
		if fallbackClient == nil {
			fallbackClient = client
			fallbackEntry = entry
		}
	}

	if fallbackClient != nil {
		return fallbackClient, fallbackEntry, nil
	}
	return nil, downloadClientEntry{}, fmt.Errorf("no enabled download client configured for protocol %q", protocol)
}

func (s *Service) buildDownloadClient(entry downloadClientEntry) (download.Client, error) {
	if !s.hasCustomDownloadClient && (entry.movieCategory != "" || entry.tvCategory != "") {
		return download.NewClient(entry.cfg, download.WithCategories(entry.movieCategory, entry.tvCategory))
	}
	return s.downloadClientFactory(entry.cfg)
}

func (s *Service) removeItemFromClient(ctx context.Context, clientID int64, downloadID string) error {
	row, cerr := s.store.ReadQueries().GetDownloadClient(ctx, clientID)
	if cerr != nil {
		if errors.Is(cerr, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("load download client %d: %w", clientID, cerr)
	}
	entry, uerr := downloadClientEntryFromSQLC(row)
	if uerr != nil {
		return uerr
	}
	client, ferr := s.buildDownloadClient(entry)
	if ferr != nil {
		return fmt.Errorf("build download client %q: %w", entry.cfg.Name, ferr)
	}
	if rerr := client.RemoveItem(ctx, downloadID, true); rerr != nil &&
		!errors.Is(rerr, download.ErrNotFound) &&
		!errors.Is(rerr, download.ErrReadOnly) {
		return fmt.Errorf("remove download %q from %q: %w", downloadID, entry.cfg.Name, rerr)
	}
	return nil
}

func (s *Service) listClientItems(ctx context.Context, client download.Client, entry downloadClientEntry) ([]download.DownloadItem, error) {
	cats := collectClientCategories(client, entry)
	if _, ok := client.(download.CategoryLister); ok && len(cats) > 0 {
		return download.ListForCategories(ctx, client, cats)
	}
	items, err := download.ListForCategories(ctx, client, nil)
	if err != nil {
		return nil, err
	}
	if len(cats) == 0 {
		return items, nil
	}
	filtered := make([]download.DownloadItem, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.Category) == "" {
			filtered = append(filtered, it)
			continue
		}
		for _, c := range cats {
			if strings.EqualFold(strings.TrimSpace(it.Category), c) {
				filtered = append(filtered, it)
				break
			}
		}
	}
	return filtered, nil
}

func collectClientCategories(client download.Client, entry downloadClientEntry) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	add(entry.movieCategory)
	add(entry.tvCategory)
	add(download.CategoryForMedia(client, domain.MediaTypeMovie))
	add(download.CategoryForMedia(client, domain.MediaTypeSeries))
	return out
}

func (s *Service) resolveDownloadMediaType(
	clientID int64,
	item download.DownloadItem,
	entry downloadClientEntry,
	dlRecords []historyRecord,
	movies []domain.Movie,
	tvState tvDecisionState,
) domain.MediaType {
	if existing, ok := s.tracked.GetEntry(clientID, item.DownloadID); ok && existing.mediaType != "" {
		return existing.mediaType
	}
	for _, ev := range dlRecords {
		if ev.SeriesID != nil && *ev.SeriesID > 0 {
			return domain.MediaTypeSeries
		}
		if ev.MovieID != nil && *ev.MovieID > 0 {
			return domain.MediaTypeMovie
		}
	}
	cat := strings.TrimSpace(item.Category)
	if cat != "" && !strings.EqualFold(entry.tvCategory, entry.movieCategory) {
		if entry.tvCategory != "" && strings.EqualFold(cat, entry.tvCategory) {
			return domain.MediaTypeSeries
		}
		if entry.movieCategory != "" && strings.EqualFold(cat, entry.movieCategory) {
			return domain.MediaTypeMovie
		}
	}
	if len(tvState.series) > 0 && matchTitleToSeries(item.Title, tvState.series) != nil {
		return domain.MediaTypeSeries
	}
	if len(movies) > 0 && matchTitleToMovie(item.Title, movies) != nil {
		return domain.MediaTypeMovie
	}
	return domain.MediaTypeMovie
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

func (s *Service) loadMovies(ctx context.Context) ([]domain.Movie, map[int64]domain.Movie, map[int64]domain.MovieFile, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListMovies(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list movies: %w", err)
	}
	altRows, err := q.ListAllMovieAltTitles(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list movie alt titles: %w", err)
	}
	tagRows, err := q.ListAllMovieTags(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list movie tags: %w", err)
	}
	fileRows, err := q.ListMovieFiles(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list movie files: %w", err)
	}

	altsByMovie := make(map[int64][]domain.MovieAltTitle)
	for _, at := range altRows {
		altsByMovie[at.MovieID] = append(altsByMovie[at.MovieID], domain.MovieAltTitle{
			ID:         at.ID,
			MovieID:    at.MovieID,
			SourceType: domain.AltTitleSource(at.SourceType),
			Title:      at.Title,
			CleanTitle: at.CleanTitle,
		})
	}

	tagsByMovie := make(map[int64][]int64)
	for _, mt := range tagRows {
		tagsByMovie[mt.MovieID] = append(tagsByMovie[mt.MovieID], mt.TagID)
	}

	filesByMovie := make(map[int64]domain.MovieFile)
	for _, fr := range fileRows {
		mf, convErr := movieFileFromSQLC(fr)
		if convErr != nil {
			return nil, nil, nil, convErr
		}
		filesByMovie[mf.MovieID] = mf
	}

	movies := make([]domain.Movie, 0, len(rows))
	movieByID := make(map[int64]domain.Movie, len(rows))
	for _, row := range rows {
		m := movieFromSQLC(row)
		if alts := altsByMovie[row.ID]; len(alts) > 0 {
			m.AlternateTitles = alts
		}
		if tags := tagsByMovie[row.ID]; len(tags) > 0 {
			m.Tags = tags
		}
		if mf, ok := filesByMovie[row.ID]; ok {
			fid := mf.ID
			m.MovieFileID = &fid
		}
		movies = append(movies, m)
		movieByID[m.ID] = m
	}

	return movies, movieByID, filesByMovie, nil
}

func (s *Service) loadMoviesForTitleMatching(ctx context.Context) ([]domain.Movie, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListMovies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movies: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	altRows, err := q.ListAllMovieAltTitles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movie alt titles: %w", err)
	}
	altsByMovie := make(map[int64][]domain.MovieAltTitle)
	for _, at := range altRows {
		altsByMovie[at.MovieID] = append(altsByMovie[at.MovieID], domain.MovieAltTitle{
			ID:         at.ID,
			MovieID:    at.MovieID,
			SourceType: domain.AltTitleSource(at.SourceType),
			Title:      at.Title,
			CleanTitle: at.CleanTitle,
		})
	}
	movies := make([]domain.Movie, 0, len(rows))
	for _, row := range rows {
		m := movieFromSQLC(row)
		if alts := altsByMovie[row.ID]; len(alts) > 0 {
			m.AlternateTitles = alts
		}
		movies = append(movies, m)
	}
	return movies, nil
}

func (s *Service) loadQualityProfiles(ctx context.Context) (map[int64]domain.QualityProfile, error) {
	rows, err := s.store.ReadQueries().ListQualityProfiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list quality profiles: %w", err)
	}
	out := make(map[int64]domain.QualityProfile, len(rows))
	for _, r := range rows {
		var items []domain.QualityProfileItem
		if strings.TrimSpace(r.ItemsJson) != "" {
			if err := json.Unmarshal([]byte(r.ItemsJson), &items); err != nil {
				return nil, fmt.Errorf("unmarshal quality profile %d items: %w", r.ID, err)
			}
		}
		var formatItems []domain.ProfileFormatItem
		if strings.TrimSpace(r.FormatItemsJson) != "" {
			if err := json.Unmarshal([]byte(r.FormatItemsJson), &formatItems); err != nil {
				return nil, fmt.Errorf("unmarshal quality profile %d format_items: %w", r.ID, err)
			}
		}
		lang, ok := domain.LanguageByID(int(r.LanguageID))
		if !ok {
			lang = domain.LanguageAny
		}
		out[r.ID] = domain.QualityProfile{
			ID:                    r.ID,
			Name:                  r.Name,
			UpgradeAllowed:        r.UpgradeAllowed != 0,
			Cutoff:                int(r.Cutoff),
			Items:                 items,
			MinFormatScore:        int(r.MinFormatScore),
			CutoffFormatScore:     int(r.CutoffFormatScore),
			MinUpgradeFormatScore: int(r.MinUpgradeFormatScore),
			FormatItems:           formatItems,
			Language:              lang,
		}
	}
	return out, nil
}

func (s *Service) loadQualityDefinitions(ctx context.Context) (map[int]domain.QualityDefinition, error) {
	out := make(map[int]domain.QualityDefinition)
	for _, qd := range domain.DefaultQualityDefinitions() {
		out[qd.Quality.ID] = qd
	}
	rows, err := s.store.ReadQueries().ListQualityDefinitions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list quality definitions: %w", err)
	}
	for _, r := range rows {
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
		out[int(r.QualityID)] = domain.QualityDefinition{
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
	return out, nil
}

func (s *Service) loadCustomFormats(ctx context.Context) ([]domain.CustomFormat, error) {
	return s.loadCustomFormatsByMediaType(ctx, domain.MediaTypeMovie)
}

func (s *Service) loadCustomFormatsByMediaType(ctx context.Context, mediaType domain.MediaType) ([]domain.CustomFormat, error) {
	rows, err := s.store.ReadQueries().ListCustomFormatsByMediaType(ctx, string(mediaType))
	if err != nil {
		return nil, fmt.Errorf("list %s custom formats: %w", mediaType, err)
	}
	out := make([]domain.CustomFormat, 0, len(rows))
	for _, r := range rows {
		var specs []domain.CustomFormatSpecification
		if strings.TrimSpace(r.SpecificationsJson) != "" {
			if err := json.Unmarshal([]byte(r.SpecificationsJson), &specs); err != nil {
				return nil, fmt.Errorf("unmarshal custom format %d specs: %w", r.ID, err)
			}
		}
		out = append(out, domain.CustomFormat{
			ID:                              r.ID,
			Name:                            r.Name,
			IncludeCustomFormatWhenRenaming: r.IncludeCustomFormatWhenRenaming != 0,
			Specifications:                  specs,
		})
	}
	return out, nil
}

func (s *Service) loadIndexers(ctx context.Context) ([]domain.IndexerConfig, map[int64]domain.IndexerConfig, error) {
	rows, err := s.store.ReadQueries().ListIndexers(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list indexers: %w", err)
	}
	list := make([]domain.IndexerConfig, 0, len(rows))
	byID := make(map[int64]domain.IndexerConfig, len(rows))
	for _, r := range rows {
		kind := domain.IndexerKind(r.Kind)
		settings, serr := domain.UnmarshalIndexerSettings(kind, []byte(r.SettingsJson))
		if serr != nil {
			return nil, nil, fmt.Errorf("unmarshal indexer %d settings: %w", r.ID, serr)
		}
		tags, terr := decodeInt64Slice(r.TagsJson)
		if terr != nil {
			return nil, nil, fmt.Errorf("unmarshal indexer %d tags: %w", r.ID, terr)
		}
		cfg := domain.IndexerConfig{
			ID:                      r.ID,
			Kind:                    kind,
			Name:                    r.Name,
			Enabled:                 r.Enabled != 0,
			EnableRSS:               r.EnableRss != 0,
			EnableAutomaticSearch:   r.EnableAutomaticSearch != 0,
			EnableInteractiveSearch: r.EnableInteractiveSearch != 0,
			Priority:                int(r.Priority),
			Tags:                    tags,
			Settings:                settings,
		}
		list = append(list, cfg)
		byID[cfg.ID] = cfg
	}
	return list, byID, nil
}

func (s *Service) loadDownloadClientEntries(ctx context.Context) ([]downloadClientEntry, error) {
	rows, err := s.store.ReadQueries().ListDownloadClients(ctx)
	if err != nil {
		return nil, fmt.Errorf("list download clients: %w", err)
	}
	out := make([]downloadClientEntry, 0, len(rows))
	for _, r := range rows {
		entry, cerr := downloadClientEntryFromSQLC(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, entry)
	}
	return out, nil
}

func downloadClientEntryFromSQLC(r sqlc.DownloadClient) (downloadClientEntry, error) {
	cfg, err := downloadClientConfigFromSQLC(r)
	if err != nil {
		return downloadClientEntry{}, err
	}
	var rawMap map[string]any
	if strings.TrimSpace(r.SettingsJson) != "" {
		_ = json.Unmarshal([]byte(r.SettingsJson), &rawMap)
	}
	movieCat, tvCat := download.ExtractCategories(rawMap)
	return downloadClientEntry{
		cfg:           cfg,
		movieCategory: movieCat,
		tvCategory:    tvCat,
	}, nil
}

func downloadClientConfigFromSQLC(r sqlc.DownloadClient) (domain.DownloadClientConfig, error) {
	kind := domain.DownloadClientKind(r.Kind)
	settings, serr := domain.UnmarshalDownloadClientSettings(kind, []byte(r.SettingsJson))
	if serr != nil {
		return domain.DownloadClientConfig{}, fmt.Errorf("unmarshal download client %d settings: %w", r.ID, serr)
	}
	tags, terr := decodeInt64Slice(r.TagsJson)
	if terr != nil {
		return domain.DownloadClientConfig{}, fmt.Errorf("unmarshal download client %d tags: %w", r.ID, terr)
	}
	return domain.DownloadClientConfig{
		ID:                       r.ID,
		Kind:                     kind,
		Name:                     r.Name,
		Enabled:                  r.Enabled != 0,
		Priority:                 int(r.Priority),
		RemoveCompletedDownloads: r.RemoveCompletedDownloads != 0,
		RemoveFailedDownloads:    r.RemoveFailedDownloads != 0,
		Tags:                     tags,
		Settings:                 settings,
	}, nil
}

type blocklistMetadata struct {
	sourceTitle string
	quality     domain.QualityModel
	languages   []domain.Language
	indexerName string
	infoHash    string
	pubDateNull sql.NullString
}

func buildBlocklistMetadata(
	downloadID, title string,
	protocol domain.Protocol,
	indexerName string,
	trackedQuality *domain.QualityModel,
	dlHistory []domain.HistoryEvent,
) blocklistMetadata {
	sourceTitle := strings.TrimSpace(title)
	quality := parser.ParseQuality(sourceTitle)
	if trackedQuality != nil && trackedQuality.Quality.ID != 0 {
		quality = *trackedQuality
	}
	langs := parser.ParseLanguages(sourceTitle)
	var infoHash string
	var pubDateNull sql.NullString

	if grabbed := latestHistoryEventOfType(dlHistory, domain.HistoryEventGrabbed); grabbed != nil {
		if strings.TrimSpace(grabbed.SourceTitle) != "" {
			sourceTitle = grabbed.SourceTitle
		}
		if grabbed.Quality.Quality.ID != 0 {
			quality = grabbed.Quality
		}
		if len(grabbed.Languages) > 0 {
			langs = grabbed.Languages
		}
		if idx := grabbed.Data["indexer"]; idx != "" {
			indexerName = idx
		}
		if h := grabbed.Data["torrentInfoHash"]; h != "" {
			infoHash = strings.ToUpper(h)
		}
		if pd := strings.TrimSpace(grabbed.Data["publishedDate"]); pd != "" {
			pubDateNull = sql.NullString{String: pd, Valid: true}
		}
	}

	if infoHash == "" && protocol == domain.ProtocolTorrent && isHexHash(downloadID) {
		infoHash = strings.ToUpper(strings.TrimSpace(downloadID))
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}
	if sourceTitle == "" {
		sourceTitle = downloadID
	}

	return blocklistMetadata{
		sourceTitle: sourceTitle,
		quality:     quality,
		languages:   langs,
		indexerName: indexerName,
		infoHash:    infoHash,
		pubDateNull: pubDateNull,
	}
}

// Keep the WHERE expression and ordering aligned with idx_history_normalized_download_id.
const historyRecordsByDownloadIDSQL = `
SELECT id, movie_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date, series_id, episode_id
FROM history
WHERE UPPER(TRIM(download_id, ' ' || char(9) || char(10) || char(13))) = ?
ORDER BY date DESC, id DESC`

func (s *Service) loadHistoryRecordsByDownloadID(ctx context.Context, downloadID string) ([]historyRecord, error) {
	trimmed := strings.TrimSpace(downloadID)
	if trimmed == "" {
		return nil, nil
	}
	rows, err := s.store.ReaderDB().QueryContext(
		ctx,
		historyRecordsByDownloadIDSQL,
		strings.ToUpper(trimmed),
	)
	if err != nil {
		return nil, fmt.Errorf("list history for download %q: %w", trimmed, err)
	}
	defer func() { _ = rows.Close() }()

	var out []historyRecord
	for rows.Next() {
		var r sqlc.History
		if serr := rows.Scan(
			&r.ID,
			&r.MovieID,
			&r.SourceTitle,
			&r.QualityJson,
			&r.LanguagesJson,
			&r.EventType,
			&r.DownloadID,
			&r.DataJson,
			&r.Date,
			&r.SeriesID,
			&r.EpisodeID,
		); serr != nil {
			return nil, fmt.Errorf("scan history for download %q: %w", trimmed, serr)
		}
		ev, cerr := historyRecordFromSQLC(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate history for download %q: %w", trimmed, err)
	}
	return out, nil
}

func (s *Service) loadClientGrabHistoryByDownloadID(ctx context.Context, clientID int64, downloadID string) ([]historyRecord, error) {
	records, err := s.loadHistoryRecordsByDownloadID(ctx, downloadID)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	client, err := s.store.ReadQueries().GetDownloadClient(ctx, clientID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load download client %d for blocklist history: %w", clientID, err)
	}
	name := strings.TrimSpace(client.Name)
	return slices.DeleteFunc(records, func(hr historyRecord) bool {
		if hr.EventType != domain.HistoryEventGrabbed {
			return true
		}
		if id, ok := historyRecordClientID(hr); ok {
			return id != clientID
		}
		return name == "" || !strings.EqualFold(strings.TrimSpace(hr.Data["downloadClient"]), name)
	}), nil
}

func (s *Service) loadNotifications(ctx context.Context) ([]domain.NotificationConfig, error) {
	rows, err := s.store.ReadQueries().ListNotifications(ctx)
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	out := make([]domain.NotificationConfig, 0, len(rows))
	for _, r := range rows {
		kind := domain.NotificationKind(r.Kind)
		settings, serr := domain.UnmarshalNotificationSettings(kind, []byte(r.SettingsJson))
		if serr != nil {
			return nil, fmt.Errorf("unmarshal notification %d settings: %w", r.ID, serr)
		}
		var triggers domain.NotificationTriggers
		if strings.TrimSpace(r.TriggersJson) != "" {
			if terr := json.Unmarshal([]byte(r.TriggersJson), &triggers); terr != nil {
				return nil, fmt.Errorf("unmarshal notification %d triggers: %w", r.ID, terr)
			}
		}
		tags, terr := decodeInt64Slice(r.TagsJson)
		if terr != nil {
			return nil, fmt.Errorf("unmarshal notification %d tags: %w", r.ID, terr)
		}
		out = append(out, domain.NotificationConfig{
			ID:         r.ID,
			Kind:       kind,
			Name:       r.Name,
			Enabled:    r.Enabled != 0,
			MediaScope: domain.MediaType(r.MediaScope),
			Triggers:   triggers,
			Tags:       tags,
			Settings:   settings,
		})
	}
	return out, nil
}

func (s *Service) loadHistoryRecords(ctx context.Context) ([]historyRecord, error) {
	const maxHistoryLoad = 10000
	rows, err := s.store.ReadQueries().ListHistory(ctx, sqlc.ListHistoryParams{
		Limit:  maxHistoryLoad,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("list history: %w", err)
	}
	out := make([]historyRecord, 0, len(rows))
	for _, r := range rows {
		ev, cerr := historyRecordFromSQLC(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, ev)
	}
	return out, nil
}

func (s *Service) loadHistory(ctx context.Context) ([]domain.HistoryEvent, error) {
	recs, err := s.loadHistoryRecords(ctx)
	if err != nil {
		return nil, err
	}
	return unwrapHistoryEvents(recs), nil
}

func unwrapHistoryEvents(recs []historyRecord) []domain.HistoryEvent {
	out := make([]domain.HistoryEvent, len(recs))
	for i := range recs {
		out[i] = recs[i].HistoryEvent
	}
	return out
}

func indexHistoryRecordsByDownloadID(events []historyRecord) map[string][]historyRecord {
	out := make(map[string][]historyRecord)
	for _, ev := range events {
		norm := strings.ToUpper(strings.TrimSpace(ev.DownloadID))
		if norm == "" {
			continue
		}
		out[norm] = append(out[norm], ev)
	}
	return out
}

func historyRecordFromSQLC(r sqlc.History) (historyRecord, error) {
	var mid, sid, eid *int64
	if r.MovieID.Valid {
		v := r.MovieID.Int64
		mid = &v
	}
	if r.SeriesID.Valid {
		v := r.SeriesID.Int64
		sid = &v
	}
	if r.EpisodeID.Valid {
		v := r.EpisodeID.Int64
		eid = &v
	}
	var quality domain.QualityModel
	if strings.TrimSpace(r.QualityJson) != "" {
		if err := json.Unmarshal([]byte(r.QualityJson), &quality); err != nil {
			return historyRecord{}, fmt.Errorf("unmarshal history %d quality: %w", r.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(r.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
			return historyRecord{}, fmt.Errorf("unmarshal history %d languages: %w", r.ID, err)
		}
	}
	var data map[string]string
	if strings.TrimSpace(r.DataJson) != "" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.DataJson), &fields); err != nil {
			return historyRecord{}, fmt.Errorf("unmarshal history %d data: %w", r.ID, err)
		}
		data = make(map[string]string, len(fields))
		for key, raw := range fields {
			var value string
			if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &value) == nil {
				data[key] = value
				continue
			}
			switch key {
			case "episodeIds":
				data[key] = string(raw)
			case "downloadClientId":
				var id int64
				if json.Unmarshal(raw, &id) == nil && id > 0 {
					data[key] = strconv.FormatInt(id, 10)
				}
			}
		}
	}
	dt, _ := parseTimestamp(r.Date)
	return historyRecord{
		HistoryEvent: domain.HistoryEvent{
			ID:          r.ID,
			MovieID:     mid,
			SourceTitle: r.SourceTitle,
			Quality:     quality,
			Languages:   langs,
			EventType:   domain.HistoryEventType(r.EventType),
			DownloadID:  r.DownloadID,
			Data:        data,
			Date:        dt,
		},
		SeriesID:  sid,
		EpisodeID: eid,
	}, nil
}

func (s *Service) loadBlocklist(ctx context.Context) ([]domain.BlocklistItem, error) {
	const maxBlocklistLoad = 10000
	rows, err := s.store.ReadQueries().ListBlocklist(ctx, sqlc.ListBlocklistParams{
		Limit:  maxBlocklistLoad,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("list blocklist: %w", err)
	}
	out := make([]domain.BlocklistItem, 0, len(rows))
	for _, r := range rows {
		var quality domain.QualityModel
		if strings.TrimSpace(r.QualityJson) != "" {
			if err := json.Unmarshal([]byte(r.QualityJson), &quality); err != nil {
				return nil, fmt.Errorf("unmarshal blocklist %d quality: %w", r.ID, err)
			}
		}
		var langs []domain.Language
		if strings.TrimSpace(r.LanguagesJson) != "" {
			if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
				return nil, fmt.Errorf("unmarshal blocklist %d languages: %w", r.ID, err)
			}
		}
		var pubDate *time.Time
		if r.PublishedDate.Valid && strings.TrimSpace(r.PublishedDate.String) != "" {
			if t, perr := parseTimestamp(r.PublishedDate.String); perr == nil {
				pubDate = &t
			}
		}
		dt, _ := parseTimestamp(r.Date)
		out = append(out, domain.BlocklistItem{
			ID:              r.ID,
			MovieID:         r.MovieID,
			SourceTitle:     r.SourceTitle,
			Quality:         quality,
			Languages:       langs,
			Protocol:        domain.Protocol(r.Protocol),
			Indexer:         r.Indexer,
			IndexerFlags:    domain.IndexerFlag(r.IndexerFlags),
			TorrentInfoHash: r.TorrentInfohash,
			Message:         r.Message,
			PublishedDate:   pubDate,
			Date:            dt,
		})
	}
	return out, nil
}

func (s *Service) loadRemotePathMappings(ctx context.Context) ([]domain.RemotePathMapping, error) {
	rows, err := s.store.ReadQueries().ListRemotePathMappings(ctx)
	if err != nil {
		return nil, fmt.Errorf("list remote path mappings: %w", err)
	}
	out := make([]domain.RemotePathMapping, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.RemotePathMapping{
			ID:         r.ID,
			Host:       r.Host,
			RemotePath: r.RemotePath,
			LocalPath:  r.LocalPath,
		})
	}
	return out, nil
}

func (s *Service) loadRootFolders(ctx context.Context) ([]string, error) {
	rows, err := s.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	seen := make(map[string]struct{})
	var roots []string
	add := func(p string) {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return
		}
		cleaned := filepath.Clean(trimmed)
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		roots = append(roots, cleaned)
	}
	for _, r := range rows {
		add(r.Path)
	}
	for _, p := range s.rootFolders {
		add(p)
	}
	return roots, nil
}

func (s *Service) loadSettings(ctx context.Context) (loadedSettings, error) {
	out := loadedSettings{
		naming:          organizer.DefaultNamingConfig(),
		tvNaming:        domain.DefaultTVNamingConfig(),
		mediaManagement: decision.DefaultMediaManagementConfig(),
		hardlinkEnabled: true,
	}

	q := s.store.ReadQueries()
	if row, err := q.GetSetting(ctx, "naming"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &out.naming); uerr != nil {
			return out, fmt.Errorf("unmarshal naming setting: %w", uerr)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get naming setting: %w", err)
	}

	if row, err := q.GetSetting(ctx, "tv_naming"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &out.tvNaming); uerr != nil {
			return out, fmt.Errorf("unmarshal tv_naming setting: %w", uerr)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get tv_naming setting: %w", err)
	}

	if row, err := q.GetSetting(ctx, "mediamanagement"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		stored := mediaManagementStored{
			MediaManagementConfig: out.mediaManagement,
		}
		if uerr := json.Unmarshal([]byte(row.ValueJson), &stored); uerr != nil {
			return out, fmt.Errorf("unmarshal mediamanagement setting: %w", uerr)
		}
		out.mediaManagement = stored.MediaManagementConfig
		if stored.HardlinkEnabled != nil {
			out.hardlinkEnabled = *stored.HardlinkEnabled
		} else if stored.CopyUsingHardlinks != nil {
			out.hardlinkEnabled = *stored.CopyUsingHardlinks
		} else if stored.UseHardlinks != nil {
			out.hardlinkEnabled = *stored.UseHardlinks
		}
		if strings.TrimSpace(stored.RecycleBinPath) != "" {
			out.recycleBinPath = strings.TrimSpace(stored.RecycleBinPath)
		} else if strings.TrimSpace(stored.RecycleBin) != "" {
			out.recycleBinPath = strings.TrimSpace(stored.RecycleBin)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get mediamanagement setting: %w", err)
	}

	out.tvMediaManagement = tvMediaManagementSettings{
		downloadPropersAndRepacks:       decision.ProperDownloadPreferAndUpgrade,
		seasonPackUpgrade:               decision.SeasonPackUpgradeAll,
		seasonPackUpgradeThreshold:      100.0,
		hardlinkEnabled:                 true,
		minimumFreeSpaceWhenImporting:   100,
		enableCompletedDownloadHandling: out.mediaManagement.EnableCompletedDownloadHandling,
	}

	if row, err := q.GetSetting(ctx, "tv_mediamanagement"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		var stored tvMediaManagementStored
		if uerr := json.Unmarshal([]byte(row.ValueJson), &stored); uerr != nil {
			return out, fmt.Errorf("unmarshal tv_mediamanagement setting: %w", uerr)
		}
		if stored.HardlinkEnabled != nil {
			out.tvMediaManagement.hardlinkEnabled = *stored.HardlinkEnabled
		} else if stored.CopyUsingHardlinks != nil {
			out.tvMediaManagement.hardlinkEnabled = *stored.CopyUsingHardlinks
		} else if stored.UseHardlinks != nil {
			out.tvMediaManagement.hardlinkEnabled = *stored.UseHardlinks
		}
		if stored.RecycleBinPath != nil {
			out.tvMediaManagement.recycleBinPath = strings.TrimSpace(*stored.RecycleBinPath)
		} else if stored.RecycleBin != nil {
			out.tvMediaManagement.recycleBinPath = strings.TrimSpace(*stored.RecycleBin)
		}
		if stored.ImportExtraFiles != nil {
			out.tvMediaManagement.importExtraFiles = *stored.ImportExtraFiles
		}
		if out.tvMediaManagement.importExtraFiles {
			extensions := "srt"
			if stored.ExtraFileExtensions != nil {
				extensions = *stored.ExtraFileExtensions
			}
			out.tvMediaManagement.extraFileExtensions = parseExtraFileExtensions(extensions)
		}
		if stored.DownloadPropersAndRepacks != nil && strings.TrimSpace(*stored.DownloadPropersAndRepacks) != "" {
			out.tvMediaManagement.downloadPropersAndRepacks = decision.ProperDownloadType(strings.TrimSpace(*stored.DownloadPropersAndRepacks))
		}
		if stored.SeasonPackUpgrade != nil && strings.TrimSpace(*stored.SeasonPackUpgrade) != "" {
			out.tvMediaManagement.seasonPackUpgrade = parseSeasonPackUpgradeType(*stored.SeasonPackUpgrade)
		}
		if stored.SeasonPackUpgradeThreshold != nil {
			out.tvMediaManagement.seasonPackUpgradeThreshold = *stored.SeasonPackUpgradeThreshold
		}
		if stored.AutoUnmonitorPreviouslyDownloadedEpisodes != nil {
			out.tvMediaManagement.autoUnmonitorPreviouslyDownloadedEps = *stored.AutoUnmonitorPreviouslyDownloadedEpisodes
		}
		if stored.SkipFreeSpaceCheckWhenGrabbing != nil {
			out.tvMediaManagement.skipFreeSpaceCheckWhenGrabbing = *stored.SkipFreeSpaceCheckWhenGrabbing
		}
		if stored.SkipFreeSpaceCheckWhenImporting != nil {
			out.tvMediaManagement.skipFreeSpaceCheckWhenImporting = *stored.SkipFreeSpaceCheckWhenImporting
		}
		if stored.MinimumFreeSpaceWhenImporting != nil {
			out.tvMediaManagement.minimumFreeSpaceWhenImporting = *stored.MinimumFreeSpaceWhenImporting
		}
		if stored.EnableCompletedDownloadHandling != nil {
			out.tvMediaManagement.enableCompletedDownloadHandling = *stored.EnableCompletedDownloadHandling
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get tv_mediamanagement setting: %w", err)
	}

	if row, err := q.GetSetting(ctx, "delay_profiles"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &out.delayProfiles); uerr != nil {
			return out, fmt.Errorf("unmarshal delay_profiles setting: %w", uerr)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get delay_profiles setting: %w", err)
	}

	if row, err := q.GetSetting(ctx, "release_profiles"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &out.releaseProfiles); uerr != nil {
			return out, fmt.Errorf("unmarshal release_profiles setting: %w", uerr)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get release_profiles setting: %w", err)
	}

	return out, nil
}

func parseExtraFileExtensions(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
	})
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		norm := strings.ToLower(strings.TrimSpace(p))
		if norm == "" {
			continue
		}
		if !strings.HasPrefix(norm, ".") {
			norm = "." + norm
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

func parseSeasonPackUpgradeType(raw string) decision.SeasonPackUpgradeType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "any":
		return decision.SeasonPackUpgradeAny
	case "threshold":
		return decision.SeasonPackUpgradeThreshold
	default:
		return decision.SeasonPackUpgradeAll
	}
}

func (s *Service) checkCompletedMovieUpgrade(
	ctx context.Context,
	movie domain.Movie,
	existingFile domain.MovieFile,
	sourceTitle string,
	trackedQuality *domain.QualityModel,
	mm decision.MediaManagementConfig,
) decision.UpgradeRejectReason {
	profiles, err := s.loadQualityProfiles(ctx)
	if err != nil {
		return decision.UpgradeRejectNone
	}
	profile, ok := profiles[movie.QualityProfileID]
	if !ok {
		return decision.UpgradeRejectNone
	}
	cfs, _ := s.loadCustomFormats(ctx)

	candQuality := parser.ParseQuality(sourceTitle)
	if candQuality.Quality.ID == 0 && trackedQuality != nil {
		candQuality = *trackedQuality
	}
	if candQuality.Quality.ID == 0 {
		return decision.UpgradeRejectNone
	}
	if !profileAllowsQuality(profile, candQuality.Quality.ID) {
		return decision.UpgradeRejectBetterQuality
	}

	var existingCFs, candCFs []domain.CustomFormat
	if len(cfs) > 0 {
		existingInput := customformat.NewInputFromMovieFile(movie, existingFile)
		if m, cerr := customformat.Calculate(cfs, existingInput); cerr == nil {
			existingCFs = m
		}
		parsed := parser.ParseMovieTitle(sourceTitle)
		var parsedVal domain.ParsedMovieInfo
		if parsed != nil {
			parsedVal = *parsed
		}
		parsedVal.Quality = candQuality
		candInput := customformat.NewInputFromRelease(movie, parsedVal, domain.ReleaseInfo{Title: sourceTitle})
		if m, cerr := customformat.Calculate(cfs, candInput); cerr == nil {
			candCFs = m
		}
	}

	return decision.IsUpgradable(profile, existingFile.Quality, existingCFs, candQuality, candCFs, mm.DownloadPropersAndRepacks)
}

func profileAllowsQuality(profile domain.QualityProfile, qualityID int) bool {
	for _, item := range profile.Items {
		if item.Quality != nil && item.Quality.ID == qualityID {
			return item.Allowed
		}
		for _, sub := range item.Items {
			if sub.Quality != nil && sub.Quality.ID == qualityID {
				return item.Allowed
			}
		}
	}
	return false
}

func (s *Service) discoverClientOutputRoots(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig) []string {
	if client == nil {
		return nil
	}
	sigBytes, _ := json.Marshal(cfg.Settings)
	sig := string(cfg.Kind) + "|" + downloadClientHost(cfg) + "|" + string(sigBytes)
	now := s.nowFn().UTC()

	s.clientRootsMu.Lock()
	if cached, ok := s.clientRoots[cfg.ID]; ok && cached.signature == sig && now.Before(cached.expiresAt) {
		out := append([]string(nil), cached.roots...)
		s.clientRootsMu.Unlock()
		return out
	}
	s.clientRootsMu.Unlock()

	info, err := client.Test(ctx)
	if err != nil || info == nil {
		return nil
	}
	roots := make([]string, 0, len(info.OutputRoots))
	for _, r := range info.OutputRoots {
		if trimmed := strings.TrimSpace(r); trimmed != "" {
			roots = append(roots, trimmed)
		}
	}

	s.clientRootsMu.Lock()
	s.clientRoots[cfg.ID] = cachedClientRoots{
		signature: sig,
		host:      downloadClientHost(cfg),
		roots:     append([]string(nil), roots...),
		expiresAt: now.Add(clientOutputRootsCacheTTL),
	}
	s.clientRootsMu.Unlock()
	return roots
}

func (s *Service) cachedClientOutputRoots(mappings []domain.RemotePathMapping) []string {
	now := s.nowFn().UTC()
	s.clientRootsMu.Lock()
	defer s.clientRootsMu.Unlock()
	var out []string
	for _, cached := range s.clientRoots {
		if now.Before(cached.expiresAt) {
			for _, root := range cached.roots {
				out = append(out, importer.ApplyRemotePathMappings(cached.host, root, mappings))
			}
		}
	}
	return out
}

func (s *Service) allDiscoveredClientRoots(ctx context.Context, mappings []domain.RemotePathMapping) []string {
	entries, err := s.loadDownloadClientEntries(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.cfg.Enabled {
			continue
		}
		host := downloadClientHost(entry.cfg)
		out = append(out, downloadClientLocalRoots(entry.cfg)...)
		client, cerr := s.buildDownloadClient(entry)
		if cerr != nil {
			continue
		}
		for _, root := range s.discoverClientOutputRoots(ctx, client, entry.cfg) {
			out = append(out, importer.ApplyRemotePathMappings(host, root, mappings))
		}
	}
	return out
}

func (s *Service) collectAllowedDirs(host string, mappings []domain.RemotePathMapping, extra []string) []string {
	seen := make(map[string]struct{})
	var dirs []string
	add := func(p string) {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return
		}
		cleaned := filepath.Clean(trimmed)
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		dirs = append(dirs, cleaned)
	}
	for _, d := range s.allowedDownloadDirs {
		add(d)
	}
	for _, d := range extra {
		add(d)
	}
	for _, m := range mappings {
		if host == "" || strings.EqualFold(strings.TrimSpace(m.Host), strings.TrimSpace(host)) {
			add(m.LocalPath)
		}
	}
	return dirs
}

func matchReleaseToLibraryMovie(parsed domain.ParsedMovieInfo, release domain.ReleaseInfo, ctx decision.EvalContext) (*domain.Movie, error) {
	candidates := ctx.Movies
	if len(candidates) == 0 && ctx.Movie != nil {
		candidates = []domain.Movie{*ctx.Movie}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	tmdbID := release.TMDBID
	if tmdbID == 0 {
		tmdbID = parsed.TMDBID
	}
	imdbID := parser.NormalizeImdbID(release.IMDbID)
	if imdbID == "" {
		imdbID = parser.NormalizeImdbID(parsed.IMDbID)
	}

	for i := range candidates {
		m := candidates[i]
		if tmdbID > 0 && m.TMDBID == tmdbID {
			return &m, nil
		}
		if imdbID != "" && m.IMDbID != "" && strings.EqualFold(imdbID, parser.NormalizeImdbID(m.IMDbID)) {
			return &m, nil
		}
	}

	for i := range candidates {
		m := candidates[i]
		if movieMatchesTitleAndYear(m, parsed) {
			return &m, nil
		}
	}
	return nil, nil
}

func matchTitleToMovie(title string, movies []domain.Movie) *domain.Movie {
	if strings.TrimSpace(title) == "" || len(movies) == 0 {
		return nil
	}
	parsed := parser.ParseMovieTitle(title)
	if parsed == nil {
		return nil
	}
	m, _ := matchReleaseToLibraryMovie(*parsed, domain.ReleaseInfo{Title: title}, decision.EvalContext{Movies: movies})
	return m
}

func movieMatchesTitleAndYear(m domain.Movie, parsed domain.ParsedMovieInfo) bool {
	if parsed.Year > 0 && m.Year > 0 {
		diff := parsed.Year - m.Year
		secMatch := m.SecondaryYear != nil && absInt(parsed.Year-*m.SecondaryYear) <= 1
		if (diff < -1 || diff > 1) && !secMatch {
			return false
		}
	}

	targets := make([]string, 0, 3+len(m.AlternateTitles)*2)
	addTarget := func(t string) {
		norm := parser.NormalizeTitle(t)
		if norm != "" {
			targets = append(targets, norm)
		}
	}
	addTarget(m.Title)
	addTarget(m.OriginalTitle)
	addTarget(m.CleanTitle)
	for _, at := range m.AlternateTitles {
		addTarget(at.Title)
		addTarget(at.CleanTitle)
	}

	for _, pt := range parsed.MovieTitles {
		norm := parser.NormalizeTitle(pt)
		if norm == "" {
			continue
		}
		if slices.Contains(targets, norm) {
			return true
		}
	}
	return false
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func buildProxyTagSet(proxies []domain.IndexerProxyConfig) map[int64]struct{} {
	if len(proxies) == 0 {
		return nil
	}
	out := make(map[int64]struct{})
	for _, p := range proxies {
		for _, tid := range p.Tags {
			out[tid] = struct{}{}
		}
	}
	return out
}

func indexerMatchesMediaTags(indexerTags, mediaTags []int64, proxyTags map[int64]struct{}) bool {
	if len(indexerTags) == 0 {
		return true
	}
	var restrict []int64
	for _, tid := range indexerTags {
		if _, isProxy := proxyTags[tid]; isProxy {
			continue
		}
		restrict = append(restrict, tid)
	}
	if len(restrict) == 0 {
		return true
	}
	return hasAnyTagOverlap(restrict, mediaTags)
}

func hasAnyTagOverlap(a, b []int64) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func extractReleaseInfoHash(release domain.ReleaseInfo, payload *indexer.DownloadedPayload) string {
	if payload != nil {
		if payload.Torrent != nil && payload.Torrent.InfoHash != "" {
			return strings.ToUpper(payload.Torrent.InfoHash)
		}
		if payload.Magnet != nil && payload.Magnet.InfoHash != "" {
			return strings.ToUpper(payload.Magnet.InfoHash)
		}
	}
	if strings.TrimSpace(release.InfoHash) != "" {
		return strings.ToUpper(strings.TrimSpace(release.InfoHash))
	}
	if strings.TrimSpace(release.MagnetURL) != "" {
		if mag, err := indexer.ParseMagnet(release.MagnetURL); err == nil && mag.InfoHash != "" {
			return strings.ToUpper(mag.InfoHash)
		}
	}
	return ""
}

func isHexHash(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) != 40 && len(trimmed) != 64 {
		return false
	}
	for _, r := range trimmed {
		isDigit := r >= '0' && r <= '9'
		isHexLower := r >= 'a' && r <= 'f'
		isHexUpper := r >= 'A' && r <= 'F'
		if !isDigit && !isHexLower && !isHexUpper {
			return false
		}
	}
	return true
}

func downloadClientHost(cfg domain.DownloadClientConfig) string {
	switch s := cfg.Settings.(type) {
	case domain.QBittorrentSettings:
		return s.Host
	case domain.TransmissionSettings:
		return s.Host
	case domain.SABnzbdSettings:
		return s.Host
	case domain.NZBGetSettings:
		return s.Host
	default:
		return cfg.Name
	}
}

func downloadClientLocalRoots(cfg domain.DownloadClientConfig) []string {
	switch s := cfg.Settings.(type) {
	case domain.BlackholeSettings:
		if strings.TrimSpace(s.WatchFolder) != "" {
			return []string{s.WatchFolder}
		}
	case domain.TransmissionSettings:
		if strings.TrimSpace(s.Directory) != "" {
			return []string{s.Directory}
		}
	}
	return nil
}

func hasHistoryEventType(events []domain.HistoryEvent, eventType domain.HistoryEventType) bool {
	for _, ev := range events {
		if ev.EventType == eventType {
			return true
		}
	}
	return false
}

func latestHistoryEventOfType(events []domain.HistoryEvent, eventType domain.HistoryEventType) *domain.HistoryEvent {
	var latest *domain.HistoryEvent
	for i := range events {
		if events[i].EventType != eventType {
			continue
		}
		if latest == nil || events[i].Date.After(latest.Date) {
			latest = &events[i]
		}
	}
	return latest
}

func decodeInt64Slice(raw string) ([]int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var out []int64
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func movieFromSQLC(row sqlc.Movie) domain.Movie {
	var col *domain.Collection
	if row.CollectionTmdbID.Valid {
		col = &domain.Collection{
			TMDBID: int(row.CollectionTmdbID.Int64),
			Title:  row.CollectionTitle,
		}
	}
	origLang, ok := domain.LanguageByID(int(row.OriginalLanguageID))
	if !ok {
		origLang = domain.LanguageUnknown
	}
	var secYear *int
	if row.SecondaryYear.Valid {
		v := int(row.SecondaryYear.Int64)
		secYear = &v
	}
	var inCinemas, phys, dig, lastSync, lastSearch *time.Time
	if row.InCinemas.Valid {
		if t, err := parseTimestamp(row.InCinemas.String); err == nil {
			inCinemas = &t
		}
	}
	if row.PhysicalRelease.Valid {
		if t, err := parseTimestamp(row.PhysicalRelease.String); err == nil {
			phys = &t
		}
	}
	if row.DigitalRelease.Valid {
		if t, err := parseTimestamp(row.DigitalRelease.String); err == nil {
			dig = &t
		}
	}
	if row.LastInfoSync.Valid {
		if t, err := parseTimestamp(row.LastInfoSync.String); err == nil {
			lastSync = &t
		}
	}
	if row.LastSearchTime.Valid {
		if t, err := parseTimestamp(row.LastSearchTime.String); err == nil {
			lastSearch = &t
		}
	}
	addedAt, _ := parseTimestamp(row.AddedAt)

	return domain.Movie{
		ID:                  row.ID,
		TMDBID:              int(row.TmdbID),
		IMDbID:              row.ImdbID,
		Title:               row.Title,
		OriginalTitle:       row.OriginalTitle,
		SortTitle:           row.SortTitle,
		CleanTitle:          row.CleanTitle,
		Year:                int(row.Year),
		SecondaryYear:       secYear,
		Overview:            row.Overview,
		Runtime:             int(row.Runtime),
		Status:              domain.MovieStatus(row.Status),
		MinimumAvailability: domain.MovieStatus(row.MinimumAvailability),
		Monitored:           row.Monitored != 0,
		Path:                row.Path,
		RootFolderPath:      row.RootFolderPath,
		QualityProfileID:    row.QualityProfileID,
		Collection:          col,
		OriginalLanguage:    origLang,
		Certification:       row.Certification,
		InCinemas:           inCinemas,
		PhysicalRelease:     phys,
		DigitalRelease:      dig,
		AddedAt:             addedAt,
		LastInfoSync:        lastSync,
		LastSearchTime:      lastSearch,
	}
}

func movieFileFromSQLC(row sqlc.MovieFile) (domain.MovieFile, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		if err := json.Unmarshal([]byte(row.QualityJson), &quality); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal quality JSON for movie_file %d: %w", row.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(row.LanguagesJson), &langs); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal languages JSON for movie_file %d: %w", row.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if row.MediaInfoJson.Valid && strings.TrimSpace(row.MediaInfoJson.String) != "" {
		var decoded domain.MediaInfo
		if err := json.Unmarshal([]byte(row.MediaInfoJson.String), &decoded); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal media_info JSON for movie_file %d: %w", row.ID, err)
		}
		mi = &decoded
	}
	addedAt, _ := parseTimestamp(row.DateAdded)
	return domain.MovieFile{
		ID:               row.ID,
		MovieID:          row.MovieID,
		RelativePath:     row.RelativePath,
		Path:             row.Path,
		Size:             row.Size,
		DateAdded:        addedAt,
		OriginalFilePath: row.OriginalFilePath,
		SceneName:        row.SceneName,
		ReleaseGroup:     row.ReleaseGroup,
		Edition:          row.Edition,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(row.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}
