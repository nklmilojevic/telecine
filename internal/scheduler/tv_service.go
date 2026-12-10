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
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var defaultTVCategories = []int{5000, 5030, 5040}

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

type historyRecord struct {
	domain.HistoryEvent
	SeriesID  *int64
	EpisodeID *int64
}

type downloadClientEntry struct {
	cfg           domain.DownloadClientConfig
	movieCategory string
	tvCategory    string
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

type tvUpgradeRejectedError struct {
	reason decision.UpgradeRejectReason
}

func (e *tvUpgradeRejectedError) Error() string {
	return fmt.Sprintf("Not an upgrade for existing episode file (%s)", e.reason)
}

type failedTVRetryTarget struct {
	seriesID     int64
	episodeIDs   []int64
	seasonNumber *int
}

// ListTVQueue returns a thread-safe snapshot of active TV tracked downloads.
func (s *Service) ListTVQueue() []TrackedTVDownload {
	return s.tracked.SnapshotTV()
}

// RemoveTVQueueItem removes a TV tracked download from the queue, optionally recording a
// series_blocklist entry, deleting it from the download client, and triggering a replacement search.
func (s *Service) RemoveTVQueueItem(ctx context.Context, queueID int64, removeFromClient, blocklist, skipRedownload bool) error {
	tvTD, ok := s.tracked.FindTVByQueueID(queueID)
	if !ok {
		return fmt.Errorf("%w: %d", ErrTrackedDownloadNotFound, queueID)
	}

	now := s.nowFn().UTC()
	if blocklist && tvTD.SeriesID > 0 {
		dlHistory, herr := s.loadHistoryRecordsByDownloadID(ctx, tvTD.ID)
		if herr != nil {
			return herr
		}
		baseHistory := make([]domain.HistoryEvent, 0, len(dlHistory))
		for _, hr := range dlHistory {
			baseHistory = append(baseHistory, hr.HistoryEvent)
		}
		meta := buildBlocklistMetadata(tvTD.ID, tvTD.Title, tvTD.Protocol, tvTD.Indexer, tvTD.Quality, baseHistory)
		qualJSON, qerr := json.Marshal(meta.quality)
		if qerr != nil {
			return fmt.Errorf("marshal series blocklist quality: %w", qerr)
		}
		langJSON, lerr := json.Marshal(meta.languages)
		if lerr != nil {
			return fmt.Errorf("marshal series blocklist languages: %w", lerr)
		}
		epIDs := tvTD.EpisodeIDs
		if epIDs == nil {
			epIDs = []int64{}
		}
		epIDsJSON, eerr := json.Marshal(epIDs)
		if eerr != nil {
			return fmt.Errorf("marshal series blocklist episode IDs: %w", eerr)
		}
		if _, berr := s.store.WriteQueries().CreateSeriesBlocklist(ctx, sqlc.CreateSeriesBlocklistParams{
			SeriesID:        tvTD.SeriesID,
			EpisodeIdsJson:  string(epIDsJSON),
			SourceTitle:     meta.sourceTitle,
			QualityJson:     string(qualJSON),
			LanguagesJson:   string(langJSON),
			Protocol:        string(tvTD.Protocol),
			Indexer:         meta.indexerName,
			IndexerFlags:    0,
			TorrentInfohash: meta.infoHash,
			Message:         "Manually blocklisted from queue",
			PublishedDate:   meta.pubDateNull,
			Date:            now.Format(time.RFC3339Nano),
		}); berr != nil {
			return fmt.Errorf("record series blocklist item: %w", berr)
		}
	}

	if removeFromClient {
		if err := s.removeItemFromClient(ctx, tvTD.DownloadClientID, tvTD.ID); err != nil {
			return err
		}
	}

	removed, existed := s.tracked.RemoveEntry(tvTD.DownloadClientID, tvTD.ID)
	if existed {
		s.publishEvent(EventQueueUpdated, EventActionDeleted, removed.toTVDownload())
	}

	if !skipRedownload && blocklist && tvTD.SeriesID > 0 {
		switch {
		case len(tvTD.EpisodeIDs) > 0:
			_, _ = s.SearchEpisodes(ctx, tvTD.EpisodeIDs, true)
		case tvTD.SeasonNumber != nil:
			_, _ = s.SearchSeason(ctx, tvTD.SeriesID, *tvTD.SeasonNumber, true)
		default:
			_, _ = s.SearchSeries(ctx, tvTD.SeriesID, true)
		}
	}

	return nil
}

// SearchSeries searches automatic-search-enabled indexers for seriesID and grabs
// highest-ranked approved episode and season-pack releases without overlapping episodes.
func (s *Service) SearchSeries(ctx context.Context, seriesID int64, isUserInvoked ...bool) (int, error) {
	if seriesID <= 0 {
		return 0, errors.New("seriesId is required")
	}
	userInvoked := resolveUserInvoked(isUserInvoked)

	indexers, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return 0, err
	}
	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		return 0, err
	}
	tvState, err := s.loadTVDecisionState(ctx, idxMap, proxies)
	if err != nil {
		return 0, err
	}

	series, ok := tvState.seriesByID[seriesID]
	if !ok {
		return 0, fmt.Errorf("series %d not found", seriesID)
	}

	matchingIdx := filterAutoSearchIndexers(indexers, series.Tags, proxies)
	if len(matchingIdx) == 0 {
		return 0, nil
	}

	hubRes := s.indexerHub.SearchTV(ctx, matchingIdx, proxies, indexer.TVSearchQuery{
		Title:      series.Title,
		TVDBID:     series.TVDBID,
		IMDbID:     series.IMDbID,
		Categories: defaultTVCategories,
	})
	if len(hubRes.Parsed) == 0 {
		return 0, nil
	}

	seriesEps := tvState.episodesBySeries[series.ID]
	criteria := &decision.EpisodeSearchCriteria{
		Kind:                  decision.EpisodeSearchSeries,
		SeriesID:              series.ID,
		Episodes:              seriesEps,
		MonitoredEpisodesOnly: true,
		UserInvokedSearch:     userInvoked,
	}
	tvCtx := s.buildTVEvalContext(tvState, criteria)

	grabbed, _, grabErr := s.evaluateAndGrabTVReleases(ctx, hubRes.Parsed, tvState.episodeFilesByID, tvCtx, nil)
	if grabErr != nil && grabbed == 0 {
		return 0, grabErr
	}
	return grabbed, nil
}

// SearchSeason searches automatic-search-enabled indexers for a specific season of seriesID
// and grabs approved season packs or individual episodes.
func (s *Service) SearchSeason(ctx context.Context, seriesID int64, seasonNumber int, isUserInvoked ...bool) (int, error) {
	if seriesID <= 0 {
		return 0, errors.New("seriesId is required")
	}
	userInvoked := resolveUserInvoked(isUserInvoked)

	indexers, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return 0, err
	}
	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		return 0, err
	}
	tvState, err := s.loadTVDecisionState(ctx, idxMap, proxies)
	if err != nil {
		return 0, err
	}

	series, ok := tvState.seriesByID[seriesID]
	if !ok {
		return 0, fmt.Errorf("series %d not found", seriesID)
	}

	matchingIdx := filterAutoSearchIndexers(indexers, series.Tags, proxies)
	if len(matchingIdx) == 0 {
		return 0, nil
	}

	seasonNum := seasonNumber
	hubRes := s.indexerHub.SearchTV(ctx, matchingIdx, proxies, indexer.TVSearchQuery{
		Title:      series.Title,
		TVDBID:     series.TVDBID,
		IMDbID:     series.IMDbID,
		Season:     &seasonNum,
		Categories: defaultTVCategories,
	})
	if len(hubRes.Parsed) == 0 {
		return 0, nil
	}

	var seasonEps []domain.Episode
	for _, ep := range tvState.episodesBySeries[series.ID] {
		if ep.SeasonNumber == seasonNumber {
			seasonEps = append(seasonEps, ep)
		}
	}

	criteria := &decision.EpisodeSearchCriteria{
		Kind:                  decision.EpisodeSearchSeason,
		SeriesID:              series.ID,
		SeasonNumber:          seasonNumber,
		Episodes:              seasonEps,
		IsSeasonSearch:        true,
		MonitoredEpisodesOnly: true,
		UserInvokedSearch:     userInvoked,
	}
	tvCtx := s.buildTVEvalContext(tvState, criteria)

	grabbed, _, grabErr := s.evaluateAndGrabTVReleases(ctx, hubRes.Parsed, tvState.episodeFilesByID, tvCtx, nil)
	if grabErr != nil && grabbed == 0 {
		return 0, grabErr
	}
	return grabbed, nil
}

// SearchEpisodes searches automatic-search-enabled indexers for each requested episode ID
// and grabs the highest-ranked approved release per episode.
func (s *Service) SearchEpisodes(ctx context.Context, episodeIDs []int64, isUserInvoked ...bool) (int, error) {
	if len(episodeIDs) == 0 {
		return 0, nil
	}
	userInvoked := resolveUserInvoked(isUserInvoked)

	indexers, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return 0, err
	}
	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		return 0, err
	}
	tvState, err := s.loadTVDecisionState(ctx, idxMap, proxies)
	if err != nil {
		return 0, err
	}

	grabbed := 0
	alreadyGrabbed := make(map[int64]struct{})

	for _, epID := range episodeIDs {
		if _, skip := alreadyGrabbed[epID]; skip {
			continue
		}
		ep, ok := tvState.episodesByID[epID]
		if !ok {
			return grabbed, fmt.Errorf("episode %d not found", epID)
		}
		series, ok := tvState.seriesByID[ep.SeriesID]
		if !ok {
			return grabbed, fmt.Errorf("series %d not found", ep.SeriesID)
		}

		matchingIdx := filterAutoSearchIndexers(indexers, series.Tags, proxies)
		if len(matchingIdx) == 0 {
			continue
		}

		query := indexer.TVSearchQuery{
			Title:      series.Title,
			TVDBID:     series.TVDBID,
			IMDbID:     series.IMDbID,
			Categories: defaultTVCategories,
		}
		kind := decision.EpisodeSearchSingle
		switch series.SeriesType {
		case domain.SeriesTypeDaily:
			kind = decision.EpisodeSearchDaily
			if strings.TrimSpace(ep.AirDate) != "" {
				query.Title = strings.TrimSpace(series.Title + " " + ep.AirDate)
			} else {
				sn := ep.SeasonNumber
				en := ep.EpisodeNumber
				query.Season = &sn
				query.Episode = &en
			}
		case domain.SeriesTypeAnime:
			kind = decision.EpisodeSearchAnime
			sn := ep.SeasonNumber
			en := ep.EpisodeNumber
			query.Season = &sn
			query.Episode = &en
		default:
			sn := ep.SeasonNumber
			en := ep.EpisodeNumber
			query.Season = &sn
			query.Episode = &en
		}

		hubRes := s.indexerHub.SearchTV(ctx, matchingIdx, proxies, query)
		if len(hubRes.Parsed) == 0 {
			continue
		}

		criteria := &decision.EpisodeSearchCriteria{
			Kind:                  kind,
			SeriesID:              series.ID,
			SeasonNumber:          ep.SeasonNumber,
			EpisodeNumber:         ep.EpisodeNumber,
			Episodes:              []domain.Episode{ep},
			EpisodeIDs:            []int64{ep.ID},
			MonitoredEpisodesOnly: true,
			UserInvokedSearch:     userInvoked,
		}
		tvCtx := s.buildTVEvalContext(tvState, criteria)

		g, newlyGrabbed, _ := s.evaluateAndGrabTVReleases(ctx, hubRes.Parsed, tvState.episodeFilesByID, tvCtx, alreadyGrabbed)
		if g > 0 {
			grabbed += g
			for id := range newlyGrabbed {
				alreadyGrabbed[id] = struct{}{}
			}
		}
	}

	return grabbed, nil
}

// MissingEpisodeSearch searches for monitored, aired episodes missing a file, optionally scoped to seriesID.
func (s *Service) MissingEpisodeSearch(ctx context.Context, seriesID int64, isUserInvoked ...bool) (int, error) {
	userInvoked := resolveUserInvoked(isUserInvoked)

	indexers, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return 0, err
	}
	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		return 0, err
	}
	tvState, err := s.loadTVDecisionState(ctx, idxMap, proxies)
	if err != nil {
		return 0, err
	}

	now := s.nowFn().UTC()
	type seasonKey struct {
		seriesID int64
		season   int
	}
	grouped := make(map[seasonKey][]domain.Episode)
	var keys []seasonKey

	for _, ser := range tvState.series {
		if seriesID > 0 && ser.ID != seriesID {
			continue
		}
		if !ser.Monitored {
			continue
		}
		for _, ep := range tvState.episodesBySeries[ser.ID] {
			if !ep.Monitored || ep.HasFile() {
				continue
			}
			if ep.AirDateUTC == nil || ep.AirDateUTC.After(now) {
				continue
			}
			k := seasonKey{seriesID: ser.ID, season: ep.SeasonNumber}
			if _, exists := grouped[k]; !exists {
				keys = append(keys, k)
			}
			grouped[k] = append(grouped[k], ep)
		}
	}

	grabbed := 0
	alreadyGrabbed := make(map[int64]struct{})

	for _, k := range keys {
		eps := grouped[k]
		if len(eps) == 0 {
			continue
		}
		series := tvState.seriesByID[k.seriesID]
		matchingIdx := filterAutoSearchIndexers(indexers, series.Tags, proxies)
		if len(matchingIdx) == 0 {
			continue
		}

		seasonNum := k.season
		query := indexer.TVSearchQuery{
			Title:      series.Title,
			TVDBID:     series.TVDBID,
			IMDbID:     series.IMDbID,
			Season:     &seasonNum,
			Categories: defaultTVCategories,
		}
		criteria := &decision.EpisodeSearchCriteria{
			Kind:                  decision.EpisodeSearchSeason,
			SeriesID:              series.ID,
			SeasonNumber:          k.season,
			Episodes:              eps,
			IsSeasonSearch:        true,
			MonitoredEpisodesOnly: true,
			UserInvokedSearch:     userInvoked,
		}
		if len(eps) == 1 {
			epNum := eps[0].EpisodeNumber
			query.Episode = &epNum
			criteria.Kind = decision.EpisodeSearchSingle
			criteria.EpisodeNumber = epNum
			criteria.EpisodeIDs = []int64{eps[0].ID}
			criteria.IsSeasonSearch = false
		}

		hubRes := s.indexerHub.SearchTV(ctx, matchingIdx, proxies, query)
		if len(hubRes.Parsed) == 0 {
			continue
		}

		tvCtx := s.buildTVEvalContext(tvState, criteria)
		g, newlyGrabbed, _ := s.evaluateAndGrabTVReleases(ctx, hubRes.Parsed, tvState.episodeFilesByID, tvCtx, alreadyGrabbed)
		if g > 0 {
			grabbed += g
			for id := range newlyGrabbed {
				alreadyGrabbed[id] = struct{}{}
			}
		}
	}

	return grabbed, nil
}

// GrabEpisodeRelease fetches the release payload from its indexer, submits it to the highest-priority
// matching download client with its resolved TV category, records grab stats and grabbed history,
// tracks it in the TV queue, and dispatches EventGrab notifications + SSE events.
func (s *Service) GrabEpisodeRelease(ctx context.Context, series domain.Series, episodes []domain.Episode, release domain.ReleaseInfo) (TrackedTVDownload, error) {
	fetchURL := strings.TrimSpace(release.DownloadURL)
	if fetchURL == "" {
		fetchURL = strings.TrimSpace(release.MagnetURL)
	}
	if fetchURL == "" {
		return TrackedTVDownload{}, fmt.Errorf("release %q has no downloadUrl or magnetUrl", release.Title)
	}

	_, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return TrackedTVDownload{}, err
	}

	var payload *indexer.DownloadedPayload
	if idxCfg, ok := idxMap[release.IndexerID]; ok {
		proxies, perr := s.loadIndexerProxies(ctx)
		if perr != nil {
			return TrackedTVDownload{}, perr
		}
		idxClient, cerr := s.buildIndexerClient(idxCfg, proxies)
		if cerr != nil {
			return TrackedTVDownload{}, cerr
		}
		start := s.nowFn().UTC()
		payload, err = idxClient.FetchDownload(ctx, fetchURL)
		elapsed := s.nowFn().UTC().Sub(start)
		if err != nil {
			s.recordIndexerFailure(idxCfg.ID, err)
			s.recordIndexerGrab(ctx, idxCfg.ID, release.Title, false, elapsed, err.Error())
			return TrackedTVDownload{}, fmt.Errorf("fetch release %q from indexer %q: %w", release.Title, idxCfg.Name, err)
		}
		s.backoff.RecordSuccess(idxCfg.ID)
		s.recordIndexerGrab(ctx, idxCfg.ID, release.Title, true, elapsed, "")
	} else {
		payload = &indexer.DownloadedPayload{
			Protocol:  release.Protocol,
			MagnetURL: release.MagnetURL,
		}
	}

	if release.Protocol == "" || release.Protocol == domain.ProtocolUnknown {
		release.Protocol = payload.Protocol
	}

	client, entry, err := s.selectDownloadClientEntry(ctx, release.Protocol, series.Tags)
	if err != nil {
		return TrackedTVDownload{}, err
	}

	tvCategory := strings.TrimSpace(download.CategoryForMedia(client, domain.MediaTypeSeries))
	if entry.tvCategory != "" && (tvCategory == "" || (entry.movieCategory != "" && strings.EqualFold(tvCategory, entry.movieCategory) && !strings.EqualFold(entry.tvCategory, entry.movieCategory))) {
		tvCategory = entry.tvCategory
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
		Category:    tvCategory,
		MediaType:   domain.MediaTypeSeries,
		InfoHash:    infoHash,
	})
	if err != nil {
		return TrackedTVDownload{}, fmt.Errorf("submit TV release %q to download client %q: %w", release.Title, entry.cfg.Name, err)
	}

	downloadID = strings.TrimSpace(downloadID)
	if downloadID == "" && infoHash != "" {
		downloadID = strings.ToUpper(infoHash)
	}
	if infoHash == "" && release.Protocol == domain.ProtocolTorrent && isHexHash(downloadID) {
		infoHash = strings.ToUpper(downloadID)
	}

	parsed := parser.ParseEpisodeTitle(release.Title)
	if parsed == nil {
		if sr := parser.ParseSeasonTitle(release.Title); sr != nil {
			parsed = sr.Episode
		}
	}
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
		langs = parser.ParseLanguages(release.Title)
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}

	if len(episodes) == 0 && series.ID > 0 && parsed != nil {
		if epRows, lerr := s.store.ReadQueries().ListEpisodesBySeries(ctx, series.ID); lerr == nil {
			allEps := make([]domain.Episode, 0, len(epRows))
			for _, er := range epRows {
				allEps = append(allEps, episodeFromSQLC(er))
			}
			var seasons []int
			if parsed.SeasonNumber > 0 || parsed.Special || parsed.FullSeason {
				seasons = []int{parsed.SeasonNumber}
			}
			episodes = matchParsedEpisodes(series, allEps, parsed, seasons)
		}
	}

	epIDs := make([]int64, 0, len(episodes))
	var seasonNum *int
	for _, ep := range episodes {
		if ep.ID > 0 {
			epIDs = append(epIDs, ep.ID)
		}
		if seasonNum == nil {
			sn := ep.SeasonNumber
			seasonNum = &sn
		}
	}
	if seasonNum == nil && parsed != nil && (parsed.SeasonNumber > 0 || parsed.FullSeason) {
		sn := parsed.SeasonNumber
		seasonNum = &sn
	}

	now := s.nowFn().UTC()
	qualJSON, err := json.Marshal(quality)
	if err != nil {
		return TrackedTVDownload{}, fmt.Errorf("marshal grabbed TV quality: %w", err)
	}
	langJSON, err := json.Marshal(langs)
	if err != nil {
		return TrackedTVDownload{}, fmt.Errorf("marshal grabbed TV languages: %w", err)
	}

	dataMap := map[string]string{
		"indexer":          release.Indexer,
		"downloadClient":   entry.cfg.Name,
		"downloadClientId": strconv.FormatInt(entry.cfg.ID, 10),
		"guid":             release.GUID,
		"protocol":         string(release.Protocol),
	}
	if infoHash != "" {
		dataMap["torrentInfoHash"] = strings.ToUpper(infoHash)
	}
	if !release.PublishDate.IsZero() {
		dataMap["publishedDate"] = release.PublishDate.UTC().Format(time.RFC3339)
	}
	if len(epIDs) > 0 {
		if epBytes, merr := json.Marshal(epIDs); merr == nil {
			dataMap["episodeIds"] = string(epBytes)
		}
	}
	if tvCategory != "" {
		dataMap["category"] = tvCategory
	}
	dataJSON, err := json.Marshal(dataMap)
	if err != nil {
		return TrackedTVDownload{}, fmt.Errorf("marshal grabbed TV history data: %w", err)
	}

	err = s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if len(episodes) > 0 {
			for _, ep := range episodes {
				if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
					SeriesID:      sql.NullInt64{Int64: series.ID, Valid: true},
					EpisodeID:     sql.NullInt64{Int64: ep.ID, Valid: true},
					SourceTitle:   release.Title,
					QualityJson:   string(qualJSON),
					LanguagesJson: string(langJSON),
					EventType:     string(domain.HistoryEventGrabbed),
					DownloadID:    downloadID,
					DataJson:      string(dataJSON),
					Date:          now.Format(time.RFC3339Nano),
				}); herr != nil {
					return fmt.Errorf("record grabbed series history: %w", herr)
				}
				if uerr := q.UpdateEpisodeGrabbed(ctx, sqlc.UpdateEpisodeGrabbedParams{
					Grabbed: 1,
					ID:      ep.ID,
				}); uerr != nil {
					return fmt.Errorf("mark episode %d grabbed: %w", ep.ID, uerr)
				}
			}
			return nil
		}

		if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
			SeriesID:      sql.NullInt64{Int64: series.ID, Valid: true},
			EpisodeID:     sql.NullInt64{},
			SourceTitle:   release.Title,
			QualityJson:   string(qualJSON),
			LanguagesJson: string(langJSON),
			EventType:     string(domain.HistoryEventGrabbed),
			DownloadID:    downloadID,
			DataJson:      string(dataJSON),
			Date:          now.Format(time.RFC3339Nano),
		}); herr != nil {
			return fmt.Errorf("record grabbed series history: %w", herr)
		}
		return nil
	})
	if err != nil {
		return TrackedTVDownload{}, err
	}

	td := domain.NewTrackedDownload(downloadID, entry.cfg.ID, release.Title, release.Protocol, now)
	td.Indexer = release.Indexer
	td.Size = release.Size
	if release.Size > 0 {
		td.SizeLeft = release.Size
	}
	td.Quality = &quality
	tvTD := s.tracked.UpsertTV(td, series.ID, epIDs, seasonNum)

	s.publishEvent(EventEpisodeGrabbed, EventActionCreated, tvTD)
	s.publishEvent(EventQueueUpdated, EventActionUpdated, s.ListTVQueue())

	seriesCopy := series
	s.dispatchNotification(ctx, notify.Event{
		Type:           notify.EventGrab,
		InstanceName:   s.instanceName,
		ApplicationURL: s.applicationURL,
		Series:         &seriesCopy,
		Episodes:       episodes,
		Release:        &release,
		DownloadClient: entry.cfg.Name,
		DownloadID:     downloadID,
		Timestamp:      now,
	})

	return tvTD, nil
}

// RefreshSeries refreshes metadata and episodes for seriesIDs, or all series when empty.
func (s *Service) RefreshSeries(ctx context.Context, seriesIDs []int64) (int, error) {
	if s.seriesService == nil {
		if len(seriesIDs) == 0 {
			return 0, nil
		}
		return 0, errors.New("series service is not configured")
	}

	if len(seriesIDs) == 0 {
		rows, err := s.store.ReadQueries().ListSeries(ctx)
		if err != nil {
			return 0, fmt.Errorf("list series for refresh: %w", err)
		}
		seriesIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			seriesIDs = append(seriesIDs, r.ID)
		}
	}

	refreshed := 0
	for _, id := range seriesIDs {
		updated, err := s.seriesService.Refresh(ctx, id)
		if err != nil {
			return refreshed, err
		}
		refreshed++
		s.publishEvent(EventSeriesUpdated, EventActionUpdated, updated)
	}
	return refreshed, nil
}

// RescanSeries reconciles disk episode files and MediaInfo for seriesIDs, or all series when empty.
func (s *Service) RescanSeries(ctx context.Context, seriesIDs []int64) (int, error) {
	imp, err := s.buildTVImporter(ctx)
	if err != nil {
		return 0, err
	}

	if len(seriesIDs) == 0 {
		rows, lerr := s.store.ReadQueries().ListSeries(ctx)
		if lerr != nil {
			return 0, fmt.Errorf("list series for rescan: %w", lerr)
		}
		seriesIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			seriesIDs = append(seriesIDs, r.ID)
		}
	}

	rescanned := 0
	for _, id := range seriesIDs {
		row, gerr := s.store.ReadQueries().GetSeries(ctx, id)
		if gerr != nil {
			if errors.Is(gerr, sql.ErrNoRows) {
				return rescanned, fmt.Errorf("series %d not found", id)
			}
			return rescanned, fmt.Errorf("get series %d: %w", id, gerr)
		}
		ser, cerr := seriesFromSQLC(row)
		if cerr != nil {
			return rescanned, cerr
		}
		res, rerr := imp.RescanSeries(ctx, ser)
		if rerr != nil {
			return rescanned, rerr
		}
		rescanned++
		if res.Added > 0 || res.Removed > 0 || res.Updated > 0 {
			s.publishEvent(EventEpisodeFile, EventActionSync, res)
			s.publishEvent(EventSeriesUpdated, EventActionSync, res)
		}
	}
	return rescanned, nil
}

// RenameSeries renames episode files for seriesIDs (or all series when empty), optionally restricted to fileIDs.
func (s *Service) RenameSeries(ctx context.Context, seriesIDs []int64, fileIDs []int64) (int, error) {
	if len(seriesIDs) == 0 {
		rows, err := s.store.ReadQueries().ListSeries(ctx)
		if err != nil {
			return 0, fmt.Errorf("list series for rename: %w", err)
		}
		seriesIDs = make([]int64, 0, len(rows))
		for _, r := range rows {
			seriesIDs = append(seriesIDs, r.ID)
		}
	}

	total := 0
	for _, id := range seriesIDs {
		n, err := s.renameSeriesFiles(ctx, id, fileIDs)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func (s *Service) renameSeriesFiles(ctx context.Context, seriesID int64, fileIDs []int64) (int, error) {
	if seriesID <= 0 {
		return 0, errors.New("seriesId is required")
	}

	seriesByID, _, err := s.loadAllSeries(ctx)
	if err != nil {
		return 0, err
	}
	series, ok := seriesByID[seriesID]
	if !ok {
		return 0, fmt.Errorf("series %d not found", seriesID)
	}

	roots, err := s.loadSeriesRootFolders(ctx, series)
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
	cfs, err := s.loadCustomFormatsByMediaType(ctx, domain.MediaTypeSeries)
	if err != nil {
		return 0, err
	}

	naming := settings.tvNaming
	naming.RenameEpisodes = true
	tvBuilder := organizer.NewTVBuilder(naming, organizer.TVOptions{
		QualityDefinitions: qDefs,
	})

	seriesDir := strings.TrimSpace(series.Path)
	if seriesDir == "" {
		baseRoot := strings.TrimSpace(series.RootFolderPath)
		if baseRoot == "" && len(roots) > 0 {
			baseRoot = roots[0]
		}
		seriesDir = filepath.Join(baseRoot, tvBuilder.GetSeriesFolder(series))
	}
	resolvedSeriesDir, matchedRoot, err := importer.EnsureContainedInAny(roots, seriesDir)
	if err != nil {
		return 0, err
	}

	fileRows, err := s.store.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesID)
	if err != nil {
		return 0, fmt.Errorf("list episode files for series %d: %w", seriesID, err)
	}
	epRows, err := s.store.ReadQueries().ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return 0, fmt.Errorf("list episodes for series %d: %w", seriesID, err)
	}
	epsByFileID := make(map[int64][]domain.Episode)
	for _, er := range epRows {
		ep := episodeFromSQLC(er)
		if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
			epsByFileID[*ep.EpisodeFileID] = append(epsByFileID[*ep.EpisodeFileID], ep)
		}
	}

	wanted := make(map[int64]struct{}, len(fileIDs))
	for _, id := range fileIDs {
		wanted[id] = struct{}{}
	}

	cfEval := customformat.NewEvaluator()
	renamed := 0
	var renamedFiles []domain.EpisodeFile

	for _, row := range fileRows {
		if len(wanted) > 0 {
			if _, ok := wanted[row.ID]; !ok {
				continue
			}
		}

		ef, convErr := episodeFileFromSQLC(row)
		if convErr != nil {
			return renamed, convErr
		}
		linkedEps := epsByFileID[ef.ID]
		if len(linkedEps) == 0 {
			continue
		}

		currentPath := strings.TrimSpace(ef.Path)
		if currentPath == "" && ef.RelativePath != "" {
			currentPath = filepath.Join(resolvedSeriesDir, filepath.FromSlash(ef.RelativePath))
		}
		resolvedCurrent, cerr := importer.EnsureContained(matchedRoot, currentPath)
		if cerr != nil {
			return renamed, cerr
		}

		var matchedCFs []domain.CustomFormat
		if len(cfs) > 0 {
			input := customformat.Input{
				SimpleReleaseTitle: parser.SimplifyTitle(ef.SceneName),
				Quality:            ef.Quality,
				Languages:          ef.Languages,
				OriginalLanguage:   series.OriginalLanguage,
				Year:               series.Year,
				ReleaseGroup:       ef.ReleaseGroup,
				IndexerFlags:       ef.IndexerFlags,
				Size:               ef.Size,
			}
			if m, eerr := cfEval.Calculate(cfs, input); eerr == nil {
				matchedCFs = m
			}
		}

		seriesForBuild := series
		seriesForBuild.Path = resolvedSeriesDir
		ext := filepath.Ext(resolvedCurrent)
		rawDest := tvBuilder.BuildFilePath(linkedEps, seriesForBuild, ef, ext, matchedCFs)
		if strings.TrimSpace(rawDest) == "" {
			continue
		}
		if _, derr := importer.EnsureContained(matchedRoot, rawDest); derr != nil {
			return renamed, derr
		}
		if err := os.MkdirAll(filepath.Dir(rawDest), 0o750); err != nil {
			return renamed, fmt.Errorf("create target episode dir: %w", err)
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

		rel, err := filepath.Rel(resolvedSeriesDir, resolvedDest)
		if err != nil {
			return renamed, err
		}
		oldRel := ef.RelativePath
		ef.Path = resolvedDest
		ef.RelativePath = filepath.ToSlash(rel)

		now := s.nowFn().UTC()
		err = s.store.WithTx(ctx, func(q *sqlc.Queries) error {
			qualJSON, merr := json.Marshal(ef.Quality)
			if merr != nil {
				return merr
			}
			langJSON, merr := json.Marshal(ef.Languages)
			if merr != nil {
				return merr
			}
			var miNull sql.NullString
			if ef.MediaInfo != nil {
				miBytes, merr := json.Marshal(ef.MediaInfo)
				if merr != nil {
					return merr
				}
				miNull = sql.NullString{String: string(miBytes), Valid: true}
			}

			updatedRow, uerr := q.UpdateEpisodeFile(ctx, sqlc.UpdateEpisodeFileParams{
				SeasonNumber:     int64(ef.SeasonNumber),
				RelativePath:     ef.RelativePath,
				Path:             ef.Path,
				Size:             ef.Size,
				OriginalFilePath: ef.OriginalFilePath,
				SceneName:        ef.SceneName,
				ReleaseGroup:     ef.ReleaseGroup,
				QualityJson:      string(qualJSON),
				LanguagesJson:    string(langJSON),
				IndexerFlags:     int64(ef.IndexerFlags),
				MediaInfoJson:    miNull,
				ID:               ef.ID,
			})
			if uerr != nil {
				return fmt.Errorf("update renamed episode_file %d: %w", ef.ID, uerr)
			}
			uef, convErr := episodeFileFromSQLC(updatedRow)
			if convErr != nil {
				return convErr
			}
			ef = uef

			dataBytes, merr := json.Marshal(map[string]string{
				"sourcePath":         resolvedCurrent,
				"sourceRelativePath": oldRel,
				"path":               resolvedDest,
				"relativePath":       ef.RelativePath,
			})
			if merr != nil {
				return merr
			}
			sourceTitle := ef.SceneName
			if strings.TrimSpace(sourceTitle) == "" {
				sourceTitle = filepath.Base(resolvedCurrent)
			}
			for _, ep := range linkedEps {
				if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
					SeriesID:      sql.NullInt64{Int64: series.ID, Valid: true},
					EpisodeID:     sql.NullInt64{Int64: ep.ID, Valid: true},
					SourceTitle:   sourceTitle,
					QualityJson:   string(qualJSON),
					LanguagesJson: string(langJSON),
					EventType:     string(domain.HistoryEventRenamed),
					DownloadID:    "",
					DataJson:      string(dataBytes),
					Date:          now.Format(time.RFC3339Nano),
				}); herr != nil {
					return herr
				}
			}
			return nil
		})
		if err != nil {
			_ = os.Rename(resolvedDest, resolvedCurrent)
			return renamed, err
		}

		renamed++
		renamedFiles = append(renamedFiles, ef)
		s.publishEvent(EventEpisodeFile, EventActionUpdated, ef)
	}

	if renamed > 0 {
		sCopy := series
		efCopy := renamedFiles[len(renamedFiles)-1]
		s.publishEvent(EventSeriesUpdated, EventActionUpdated, sCopy)
		s.dispatchNotification(ctx, notify.Event{
			Type:           notify.EventRename,
			InstanceName:   s.instanceName,
			ApplicationURL: s.applicationURL,
			Series:         &sCopy,
			EpisodeFile:    &efCopy,
			Timestamp:      s.nowFn().UTC(),
		})
	}

	return renamed, nil
}

// DownloadedEpisodesScan imports completed TV downloads for a given path or across download clients.
func (s *Service) DownloadedEpisodesScan(ctx context.Context, scanPath string, downloadClientID int64, importMode ...string) (int, error) {
	trimmed := strings.TrimSpace(scanPath)
	if trimmed == "" {
		res, err := s.pollDownloadClients(ctx, downloadClientID)
		return res.Imported, err
	}

	_, seriesList, err := s.loadAllSeries(ctx)
	if err != nil {
		return 0, err
	}
	mappings, err := s.loadRemotePathMappings(ctx)
	if err != nil {
		return 0, err
	}
	allowedDirs := s.collectAllowedDirs("", mappings, s.allDiscoveredClientRoots(ctx, mappings))
	resolvedPath, _, err := importer.EnsureContainedInAny(allowedDirs, trimmed)
	if err != nil {
		return 0, err
	}

	title := filepath.Base(resolvedPath)
	series := matchTitleToSeries(title, seriesList)
	if series == nil {
		return 0, fmt.Errorf("unable to match %q to any library series", title)
	}

	settings, err := s.loadSettings(ctx)
	if err != nil {
		return 0, err
	}
	cfs, err := s.loadCustomFormatsByMediaType(ctx, domain.MediaTypeSeries)
	if err != nil {
		return 0, err
	}
	imp, err := s.buildTVImporter(ctx)
	if err != nil {
		return 0, err
	}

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

	var validateCandidates func([]importer.EpisodeCandidateAssessment) error
	if !settings.tvMediaManagement.skipFreeSpaceCheckWhenImporting {
		validateCandidates = func(candidates []importer.EpisodeCandidateAssessment) error {
			return s.validateTVImportFreeSpace(*series, settings.tvMediaManagement, candidates)
		}
	}

	impRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:              *series,
		SourcePath:          resolvedPath,
		SceneName:           title,
		Mode:                mode,
		Naming:              settings.tvNaming,
		CustomFormats:       cfs,
		ExtraFileExtensions: settings.tvMediaManagement.extraFileExtensions,
		AllowedDownloadDirs: allowedDirs,
		Protocol:            domain.ProtocolTorrent,
		ValidateCandidates:  validateCandidates,
	})
	if err != nil {
		return 0, err
	}

	if !impRes.AlreadyImported {
		s.emitTVImportEffects(ctx, *series, impRes, "", "", s.nowFn().UTC())
	}

	return len(impRes.ImportedFiles), nil
}

func (s *Service) rssSyncTV(
	ctx context.Context,
	rssIndexers []domain.IndexerConfig,
	proxies []domain.IndexerProxyConfig,
	tvState tvDecisionState,
	res *RssSyncResult,
	queriedIDs map[int64]struct{},
	fetchErrs *[]error,
) int {
	if len(rssIndexers) == 0 || len(tvState.series) == 0 {
		return 0
	}

	var eligible []domain.IndexerConfig
	for _, cfg := range rssIndexers {
		if !cfg.Enabled || !cfg.EnableRSS {
			continue
		}
		if blocked, _ := s.backoff.IsBlocked(cfg.ID); blocked {
			continue
		}
		eligible = append(eligible, cfg)
		queriedIDs[cfg.ID] = struct{}{}
	}
	if len(eligible) == 0 {
		return 0
	}

	hubRes := s.indexerHub.FetchRSSTV(ctx, eligible, proxies)
	for _, e := range hubRes.Errors {
		if e.Blocked {
			continue
		}
		*fetchErrs = append(*fetchErrs, fmt.Errorf("indexer %q: %s", e.IndexerName, e.Error))
	}

	res.ReleasesEvaluated += len(hubRes.Parsed)
	if len(hubRes.Parsed) == 0 {
		return 0
	}

	tvCtx := s.buildTVEvalContext(tvState, nil)
	grabbed, _, grabErr := s.evaluateAndGrabTVReleases(ctx, hubRes.Parsed, tvState.episodeFilesByID, tvCtx, nil)
	res.Grabbed += grabbed
	if grabErr != nil {
		res.GrabErrors = append(res.GrabErrors, grabErr.Error())
	}
	return len(hubRes.Parsed)
}

func (s *Service) evaluateAndGrabTVReleases(
	ctx context.Context,
	parsedReleases []indexer.ParsedRelease,
	episodeFilesByID map[int64]domain.EpisodeFile,
	tvCtx decision.EpisodeDecisionContext,
	alreadyGrabbed map[int64]struct{},
) (int, map[int64]struct{}, error) {
	if alreadyGrabbed == nil {
		alreadyGrabbed = make(map[int64]struct{})
	}
	newlyGrabbed := make(map[int64]struct{})

	source := decision.ReleaseSourceRSS
	if tvCtx.SearchCriteria != nil {
		if tvCtx.SearchCriteria.InteractiveSearch {
			source = decision.ReleaseSourceInteractiveSearch
		} else if tvCtx.SearchCriteria.UserInvokedSearch {
			source = decision.ReleaseSourceUserInvokedSearch
		} else {
			source = decision.ReleaseSourceSearch
		}
	}

	var decisions []decision.EpisodeDecision
	freeSpaceCache := make(map[string]*int64)
	for _, pr := range parsedReleases {
		remote, matched := mapParsedReleaseToRemoteEpisode(pr, tvCtx, episodeFilesByID)
		if !matched {
			continue
		}
		remote.ReleaseSource = source
		remote.MappedFromSearch = tvCtx.SearchCriteria != nil
		evalCtx := tvCtx
		if !evalCtx.SkipFreeSpaceCheck && remote.Series != nil {
			if avail := s.availableSpaceForSeriesCached(*remote.Series, freeSpaceCache); avail != nil {
				evalCtx.FreeSpaceBytes = avail
			}
		}
		decisions = append(decisions, s.episodeEngine.Evaluate(evalCtx, remote))
	}
	if len(decisions) == 0 {
		return 0, newlyGrabbed, nil
	}

	ranked := decision.PrioritizeEpisodeDecisionsWithContext(decisions, tvCtx)
	grabbed := 0
	var grabErrs []error

	for _, d := range ranked {
		if !d.Approved || d.RemoteEpisode.Series == nil || len(d.RemoteEpisode.Episodes) == 0 {
			continue
		}

		overlap := false
		for _, ep := range d.RemoteEpisode.Episodes {
			if _, seen := alreadyGrabbed[ep.ID]; seen {
				overlap = true
				break
			}
			if _, seen := newlyGrabbed[ep.ID]; seen {
				overlap = true
				break
			}
		}
		if overlap {
			continue
		}

		if _, gerr := s.GrabEpisodeRelease(ctx, *d.RemoteEpisode.Series, d.RemoteEpisode.Episodes, d.RemoteEpisode.Release); gerr != nil {
			grabErrs = append(grabErrs, gerr)
			continue
		}

		grabbed++
		for _, ep := range d.RemoteEpisode.Episodes {
			newlyGrabbed[ep.ID] = struct{}{}
		}
	}

	return grabbed, newlyGrabbed, errors.Join(grabErrs...)
}

func (s *Service) processPolledTVItem(
	ctx context.Context,
	client download.Client,
	entry downloadClientEntry,
	clientHost string,
	allowedDirs []string,
	item download.DownloadItem,
	tvState *tvDecisionState,
	dlHistory []historyRecord,
	settings loadedSettings,
	imp *importer.Importer,
	now time.Time,
	res *DownloadPollResult,
	failedTargets *[]failedTVRetryTarget,
	seenFailedSeries map[int64]struct{},
	tvQueueChanged *bool,
	pollErrors *[]error,
) {
	normID := strings.ToUpper(strings.TrimSpace(item.DownloadID))
	baseHistory := make([]domain.HistoryEvent, 0, len(dlHistory))
	for _, hr := range dlHistory {
		baseHistory = append(baseHistory, hr.HistoryEvent)
	}

	td, seriesID, epIDs, seasonNum := s.reconcileTrackedTVDownload(entry.cfg.ID, item, *tvState, dlHistory, now)
	prevSnap := snapshotTrackedChange(td)

	if td.State == domain.TrackedDownloadStateImported || isTVDownloadFullyImported(item, seriesID, *tvState, dlHistory) {
		fastForwardTrackedState(&td, domain.TrackedDownloadStateImported, now)
		td.SizeLeft = 0
		td.TimeLeft = nil
		s.tracked.UpsertTV(td, seriesID, epIDs, seasonNum)
		if prevSnap.changed(td) {
			*tvQueueChanged = true
		}
		if entry.cfg.RemoveCompletedDownloads && item.CanBeRemoved {
			_ = client.RemoveItem(ctx, item.DownloadID, true)
		}
		return
	}
	if hasHistoryEventType(baseHistory, domain.HistoryEventFailed) {
		fastForwardTrackedState(&td, domain.TrackedDownloadStateFailed, now)
		s.tracked.UpsertTV(td, seriesID, epIDs, seasonNum)
		if prevSnap.changed(td) {
			*tvQueueChanged = true
		}
		return
	}

	syncTrackedDownloadFromItem(&td, item, now)

	switch item.Status {
	case download.ItemStatusFailed:
		target, ferr := s.handleFailedTVDownload(ctx, client, entry.cfg, item, &td, seriesID, epIDs, seasonNum, *tvState, dlHistory, now)
		if ferr != nil {
			*pollErrors = append(*pollErrors, ferr)
		} else {
			res.Failed++
			if target.seriesID > 0 {
				if _, seen := seenFailedSeries[target.seriesID]; !seen {
					seenFailedSeries[target.seriesID] = struct{}{}
					*failedTargets = append(*failedTargets, target)
				}
			}
		}

	case download.ItemStatusCompleted:
		if !settings.tvMediaManagement.enableCompletedDownloadHandling {
			s.tracked.UpsertTV(td, seriesID, epIDs, seasonNum)
			if prevSnap.changed(td) {
				*tvQueueChanged = true
			}
			return
		}
		if seriesID <= 0 {
			if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
				_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
			}
			td.Warn("Unknown series", fmt.Sprintf("Could not match %q to any series in library", item.Title))
			res.Blocked++
			s.tracked.UpsertTV(td, seriesID, epIDs, seasonNum)
			if prevSnap.changed(td) {
				*tvQueueChanged = true
			}
			return
		}

		series, exists := tvState.seriesByID[seriesID]
		if !exists {
			if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
				_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
			}
			td.Warn("Series missing", fmt.Sprintf("Series ID %d no longer exists", seriesID))
			res.Blocked++
			s.tracked.UpsertTV(td, seriesID, epIDs, seasonNum)
			if prevSnap.changed(td) {
				*tvQueueChanged = true
			}
			return
		}
		if tvState.staleSeries[series.ID] {
			if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
				_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
			}
			td.Warn("Series state stale", fmt.Sprintf("Skipped import for series %d after earlier state refresh error", series.ID))
			res.Blocked++
			s.tracked.UpsertTV(td, seriesID, epIDs, seasonNum)
			if prevSnap.changed(td) {
				*tvQueueChanged = true
			}
			return
		}

		sceneName := item.Title
		if grabbed := latestHistoryEventOfType(baseHistory, domain.HistoryEventGrabbed); grabbed != nil && strings.TrimSpace(grabbed.SourceTitle) != "" {
			sceneName = grabbed.SourceTitle
		}

		// Downgrade protection (for external downloads) and TV import free-space enforcement.
		isGrabbed := hasHistoryEventType(baseHistory, domain.HistoryEventGrabbed)
		validateCandidates := func(candidates []importer.EpisodeCandidateAssessment) error {
			if !isGrabbed {
				if err := s.validateCompletedTVUpgradeCandidates(series, *tvState, sceneName, settings.tvMediaManagement, candidates); err != nil {
					return err
				}
			}
			return s.validateTVImportFreeSpace(series, settings.tvMediaManagement, candidates)
		}

		impRes, impErr := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:              series,
			Episodes:            tvState.episodesBySeries[series.ID],
			SourcePath:          item.OutputPath,
			DownloadClientHost:  clientHost,
			DownloadID:          item.DownloadID,
			SceneName:           sceneName,
			Naming:              settings.tvNaming,
			CustomFormats:       tvState.formats,
			ExtraFileExtensions: settings.tvMediaManagement.extraFileExtensions,
			AllowedDownloadDirs: allowedDirs,
			Protocol:            item.Protocol,
			CanMoveFiles:        item.CanMoveFiles,
			ValidateCandidates:  validateCandidates,
		})

		if impErr == nil {
			// Refresh in-memory tvState so subsequent completed downloads for the same episode
			// in this poll cycle see the newly imported EpisodeFileID and EpisodeFile.
			if impRes != nil {
				updateTVStateAfterImport(tvState, series.ID, impRes)
			}
			fastForwardTrackedState(&td, domain.TrackedDownloadStateImported, now)
			res.Imported++
			_ = client.MarkItemAsImported(ctx, item.DownloadID)
			if entry.cfg.RemoveCompletedDownloads && item.CanBeRemoved {
				_ = client.RemoveItem(ctx, item.DownloadID, true)
			}
			if impRes != nil && !impRes.AlreadyImported {
				s.emitTVImportEffects(ctx, series, impRes, entry.cfg.Name, item.DownloadID, now)
			}
		} else {
			// A multi-file import may have committed earlier episodes before failing on a later
			// file or sidecar. Refresh series episode/file maps from SQLite so subsequent items
			// in the same poll cycle evaluate against committed state.
			var upgErr *tvUpgradeRejectedError
			isUpgradeReject := errors.As(impErr, &upgErr)
			if !isUpgradeReject {
				if rerr := s.refreshSeriesTVState(ctx, tvState, series.ID); rerr != nil {
					if impRes != nil && len(impRes.ImportedFiles) > 0 {
						updateTVStateAfterImport(tvState, series.ID, impRes)
					}
					if tvState.staleSeries == nil {
						tvState.staleSeries = make(map[int64]bool)
					}
					tvState.staleSeries[series.ID] = true
				}
			}

			// Completed TV download import errors must block for retry/manual inspection
			// rather than blocklisting and deleting a valid completed download.
			if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
				_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
			}
			title := "Import blocked"
			msg := impErr.Error()
			if isUpgradeReject {
				title = "Not an upgrade"
			} else if !isBlockedTVImportErr(impErr) {
				title = "Import failed"
			}
			td.Warn(title, msg)
			res.Blocked++
		}
	}

	s.tracked.UpsertTV(td, seriesID, epIDs, seasonNum)
	if prevSnap.changed(td) {
		*tvQueueChanged = true
	}
	_ = normID
}

func updateTVStateAfterImport(tvState *tvDecisionState, seriesID int64, impRes *importer.ImportEpisodeResult) {
	if tvState == nil || impRes == nil {
		return
	}
	if tvState.episodeFilesByID == nil {
		tvState.episodeFilesByID = make(map[int64]domain.EpisodeFile)
	}
	if tvState.episodesByFileID == nil {
		tvState.episodesByFileID = make(map[int64][]domain.Episode)
	}
	if tvState.episodesByID == nil {
		tvState.episodesByID = make(map[int64]domain.Episode)
	}
	if tvState.episodesBySeries == nil {
		tvState.episodesBySeries = make(map[int64][]domain.Episode)
	}
	if tvState.episodeFilesBySeries == nil {
		tvState.episodeFilesBySeries = make(map[int64][]domain.EpisodeFile)
	}

	seriesEps := tvState.episodesBySeries[seriesID]
	seriesFiles := append([]domain.EpisodeFile(nil), tvState.episodeFilesBySeries[seriesID]...)
	replacedIDs := make(map[int64]struct{})
	for _, impFile := range impRes.ImportedFiles {
		for _, rf := range impFile.ReplacedFiles {
			replacedIDs[rf.ID] = struct{}{}
			delete(tvState.episodeFilesByID, rf.ID)
			delete(tvState.episodesByFileID, rf.ID)
		}
		if impFile.EpisodeFile.ID <= 0 {
			continue
		}
		efID := impFile.EpisodeFile.ID
		delete(replacedIDs, efID)
		tvState.episodeFilesByID[efID] = impFile.EpisodeFile
		linkedIDSet := make(map[int64]struct{}, len(impFile.Episodes))
		for _, ep := range impFile.Episodes {
			linkedIDSet[ep.ID] = struct{}{}
			if existing, ok := tvState.episodesByID[ep.ID]; ok {
				idCopy := efID
				existing.EpisodeFileID = &idCopy
				tvState.episodesByID[ep.ID] = existing
			}
		}
		var updatedLinked []domain.Episode
		for i := range seriesEps {
			if _, ok := linkedIDSet[seriesEps[i].ID]; ok {
				idCopy := efID
				seriesEps[i].EpisodeFileID = &idCopy
				updatedLinked = append(updatedLinked, seriesEps[i])
			}
		}
		tvState.episodesByFileID[efID] = updatedLinked

		updatedSeriesFile := false
		for i := range seriesFiles {
			if seriesFiles[i].ID == efID {
				seriesFiles[i] = impFile.EpisodeFile
				updatedSeriesFile = true
				break
			}
		}
		if !updatedSeriesFile {
			seriesFiles = append(seriesFiles, impFile.EpisodeFile)
		}
	}
	if len(replacedIDs) > 0 {
		filtered := seriesFiles[:0]
		for _, ef := range seriesFiles {
			if _, removed := replacedIDs[ef.ID]; !removed {
				filtered = append(filtered, ef)
			}
		}
		seriesFiles = filtered
	}
	tvState.episodesBySeries[seriesID] = seriesEps
	tvState.episodeFilesBySeries[seriesID] = seriesFiles
}

func (s *Service) refreshSeriesTVState(ctx context.Context, tvState *tvDecisionState, seriesID int64) error {
	if tvState == nil {
		return nil
	}
	q := s.store.ReadQueries()
	epRows, err := q.ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return fmt.Errorf("reload episodes for series %d: %w", seriesID, err)
	}
	efRows, err := q.ListEpisodeFilesBySeries(ctx, seriesID)
	if err != nil {
		return fmt.Errorf("reload episode files for series %d: %w", seriesID, err)
	}

	for _, oldEF := range tvState.episodeFilesBySeries[seriesID] {
		delete(tvState.episodeFilesByID, oldEF.ID)
		delete(tvState.episodesByFileID, oldEF.ID)
	}

	eps := make([]domain.Episode, 0, len(epRows))
	for _, r := range epRows {
		ep := episodeFromSQLC(r)
		eps = append(eps, ep)
		tvState.episodesByID[ep.ID] = ep
		if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
			tvState.episodesByFileID[*ep.EpisodeFileID] = append(tvState.episodesByFileID[*ep.EpisodeFileID], ep)
		}
	}
	tvState.episodesBySeries[seriesID] = eps

	efs := make([]domain.EpisodeFile, 0, len(efRows))
	for _, efr := range efRows {
		ef, convErr := episodeFileFromSQLC(efr)
		if convErr != nil {
			return convErr
		}
		efs = append(efs, ef)
		tvState.episodeFilesByID[ef.ID] = ef
	}
	tvState.episodeFilesBySeries[seriesID] = efs
	return nil
}

// ErrInsufficientDiskSpace is returned when available disk space does not satisfy the configured
// TV import free-space requirement.
var ErrInsufficientDiskSpace = errors.New("insufficient disk space")

func episodeFileFullPath(series domain.Series, ef domain.EpisodeFile) string {
	if p := strings.TrimSpace(ef.Path); p != "" {
		return p
	}
	if strings.TrimSpace(series.Path) != "" && strings.TrimSpace(ef.RelativePath) != "" {
		return filepath.Join(series.Path, filepath.FromSlash(ef.RelativePath))
	}
	return ""
}

func isSameFileEpisodeCandidate(series domain.Series, cand importer.EpisodeCandidateAssessment) bool {
	if strings.TrimSpace(cand.SourcePath) == "" || len(cand.Episodes) == 0 || len(cand.ExistingFiles) == 0 {
		return false
	}
	for _, ef := range cand.ExistingFiles {
		if ef.ID <= 0 {
			continue
		}
		allLinked := true
		for _, ep := range cand.Episodes {
			if ep.EpisodeFileID == nil || *ep.EpisodeFileID != ef.ID {
				allLinked = false
				break
			}
		}
		if !allLinked {
			continue
		}
		efPath := episodeFileFullPath(series, ef)
		if efPath == "" {
			continue
		}
		same, err := importer.SameFile(cand.SourcePath, efPath)
		if err == nil && same {
			return true
		}
	}
	return false
}

func (s *Service) validateTVImportFreeSpace(
	series domain.Series,
	tvMM tvMediaManagementSettings,
	candidates []importer.EpisodeCandidateAssessment,
) error {
	if tvMM.skipFreeSpaceCheckWhenImporting {
		return nil
	}
	var requiredBytes int64
	pendingCount := 0
	for _, c := range candidates {
		if c.AlreadyImported || len(c.Episodes) == 0 || isSameFileEpisodeCandidate(series, c) {
			continue
		}
		pendingCount++
		size := c.EpisodeFile.Size
		if size <= 0 && strings.TrimSpace(c.SourcePath) != "" {
			if info, err := os.Stat(c.SourcePath); err == nil {
				size = info.Size()
			}
		}
		if size > 0 {
			requiredBytes += size
		}
	}
	if pendingCount == 0 {
		return nil
	}
	availPtr := s.availableSpaceForSeriesCached(series, nil)
	if availPtr == nil {
		return nil
	}
	minFreeBytes := tvMM.minimumFreeSpaceWhenImporting * 1024 * 1024
	if minFreeBytes < 0 {
		minFreeBytes = 0
	}
	remaining := *availPtr - requiredBytes
	if remaining < minFreeBytes {
		return fmt.Errorf(
			"%w: need %d bytes (%d bytes media + %d bytes reserve), only %d bytes available",
			ErrInsufficientDiskSpace,
			requiredBytes+minFreeBytes,
			requiredBytes,
			minFreeBytes,
			*availPtr,
		)
	}
	return nil
}

func evaluateCompletedTVEpisodeUpgrade(
	profile domain.QualityProfile,
	current domain.QualityModel,
	currentCFs []domain.CustomFormat,
	candidate domain.QualityModel,
	candidateCFs []domain.CustomFormat,
	properType decision.ProperDownloadType,
) decision.UpgradeRejectReason {
	if !decision.IsUpgradeAllowed(profile, current, currentCFs, candidate, candidateCFs) {
		return decision.UpgradeRejectUpgradesNotAllowed
	}
	if strings.EqualFold(strings.TrimSpace(string(properType)), string(decision.ProperDownloadDoNotUpgrade)) &&
		decision.CompareProfileQuality(profile, candidate.Quality, current.Quality, false) == 0 &&
		candidate.Revision.Compare(current.Revision) > 0 {
		return decision.IsUpgradable(profile, current, currentCFs, candidate, candidateCFs, decision.ProperDownloadDoNotPrefer)
	}
	return decision.IsUpgradable(profile, current, currentCFs, candidate, candidateCFs, properType)
}

func (s *Service) validateCompletedTVUpgradeCandidates(
	series domain.Series,
	tvState tvDecisionState,
	sourceTitle string,
	tvMM tvMediaManagementSettings,
	candidates []importer.EpisodeCandidateAssessment,
) error {
	profile, ok := tvState.profiles[series.QualityProfileID]
	if !ok {
		return nil
	}

	var pending []importer.EpisodeCandidateAssessment
	hasAnyExisting := false
	for _, c := range candidates {
		if c.AlreadyImported || len(c.Episodes) == 0 || isSameFileEpisodeCandidate(series, c) {
			continue
		}
		pending = append(pending, c)
		if len(c.ExistingFiles) > 0 {
			hasAnyExisting = true
		}
	}
	if len(pending) == 0 || !hasAnyExisting {
		return nil
	}

	parsedRes := parseEpisodeOrSeasonTitle(sourceTitle)
	var parsed *domain.ParsedEpisodeInfo
	if parsedRes != nil {
		parsed = parsedRes.Episode
	}
	isSeasonPack := parsed != nil && parsed.FullSeason

	if isSeasonPack {
		total := 0
		upgradedCount := 0
		var firstReject decision.UpgradeRejectReason
		for _, cand := range pending {
			existingByID := make(map[int64]domain.EpisodeFile, len(cand.ExistingFiles))
			for _, ef := range cand.ExistingFiles {
				existingByID[ef.ID] = ef
			}
			candQuality := cand.EpisodeFile.Quality
			for _, ep := range cand.Episodes {
				total++
				if ep.EpisodeFileID == nil || *ep.EpisodeFileID <= 0 {
					upgradedCount++
					continue
				}
				ef, exists := existingByID[*ep.EpisodeFileID]
				if !exists {
					ef, exists = tvState.episodeFilesByID[*ep.EpisodeFileID]
				}
				if !exists {
					upgradedCount++
					continue
				}
				if candQuality.Quality.ID == domain.QualityUnknown.ID || !profileAllowsQuality(profile, candQuality.Quality.ID) {
					return &tvUpgradeRejectedError{reason: decision.UpgradeRejectBetterQuality}
				}
				existingCFs := calculateEpisodeFileCFs(tvState.formats, series, ef)
				reason := evaluateCompletedTVEpisodeUpgrade(profile, ef.Quality, existingCFs, candQuality, cand.CustomFormats, tvMM.downloadPropersAndRepacks)
				if reason == decision.UpgradeRejectNone {
					upgradedCount++
				} else if firstReject == decision.UpgradeRejectNone {
					firstReject = reason
				}
			}
		}

		if total == 0 {
			return nil
		}
		pct := float64(upgradedCount) / float64(total) * 100.0
		switch tvMM.seasonPackUpgrade {
		case decision.SeasonPackUpgradeAny:
			if upgradedCount > 0 {
				return nil
			}
		case decision.SeasonPackUpgradeThreshold:
			if pct >= tvMM.seasonPackUpgradeThreshold {
				return nil
			}
		default:
			if upgradedCount == total {
				return nil
			}
		}
		if firstReject == decision.UpgradeRejectNone {
			firstReject = decision.UpgradeRejectBetterQuality
		}
		return &tvUpgradeRejectedError{reason: firstReject}
	}

	for _, cand := range pending {
		if len(cand.ExistingFiles) == 0 {
			continue
		}
		candQuality := cand.EpisodeFile.Quality
		if candQuality.Quality.ID == domain.QualityUnknown.ID || !profileAllowsQuality(profile, candQuality.Quality.ID) {
			return &tvUpgradeRejectedError{reason: decision.UpgradeRejectBetterQuality}
		}
		for _, ef := range cand.ExistingFiles {
			existingCFs := calculateEpisodeFileCFs(tvState.formats, series, ef)
			if reason := evaluateCompletedTVEpisodeUpgrade(profile, ef.Quality, existingCFs, candQuality, cand.CustomFormats, tvMM.downloadPropersAndRepacks); reason != decision.UpgradeRejectNone {
				return &tvUpgradeRejectedError{reason: reason}
			}
		}
	}
	return nil
}

func calculateEpisodeFileCFs(formats []domain.CustomFormat, series domain.Series, ef domain.EpisodeFile) []domain.CustomFormat {
	if len(formats) == 0 {
		return nil
	}
	releaseTitle := strings.TrimSpace(ef.SceneName)
	if releaseTitle == "" {
		releaseTitle = filepath.Base(ef.Path)
	}
	input := customformat.Input{
		SimpleReleaseTitle: parser.SimplifyTitle(releaseTitle),
		Filename:           filepath.Base(ef.Path),
		ReleaseGroup:       ef.ReleaseGroup,
		Quality:            ef.Quality,
		Languages:          ef.Languages,
		OriginalLanguage:   series.OriginalLanguage,
		IndexerFlags:       ef.IndexerFlags,
		Size:               ef.Size,
		Year:               series.Year,
	}
	matched, err := customformat.Calculate(formats, input)
	if err != nil {
		return nil
	}
	return matched
}

func (s *Service) emitTVImportEffects(
	ctx context.Context,
	series domain.Series,
	impRes *importer.ImportEpisodeResult,
	downloadClientName string,
	downloadID string,
	now time.Time,
) {
	if impRes == nil {
		return
	}
	seriesCopy := series
	for _, impFile := range impRes.ImportedFiles {
		if impFile.AlreadyImported {
			continue
		}
		isUpgrade := len(impFile.ReplacedFiles) > 0
		evType := notify.EventDownload
		if isUpgrade {
			evType = notify.EventUpgrade
		}
		efCopy := impFile.EpisodeFile
		s.dispatchNotification(ctx, notify.Event{
			Type:           evType,
			InstanceName:   s.instanceName,
			ApplicationURL: s.applicationURL,
			Series:         &seriesCopy,
			Episodes:       impFile.Episodes,
			EpisodeFile:    &efCopy,
			DownloadClient: downloadClientName,
			DownloadID:     downloadID,
			IsUpgrade:      isUpgrade,
			Timestamp:      now,
		})
		s.publishEvent(EventEpisodeImported, EventActionCreated, impFile)
		s.publishEvent(EventEpisodeFile, EventActionCreated, efCopy)
	}
	if len(impRes.ImportedFiles) > 0 {
		s.publishEvent(EventSeriesUpdated, EventActionUpdated, seriesCopy)
		var importedEpIDs []int64
		for _, impFile := range impRes.ImportedFiles {
			if impFile.AlreadyImported {
				continue
			}
			for _, ep := range impFile.Episodes {
				if ep.ID > 0 {
					importedEpIDs = append(importedEpIDs, ep.ID)
				}
			}
		}
		s.triggerEpisodesImported(importedEpIDs)
	}
}

func isBlockedTVImportErr(err error) bool {
	return errors.Is(err, importer.ErrDownloadNotReady) ||
		errors.Is(err, importer.ErrNoVideoFiles) ||
		errors.Is(err, importer.ErrSampleOnly) ||
		errors.Is(err, importer.ErrPathTraversal) ||
		errors.Is(err, importer.ErrPathOutsideAllowedRoot) ||
		errors.Is(err, importer.ErrNoMatchedEpisodes) ||
		errors.Is(err, importer.ErrAmbiguousEpisodeCandidates) ||
		errors.Is(err, ErrInsufficientDiskSpace)
}

func resolveTVSeriesIDForDownload(item download.DownloadItem, tvState tvDecisionState, dlHistory []historyRecord) int64 {
	for _, ev := range dlHistory {
		if ev.SeriesID != nil && *ev.SeriesID > 0 {
			return *ev.SeriesID
		}
	}
	if len(tvState.series) > 0 {
		if ser := matchTitleToSeries(item.Title, tvState.series); ser != nil {
			return ser.ID
		}
	}
	return 0
}

func isTVDownloadFullyImported(item download.DownloadItem, seriesID int64, tvState tvDecisionState, dlHistory []historyRecord) bool {
	importedEpIDs := make(map[int64]struct{})
	grabbedEpIDs := make(map[int64]struct{})
	hasImported := false
	hasDownloadLevelImport := false

	for _, ev := range dlHistory {
		switch ev.EventType {
		case domain.HistoryEventImported:
			hasImported = true
			foundEpID := false
			if ev.EpisodeID != nil && *ev.EpisodeID > 0 {
				importedEpIDs[*ev.EpisodeID] = struct{}{}
				foundEpID = true
			}
			if rawIDs := ev.Data["episodeIds"]; rawIDs != "" {
				if decoded, err := decodeInt64Slice(rawIDs); err == nil {
					for _, id := range decoded {
						if id > 0 {
							importedEpIDs[id] = struct{}{}
							foundEpID = true
						}
					}
				}
			}
			if !foundEpID {
				hasDownloadLevelImport = true
			}
		case domain.HistoryEventGrabbed:
			if ev.EpisodeID != nil && *ev.EpisodeID > 0 {
				grabbedEpIDs[*ev.EpisodeID] = struct{}{}
			}
			if rawIDs := ev.Data["episodeIds"]; rawIDs != "" {
				if decoded, err := decodeInt64Slice(rawIDs); err == nil {
					for _, id := range decoded {
						if id > 0 {
							grabbedEpIDs[id] = struct{}{}
						}
					}
				}
			}
		}
	}
	if !hasImported {
		return false
	}

	expectedEpIDs := grabbedEpIDs
	if len(expectedEpIDs) == 0 && seriesID > 0 {
		if ser, ok := tvState.seriesByID[seriesID]; ok {
			if seriesEps := tvState.episodesBySeries[seriesID]; len(seriesEps) > 0 {
				parsedRes := parseEpisodeOrSeasonTitle(item.Title)
				if parsedRes != nil && parsedRes.Episode != nil {
					matched := matchParsedEpisodes(ser, seriesEps, parsedRes.Episode, parsedRes.SeasonNumbers)
					if len(matched) > 0 {
						expectedEpIDs = make(map[int64]struct{}, len(matched))
						for _, ep := range matched {
							if ep.ID > 0 {
								expectedEpIDs[ep.ID] = struct{}{}
							}
						}
					}
				}
			}
		}
	}

	if len(expectedEpIDs) == 0 {
		return hasDownloadLevelImport
	}
	for id := range expectedEpIDs {
		if _, ok := importedEpIDs[id]; !ok {
			return false
		}
	}
	return true
}

func (s *Service) reconcileTrackedTVDownload(
	clientID int64,
	item download.DownloadItem,
	tvState tvDecisionState,
	dlHistory []historyRecord,
	now time.Time,
) (domain.TrackedDownload, int64, []int64, *int) {
	if existing, ok := s.tracked.GetEntry(clientID, item.DownloadID); ok && existing.mediaType == domain.MediaTypeSeries {
		seriesID := existing.seriesID
		epIDs := existing.episodeIDs
		seasonNum := existing.seasonNumber
		if seriesID <= 0 {
			s.linkTrackedTVMetadata(&existing.td, &seriesID, &epIDs, &seasonNum, item, tvState, dlHistory)
		}
		return existing.td, seriesID, epIDs, seasonNum
	}

	addedAt := now
	if item.AddedAt != nil && !item.AddedAt.IsZero() {
		addedAt = item.AddedAt.UTC()
	}
	td := domain.NewTrackedDownload(item.DownloadID, clientID, item.Title, item.Protocol, addedAt)
	td.OutputPath = item.OutputPath
	td.Size = item.TotalSize

	var (
		seriesID  int64
		epIDs     []int64
		seasonNum *int
	)
	s.linkTrackedTVMetadata(&td, &seriesID, &epIDs, &seasonNum, item, tvState, dlHistory)
	return td, seriesID, epIDs, seasonNum
}

func (s *Service) linkTrackedTVMetadata(
	td *domain.TrackedDownload,
	seriesID *int64,
	epIDs *[]int64,
	seasonNum **int,
	item download.DownloadItem,
	tvState tvDecisionState,
	dlHistory []historyRecord,
) {
	seenEp := make(map[int64]struct{})
	addEpID := func(id int64) {
		if id <= 0 {
			return
		}
		if _, ok := seenEp[id]; ok {
			return
		}
		seenEp[id] = struct{}{}
		*epIDs = append(*epIDs, id)
	}

	hasGrabbedEpIDs := false
	for _, ev := range dlHistory {
		if ev.SeriesID != nil && *ev.SeriesID > 0 && *seriesID == 0 {
			*seriesID = *ev.SeriesID
		}
		if ev.EpisodeID != nil && *ev.EpisodeID > 0 {
			addEpID(*ev.EpisodeID)
			if ev.EventType == domain.HistoryEventGrabbed {
				hasGrabbedEpIDs = true
			}
		}
		if rawIDs := ev.Data["episodeIds"]; rawIDs != "" {
			if decoded, err := decodeInt64Slice(rawIDs); err == nil {
				for _, id := range decoded {
					addEpID(id)
					if ev.EventType == domain.HistoryEventGrabbed && id > 0 {
						hasGrabbedEpIDs = true
					}
				}
			}
		}
		if (td.Quality == nil || td.Quality.Quality.ID == 0) && ev.Quality.Quality.ID != 0 {
			q := ev.Quality
			td.Quality = &q
		}
		if td.Indexer == "" && ev.Data["indexer"] != "" {
			td.Indexer = ev.Data["indexer"]
		}
	}

	if *seriesID == 0 && len(tvState.series) > 0 {
		if ser := matchTitleToSeries(item.Title, tvState.series); ser != nil {
			*seriesID = ser.ID
		}
	}
	if *seriesID > 0 && !hasGrabbedEpIDs {
		if ser, ok := tvState.seriesByID[*seriesID]; ok {
			parsedRes := parseEpisodeOrSeasonTitle(item.Title)
			if parsedRes != nil && parsedRes.Episode != nil {
				matched := matchParsedEpisodes(ser, tvState.episodesBySeries[ser.ID], parsedRes.Episode, parsedRes.SeasonNumbers)
				for _, ep := range matched {
					addEpID(ep.ID)
				}
			}
		}
	}
	if *seasonNum == nil {
		for _, id := range *epIDs {
			if ep, ok := tvState.episodesByID[id]; ok {
				sn := ep.SeasonNumber
				*seasonNum = &sn
				break
			}
		}
	}
	if td.Quality == nil {
		q := parser.ParseQuality(item.Title)
		if q.Quality.ID != 0 {
			td.Quality = &q
		}
	}
}

func (s *Service) handleFailedTVDownload(
	ctx context.Context,
	client download.Client,
	clientCfg domain.DownloadClientConfig,
	item download.DownloadItem,
	td *domain.TrackedDownload,
	seriesID int64,
	epIDs []int64,
	seasonNum *int,
	tvState tvDecisionState,
	dlHistory []historyRecord,
	now time.Time,
) (failedTVRetryTarget, error) {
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

	baseHistory := make([]domain.HistoryEvent, 0, len(dlHistory))
	for _, hr := range dlHistory {
		baseHistory = append(baseHistory, hr.HistoryEvent)
		if seriesID == 0 && hr.SeriesID != nil && *hr.SeriesID > 0 {
			seriesID = *hr.SeriesID
		}
		if hr.EpisodeID != nil && *hr.EpisodeID > 0 && !slices.Contains(epIDs, *hr.EpisodeID) {
			epIDs = append(epIDs, *hr.EpisodeID)
		}
	}

	meta := buildBlocklistMetadata(item.DownloadID, item.Title, item.Protocol, td.Indexer, td.Quality, baseHistory)
	qualJSON, err := json.Marshal(meta.quality)
	if err != nil {
		return failedTVRetryTarget{}, fmt.Errorf("marshal failed TV quality: %w", err)
	}
	langJSON, err := json.Marshal(meta.languages)
	if err != nil {
		return failedTVRetryTarget{}, fmt.Errorf("marshal failed TV languages: %w", err)
	}
	epIDSlice := epIDs
	if epIDSlice == nil {
		epIDSlice = []int64{}
	}
	epIDsJSON, err := json.Marshal(epIDSlice)
	if err != nil {
		return failedTVRetryTarget{}, fmt.Errorf("marshal failed TV episode IDs: %w", err)
	}
	dataJSON, err := json.Marshal(map[string]string{
		"message":        failMsg,
		"downloadClient": clientCfg.Name,
		"indexer":        meta.indexerName,
		"episodeIds":     string(epIDsJSON),
	})
	if err != nil {
		return failedTVRetryTarget{}, fmt.Errorf("marshal failed TV history data: %w", err)
	}

	err = s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if seriesID > 0 {
			if _, berr := q.CreateSeriesBlocklist(ctx, sqlc.CreateSeriesBlocklistParams{
				SeriesID:        seriesID,
				EpisodeIdsJson:  string(epIDsJSON),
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
				return fmt.Errorf("insert series_blocklist item: %w", berr)
			}
		}

		var seriesNull sql.NullInt64
		if seriesID > 0 {
			seriesNull = sql.NullInt64{Int64: seriesID, Valid: true}
		}
		if len(epIDSlice) > 0 {
			for _, epID := range epIDSlice {
				if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
					SeriesID:      seriesNull,
					EpisodeID:     sql.NullInt64{Int64: epID, Valid: true},
					SourceTitle:   meta.sourceTitle,
					QualityJson:   string(qualJSON),
					LanguagesJson: string(langJSON),
					EventType:     string(domain.HistoryEventFailed),
					DownloadID:    item.DownloadID,
					DataJson:      string(dataJSON),
					Date:          now.Format(time.RFC3339Nano),
				}); herr != nil {
					return fmt.Errorf("insert failed series history event: %w", herr)
				}
			}
			return nil
		}

		if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
			SeriesID:      seriesNull,
			EpisodeID:     sql.NullInt64{},
			SourceTitle:   meta.sourceTitle,
			QualityJson:   string(qualJSON),
			LanguagesJson: string(langJSON),
			EventType:     string(domain.HistoryEventFailed),
			DownloadID:    item.DownloadID,
			DataJson:      string(dataJSON),
			Date:          now.Format(time.RFC3339Nano),
		}); herr != nil {
			return fmt.Errorf("insert failed series history event: %w", herr)
		}
		return nil
	})
	if err != nil {
		return failedTVRetryTarget{}, err
	}

	if clientCfg.RemoveFailedDownloads {
		if rerr := client.RemoveItem(ctx, item.DownloadID, true); rerr != nil && !errors.Is(rerr, download.ErrReadOnly) {
			return failedTVRetryTarget{seriesID: seriesID, episodeIDs: epIDs, seasonNumber: seasonNum}, fmt.Errorf("remove failed TV download %q from %q: %w", item.DownloadID, clientCfg.Name, rerr)
		}
	}

	if seriesID > 0 {
		if ser, ok := tvState.seriesByID[seriesID]; ok {
			eps := make([]domain.Episode, 0, len(epIDs))
			for _, id := range epIDs {
				if ep, eok := tvState.episodesByID[id]; eok {
					eps = append(eps, ep)
				}
			}
			serCopy := ser
			s.dispatchNotification(ctx, notify.Event{
				Type:           notify.EventManualInteractionRequired,
				InstanceName:   s.instanceName,
				ApplicationURL: s.applicationURL,
				Series:         &serCopy,
				Episodes:       eps,
				DownloadClient: clientCfg.Name,
				DownloadID:     item.DownloadID,
				HealthMessage:  failMsg,
				HealthLevel:    "error",
				Timestamp:      now,
			})
		}
	}

	return failedTVRetryTarget{
		seriesID:     seriesID,
		episodeIDs:   append([]int64(nil), epIDs...),
		seasonNumber: seasonNum,
	}, nil
}

func (s *Service) retryFailedTVTargets(ctx context.Context, targets []failedTVRetryTarget) (int, []error) {
	retried := 0
	var errs []error
	for _, target := range targets {
		if target.seriesID <= 0 {
			continue
		}
		var (
			grabbed int
			err     error
		)
		switch {
		case len(target.episodeIDs) > 1 && target.seasonNumber != nil:
			grabbed, err = s.SearchSeason(ctx, target.seriesID, *target.seasonNumber, false)
		case len(target.episodeIDs) > 0:
			grabbed, err = s.SearchEpisodes(ctx, target.episodeIDs, false)
		case target.seasonNumber != nil:
			grabbed, err = s.SearchSeason(ctx, target.seriesID, *target.seasonNumber, false)
		default:
			grabbed, err = s.SearchSeries(ctx, target.seriesID, false)
		}
		if err != nil {
			errs = append(errs, err)
		} else {
			retried += grabbed
		}
	}
	return retried, errs
}

func (s *Service) loadTVDecisionState(ctx context.Context, idxMap map[int64]domain.IndexerConfig, proxies []domain.IndexerProxyConfig) (tvDecisionState, error) {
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
	histRecords, err := s.loadHistoryRecords(ctx)
	if err != nil {
		return tvDecisionState{}, err
	}
	var tvHistory []decision.EpisodeHistoryRecord
	for _, hr := range histRecords {
		if hr.SeriesID == nil || *hr.SeriesID <= 0 {
			continue
		}
		var epID int64
		if hr.EpisodeID != nil {
			epID = *hr.EpisodeID
		}
		tvHistory = append(tvHistory, decision.EpisodeHistoryRecord{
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
	blocklist, err := s.loadSeriesBlocklist(ctx)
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
		history:              tvHistory,
		blocklist:            blocklist,
		indexers:             idxMap,
		proxies:              proxies,
		settings:             settings,
	}, nil
}

func (s *Service) buildTVEvalContext(st tvDecisionState, criteria *decision.EpisodeSearchCriteria) decision.EpisodeDecisionContext {
	blocked := make(map[int64]time.Time)
	for id := range st.indexers {
		if isBlocked, until := s.backoff.IsBlocked(id); isBlocked {
			blocked[id] = until
		}
	}

	ctx := decision.DefaultEpisodeDecisionContext()
	ctx.Profiles = st.profiles
	ctx.QualityDefinitions = st.definitions
	ctx.CustomFormats = st.formats
	ctx.FormatEvaluator = customformat.NewEvaluator()
	ctx.DelayProfiles = st.settings.delayProfiles
	ctx.ReleaseProfiles = st.settings.releaseProfiles
	ctx.Indexers = st.indexers
	ctx.BlockedIndexers = blocked
	ctx.Blocklist = st.blocklist
	ctx.History = st.history
	ctx.Queue = s.tracked.ToQueuedEpisodeReleases(st.seriesByID, st.episodesByID)
	ctx.SeriesList = st.series
	ctx.EpisodesBySeries = st.episodesBySeries
	ctx.EpisodesByFileID = st.episodesByFileID
	ctx.PropersAndRepacksMode = st.settings.tvMediaManagement.downloadPropersAndRepacks
	ctx.SeasonPackUpgrade = st.settings.tvMediaManagement.seasonPackUpgrade
	ctx.SeasonPackUpgradeThreshold = st.settings.tvMediaManagement.seasonPackUpgradeThreshold
	ctx.AutoUnmonitorPreviouslyDownloadedEps = st.settings.tvMediaManagement.autoUnmonitorPreviouslyDownloadedEps
	ctx.SkipFreeSpaceCheck = st.settings.tvMediaManagement.skipFreeSpaceCheckWhenGrabbing
	if st.settings.tvMediaManagement.minimumFreeSpaceWhenImporting >= 0 {
		ctx.MinimumFreeSpaceBytes = st.settings.tvMediaManagement.minimumFreeSpaceWhenImporting * 1024 * 1024
	}
	ctx.EnableCompletedDownloadHandling = st.settings.tvMediaManagement.enableCompletedDownloadHandling
	ctx.SearchCriteria = criteria
	ctx.Now = s.nowFn().UTC()

	if criteria != nil && criteria.SeriesID > 0 {
		bySeason := make(map[int][]domain.Episode)
		for _, ep := range st.episodesBySeries[criteria.SeriesID] {
			bySeason[ep.SeasonNumber] = append(bySeason[ep.SeasonNumber], ep)
		}
		ctx.SeasonEpisodes = bySeason
		if !ctx.SkipFreeSpaceCheck {
			if ser, ok := st.seriesByID[criteria.SeriesID]; ok {
				ctx.FreeSpaceBytes = s.availableSpaceForSeriesCached(ser, nil)
			}
		}
	}
	return ctx
}

func (s *Service) availableSpaceForSeriesCached(series domain.Series, cache map[string]*int64) *int64 {
	targetPath := strings.TrimSpace(series.Path)
	if targetPath == "" {
		targetPath = strings.TrimSpace(series.RootFolderPath)
	}
	if targetPath == "" {
		return nil
	}
	key := filepath.Clean(targetPath)
	if cache != nil {
		if cached, ok := cache[key]; ok {
			return cached
		}
	}
	provider := s.freeSpaceProvider
	if provider == nil {
		provider = defaultAvailableDiskSpace
	}
	avail, err := provider(key)
	var out *int64
	if err == nil && avail >= 0 {
		v := avail
		out = &v
	}
	if cache != nil {
		cache[key] = out
	}
	return out
}

func (s *Service) loadAllSeries(ctx context.Context) (map[int64]domain.Series, []domain.Series, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListSeries(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series: %w", err)
	}
	if len(rows) == 0 {
		return map[int64]domain.Series{}, []domain.Series{}, nil
	}

	seasonRows, err := q.ListAllSeasons(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series seasons: %w", err)
	}
	seasonsBySeries := make(map[int64][]domain.Season)
	for _, sr := range seasonRows {
		seasonsBySeries[sr.SeriesID] = append(seasonsBySeries[sr.SeriesID], domain.Season{
			ID:           sr.ID,
			SeriesID:     sr.SeriesID,
			SeasonNumber: int(sr.SeasonNumber),
			Monitored:    sr.Monitored != 0,
		})
	}

	altRows, err := q.ListAllSeriesAltTitles(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series alt titles: %w", err)
	}
	altsBySeries := make(map[int64][]domain.SeriesAltTitle)
	for _, at := range altRows {
		var seasonNum, sceneSeasonNum *int
		if at.SeasonNumber.Valid {
			v := int(at.SeasonNumber.Int64)
			seasonNum = &v
		}
		if at.SceneSeasonNumber.Valid {
			v := int(at.SceneSeasonNumber.Int64)
			sceneSeasonNum = &v
		}
		altsBySeries[at.SeriesID] = append(altsBySeries[at.SeriesID], domain.SeriesAltTitle{
			ID:                at.ID,
			SeriesID:          at.SeriesID,
			Title:             at.Title,
			CleanTitle:        at.CleanTitle,
			SeasonNumber:      seasonNum,
			SceneSeasonNumber: sceneSeasonNum,
		})
	}

	tagRows, err := q.ListAllSeriesTags(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series tags: %w", err)
	}
	tagsBySeries := make(map[int64][]int64)
	for _, st := range tagRows {
		tagsBySeries[st.SeriesID] = append(tagsBySeries[st.SeriesID], st.TagID)
	}

	list := make([]domain.Series, 0, len(rows))
	byID := make(map[int64]domain.Series, len(rows))
	for _, row := range rows {
		ser, cerr := seriesFromSQLC(row)
		if cerr != nil {
			return nil, nil, cerr
		}
		if seasons := seasonsBySeries[row.ID]; len(seasons) > 0 {
			ser.Seasons = seasons
		}
		if alts := altsBySeries[row.ID]; len(alts) > 0 {
			ser.AlternateTitles = alts
		}
		if tags := tagsBySeries[row.ID]; len(tags) > 0 {
			ser.Tags = tags
		}
		list = append(list, ser)
		byID[ser.ID] = ser
	}
	return byID, list, nil
}

func (s *Service) loadSeriesBlocklist(ctx context.Context) ([]domain.BlocklistItem, error) {
	const maxBlocklistLoad = 10000
	rows, err := s.store.ReadQueries().ListSeriesBlocklist(ctx, sqlc.ListSeriesBlocklistParams{
		Limit:  maxBlocklistLoad,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("list series blocklist: %w", err)
	}
	out := make([]domain.BlocklistItem, 0, len(rows))
	for _, r := range rows {
		var quality domain.QualityModel
		if strings.TrimSpace(r.QualityJson) != "" {
			if err := json.Unmarshal([]byte(r.QualityJson), &quality); err != nil {
				return nil, fmt.Errorf("unmarshal series blocklist %d quality: %w", r.ID, err)
			}
		}
		var langs []domain.Language
		if strings.TrimSpace(r.LanguagesJson) != "" {
			if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
				return nil, fmt.Errorf("unmarshal series blocklist %d languages: %w", r.ID, err)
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
			ID: r.ID,
			// EpisodeBlocklistSpecification filters by MovieID == remote.Series.ID.
			MovieID:         r.SeriesID,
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

func (s *Service) loadIndexerProxies(ctx context.Context) ([]domain.IndexerProxyConfig, error) {
	rows, err := s.store.ReadQueries().ListIndexerProxies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list indexer proxies: %w", err)
	}
	out := make([]domain.IndexerProxyConfig, 0, len(rows))
	for _, r := range rows {
		var settings struct {
			Host           string `json:"host"`
			Port           int    `json:"port"`
			Username       string `json:"username"`
			Password       string `json:"password"`
			RequestTimeout int    `json:"requestTimeout"`
		}
		if strings.TrimSpace(r.SettingsJson) != "" {
			if uerr := json.Unmarshal([]byte(r.SettingsJson), &settings); uerr != nil {
				return nil, fmt.Errorf("unmarshal indexer proxy %d settings: %w", r.ID, uerr)
			}
		}
		tags, terr := decodeInt64Slice(r.TagsJson)
		if terr != nil {
			return nil, fmt.Errorf("unmarshal indexer proxy %d tags: %w", r.ID, terr)
		}
		out = append(out, domain.IndexerProxyConfig{
			ID:             r.ID,
			Kind:           domain.IndexerProxyKind(r.Kind),
			Name:           r.Name,
			Host:           settings.Host,
			Port:           settings.Port,
			Username:       settings.Username,
			Password:       settings.Password,
			RequestTimeout: settings.RequestTimeout,
			Tags:           tags,
		})
	}
	return out, nil
}

func (s *Service) loadSeriesRootFolders(ctx context.Context, series domain.Series) ([]string, error) {
	rows, err := s.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	seenSeries := make(map[string]struct{})
	seenAll := make(map[string]struct{})
	var seriesRoots, allRoots []string
	add := func(dst *[]string, seen map[string]struct{}, p string) {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return
		}
		cleaned := filepath.Clean(trimmed)
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		*dst = append(*dst, cleaned)
	}
	for _, r := range rows {
		add(&allRoots, seenAll, r.Path)
		if strings.EqualFold(r.MediaType, string(domain.MediaTypeSeries)) {
			add(&seriesRoots, seenSeries, r.Path)
		}
	}
	for _, p := range s.rootFolders {
		add(&allRoots, seenAll, p)
		add(&seriesRoots, seenSeries, p)
	}
	if len(seriesRoots) > 0 {
		return seriesRoots, nil
	}
	if strings.TrimSpace(series.RootFolderPath) != "" {
		add(&allRoots, seenAll, series.RootFolderPath)
	}
	return allRoots, nil
}

func (s *Service) recordIndexerGrab(ctx context.Context, indexerID int64, query string, ok bool, elapsed time.Duration, errMsg string) {
	if indexerID <= 0 {
		return
	}
	if s.indexerHub != nil && s.indexerHub.Stats() != nil {
		_ = s.indexerHub.RecordGrab(ctx, indexerID, query, defaultTVCategories, ok, elapsed, errMsg)
		return
	}
	if s.statsRecorder != nil {
		var resultCount int
		if ok {
			resultCount = 1
		}
		_ = s.statsRecorder.Record(ctx, domain.IndexerStatEvent{
			IndexerID:    indexerID,
			EventType:    domain.IndexerStatEventGrab,
			Query:        query,
			Categories:   defaultTVCategories,
			Successful:   ok,
			ElapsedMS:    max(0, elapsed.Milliseconds()),
			ResultCount:  resultCount,
			ErrorMessage: errMsg,
			Date:         s.nowFn().UTC(),
		})
	}
}

func filterAutoSearchIndexers(indexers []domain.IndexerConfig, tags []int64, proxies []domain.IndexerProxyConfig) []domain.IndexerConfig {
	proxyTags := buildProxyTagSet(proxies)
	var out []domain.IndexerConfig
	for _, cfg := range indexers {
		if !cfg.Enabled || !cfg.EnableAutomaticSearch {
			continue
		}
		if !indexerMatchesMediaTags(cfg.Tags, tags, proxyTags) {
			continue
		}
		out = append(out, cfg)
	}
	return out
}

func resolveUserInvoked(flags []bool) bool {
	if len(flags) > 0 {
		return flags[0]
	}
	return false
}

func parseEpisodeOrSeasonTitle(title string) *parser.EpisodeParseResult {
	res := parser.ParseEpisodeTitleDetailed(title)
	if res == nil || res.Episode == nil || strings.TrimSpace(res.Episode.SeriesTitle) == "" {
		res = parser.ParseSeasonTitle(title)
	}
	return res
}

func matchReleaseToLibrarySeries(parsed *parser.EpisodeParseResult, release domain.ReleaseInfo, ctx decision.EpisodeDecisionContext) (decision.RemoteEpisode, error) {
	var remote decision.RemoteEpisode
	if parsed != nil {
		remote.ParsedEpisodeInfo = parsed.Episode
		remote.SeasonNumbers = parsed.SeasonNumbers
	}

	candidates := ctx.SeriesList
	if len(candidates) == 0 {
		return remote, nil
	}

	var matchedSeries *domain.Series
	imdbID := parser.NormalizeImdbID(release.IMDbID)
	if imdbID != "" {
		for i := range candidates {
			if candidates[i].IMDbID != "" && strings.EqualFold(imdbID, parser.NormalizeImdbID(candidates[i].IMDbID)) {
				s := candidates[i]
				matchedSeries = &s
				break
			}
		}
	}

	if matchedSeries == nil && parsed != nil && parsed.Episode != nil {
		cleanParsed := parser.CleanSeriesTitle(parsed.Episode.SeriesTitle)
		var matches []domain.Series
		for i := range candidates {
			s := candidates[i]
			if seriesMatchesCleanTitle(s, cleanParsed) {
				matches = append(matches, s)
			}
		}
		if len(matches) == 1 {
			s := matches[0]
			matchedSeries = &s
		} else if len(matches) > 1 {
			remote.AmbiguousSeries = matches
			return remote, nil
		}
	}

	if matchedSeries == nil {
		return remote, nil
	}

	remote.Series = matchedSeries
	remote.Episodes = matchParsedEpisodes(*matchedSeries, ctx.EpisodesBySeries[matchedSeries.ID], parsed.Episode, parsed.SeasonNumbers)
	return remote, nil
}

func mapParsedReleaseToRemoteEpisode(pr indexer.ParsedRelease, ctx decision.EpisodeDecisionContext, episodeFilesByID map[int64]domain.EpisodeFile) (decision.RemoteEpisode, bool) {
	parsed := parseEpisodeOrSeasonTitle(pr.Release.Title)
	if parsed == nil || parsed.Episode == nil || strings.TrimSpace(parsed.Episode.SeriesTitle) == "" {
		return decision.RemoteEpisode{}, false
	}

	var remote decision.RemoteEpisode
	var matchedSeries *domain.Series

	if pr.Attrs.TVDBID > 0 {
		for i := range ctx.SeriesList {
			if ctx.SeriesList[i].TVDBID == pr.Attrs.TVDBID {
				s := ctx.SeriesList[i]
				matchedSeries = &s
				break
			}
		}
	}

	if matchedSeries != nil {
		remote.ParsedEpisodeInfo = parsed.Episode
		remote.SeasonNumbers = parsed.SeasonNumbers
		remote.Series = matchedSeries
		remote.Episodes = matchParsedEpisodes(*matchedSeries, ctx.EpisodesBySeries[matchedSeries.ID], parsed.Episode, parsed.SeasonNumbers)
	} else {
		var err error
		remote, err = matchReleaseToLibrarySeries(parsed, pr.Release, ctx)
		if err != nil {
			return decision.RemoteEpisode{}, false
		}
	}

	remote.Release = pr.Release
	if remote.Series == nil {
		return remote, len(remote.AmbiguousSeries) > 0
	}

	if len(episodeFilesByID) > 0 && len(remote.Episodes) > 0 {
		seenFiles := make(map[int64]struct{})
		for _, ep := range remote.Episodes {
			if ep.EpisodeFileID == nil || *ep.EpisodeFileID <= 0 {
				continue
			}
			fid := *ep.EpisodeFileID
			if _, ok := seenFiles[fid]; ok {
				continue
			}
			seenFiles[fid] = struct{}{}
			if ef, ok := episodeFilesByID[fid]; ok {
				remote.EpisodeFiles = append(remote.EpisodeFiles, ef)
			}
		}
	}
	return remote, true
}

func seriesMatchesCleanTitle(s domain.Series, cleanParsed string) bool {
	if cleanParsed == "" {
		return false
	}
	if parser.CleanSeriesTitle(s.Title) == cleanParsed {
		return true
	}
	if s.CleanTitle != "" && s.CleanTitle == cleanParsed {
		return true
	}
	if s.OriginalTitle != "" && parser.CleanSeriesTitle(s.OriginalTitle) == cleanParsed {
		return true
	}
	for _, at := range s.AlternateTitles {
		if at.CleanTitle != "" && at.CleanTitle == cleanParsed {
			return true
		}
		if at.Title != "" && parser.CleanSeriesTitle(at.Title) == cleanParsed {
			return true
		}
	}
	return false
}

func matchTitleToSeries(title string, seriesList []domain.Series) *domain.Series {
	if strings.TrimSpace(title) == "" || len(seriesList) == 0 {
		return nil
	}
	parsed := parseEpisodeOrSeasonTitle(title)
	if parsed == nil || parsed.Episode == nil {
		return nil
	}
	cleanParsed := parser.CleanSeriesTitle(parsed.Episode.SeriesTitle)
	for i := range seriesList {
		if seriesMatchesCleanTitle(seriesList[i], cleanParsed) {
			s := seriesList[i]
			return &s
		}
	}
	return nil
}

func matchParsedEpisodes(series domain.Series, episodes []domain.Episode, parsed *domain.ParsedEpisodeInfo, seasonNumbers []int) []domain.Episode {
	if parsed == nil || len(episodes) == 0 {
		return nil
	}

	var matched []domain.Episode
	seen := make(map[int64]struct{})
	add := func(ep domain.Episode) {
		if _, ok := seen[ep.ID]; ok {
			return
		}
		seen[ep.ID] = struct{}{}
		matched = append(matched, ep)
	}

	if parsed.FullSeason {
		for _, ep := range episodes {
			if slices.Contains(seasonNumbers, ep.SeasonNumber) || ep.SeasonNumber == parsed.SeasonNumber {
				add(ep)
			}
		}
		return matched
	}

	if (series.SeriesType == domain.SeriesTypeDaily || parsed.IsDaily) && strings.TrimSpace(parsed.AirDate) != "" {
		targetDate := strings.TrimSpace(parsed.AirDate)
		for _, ep := range episodes {
			if strings.TrimSpace(ep.AirDate) == targetDate {
				add(ep)
			}
		}
		if len(matched) > 0 {
			return matched
		}
	}

	if (series.SeriesType == domain.SeriesTypeAnime || (parsed.IsAbsoluteNumbering && len(parsed.EpisodeNumbers) == 0)) && len(parsed.AbsoluteEpisodeNumbers) > 0 {
		for _, ep := range episodes {
			if ep.AbsoluteEpisodeNumber != nil && slices.Contains(parsed.AbsoluteEpisodeNumbers, *ep.AbsoluteEpisodeNumber) {
				add(ep)
				continue
			}
			if series.UseSceneNumbering && ep.SceneAbsoluteEpisodeNumber != nil && slices.Contains(parsed.AbsoluteEpisodeNumbers, *ep.SceneAbsoluteEpisodeNumber) {
				add(ep)
			}
		}
		if len(matched) > 0 {
			return matched
		}
	}

	if len(parsed.EpisodeNumbers) > 0 {
		for _, ep := range episodes {
			if ep.SeasonNumber == parsed.SeasonNumber && slices.Contains(parsed.EpisodeNumbers, ep.EpisodeNumber) {
				add(ep)
				continue
			}
			if series.UseSceneNumbering && ep.SceneSeasonNumber != nil && ep.SceneEpisodeNumber != nil &&
				*ep.SceneSeasonNumber == parsed.SeasonNumber && slices.Contains(parsed.EpisodeNumbers, *ep.SceneEpisodeNumber) {
				add(ep)
			}
		}
	}

	return matched
}

func seriesFromSQLC(row sqlc.Series) (domain.Series, error) {
	origLang, ok := domain.LanguageByID(int(row.OriginalLanguageID))
	if !ok {
		origLang = domain.LanguageUnknown
	}
	var genres []string
	if strings.TrimSpace(row.GenresJson) != "" {
		if err := json.Unmarshal([]byte(row.GenresJson), &genres); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal series %d genres: %w", row.ID, err)
		}
	}
	var ratings domain.Ratings
	if strings.TrimSpace(row.RatingsJson) != "" {
		if err := json.Unmarshal([]byte(row.RatingsJson), &ratings); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal series %d ratings: %w", row.ID, err)
		}
	}
	var images []domain.Image
	if strings.TrimSpace(row.ImagesJson) != "" {
		if err := json.Unmarshal([]byte(row.ImagesJson), &images); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal series %d images: %w", row.ID, err)
		}
	}
	var firstAired, lastSync *time.Time
	if row.FirstAired.Valid && strings.TrimSpace(row.FirstAired.String) != "" {
		if t, err := parseTimestamp(row.FirstAired.String); err == nil {
			firstAired = &t
		}
	}
	if row.LastInfoSync.Valid && strings.TrimSpace(row.LastInfoSync.String) != "" {
		if t, err := parseTimestamp(row.LastInfoSync.String); err == nil {
			lastSync = &t
		}
	}
	addedAt, _ := parseTimestamp(row.AddedAt)

	return domain.Series{
		ID:                row.ID,
		TVDBID:            int(row.TvdbID),
		TMDBID:            int(row.TmdbID),
		IMDbID:            row.ImdbID,
		TVMazeID:          int(row.TvmazeID),
		Title:             row.Title,
		OriginalTitle:     row.OriginalTitle,
		SortTitle:         row.SortTitle,
		CleanTitle:        row.CleanTitle,
		TitleSlug:         row.TitleSlug,
		Year:              int(row.Year),
		Overview:          row.Overview,
		Runtime:           int(row.Runtime),
		Network:           row.Network,
		AirTime:           row.AirTime,
		Certification:     row.Certification,
		Status:            domain.SeriesStatus(row.Status),
		SeriesType:        domain.SeriesType(row.SeriesType),
		Monitored:         row.Monitored != 0,
		SeasonFolder:      row.SeasonFolder != 0,
		UseSceneNumbering: row.UseSceneNumbering != 0,
		Path:              row.Path,
		RootFolderPath:    row.RootFolderPath,
		QualityProfileID:  row.QualityProfileID,
		OriginalLanguage:  origLang,
		Genres:            genres,
		Ratings:           ratings,
		Images:            images,
		FirstAired:        firstAired,
		AddedAt:           addedAt,
		LastInfoSync:      lastSync,
	}, nil
}

func episodeFromSQLC(row sqlc.Episode) domain.Episode {
	var absNum, sceneSeason, sceneEp, sceneAbs *int
	if row.AbsoluteEpisodeNumber.Valid {
		v := int(row.AbsoluteEpisodeNumber.Int64)
		absNum = &v
	}
	if row.SceneSeasonNumber.Valid {
		v := int(row.SceneSeasonNumber.Int64)
		sceneSeason = &v
	}
	if row.SceneEpisodeNumber.Valid {
		v := int(row.SceneEpisodeNumber.Int64)
		sceneEp = &v
	}
	if row.SceneAbsoluteEpisodeNumber.Valid {
		v := int(row.SceneAbsoluteEpisodeNumber.Int64)
		sceneAbs = &v
	}
	var epFileID *int64
	if row.EpisodeFileID.Valid {
		v := row.EpisodeFileID.Int64
		epFileID = &v
	}
	var airDateUTC *time.Time
	if row.AirDateUtc.Valid && strings.TrimSpace(row.AirDateUtc.String) != "" {
		if t, err := parseTimestamp(row.AirDateUtc.String); err == nil {
			airDateUTC = &t
		}
	}
	return domain.Episode{
		ID:                         row.ID,
		SeriesID:                   row.SeriesID,
		TVDBID:                     int(row.TvdbID),
		SeasonNumber:               int(row.SeasonNumber),
		EpisodeNumber:              int(row.EpisodeNumber),
		AbsoluteEpisodeNumber:      absNum,
		SceneSeasonNumber:          sceneSeason,
		SceneEpisodeNumber:         sceneEp,
		SceneAbsoluteEpisodeNumber: sceneAbs,
		Title:                      row.Title,
		Overview:                   row.Overview,
		AirDate:                    row.AirDate,
		AirDateUTC:                 airDateUTC,
		Runtime:                    int(row.Runtime),
		Monitored:                  row.Monitored != 0,
		EpisodeFileID:              epFileID,
		FinaleType:                 row.FinaleType,
		Grabbed:                    row.Grabbed != 0,
	}
}

func episodeFileFromSQLC(row sqlc.EpisodeFile) (domain.EpisodeFile, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		if err := json.Unmarshal([]byte(row.QualityJson), &quality); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal quality JSON for episode_file %d: %w", row.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(row.LanguagesJson), &langs); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal languages JSON for episode_file %d: %w", row.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if row.MediaInfoJson.Valid && strings.TrimSpace(row.MediaInfoJson.String) != "" {
		var decoded domain.MediaInfo
		if err := json.Unmarshal([]byte(row.MediaInfoJson.String), &decoded); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal media_info JSON for episode_file %d: %w", row.ID, err)
		}
		mi = &decoded
	}
	addedAt, _ := parseTimestamp(row.DateAdded)
	return domain.EpisodeFile{
		ID:               row.ID,
		SeriesID:         row.SeriesID,
		SeasonNumber:     int(row.SeasonNumber),
		RelativePath:     row.RelativePath,
		Path:             row.Path,
		Size:             row.Size,
		DateAdded:        addedAt,
		OriginalFilePath: row.OriginalFilePath,
		SceneName:        row.SceneName,
		ReleaseGroup:     row.ReleaseGroup,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(row.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}
