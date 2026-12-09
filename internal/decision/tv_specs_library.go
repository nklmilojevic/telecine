package decision

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// EpisodeSeriesSpecification verifies a search result maps to the searched Series ID.
type EpisodeSeriesSpecification struct{}

func (EpisodeSeriesSpecification) Name() string           { return "SeriesSpecification" }
func (EpisodeSeriesSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeSeriesSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.SearchCriteria == nil || ctx.SearchCriteria.SeriesID == 0 || remote.Series == nil {
		return nil
	}
	if remote.Series.ID != ctx.SearchCriteria.SeriesID {
		return reject(RejectionWrongSeries, "Wrong series", RejectionPermanent)
	}
	return nil
}

// EpisodeSeasonMatchSpecification verifies a season search result matches the searched season number.
type EpisodeSeasonMatchSpecification struct{}

func (EpisodeSeasonMatchSpecification) Name() string           { return "SeasonMatchSpecification" }
func (EpisodeSeasonMatchSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeSeasonMatchSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.SearchCriteria == nil || ctx.SearchCriteria.Kind != EpisodeSearchSeason {
		return nil
	}
	seasons := remote.EffectiveSeasonNumbers()
	matches := false
	if len(seasons) > 0 {
		matches = slices.Contains(seasons, ctx.SearchCriteria.SeasonNumber)
	} else {
		matches = ctx.SearchCriteria.SeasonNumber == remote.MappedSeasonNumber
	}
	if !matches {
		return reject(RejectionWrongSeason, "Wrong season", RejectionPermanent)
	}
	return nil
}

// EpisodeSingleEpisodeSearchMatchSpecification verifies single-episode and anime search criteria matches.
type EpisodeSingleEpisodeSearchMatchSpecification struct{}

func (EpisodeSingleEpisodeSearchMatchSpecification) Name() string {
	return "SingleEpisodeSearchMatchSpecification"
}

func (EpisodeSingleEpisodeSearchMatchSpecification) Priority() SpecPriority {
	return PriorityDefault
}

func (EpisodeSingleEpisodeSearchMatchSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.SearchCriteria == nil {
		return nil
	}

	parsed := remote.EffectiveParsed()
	switch ctx.SearchCriteria.Kind {
	case EpisodeSearchSingle:
		seasons := remote.EffectiveSeasonNumbers()
		seasonMatches := false
		if len(seasons) > 0 {
			seasonMatches = slices.Contains(seasons, ctx.SearchCriteria.SeasonNumber)
		} else {
			seasonMatches = ctx.SearchCriteria.SeasonNumber == remote.MappedSeasonNumber
		}
		if !seasonMatches {
			return reject(RejectionWrongSeason, "Wrong season", RejectionPermanent)
		}
		if len(parsed.EpisodeNumbers) == 0 {
			return reject(RejectionFullSeason, "Full season pack", RejectionPermanent)
		}
		if !slices.Contains(parsed.EpisodeNumbers, ctx.SearchCriteria.EpisodeNumber) {
			return reject(RejectionWrongEpisode, "Wrong episode", RejectionPermanent)
		}
	case EpisodeSearchAnime:
		if parsed.FullSeason && !ctx.SearchCriteria.IsSeasonSearch {
			return reject(RejectionFullSeason, "Full season pack", RejectionPermanent)
		}
	}
	return nil
}

// EpisodeRequestedSpecification ensures a search result overlaps the episodes requested in SearchCriteria.
type EpisodeRequestedSpecification struct{}

func (EpisodeRequestedSpecification) Name() string           { return "EpisodeRequestedSpecification" }
func (EpisodeRequestedSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeRequestedSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.SearchCriteria == nil {
		return nil
	}
	criteriaIDs := make([]int64, 0, len(ctx.SearchCriteria.EpisodeIDs)+len(ctx.SearchCriteria.Episodes))
	criteriaIDs = append(criteriaIDs, ctx.SearchCriteria.EpisodeIDs...)
	for _, ep := range ctx.SearchCriteria.Episodes {
		criteriaIDs = append(criteriaIDs, ep.ID)
	}
	if len(criteriaIDs) == 0 {
		return nil
	}
	for _, ep := range remote.Episodes {
		if slices.Contains(criteriaIDs, ep.ID) {
			return nil
		}
	}
	return reject(RejectionWrongEpisode, "Episode wasn't requested", RejectionPermanent)
}

// EpisodeFullSeasonSpecification rejects full-season packs when any episode has not aired yet
// (unless allowed by all matching ReleaseProfiles).
type EpisodeFullSeasonSpecification struct{}

func (EpisodeFullSeasonSpecification) Name() string           { return "FullSeasonSpecification" }
func (EpisodeFullSeasonSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeFullSeasonSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if !remote.EffectiveParsed().FullSeason {
		return nil
	}
	if allowedWithoutAllEpisodesAired(remote, ctx) {
		return nil
	}

	cutoff := ctx.effectiveNow().Add(24 * time.Hour)
	for _, ep := range remote.Episodes {
		if ep.AirDateUTC == nil || ep.AirDateUTC.After(cutoff) {
			return reject(
				RejectionFullSeasonNotAired,
				"Full season release rejected. All episodes haven't aired yet.",
				RejectionPermanent,
			)
		}
	}
	return nil
}

func allowedWithoutAllEpisodesAired(remote RemoteEpisode, ctx EpisodeDecisionContext) bool {
	applicable := enabledReleaseProfiles(ctx.ReleaseProfiles, seriesTags(remote.Series), remote.Release.IndexerID)
	if len(applicable) == 0 {
		return false
	}
	// Most restrictive applicable ReleaseProfile wins.
	for _, rp := range applicable {
		if !rp.AllowSeasonPackWithoutAllEpisodesAired {
			return false
		}
	}
	return true
}

// EpisodeMultiSeasonSpecification rejects multi-season packs during automated evaluation.
type EpisodeMultiSeasonSpecification struct{}

func (EpisodeMultiSeasonSpecification) Name() string           { return "MultiSeasonSpecification" }
func (EpisodeMultiSeasonSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeMultiSeasonSpecification) IsSatisfiedBy(remote RemoteEpisode, _ EpisodeDecisionContext) *Rejection {
	if remote.EffectiveParsed().IsMultiSeason {
		return reject(
			RejectionMultiSeason,
			"Multi-season release, not grabbed automatically. Grab it from interactive search to import all seasons",
			RejectionPermanent,
		)
	}
	return nil
}

// EpisodeSeasonPackOnlySpecification rejects single-episode releases during multi-episode season searches
// when the release specifies a SeasonSearchMaximumSingleEpisodeAge and the season aired older than that limit.
type EpisodeSeasonPackOnlySpecification struct{}

func (EpisodeSeasonPackOnlySpecification) Name() string           { return "SeasonPackOnlySpecification" }
func (EpisodeSeasonPackOnlySpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeSeasonPackOnlySpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.SearchCriteria == nil {
		return nil
	}
	if len(ctx.SearchCriteria.Episodes) == 1 || len(ctx.SearchCriteria.EpisodeIDs) == 1 {
		return nil
	}
	maxAgeDays := remote.SeasonSearchMaximumSingleEpisodeAge
	if maxAgeDays <= 0 || remote.Series == nil || remote.Series.SeriesType != domain.SeriesTypeStandard {
		return nil
	}
	if remote.EffectiveParsed().FullSeason || len(remote.Episodes) == 0 {
		return nil
	}

	targetSeason := remote.Episodes[0].SeasonNumber
	var latestAirDate *time.Time
	for i := range ctx.SearchCriteria.Episodes {
		ep := ctx.SearchCriteria.Episodes[i]
		if ep.AirDateUTC == nil || ep.SeasonNumber != targetSeason {
			continue
		}
		if latestAirDate == nil || ep.AirDateUTC.After(*latestAirDate) {
			t := *ep.AirDateUTC
			latestAirDate = &t
		}
	}
	if latestAirDate != nil && latestAirDate.Before(ctx.effectiveNow().Add(-time.Duration(maxAgeDays)*24*time.Hour)) {
		return reject(
			RejectionNotSeasonPack,
			fmt.Sprintf("Last episode in this season aired more than %d days ago, season pack required.", maxAgeDays),
			RejectionPermanent,
		)
	}
	return nil
}

// EpisodeSplitEpisodeSpecification rejects split-episode releases.
type EpisodeSplitEpisodeSpecification struct{}

func (EpisodeSplitEpisodeSpecification) Name() string           { return "SplitEpisodeSpecification" }
func (EpisodeSplitEpisodeSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeSplitEpisodeSpecification) IsSatisfiedBy(remote RemoteEpisode, _ EpisodeDecisionContext) *Rejection {
	if remote.EffectiveParsed().IsSplitEpisode {
		return reject(RejectionSplitEpisode, "Split episode releases are not supported", RejectionPermanent)
	}
	return nil
}

// EpisodeSceneMappingSpecification temporarily rejects releases whose scene mapping origin is ambiguous ("mixed").
type EpisodeSceneMappingSpecification struct{}

func (EpisodeSceneMappingSpecification) Name() string           { return "SceneMappingSpecification" }
func (EpisodeSceneMappingSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeSceneMappingSpecification) IsSatisfiedBy(remote RemoteEpisode, _ EpisodeDecisionContext) *Rejection {
	origin := strings.ToLower(strings.TrimSpace(remote.SceneMappingOrigin))
	if origin == "mixed" || strings.HasPrefix(origin, "mixed:") {
		if strings.TrimSpace(remote.SceneMappingComment) != "" {
			return reject(RejectionAmbiguousNumbering, "Ambiguous numbering: "+remote.SceneMappingComment, RejectionTemporary)
		}
		return reject(RejectionAmbiguousNumbering, "Ambiguous numbering", RejectionTemporary)
	}
	return nil
}

// EpisodeMonitoredSpecification rejects unmonitored series or unmonitored episodes unless MonitoredEpisodesOnly is false.
type EpisodeMonitoredSpecification struct{}

func (EpisodeMonitoredSpecification) Name() string           { return "MonitoredEpisodeSpecification" }
func (EpisodeMonitoredSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeMonitoredSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.SearchCriteria != nil && !ctx.SearchCriteria.MonitoredEpisodesOnly {
		return nil
	}
	if remote.Series != nil && !remote.Series.Monitored {
		return reject(RejectionSeriesNotMonitored, "Series is not monitored", RejectionPermanent)
	}

	monitoredCount := 0
	for _, ep := range remote.Episodes {
		if ep.Monitored {
			monitoredCount++
		}
	}
	if monitoredCount == len(remote.Episodes) {
		return nil
	}
	if len(remote.Episodes) == 1 {
		return reject(RejectionEpisodeNotMonitored, "Episode is not monitored", RejectionPermanent)
	}
	return reject(RejectionEpisodeNotMonitored, "One or more episodes is not monitored", RejectionPermanent)
}

// EpisodeAirDateSpecification rejects releases published before an episode's air date plus ReleaseProfile grace period.
type EpisodeAirDateSpecification struct{}

func (EpisodeAirDateSpecification) Name() string           { return "AirDateSpecification" }
func (EpisodeAirDateSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeAirDateSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	applicable := enabledReleaseProfiles(ctx.ReleaseProfiles, seriesTags(remote.Series), remote.Release.IndexerID)
	if len(applicable) == 0 {
		return nil
	}

	best := applicable[0]
	for _, rp := range applicable[1:] {
		if rp.AirDateRestriction && !best.AirDateRestriction {
			best = rp
		} else if rp.AirDateRestriction == best.AirDateRestriction && rp.AirDateGracePeriod > best.AirDateGracePeriod {
			best = rp
		}
	}
	if !best.AirDateRestriction {
		return nil
	}

	for _, ep := range remote.Episodes {
		if ep.AirDateUTC == nil {
			return reject(RejectionBeforeAirDate, "No air date available", RejectionPermanent)
		}
		adjusted := ep.AirDateUTC.Add(time.Duration(best.AirDateGracePeriod) * time.Hour)
		if remote.Release.PublishDate.Before(adjusted) {
			return reject(
				RejectionBeforeAirDate,
				fmt.Sprintf("Release date %s is before adjusted air date of %s", remote.Release.PublishDate.Format(time.RFC3339), adjusted.Format(time.RFC3339)),
				RejectionPermanent,
			)
		}
	}
	return nil
}

// EpisodeSameEpisodesSpecification reports whether a list of episodes covers every episode
// currently linked to any existing EpisodeFile they reference.
type EpisodeSameEpisodesSpecification struct{}

func (EpisodeSameEpisodesSpecification) IsSatisfiedBy(episodes []domain.Episode, episodesByFileID map[int64][]domain.Episode) bool {
	if len(episodesByFileID) == 0 {
		return true
	}
	epIDs := make([]int64, 0, len(episodes))
	seenFileIDs := make(map[int64]bool)
	for _, ep := range episodes {
		epIDs = append(epIDs, ep.ID)
	}
	for _, ep := range episodes {
		if !ep.HasFile() || seenFileIDs[*ep.EpisodeFileID] {
			continue
		}
		seenFileIDs[*ep.EpisodeFileID] = true
		for _, inFile := range episodesByFileID[*ep.EpisodeFileID] {
			if !slices.Contains(epIDs, inFile.ID) {
				return false
			}
		}
	}
	return true
}

// EpisodeSameEpisodesGrabSpecification rejects releases that contain fewer episodes than an existing EpisodeFile on disk.
type EpisodeSameEpisodesGrabSpecification struct{}

func (EpisodeSameEpisodesGrabSpecification) Name() string           { return "SameEpisodesGrabSpecification" }
func (EpisodeSameEpisodesGrabSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeSameEpisodesGrabSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if (EpisodeSameEpisodesSpecification{}).IsSatisfiedBy(remote.Episodes, ctx.EpisodesByFileID) {
		return nil
	}
	return reject(
		RejectionExistingFileHasMoreEps,
		"Episode file on disk contains more episodes than this release contains",
		RejectionPermanent,
	)
}

// EpisodeAlreadyImportedSpecification guards against re-grabbing a release whose grabbed/imported qualities differ.
type EpisodeAlreadyImportedSpecification struct{}

func (EpisodeAlreadyImportedSpecification) Name() string           { return "AlreadyImportedSpecification" }
func (EpisodeAlreadyImportedSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeAlreadyImportedSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if !ctx.EnableCompletedDownloadHandling {
		return nil
	}

	for _, ep := range remote.Episodes {
		if !ep.HasFile() {
			continue
		}
		epHist := filterHistoryForEpisode(ctx.History, ep.ID, remote.Series)
		var lastGrabbed *EpisodeHistoryRecord
		for i := range epHist {
			if epHist[i].EventType == domain.HistoryEventGrabbed {
				if lastGrabbed == nil || epHist[i].Date.After(lastGrabbed.Date) {
					lastGrabbed = &epHist[i]
				}
			}
		}
		if lastGrabbed == nil {
			continue
		}

		var imported *EpisodeHistoryRecord
		for i := range epHist {
			if epHist[i].EventType == domain.HistoryEventImported && epHist[i].DownloadID == lastGrabbed.DownloadID {
				imported = &epHist[i]
				break
			}
		}
		if imported == nil || qualityModelsEqual(lastGrabbed.Quality, imported.Quality) {
			continue
		}

		if remote.Release.Protocol == domain.ProtocolTorrent && remote.Release.InfoHash != "" && lastGrabbed.DownloadID != "" {
			if strings.EqualFold(remote.Release.InfoHash, lastGrabbed.DownloadID) {
				return reject(RejectionAlreadyImportedSameHash, "Has same torrent hash as a grabbed and imported release", RejectionPermanent)
			}
		}
		if lastGrabbed.SourceTitle != "" && strings.EqualFold(remote.Release.Title, lastGrabbed.SourceTitle) {
			return reject(RejectionAlreadyImportedSameName, "Has same release name as a grabbed and imported release", RejectionPermanent)
		}
	}

	return nil
}

// EpisodeHistorySpecification prevents re-grabbing releases equal to or lower than a recent grab in history.
type EpisodeHistorySpecification struct{}

func (EpisodeHistorySpecification) Name() string           { return "HistorySpecification" }
func (EpisodeHistorySpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeHistorySpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.isSearch() || isSearchReleaseSource(remote.ReleaseSource) {
		return nil
	}

	profile := ctx.effectiveProfile(remote)
	parsed := remote.EffectiveParsed()
	now := ctx.effectiveNow()

	for _, ep := range remote.Episodes {
		epHist := filterHistoryForEpisode(ctx.History, ep.ID, remote.Series)
		var mostRecent *EpisodeHistoryRecord
		for i := range epHist {
			if mostRecent == nil || epHist[i].Date.After(mostRecent.Date) {
				mostRecent = &epHist[i]
			}
		}
		if mostRecent == nil || mostRecent.EventType != domain.HistoryEventGrabbed {
			continue
		}

		recent := mostRecent.Date.After(now.Add(-12 * time.Hour))
		if !recent && ctx.EnableCompletedDownloadHandling {
			continue
		}

		histFormats := resolveEpisodeHistoryCustomFormats(remote.Series, *mostRecent, ctx)
		if !CutoffNotMet(profile, mostRecent.Quality, histFormats, &parsed.Quality) {
			if recent {
				return reject(RejectionHistoryRecentCutoffMet, fmt.Sprintf("Recent grab event in history already meets cutoff: %s", mostRecent.Quality.Quality.Name), RejectionPermanent)
			}
			return reject(RejectionHistoryCdhDisabledCutoffMet, fmt.Sprintf("CDH is disabled and grab event in history already meets cutoff: %s", mostRecent.Quality.Quality.Name), RejectionPermanent)
		}

		reason := IsUpgradable(profile, mostRecent.Quality, histFormats, parsed.Quality, remote.CustomFormats, ctx.PropersAndRepacksMode)
		if reason == UpgradeRejectNone {
			continue
		}
		prefix := "CDH is disabled and"
		if recent {
			prefix = "Recent"
		}
		switch reason {
		case UpgradeRejectBetterQuality:
			return reject(RejectionHistoryHigherPreference, fmt.Sprintf("%s grab event in history is of equal or higher preference", prefix), RejectionPermanent)
		case UpgradeRejectBetterRevision:
			return reject(RejectionHistoryHigherRevision, fmt.Sprintf("%s grab event in history is of equal or higher revision", prefix), RejectionPermanent)
		case UpgradeRejectQualityCutoff:
			return reject(RejectionHistoryCutoffMet, fmt.Sprintf("%s grab event in history meets quality cutoff", prefix), RejectionPermanent)
		case UpgradeRejectCustomFormatCutoff:
			return reject(RejectionHistoryCustomFormatCutoff, fmt.Sprintf("%s grab event in history meets Custom Format cutoff", prefix), RejectionPermanent)
		case UpgradeRejectCustomFormatScore:
			return reject(RejectionHistoryCustomFormatScore, fmt.Sprintf("%s grab event in history has an equal or higher Custom Format score", prefix), RejectionPermanent)
		case UpgradeRejectMinCustomFormatScore:
			return reject(RejectionHistoryCustomFormatInc, fmt.Sprintf("%s grab event in history has Custom Format score within increment", prefix), RejectionPermanent)
		case UpgradeRejectUpgradesNotAllowed:
			return reject(RejectionHistoryUpgradesNotAllowed, fmt.Sprintf("%s grab event in history and Quality Profile does not allow upgrades", prefix), RejectionPermanent)
		}
	}

	return nil
}

// EpisodeQueueSpecification rejects releases when the download queue already holds an equal or better release for any matched episode.
type EpisodeQueueSpecification struct{}

func (EpisodeQueueSpecification) Name() string           { return "QueueSpecification" }
func (EpisodeQueueSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeQueueSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if remote.Series == nil {
		return nil
	}

	profile := ctx.effectiveProfile(remote)
	parsed := remote.EffectiveParsed()
	properType := effectiveProperDownloadType(ctx.PropersAndRepacksMode)

	for _, q := range ctx.Queue {
		if q.Series == nil || q.Series.ID != remote.Series.ID {
			continue
		}
		if !episodeIDsIntersect(q.Episodes, remote.Episodes) {
			continue
		}
		if q.FailedPending || q.TrackedState == domain.TrackedDownloadStateFailed {
			continue
		}

		qParsed := q.EffectiveParsed()
		qFormats := resolveQueuedEpisodeCustomFormats(q, ctx)
		if !CutoffNotMet(profile, qParsed.Quality, qFormats, &parsed.Quality) {
			return reject(RejectionQueueCutoffMet, fmt.Sprintf("Quality for release in queue already meets cutoff: %s", qParsed.Quality.Quality.Name), RejectionPermanent)
		}

		reason := IsUpgradable(profile, qParsed.Quality, qFormats, parsed.Quality, remote.CustomFormats, properType)
		switch reason {
		case UpgradeRejectBetterQuality:
			return reject(RejectionQueueHigherPreference, fmt.Sprintf("Release in queue is of equal or higher preference: %s", qParsed.Quality.Quality.Name), RejectionPermanent)
		case UpgradeRejectBetterRevision:
			return reject(RejectionQueueHigherRevision, fmt.Sprintf("Release in queue is of equal or higher revision: %s", qParsed.Quality.Revision.String()), RejectionPermanent)
		case UpgradeRejectQualityCutoff:
			return reject(RejectionQueueCutoffMet, "Release in queue meets quality cutoff", RejectionPermanent)
		case UpgradeRejectCustomFormatCutoff:
			return reject(RejectionQueueCustomFormatCutoff, "Release in queue meets Custom Format cutoff", RejectionPermanent)
		case UpgradeRejectCustomFormatScore:
			return reject(RejectionQueueCustomFormatScore, "Release in queue has an equal or higher Custom Format score", RejectionPermanent)
		case UpgradeRejectMinCustomFormatScore:
			return reject(RejectionQueueCustomFormatInc, "Release in queue has Custom Format score within increment", RejectionPermanent)
		case UpgradeRejectUpgradesNotAllowed:
			return reject(RejectionQueueUpgradesNotAllowed, "Release in queue and Quality Profile does not allow upgrades", RejectionPermanent)
		}

		if IsRevisionUpgrade(qParsed.Quality, parsed.Quality) && properType == ProperDownloadDoNotUpgrade {
			return reject(RejectionQueuePropersDisabled, "Proper downloading is disabled", RejectionPermanent)
		}
	}

	return nil
}

// EpisodePendingSpecification delays pushed releases when a matching episode release is already pending.
type EpisodePendingSpecification struct{}

func (EpisodePendingSpecification) Name() string           { return "PendingSpecification" }
func (EpisodePendingSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodePendingSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if remote.ReleaseSource == ReleaseSourceRSS {
		return nil
	}
	if ctx.isUserInvokedSearch(remote) {
		return nil
	}
	if remote.Series == nil {
		return nil
	}

	for _, p := range ctx.Pending {
		if p.Series == nil || p.Series.ID != remote.Series.ID {
			continue
		}
		if episodeIDsIntersect(p.Episodes, remote.Episodes) {
			return reject(
				RejectionMinimumAgeDelayPushed,
				"Release containing at least one matching episode is already pending, delaying pushed release",
				RejectionTemporary,
			)
		}
	}
	return nil
}

// EpisodeDeletedEpisodeFileSpecification temporarily rejects when AutoUnmonitorPreviouslyDownloadedEps (or SkipRedownload) is enabled
// and a linked episode file is missing from disk.
type EpisodeDeletedEpisodeFileSpecification struct{}

func (EpisodeDeletedEpisodeFileSpecification) Name() string {
	return "DeletedEpisodeFileSpecification"
}

func (EpisodeDeletedEpisodeFileSpecification) Priority() SpecPriority {
	return PriorityDisk
}

func (EpisodeDeletedEpisodeFileSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if !ctx.AutoUnmonitorPreviouslyDownloadedEps && !ctx.SkipRedownload {
		return nil
	}
	if ctx.isSearch() || isSearchReleaseSource(remote.ReleaseSource) {
		return nil
	}

	seriesPath := ""
	if remote.Series != nil {
		seriesPath = remote.Series.Path
	}

	seen := make(map[int64]bool)
	for _, file := range remote.ExistingEpisodeFiles() {
		if file.ID > 0 && seen[file.ID] {
			continue
		}
		if file.ID > 0 {
			seen[file.ID] = true
		}

		if ctx.MissingEpisodeFileIDs != nil && ctx.MissingEpisodeFileIDs[file.ID] {
			return reject(RejectionEpisodeNotMonitored, "Episode is not monitored", RejectionTemporary)
		}
		if ctx.ExistingFilePaths != nil {
			fullPath := filepath.Join(seriesPath, file.RelativePath)
			if !ctx.ExistingFilePaths[fullPath] && !ctx.ExistingFilePaths[file.RelativePath] {
				return reject(RejectionEpisodeNotMonitored, "Episode is not monitored", RejectionTemporary)
			}
		}
	}
	return nil
}

// EpisodeBlockedIndexerSpecification temporarily rejects releases from indexers in failure backoff.
type EpisodeBlockedIndexerSpecification struct{}

func (EpisodeBlockedIndexerSpecification) Name() string           { return "BlockedIndexerSpecification" }
func (EpisodeBlockedIndexerSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeBlockedIndexerSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	return (BlockedIndexerSpecification{}).IsSatisfiedBy(Candidate{Release: remote.Release}, EvalContext{BlockedIndexers: ctx.BlockedIndexers})
}

// EpisodeIndexerTagSpecification rejects releases when a tagged indexer shares no tags with the series.
type EpisodeIndexerTagSpecification struct{}

func (EpisodeIndexerTagSpecification) Name() string           { return "IndexerTagSpecification" }
func (EpisodeIndexerTagSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeIndexerTagSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if remote.Series == nil || remote.Release.IndexerID == 0 {
		return nil
	}
	idx, ok := ctx.effectiveIndexer(remote.Release.IndexerID)
	if !ok || len(idx.Tags) == 0 {
		return nil
	}
	if !hasTagOverlap(idx.Tags, remote.Series.Tags) {
		return reject(RejectionNoMatchingTag, "Series tags do not match any of the indexer tags", RejectionPermanent)
	}
	return nil
}

// EpisodeDelaySpecification enforces delay profiles unless bypassed by proper/highest quality/CF score/pending age.
type EpisodeDelaySpecification struct{}

func (EpisodeDelaySpecification) Name() string           { return "DelaySpecification" }
func (EpisodeDelaySpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeDelaySpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.isUserInvokedSearch(remote) {
		return nil
	}

	dp := ctx.effectiveDelayProfile(seriesTags(remote.Series))
	delay := dp.ProtocolDelay(remote.Release.Protocol)
	if delay <= 0 {
		return nil
	}

	isPreferredProtocol := remote.Release.Protocol == dp.PreferredProtocol
	profile := ctx.effectiveProfile(remote)
	parsed := remote.EffectiveParsed()

	if isPreferredProtocol && effectiveProperDownloadType(ctx.PropersAndRepacksMode) == ProperDownloadPreferAndUpgrade {
		for _, file := range remote.ExistingEpisodeFiles() {
			if CompareProfileQuality(profile, parsed.Quality.Quality, file.Quality.Quality, false) == 0 &&
				parsed.Quality.Revision.Compare(file.Quality.Revision) > 0 {
				return nil
			}
		}
	}

	if dp.BypassIfHighestQuality && isPreferredProtocol {
		if best, ok := LastAllowedQuality(profile); ok {
			if CompareProfileQuality(profile, parsed.Quality.Quality, best, false) >= 0 {
				return nil
			}
		}
	}

	if dp.BypassIfAboveCustomFormatScore && isPreferredProtocol {
		if remote.CustomFormatScore >= dp.MinimumCustomFormatScore {
			return nil
		}
	}

	now := ctx.effectiveNow()
	if remote.Series != nil {
		for _, p := range ctx.Pending {
			if p.Series != nil && p.Series.ID == remote.Series.ID &&
				episodeIDsIntersect(p.Episodes, remote.Episodes) &&
				now.Sub(p.Release.PublishDate).Minutes() > float64(delay) {
				return nil
			}
		}
	}

	if now.Sub(remote.Release.PublishDate).Minutes() < float64(delay) {
		return reject(RejectionMinimumAgeDelay, "Waiting for better quality release", RejectionTemporary)
	}
	return nil
}

// EpisodeFreeSpaceSpecification checks whether available disk space covers release size plus MinimumFreeSpaceBytes.
type EpisodeFreeSpaceSpecification struct{}

func (EpisodeFreeSpaceSpecification) Name() string           { return "FreeSpaceSpecification" }
func (EpisodeFreeSpaceSpecification) Priority() SpecPriority { return PriorityDisk }

func (EpisodeFreeSpaceSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.SkipFreeSpaceCheck || ctx.FreeSpaceBytes == nil {
		return nil
	}

	remaining := *ctx.FreeSpaceBytes - remote.Release.Size
	if remaining <= 0 {
		return reject(RejectionMinimumFreeSpace, "Importing after download will exceed available disk space", RejectionPermanent)
	}
	if remaining < ctx.MinimumFreeSpaceBytes {
		return reject(
			RejectionMinimumFreeSpace,
			fmt.Sprintf("Not enough free space (%d bytes) to import after download (%d bytes remaining)", ctx.MinimumFreeSpaceBytes, remaining),
			RejectionPermanent,
		)
	}
	return nil
}

// EpisodeBlocklistSpecification rejects releases matching an existing blocklist entry for the series.
type EpisodeBlocklistSpecification struct{}

func (EpisodeBlocklistSpecification) Name() string           { return "BlocklistSpecification" }
func (EpisodeBlocklistSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeBlocklistSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if remote.Series == nil || len(ctx.Blocklist) == 0 {
		return nil
	}
	for _, b := range ctx.Blocklist {
		if b.MovieID != 0 && b.MovieID != remote.Series.ID {
			continue
		}
		if isBlocklisted(b, remote.Release) {
			return reject(RejectionBlocklisted, "Release is blocklisted", RejectionPermanent)
		}
	}
	return nil
}

func filterHistoryForEpisode(records []EpisodeHistoryRecord, episodeID int64, series *domain.Series) []EpisodeHistoryRecord {
	var out []EpisodeHistoryRecord
	for _, r := range records {
		if r.EpisodeID != 0 {
			if r.EpisodeID == episodeID {
				out = append(out, r)
			}
			continue
		}
		if series == nil || r.SeriesID == 0 || r.SeriesID == series.ID {
			out = append(out, r)
		}
	}
	return out
}

func resolveEpisodeHistoryCustomFormats(series *domain.Series, rec EpisodeHistoryRecord, ctx EpisodeDecisionContext) []domain.CustomFormat {
	if rec.MatchedCustomFormats != nil {
		return rec.MatchedCustomFormats
	}
	if ctx.HistoryCustomFormats != nil {
		if fmts, ok := ctx.HistoryCustomFormats[rec.ID]; ok {
			return fmts
		}
	}
	if len(ctx.CustomFormats) == 0 {
		return nil
	}
	var origLang domain.Language
	var year int
	if series != nil {
		origLang = series.OriginalLanguage
		year = series.Year
	}
	input := customformat.Input{
		SimpleReleaseTitle: parser.SimplifyTitle(rec.SourceTitle),
		Quality:            rec.Quality,
		Languages:          rec.Languages,
		OriginalLanguage:   origLang,
		Year:               year,
	}
	matched, err := ctx.formatEvaluator().Calculate(ctx.CustomFormats, input)
	if err != nil {
		return nil
	}
	return matched
}

func resolveQueuedEpisodeCustomFormats(q RemoteEpisode, ctx EpisodeDecisionContext) []domain.CustomFormat {
	if q.CustomFormats != nil {
		return q.CustomFormats
	}
	if len(ctx.CustomFormats) == 0 || q.Series == nil {
		return nil
	}
	rel := q.Release
	if rel.Size == 0 && q.QueueSize > 0 {
		rel.Size = q.QueueSize
	}
	input := newCustomFormatInputFromEpisodeRelease(*q.Series, q.EffectiveParsed(), rel, q.EffectiveLanguages())
	matched, err := ctx.formatEvaluator().Calculate(ctx.CustomFormats, input)
	if err != nil {
		return nil
	}
	return matched
}
