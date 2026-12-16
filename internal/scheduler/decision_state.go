package scheduler

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
)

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
	history, err := s.loadHistory(ctx) //nolint:forbidigo // the decision engine weighs past grabs and failures (design decision 10)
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

type tvDecisionState struct {
	series               []domain.Series
	seriesByID           map[int64]domain.Series
	seriesByTVDBID       map[int]domain.Series
	episodesBySeries     map[int64][]domain.Episode
	episodesByID         map[int64]domain.Episode
	episodeFilesByID     map[int64]domain.EpisodeFile
	episodeFilesBySeries map[int64][]domain.EpisodeFile
	episodesByFileID     map[int64][]domain.Episode
	profiles             map[int64]domain.QualityProfile
	definitions          map[int]domain.QualityDefinition
	formats              []domain.CustomFormat
	history              []decision.EpisodeHistoryRecord
	blocklist            []domain.BlocklistItem
	indexers             map[int64]domain.IndexerConfig
	proxies              []domain.IndexerProxyConfig
	settings             loadedSettings
	staleSeries          map[int64]bool
}

func (s *Service) loadTVDecisionState(ctx context.Context, idxMap map[int64]domain.IndexerConfig, proxies []domain.IndexerProxyConfig) (tvDecisionState, error) {
	st, err := s.loadTVLibraryState(ctx)
	if err != nil {
		return tvDecisionState{}, err
	}
	histRecords, err := s.loadHistoryRecords(ctx) //nolint:forbidigo // the decision engine weighs past grabs and failures (design decision 10)
	if err != nil {
		return tvDecisionState{}, err
	}
	for _, hr := range histRecords {
		if hr.SeriesID == nil || *hr.SeriesID <= 0 {
			continue
		}
		var epID int64
		if hr.EpisodeID != nil {
			epID = *hr.EpisodeID
		}
		st.history = append(st.history, decision.EpisodeHistoryRecord{
			ID:          hr.ID,
			SeriesID:    *hr.SeriesID,
			EpisodeID:   epID,
			SourceTitle: hr.SourceTitle,
			Quality:     hr.Quality,
			Languages:   hr.Languages,
			EventType:   hr.EventType,
			DownloadID:  hr.DownloadID,
			Date:        hr.Date,
		})
	}
	if st.blocklist, err = s.loadSeriesBlocklist(ctx); err != nil {
		return tvDecisionState{}, err
	}
	st.indexers, st.proxies = idxMap, proxies
	return st, nil
}

// loadTVLibraryState is the TV state the download poll imports against:
// the library, profiles, formats and settings, without the history and
// blocklist only release decisions weigh.
func (s *Service) loadTVLibraryState(ctx context.Context) (tvDecisionState, error) {
	seriesByID, seriesList, err := s.loadAllSeries(ctx)
	if err != nil {
		return tvDecisionState{}, err
	}
	seriesByTVDBID := make(map[int]domain.Series, len(seriesList))
	for _, ser := range seriesList {
		if ser.TVDBID > 0 {
			seriesByTVDBID[ser.TVDBID] = ser
		}
	}

	q := s.store.ReadQueries()
	episodesBySeries := make(map[int64][]domain.Episode, len(seriesList))
	episodesByID := make(map[int64]domain.Episode)
	episodeFilesByID := make(map[int64]domain.EpisodeFile)
	episodeFilesBySeries := make(map[int64][]domain.EpisodeFile, len(seriesList))
	episodesByFileID := make(map[int64][]domain.Episode)

	for _, ser := range seriesList {
		epRows, eerr := q.ListEpisodesBySeries(ctx, ser.ID)
		if eerr != nil {
			return tvDecisionState{}, fmt.Errorf("list episodes for series %d: %w", ser.ID, eerr)
		}
		eps := make([]domain.Episode, 0, len(epRows))
		for _, er := range epRows {
			ep := episodeFromSQLC(er)
			eps = append(eps, ep)
			episodesByID[ep.ID] = ep
			if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
				episodesByFileID[*ep.EpisodeFileID] = append(episodesByFileID[*ep.EpisodeFileID], ep)
			}
		}
		episodesBySeries[ser.ID] = eps

		efRows, ferr := q.ListEpisodeFilesBySeries(ctx, ser.ID)
		if ferr != nil {
			return tvDecisionState{}, fmt.Errorf("list episode files for series %d: %w", ser.ID, ferr)
		}
		efs := make([]domain.EpisodeFile, 0, len(efRows))
		for _, efr := range efRows {
			ef, convErr := episodeFileFromSQLC(efr)
			if convErr != nil {
				return tvDecisionState{}, convErr
			}
			efs = append(efs, ef)
			episodeFilesByID[ef.ID] = ef
		}
		episodeFilesBySeries[ser.ID] = efs
	}

	profiles, err := s.loadQualityProfiles(ctx)
	if err != nil {
		return tvDecisionState{}, err
	}
	defs, err := s.loadQualityDefinitions(ctx)
	if err != nil {
		return tvDecisionState{}, err
	}
	cfs, err := s.loadCustomFormatsByMediaType(ctx, domain.MediaTypeSeries)
	if err != nil {
		return tvDecisionState{}, err
	}
	settings, err := s.loadSettings(ctx)
	if err != nil {
		return tvDecisionState{}, err
	}

	return tvDecisionState{
		series:               seriesList,
		seriesByID:           seriesByID,
		seriesByTVDBID:       seriesByTVDBID,
		episodesBySeries:     episodesBySeries,
		episodesByID:         episodesByID,
		episodeFilesByID:     episodeFilesByID,
		episodeFilesBySeries: episodeFilesBySeries,
		episodesByFileID:     episodesByFileID,
		profiles:             profiles,
		definitions:          defs,
		formats:              cfs,
		settings:             settings,
	}, nil
}

// buildTVEvalContext fails when the TV queue cannot be read: without it a
// release already on its way would be grabbed again.
func (s *Service) buildTVEvalContext(ctx context.Context, st tvDecisionState, criteria *decision.EpisodeSearchCriteria) (decision.EpisodeDecisionContext, error) {
	queue, err := s.tvQueue(ctx)
	if err != nil {
		return decision.EpisodeDecisionContext{}, err
	}
	blocked := make(map[int64]time.Time)
	for id := range st.indexers {
		if isBlocked, until := s.backoff.IsBlocked(id); isBlocked {
			blocked[id] = until
		}
	}

	dc := decision.DefaultEpisodeDecisionContext()
	dc.Profiles = st.profiles
	dc.QualityDefinitions = st.definitions
	dc.CustomFormats = st.formats
	dc.FormatEvaluator = customformat.NewEvaluator()
	dc.DelayProfiles = st.settings.delayProfiles
	dc.ReleaseProfiles = st.settings.releaseProfiles
	dc.Indexers = st.indexers
	dc.BlockedIndexers = blocked
	dc.Blocklist = st.blocklist
	dc.History = st.history
	dc.Queue = queuedEpisodeReleases(queue, st.seriesByID, st.episodesByID)
	dc.SeriesList = st.series
	dc.EpisodesBySeries = st.episodesBySeries
	dc.EpisodesByFileID = st.episodesByFileID
	dc.PropersAndRepacksMode = st.settings.tvMediaManagement.downloadPropersAndRepacks
	dc.SeasonPackUpgrade = st.settings.tvMediaManagement.seasonPackUpgrade
	dc.SeasonPackUpgradeThreshold = st.settings.tvMediaManagement.seasonPackUpgradeThreshold
	dc.AutoUnmonitorPreviouslyDownloadedEps = st.settings.tvMediaManagement.autoUnmonitorPreviouslyDownloadedEps
	dc.SkipFreeSpaceCheck = st.settings.tvMediaManagement.skipFreeSpaceCheckWhenGrabbing
	if st.settings.tvMediaManagement.minimumFreeSpaceWhenImporting >= 0 {
		dc.MinimumFreeSpaceBytes = st.settings.tvMediaManagement.minimumFreeSpaceWhenImporting * 1024 * 1024
	}
	dc.EnableCompletedDownloadHandling = st.settings.tvMediaManagement.enableCompletedDownloadHandling
	dc.SearchCriteria = criteria
	dc.Now = s.nowFn().UTC()

	if criteria != nil && criteria.SeriesID > 0 {
		bySeason := make(map[int][]domain.Episode)
		for _, ep := range st.episodesBySeries[criteria.SeriesID] {
			bySeason[ep.SeasonNumber] = append(bySeason[ep.SeasonNumber], ep)
		}
		dc.SeasonEpisodes = bySeason
	}
	return dc, nil
}
