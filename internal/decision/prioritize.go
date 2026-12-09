package decision

import (
	"cmp"
	"math"
	"slices"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const sizeRoundingStep = int64(200 * bytesPerMiB)

// Prioritize ranks decisions per movie using the supplied QualityProfile and DelayProfile.
func Prioritize(decisions []Decision, profile domain.QualityProfile, delayProfile DelayProfile) []Decision {
	ctx := DefaultEvalContext()
	ctx.QualityProfile = profile
	ctx.DelayProfile = delayProfile
	ctx.HasDelayProfile = true
	return PrioritizeWithContext(decisions, ctx)
}

// PrioritizeWithContext ranks decisions per movie using full EvalContext settings
// (quality rank, revision, Custom Format score, protocol, indexer priority/flags,
// torrent seeders/peers, usenet age, and preferred/largest size).
// Unmapped decisions (Candidate.Movie == nil) are preserved at the end.
func PrioritizeWithContext(decisions []Decision, ctx EvalContext) []Decision {
	if len(decisions) <= 1 {
		out := make([]Decision, len(decisions))
		copy(out, decisions)
		return out
	}

	var movieOrder []int64
	byMovie := make(map[int64][]Decision)
	var unmapped []Decision

	for _, d := range decisions {
		if d.Candidate.Movie == nil {
			unmapped = append(unmapped, d)
			continue
		}
		id := d.Candidate.Movie.ID
		if _, exists := byMovie[id]; !exists {
			movieOrder = append(movieOrder, id)
		}
		byMovie[id] = append(byMovie[id], d)
	}

	out := make([]Decision, 0, len(decisions))
	for _, id := range movieOrder {
		group := byMovie[id]
		slices.SortStableFunc(group, func(a, b Decision) int {
			// Descending order: higher score comes first.
			return CompareDecisions(b, a, ctx)
		})
		out = append(out, group...)
	}

	out = append(out, unmapped...)
	return out
}

// CompareDecisions compares two Decisions according to Radarr's DownloadDecisionComparer.
// Returns > 0 when x is preferred over y, < 0 when y is preferred over x, and 0 when tied.
func CompareDecisions(x, y Decision, ctx EvalContext) int {
	comparers := []func(Decision, Decision, EvalContext) int{
		compareQuality,
		compareCustomFormatScore,
		compareProtocol,
		compareIndexerPriority,
		compareIndexerFlags,
		comparePeersIfTorrent,
		compareAgeIfUsenet,
		compareSize,
	}

	for _, fn := range comparers {
		if res := fn(x, y, ctx); res != 0 {
			return res
		}
	}
	return 0
}

func compareQuality(x, y Decision, ctx EvalContext) int {
	profX := ctx.effectiveProfile(x.Candidate)
	profY := ctx.effectiveProfile(y.Candidate)

	idxX, _ := ProfileQualityIndex(profX, x.Candidate.Parsed.Quality.Quality.ID, false)
	idxY, _ := ProfileQualityIndex(profY, y.Candidate.Parsed.Quality.Quality.ID, false)
	if res := cmp.Compare(idxX, idxY); res != 0 {
		return res
	}

	if effectiveProperDownloadType(ctx.MediaManagement.DownloadPropersAndRepacks) == ProperDownloadDoNotPrefer {
		return 0
	}

	return x.Candidate.Parsed.Quality.Revision.Compare(y.Candidate.Parsed.Quality.Revision)
}

func compareCustomFormatScore(x, y Decision, _ EvalContext) int {
	return cmp.Compare(x.Candidate.CustomFormatScore, y.Candidate.CustomFormatScore)
}

func compareProtocol(x, y Decision, ctx EvalContext) int {
	prefX := isPreferredProtocol(x.Candidate, ctx)
	prefY := isPreferredProtocol(y.Candidate, ctx)
	if prefX == prefY {
		return 0
	}
	if prefX {
		return 1
	}
	return -1
}

func isPreferredProtocol(c Candidate, ctx EvalContext) bool {
	var tags []int64
	if c.Movie != nil {
		tags = c.Movie.Tags
	}
	dp := ctx.effectiveDelayProfile(tags)
	return c.Release.Protocol == dp.PreferredProtocol
}

func compareIndexerPriority(x, y Decision, _ EvalContext) int {
	// Lower numeric priority value is preferred.
	return cmp.Compare(y.Candidate.Release.IndexerPriority, x.Candidate.Release.IndexerPriority)
}

func compareIndexerFlags(x, y Decision, ctx EvalContext) int {
	if !ctx.MediaManagement.PreferIndexerFlags {
		return 0
	}
	return cmp.Compare(scoreIndexerFlags(x.Candidate.Release.IndexerFlags), scoreIndexerFlags(y.Candidate.Release.IndexerFlags))
}

func scoreIndexerFlags(flags domain.IndexerFlag) int {
	score := 0
	doubleFlags := []domain.IndexerFlag{
		domain.IndexerFlagGDoubleUpload,
		domain.IndexerFlagGFreeleech,
		domain.IndexerFlagPTPApproved,
		domain.IndexerFlagPTPGolden,
		domain.IndexerFlagGInternal,
	}
	for _, f := range doubleFlags {
		if flags.Has(f) {
			score += 2
		}
	}
	if flags.Has(domain.IndexerFlagGHalfleech) {
		score++
	}
	return score
}

func comparePeersIfTorrent(x, y Decision, _ EvalContext) int {
	if x.Candidate.Release.Protocol != domain.ProtocolTorrent || y.Candidate.Release.Protocol != domain.ProtocolTorrent {
		return 0
	}

	if res := cmp.Compare(log10Rounded(x.Candidate.Release.Seeders), log10Rounded(y.Candidate.Release.Seeders)); res != 0 {
		return res
	}
	return cmp.Compare(log10Rounded(x.Candidate.Release.Peers), log10Rounded(y.Candidate.Release.Peers))
}

func log10Rounded(v *int) float64 {
	if v == nil || *v <= 0 {
		return 0
	}
	return math.RoundToEven(math.Log10(float64(*v)))
}

func compareAgeIfUsenet(x, y Decision, ctx EvalContext) int {
	if x.Candidate.Release.Protocol != domain.ProtocolUsenet || y.Candidate.Release.Protocol != domain.ProtocolUsenet {
		return 0
	}
	return cmp.Compare(usenetAgeScore(x.Candidate.Release, ctx), usenetAgeScore(y.Candidate.Release, ctx))
}

func usenetAgeScore(rel domain.ReleaseInfo, ctx EvalContext) float64 {
	now := ctx.effectiveNow()
	dur := now.Sub(rel.PublishDate)
	ageHours := dur.Hours()
	ageDays := int(ageHours / 24)

	if ageHours < 1 {
		return 1000
	}
	if ageHours <= 24 {
		return 100
	}
	if ageDays <= 7 {
		return 10
	}
	return -math.RoundToEven(math.Log10(float64(ageDays)))
}

func compareSize(x, y Decision, ctx EvalContext) int {
	return cmp.Compare(sizePreferenceScore(x.Candidate, ctx), sizePreferenceScore(y.Candidate, ctx))
}

func sizePreferenceScore(c Candidate, ctx EvalContext) int64 {
	qd, ok := ctx.effectiveQualityDefinition(c.Parsed.Quality.Quality.ID)
	runtime := 0
	if c.Movie != nil {
		runtime = c.Movie.Runtime
	}

	if ok && qd.PreferredSize != nil && runtime > 0 {
		preferredMovieSize := int64(runtime) * megabytesFloatToBytes(*qd.PreferredSize)
		diff := roundToStep(c.Release.Size-preferredMovieSize, sizeRoundingStep)
		if diff < 0 {
			diff = -diff
		}
		return -diff
	}

	return roundToStep(c.Release.Size, sizeRoundingStep)
}

func roundToStep(n, step int64) int64 {
	return (n / step) * step
}
