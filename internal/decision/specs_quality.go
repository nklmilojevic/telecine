package decision

import (
	"fmt"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
)

// QualityAllowedByProfileSpecification verifies the candidate's quality is allowed in the movie's QualityProfile.
type QualityAllowedByProfileSpecification struct{}

func (QualityAllowedByProfileSpecification) Name() string {
	return "QualityAllowedByProfileSpecification"
}
func (QualityAllowedByProfileSpecification) Priority() SpecPriority { return PriorityDefault }

func (QualityAllowedByProfileSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	profile := ctx.effectiveProfile(c)
	if len(profile.Items) == 0 {
		return reject(RejectionQualityNotWanted, fmt.Sprintf("%s is not wanted in profile", c.Parsed.Quality.Quality.Name), RejectionPermanent)
	}
	idx, _ := ProfileQualityIndex(profile, c.Parsed.Quality.Quality.ID, false)
	if idx < 0 || !profile.Items[idx].Allowed {
		return reject(RejectionQualityNotWanted, fmt.Sprintf("%s is not wanted in profile", c.Parsed.Quality.Quality.Name), RejectionPermanent)
	}
	return nil
}

// CustomFormatAllowedByProfileSpecification verifies the candidate meets the profile's MinFormatScore.
type CustomFormatAllowedByProfileSpecification struct{}

func (CustomFormatAllowedByProfileSpecification) Name() string {
	return "CustomFormatAllowedByProfileSpecification"
}
func (CustomFormatAllowedByProfileSpecification) Priority() SpecPriority { return PriorityDefault }

func (CustomFormatAllowedByProfileSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	profile := ctx.effectiveProfile(c)
	if c.CustomFormatScore < profile.MinFormatScore {
		return reject(
			RejectionCustomFormatMinimumScore,
			fmt.Sprintf("Custom Formats have score %d below profile minimum %d", c.CustomFormatScore, profile.MinFormatScore),
			RejectionPermanent,
		)
	}
	return nil
}

// UpgradeAllowedSpecification rejects upgrades when the QualityProfile disables upgrading.
type UpgradeAllowedSpecification struct{}

func (UpgradeAllowedSpecification) Name() string           { return "UpgradeAllowedSpecification" }
func (UpgradeAllowedSpecification) Priority() SpecPriority { return PriorityDefault }

func (UpgradeAllowedSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	file := ctx.effectiveExistingFile(c)
	if file == nil {
		return nil
	}

	profile := ctx.effectiveProfile(c)
	currentFormats := resolveFileCustomFormats(c, ctx, file)

	if !IsUpgradeAllowed(profile, file.Quality, currentFormats, c.Parsed.Quality, c.MatchedCustomFormats) {
		return reject(
			RejectionQualityUpgradesDisabled,
			"Existing file and the Quality profile does not allow upgrades",
			RejectionPermanent,
		)
	}
	return nil
}

// UpgradeDiskSpecification checks whether a candidate upgrades the existing MovieFile on disk.
type UpgradeDiskSpecification struct{}

func (UpgradeDiskSpecification) Name() string           { return "UpgradeDiskSpecification" }
func (UpgradeDiskSpecification) Priority() SpecPriority { return PriorityDefault }

func (UpgradeDiskSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	file := ctx.effectiveExistingFile(c)
	if file == nil {
		return nil
	}

	profile := ctx.effectiveProfile(c)
	currentFormats := resolveFileCustomFormats(c, ctx, file)
	currentScore := resolveFileCustomFormatScore(profile, currentFormats, ctx)

	if !cutoffNotMetWithScore(profile, file.Quality, currentScore, &c.Parsed.Quality) {
		return reject(
			RejectionDiskCutoffMet,
			fmt.Sprintf("Existing file meets cutoff: %s", file.Quality.Quality.Name),
			RejectionPermanent,
		)
	}

	reason := isUpgradableWithScore(
		profile,
		file.Quality,
		currentScore,
		c.Parsed.Quality,
		c.MatchedCustomFormats,
		c.CustomFormatScore,
		ctx.MediaManagement.DownloadPropersAndRepacks,
	)
	return diskRejectionForReason(reason, profile, file, currentScore)
}

func diskRejectionForReason(reason UpgradeRejectReason, profile domain.QualityProfile, file *domain.MovieFile, currentScore int) *Rejection {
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

// ProperSpecification enforces auto-download proper settings and the 7-day age window for RSS sync.
type ProperSpecification struct{}

func (ProperSpecification) Name() string           { return "ProperSpecification" }
func (ProperSpecification) Priority() SpecPriority { return PriorityDefault }

func (ProperSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if ctx.IsSearch || isSearchReleaseSource(c.ReleaseSource) {
		return nil
	}

	properType := effectiveProperDownloadType(ctx.MediaManagement.DownloadPropersAndRepacks)
	if properType == ProperDownloadDoNotPrefer {
		return nil
	}

	file := ctx.effectiveExistingFile(c)
	if file == nil {
		return nil
	}

	if IsRevisionUpgrade(file.Quality, c.Parsed.Quality) {
		if properType == ProperDownloadDoNotUpgrade {
			return reject(RejectionPropersDisabled, "Proper downloading is disabled", RejectionPermanent)
		}

		now := ctx.effectiveNow()
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		if file.DateAdded.Before(today.AddDate(0, 0, -7)) {
			return reject(RejectionProperForOldFile, "Proper for old file", RejectionPermanent)
		}
	}

	return nil
}

// RepackSpecification enforces release-group matching and repack download settings.
type RepackSpecification struct{}

func (RepackSpecification) Name() string           { return "RepackSpecification" }
func (RepackSpecification) Priority() SpecPriority { return PriorityDefault }

func (RepackSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if !c.Parsed.Quality.Revision.IsRepack {
		return nil
	}

	properType := effectiveProperDownloadType(ctx.MediaManagement.DownloadPropersAndRepacks)
	if properType == ProperDownloadDoNotPrefer {
		return nil
	}

	file := ctx.effectiveExistingFile(c)
	if file == nil {
		return nil
	}

	if IsRevisionUpgrade(file.Quality, c.Parsed.Quality) {
		if properType == ProperDownloadDoNotUpgrade {
			return reject(RejectionRepackDisabled, "Repack downloading is disabled", RejectionPermanent)
		}

		fileGroup := strings.TrimSpace(file.ReleaseGroup)
		if fileGroup == "" {
			return reject(RejectionRepackUnknownReleaseGroup, "Unable to determine release group for the existing file", RejectionPermanent)
		}

		relGroup := strings.TrimSpace(c.Parsed.ReleaseGroup)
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

// LanguageSpecification verifies the candidate includes the language required by the QualityProfile.
type LanguageSpecification struct{}

func (LanguageSpecification) Name() string           { return "LanguageSpecification" }
func (LanguageSpecification) Priority() SpecPriority { return PriorityDefault }

func (LanguageSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	profile := ctx.effectiveProfile(c)
	wanted := profile.Language

	if wanted.ID == domain.LanguageAny.ID || (wanted.ID == 0 && wanted.Name == "") {
		return nil
	}

	langs := c.EffectiveLanguages()

	if wanted.ID == domain.LanguageOriginal.ID {
		if c.Movie == nil || !containsLanguage(langs, c.Movie.OriginalLanguage) {
			origName := "Unknown"
			if c.Movie != nil && c.Movie.OriginalLanguage.Name != "" {
				origName = c.Movie.OriginalLanguage.Name
			}
			return reject(
				RejectionWantedLanguage,
				fmt.Sprintf("Original Language (%s) is wanted", origName),
				RejectionPermanent,
			)
		}
		return nil
	}

	if !containsLanguage(langs, wanted) {
		return reject(
			RejectionWantedLanguage,
			fmt.Sprintf("%s is wanted", wanted.Name),
			RejectionPermanent,
		)
	}
	return nil
}

func containsLanguage(langs []domain.Language, target domain.Language) bool {
	for _, l := range langs {
		if l.ID == target.ID {
			return true
		}
	}
	return false
}

func resolveFileCustomFormats(c Candidate, ctx EvalContext, file *domain.MovieFile) []domain.CustomFormat {
	if ctx.ExistingFileCustomFormats != nil {
		return ctx.ExistingFileCustomFormats
	}
	if len(ctx.CustomFormats) == 0 || file == nil || c.Movie == nil {
		return nil
	}
	input := customformat.NewInputFromMovieFile(*c.Movie, *file)
	matched, err := ctx.formatEvaluator().Calculate(ctx.CustomFormats, input)
	if err != nil {
		return nil
	}
	return matched
}

func resolveFileCustomFormatScore(profile domain.QualityProfile, currentFormats []domain.CustomFormat, ctx EvalContext) int {
	if ctx.ExistingFileCustomFormats == nil && len(ctx.CustomFormats) == 0 && ctx.ExistingFileCustomFormatScore != 0 {
		return ctx.ExistingFileCustomFormatScore
	}
	return customformat.Score(profile, currentFormats)
}

func cutoffNotMetWithScore(profile domain.QualityProfile, current domain.QualityModel, currentScore int, candidate *domain.QualityModel) bool {
	if QualityCutoffNotMet(profile, current, candidate) {
		return true
	}
	cutoff := profile.MinFormatScore
	if profile.UpgradeAllowed {
		cutoff = profile.CutoffFormatScore
	}
	return currentScore < cutoff
}

func isUpgradableWithScore(
	profile domain.QualityProfile,
	current domain.QualityModel,
	currentScore int,
	candidate domain.QualityModel,
	candidateFormats []domain.CustomFormat,
	candidateScoreOverride int,
	properType ProperDownloadType,
) UpgradeRejectReason {
	properType = effectiveProperDownloadType(properType)
	qualityCompare := CompareProfileQuality(profile, candidate.Quality, current.Quality, false)

	if qualityCompare > 0 && QualityCutoffNotMet(profile, current, &candidate) {
		return UpgradeRejectNone
	}

	if qualityCompare < 0 {
		return UpgradeRejectBetterQuality
	}

	revisionCompare := candidate.Revision.Compare(current.Revision)
	if properType != ProperDownloadDoNotPrefer && revisionCompare > 0 {
		return UpgradeRejectNone
	}

	if !profile.UpgradeAllowed {
		return UpgradeRejectUpgradesNotAllowed
	}

	if properType != ProperDownloadDoNotPrefer && revisionCompare < 0 {
		return UpgradeRejectBetterRevision
	}

	if qualityCompare > 0 {
		return UpgradeRejectQualityCutoff
	}

	candidateScore := customformat.Score(profile, candidateFormats)
	if len(candidateFormats) == 0 && candidateScoreOverride != 0 {
		candidateScore = candidateScoreOverride
	}

	if candidateScore <= currentScore {
		return UpgradeRejectCustomFormatScore
	}

	if currentScore >= profile.CutoffFormatScore {
		return UpgradeRejectCustomFormatCutoff
	}

	if candidateScore < currentScore+profile.MinUpgradeFormatScore {
		return UpgradeRejectMinCustomFormatScore
	}

	return UpgradeRejectNone
}

func isSearchReleaseSource(src ReleaseSource) bool {
	return src == ReleaseSourceSearch || src == ReleaseSourceUserInvokedSearch || src == ReleaseSourceInteractiveSearch
}
