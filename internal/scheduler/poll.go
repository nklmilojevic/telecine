package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// clientPoll is what one client's turn of the full poll knows.
type clientPoll struct {
	client      download.Client
	cfg         domain.DownloadClientConfig
	clientHost  string
	allowedDirs []string
	res         *DownloadPollResult
}

// DownloadPollResult summarizes one RefreshMonitoredDownloads cycle.
type DownloadPollResult struct {
	Polled   int `json:"polled"`
	Imported int `json:"imported"`
	Blocked  int `json:"blocked"`
	Failed   int `json:"failed"`
	Retried  int `json:"retried"`
}

type cachedClientRoots struct {
	signature string
	host      string
	roots     []string
	expiresAt time.Time
}

const clientOutputRootsCacheTTL = 10 * time.Minute

// HasActiveDownloads reports whether any movie or TV download is still on
// its way to the library.
func (s *Service) HasActiveDownloads() bool {
	return s.hasLiveWork(s.bgCtx)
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

	movieA := &movieAdapter{s: s, lazy: true}
	tvA := newLazyTVAdapter(s)

	var (
		queueChanged   bool
		tvQueueChanged bool
	)

	enabledClients := 0
	for _, entry := range clients {
		if entry.cfg.Enabled {
			enabledClients++
		}
	}
	for _, entry := range clients {
		if ctx.Err() != nil {
			break
		}
		clientCfg := entry.cfg
		if !clientCfg.Enabled {
			continue
		}
		remainingClients := enabledClients
		enabledClients--
		client, cerr := s.buildDownloadClient(entry)
		if cerr != nil {
			continue
		}
		clientCtx, cancel := ctx, func() {}
		if deadline, ok := ctx.Deadline(); ok && remainingClients > 1 {
			clientCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(remainingClients))
		}
		items, gerr := s.listClientItems(clientCtx, client, entry)
		cancel()
		if gerr != nil {
			continue
		}

		seenJobs := make(map[int64]bool, len(items))
		jobsUncertain := false
		for _, item := range items {
			now := s.nowFn().UTC()
			// track follows one item: its job, created if nothing tracks it.
			track := func(a mediaAdapter, known sqlc.DownloadJob) {
				job, changed, err := s.trackJob(ctx, clientCfg, a, known, item, now)
				if err != nil {
					jobsUncertain = true
					return
				}
				seenJobs[job.ID] = true
				if a.mediaType() == domain.MediaTypeSeries {
					tvQueueChanged = tvQueueChanged || changed
				} else {
					queueChanged = queueChanged || changed
				}
			}
			job, ok, err := s.jobOf(ctx, clientCfg, item)
			if err != nil {
				jobsUncertain = true
				continue
			}
			if ok {
				track(adapterFor(domain.MediaType(job.MediaType), movieA, tvA), job)
				continue
			}
			if mt, ok := categoryMediaType(item, entry); ok {
				// The category selects the adapter without a TV title lookup.
				track(adapterFor(mt, movieA, tvA), sqlc.DownloadJob{})
				continue
			}
			if serr := tvA.ensureSeries(ctx); serr != nil {
				jobsUncertain = true
				continue
			}
			track(adapterFor(untrackedMediaType(item, entry, tvA.state.series), movieA, tvA), sqlc.DownloadJob{})
		}

		if !jobsUncertain {
			if vanished, _ := s.vanishJobs(ctx, clientCfg.ID, seenJobs, s.nowFn().UTC()); vanished {
				queueChanged, tvQueueChanged = true, true
			}
		}
	}

	if queueChanged {
		s.publishMovieQueue(ctx, EventActionSync)
	}
	if tvQueueChanged {
		s.publishTVQueue(ctx, EventActionSync)
	}
}

// RefreshMonitoredDownloads polls all enabled download clients, reconciles items against
// TrackedDownload and SQLite history, imports completed downloads, and handles failures
// by blocklisting and triggering an automatic retry search.
func (s *Service) RefreshMonitoredDownloads(ctx context.Context) (DownloadPollResult, error) {
	return s.pollDownloadClients(ctx, 0)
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
	tvState, err := s.loadTVLibraryState(ctx)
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
	imp, tvImp, err := s.buildPollImporters(ctx, mappings, settings, tvState.formats)
	if err != nil {
		return DownloadPollResult{}, err
	}

	movieA := &movieAdapter{s: s, imp: imp, settings: settings, movies: movies, movieByID: movieByID, movieFiles: movieFiles}
	tvA := &tvAdapter{s: s, imp: tvImp, settings: settings, state: &tvState}

	var (
		res            DownloadPollResult
		queueChanged   bool
		tvQueueChanged bool
		pollErrors     []error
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
		seenJobs := make(map[int64]bool, len(items))
		jobsUncertain := false
		p := &clientPoll{client: client, cfg: clientCfg, clientHost: clientHost, allowedDirs: allowedDirs, res: &res}
		// pollItem tracks an item and does what its job needs.
		pollItem := func(a mediaAdapter, known sqlc.DownloadJob, item download.DownloadItem, now time.Time) {
			job, changed, err := s.trackJob(ctx, clientCfg, a, known, item, now)
			if err != nil {
				jobsUncertain = true
				pollErrors = append(pollErrors, err)
				return
			}
			seenJobs[job.ID] = true
			if err := s.pollJob(ctx, p, a, job, item, now); err != nil {
				pollErrors = append(pollErrors, err)
			}
			if after, err := s.store.ReadQueries().GetDownloadJob(ctx, job.ID); err == nil && !reflect.DeepEqual(after, job) {
				changed = true
			}
			if a.mediaType() == domain.MediaTypeSeries {
				tvQueueChanged = tvQueueChanged || changed
			} else {
				queueChanged = queueChanged || changed
			}
		}

		for _, item := range items {
			res.Polled++
			now := s.nowFn().UTC()
			job, ok, err := s.jobOf(ctx, clientCfg, item)
			if err != nil {
				jobsUncertain = true
				pollErrors = append(pollErrors, err)
				continue
			}
			if ok {
				pollItem(adapterFor(domain.MediaType(job.MediaType), movieA, tvA), job, item, now)
				continue
			}
			pollItem(adapterFor(untrackedMediaType(item, entry, tvA.state.series), movieA, tvA), sqlc.DownloadJob{}, item, now)
		}

		if !jobsUncertain {
			if vanished, verr := s.vanishJobs(ctx, clientCfg.ID, seenJobs, s.nowFn().UTC()); verr != nil {
				pollErrors = append(pollErrors, verr)
			} else if vanished {
				queueChanged, tvQueueChanged = true, true
			}
		}
	}

	if queueChanged {
		s.publishMovieQueue(ctx, EventActionSync)
	}
	if tvQueueChanged {
		s.publishTVQueue(ctx, EventActionSync)
	}

	pollLocked = false
	<-s.pollGate

	// The retries search and grab: they run once the gate is released.
	for _, a := range []mediaAdapter{movieA, tvA} {
		retried, rerrs := a.retry(ctx)
		res.Retried += retried
		pollErrors = append(pollErrors, rerrs...)
	}

	return res, errors.Join(append(pollErrors, ctx.Err())...)
}

type importerInputs struct {
	// movieRoots are the movie root folders. The TV importer is given
	// every root, allRoots, and counts each as a series root
	// (importer.effectiveSeriesRootFolders), as before movie roots were
	// told apart.
	movieRoots  []string
	allRoots    []string
	mappings    []domain.RemotePathMapping
	settings    loadedSettings
	qDefs       map[int]domain.QualityDefinition
	cfs         map[domain.MediaType][]domain.CustomFormat
	allowedDirs []string
}

// loadImporterInputs loads what importers of mediaTypes need: the custom
// formats of those media only, so a movie format that cannot be read does
// not stop a TV import or rename.
func (s *Service) loadImporterInputs(
	ctx context.Context,
	mappings []domain.RemotePathMapping,
	hasMappings bool,
	settings loadedSettings,
	hasSettings bool,
	mediaTypes ...domain.MediaType,
) (importerInputs, error) {
	allRoots, movieRoots, _, err := s.loadRootFolderLists(ctx)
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
	cfs := make(map[domain.MediaType][]domain.CustomFormat, len(mediaTypes))
	for _, mt := range mediaTypes {
		if cfs[mt], err = s.loadCustomFormatsByMediaType(ctx, mt); err != nil {
			return importerInputs{}, err
		}
	}
	return importerInputs{
		movieRoots:  movieRoots,
		allRoots:    allRoots,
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
		cfg.RootFolders = inputs.allRoots
	} else {
		cfg.HardlinkEnabled = inputs.settings.hardlinkEnabled
		cfg.RecycleBinPath = inputs.settings.recycleBinPath
		cfg.RootFolders = inputs.movieRoots
	}
	cfg.AllowedDownloadDirs = inputs.allowedDirs
	cfg.RemotePathMappings = inputs.mappings
	cfg.NamingConfig = inputs.settings.naming
	cfg.CustomFormats = inputs.cfs[mediaType]
	cfg.Clock = s.nowFn
	if s.readinessAge > 0 {
		cfg.ReadinessAge = s.readinessAge
	}
	if s.sampleMinDuration > 0 {
		cfg.SampleMinDuration = s.sampleMinDuration
	}

	return importer.New(s.store, s.prober, builder, cfg)
}

// buildPollImporters builds the poll's movie and TV importers. The series
// custom formats are the ones the poll's TV state already loaded; only the
// movie ones are read here.
func (s *Service) buildPollImporters(
	ctx context.Context,
	mappings []domain.RemotePathMapping,
	settings loadedSettings,
	seriesFormats []domain.CustomFormat,
) (*importer.Importer, *importer.Importer, error) {
	if s.customImporter != nil {
		return s.customImporter, s.customImporter, nil
	}
	inputs, err := s.loadImporterInputs(ctx, mappings, true, settings, true, domain.MediaTypeMovie)
	if err != nil {
		return nil, nil, err
	}
	inputs.cfs[domain.MediaTypeSeries] = seriesFormats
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
	inputs, err := s.loadImporterInputs(ctx, nil, false, loadedSettings{}, false, mediaType)
	if err != nil {
		return nil, err
	}
	return s.buildImporterWithInputs(inputs, mediaType), nil
}

func (s *Service) buildDownloadClient(entry downloadClientEntry) (download.Client, error) {
	if !s.hasCustomDownloadClient && (entry.movieCategory != "" || entry.tvCategory != "") {
		return download.NewClient(entry.cfg, download.WithCategories(entry.movieCategory, entry.tvCategory))
	}
	return s.downloadClientFactory(entry.cfg)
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

// categoryMediaType places an item by the client's category, when the
// client's categories tell movies from TV.
func categoryMediaType(item download.DownloadItem, entry downloadClientEntry) (domain.MediaType, bool) {
	cat := strings.TrimSpace(item.Category)
	if cat == "" || strings.EqualFold(entry.tvCategory, entry.movieCategory) {
		return "", false
	}
	if entry.tvCategory != "" && strings.EqualFold(cat, entry.tvCategory) {
		return domain.MediaTypeSeries, true
	}
	if entry.movieCategory != "" && strings.EqualFold(cat, entry.movieCategory) {
		return domain.MediaTypeMovie, true
	}
	return "", false
}

// untrackedMediaType places an item no job tracks: by the client's
// category when it tells movies from TV, else by whether its title names a
// series in the library.
func untrackedMediaType(item download.DownloadItem, entry downloadClientEntry, series []domain.Series) domain.MediaType {
	if mt, ok := categoryMediaType(item, entry); ok {
		return mt
	}
	if len(series) > 0 && len(matchTitleToSeriesCandidates(item.Title, series)) > 0 {
		return domain.MediaTypeSeries
	}
	return domain.MediaTypeMovie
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
