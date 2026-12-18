package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/parser"
)

var defaultTVCategories = []int{5000, 5030, 5040}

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
	tvCtx, err := s.buildTVEvalContext(ctx, tvState, criteria)
	if err != nil {
		return 0, err
	}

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
	tvCtx, err := s.buildTVEvalContext(ctx, tvState, criteria)
	if err != nil {
		return 0, err
	}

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
		tvCtx, err := s.buildTVEvalContext(ctx, tvState, criteria)
		if err != nil {
			grabErrs = append(grabErrs, err)
			continue
		}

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

		tvCtx, err := s.buildTVEvalContext(ctx, tvState, criteria)
		if err != nil {
			grabErrs = append(grabErrs, err)
			continue
		}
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

	tvCtx, err := s.buildTVEvalContext(ctx, tvState, nil)
	if err != nil {
		res.GrabErrors = append(res.GrabErrors, err.Error())
		return len(hubRes.Parsed)
	}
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
			if !errors.Is(gerr, errGrabOfFailedDownload) {
				// A release the client has failed is rejected, like
				// a blocklisted one: the next release is tried.
				grabErrs = append(grabErrs, gerr)
			}
			continue
		}

		grabbed++
		for _, ep := range d.RemoteEpisode.Episodes {
			newlyGrabbed[ep.ID] = struct{}{}
		}
	}

	return grabbed, newlyGrabbed, errors.Join(grabErrs...)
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
		matches := decision.MatchSeriesCandidatesByCleanTitle(candidates, cleanParsed)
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
	remote.Episodes = decision.MatchParsedEpisodes(*matchedSeries, ctx.EpisodesBySeries[matchedSeries.ID], parsed.Episode, parsed.SeasonNumbers)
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
		remote.Episodes = decision.MatchParsedEpisodes(*matchedSeries, ctx.EpisodesBySeries[matchedSeries.ID], parsed.Episode, parsed.SeasonNumbers)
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

func matchTitleToSeriesCandidates(title string, seriesList []domain.Series) []domain.Series {
	if strings.TrimSpace(title) == "" || len(seriesList) == 0 {
		return nil
	}
	parsed := parseEpisodeOrSeasonTitle(title)
	if parsed == nil || parsed.Episode == nil {
		return nil
	}
	cleanParsed := parser.CleanSeriesTitle(parsed.Episode.SeriesTitle)
	return decision.MatchSeriesCandidatesByCleanTitle(seriesList, cleanParsed)
}

func matchTitleToSeries(title string, seriesList []domain.Series) *domain.Series {
	matches := matchTitleToSeriesCandidates(title, seriesList)
	if len(matches) != 1 {
		return nil
	}
	cp := matches[0]
	return &cp
}
