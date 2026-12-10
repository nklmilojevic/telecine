package scheduler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	var grabErrs []error

	for _, epID := range episodeIDs {
		if _, skip := alreadyGrabbed[epID]; skip {
			continue
		}
		ep, ok := tvState.episodesByID[epID]
		if !ok {
			return grabbed, errors.Join(append(grabErrs, fmt.Errorf("episode %d not found", epID))...)
		}
		series, ok := tvState.seriesByID[ep.SeriesID]
		if !ok {
			return grabbed, errors.Join(append(grabErrs, fmt.Errorf("series %d not found", ep.SeriesID))...)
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

		g, newlyGrabbed, grabErr := s.evaluateAndGrabTVReleases(ctx, hubRes.Parsed, tvState.episodeFilesByID, tvCtx, alreadyGrabbed)
		if grabErr != nil {
			grabErrs = append(grabErrs, grabErr)
		}
		grabbed += g
		for id := range newlyGrabbed {
			alreadyGrabbed[id] = struct{}{}
		}
	}

	return grabbed, errors.Join(grabErrs...)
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
	var grabErrs []error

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
		g, newlyGrabbed, grabErr := s.evaluateAndGrabTVReleases(ctx, hubRes.Parsed, tvState.episodeFilesByID, tvCtx, alreadyGrabbed)
		if grabErr != nil {
			grabErrs = append(grabErrs, grabErr)
		}
		grabbed += g
		for id := range newlyGrabbed {
			alreadyGrabbed[id] = struct{}{}
		}
	}

	return grabbed, errors.Join(grabErrs...)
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
	if strings.TrimSpace(scanPath) == "" {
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
	resolvedPath, _, err := importer.EnsureContainedInAny(allowedDirs, scanPath)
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

	seriesDir := s.resolveTVSeriesDir(ctx, *series, settings.tvNaming)

	validateCandidates := func(candidates []importer.EpisodeCandidateAssessment, sidecars importer.EpisodeSidecarCandidates) error {
		plannedSidecars, err := s.planTVPendingSidecars(ctx, *series, seriesDir, settings, mode, domain.ProtocolTorrent, false, candidates, sidecars)
		if err != nil {
			return err
		}
		return s.validateTVImportFreeSpace(*series, seriesDir, settings.tvNaming, settings.tvMediaManagement, mode, domain.ProtocolTorrent, false, candidates, plannedSidecars)
	}

	impRes, err := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series:              *series,
		SourcePath:          resolvedPath,
		SourcePathIsLocal:   true,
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
		if impRes != nil && len(impRes.ImportedFiles) > 0 {
			s.emitTVImportEffects(ctx, *series, impRes, "", "", s.nowFn().UTC())
		}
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

	var (
		decisions     []decision.EpisodeDecision
		grabErrs      []error
		seenSpaceErrs = make(map[string]struct{})
	)
	freeSpaceCache := make(map[string]cachedFreeSpaceResult)
	for _, pr := range parsedReleases {
		remote, matched := mapParsedReleaseToRemoteEpisode(pr, tvCtx, episodeFilesByID)
		if !matched {
			continue
		}
		remote.ReleaseSource = source
		remote.MappedFromSearch = tvCtx.SearchCriteria != nil
		evalCtx := tvCtx
		if !evalCtx.SkipFreeSpaceCheck && remote.Series != nil {
			avail, ferr := s.availableSpaceForSeriesCached(*remote.Series, freeSpaceCache)
			if ferr != nil {
				errKey := ferr.Error()
				if _, seen := seenSpaceErrs[errKey]; !seen {
					seenSpaceErrs[errKey] = struct{}{}
					grabErrs = append(grabErrs, ferr)
				}
				continue
			}
			evalCtx.FreeSpaceBytes = &avail
		}
		decisions = append(decisions, s.episodeEngine.Evaluate(evalCtx, remote))
	}
	if len(decisions) == 0 {
		return 0, newlyGrabbed, errors.Join(grabErrs...)
	}

	ranked := decision.PrioritizeEpisodeDecisionsWithContext(decisions, tvCtx)
	grabbed := 0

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

	complete, merr := s.isTVDownloadImportComplete(ctx, entry.cfg.ID, item.DownloadID, seriesID, dlHistory)
	if merr != nil {
		*pollErrors = append(*pollErrors, merr)
		return
	}
	if td.State == domain.TrackedDownloadStateImported || complete {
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

		seriesDir := s.resolveTVSeriesDir(ctx, series, settings.tvNaming)

		// Downgrade protection (for external downloads), TV import free-space enforcement, and
		// durable sidecar intent persistence before any video file moves or commits.
		isGrabbed := hasHistoryEventType(baseHistory, domain.HistoryEventGrabbed)
		validateCandidates := func(candidates []importer.EpisodeCandidateAssessment, sidecars importer.EpisodeSidecarCandidates) error {
			if !isGrabbed {
				if err := s.validateCompletedTVUpgradeCandidates(series, seriesDir, settings.tvNaming, *tvState, sceneName, settings.tvMediaManagement, candidates); err != nil {
					return err
				}
			}
			plannedSidecars, err := s.planTVPendingSidecars(ctx, series, seriesDir, settings, "", item.Protocol, item.CanMoveFiles, candidates, sidecars)
			if err != nil {
				return err
			}
			if err := s.validateTVImportFreeSpace(series, seriesDir, settings.tvNaming, settings.tvMediaManagement, "", item.Protocol, item.CanMoveFiles, candidates, plannedSidecars); err != nil {
				return err
			}
			return s.persistPlannedTVPendingSidecars(ctx, entry.cfg.ID, series.ID, item.DownloadID, plannedSidecars, now)
		}

		impRes, impErr := imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
			Series:              series,
			Episodes:            tvState.episodesBySeries[series.ID],
			SourcePath:          item.OutputPath,
			DownloadClientID:    entry.cfg.ID,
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

		// Clear any planned sidecars that just transferred cleanly during this attempt.
		if perr := s.pruneCompletedTVPendingSidecars(ctx, entry.cfg.ID, series.ID, item.DownloadID, impRes, now); perr != nil && impErr == nil {
			impErr = perr
		}

		if impErr == nil {
			impErr = validateTVDownloadImportResult(series, seriesDir, tvState.episodesBySeries[series.ID], sceneName, item.OutputPath, dlHistory, impRes)
		}

		// Reconcile pending subtitles before writing the completion marker or removing client data.
		if impErr == nil {
			if rerr := s.retryPendingTVSidecars(ctx, entry.cfg.ID, series, seriesDir, item, clientHost, allowedDirs, settings, impRes, now); rerr != nil {
				impErr = rerr
			}
		}

		if impErr == nil {
			if merr := s.markTVDownloadImportComplete(ctx, entry.cfg.ID, series.ID, item.DownloadID, now); merr != nil {
				impErr = merr
			}
		}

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
			// in the same poll cycle evaluate against committed state, and emit effects for any
			// newly committed files so retries (which skip them via history) do not lose events.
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
				if impRes != nil && len(impRes.ImportedFiles) > 0 {
					s.emitTVImportEffects(ctx, series, impRes, entry.cfg.Name, item.DownloadID, now)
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

func validateTVDownloadImportResult(series domain.Series, seriesDir string, episodes []domain.Episode, sceneName, sourcePath string, history []historyRecord, result *importer.ImportEpisodeResult) error {
	committed := make(map[int64]struct{})
	if result != nil {
		for _, file := range result.ImportedFiles {
			if file.EpisodeFile.ID <= 0 || file.EpisodeFile.SeriesID != series.ID {
				continue
			}
			path := episodeFileFullPath(seriesDir, series, file.EpisodeFile)
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("%w: imported episode file %q is not present as a regular file", importer.ErrNoMatchedEpisodes, path)
			}
			for _, episode := range file.Episodes {
				committed[episode.ID] = struct{}{}
			}
		}
	}
	if len(committed) == 0 {
		return fmt.Errorf("%w: import returned no committed episode files", importer.ErrNoMatchedEpisodes)
	}

	// Grab history defines the target; import history describes only the members that committed.
	var expected []int64
	for _, event := range history {
		if event.EventType != domain.HistoryEventGrabbed || event.SeriesID == nil || *event.SeriesID != series.ID {
			continue
		}
		if event.EpisodeID != nil && *event.EpisodeID > 0 {
			expected = append(expected, *event.EpisodeID)
		}
		if raw := strings.TrimSpace(event.Data["episodeIds"]); raw != "" {
			ids, err := decodeInt64Slice(raw)
			if err != nil {
				return fmt.Errorf("decode grabbed history episodeIds: %w", err)
			}
			for _, id := range ids {
				if id > 0 {
					expected = append(expected, id)
				}
			}
		}
	}
	if len(expected) == 0 {
		parsed := parser.ParseEpisodeTitleDetailed(sceneName)
		if parsed == nil {
			parsed = parser.ParseEpisodePathDetailed(sourcePath)
		}
		if parsed != nil {
			for _, ep := range matchParsedEpisodes(series, episodes, parsed.Episode, parsed.SeasonNumbers) {
				expected = append(expected, ep.ID)
			}
		}
	}
	for _, id := range expected {
		if _, ok := committed[id]; !ok {
			return fmt.Errorf("%w: download did not import expected episode %d", importer.ErrNoMatchedEpisodes, id)
		}
	}
	return nil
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

func effectiveTVNamingCfg(cfg domain.TVNamingConfig) domain.TVNamingConfig {
	def := domain.DefaultTVNamingConfig()
	if cfg == (domain.TVNamingConfig{}) {
		return def
	}
	if strings.TrimSpace(cfg.StandardEpisodeFormat) == "" {
		cfg.StandardEpisodeFormat = def.StandardEpisodeFormat
	}
	if strings.TrimSpace(cfg.DailyEpisodeFormat) == "" {
		cfg.DailyEpisodeFormat = def.DailyEpisodeFormat
	}
	if strings.TrimSpace(cfg.AnimeEpisodeFormat) == "" {
		cfg.AnimeEpisodeFormat = def.AnimeEpisodeFormat
	}
	if strings.TrimSpace(cfg.SeriesFolderFormat) == "" {
		cfg.SeriesFolderFormat = def.SeriesFolderFormat
	}
	if strings.TrimSpace(cfg.SeasonFolderFormat) == "" {
		cfg.SeasonFolderFormat = def.SeasonFolderFormat
	}
	if strings.TrimSpace(cfg.SpecialsFolderFormat) == "" {
		cfg.SpecialsFolderFormat = def.SpecialsFolderFormat
	}
	if !cfg.ColonReplacementFormat.Valid() {
		cfg.ColonReplacementFormat = def.ColonReplacementFormat
	}
	if !cfg.MultiEpisodeStyle.Valid() {
		cfg.MultiEpisodeStyle = def.MultiEpisodeStyle
	}
	return cfg
}

func (s *Service) resolveTVSeriesDir(ctx context.Context, series domain.Series, naming domain.TVNamingConfig) string {
	roots, _ := s.loadRootFolders(ctx)
	if rf := strings.TrimSpace(series.RootFolderPath); rf != "" {
		roots = append(roots, filepath.Clean(rf))
	}
	candidatePath := strings.TrimSpace(series.Path)
	if candidatePath == "" {
		baseRoot := strings.TrimSpace(series.RootFolderPath)
		if baseRoot == "" && len(roots) > 0 {
			baseRoot = roots[0]
		}
		folder := organizer.BuildSeriesFolderName(series, effectiveTVNamingCfg(naming))
		if baseRoot != "" && folder != "" {
			candidatePath = filepath.Join(baseRoot, folder)
		}
	}
	if candidatePath == "" {
		return ""
	}
	if len(roots) > 0 {
		if resolved, _, err := importer.EnsureContainedInAny(roots, candidatePath); err == nil {
			return resolved
		}
	}
	return filepath.Clean(candidatePath)
}

func episodeFileFullPath(seriesDir string, series domain.Series, ef domain.EpisodeFile) string {
	if p := strings.TrimSpace(ef.Path); p != "" {
		return p
	}
	baseDir := strings.TrimSpace(seriesDir)
	if baseDir == "" {
		baseDir = strings.TrimSpace(series.Path)
	}
	if baseDir != "" && strings.TrimSpace(ef.RelativePath) != "" {
		return filepath.Join(baseDir, filepath.FromSlash(ef.RelativePath))
	}
	return ""
}

func plannedEpisodeCandidateDest(
	series domain.Series,
	seriesDir string,
	naming domain.TVNamingConfig,
	cand importer.EpisodeCandidateAssessment,
) string {
	if strings.TrimSpace(cand.SourcePath) == "" || len(cand.Episodes) == 0 {
		return ""
	}
	effSeries := series
	if strings.TrimSpace(seriesDir) != "" {
		effSeries.Path = seriesDir
	}
	if strings.TrimSpace(effSeries.Path) == "" {
		return ""
	}
	ext := filepath.Ext(cand.SourcePath)
	rawDest := organizer.BuildEpisodeFilePath(cand.Episodes, effSeries, cand.EpisodeFile, effectiveTVNamingCfg(naming), ext, cand.CustomFormats)
	if strings.TrimSpace(rawDest) == "" {
		return ""
	}
	if resolved, err := importer.EnsureContained(effSeries.Path, rawDest); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(rawDest)
}

func pathsEqualForEpisodeDest(seriesDir string, series domain.Series, ef domain.EpisodeFile, destPath string) bool {
	if destPath == "" {
		return false
	}
	efPath := episodeFileFullPath(seriesDir, series, ef)
	if efPath == "" {
		return false
	}
	cleanedDest := filepath.Clean(destPath)
	if filepath.Clean(efPath) == cleanedDest {
		return true
	}
	baseDir := strings.TrimSpace(seriesDir)
	if baseDir == "" {
		baseDir = strings.TrimSpace(series.Path)
	}
	if baseDir != "" {
		if resolved, err := importer.EnsureContained(baseDir, efPath); err == nil && filepath.Clean(resolved) == cleanedDest {
			return true
		}
	}
	if resolved, err := resolvePathForScanIdentity(efPath); err == nil && filepath.Clean(resolved) == cleanedDest {
		return true
	}
	return false
}

// isTVImportCandidateNoOp matches the importer's exact idempotency predicate: the computed
// organized destination must share the source inode AND the destination row must link all
// matched episodes.
func isTVImportCandidateNoOp(
	series domain.Series,
	seriesDir string,
	naming domain.TVNamingConfig,
	cand importer.EpisodeCandidateAssessment,
) bool {
	if strings.TrimSpace(cand.SourcePath) == "" || len(cand.Episodes) == 0 || len(cand.ExistingFiles) == 0 {
		return false
	}
	destPath := plannedEpisodeCandidateDest(series, seriesDir, naming, cand)
	if destPath == "" {
		return false
	}
	sameInode, err := importer.SameFile(cand.SourcePath, destPath)
	if err != nil || !sameInode {
		return false
	}
	for _, ef := range cand.ExistingFiles {
		if ef.ID <= 0 || !pathsEqualForEpisodeDest(seriesDir, series, ef, destPath) {
			continue
		}
		allLinked := true
		for _, ep := range cand.Episodes {
			if ep.EpisodeFileID == nil || *ep.EpisodeFileID != ef.ID {
				allLinked = false
				break
			}
		}
		if allLinked {
			return true
		}
	}
	return false
}

func effectiveEpisodeTransferMode(
	reqMode importer.TransferMode,
	protocol domain.Protocol,
	canMoveFiles bool,
	hardlinkEnabled bool,
) importer.TransferMode {
	if reqMode != "" {
		return reqMode
	}
	if protocol == domain.ProtocolUsenet && canMoveFiles {
		return importer.TransferModeMove
	}
	if hardlinkEnabled && protocol != domain.ProtocolUsenet {
		return importer.TransferModeHardlink
	}
	if canMoveFiles {
		return importer.TransferModeMove
	}
	return importer.TransferModeCopy
}

func (s *Service) isSameFilesystem(srcPath, dstPath string) (bool, error) {
	if s.sameFilesystemProvider != nil {
		return s.sameFilesystemProvider(srcPath, dstPath)
	}
	return defaultSameFilesystem(srcPath, dstPath)
}

func (s *Service) isSameCapacityFilesystem(pathA, pathB string) (bool, error) {
	if s.sameCapacityProvider != nil {
		return s.sameCapacityProvider(pathA, pathB)
	}
	if s.sameFilesystemProvider != nil {
		return s.sameFilesystemProvider(pathA, pathB)
	}
	return defaultSameStorageDevice(pathA, pathB)
}

func resolveExistingAncestorOrClean(targetPath string) string {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return ""
	}
	cur := filepath.Clean(trimmed)
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(trimmed)
		}
		cur = parent
	}
}

func (s *Service) measureAvailableSpaceForPath(targetPath string) (int64, error) {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return 0, errors.New("destination path is empty")
	}
	key := filepath.Clean(trimmed)
	provider := s.freeSpaceProvider
	if provider == nil {
		provider = defaultAvailableDiskSpace
	}
	avail, err := provider(key)
	if err != nil {
		return 0, fmt.Errorf("measure available disk space for %q: %w", key, err)
	}
	if avail < 0 {
		return 0, fmt.Errorf("measure available disk space for %q: negative value %d", key, avail)
	}
	return avail, nil
}

func (s *Service) validateTVImportFreeSpace(
	series domain.Series,
	seriesDir string,
	naming domain.TVNamingConfig,
	tvMM tvMediaManagementSettings,
	reqMode importer.TransferMode,
	protocol domain.Protocol,
	canMoveFiles bool,
	candidates []importer.EpisodeCandidateAssessment,
	plannedSidecars []tvPendingSidecarEntry,
) error {
	if tvMM.skipFreeSpaceCheckWhenImporting {
		return nil
	}
	mode := effectiveEpisodeTransferMode(reqMode, protocol, canMoveFiles, tvMM.hardlinkEnabled)

	var probePaths []string
	probeBytes := make(map[string]int64)
	addCharge := func(probePath string, charge int64) {
		if _, ok := probeBytes[probePath]; !ok {
			probePaths = append(probePaths, probePath)
		}
		probeBytes[probePath] += charge
	}

	for _, c := range candidates {
		if c.AlreadyImported || len(c.Episodes) == 0 || isTVImportCandidateNoOp(series, seriesDir, naming, c) {
			continue
		}

		destPath := plannedEpisodeCandidateDest(series, seriesDir, naming, c)
		destProbe := destPath
		if destProbe == "" {
			destProbe = seriesDir
		}
		if destProbe == "" {
			destProbe = series.Path
		}
		if destProbe == "" {
			destProbe = series.RootFolderPath
		}
		probeTarget := resolveExistingAncestorOrClean(destProbe)

		sameInode := false
		if destPath != "" {
			if same, serr := importer.SameFile(c.SourcePath, destPath); serr == nil {
				sameInode = same
			}
		}
		hasSameDest := false
		if destPath != "" {
			for _, ef := range c.ExistingFiles {
				if pathsEqualForEpisodeDest(seriesDir, series, ef, destPath) {
					hasSameDest = true
					break
				}
			}
		}
		sameDestPathAsOld := hasSameDest && !sameInode

		chargesCopyBytes := false
		switch {
		case mode == importer.TransferModeCopy:
			chargesCopyBytes = true
		case sameDestPathAsOld && mode == importer.TransferModeMove:
			// Same-path move upgrades stage via TransferModeCopy before promoting over the old file.
			chargesCopyBytes = true
		default:
			sameFS, fsErr := s.isSameFilesystem(c.SourcePath, probeTarget)
			if fsErr != nil || !sameFS {
				// Cross-device link/move falls back to an atomic copy on the destination filesystem.
				chargesCopyBytes = true
			}
		}

		var charge int64
		if chargesCopyBytes {
			size := c.EpisodeFile.Size
			if size <= 0 && strings.TrimSpace(c.SourcePath) != "" {
				if info, err := os.Stat(c.SourcePath); err == nil {
					size = info.Size()
				}
			}
			if size > 0 {
				charge = size
			}
		}

		addCharge(probeTarget, charge)
	}

	for _, pe := range plannedSidecars {
		if strings.TrimSpace(pe.SourcePath) == "" || strings.TrimSpace(pe.DestPath) == "" {
			continue
		}
		if same, serr := importer.SameFile(pe.SourcePath, pe.DestPath); serr == nil && same {
			continue
		}
		sinfo, serr := os.Stat(pe.SourcePath)
		if serr != nil || !sinfo.Mode().IsRegular() {
			continue
		}

		probeTarget := resolveExistingAncestorOrClean(pe.DestPath)
		sidecarMode := importer.TransferMode(pe.Mode)
		if sidecarMode == "" {
			sidecarMode = mode
		}

		chargesCopyBytes := false
		switch sidecarMode {
		case importer.TransferModeCopy:
			chargesCopyBytes = true
		case importer.TransferModeMove:
			_, destErr := os.Lstat(pe.DestPath)
			_, backupErr := os.Lstat(sidecarSuffixedPath(pe.DestPath, importer.BackupFileSuffix))
			if !errors.Is(destErr, os.ErrNotExist) || !errors.Is(backupErr, os.ErrNotExist) {
				// Existing or restored subtitles are replaced through a staged copy.
				chargesCopyBytes = true
			} else if sameFS, fsErr := s.isSameFilesystem(pe.SourcePath, probeTarget); fsErr != nil || !sameFS {
				chargesCopyBytes = true
			}
		default:
			if sameFS, fsErr := s.isSameFilesystem(pe.SourcePath, probeTarget); fsErr != nil || !sameFS {
				chargesCopyBytes = true
			}
		}

		var charge int64
		if chargesCopyBytes && sinfo.Size() > 0 {
			charge = sinfo.Size()
		}
		addCharge(probeTarget, charge)
	}

	type capacityProbe struct {
		path  string
		bytes int64
	}
	var groups []capacityProbe
	var unknownCapacity bool
groupPaths:
	for _, probe := range probePaths {
		for i := range groups {
			same, err := s.isSameCapacityFilesystem(groups[i].path, probe)
			if err != nil {
				unknownCapacity = true
				break groupPaths
			}
			if same {
				groups[i].bytes += probeBytes[probe]
				continue groupPaths
			}
		}
		groups = append(groups, capacityProbe{probe, probeBytes[probe]})
	}
	if unknownCapacity {
		// An unidentified volume (for example, an SMB share) may share capacity with any destination.
		var totalBytes int64
		for _, bytes := range probeBytes {
			totalBytes += bytes
		}
		groups = groups[:0]
		for _, probe := range probePaths {
			groups = append(groups, capacityProbe{probe, totalBytes})
		}
	}
	minFreeBytes := max(tvMM.minimumFreeSpaceWhenImporting*1024*1024, 0)
	for _, group := range groups {
		probe, requiredBytes := group.path, group.bytes
		avail, err := s.measureAvailableSpaceForPath(probe)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInsufficientDiskSpace, err)
		}
		remaining := avail - requiredBytes
		if remaining < minFreeBytes {
			return fmt.Errorf(
				"%w: destination %q needs %d bytes (%d bytes media + %d bytes reserve), only %d bytes available",
				ErrInsufficientDiskSpace,
				probe,
				requiredBytes+minFreeBytes,
				requiredBytes,
				minFreeBytes,
				avail,
			)
		}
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
	seriesDir string,
	naming domain.TVNamingConfig,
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
		if c.AlreadyImported || len(c.Episodes) == 0 || isTVImportCandidateNoOp(series, seriesDir, naming, c) {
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
				if reason == decision.UpgradeRejectUpgradesNotAllowed {
					return &tvUpgradeRejectedError{reason: reason}
				}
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

func episodeFileBaseName(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

// episodeFileCustomFormatInput mirrors decision.newCustomFormatInputFromEpisodeFile so import-time
// existing-file scoring matches search-time decision scoring, including OriginalFilePath fallback
// when SceneName is absent and relative filename handling.
func episodeFileCustomFormatInput(series domain.Series, ef domain.EpisodeFile) customformat.Input {
	var releaseTitle string
	switch {
	case strings.TrimSpace(ef.SceneName) != "":
		releaseTitle = strings.TrimSpace(ef.SceneName)
	case strings.TrimSpace(ef.OriginalFilePath) != "":
		releaseTitle = episodeFileBaseName(ef.OriginalFilePath)
	case strings.TrimSpace(ef.RelativePath) != "":
		releaseTitle = episodeFileBaseName(ef.RelativePath)
	case strings.TrimSpace(ef.Path) != "":
		releaseTitle = episodeFileBaseName(ef.Path)
	}
	filename := episodeFileBaseName(ef.RelativePath)
	if filename == "" {
		filename = episodeFileBaseName(ef.Path)
	}
	return customformat.Input{
		SimpleReleaseTitle: parser.SimplifyTitle(releaseTitle),
		Filename:           filename,
		ReleaseGroup:       ef.ReleaseGroup,
		Quality:            ef.Quality,
		Languages:          ef.Languages,
		OriginalLanguage:   series.OriginalLanguage,
		IndexerFlags:       ef.IndexerFlags,
		Size:               ef.Size,
		Year:               series.Year,
	}
}

func calculateEpisodeFileCFs(formats []domain.CustomFormat, series domain.Series, ef domain.EpisodeFile) []domain.CustomFormat {
	if len(formats) == 0 {
		return nil
	}
	input := episodeFileCustomFormatInput(series, ef)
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
	emittedCount := 0
	var importedEpIDs []int64
	for _, impFile := range impRes.ImportedFiles {
		if impFile.AlreadyImported {
			continue
		}
		emittedCount++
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
		for _, ep := range impFile.Episodes {
			if ep.ID > 0 {
				importedEpIDs = append(importedEpIDs, ep.ID)
			}
		}
	}
	if emittedCount > 0 {
		s.publishEvent(EventSeriesUpdated, EventActionUpdated, seriesCopy)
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
		errors.Is(err, errTVSidecarDestinationConflict) ||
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

const (
	tvDownloadCompleteCachePrefix = "tv:download_import_complete:"
	tvPendingSidecarsCachePrefix  = "tv:pending_sidecars:"
)

type tvDownloadCompleteMarker struct {
	ClientID    int64  `json:"clientId"`
	SeriesID    int64  `json:"seriesId"`
	DownloadID  string `json:"downloadId"`
	CompletedAt string `json:"completedAt"`
}

func tvDownloadCompleteCacheKey(clientID int64, downloadID string) string {
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	if clientID <= 0 || norm == "" {
		return ""
	}
	return fmt.Sprintf("%s%d:%s", tvDownloadCompleteCachePrefix, clientID, norm)
}

func tvPendingSidecarsCacheKey(clientID, seriesID int64, downloadID string) string {
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	if clientID <= 0 || seriesID <= 0 || norm == "" {
		return ""
	}
	return fmt.Sprintf("%s%d:%d:%s", tvPendingSidecarsCachePrefix, clientID, seriesID, norm)
}

func (s *Service) markTVDownloadImportComplete(ctx context.Context, clientID, seriesID int64, downloadID string, now time.Time) error {
	key := tvDownloadCompleteCacheKey(clientID, downloadID)
	if key == "" || seriesID <= 0 {
		return nil
	}
	payload, err := json.Marshal(tvDownloadCompleteMarker{
		ClientID:    clientID,
		SeriesID:    seriesID,
		DownloadID:  strings.ToUpper(strings.TrimSpace(downloadID)),
		CompletedAt: now.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("marshal tv download completion marker: %w", err)
	}
	if _, err := s.store.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    key,
		PayloadJson: string(payload),
		Etag:        "",
		FetchedAt:   now.UTC().Format(time.RFC3339Nano),
		ExpiresAt:   "9999-12-31T23:59:59Z",
	}); err != nil {
		return fmt.Errorf("persist tv download completion marker for %q: %w", downloadID, err)
	}
	return nil
}

// isTVDownloadImportComplete checks for durable whole-download completion persisted only after
// every video and required sidecar transfer succeeded. Per-episode imported history alone is never
// sufficient because a sidecar or cleanup failure can occur after the final episode commits.
func (s *Service) isTVDownloadImportComplete(
	ctx context.Context,
	clientID int64,
	downloadID string,
	seriesID int64,
	dlHistory []historyRecord,
) (bool, error) {
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	if clientID <= 0 || norm == "" {
		return false, nil
	}
	if key := tvDownloadCompleteCacheKey(clientID, norm); key != "" {
		row, err := s.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil {
			var marker tvDownloadCompleteMarker
			if uerr := json.Unmarshal([]byte(row.PayloadJson), &marker); uerr != nil {
				return false, fmt.Errorf("decode tv download completion marker %q: %w", downloadID, uerr)
			}
			if marker.ClientID <= 0 || marker.SeriesID <= 0 || strings.TrimSpace(marker.DownloadID) == "" {
				return false, fmt.Errorf("incomplete tv download completion marker %q", downloadID)
			}
			if marker.ClientID != clientID || strings.ToUpper(strings.TrimSpace(marker.DownloadID)) != norm {
				return false, fmt.Errorf("mismatched tv download completion marker %q", downloadID)
			}
			if seriesID > 0 && marker.SeriesID != seriesID {
				return false, nil
			}
			return true, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("read tv download completion marker %q: %w", downloadID, err)
		}
	}

	// Preserve compatibility with legacy download-level history rows that have no per-episode rows.
	hasDownloadLevelImport := false
	hasOwnClientDownloadLevelImport := false
	hasEpisodeLevelImport := false
	for _, ev := range dlHistory {
		if ev.EventType != domain.HistoryEventImported {
			continue
		}
		cid, hasCID := historyRecordClientID(ev)
		if hasCID && cid != clientID {
			continue
		}
		if seriesID > 0 && (ev.SeriesID == nil || *ev.SeriesID != seriesID) {
			continue
		}
		foundEpID := ev.EpisodeID != nil && *ev.EpisodeID > 0
		if rawIDs := strings.TrimSpace(ev.Data["episodeIds"]); !foundEpID && rawIDs != "" {
			if _, err := decodeInt64Slice(rawIDs); err != nil {
				return false, fmt.Errorf("decode legacy history episodeIds for %q: %w", downloadID, err)
			}
			foundEpID = true
		}
		if foundEpID {
			hasEpisodeLevelImport = true
		} else {
			hasDownloadLevelImport = true
			if hasCID && cid == clientID {
				hasOwnClientDownloadLevelImport = true
			}
		}
	}
	if !hasDownloadLevelImport || hasEpisodeLevelImport {
		return false, nil
	}

	// Do not allow another client's completion marker to authorize an unattributed legacy history fallback.
	if !hasOwnClientDownloadLevelImport {
		otherComplete, err := s.hasOtherClientMetadataMarker(ctx, tvDownloadCompleteCachePrefix, clientID, norm)
		if err != nil {
			return false, err
		}
		if otherComplete {
			return false, nil
		}
	}

	return true, nil
}

func hasAlreadyImportedEpisodeFiles(impRes *importer.ImportEpisodeResult) bool {
	if impRes == nil {
		return false
	}
	if impRes.AlreadyImported {
		return true
	}
	for _, f := range impRes.ImportedFiles {
		if f.AlreadyImported {
			return true
		}
	}
	return false
}

var errTVSidecarDestinationConflict = errors.New("multiple sidecar sources map to the same destination")

var defaultTVSubtitleExtensions = map[string]struct{}{
	".srt": {},
	".ass": {},
	".ssa": {},
	".sub": {},
	".idx": {},
	".vtt": {},
}

type tvPendingSidecarEntry struct {
	SourcePath          string  `json:"sourcePath"`
	DestPath            string  `json:"destPath"`
	VideoDest           string  `json:"videoDest"`
	EpisodeIDs          []int64 `json:"episodeIds"`
	Mode                string  `json:"mode"`
	MatchedRoot         string  `json:"matchedRoot"`
	SeriesDir           string  `json:"seriesDir"`
	DownloadDir         string  `json:"downloadDir"`
	MoveSourceSHA256    string  `json:"moveSourceSha256,omitempty"`
	PriorMatchingDestID *string `json:"priorMatchingDestId,omitempty"`
}

func (s *Service) loadTVPendingSidecars(ctx context.Context, clientID, seriesID int64, downloadID string) ([]tvPendingSidecarEntry, error) {
	key := tvPendingSidecarsCacheKey(clientID, seriesID, downloadID)
	if key == "" {
		return nil, nil
	}
	row, err := s.store.ReadQueries().GetMetadataCache(ctx, key)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read pending tv sidecars for %q: %w", downloadID, err)
	}
	var entries []tvPendingSidecarEntry
	if uerr := json.Unmarshal([]byte(row.PayloadJson), &entries); uerr != nil {
		return nil, fmt.Errorf("decode pending tv sidecars for %q: %w", downloadID, uerr)
	}
	return entries, nil
}

func (s *Service) saveTVPendingSidecars(ctx context.Context, clientID, seriesID int64, downloadID string, entries []tvPendingSidecarEntry, now time.Time) error {
	key := tvPendingSidecarsCacheKey(clientID, seriesID, downloadID)
	if key == "" {
		return nil
	}
	if len(entries) == 0 {
		if derr := s.store.WriteQueries().DeleteMetadataCache(ctx, key); derr != nil && !errors.Is(derr, sql.ErrNoRows) {
			return fmt.Errorf("delete pending tv sidecars for %q: %w", downloadID, derr)
		}
		return nil
	}
	payload, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("marshal pending tv sidecars for %q: %w", downloadID, err)
	}
	if _, err := s.store.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    key,
		PayloadJson: string(payload),
		Etag:        "",
		FetchedAt:   now.UTC().Format(time.RFC3339Nano),
		ExpiresAt:   "9999-12-31T23:59:59Z",
	}); err != nil {
		return fmt.Errorf("persist pending tv sidecars for %q: %w", downloadID, err)
	}
	return nil
}

func tvAllowedSidecarExtensions(extraExts []string) map[string]struct{} {
	allowedExts := make(map[string]struct{}, len(defaultTVSubtitleExtensions)+len(extraExts))
	for ext := range defaultTVSubtitleExtensions {
		allowedExts[ext] = struct{}{}
	}
	for _, ext := range extraExts {
		norm := strings.ToLower(strings.TrimSpace(ext))
		if norm == "" {
			continue
		}
		if !strings.HasPrefix(norm, ".") {
			norm = "." + norm
		}
		allowedExts[norm] = struct{}{}
	}
	return allowedExts
}

func scanTVSidecarPool(
	resolvedSource string,
	matchedDownloadDir string,
	sourceIsDir bool,
	sourceExists bool,
	allowedExts map[string]struct{},
) (sourceVideos []string, sidecarPool []string, err error) {
	seenSidecars := make(map[string]struct{})
	addSidecar := func(p string) {
		cleaned := filepath.Clean(p)
		if _, ok := allowedExts[strings.ToLower(filepath.Ext(cleaned))]; !ok {
			return
		}
		if _, dup := seenSidecars[cleaned]; dup {
			return
		}
		seenSidecars[cleaned] = struct{}{}
		sidecarPool = append(sidecarPool, cleaned)
	}

	if !sourceIsDir {
		if sourceExists && importer.IsVideoFile(resolvedSource) {
			sourceVideos = append(sourceVideos, resolvedSource)
		}
		parentDir := filepath.Dir(resolvedSource)
		vidStem := strings.TrimSuffix(filepath.Base(resolvedSource), filepath.Ext(resolvedSource))
		entries, rerr := os.ReadDir(parentDir)
		if rerr != nil {
			return nil, nil, fmt.Errorf("read sidecar directory %q: %w", parentDir, rerr)
		}
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 || importer.HasPartialMarker(e.Name()) ||
				strings.HasSuffix(e.Name(), importer.TempFileSuffix) ||
				strings.HasSuffix(e.Name(), importer.BackupFileSuffix) {
				continue
			}
			candidate := filepath.Join(parentDir, e.Name())
			resolvedCand, cerr := importer.EnsureContained(matchedDownloadDir, candidate)
			if cerr != nil {
				continue
			}
			if tvSidecarHasStemPrefix(filepath.Base(resolvedCand), vidStem) {
				addSidecar(resolvedCand)
			}
		}
	} else {
		walkErr := filepath.WalkDir(resolvedSource, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			name := d.Name()
			if importer.HasPartialMarker(name) ||
				strings.HasSuffix(name, importer.TempFileSuffix) ||
				strings.HasSuffix(name, importer.BackupFileSuffix) {
				return nil
			}
			if resolvedFile, cerr := importer.EnsureContained(matchedDownloadDir, p); cerr == nil {
				if importer.IsVideoFile(resolvedFile) {
					sourceVideos = append(sourceVideos, resolvedFile)
				} else {
					addSidecar(resolvedFile)
				}
			}
			return nil
		})
		if walkErr != nil {
			return nil, nil, walkErr
		}
	}
	slices.Sort(sidecarPool)
	slices.Sort(sourceVideos)
	return sourceVideos, sidecarPool, nil
}

func isSingleNonSampleVideoPool(sourceVideos []string, fallbackCount int) bool {
	nonSample := 0
	for _, vid := range sourceVideos {
		if !importer.HasSampleName(vid) {
			nonSample++
		}
	}
	if nonSample > 0 {
		return nonSample == 1
	}
	return fallbackCount == 1
}

func committedEpisodeCandidateDest(seriesDir string, series domain.Series, c importer.EpisodeCandidateAssessment) string {
	for _, ef := range c.ExistingFiles {
		p := episodeFileFullPath(seriesDir, series, ef)
		if p == "" {
			continue
		}
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
			return p
		}
	}
	for _, ef := range c.ExistingFiles {
		if p := episodeFileFullPath(seriesDir, series, ef); p != "" {
			return p
		}
	}
	return episodeFileFullPath(seriesDir, series, c.EpisodeFile)
}

// planTVPendingSidecars computes the exact matched source/destination sidecar pairs before
// ImportEpisodeDownload moves or commits any episode video, so both free-space validation and
// durable retry persistence operate on the exact planned sidecar transfers.
func (s *Service) planTVPendingSidecars(
	ctx context.Context,
	series domain.Series,
	seriesDir string,
	settings loadedSettings,
	reqMode importer.TransferMode,
	protocol domain.Protocol,
	canMoveFiles bool,
	candidates []importer.EpisodeCandidateAssessment,
	sidecars importer.EpisodeSidecarCandidates,
) ([]tvPendingSidecarEntry, error) {
	if series.ID <= 0 || len(candidates) == 0 || len(sidecars.Paths) == 0 {
		return nil, nil
	}

	roots, err := s.loadRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("load root folders for sidecar planning: %w", err)
	}
	if rf := strings.TrimSpace(series.RootFolderPath); rf != "" {
		roots = append(roots, filepath.Clean(rf))
	}
	resolvedSeriesDir := seriesDir
	if resolvedSeriesDir == "" {
		resolvedSeriesDir = s.resolveTVSeriesDir(ctx, series, settings.tvNaming)
	}
	resolvedSeriesDir, matchedRoot, err := importer.EnsureContainedInAny(roots, resolvedSeriesDir)
	if err != nil {
		return nil, err
	}

	mode := effectiveEpisodeTransferMode(reqMode, protocol, canMoveFiles, settings.tvMediaManagement.hardlinkEnabled)
	if mode == "" {
		mode = importer.TransferModeCopy
	}

	claimed := make(map[string]bool)
	planned := make([]tvPendingSidecarEntry, 0, len(sidecars.Paths))
	for _, c := range candidates {
		if len(c.Episodes) == 0 || strings.TrimSpace(c.SourcePath) == "" {
			continue
		}
		var videoDestPath string
		if c.AlreadyImported {
			videoDestPath = committedEpisodeCandidateDest(resolvedSeriesDir, series, c)
		}
		if videoDestPath == "" {
			videoDestPath = plannedEpisodeCandidateDest(series, resolvedSeriesDir, settings.tvNaming, c)
		}
		if videoDestPath == "" {
			continue
		}
		srcStem := strings.TrimSuffix(filepath.Base(c.SourcePath), filepath.Ext(c.SourcePath))
		srcDir := filepath.Clean(filepath.Dir(c.SourcePath))
		destBase := strings.TrimSuffix(videoDestPath, filepath.Ext(videoDestPath))

		epIDs := make([]int64, 0, len(c.Episodes))
		for _, ep := range c.Episodes {
			if ep.ID > 0 {
				epIDs = append(epIDs, ep.ID)
			}
		}

		for _, sidecarSrc := range sidecars.Paths {
			if claimed[sidecarSrc] {
				continue
			}
			ext := filepath.Ext(sidecarSrc)
			sidecarName := filepath.Base(sidecarSrc)
			sidecarStem := strings.TrimSuffix(sidecarName, ext)
			sameDir := filepath.Clean(filepath.Dir(sidecarSrc)) == srcDir

			suffix := ""
			matched := false
			if srcStem != "" && sameDir {
				if trimmed, ok := importer.TrimCaseFoldStemPrefix(sidecarStem, srcStem); ok {
					matched = true
					suffix = trimmed
				}
			}
			if !matched {
				if parsedSidecar := parser.ParseEpisodePath(sidecarSrc); parsedSidecar != nil && hasParsedTVEpisodeTarget(parsedSidecar) {
					if sameTVEpisodeNumberSet(parsedSidecar, c.Episodes) {
						matched = true
						suffix = extractTVSidecarLanguageSuffix(sidecarStem)
					}
				} else if c.SingleVideo && sameDir && !importer.HasSampleName(sidecarSrc) {
					matched = true
					suffix = extractTVSidecarLanguageSuffix(sidecarStem)
				}
			}
			if !matched {
				continue
			}

			rawSidecarDest := destBase + suffix + ext
			claimed[sidecarSrc] = true
			entry := tvPendingSidecarEntry{
				SourcePath:  filepath.Clean(sidecarSrc),
				DestPath:    filepath.Clean(rawSidecarDest),
				VideoDest:   filepath.Clean(videoDestPath),
				EpisodeIDs:  epIDs,
				Mode:        string(mode),
				MatchedRoot: matchedRoot,
				SeriesDir:   resolvedSeriesDir,
				DownloadDir: sidecars.DownloadDir,
			}
			planned = append(planned, entry)
		}
	}
	if err := validateTVSidecarDestinations(planned); err != nil {
		return nil, err
	}
	if mode == importer.TransferModeMove {
		for i := range planned {
			if err := planned[i].recordMoveSource(resolvedSeriesDir); err != nil {
				return nil, err
			}
		}
	}
	return planned, nil
}

func validateTVSidecarDestinations(entries []tvPendingSidecarEntry) error {
	byDestination := make(map[string]string, len(entries))
	for _, entry := range entries {
		// Case variants may alias even when the destination is on a mounted filesystem.
		dest := strings.ToLower(filepath.Clean(entry.DestPath))
		src := filepath.Clean(entry.SourcePath)
		if previous, exists := byDestination[dest]; exists && previous != src {
			return fmt.Errorf("%w: %q and %q both map to %q", errTVSidecarDestinationConflict, previous, src, entry.DestPath)
		}
		byDestination[dest] = src
	}
	return nil
}

// persistPlannedTVPendingSidecars merges and stores planned sidecar intent after pre-import
// validation succeeds so retries replay the exact original matches across restarts or moves.
func (s *Service) persistPlannedTVPendingSidecars(
	ctx context.Context,
	clientID, seriesID int64,
	downloadID string,
	planned []tvPendingSidecarEntry,
	now time.Time,
) error {
	if clientID <= 0 || seriesID <= 0 || strings.TrimSpace(downloadID) == "" || len(planned) == 0 {
		return nil
	}
	existing, err := s.loadTVPendingSidecars(ctx, clientID, seriesID, downloadID)
	if err != nil {
		return err
	}
	merged := make([]tvPendingSidecarEntry, 0, len(existing)+len(planned))
	seen := make(map[string]int, len(existing)+len(planned))
	addEntry := func(pe tvPendingSidecarEntry) {
		key := filepath.Clean(pe.SourcePath) + "\x00" + filepath.Clean(pe.DestPath)
		if i, dup := seen[key]; dup {
			old := &merged[i]
			if old.Mode == string(importer.TransferModeMove) && old.MoveSourceSHA256 == "" && pe.MoveSourceSHA256 != "" {
				old.MoveSourceSHA256 = pe.MoveSourceSHA256
				old.PriorMatchingDestID = pe.PriorMatchingDestID
			}
			return
		}
		seen[key] = len(merged)
		merged = append(merged, pe)
	}
	for _, pe := range existing {
		addEntry(pe)
	}
	for _, pe := range planned {
		addEntry(pe)
	}
	if err := validateTVSidecarDestinations(merged); err != nil {
		return err
	}
	return s.saveTVPendingSidecars(ctx, clientID, seriesID, downloadID, merged, now)
}

func (s *Service) pruneCompletedTVPendingSidecars(
	ctx context.Context,
	clientID, seriesID int64,
	downloadID string,
	impRes *importer.ImportEpisodeResult,
	now time.Time,
) error {
	if impRes == nil || len(impRes.ImportedFiles) == 0 {
		return nil
	}
	existing, err := s.loadTVPendingSidecars(ctx, clientID, seriesID, downloadID)
	if err != nil || len(existing) == 0 {
		return err
	}
	if err := validateTVSidecarDestinations(existing); err != nil {
		return err
	}

	completedExtras := make(map[string]struct{})
	for _, f := range impRes.ImportedFiles {
		if f.AlreadyImported {
			continue
		}
		for _, extra := range f.ExtraFiles {
			if clean := filepath.Clean(strings.TrimSpace(extra)); clean != "" && clean != "." {
				completedExtras[clean] = struct{}{}
			}
		}
	}
	if len(completedExtras) == 0 {
		return nil
	}

	remaining := make([]tvPendingSidecarEntry, 0, len(existing))
	changed := false
	for _, pe := range existing {
		destClean := filepath.Clean(pe.DestPath)
		if _, done := completedExtras[destClean]; done {
			if pe.Mode != string(importer.TransferModeMove) {
				changed = true
				continue
			}
			if _, lerr := os.Lstat(pe.SourcePath); errors.Is(lerr, os.ErrNotExist) {
				changed = true
				continue
			}
		}
		remaining = append(remaining, pe)
	}
	if !changed {
		return nil
	}
	return s.saveTVPendingSidecars(ctx, clientID, seriesID, downloadID, remaining, now)
}

func (s *Service) verifyTVPendingSidecarVideo(ctx context.Context, series domain.Series, seriesDir string, entry tvPendingSidecarEntry) error {
	video, err := ensureContainedNonSymlinkLeaf(seriesDir, entry.VideoDest)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(video); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("pending sidecar video %q is not present as a regular file", video)
	}
	q := s.store.ReadQueries()
	for _, id := range entry.EpisodeIDs {
		episode, err := q.GetEpisode(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if episode.SeriesID != series.ID || !episode.EpisodeFileID.Valid {
			continue
		}
		file, err := q.GetEpisodeFile(ctx, episode.EpisodeFileID.Int64)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if file.SeriesID != series.ID {
			continue
		}
		path := episodeFileFullPath(seriesDir, series, domain.EpisodeFile{Path: file.Path, RelativePath: file.RelativePath})
		if bound, err := ensureContainedNonSymlinkLeaf(seriesDir, path); err == nil && bound == video {
			return nil
		}
	}
	return fmt.Errorf("pending sidecar video %q is not linked to any of its episodes", video)
}

func (s *Service) retryPendingTVSidecars(
	ctx context.Context,
	clientID int64,
	series domain.Series,
	seriesDir string,
	item download.DownloadItem,
	clientHost string,
	allowedDirs []string,
	settings loadedSettings,
	impRes *importer.ImportEpisodeResult,
	now time.Time,
) error {
	unlock, err := importer.LockSeries(ctx, s.store, series.ID)
	if err != nil {
		return err
	}
	defer unlock()

	current, err := s.store.ReadQueries().GetSeries(ctx, series.ID)
	if err != nil {
		return fmt.Errorf("reload series for sidecar retry: %w", err)
	}
	if current.Path != series.Path || current.RootFolderPath != series.RootFolderPath {
		return fmt.Errorf("series %d destination changed before sidecar retry", series.ID)
	}

	roots, err := s.loadRootFolders(ctx)
	if err != nil {
		return fmt.Errorf("load root folders for sidecar retry: %w", err)
	}
	if rf := strings.TrimSpace(series.RootFolderPath); rf != "" {
		roots = append(roots, filepath.Clean(rf))
	}
	resolvedSeriesDir := seriesDir
	if resolvedSeriesDir == "" {
		resolvedSeriesDir = s.resolveTVSeriesDir(ctx, series, settings.tvNaming)
	}
	resolvedSeriesDir, matchedRoot, err := importer.EnsureContainedInAny(roots, resolvedSeriesDir)
	if err != nil {
		return err
	}

	pending, err := s.loadTVPendingSidecars(ctx, clientID, series.ID, item.DownloadID)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		if err := validateTVSidecarDestinations(pending); err != nil {
			return err
		}
		remaining := pending
		for len(remaining) > 0 {
			pe := remaining[0]
			if err := s.verifyTVPendingSidecarVideo(ctx, series, resolvedSeriesDir, pe); err != nil {
				return err
			}

			if hasPathDotDotSegment(pe.SourcePath) || strings.TrimSpace(pe.SourcePath) == "" {
				return fmt.Errorf("%w: invalid pending sidecar source %q", importer.ErrPathTraversal, pe.SourcePath)
			}
			srcParent, _, srcErr := importer.EnsureContainedInAny(allowedDirs, filepath.Dir(pe.SourcePath))
			if srcErr != nil {
				return srcErr
			}
			sidecarSrc := filepath.Join(srcParent, filepath.Base(pe.SourcePath))

			sidecarDest, err := ensureContainedNonSymlinkLeaf(resolvedSeriesDir, pe.DestPath)
			if err != nil {
				return err
			}
			if _, err := ensureContainedNonSymlinkLeaf(matchedRoot, sidecarDest); err != nil {
				return err
			}

			srcInfo, lstatErr := os.Lstat(sidecarSrc)
			if lstatErr != nil {
				if errors.Is(lstatErr, os.ErrNotExist) {
					if pe.completedMoveAt(sidecarDest) {
						remaining = remaining[1:]
						if serr := s.saveTVPendingSidecars(ctx, clientID, series.ID, item.DownloadID, remaining, now); serr != nil {
							return serr
						}
						continue
					}
					if pe.Mode == string(importer.TransferModeMove) && pe.MoveSourceSHA256 == "" {
						return fmt.Errorf("pending sidecar source %q missing before transfer to %q: legacy move has no source digest; restore the original subtitle from the download or a verified backup and retry", pe.SourcePath, sidecarDest)
					}
					return fmt.Errorf("pending sidecar source %q missing before transfer to %q", pe.SourcePath, sidecarDest)
				}
				return fmt.Errorf("stat pending sidecar source %q: %w", sidecarSrc, lstatErr)
			}
			if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.Mode().IsRegular() {
				return fmt.Errorf("%w: refusing non-regular sidecar source %q", importer.ErrPathTraversal, sidecarSrc)
			}

			sidecarMode := importer.TransferMode(pe.Mode)
			if sidecarMode == "" {
				sidecarMode = effectiveEpisodeTransferMode("", item.Protocol, item.CanMoveFiles, settings.tvMediaManagement.hardlinkEnabled)
			}
			if sidecarMode == "" {
				sidecarMode = importer.TransferModeCopy
			}
			pe.SourcePath, pe.DestPath, pe.Mode = sidecarSrc, sidecarDest, string(sidecarMode)
			if sidecarMode == importer.TransferModeMove && pe.MoveSourceSHA256 == "" {
				if err := pe.recordMoveSource(resolvedSeriesDir); err != nil {
					return err
				}
				remaining[0] = pe
				if err := s.saveTVPendingSidecars(ctx, clientID, series.ID, item.DownloadID, remaining, now); err != nil {
					return err
				}
			}
			if err := s.validateTVImportFreeSpace(series, resolvedSeriesDir, settings.tvNaming, settings.tvMediaManagement, sidecarMode, item.Protocol, item.CanMoveFiles, nil, []tvPendingSidecarEntry{pe}); err != nil {
				return err
			}
			if err := s.transferSidecarSafely(ctx, sidecarSrc, sidecarDest, matchedRoot, sidecarMode, settings.tvMediaManagement.recycleBinPath); err != nil {
				return err
			}

			remaining = remaining[1:]
			if serr := s.saveTVPendingSidecars(ctx, clientID, series.ID, item.DownloadID, remaining, now); serr != nil {
				return serr
			}
		}
		return nil
	}

	// Legacy fallback when no durable pending sidecars were persisted prior to an interrupted attempt.
	if impRes == nil || !hasAlreadyImportedEpisodeFiles(impRes) || len(impRes.ImportedFiles) == 0 || strings.TrimSpace(item.OutputPath) == "" {
		return nil
	}

	mappings, err := s.loadRemotePathMappings(ctx)
	if err != nil {
		return fmt.Errorf("load remote path mappings for sidecar retry: %w", err)
	}
	mappedSource := importer.ApplyRemotePathMappings(clientHost, item.OutputPath, mappings)
	resolvedSource, matchedDownloadDir, err := importer.EnsureContainedInAny(allowedDirs, mappedSource)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	sourceInfo, statErr := os.Stat(resolvedSource)
	sourceIsDir := false
	sourceExists := true
	if statErr != nil {
		if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		sourceExists = false
	} else {
		sourceIsDir = sourceInfo.IsDir()
	}

	allowedExts := tvAllowedSidecarExtensions(settings.tvMediaManagement.extraFileExtensions)
	sourceVideos, sidecarPool, err := scanTVSidecarPool(resolvedSource, matchedDownloadDir, sourceIsDir, sourceExists, allowedExts)
	if err != nil {
		return err
	}
	if len(sidecarPool) == 0 {
		return nil
	}

	mode := effectiveEpisodeTransferMode("", item.Protocol, item.CanMoveFiles, settings.tvMediaManagement.hardlinkEnabled)
	isSingleVideo := isSingleNonSampleVideoPool(sourceVideos, len(impRes.ImportedFiles))
	claimed := make(map[string]bool)
	var planned []tvPendingSidecarEntry

	for _, impFile := range impRes.ImportedFiles {
		if !impFile.AlreadyImported || len(impFile.Episodes) == 0 {
			continue
		}
		videoDestPath := strings.TrimSpace(impFile.DestinationPath)
		if videoDestPath == "" {
			videoDestPath = episodeFileFullPath(resolvedSeriesDir, series, impFile.EpisodeFile)
		}
		if videoDestPath == "" {
			continue
		}

		videoSrcPath := matchSourceVideoForImportedEpisode(resolvedSource, sourceIsDir, sourceVideos, impFile)
		var srcStem, srcDir string
		if videoSrcPath != "" {
			srcStem = strings.TrimSuffix(filepath.Base(videoSrcPath), filepath.Ext(videoSrcPath))
			srcDir = filepath.Clean(filepath.Dir(videoSrcPath))
		} else if sourceIsDir {
			srcDir = filepath.Clean(resolvedSource)
		} else {
			srcDir = filepath.Clean(filepath.Dir(resolvedSource))
		}
		destBase := strings.TrimSuffix(videoDestPath, filepath.Ext(videoDestPath))

		for _, sidecarSrc := range sidecarPool {
			if claimed[sidecarSrc] {
				continue
			}
			ext := filepath.Ext(sidecarSrc)
			sidecarName := filepath.Base(sidecarSrc)
			sidecarStem := strings.TrimSuffix(sidecarName, ext)
			sameDir := filepath.Clean(filepath.Dir(sidecarSrc)) == srcDir

			suffix := ""
			matched := false
			if srcStem != "" && sameDir {
				if trimmed, ok := importer.TrimCaseFoldStemPrefix(sidecarStem, srcStem); ok {
					matched = true
					suffix = trimmed
				}
			}
			if !matched {
				if parsedSidecar := parser.ParseEpisodePath(sidecarSrc); parsedSidecar != nil && hasParsedTVEpisodeTarget(parsedSidecar) {
					if sameTVEpisodeNumberSet(parsedSidecar, impFile.Episodes) {
						matched = true
						suffix = extractTVSidecarLanguageSuffix(sidecarStem)
					}
				} else if isSingleVideo && sameDir && !importer.HasSampleName(sidecarSrc) {
					matched = true
					suffix = extractTVSidecarLanguageSuffix(sidecarStem)
				}
			}
			if !matched {
				continue
			}

			rawSidecarDest := destBase + suffix + ext
			sidecarDest, err := ensureContainedNonSymlinkLeaf(resolvedSeriesDir, rawSidecarDest)
			if err != nil {
				return err
			}
			if _, err := ensureContainedNonSymlinkLeaf(matchedRoot, sidecarDest); err != nil {
				return err
			}

			planned = append(planned, tvPendingSidecarEntry{SourcePath: sidecarSrc, DestPath: sidecarDest, Mode: string(mode)})
			claimed[sidecarSrc] = true
		}
	}
	if err := validateTVSidecarDestinations(planned); err != nil {
		return err
	}
	if err := s.validateTVImportFreeSpace(series, resolvedSeriesDir, settings.tvNaming, settings.tvMediaManagement, mode, item.Protocol, item.CanMoveFiles, nil, planned); err != nil {
		return err
	}
	for _, pe := range planned {
		if err := s.transferSidecarSafely(ctx, pe.SourcePath, pe.DestPath, matchedRoot, mode, settings.tvMediaManagement.recycleBinPath); err != nil {
			return err
		}
	}
	return nil
}

func (pe *tvPendingSidecarEntry) recordMoveSource(seriesDir string) error {
	digest, err := regularSidecarSHA256(pe.SourcePath)
	if err != nil {
		return fmt.Errorf("record pending move source %q: %w", pe.SourcePath, err)
	}
	pe.MoveSourceSHA256 = digest
	dest, err := ensureContainedNonSymlinkLeaf(seriesDir, pe.DestPath)
	if err != nil {
		pe.PriorMatchingDestID = new(string)
	} else if prior, err := regularSidecarSHA256(dest); prior == digest || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		// A matching or unverified prior destination cannot prove completion without a different file ID.
		id := scanTargetFileIdentity(dest)
		pe.PriorMatchingDestID = &id
	}
	return nil
}

func (pe tvPendingSidecarEntry) completedMoveAt(dest string) bool {
	if pe.Mode != string(importer.TransferModeMove) || pe.MoveSourceSHA256 == "" {
		return false
	}
	digest, err := regularSidecarSHA256(dest)
	if err != nil || digest != pe.MoveSourceSHA256 {
		return false
	}
	if pe.PriorMatchingDestID != nil {
		id := scanTargetFileIdentity(dest)
		return *pe.PriorMatchingDestID != "" && id != "" && id != *pe.PriorMatchingDestID
	}
	return true
}

func regularSidecarSHA256(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular sidecar", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) {
		return "", fmt.Errorf("%q changed before verification", path)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type sidecarFileIdentity struct {
	size            int64
	modTimeUnixNano int64
	sysID           string
}

func captureSidecarFileIdentity(path string) (sidecarFileIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return sidecarFileIdentity{}, fmt.Errorf("lstat sidecar source %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return sidecarFileIdentity{}, fmt.Errorf("sidecar source %q is not a regular file", path)
	}
	return sidecarFileIdentity{
		size:            info.Size(),
		modTimeUnixNano: info.ModTime().UnixNano(),
		sysID:           statSysID(info),
	}, nil
}

var (
	errSidecarSourceIdentityChanged = errors.New("file identity changed during transfer")
	errSidecarSourceNotRegular      = errors.New("source is no longer a regular file")
)

const sidecarMaxTempNameLen = 255

func sidecarSuffixedPath(dst, suffix string) string {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	if len(base)+len(suffix) <= sidecarMaxTempNameLen {
		return dst + suffix
	}
	sum := sha256.Sum256([]byte(base))
	hashTag := "." + hex.EncodeToString(sum[:8])
	budget := sidecarMaxTempNameLen - len(hashTag) - len(suffix)
	if budget < 0 {
		budget = 0
	}
	prefix := truncateUTF8Bytes(base, budget)
	return filepath.Join(dir, prefix+hashTag+suffix)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	if n == 0 && len(s) > 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size <= maxBytes {
			return s[:size]
		}
		return ""
	}
	return s[:n]
}

func removeMovedSidecarSourceIfVerified(sidecarSrc, sidecarDest string, expected sidecarFileIdentity) error {
	dstInfo, derr := os.Lstat(sidecarDest)
	if derr != nil {
		return fmt.Errorf("verify destination sidecar %q before removing source %q: %w", sidecarDest, sidecarSrc, derr)
	}
	if !dstInfo.Mode().IsRegular() {
		return fmt.Errorf("verify destination sidecar %q before removing source %q: destination is not a regular file", sidecarDest, sidecarSrc)
	}
	srcInfo, serr := os.Lstat(sidecarSrc)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("verify moved sidecar source %q before removal: %w", sidecarSrc, serr)
	}
	if !srcInfo.Mode().IsRegular() {
		return fmt.Errorf("refusing to remove moved sidecar source %q: %w", sidecarSrc, errSidecarSourceNotRegular)
	}
	actual := sidecarFileIdentity{
		size:            srcInfo.Size(),
		modTimeUnixNano: srcInfo.ModTime().UnixNano(),
		sysID:           statSysID(srcInfo),
	}
	if actual.size != expected.size || actual.modTimeUnixNano != expected.modTimeUnixNano || (expected.sysID != "" && actual.sysID != expected.sysID) {
		return fmt.Errorf("refusing to remove moved sidecar source %q: %w", sidecarSrc, errSidecarSourceIdentityChanged)
	}
	if rmErr := os.Remove(sidecarSrc); rmErr != nil && !os.IsNotExist(rmErr) {
		return fmt.Errorf("remove moved sidecar source %q: %w", sidecarSrc, rmErr)
	}
	return nil
}

func hasPathDotDotSegment(p string) bool {
	parts := strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	for _, seg := range parts {
		if seg == ".." {
			return true
		}
	}
	return false
}

// ensureContainedNonSymlinkLeaf validates that targetPath resides within baseDir without
// following a symlink at the final leaf component, preventing symlink targets inside the
// library from being removed or overwritten.
func ensureContainedNonSymlinkLeaf(baseDir, targetPath string) (string, error) {
	if hasPathDotDotSegment(targetPath) {
		return "", fmt.Errorf("%w: invalid sidecar destination %q", importer.ErrPathTraversal, targetPath)
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("resolve sidecar destination %q: %w", targetPath, err)
	}
	resolvedParent, err := importer.EnsureContained(baseDir, filepath.Dir(absTarget))
	if err != nil {
		return "", err
	}
	leafPath := filepath.Join(resolvedParent, filepath.Base(absTarget))
	if linfo, lerr := os.Lstat(leafPath); lerr == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: refusing symlink destination %q", importer.ErrPathTraversal, targetPath)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", fmt.Errorf("lstat %q: %w", leafPath, lerr)
	}
	return importer.EnsureContained(baseDir, leafPath)
}

func (s *Service) transferSidecarSafely(
	ctx context.Context,
	sidecarSrc string,
	sidecarDest string,
	matchedRoot string,
	sidecarMode importer.TransferMode,
	recycleBinPath string,
) error {
	return s.transferSidecarWithHooks(ctx, sidecarSrc, sidecarDest, matchedRoot, sidecarMode, recycleBinPath, importer.TransferHooks{})
}

func (s *Service) transferSidecarWithHooks(
	ctx context.Context,
	sidecarSrc string,
	sidecarDest string,
	matchedRoot string,
	sidecarMode importer.TransferMode,
	recycleBinPath string,
	hooks importer.TransferHooks,
) error {
	srcIdentity, err := captureSidecarFileIdentity(sidecarSrc)
	if err != nil {
		return err
	}

	linfo, lerr := os.Lstat(sidecarDest)
	if lerr != nil && !errors.Is(lerr, os.ErrNotExist) {
		return fmt.Errorf("stat existing sidecar %q: %w", sidecarDest, lerr)
	}
	if lerr == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: refusing symlink destination %q", importer.ErrPathTraversal, sidecarDest)
		}
		if !linfo.Mode().IsRegular() {
			return fmt.Errorf("replace existing sidecar %q: destination is not a regular file", sidecarDest)
		}
	}

	if err := os.MkdirAll(filepath.Dir(sidecarDest), 0o750); err != nil {
		return fmt.Errorf("create sidecar directory for %q: %w", sidecarDest, err)
	}

	// Reconcile any outstanding backup left by an interrupted prior sidecar replacement:
	// - If sidecarDest is missing, restore backupPath so the existing subtitle is recovered and
	//   safely replaced/recycled rather than lost.
	// - If sidecarDest already exists (validated above as a regular file), dispose of the leftover
	//   backup via the recycle bin (or remove it with error checking) before creating a new backup.
	backupPath := sidecarSuffixedPath(sidecarDest, importer.BackupFileSuffix)
	if binfo, berr := os.Lstat(backupPath); berr == nil {
		if binfo.Mode()&os.ModeSymlink != 0 || !binfo.Mode().IsRegular() {
			return fmt.Errorf("%w: refusing non-regular sidecar backup %q", importer.ErrPathTraversal, backupPath)
		}
		if errors.Is(lerr, os.ErrNotExist) {
			if rerr := os.Rename(backupPath, sidecarDest); rerr != nil {
				return fmt.Errorf("recover outstanding sidecar backup %q -> %q: %w", backupPath, sidecarDest, rerr)
			}
			linfo, lerr = os.Lstat(sidecarDest)
			if lerr != nil {
				return fmt.Errorf("stat recovered sidecar %q: %w", sidecarDest, lerr)
			}
			if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
				return fmt.Errorf("replace existing sidecar %q: destination is not a regular file", sidecarDest)
			}
		} else {
			if strings.TrimSpace(recycleBinPath) != "" {
				if rerr := moveSidecarBackupToRecycleBin(ctx, backupPath, sidecarDest, matchedRoot, recycleBinPath, hooks); rerr != nil {
					return fmt.Errorf("dispose outstanding sidecar backup %q: %w", backupPath, rerr)
				}
			} else if rmErr := os.Remove(backupPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("remove outstanding sidecar backup %q: %w", backupPath, rmErr)
			}
		}
	} else if !errors.Is(berr, os.ErrNotExist) {
		return fmt.Errorf("stat outstanding sidecar backup %q: %w", backupPath, berr)
	}

	sameSidecar, err := importer.SameFile(sidecarSrc, sidecarDest)
	if err != nil {
		return err
	}
	if sameSidecar {
		return nil
	}

	if lerr == nil {
		// Staged replacement: transfer to a temporary path first so any copy/cancellation failure
		// leaves the existing subtitle intact, then swap and recycle/remove the old backup.
		stagePath := sidecarSuffixedPath(sidecarDest, importer.TempFileSuffix)
		if sinfo, serr := os.Lstat(stagePath); serr == nil {
			if sinfo.Mode()&os.ModeSymlink != 0 || !sinfo.Mode().IsRegular() {
				return fmt.Errorf("%w: refusing non-regular sidecar stage file %q", importer.ErrPathTraversal, stagePath)
			}
			if rmErr := os.Remove(stagePath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("remove stale sidecar stage file %q: %w", stagePath, rmErr)
			}
		} else if !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("stat stale sidecar stage file %q: %w", stagePath, serr)
		}
		stageMode := sidecarMode
		if stageMode == importer.TransferModeMove {
			// Stage as a copy so sidecarSrc stays intact until promotion succeeds.
			stageMode = importer.TransferModeCopy
		}
		if _, terr := importer.TransferFile(ctx, sidecarSrc, stagePath, stageMode, hooks); terr != nil {
			_ = os.Remove(stagePath)
			return fmt.Errorf("stage replacement sidecar %q: %w", sidecarSrc, terr)
		}

		if berr := os.Rename(sidecarDest, backupPath); berr != nil {
			_ = os.Remove(stagePath)
			return fmt.Errorf("backup existing sidecar %q: %w", sidecarDest, berr)
		}
		if perr := os.Rename(stagePath, sidecarDest); perr != nil {
			_ = os.Remove(stagePath)
			if rerr := os.Rename(backupPath, sidecarDest); rerr != nil {
				return errors.Join(
					fmt.Errorf("promote staged sidecar %q: %w", sidecarDest, perr),
					fmt.Errorf("restore backup sidecar %q: %w", sidecarDest, rerr),
				)
			}
			return fmt.Errorf("promote staged sidecar %q: %w", sidecarDest, perr)
		}

		if strings.TrimSpace(recycleBinPath) != "" {
			if rerr := moveSidecarBackupToRecycleBin(ctx, backupPath, sidecarDest, matchedRoot, recycleBinPath, hooks); rerr != nil {
				return rerr
			}
		} else if rmErr := os.Remove(backupPath); rmErr != nil && !os.IsNotExist(rmErr) {
			return fmt.Errorf("remove replaced sidecar backup %q: %w", backupPath, rmErr)
		}

		if sidecarMode == importer.TransferModeMove {
			if rmErr := removeMovedSidecarSourceIfVerified(sidecarSrc, sidecarDest, srcIdentity); rmErr != nil {
				return rmErr
			}
		}
		return nil
	}

	sidecarRes, err := importer.TransferFile(ctx, sidecarSrc, sidecarDest, sidecarMode, hooks)
	if err != nil {
		return fmt.Errorf("transfer sidecar %q: %w", sidecarSrc, err)
	}
	if sidecarMode == importer.TransferModeMove && sidecarRes.FallbackCopied {
		if rmErr := removeMovedSidecarSourceIfVerified(sidecarSrc, sidecarDest, srcIdentity); rmErr != nil {
			return rmErr
		}
	}
	return nil
}

func moveSidecarBackupToRecycleBin(
	ctx context.Context,
	backupPath string,
	logicalOrigPath string,
	rootFolder string,
	recycleBinDir string,
	hooks importer.TransferHooks,
) error {
	backupID, idErr := captureSidecarFileIdentity(backupPath)
	if idErr != nil {
		return fmt.Errorf("inspect sidecar backup %q before recycle: %w", backupPath, idErr)
	}
	if err := os.MkdirAll(recycleBinDir, 0o750); err != nil {
		return fmt.Errorf("create recycle bin dir %q: %w", recycleBinDir, err)
	}
	realRoot, err := filepath.EvalSymlinks(rootFolder)
	if err != nil {
		return fmt.Errorf("resolve recycle root %q: %w", rootFolder, err)
	}
	rel, err := filepath.Rel(filepath.Clean(realRoot), filepath.Clean(logicalOrigPath))
	if err != nil {
		return fmt.Errorf("compute recycle bin relative path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: %q is outside %q", importer.ErrPathOutsideAllowedRoot, logicalOrigPath, realRoot)
	}
	rawRecycleDest := filepath.Join(recycleBinDir, rel)
	recycleDest, err := importer.EnsureContained(recycleBinDir, rawRecycleDest)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(recycleDest), 0o750); err != nil {
		return fmt.Errorf("create recycle bin subdir: %w", err)
	}
	if _, serr := os.Lstat(recycleDest); serr == nil {
		ext := filepath.Ext(recycleDest)
		stem := strings.TrimSuffix(recycleDest, ext)
		suffix := fmt.Sprintf(".%d%s", time.Now().UTC().UnixNano(), ext)
		recycleDest = sidecarSuffixedPath(stem, suffix)
	}
	transferRes, err := importer.TransferFile(ctx, backupPath, recycleDest, importer.TransferModeMove, hooks)
	if err != nil {
		return fmt.Errorf("move %q to recycle bin: %w", backupPath, err)
	}
	if transferRes.FallbackCopied {
		if err := removeMovedSidecarSourceIfVerified(backupPath, recycleDest, backupID); err != nil {
			if errors.Is(err, errSidecarSourceIdentityChanged) || errors.Is(err, errSidecarSourceNotRegular) {
				// Preserve the recycled copy when the source changed during transfer so the
				// original subtitle bytes are never discarded.
				return fmt.Errorf("remove %q after cross-device recycle copy: %w", backupPath, err)
			}
			if rbErr := os.Remove(recycleDest); rbErr != nil && !os.IsNotExist(rbErr) {
				return errors.Join(
					fmt.Errorf("remove %q after cross-device recycle copy: %w", backupPath, err),
					fmt.Errorf("rollback recycle copy %q: %w", recycleDest, rbErr),
				)
			}
			return fmt.Errorf("remove %q after cross-device recycle copy: %w", backupPath, err)
		}
	}
	return nil
}

func matchSourceVideoForImportedEpisode(
	resolvedSource string,
	sourceIsDir bool,
	sourceVideos []string,
	impFile importer.ImportedEpisodeFile,
) string {
	for _, vid := range sourceVideos {
		if parsed := parser.ParseEpisodePath(vid); parsed != nil && hasParsedTVEpisodeTarget(parsed) {
			if sameTVEpisodeNumberSet(parsed, impFile.Episodes) {
				return vid
			}
		}
	}
	if len(sourceVideos) == 1 {
		return sourceVideos[0]
	}
	if orig := strings.TrimSpace(impFile.EpisodeFile.OriginalFilePath); orig != "" {
		if sourceIsDir {
			return filepath.Join(resolvedSource, filepath.FromSlash(orig))
		}
		return filepath.Join(filepath.Dir(resolvedSource), filepath.Base(filepath.FromSlash(orig)))
	}
	if !sourceIsDir {
		return resolvedSource
	}
	return ""
}

func tvSidecarHasStemPrefix(fileName, vidStem string) bool {
	ext := filepath.Ext(fileName)
	base := strings.TrimSuffix(fileName, ext)
	_, ok := importer.TrimCaseFoldStemPrefix(base, vidStem)
	return ok
}

func hasParsedTVEpisodeTarget(info *domain.ParsedEpisodeInfo) bool {
	if info == nil {
		return false
	}
	return len(info.EpisodeNumbers) > 0 ||
		len(info.AbsoluteEpisodeNumbers) > 0 ||
		strings.TrimSpace(info.AirDate) != ""
}

func sameTVEpisodeNumberSet(parsed *domain.ParsedEpisodeInfo, matched []domain.Episode) bool {
	if parsed == nil || len(matched) == 0 {
		return false
	}
	if strings.TrimSpace(parsed.AirDate) != "" {
		return matched[0].AirDate == strings.TrimSpace(parsed.AirDate)
	}
	if len(parsed.EpisodeNumbers) > 0 {
		if len(parsed.EpisodeNumbers) != len(matched) {
			return false
		}
		epSet := make(map[int]struct{}, len(parsed.EpisodeNumbers))
		for _, n := range parsed.EpisodeNumbers {
			epSet[n] = struct{}{}
		}
		for _, ep := range matched {
			if ep.SeasonNumber != parsed.SeasonNumber {
				return false
			}
			if _, ok := epSet[ep.EpisodeNumber]; !ok {
				return false
			}
		}
		return true
	}
	if len(parsed.AbsoluteEpisodeNumbers) > 0 {
		if len(parsed.AbsoluteEpisodeNumbers) != len(matched) {
			return false
		}
		absSet := make(map[int]struct{}, len(parsed.AbsoluteEpisodeNumbers))
		for _, n := range parsed.AbsoluteEpisodeNumbers {
			absSet[n] = struct{}{}
		}
		for _, ep := range matched {
			if ep.AbsoluteEpisodeNumber == nil {
				return false
			}
			if _, ok := absSet[*ep.AbsoluteEpisodeNumber]; !ok {
				return false
			}
		}
		return true
	}
	return false
}

func extractTVSidecarLanguageSuffix(stem string) string {
	parts := strings.Split(stem, ".")
	if len(parts) < 2 {
		return ""
	}
	var suffixParts []string
	for i := len(parts) - 1; i >= 1; i-- {
		tok := strings.ToLower(parts[i])
		if isTVSubtitleTagToken(tok) {
			suffixParts = append([]string{parts[i]}, suffixParts...)
			continue
		}
		break
	}
	if len(suffixParts) == 0 {
		return ""
	}
	return "." + strings.Join(suffixParts, ".")
}

func isTVSubtitleTagToken(tok string) bool {
	switch tok {
	case "en", "eng", "english", "es", "spa", "fr", "fre", "fra", "de", "ger", "deu",
		"it", "ita", "ja", "jpn", "ko", "kor", "zh", "chi", "zho", "pt", "por", "ru", "rus",
		"nl", "dut", "nld", "sv", "swe", "no", "nor", "da", "dan", "fi", "fin", "pl", "pol",
		"forced", "sdh", "cc", "hi", "default":
		return true
	default:
		return false
	}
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
	dataMap := map[string]string{
		"message":        failMsg,
		"downloadClient": clientCfg.Name,
		"indexer":        meta.indexerName,
		"episodeIds":     string(epIDsJSON),
	}
	if clientCfg.ID > 0 {
		dataMap["downloadClientId"] = strconv.FormatInt(clientCfg.ID, 10)
	}
	dataJSON, err := json.Marshal(dataMap)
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
	}
	return ctx
}

type cachedFreeSpaceResult struct {
	avail int64
	err   error
}

func (s *Service) availableSpaceForSeriesCached(series domain.Series, cache map[string]cachedFreeSpaceResult) (int64, error) {
	targetPath := strings.TrimSpace(series.Path)
	if targetPath == "" {
		targetPath = strings.TrimSpace(series.RootFolderPath)
	}
	if targetPath == "" {
		return 0, fmt.Errorf("measure available disk space for series %q: destination path is empty", series.Title)
	}
	key := filepath.Clean(targetPath)
	if cache != nil {
		if cached, ok := cache[key]; ok {
			return cached.avail, cached.err
		}
	}
	avail, err := s.measureAvailableSpaceForPath(key)
	res := cachedFreeSpaceResult{avail: avail, err: err}
	if cache != nil {
		cache[key] = res
	}
	return res.avail, res.err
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

func (s *Service) loadSeriesForTitleMatching(ctx context.Context) (map[int64]domain.Series, []domain.Series, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListSeries(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series: %w", err)
	}
	if len(rows) == 0 {
		return map[int64]domain.Series{}, []domain.Series{}, nil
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

	list := make([]domain.Series, 0, len(rows))
	byID := make(map[int64]domain.Series, len(rows))
	for _, row := range rows {
		ser, cerr := seriesFromSQLC(row)
		if cerr != nil {
			return nil, nil, cerr
		}
		if alts := altsBySeries[row.ID]; len(alts) > 0 {
			ser.AlternateTitles = alts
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
