package decision

import (
	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
)

// ProfileQualityIndex returns the primary item index and optional inner group index
// of qualityID inside profile.Items. Matches Radarr's QualityProfile.GetIndex semantics,
// returning (0, 0) if qualityID is not present.
func ProfileQualityIndex(profile domain.QualityProfile, qualityID int, respectGroupOrder bool) (int, int) {
	for i, item := range profile.Items {
		if item.Quality != nil && item.Quality.ID == qualityID {
			return i, 0
		}
		if item.ID > 0 && item.ID == qualityID {
			return i, 0
		}
		for g, groupItem := range item.Items {
			if groupItem.Quality != nil && groupItem.Quality.ID == qualityID {
				if respectGroupOrder {
					return i, g
				}
				return i, 0
			}
		}
	}
	return 0, 0
}

// CompareProfileQuality compares two Quality values by their rank inside profile.Items.
func CompareProfileQuality(profile domain.QualityProfile, left, right domain.Quality, respectGroupOrder bool) int {
	li, lg := ProfileQualityIndex(profile, left.ID, respectGroupOrder)
	ri, rg := ProfileQualityIndex(profile, right.ID, respectGroupOrder)
	if li != ri {
		if li < ri {
			return -1
		}
		return 1
	}
	if respectGroupOrder && lg != rg {
		if lg < rg {
			return -1
		}
		return 1
	}
	return 0
}

// CompareProfileQualityID compares two quality or group IDs by their rank inside profile.Items.
func CompareProfileQualityID(profile domain.QualityProfile, leftID, rightID int, respectGroupOrder bool) int {
	li, lg := ProfileQualityIndex(profile, leftID, respectGroupOrder)
	ri, rg := ProfileQualityIndex(profile, rightID, respectGroupOrder)
	if li != ri {
		if li < ri {
			return -1
		}
		return 1
	}
	if respectGroupOrder && lg != rg {
		if lg < rg {
			return -1
		}
		return 1
	}
	return 0
}

// CompareProfileQualityModel compares two QualityModel values by profile rank then Revision.
func CompareProfileQualityModel(profile domain.QualityProfile, left, right domain.QualityModel, respectGroupOrder bool) int {
	if cmp := CompareProfileQuality(profile, left.Quality, right.Quality, respectGroupOrder); cmp != 0 {
		return cmp
	}
	return left.Revision.Compare(right.Revision)
}

// FirstAllowedQuality returns the lowest-ranked allowed Quality in profile.Items.
func FirstAllowedQuality(profile domain.QualityProfile) (domain.Quality, bool) {
	for _, item := range profile.Items {
		if !item.Allowed {
			continue
		}
		if item.Quality != nil {
			return *item.Quality, true
		}
		if len(item.Items) > 0 && item.Items[0].Quality != nil {
			return *item.Items[0].Quality, true
		}
	}
	return domain.Quality{}, false
}

// LastAllowedQuality returns the highest-ranked allowed Quality in profile.Items.
func LastAllowedQuality(profile domain.QualityProfile) (domain.Quality, bool) {
	for i := len(profile.Items) - 1; i >= 0; i-- {
		item := profile.Items[i]
		if !item.Allowed {
			continue
		}
		if item.Quality != nil {
			return *item.Quality, true
		}
		if len(item.Items) > 0 && item.Items[len(item.Items)-1].Quality != nil {
			return *item.Items[len(item.Items)-1].Quality, true
		}
	}
	return domain.Quality{}, false
}

// IsRevisionUpgrade reports whether candidate is a better revision for the exact same Quality.
func IsRevisionUpgrade(current, candidate domain.QualityModel) bool {
	return current.Quality.ID == candidate.Quality.ID && candidate.Revision.Compare(current.Revision) > 0
}

// QualityCutoffNotMet reports whether current quality has not yet reached the profile cutoff,
// or whether candidate is a revision upgrade for current.
func QualityCutoffNotMet(profile domain.QualityProfile, current domain.QualityModel, candidate *domain.QualityModel) bool {
	cutoff := profile.Cutoff
	if !profile.UpgradeAllowed {
		if first, ok := FirstAllowedQuality(profile); ok {
			cutoff = first.ID
		}
	}

	if CompareProfileQualityID(profile, current.Quality.ID, cutoff, false) < 0 {
		return true
	}

	if candidate != nil && IsRevisionUpgrade(current, *candidate) {
		return true
	}

	return false
}

func customFormatCutoffNotMet(profile domain.QualityProfile, currentFormats []domain.CustomFormat) bool {
	score := customformat.Score(profile, currentFormats)
	cutoff := profile.MinFormatScore
	if profile.UpgradeAllowed {
		cutoff = profile.CutoffFormatScore
	}
	return score < cutoff
}

// CutoffNotMet reports whether either the quality cutoff or the Custom Format cutoff is still unmet.
func CutoffNotMet(profile domain.QualityProfile, current domain.QualityModel, currentFormats []domain.CustomFormat, candidate *domain.QualityModel) bool {
	if QualityCutoffNotMet(profile, current, candidate) {
		return true
	}
	return customFormatCutoffNotMet(profile, currentFormats)
}

// IsUpgradeAllowed reports whether upgrading from current to candidate is permitted by profile.
func IsUpgradeAllowed(profile domain.QualityProfile, current domain.QualityModel, currentFormats []domain.CustomFormat, candidate domain.QualityModel, candidateFormats []domain.CustomFormat) bool {
	if IsRevisionUpgrade(current, candidate) {
		return true
	}

	isQualityUpgrade := CompareProfileQualityModel(profile, candidate, current, false) > 0
	isFormatUpgrade := customformat.Score(profile, candidateFormats) > customformat.Score(profile, currentFormats)

	if isQualityUpgrade || isFormatUpgrade {
		return profile.UpgradeAllowed
	}

	return true
}

// IsUpgradable evaluates Radarr's full upgrade decision rules (quality rank, revision/PROPER,
// UpgradeAllowed, cutoff, Custom Format score delta, CutoffFormatScore, and MinUpgradeFormatScore).
func IsUpgradable(
	profile domain.QualityProfile,
	current domain.QualityModel,
	currentFormats []domain.CustomFormat,
	candidate domain.QualityModel,
	candidateFormats []domain.CustomFormat,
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

	currentScore := customformat.Score(profile, currentFormats)
	candidateScore := customformat.Score(profile, candidateFormats)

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
