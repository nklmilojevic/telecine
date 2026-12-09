package decision

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// EpisodeMapper resolves a parsed TV release to a RemoteEpisode containing matched Series and Episodes.
type EpisodeMapper func(parsed *parser.EpisodeParseResult, release domain.ReleaseInfo, ctx EpisodeDecisionContext) (RemoteEpisode, error)

// DefaultEpisodeSpecifications returns all standard Sonarr download decision specifications.
func DefaultEpisodeSpecifications() []EpisodeSpecification {
	return []EpisodeSpecification{
		EpisodeQualityAllowedByProfileSpecification{},
		EpisodeCustomFormatAllowedByProfileSpecification{},
		EpisodeUpgradeAllowedSpecification{},
		EpisodeUpgradeDiskSpecification{},
		EpisodeAnimeVersionUpgradeSpecification{},
		EpisodeProperSpecification{},
		EpisodeRepackSpecification{},
		EpisodeAcceptableSizeSpecification{},
		EpisodeMaximumSizeSpecification{},
		EpisodeMinimumAgeSpecification{},
		EpisodeRetentionSpecification{},
		EpisodeProtocolSpecification{},
		EpisodeRawDiskSpecification{},
		NewEpisodeReleaseRestrictionsSpecification(),
		EpisodeNotSampleSpecification{},
		EpisodeTorrentSeedingSpecification{},
		EpisodeSeriesSpecification{},
		EpisodeSeasonMatchSpecification{},
		EpisodeSingleEpisodeSearchMatchSpecification{},
		EpisodeRequestedSpecification{},
		EpisodeFullSeasonSpecification{},
		EpisodeMultiSeasonSpecification{},
		EpisodeSeasonPackOnlySpecification{},
		EpisodeSplitEpisodeSpecification{},
		EpisodeSceneMappingSpecification{},
		EpisodeMonitoredSpecification{},
		EpisodeAirDateSpecification{},
		EpisodeSameEpisodesGrabSpecification{},
		EpisodeAlreadyImportedSpecification{},
		EpisodeHistorySpecification{},
		EpisodeQueueSpecification{},
		EpisodePendingSpecification{},
		EpisodeBlockedIndexerSpecification{},
		EpisodeIndexerTagSpecification{},
		EpisodeDelaySpecification{},
		EpisodeBlocklistSpecification{},
		EpisodeFreeSpaceSpecification{},
		EpisodeDeletedEpisodeFileSpecification{},
	}
}

// EpisodeEngine evaluates RemoteEpisodes and raw TV releases against an ordered set of EpisodeSpecifications.
type EpisodeEngine struct {
	specs  []EpisodeSpecification
	mapper EpisodeMapper
}

// NewEpisodeEngine constructs an EpisodeEngine with the given specifications,
// or DefaultEpisodeSpecifications when none are passed.
func NewEpisodeEngine(specs ...EpisodeSpecification) *EpisodeEngine {
	return NewEpisodeEngineWithMapper(nil, specs...)
}

// NewEpisodeEngineWithMapper constructs an EpisodeEngine with a custom EpisodeMapper and specification list.
func NewEpisodeEngineWithMapper(mapper EpisodeMapper, specs ...EpisodeSpecification) *EpisodeEngine {
	if len(specs) == 0 {
		specs = DefaultEpisodeSpecifications()
	}
	if mapper == nil {
		mapper = defaultEpisodeMapper
	}
	copied := make([]EpisodeSpecification, len(specs))
	copy(copied, specs)
	return &EpisodeEngine{
		specs:  copied,
		mapper: mapper,
	}
}

// Evaluate computes Languages and Custom Formats when needed and evaluates all specifications
// against remote, ordered by Priority group (stopping after the first rejecting group).
func (e *EpisodeEngine) Evaluate(ctx EpisodeDecisionContext, remote RemoteEpisode) EpisodeDecision {
	if remote.Series == nil {
		return newEpisodeDecision(remote, []Rejection{
			*reject(RejectionUnknownSeries, "Unknown Series", RejectionPermanent),
		})
	}
	if len(remote.Episodes) == 0 {
		return newEpisodeDecision(remote, []Rejection{
			*reject(RejectionUnknownEpisode, "Unable to identify correct episode(s) using release name and scene mappings", RejectionPermanent),
		})
	}

	if len(remote.Languages) == 0 {
		remote.Languages = aggregateEpisodeLanguages(remote.Series, remote.EffectiveParsed(), remote.Release, ctx)
	}

	if len(remote.CustomFormats) == 0 && len(ctx.CustomFormats) > 0 {
		input := newCustomFormatInputFromEpisodeRelease(*remote.Series, remote.EffectiveParsed(), remote.Release, remote.Languages)
		if matched, err := ctx.formatEvaluator().Calculate(ctx.CustomFormats, input); err == nil {
			remote.CustomFormats = matched
			remote.CustomFormatScore = customformat.Score(ctx.effectiveProfile(remote), matched)
		}
	}

	remote.DownloadAllowed = len(remote.Episodes) > 0

	var rejections []Rejection
	for _, group := range groupEpisodeSpecs(e.specs) {
		var groupRejections []Rejection
		for _, spec := range group.specs {
			if r := spec.IsSatisfiedBy(remote, ctx); r != nil {
				groupRejections = append(groupRejections, *r)
			}
		}
		if len(groupRejections) > 0 {
			rejections = groupRejections
			break
		}
	}

	return newEpisodeDecision(remote, rejections)
}

// EvaluateAll evaluates a batch of pre-mapped RemoteEpisodes.
func (e *EpisodeEngine) EvaluateAll(ctx EpisodeDecisionContext, remotes []RemoteEpisode) []EpisodeDecision {
	out := make([]EpisodeDecision, 0, len(remotes))
	for _, remote := range remotes {
		out = append(out, e.Evaluate(ctx, remote))
	}
	return out
}

// EvaluateReleases parses, maps, scores, and runs specifications against a batch of raw TV releases.
func (e *EpisodeEngine) EvaluateReleases(ctx EpisodeDecisionContext, releases []domain.ReleaseInfo) []EpisodeDecision {
	source := resolveEpisodeReleaseSource(ctx)
	decisions := make([]EpisodeDecision, 0, len(releases))

	for _, rel := range releases {
		parsedRes := parser.ParseEpisodeTitleDetailed(rel.Title)
		if parsedRes == nil {
			parsedRes = parser.ParseSeasonTitle(rel.Title)
		}

		if parsedRes == nil || parsedRes.Episode == nil || strings.TrimSpace(parsedRes.Episode.SeriesTitle) == "" {
			if ctx.isSearch() {
				fallback := &domain.ParsedEpisodeInfo{
					ReleaseTitle: rel.Title,
					Languages:    parser.ParseLanguages(rel.Title),
					Quality:      parser.ParseQuality(rel.Title),
				}
				remote := RemoteEpisode{
					Release:           rel,
					ParsedEpisodeInfo: fallback,
					Languages:         fallback.Languages,
					ReleaseSource:     source,
				}
				decisions = append(decisions, newEpisodeDecision(remote, []Rejection{
					*reject(RejectionUnableToParse, "Unable to parse release", RejectionPermanent),
				}))
			}
			continue
		}

		remote, err := e.mapper(parsedRes, rel, ctx)
		if err != nil {
			remote.Release = rel
			remote.ReleaseSource = source
			if remote.ParsedEpisodeInfo == nil {
				remote.ParsedEpisodeInfo = parsedRes.Episode
			}
			decisions = append(decisions, newEpisodeDecision(remote, []Rejection{
				*reject(RejectionError, "Unexpected error processing release: "+err.Error(), RejectionPermanent),
			}))
			continue
		}

		remote.Release = rel
		if remote.ReleaseSource == "" {
			remote.ReleaseSource = source
		}
		if remote.ParsedEpisodeInfo == nil {
			remote.ParsedEpisodeInfo = parsedRes.Episode
		}
		if len(remote.SeasonNumbers) == 0 && len(parsedRes.SeasonNumbers) > 0 {
			remote.SeasonNumbers = parsedRes.SeasonNumbers
		}

		if remote.Series == nil {
			switch {
			case len(remote.AmbiguousSeries) > 0:
				names := make([]string, 0, len(remote.AmbiguousSeries))
				for _, s := range remote.AmbiguousSeries {
					names = append(names, s.Title)
				}
				decisions = append(decisions, newEpisodeDecision(remote, []Rejection{
					*reject(RejectionMultipleSeries, fmt.Sprintf("Matches multiple series: %s", strings.Join(names, ", ")), RejectionPermanent),
				}))
			case remote.MatchesAnotherSeriesTVDBID != nil:
				decisions = append(decisions, newEpisodeDecision(remote, []Rejection{
					*reject(RejectionMatchesAnotherSeries, fmt.Sprintf("%s matches an alias for series with TVDB ID: %d", parsedRes.Episode.SeriesTitle, *remote.MatchesAnotherSeriesTVDBID), RejectionPermanent),
				}))
			default:
				decisions = append(decisions, newEpisodeDecision(remote, []Rejection{
					*reject(RejectionUnknownSeries, "Unknown Series", RejectionPermanent),
				}))
			}
			continue
		}

		if len(remote.Episodes) == 0 {
			decisions = append(decisions, newEpisodeDecision(remote, []Rejection{
				*reject(RejectionUnknownEpisode, "Unable to identify correct episode(s) using release name and scene mappings", RejectionPermanent),
			}))
			continue
		}

		decisions = append(decisions, e.Evaluate(ctx, remote))
	}

	return decisions
}

type episodeSpecGroup struct {
	priority SpecPriority
	specs    []EpisodeSpecification
}

func groupEpisodeSpecs(specs []EpisodeSpecification) []episodeSpecGroup {
	if len(specs) == 0 {
		return nil
	}
	byPriority := make(map[SpecPriority][]EpisodeSpecification)
	priorities := make([]SpecPriority, 0, 2)
	for _, s := range specs {
		if s == nil {
			continue
		}
		p := s.Priority()
		if _, exists := byPriority[p]; !exists {
			priorities = append(priorities, p)
		}
		byPriority[p] = append(byPriority[p], s)
	}
	slices.Sort(priorities)
	groups := make([]episodeSpecGroup, 0, len(priorities))
	for _, p := range priorities {
		groups = append(groups, episodeSpecGroup{
			priority: p,
			specs:    byPriority[p],
		})
	}
	return groups
}

func resolveEpisodeReleaseSource(ctx EpisodeDecisionContext) ReleaseSource {
	if ctx.SearchCriteria == nil {
		if ctx.IsPushedRelease {
			return ReleaseSourceReleasePush
		}
		return ReleaseSourceRSS
	}
	if ctx.SearchCriteria.InteractiveSearch {
		return ReleaseSourceInteractiveSearch
	}
	if ctx.SearchCriteria.UserInvokedSearch {
		return ReleaseSourceUserInvokedSearch
	}
	return ReleaseSourceSearch
}

func defaultEpisodeMapper(parsed *parser.EpisodeParseResult, release domain.ReleaseInfo, ctx EpisodeDecisionContext) (RemoteEpisode, error) {
	var remote RemoteEpisode
	if parsed != nil {
		remote.ParsedEpisodeInfo = parsed.Episode
		remote.SeasonNumbers = parsed.SeasonNumbers
	}

	var matchedSeries *domain.Series
	if len(ctx.SeriesList) > 0 && parsed != nil && parsed.Episode != nil {
		cleanParsed := parser.CleanSeriesTitle(parsed.Episode.SeriesTitle)
		var matches []domain.Series
		for i := range ctx.SeriesList {
			s := ctx.SeriesList[i]
			if parser.CleanSeriesTitle(s.Title) == cleanParsed || (s.CleanTitle != "" && s.CleanTitle == cleanParsed) {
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
	eps := ctx.EpisodesBySeries[matchedSeries.ID]
	if parsed != nil && parsed.Episode != nil {
		var matchedEps []domain.Episode
		if parsed.Episode.FullSeason {
			for _, ep := range eps {
				if slices.Contains(parsed.SeasonNumbers, ep.SeasonNumber) || ep.SeasonNumber == parsed.Episode.SeasonNumber {
					matchedEps = append(matchedEps, ep)
				}
			}
		} else {
			for _, ep := range eps {
				if ep.SeasonNumber == parsed.Episode.SeasonNumber && slices.Contains(parsed.Episode.EpisodeNumbers, ep.EpisodeNumber) {
					matchedEps = append(matchedEps, ep)
				}
			}
		}
		remote.Episodes = matchedEps
	}

	return remote, nil
}

func aggregateEpisodeLanguages(series *domain.Series, parsed domain.ParsedEpisodeInfo, release domain.ReleaseInfo, ctx EpisodeDecisionContext) []domain.Language {
	var langs []domain.Language
	if len(release.Languages) > 0 {
		langs = append(langs, release.Languages...)
	} else {
		langs = append(langs, parsed.Languages...)
	}

	if release.Title != "" && parser.HasMultipleLanguages(release.Title) {
		if idx, ok := ctx.effectiveIndexer(release.IndexerID); ok {
			var multiIDs []int
			switch s := idx.Settings.(type) {
			case domain.NewznabSettings:
				multiIDs = s.MultiLanguages
			case domain.TorznabSettings:
				multiIDs = s.MultiLanguages
			}
			for _, id := range multiIDs {
				if lang, ok := domain.LanguageByID(id); ok {
					if len(langs) == 0 || (len(langs) == 1 && langs[0].ID == domain.LanguageUnknown.ID) {
						langs = []domain.Language{lang}
					} else if !containsLanguage(langs, lang) {
						langs = append(langs, lang)
					}
				}
			}
		}
	}

	if series != nil && series.OriginalLanguage.ID != 0 {
		if len(langs) == 0 || (len(langs) == 1 && langs[0].ID == domain.LanguageUnknown.ID) {
			langs = []domain.Language{series.OriginalLanguage}
		}
	}

	return langs
}

// PrioritizeEpisodeDecisions ranks TV decisions per series using Sonarr's DownloadDecisionComparer order:
// quality weight & revision, CF score, preferred protocol, season-pack & episode count, episode number,
// indexer priority, torrent seeders/peers, usenet age, and preferred/largest size.
func PrioritizeEpisodeDecisions(decisions []EpisodeDecision, profile domain.QualityProfile, delayProfiles []DelayProfile) []EpisodeDecision {
	ctx := DefaultEpisodeDecisionContext()
	ctx.Profile = profile
	ctx.DelayProfiles = delayProfiles
	return PrioritizeEpisodeDecisionsWithContext(decisions, ctx)
}

// PrioritizeEpisodeDecisionsWithContext ranks TV decisions per series using full EpisodeDecisionContext settings.
// Unmapped decisions (RemoteEpisode.Series == nil) are preserved at the end.
func PrioritizeEpisodeDecisionsWithContext(decisions []EpisodeDecision, ctx EpisodeDecisionContext) []EpisodeDecision {
	if len(decisions) <= 1 {
		out := make([]EpisodeDecision, len(decisions))
		copy(out, decisions)
		return out
	}

	var seriesOrder []int64
	bySeries := make(map[int64][]EpisodeDecision)
	var unmapped []EpisodeDecision

	for _, d := range decisions {
		if d.RemoteEpisode.Series == nil {
			unmapped = append(unmapped, d)
			continue
		}
		id := d.RemoteEpisode.Series.ID
		if _, exists := bySeries[id]; !exists {
			seriesOrder = append(seriesOrder, id)
		}
		bySeries[id] = append(bySeries[id], d)
	}

	out := make([]EpisodeDecision, 0, len(decisions))
	for _, id := range seriesOrder {
		group := bySeries[id]
		slices.SortStableFunc(group, func(a, b EpisodeDecision) int {
			return CompareEpisodeDecisions(b, a, ctx)
		})
		out = append(out, group...)
	}

	out = append(out, unmapped...)
	return out
}

// CompareEpisodeDecisions compares two EpisodeDecisions according to Sonarr's DownloadDecisionComparer.
// Returns > 0 when x is preferred over y, < 0 when y is preferred over x, and 0 when tied.
func CompareEpisodeDecisions(x, y EpisodeDecision, ctx EpisodeDecisionContext) int {
	comparers := []func(EpisodeDecision, EpisodeDecision, EpisodeDecisionContext) int{
		compareEpisodeQuality,
		compareEpisodeCustomFormatScore,
		compareEpisodeProtocol,
		compareEpisodeCount,
		compareEpisodeNumber,
		compareEpisodeIndexerPriority,
		compareEpisodePeersIfTorrent,
		compareEpisodeAgeIfUsenet,
		compareEpisodeSize,
	}
	for _, fn := range comparers {
		if res := fn(x, y, ctx); res != 0 {
			return res
		}
	}
	return 0
}

func compareEpisodeQuality(x, y EpisodeDecision, ctx EpisodeDecisionContext) int {
	profX := ctx.effectiveProfile(x.RemoteEpisode)
	profY := ctx.effectiveProfile(y.RemoteEpisode)
	qX := x.RemoteEpisode.EffectiveParsed().Quality
	qY := y.RemoteEpisode.EffectiveParsed().Quality

	idxX, _ := ProfileQualityIndex(profX, qX.Quality.ID, false)
	idxY, _ := ProfileQualityIndex(profY, qY.Quality.ID, false)
	if res := cmp.Compare(idxX, idxY); res != 0 {
		return res
	}

	if effectiveProperDownloadType(ctx.PropersAndRepacksMode) == ProperDownloadDoNotPrefer {
		return 0
	}
	return qX.Revision.Compare(qY.Revision)
}

func compareEpisodeCustomFormatScore(x, y EpisodeDecision, _ EpisodeDecisionContext) int {
	return cmp.Compare(x.RemoteEpisode.CustomFormatScore, y.RemoteEpisode.CustomFormatScore)
}

func compareEpisodeProtocol(x, y EpisodeDecision, ctx EpisodeDecisionContext) int {
	dpX := ctx.effectiveDelayProfile(seriesTags(x.RemoteEpisode.Series))
	dpY := ctx.effectiveDelayProfile(seriesTags(y.RemoteEpisode.Series))
	prefX := x.RemoteEpisode.Release.Protocol == dpX.PreferredProtocol
	prefY := y.RemoteEpisode.Release.Protocol == dpY.PreferredProtocol
	if prefX == prefY {
		return 0
	}
	if prefX {
		return 1
	}
	return -1
}

func compareEpisodeCount(x, y EpisodeDecision, _ EpisodeDecisionContext) int {
	fsX := x.RemoteEpisode.EffectiveParsed().FullSeason
	fsY := y.RemoteEpisode.EffectiveParsed().FullSeason
	if fsX != fsY {
		if fsX {
			return 1
		}
		return -1
	}

	isAnime := x.RemoteEpisode.Series != nil && y.RemoteEpisode.Series != nil &&
		x.RemoteEpisode.Series.SeriesType == domain.SeriesTypeAnime &&
		y.RemoteEpisode.Series.SeriesType == domain.SeriesTypeAnime

	if isAnime {
		return cmp.Compare(len(x.RemoteEpisode.Episodes), len(y.RemoteEpisode.Episodes))
	}
	return cmp.Compare(len(y.RemoteEpisode.Episodes), len(x.RemoteEpisode.Episodes))
}

func compareEpisodeNumber(x, y EpisodeDecision, _ EpisodeDecisionContext) int {
	return cmp.Compare(minEpisodeNumber(y.RemoteEpisode.Episodes), minEpisodeNumber(x.RemoteEpisode.Episodes))
}

func minEpisodeNumber(eps []domain.Episode) int {
	if len(eps) == 0 {
		return 0
	}
	m := eps[0].EpisodeNumber
	for _, ep := range eps[1:] {
		if ep.EpisodeNumber < m {
			m = ep.EpisodeNumber
		}
	}
	return m
}

func compareEpisodeIndexerPriority(x, y EpisodeDecision, _ EpisodeDecisionContext) int {
	return cmp.Compare(y.RemoteEpisode.Release.IndexerPriority, x.RemoteEpisode.Release.IndexerPriority)
}

func compareEpisodePeersIfTorrent(x, y EpisodeDecision, _ EpisodeDecisionContext) int {
	if x.RemoteEpisode.Release.Protocol != domain.ProtocolTorrent || y.RemoteEpisode.Release.Protocol != domain.ProtocolTorrent {
		return 0
	}
	if res := cmp.Compare(log10Rounded(x.RemoteEpisode.Release.Seeders), log10Rounded(y.RemoteEpisode.Release.Seeders)); res != 0 {
		return res
	}
	return cmp.Compare(log10Rounded(x.RemoteEpisode.Release.Peers), log10Rounded(y.RemoteEpisode.Release.Peers))
}

func compareEpisodeAgeIfUsenet(x, y EpisodeDecision, ctx EpisodeDecisionContext) int {
	if x.RemoteEpisode.Release.Protocol != domain.ProtocolUsenet || y.RemoteEpisode.Release.Protocol != domain.ProtocolUsenet {
		return 0
	}
	return cmp.Compare(usenetAgeScore(x.RemoteEpisode.Release, EvalContext{Now: ctx.effectiveNow()}), usenetAgeScore(y.RemoteEpisode.Release, EvalContext{Now: ctx.effectiveNow()}))
}

func compareEpisodeSize(x, y EpisodeDecision, ctx EpisodeDecisionContext) int {
	return cmp.Compare(episodeSizePreferenceScore(x.RemoteEpisode, ctx), episodeSizePreferenceScore(y.RemoteEpisode, ctx))
}

func episodeSizePreferenceScore(remote RemoteEpisode, ctx EpisodeDecisionContext) int64 {
	profile := ctx.effectiveProfile(remote)
	parsed := remote.EffectiveParsed()
	bounds, ok := ctx.effectiveQualityBounds(profile, parsed.Quality.Quality.ID)

	runtime := episodeComparisonRuntime(remote)
	if ok && bounds.PreferredSize != nil && runtime > 0 {
		preferredReleaseSize := int64(runtime) * megabytesFloatToBytes(*bounds.PreferredSize)
		diff := roundToStep(remote.Release.Size-preferredReleaseSize, sizeRoundingStep)
		if diff < 0 {
			diff = -diff
		}
		return -diff
	}
	return roundToStep(remote.Release.Size, sizeRoundingStep)
}

func episodeComparisonRuntime(remote RemoteEpisode) int {
	seriesRuntime := 0
	if remote.Series != nil {
		seriesRuntime = remote.Series.Runtime
	}
	if len(remote.Episodes) == 0 {
		return seriesRuntime
	}
	total := 0
	for _, ep := range remote.Episodes {
		if ep.Runtime > 0 {
			total += ep.Runtime
		} else {
			total += seriesRuntime
		}
	}
	return total
}
