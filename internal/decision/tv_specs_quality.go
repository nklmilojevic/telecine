package decision

import (
	"fmt"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// EpisodeQualityAllowedByProfileSpecification verifies the release quality is allowed in the series QualityProfile.
type EpisodeQualityAllowedByProfileSpecification struct{}

func (EpisodeQualityAllowedByProfileSpecification) Name() string {
	return "QualityAllowedByProfileSpecification"
}

func (EpisodeQualityAllowedByProfileSpecification) Priority() SpecPriority {
	return PriorityDefault
}

func (EpisodeQualityAllowedByProfileSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	profile := ctx.effectiveProfile(remote)
	parsed := remote.EffectiveParsed()
	if len(profile.Items) == 0 {
		return reject(RejectionQualityNotWanted, fmt.Sprintf("%s is not wanted in profile", parsed.Quality.Quality.Name), RejectionPermanent)
	}
	idx, _ := ProfileQualityIndex(profile, parsed.Quality.Quality.ID, false)
	if idx < 0 || !profile.Items[idx].Allowed {
		return reject(RejectionQualityNotWanted, fmt.Sprintf("%s is not wanted in profile", parsed.Quality.Quality.Name), RejectionPermanent)
	}
	return nil
}

// EpisodeCustomFormatAllowedByProfileSpecification verifies the release meets the profile's MinFormatScore.
type EpisodeCustomFormatAllowedByProfileSpecification struct{}

func (EpisodeCustomFormatAllowedByProfileSpecification) Name() string {
	return "CustomFormatAllowedByProfileSpecification"
}

func (EpisodeCustomFormatAllowedByProfileSpecification) Priority() SpecPriority {
	return PriorityDefault
}

func (EpisodeCustomFormatAllowedByProfileSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	profile := ctx.effectiveProfile(remote)
	if remote.CustomFormatScore < profile.MinFormatScore {
		return reject(
			RejectionCustomFormatMinimumScore,
			fmt.Sprintf("Custom Formats have score %d below profile minimum %d", remote.CustomFormatScore, profile.MinFormatScore),
			RejectionPermanent,
		)
	}
	return nil
}

// EpisodeUpgradeAllowedSpecification rejects upgrades when the QualityProfile disables upgrading.
type EpisodeUpgradeAllowedSpecification struct{}

func (EpisodeUpgradeAllowedSpecification) Name() string {
	return "UpgradeAllowedSpecification"
}

func (EpisodeUpgradeAllowedSpecification) Priority() SpecPriority {
	return PriorityDefault
}

func (EpisodeUpgradeAllowedSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	files := remote.ExistingEpisodeFiles()
	if len(files) == 0 {
		return nil
	}

	profile := ctx.effectiveProfile(remote)
	parsed := remote.EffectiveParsed()

	for _, file := range files {
		currentFormats := resolveEpisodeFileCustomFormats(remote, ctx, file)
		if !IsUpgradeAllowed(profile, file.Quality, currentFormats, parsed.Quality, remote.CustomFormats) {
			return reject(
				RejectionQualityUpgradesDisabled,
				"Existing file and the Quality profile does not allow upgrades",
				RejectionPermanent,
			)
		}
	}
	return nil
}

// EpisodeUpgradeDiskSpecification checks whether a candidate upgrades existing episode files on disk,
// including Sonarr's SeasonPackUpgrade (All / Threshold / Any) rules for full-season packs.
type EpisodeUpgradeDiskSpecification struct{}

func (EpisodeUpgradeDiskSpecification) Name() string           { return "UpgradeDiskSpecification" }
func (EpisodeUpgradeDiskSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeUpgradeDiskSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	profile := ctx.effectiveProfile(remote)
	parsed := remote.EffectiveParsed()
	files := remote.ExistingEpisodeFiles()

	if parsed.FullSeason {
		totalEpisodesInPack := len(remote.Episodes)
		if totalEpisodesInPack == 0 {
			return nil
		}

		missingCount := 0
		for _, ep := range remote.Episodes {
			if !ep.HasFile() {
				missingCount++
			}
		}
		if len(files) == 0 {
			return nil
		}

		upgradedCount := missingCount
		for _, file := range files {
			fileFormats := resolveEpisodeFileCustomFormats(remote, ctx, file)
			fileScore := customformat.Score(profile, fileFormats)
			if !cutoffNotMetWithScore(profile, file.Quality, fileScore, &parsed.Quality) {
				continue
			}
			reason := isUpgradableWithScore(
				profile,
				file.Quality,
				fileScore,
				parsed.Quality,
				remote.CustomFormats,
				remote.CustomFormatScore,
				ctx.PropersAndRepacksMode,
			)
			if reason == UpgradeRejectNone {
				upgradedCount++
			}
		}

		upgradablePct := float64(upgradedCount) / float64(totalEpisodesInPack) * 100.0
		switch ctx.SeasonPackUpgrade {
		case SeasonPackUpgradeAny:
			if upgradedCount > 0 {
				return nil
			}
		case SeasonPackUpgradeThreshold:
			if upgradablePct >= ctx.SeasonPackUpgradeThreshold {
				return nil
			}
		default: // SeasonPackUpgradeAll
			if upgradedCount == totalEpisodesInPack {
				return nil
			}
		}

		return reject(
			RejectionDiskNotUpgrade,
			fmt.Sprintf("Season pack does not meet the upgrade criteria. Upgradable: %d/%d (%.2f%%)", upgradedCount, totalEpisodesInPack, upgradablePct),
			RejectionPermanent,
		)
	}

	for _, file := range files {
		fileFormats := resolveEpisodeFileCustomFormats(remote, ctx, file)
		fileScore := customformat.Score(profile, fileFormats)
		if !cutoffNotMetWithScore(profile, file.Quality, fileScore, &parsed.Quality) {
			return reject(
				RejectionDiskCutoffMet,
				fmt.Sprintf("Existing file meets cutoff: %s", file.Quality.Quality.Name),
				RejectionPermanent,
			)
		}
		reason := isUpgradableWithScore(
			profile,
			file.Quality,
			fileScore,
			parsed.Quality,
			remote.CustomFormats,
			remote.CustomFormatScore,
			ctx.PropersAndRepacksMode,
		)
		if r := episodeDiskRejectionForReason(reason, profile, file, fileScore); r != nil {
			return r
		}
	}

	return nil
}

func episodeDiskRejectionForReason(reason UpgradeRejectReason, profile domain.QualityProfile, file domain.EpisodeFile, currentScore int) *Rejection {
	switch reason {
	case UpgradeRejectNone:
		return nil
	case UpgradeRejectBetterQuality:
		return reject(RejectionDiskHigherPreference, fmt.Sprintf("Existing file on disk is of equal or higher preference: %s", file.Quality.Quality.Name), RejectionPermanent)
	case UpgradeRejectBetterRevision:
		return reject(RejectionDiskHigherRevision, fmt.Sprintf("Existing file on disk is of equal or higher revision: %s", file.Quality.Revision.String()), RejectionPermanent)
	case UpgradeRejectQualityCutoff:
		return reject(RejectionDiskCutoffMet, "Existing file on disk meets quality cutoff", RejectionPermanent)
	case UpgradeRejectCustomFormatCutoff:
		return reject(RejectionDiskCustomFormatCutoff, fmt.Sprintf("Existing file on disk meets Custom Format cutoff: %d", profile.CutoffFormatScore), RejectionPermanent)
	case UpgradeRejectCustomFormatScore:
		return reject(RejectionDiskCustomFormatScore, fmt.Sprintf("Existing file on disk has an equal or higher Custom Format score: %d", currentScore), RejectionPermanent)
	case UpgradeRejectMinCustomFormatScore:
		return reject(RejectionDiskCustomFormatInc, fmt.Sprintf("Existing file on disk has Custom Format score within increment: %d", profile.MinUpgradeFormatScore), RejectionPermanent)
	case UpgradeRejectUpgradesNotAllowed:
		return reject(RejectionDiskUpgradesNotAllowed, fmt.Sprintf("Existing file on disk and Quality Profile '%s' does not allow upgrades", profile.Name), RejectionPermanent)
	default:
		return nil
	}
}

// EpisodeAnimeVersionUpgradeSpecification enforces release-group matching for anime version upgrades.
type EpisodeAnimeVersionUpgradeSpecification struct{}

func (EpisodeAnimeVersionUpgradeSpecification) Name() string {
	return "AnimeVersionUpgradeSpecification"
}

func (EpisodeAnimeVersionUpgradeSpecification) Priority() SpecPriority {
	return PriorityDefault
}

func (EpisodeAnimeVersionUpgradeSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if remote.Series == nil || remote.Series.SeriesType != domain.SeriesTypeAnime {
		return nil
	}
	if effectiveProperDownloadType(ctx.PropersAndRepacksMode) == ProperDownloadDoNotPrefer {
		return nil
	}

	parsed := remote.EffectiveParsed()
	relGroup := strings.TrimSpace(parsed.ReleaseGroup)

	for _, file := range remote.ExistingEpisodeFiles() {
		if !IsRevisionUpgrade(file.Quality, parsed.Quality) {
			continue
		}
		if strings.TrimSpace(file.ReleaseGroup) == "" {
			return reject(RejectionUnknownReleaseGroup, "Existing release group is unknown", RejectionPermanent)
		}
		if relGroup == "" {
			return reject(RejectionUnknownReleaseGroup, "Release group is unknown", RejectionPermanent)
		}
		if file.ReleaseGroup != parsed.ReleaseGroup {
			return reject(
				RejectionReleaseGroupDoesNotMatch,
				fmt.Sprintf("%s does not match existing release group %s", parsed.ReleaseGroup, file.ReleaseGroup),
				RejectionPermanent,
			)
		}
	}

	return nil
}

// EpisodeProperSpecification enforces auto-download proper settings and the 7-day age window for RSS sync.
type EpisodeProperSpecification struct{}

func (EpisodeProperSpecification) Name() string           { return "ProperSpecification" }
func (EpisodeProperSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeProperSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	if ctx.isSearch() || isSearchReleaseSource(remote.ReleaseSource) {
		return nil
	}

	properType := effectiveProperDownloadType(ctx.PropersAndRepacksMode)
	if properType == ProperDownloadDoNotPrefer {
		return nil
	}

	parsed := remote.EffectiveParsed()
	now := ctx.effectiveNow()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	cutoff := today.AddDate(0, 0, -7)

	for _, file := range remote.ExistingEpisodeFiles() {
		if !IsRevisionUpgrade(file.Quality, parsed.Quality) {
			continue
		}
		if properType == ProperDownloadDoNotUpgrade {
			return reject(RejectionPropersDisabled, "Proper downloading is disabled", RejectionPermanent)
		}
		if file.DateAdded.Before(cutoff) {
			return reject(RejectionProperForOldFile, "Proper for old file", RejectionPermanent)
		}
	}
	return nil
}

// EpisodeRepackSpecification enforces release-group matching and repack download settings.
type EpisodeRepackSpecification struct{}

func (EpisodeRepackSpecification) Name() string           { return "RepackSpecification" }
func (EpisodeRepackSpecification) Priority() SpecPriority { return PriorityDefault }

func (EpisodeRepackSpecification) IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection {
	parsed := remote.EffectiveParsed()
	if !parsed.Quality.Revision.IsRepack {
		return nil
	}

	properType := effectiveProperDownloadType(ctx.PropersAndRepacksMode)
	if properType == ProperDownloadDoNotPrefer {
		return nil
	}

	relGroup := strings.TrimSpace(parsed.ReleaseGroup)
	for _, file := range remote.ExistingEpisodeFiles() {
		if !IsRevisionUpgrade(file.Quality, parsed.Quality) {
			continue
		}
		if properType == ProperDownloadDoNotUpgrade {
			return reject(RejectionRepackDisabled, "Repack downloading is disabled", RejectionPermanent)
		}
		fileGroup := strings.TrimSpace(file.ReleaseGroup)
		if fileGroup == "" {
			return reject(RejectionRepackUnknownReleaseGroup, "Unable to determine release group for the existing file", RejectionPermanent)
		}
		if relGroup == "" {
			return reject(RejectionRepackUnknownReleaseGroup, "Unable to determine release group for this release", RejectionPermanent)
		}
		if !strings.EqualFold(fileGroup, relGroup) {
			return reject(
				RejectionRepackReleaseGroupMismatch,
				fmt.Sprintf("Release is a repack for a different release group. Release Group: %s. File release group: %s", relGroup, fileGroup),
				RejectionPermanent,
			)
		}
	}
	return nil
}

func resolveEpisodeFileCustomFormats(remote RemoteEpisode, ctx EpisodeDecisionContext, file domain.EpisodeFile) []domain.CustomFormat {
	if ctx.EpisodeFileCustomFormats != nil {
		if fmts, ok := ctx.EpisodeFileCustomFormats[file.ID]; ok {
			return fmts
		}
	}
	if len(ctx.CustomFormats) == 0 || remote.Series == nil {
		return nil
	}
	input := newCustomFormatInputFromEpisodeFile(*remote.Series, file)
	matched, err := ctx.formatEvaluator().Calculate(ctx.CustomFormats, input)
	if err != nil {
		return nil
	}
	return matched
}

func newCustomFormatInputFromEpisodeRelease(series domain.Series, parsed domain.ParsedEpisodeInfo, release domain.ReleaseInfo, langs []domain.Language) customformat.Input {
	simpleTitle := parsed.SimpleReleaseTitle
	if simpleTitle == "" {
		if parsed.ReleaseTitle != "" {
			simpleTitle = parser.SimplifyTitle(parsed.ReleaseTitle)
		} else if release.Title != "" {
			simpleTitle = parser.SimplifyTitle(release.Title)
		}
	}
	if len(langs) == 0 {
		langs = parsed.Languages
	}
	if len(langs) == 0 {
		langs = release.Languages
	}
	return customformat.Input{
		SimpleReleaseTitle: simpleTitle,
		ReleaseGroup:       parsed.ReleaseGroup,
		Quality:            parsed.Quality,
		Languages:          langs,
		OriginalLanguage:   series.OriginalLanguage,
		IndexerFlags:       release.IndexerFlags,
		Size:               release.Size,
		Year:               series.Year,
	}
}

func newCustomFormatInputFromEpisodeFile(series domain.Series, file domain.EpisodeFile) customformat.Input {
	var releaseTitle string
	switch {
	case strings.TrimSpace(file.SceneName) != "":
		releaseTitle = file.SceneName
	case strings.TrimSpace(file.OriginalFilePath) != "":
		releaseTitle = fileBaseName(file.OriginalFilePath)
	case strings.TrimSpace(file.RelativePath) != "":
		releaseTitle = fileBaseName(file.RelativePath)
	}
	return customformat.Input{
		SimpleReleaseTitle: parser.SimplifyTitle(releaseTitle),
		Filename:           fileBaseName(file.RelativePath),
		ReleaseGroup:       file.ReleaseGroup,
		Quality:            file.Quality,
		Languages:          file.Languages,
		OriginalLanguage:   series.OriginalLanguage,
		IndexerFlags:       file.IndexerFlags,
		Size:               file.Size,
		Year:               series.Year,
	}
}

func fileBaseName(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}
