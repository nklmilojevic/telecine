package decision

import (
	"fmt"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// EpisodeAcceptableSizeSpecification checks release size against quality min/max MiB/min
// scaled across the matched episodes' total runtime (with Sonarr's 24h pilot 45m fallback).
type EpisodeAcceptableSizeSpecification struct{}

func (EpisodeAcceptableSizeSpecification) Name() string           { return "AcceptableSizeSpecification" }
func (EpisodeAcceptableSizeSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeAcceptableSizeSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	parsed := remote.EffectiveParsed()
	if parsed.Special {
		return nil
	}
	if remote.Release.Size == 0 {
		return nil
	}

	totalRuntime := episodeTotalRuntime(remote, ctx)
	if totalRuntime == 0 {
		return reject(
			RejectionUnknownRuntime,
			"Runtime of all episodes is 0, unable to validate size until it is available",
			RejectionPermanent,
		)
	}

	profile := ctx.effectiveProfile(remote)
	bounds, ok := ctx.effectiveQualityBounds(profile, parsed.Quality.Quality.ID)
	if !ok {
		return nil
	}

	minBytes := megabytesFloatToBytes(bounds.MinSize) * int64(totalRuntime)
	if remote.Release.Size < minBytes {
		return reject(
			RejectionBelowMinimumSize,
			fmt.Sprintf("%d bytes is smaller than minimum allowed %d bytes", remote.Release.Size, minBytes),
			RejectionPermanent,
		)
	}

	if bounds.MaxSize != nil && *bounds.MaxSize > 0 {
		maxBytes := megabytesFloatToBytes(*bounds.MaxSize) * int64(totalRuntime)
		if remote.Release.Size > maxBytes {
			return reject(
				RejectionAboveMaximumSize,
				fmt.Sprintf("%d bytes is larger than maximum allowed %d bytes", remote.Release.Size, maxBytes),
				RejectionPermanent,
			)
		}
	}

	return nil
}

func episodeTotalRuntime(remote RemoteEpisode, ctx EpisodeDecisionContext) int {
	seriesRuntime := 0
	if remote.Series != nil {
		seriesRuntime = remote.Series.Runtime
	}

	if seriesRuntime == 0 && remote.Series != nil && len(remote.Episodes) > 0 {
		if firstSeason, ok := firstNonSpecialSeasonNumber(remote.Series.Seasons); ok {
			seasonEps := ctx.SeasonEpisodes[firstSeason]
			if len(seasonEps) > 0 {
				pilot := seasonEps[0]
				if remote.Episodes[0].SeasonNumber == pilot.SeasonNumber {
					base := remote.Release.PublishDate
					if pilot.AirDateUTC != nil {
						base = *pilot.AirDateUTC
					}
					graceEnd := base.Add(24 * time.Hour)
					allWithinGrace := true
					for _, ep := range remote.Episodes {
						if ep.AirDateUTC != nil && !ep.AirDateUTC.Before(graceEnd) {
							allWithinGrace = false
							break
						}
					}
					if allWithinGrace {
						seriesRuntime = 45
					}
				}
			}
		}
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

func firstNonSpecialSeasonNumber(seasons []domain.Season) (int, bool) {
	found := false
	minSeason := 0
	for _, s := range seasons {
		if s.SeasonNumber <= 0 {
			continue
		}
		if !found || s.SeasonNumber < minSeason {
			minSeason = s.SeasonNumber
			found = true
		}
	}
	return minSeason, found
}

// EpisodeMaximumSizeSpecification rejects releases exceeding the global MaximumSizeMB limit.
type EpisodeMaximumSizeSpecification struct{}

func (EpisodeMaximumSizeSpecification) Name() string           { return "MaximumSizeSpecification" }
func (EpisodeMaximumSizeSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeMaximumSizeSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.MaximumSizeMB <= 0 || remote.Release.Size == 0 {
		return nil
	}
	maxBytes := ctx.MaximumSizeMB * bytesPerMiB
	if remote.Release.Size > maxBytes {
		return reject(
			RejectionMaximumSizeExceeded,
			fmt.Sprintf("Release size %d exceeds maximum size %d", remote.Release.Size, maxBytes),
			RejectionPermanent,
		)
	}
	return nil
}

// EpisodeMinimumAgeSpecification temporarily rejects Usenet releases younger than MinimumAgeMinutes.
type EpisodeMinimumAgeSpecification struct{}

func (EpisodeMinimumAgeSpecification) Name() string           { return "MinimumAgeSpecification" }
func (EpisodeMinimumAgeSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeMinimumAgeSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if remote.Release.Protocol != domain.ProtocolUsenet || ctx.MinimumAgeMinutes <= 0 {
		return nil
	}
	ageMinutes := ctx.effectiveNow().Sub(remote.Release.PublishDate).Minutes()
	if ageMinutes < float64(ctx.MinimumAgeMinutes) {
		return reject(
			RejectionMinimumAge,
			fmt.Sprintf("Only %.1f minutes old, minimum age is %d minutes", ageMinutes, ctx.MinimumAgeMinutes),
			RejectionTemporary,
		)
	}
	return nil
}

// EpisodeRetentionSpecification rejects Usenet releases older than RetentionDays.
type EpisodeRetentionSpecification struct{}

func (EpisodeRetentionSpecification) Name() string           { return "RetentionSpecification" }
func (EpisodeRetentionSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeRetentionSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if remote.Release.Protocol != domain.ProtocolUsenet || ctx.RetentionDays <= 0 {
		return nil
	}
	ageDays := int(ctx.effectiveNow().Sub(remote.Release.PublishDate).Hours() / 24)
	if ageDays > ctx.RetentionDays {
		return reject(RejectionMaximumAge, "Older than configured retention", RejectionPermanent)
	}
	return nil
}

// EpisodeProtocolSpecification checks whether the release protocol is enabled in the matched DelayProfile.
type EpisodeProtocolSpecification struct{}

func (EpisodeProtocolSpecification) Name() string           { return "ProtocolSpecification" }
func (EpisodeProtocolSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeProtocolSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	dp := ctx.effectiveDelayProfile(seriesTags(remote.Series))
	if remote.Release.Protocol == domain.ProtocolUsenet && !dp.EnableUsenet {
		return reject(RejectionProtocolDisabled, "Usenet is not enabled for this series", RejectionPermanent)
	}
	if remote.Release.Protocol == domain.ProtocolTorrent && !dp.EnableTorrent {
		return reject(RejectionProtocolDisabled, "Torrent is not enabled for this series", RejectionPermanent)
	}
	return nil
}

// EpisodeRawDiskSpecification rejects raw disc images (DVD/Blu-ray disc structures and vob/iso/m2ts containers).
type EpisodeRawDiskSpecification struct{}

func (EpisodeRawDiskSpecification) Name() string           { return "RawDiskSpecification" }
func (EpisodeRawDiskSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeRawDiskSpecification) IsSatisfiedBy(remote RemoteEpisode, _ EpisodeDecisionContext) *Rejection {
	return (RawDiskSpecification{}).IsSatisfiedBy(Candidate{Release: remote.Release}, EvalContext{})
}

// EpisodeReleaseRestrictionsSpecification evaluates required and ignored release profile terms for TV series.
type EpisodeReleaseRestrictionsSpecification struct {
	matcher *ReleaseRestrictionsSpecification
}

// NewEpisodeReleaseRestrictionsSpecification creates an EpisodeReleaseRestrictionsSpecification with a compiled regex cache.
func NewEpisodeReleaseRestrictionsSpecification() *EpisodeReleaseRestrictionsSpecification {
	return &EpisodeReleaseRestrictionsSpecification{
		matcher: NewReleaseRestrictionsSpecification(),
	}
}

func (s *EpisodeReleaseRestrictionsSpecification) Name() string {
	return "ReleaseRestrictionsSpecification"
}

func (s *EpisodeReleaseRestrictionsSpecification) Priority() SpecPriority {
	return PriorityDefault
}

func (s *EpisodeReleaseRestrictionsSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if len(ctx.ReleaseProfiles) == 0 {
		return nil
	}
	matcher := s.matcher
	if matcher == nil {
		matcher = NewReleaseRestrictionsSpecification()
	}
	applicable := enabledReleaseProfiles(ctx.ReleaseProfiles, seriesTags(remote.Series), remote.Release.IndexerID)
	title := remote.Release.Title

	for _, rp := range applicable {
		if len(rp.Required) == 0 {
			continue
		}
		if len(matcher.matchingTerms(rp.Required, title)) == 0 {
			return reject(
				RejectionMustContainMissing,
				fmt.Sprintf("Does not contain one of the required terms: %s", strings.Join(rp.Required, ", ")),
				RejectionPermanent,
			)
		}
	}

	for _, rp := range applicable {
		if len(rp.Ignored) == 0 {
			continue
		}
		if matched := matcher.matchingTerms(rp.Ignored, title); len(matched) > 0 {
			return reject(
				RejectionMustNotContainPresent,
				fmt.Sprintf("Contains these ignored terms: %s", strings.Join(matched, ", ")),
				RejectionPermanent,
			)
		}
	}

	return nil
}

// EpisodeNotSampleSpecification rejects small releases whose title indicates a sample (< 70 MiB).
type EpisodeNotSampleSpecification struct{}

func (EpisodeNotSampleSpecification) Name() string           { return "NotSampleSpecification" }
func (EpisodeNotSampleSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeNotSampleSpecification) IsSatisfiedBy(remote RemoteEpisode, _ EpisodeDecisionContext) *Rejection {
	return (NotSampleSpecification{}).IsSatisfiedBy(Candidate{Release: remote.Release}, EvalContext{})
}

// EpisodeTorrentSeedingSpecification rejects torrent releases below the indexer's MinimumSeeders threshold.
type EpisodeTorrentSeedingSpecification struct{}

func (EpisodeTorrentSeedingSpecification) Name() string           { return "TorrentSeedingSpecification" }
func (EpisodeTorrentSeedingSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeTorrentSeedingSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if remote.Release.Protocol != domain.ProtocolTorrent || remote.Release.IndexerID == 0 {
		return nil
	}
	idx, ok := ctx.effectiveIndexer(remote.Release.IndexerID)
	if !ok {
		return nil
	}
	ts, ok := idx.Settings.(domain.TorznabSettings)
	if !ok {
		return nil
	}
	if remote.Release.Seeders != nil && *remote.Release.Seeders < ts.MinimumSeeders {
		return reject(
			RejectionMinimumSeeders,
			fmt.Sprintf("Not enough seeders: %d. Minimum seeders: %d", *remote.Release.Seeders, ts.MinimumSeeders),
			RejectionPermanent,
		)
	}
	return nil
}

func seriesTags(series *domain.Series) []int64 {
	if series == nil {
		return nil
	}
	return series.Tags
}
