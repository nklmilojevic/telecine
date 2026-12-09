package decision

import (
	"fmt"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// MonitoredMovieSpecification rejects unmonitored movies during RSS sync and automatic search.
type MonitoredMovieSpecification struct{}

func (MonitoredMovieSpecification) Name() string           { return "MonitoredMovieSpecification" }
func (MonitoredMovieSpecification) Priority() SpecPriority { return PriorityDefault }

func (MonitoredMovieSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if ctx.IsUserInvokedSearch || c.ReleaseSource == ReleaseSourceUserInvokedSearch {
		return nil
	}
	if c.Movie != nil && !c.Movie.Monitored {
		return reject(RejectionMovieNotMonitored, "Movie is not monitored", RejectionPermanent)
	}
	return nil
}

// AvailabilitySpecification checks whether a movie has reached its MinimumAvailability + AvailabilityDelay.
type AvailabilitySpecification struct{}

func (AvailabilitySpecification) Name() string           { return "AvailabilitySpecification" }
func (AvailabilitySpecification) Priority() SpecPriority { return PriorityDefault }

func (AvailabilitySpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if ctx.IsUserInvokedSearch || c.ReleaseSource == ReleaseSourceUserInvokedSearch {
		return nil
	}
	if c.Movie == nil {
		return nil
	}
	if !IsMovieAvailable(*c.Movie, ctx.MediaManagement.AvailabilityDelay, ctx.effectiveNow()) {
		return reject(
			RejectionAvailability,
			fmt.Sprintf("Movie %s will only be considered available %d days after %s", c.Movie.Title, ctx.MediaManagement.AvailabilityDelay, c.Movie.MinimumAvailability),
			RejectionPermanent,
		)
	}
	return nil
}

// IsMovieAvailable reports whether movie m satisfies its MinimumAvailability plus delayDays at now.
func IsMovieAvailable(m domain.Movie, delayDays int, now time.Time) bool {
	if m.MinimumAvailability == domain.MovieStatusTBA || m.MinimumAvailability == domain.MovieStatusAnnounced || m.MinimumAvailability == "" {
		return true
	}

	var minDate time.Time
	hasDate := false

	if m.MinimumAvailability == domain.MovieStatusInCinemas && m.InCinemas != nil {
		minDate = *m.InCinemas
		hasDate = true
	} else {
		switch {
		case m.PhysicalRelease != nil && m.DigitalRelease != nil:
			if m.PhysicalRelease.Before(*m.DigitalRelease) {
				minDate = *m.PhysicalRelease
			} else {
				minDate = *m.DigitalRelease
			}
			hasDate = true
		case m.PhysicalRelease != nil:
			minDate = *m.PhysicalRelease
			hasDate = true
		case m.DigitalRelease != nil:
			minDate = *m.DigitalRelease
			hasDate = true
		case m.InCinemas != nil:
			minDate = m.InCinemas.Add(90 * 24 * time.Hour)
			hasDate = true
		}
	}

	if !hasDate {
		return false
	}

	threshold := minDate.UTC().Add(time.Duration(delayDays) * 24 * time.Hour)
	return !now.UTC().Before(threshold)
}

// MovieSpecification verifies a search result maps to the searched Movie ID.
type MovieSpecification struct{}

func (MovieSpecification) Name() string           { return "MovieSpecification" }
func (MovieSpecification) Priority() SpecPriority { return PriorityDefault }

func (MovieSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if !ctx.IsSearch && ctx.SearchMovieID == 0 {
		return nil
	}
	searchID := ctx.SearchMovieID
	if searchID == 0 && ctx.Movie != nil {
		searchID = ctx.Movie.ID
	}
	if searchID == 0 || c.Movie == nil {
		return nil
	}
	if c.Movie.ID != searchID {
		return reject(RejectionWrongMovie, "Wrong movie", RejectionPermanent)
	}
	return nil
}

// AlreadyImportedSpecification guards against re-grabbing a release whose grabbed/imported
// qualities differ (e.g. a mislabeled release already imported under another quality).
type AlreadyImportedSpecification struct{}

func (AlreadyImportedSpecification) Name() string           { return "AlreadyImportedSpecification" }
func (AlreadyImportedSpecification) Priority() SpecPriority { return PriorityDefault }

func (AlreadyImportedSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if !ctx.MediaManagement.EnableCompletedDownloadHandling {
		return nil
	}
	if c.Movie == nil || !movieHasFile(c, ctx) {
		return nil
	}

	movieHistory := filterHistoryForMovie(ctx.History, c.Movie.ID)
	var lastGrabbed *domain.HistoryEvent
	for i := range movieHistory {
		if movieHistory[i].EventType == domain.HistoryEventGrabbed {
			if lastGrabbed == nil || movieHistory[i].Date.After(lastGrabbed.Date) {
				lastGrabbed = &movieHistory[i]
			}
		}
	}
	if lastGrabbed == nil {
		return nil
	}

	var imported *domain.HistoryEvent
	for i := range movieHistory {
		if movieHistory[i].EventType == domain.HistoryEventImported && movieHistory[i].DownloadID == lastGrabbed.DownloadID {
			imported = &movieHistory[i]
			break
		}
	}
	if imported == nil {
		return nil
	}

	if qualityModelsEqual(lastGrabbed.Quality, imported.Quality) {
		return nil
	}

	if c.Release.Protocol == domain.ProtocolTorrent && c.Release.InfoHash != "" && lastGrabbed.DownloadID != "" {
		if strings.EqualFold(c.Release.InfoHash, lastGrabbed.DownloadID) {
			return reject(RejectionAlreadyImportedSameHash, "Has same torrent hash as a grabbed and imported release", RejectionPermanent)
		}
	}

	if lastGrabbed.SourceTitle != "" && strings.EqualFold(c.Release.Title, lastGrabbed.SourceTitle) {
		return reject(RejectionAlreadyImportedSameName, "Has same release name as a grabbed and imported release", RejectionPermanent)
	}

	return nil
}

// HistorySpecification prevents re-grabbing releases equal to or lower than a recent grab in history.
type HistorySpecification struct{}

func (HistorySpecification) Name() string           { return "HistorySpecification" }
func (HistorySpecification) Priority() SpecPriority { return PriorityDefault }

func (HistorySpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if ctx.IsSearch || isSearchReleaseSource(c.ReleaseSource) {
		return nil
	}
	if c.Movie == nil {
		return nil
	}

	movieHistory := filterHistoryForMovie(ctx.History, c.Movie.ID)
	var mostRecent *domain.HistoryEvent
	for i := range movieHistory {
		if mostRecent == nil || movieHistory[i].Date.After(mostRecent.Date) {
			mostRecent = &movieHistory[i]
		}
	}

	if mostRecent == nil || mostRecent.EventType != domain.HistoryEventGrabbed {
		return nil
	}

	now := ctx.effectiveNow()
	recent := mostRecent.Date.After(now.Add(-12 * time.Hour))
	if !recent && ctx.MediaManagement.EnableCompletedDownloadHandling {
		return nil
	}

	profile := ctx.effectiveProfile(c)
	histFormats := resolveHistoryCustomFormats(*c.Movie, *mostRecent, ctx)

	if !CutoffNotMet(profile, mostRecent.Quality, histFormats, &c.Parsed.Quality) {
		if recent {
			return reject(RejectionHistoryRecentCutoffMet, fmt.Sprintf("Recent grab event in history already meets cutoff: %s", mostRecent.Quality.Quality.Name), RejectionPermanent)
		}
		return reject(RejectionHistoryCdhDisabledCutoffMet, fmt.Sprintf("CDH is disabled and grab event in history already meets cutoff: %s", mostRecent.Quality.Quality.Name), RejectionPermanent)
	}

	reason := IsUpgradable(profile, mostRecent.Quality, histFormats, c.Parsed.Quality, c.MatchedCustomFormats, ctx.MediaManagement.DownloadPropersAndRepacks)
	prefix := "CDH is disabled and"
	if recent {
		prefix = "Recent"
	}

	switch reason {
	case UpgradeRejectNone:
		return nil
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
	return nil
}

// QueueSpecification rejects releases when the download queue already holds an equal or better release.
type QueueSpecification struct{}

func (QueueSpecification) Name() string           { return "QueueSpecification" }
func (QueueSpecification) Priority() SpecPriority { return PriorityDefault }

func (QueueSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if c.Movie == nil {
		return nil
	}

	profile := ctx.effectiveProfile(c)
	properType := effectiveProperDownloadType(ctx.MediaManagement.DownloadPropersAndRepacks)

	for _, q := range ctx.Queue {
		if q.Movie == nil || q.Movie.ID != c.Movie.ID {
			continue
		}
		if q.FailedPending {
			continue
		}

		qFormats := resolveQueuedCustomFormats(q, ctx)
		if !CutoffNotMet(profile, q.Parsed.Quality, qFormats, &c.Parsed.Quality) {
			return reject(RejectionQueueCutoffMet, fmt.Sprintf("Quality for release in queue already meets cutoff: %s", q.Parsed.Quality.Quality.Name), RejectionPermanent)
		}

		reason := IsUpgradable(profile, q.Parsed.Quality, qFormats, c.Parsed.Quality, c.MatchedCustomFormats, properType)
		switch reason {
		case UpgradeRejectBetterQuality:
			return reject(RejectionQueueHigherPreference, fmt.Sprintf("Release in queue is of equal or higher preference: %s", q.Parsed.Quality.Quality.Name), RejectionPermanent)
		case UpgradeRejectBetterRevision:
			return reject(RejectionQueueHigherRevision, fmt.Sprintf("Release in queue is of equal or higher revision: %s", q.Parsed.Quality.Revision.String()), RejectionPermanent)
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

		if IsRevisionUpgrade(q.Parsed.Quality, c.Parsed.Quality) && properType == ProperDownloadDoNotUpgrade {
			return reject(RejectionQueuePropersDisabled, "Proper downloading is disabled", RejectionPermanent)
		}
	}

	return nil
}

// PendingSpecification delays pushed releases when a release for the same movie is already pending.
type PendingSpecification struct{}

func (PendingSpecification) Name() string           { return "PendingSpecification" }
func (PendingSpecification) Priority() SpecPriority { return PriorityDefault }

func (PendingSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if c.ReleaseSource == ReleaseSourceRSS {
		return nil
	}
	if ctx.IsUserInvokedSearch || c.ReleaseSource == ReleaseSourceUserInvokedSearch {
		return nil
	}
	if c.Movie == nil {
		return nil
	}

	for _, p := range ctx.Pending {
		if p.MovieID == c.Movie.ID {
			return reject(
				RejectionMinimumAgeDelayPushed,
				"Release containing at least one matching movie is already pending, delaying pushed release",
				RejectionTemporary,
			)
		}
	}
	return nil
}

// DeletedMovieFileSpecification temporarily rejects when AutoUnmonitorPreviouslyDownloadedMovies is on and the file is missing.
type DeletedMovieFileSpecification struct{}

func (DeletedMovieFileSpecification) Name() string           { return "DeletedMovieFileSpecification" }
func (DeletedMovieFileSpecification) Priority() SpecPriority { return PriorityDisk }

func (DeletedMovieFileSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if !ctx.MediaManagement.AutoUnmonitorPreviouslyDownloadedMovies {
		return nil
	}
	if ctx.IsSearch || isSearchReleaseSource(c.ReleaseSource) {
		return nil
	}

	file := ctx.effectiveExistingFile(c)
	if file != nil && ctx.ExistingFileExists != nil && !*ctx.ExistingFileExists {
		return reject(RejectionMovieNotMonitored, "Movie is not monitored", RejectionTemporary)
	}
	return nil
}

// BlockedIndexerSpecification temporarily rejects releases from indexers currently in failure backoff.
type BlockedIndexerSpecification struct{}

func (BlockedIndexerSpecification) Name() string           { return "BlockedIndexerSpecification" }
func (BlockedIndexerSpecification) Priority() SpecPriority { return PriorityDefault }

func (BlockedIndexerSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if len(ctx.BlockedIndexers) == 0 || c.Release.IndexerID == 0 {
		return nil
	}
	if disabledTill, blocked := ctx.BlockedIndexers[c.Release.IndexerID]; blocked {
		return reject(
			RejectionIndexerDisabled,
			fmt.Sprintf("Indexer %s is blocked till %s due to failures", c.Release.Indexer, disabledTill.Format(time.RFC3339)),
			RejectionTemporary,
		)
	}
	return nil
}

// IndexerTagSpecification rejects releases when a tagged indexer shares no tags with the movie.
type IndexerTagSpecification struct{}

func (IndexerTagSpecification) Name() string           { return "IndexerTagSpecification" }
func (IndexerTagSpecification) Priority() SpecPriority { return PriorityDefault }

func (IndexerTagSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if c.Movie == nil || c.Release.IndexerID == 0 {
		return nil
	}
	idx, ok := ctx.effectiveIndexer(c.Release.IndexerID)
	if !ok || len(idx.Tags) == 0 {
		return nil
	}
	if !hasTagOverlap(idx.Tags, c.Movie.Tags) {
		return reject(RejectionNoMatchingTag, "Movie tags do not match any of the indexer tags", RejectionPermanent)
	}
	return nil
}

// DelaySpecification enforces protocol delay profiles unless bypassed by proper/cutoff/CF score/pending age.
type DelaySpecification struct{}

func (DelaySpecification) Name() string           { return "DelaySpecification" }
func (DelaySpecification) Priority() SpecPriority { return PriorityDefault }

func (DelaySpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if ctx.IsUserInvokedSearch || c.ReleaseSource == ReleaseSourceUserInvokedSearch {
		return nil
	}

	var tags []int64
	if c.Movie != nil {
		tags = c.Movie.Tags
	}
	dp := ctx.effectiveDelayProfile(tags)
	delay := dp.ProtocolDelay(c.Release.Protocol)
	if delay <= 0 {
		return nil
	}

	isPreferredProtocol := c.Release.Protocol == dp.PreferredProtocol
	profile := ctx.effectiveProfile(c)
	file := ctx.effectiveExistingFile(c)

	if isPreferredProtocol && file != nil {
		currentFormats := resolveFileCustomFormats(c, ctx, file)
		currentScore := resolveFileCustomFormatScore(profile, currentFormats, ctx)
		reason := isUpgradableWithScore(
			profile,
			file.Quality,
			currentScore,
			c.Parsed.Quality,
			c.MatchedCustomFormats,
			c.CustomFormatScore,
			ctx.MediaManagement.DownloadPropersAndRepacks,
		)
		if reason == UpgradeRejectNone && IsRevisionUpgrade(file.Quality, c.Parsed.Quality) {
			return nil
		}
	}

	if dp.BypassIfHighestQuality && isPreferredProtocol {
		if best, ok := LastAllowedQuality(profile); ok {
			if CompareProfileQuality(profile, c.Parsed.Quality.Quality, best, false) >= 0 {
				return nil
			}
		}
	}

	if dp.BypassIfAboveCustomFormatScore && isPreferredProtocol {
		if c.CustomFormatScore >= dp.MinimumCustomFormatScore {
			return nil
		}
	}

	now := ctx.effectiveNow()
	if c.Movie != nil {
		for _, p := range ctx.Pending {
			if p.MovieID == c.Movie.ID && now.Sub(p.PublishDate).Minutes() > float64(delay) {
				return nil
			}
		}
	}

	if now.Sub(c.Release.PublishDate).Minutes() < float64(delay) {
		return reject(RejectionMinimumAgeDelay, "Waiting for better quality release", RejectionTemporary)
	}

	return nil
}

// FreeSpaceSpecification checks whether available disk space covers release size plus MinimumFreeSpaceWhenImporting.
type FreeSpaceSpecification struct{}

func (FreeSpaceSpecification) Name() string           { return "FreeSpaceSpecification" }
func (FreeSpaceSpecification) Priority() SpecPriority { return PriorityDisk }

func (FreeSpaceSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if ctx.MediaManagement.SkipFreeSpaceCheckWhenImporting {
		return nil
	}
	if ctx.FreeSpaceBytes == nil {
		return nil
	}

	remaining := *ctx.FreeSpaceBytes - c.Release.Size
	if remaining <= 0 {
		return reject(RejectionMinimumFreeSpace, "Importing after download will exceed available disk space", RejectionPermanent)
	}

	minimumSpace := ctx.MediaManagement.MinimumFreeSpaceWhenImporting * bytesPerMiB
	if remaining < minimumSpace {
		return reject(
			RejectionMinimumFreeSpace,
			fmt.Sprintf("Not enough free space (%d bytes) to import after download (%d bytes remaining)", minimumSpace, remaining),
			RejectionPermanent,
		)
	}

	return nil
}

// BlocklistSpecification rejects releases matching an existing blocklist entry for the movie.
type BlocklistSpecification struct{}

func (BlocklistSpecification) Name() string           { return "BlocklistSpecification" }
func (BlocklistSpecification) Priority() SpecPriority { return PriorityDefault }

func (BlocklistSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if c.Movie == nil || len(ctx.Blocklist) == 0 {
		return nil
	}
	for _, b := range ctx.Blocklist {
		if b.MovieID != 0 && b.MovieID != c.Movie.ID {
			continue
		}
		if isBlocklisted(b, c.Release) {
			return reject(RejectionBlocklisted, "Release is blocklisted", RejectionPermanent)
		}
	}
	return nil
}

func isBlocklisted(b domain.BlocklistItem, rel domain.ReleaseInfo) bool {
	if rel.Protocol == domain.ProtocolTorrent {
		if rel.InfoHash != "" {
			return b.TorrentInfoHash != "" && strings.EqualFold(rel.InfoHash, b.TorrentInfoHash)
		}
		return b.Protocol == domain.ProtocolTorrent &&
			strings.EqualFold(b.SourceTitle, rel.Title) &&
			sameIndexer(b.Indexer, rel.Indexer)
	}

	if b.Protocol != domain.ProtocolUsenet && b.Protocol != "" {
		return false
	}
	if !strings.EqualFold(b.SourceTitle, rel.Title) {
		return false
	}
	if b.PublishedDate != nil && b.PublishedDate.Equal(rel.PublishDate) {
		return true
	}
	if !sameIndexer(b.Indexer, rel.Indexer) && samePublishedDateWindow(b.PublishedDate, rel.PublishDate) {
		return true
	}
	return false
}

func sameIndexer(a, b string) bool {
	if strings.TrimSpace(a) == "" {
		return true
	}
	return strings.EqualFold(a, b)
}

func samePublishedDateWindow(a *time.Time, b time.Time) bool {
	if a == nil {
		return true
	}
	diff := a.Sub(b)
	if diff < 0 {
		diff = -diff
	}
	return diff <= 2*time.Minute
}

func movieHasFile(c Candidate, ctx EvalContext) bool {
	if c.Movie == nil {
		return false
	}
	if c.Movie.MovieFileID != nil {
		return *c.Movie.MovieFileID > 0
	}
	return ctx.ExistingFile != nil
}

func filterHistoryForMovie(events []domain.HistoryEvent, movieID int64) []domain.HistoryEvent {
	var out []domain.HistoryEvent
	for _, ev := range events {
		if ev.MovieID == nil || *ev.MovieID == movieID {
			out = append(out, ev)
		}
	}
	return out
}

func qualityModelsEqual(a, b domain.QualityModel) bool {
	return a.Quality.ID == b.Quality.ID && a.Revision == b.Revision
}

func resolveHistoryCustomFormats(movie domain.Movie, ev domain.HistoryEvent, ctx EvalContext) []domain.CustomFormat {
	if ctx.HistoryCustomFormats != nil {
		if fmts, ok := ctx.HistoryCustomFormats[ev.ID]; ok {
			return fmts
		}
	}
	if len(ctx.CustomFormats) == 0 {
		return nil
	}
	input := customformat.Input{
		SimpleReleaseTitle: parser.SimplifyTitle(ev.SourceTitle),
		Quality:            ev.Quality,
		Languages:          ev.Languages,
		OriginalLanguage:   movie.OriginalLanguage,
		Year:               movie.Year,
	}
	matched, err := ctx.formatEvaluator().Calculate(ctx.CustomFormats, input)
	if err != nil {
		return nil
	}
	return matched
}

func resolveQueuedCustomFormats(q QueuedRelease, ctx EvalContext) []domain.CustomFormat {
	if q.MatchedCustomFormats != nil {
		return q.MatchedCustomFormats
	}
	if len(ctx.CustomFormats) == 0 || q.Movie == nil {
		return nil
	}
	rel := q.Release
	if rel.Size == 0 && q.Size > 0 {
		rel.Size = q.Size
	}
	input := customformat.NewInputFromRelease(*q.Movie, q.Parsed, rel)
	matched, err := ctx.formatEvaluator().Calculate(ctx.CustomFormats, input)
	if err != nil {
		return nil
	}
	return matched
}
