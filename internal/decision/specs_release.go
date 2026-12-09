package decision

import (
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

const bytesPerMiB = 1024 * 1024

func megabytesFloatToBytes(mb float64) int64 {
	return int64(math.RoundToEven(mb * float64(bytesPerMiB)))
}

// AcceptableSizeSpecification checks release size against QualityDefinition min/max MB/min bounds.
type AcceptableSizeSpecification struct{}

func (AcceptableSizeSpecification) Name() string           { return "AcceptableSizeSpecification" }
func (AcceptableSizeSpecification) Priority() SpecPriority { return PriorityDefault }

func (AcceptableSizeSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if c.Release.Size == 0 {
		return nil
	}

	qd, ok := ctx.effectiveQualityDefinition(c.Parsed.Quality.Quality.ID)
	if !ok {
		return nil
	}

	runtime := 0
	if c.Movie != nil {
		runtime = c.Movie.Runtime
	}
	if runtime == 0 {
		// Radarr falls back to a median 110-minute runtime when movie runtime is missing.
		runtime = 110
	}

	minBytes := megabytesFloatToBytes(qd.MinSize) * int64(runtime)
	if c.Release.Size < minBytes {
		return reject(
			RejectionBelowMinimumSize,
			fmt.Sprintf("%d bytes is smaller than minimum allowed %d bytes", c.Release.Size, minBytes),
			RejectionPermanent,
		)
	}

	if qd.MaxSize != nil && *qd.MaxSize > 0 {
		maxBytes := megabytesFloatToBytes(*qd.MaxSize) * int64(runtime)
		if c.Release.Size > maxBytes {
			return reject(
				RejectionAboveMaximumSize,
				fmt.Sprintf("%d bytes is larger than maximum allowed %d bytes", c.Release.Size, maxBytes),
				RejectionPermanent,
			)
		}
	}

	return nil
}

// MaximumSizeSpecification rejects releases exceeding the global MaximumSize (MB) setting.
type MaximumSizeSpecification struct{}

func (MaximumSizeSpecification) Name() string           { return "MaximumSizeSpecification" }
func (MaximumSizeSpecification) Priority() SpecPriority { return PriorityDefault }

func (MaximumSizeSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if ctx.MediaManagement.MaximumSize <= 0 || c.Release.Size == 0 {
		return nil
	}

	maxBytes := int64(ctx.MediaManagement.MaximumSize) * bytesPerMiB
	if c.Release.Size > maxBytes {
		return reject(
			RejectionMaximumSizeExceeded,
			fmt.Sprintf("Release size %d exceeds maximum size %d", c.Release.Size, maxBytes),
			RejectionPermanent,
		)
	}
	return nil
}

// MinimumAgeSpecification temporarily rejects Usenet releases younger than MinimumAge minutes.
type MinimumAgeSpecification struct{}

func (MinimumAgeSpecification) Name() string           { return "MinimumAgeSpecification" }
func (MinimumAgeSpecification) Priority() SpecPriority { return PriorityDefault }

func (MinimumAgeSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if c.Release.Protocol != domain.ProtocolUsenet {
		return nil
	}

	minAge := ctx.MediaManagement.MinimumAge
	if minAge <= 0 {
		return nil
	}

	ageMinutes := ctx.effectiveNow().Sub(c.Release.PublishDate).Minutes()
	if ageMinutes < float64(minAge) {
		return reject(
			RejectionMinimumAge,
			fmt.Sprintf("Only %.1f minutes old, minimum age is %d minutes", ageMinutes, minAge),
			RejectionTemporary,
		)
	}
	return nil
}

// RetentionSpecification rejects Usenet releases older than Retention days.
type RetentionSpecification struct{}

func (RetentionSpecification) Name() string           { return "RetentionSpecification" }
func (RetentionSpecification) Priority() SpecPriority { return PriorityDefault }

func (RetentionSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if c.Release.Protocol != domain.ProtocolUsenet {
		return nil
	}

	retention := ctx.MediaManagement.Retention
	if retention <= 0 {
		return nil
	}

	ageDays := int(ctx.effectiveNow().Sub(c.Release.PublishDate).Hours() / 24)
	if ageDays > retention {
		return reject(
			RejectionMaximumAge,
			"Older than configured retention",
			RejectionPermanent,
		)
	}
	return nil
}

// ProtocolSpecification checks whether the release's protocol is enabled in the DelayProfile.
type ProtocolSpecification struct{}

func (ProtocolSpecification) Name() string           { return "ProtocolSpecification" }
func (ProtocolSpecification) Priority() SpecPriority { return PriorityDefault }

func (ProtocolSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	var tags []int64
	if c.Movie != nil {
		tags = c.Movie.Tags
	}
	dp := ctx.effectiveDelayProfile(tags)

	if c.Release.Protocol == domain.ProtocolUsenet && !dp.EnableUsenet {
		return reject(RejectionProtocolDisabled, "Usenet is not enabled for this movie", RejectionPermanent)
	}
	if c.Release.Protocol == domain.ProtocolTorrent && !dp.EnableTorrent {
		return reject(RejectionProtocolDisabled, "Torrent is not enabled for this movie", RejectionPermanent)
	}
	return nil
}

var (
	rawDiscRegexes = []*regexp2.Regexp{
		compileRegex2(`(?:dis[ck])(?:[-_. ]\d+[-_. ])(?:(?:(?:480|720|1080|2160)[ip]|)[-_. ])?(?:Blu\-?ray)`, regexp2.IgnoreCase),
		compileRegex2(`(?:(?:480|720|1080|2160)[ip]|)[-_. ](?:full)[-_. ](?:Blu\-?ray)`, regexp2.IgnoreCase),
		compileRegex2(`(?:\d?x?M?DVD-?[R59])(?:[ ._]|$)`, regexp2.IgnoreCase),
	}
	perlRegexFormat = compileRegex2(`/(?<pattern>.*)/(?<modifiers>[a-z]*)`, regexp2.None)
)

func compileRegex2(pattern string, opts regexp2.RegexOptions) *regexp2.Regexp {
	re := regexp2.MustCompile(pattern, opts)
	re.MatchTimeout = customformat.DefaultMatchTimeout
	return re
}

// RawDiskSpecification rejects raw disc images (DVD/Blu-ray disc structures and vob/iso/m2ts containers).
type RawDiskSpecification struct{}

func (RawDiskSpecification) Name() string           { return "RawDiskSpecification" }
func (RawDiskSpecification) Priority() SpecPriority { return PriorityDefault }

func (RawDiskSpecification) IsSatisfiedBy(c Candidate, _ EvalContext) *Rejection {
	for _, re := range rawDiscRegexes {
		matched, err := re.MatchString(c.Release.Title)
		if err == nil && matched {
			return reject(RejectionRaw, "Raw Bluray/DVD release", RejectionPermanent)
		}
	}

	container := strings.ToLower(strings.TrimSpace(c.Release.Container))
	if container == "" {
		return nil
	}
	switch container {
	case "vob", "iso":
		return reject(RejectionRaw, "Raw DVD release", RejectionPermanent)
	case "m2ts":
		return reject(RejectionRaw, "Raw Bluray release", RejectionPermanent)
	}
	return nil
}

// ReleaseRestrictionsSpecification evaluates required and ignored release profile terms.
type ReleaseRestrictionsSpecification struct {
	mu    sync.RWMutex
	cache map[string]*regexp2.Regexp
}

// NewReleaseRestrictionsSpecification creates a ReleaseRestrictionsSpecification with a compiled regex cache.
func NewReleaseRestrictionsSpecification() *ReleaseRestrictionsSpecification {
	return &ReleaseRestrictionsSpecification{
		cache: make(map[string]*regexp2.Regexp),
	}
}

func (s *ReleaseRestrictionsSpecification) Name() string           { return "ReleaseRestrictionsSpecification" }
func (s *ReleaseRestrictionsSpecification) Priority() SpecPriority { return PriorityDefault }

func (s *ReleaseRestrictionsSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if len(ctx.ReleaseRestrictions) == 0 {
		return nil
	}

	var movieTags []int64
	if c.Movie != nil {
		movieTags = c.Movie.Tags
	}

	title := c.Release.Title
	applicable := enabledReleaseProfiles(ctx.ReleaseRestrictions, movieTags, c.Release.IndexerID)

	for _, rp := range applicable {
		if len(rp.Required) == 0 {
			continue
		}
		if len(s.matchingTerms(rp.Required, title)) == 0 {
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
		if matched := s.matchingTerms(rp.Ignored, title); len(matched) > 0 {
			return reject(
				RejectionMustNotContainPresent,
				fmt.Sprintf("Contains these ignored terms: %s", strings.Join(matched, ", ")),
				RejectionPermanent,
			)
		}
	}

	return nil
}

func enabledReleaseProfiles(profiles []ReleaseProfile, movieTags []int64, indexerID int64) []ReleaseProfile {
	var out []ReleaseProfile
	for _, rp := range profiles {
		if rp.Disabled {
			continue
		}
		if rp.IndexerID != 0 && rp.IndexerID != indexerID {
			continue
		}
		if len(rp.Tags) == 0 || hasTagOverlap(rp.Tags, movieTags) {
			out = append(out, rp)
		}
	}
	return out
}

func (s *ReleaseRestrictionsSpecification) matchingTerms(terms []string, title string) []string {
	var matched []string
	for _, term := range terms {
		if s.termMatches(term, title) {
			matched = append(matched, term)
		}
	}
	return matched
}

func (s *ReleaseRestrictionsSpecification) termMatches(term, title string) bool {
	if re, ok := s.getPerlRegex(term); ok {
		matched, err := re.MatchString(title)
		return err == nil && matched
	}
	return strings.Contains(strings.ToLower(title), strings.ToLower(term))
}

func (s *ReleaseRestrictionsSpecification) getPerlRegex(term string) (*regexp2.Regexp, bool) {
	if s.cache != nil {
		s.mu.RLock()
		re, ok := s.cache[term]
		s.mu.RUnlock()
		if ok {
			return re, re != nil
		}
	}

	m, err := perlRegexFormat.FindStringMatch(term)
	if err != nil || m == nil {
		s.cacheStore(term, nil)
		return nil, false
	}

	pattern := m.GroupByName("pattern").String()
	mods := m.GroupByName("modifiers").String()
	var opts regexp2.RegexOptions
	for _, ch := range mods {
		switch ch {
		case 'm':
			opts |= regexp2.Multiline
		case 's':
			opts |= regexp2.Singleline
		case 'i':
			opts |= regexp2.IgnoreCase
		case 'x':
			opts |= regexp2.IgnorePatternWhitespace
		case 'n':
			opts |= regexp2.ExplicitCapture
		default:
			s.cacheStore(term, nil)
			return nil, false
		}
	}

	compiled, err := regexp2.Compile(pattern, opts)
	if err != nil {
		s.cacheStore(term, nil)
		return nil, false
	}
	compiled.MatchTimeout = customformat.DefaultMatchTimeout
	s.cacheStore(term, compiled)
	return compiled, true
}

func (s *ReleaseRestrictionsSpecification) cacheStore(term string, re *regexp2.Regexp) {
	if s.cache == nil {
		return
	}
	s.mu.Lock()
	s.cache[term] = re
	s.mu.Unlock()
}

// HardcodeSubsSpecification rejects releases with hardcoded subtitles unless allowed or whitelisted.
type HardcodeSubsSpecification struct{}

func (HardcodeSubsSpecification) Name() string           { return "HardcodeSubsSpecification" }
func (HardcodeSubsSpecification) Priority() SpecPriority { return PriorityDefault }

func (HardcodeSubsSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	hc := strings.TrimSpace(c.Parsed.HardcodedSubs)
	if hc == "" {
		hc = strings.TrimSpace(parser.ParseHardcodedSubs(c.Release.Title))
	}
	if ctx.MediaManagement.AllowHardcodedSubs || hc == "" {
		return nil
	}

	lowerHC := strings.ToLower(hc)
	for _, w := range ctx.MediaManagement.WhitelistedHardcodedSubs {
		trimmed := strings.TrimSpace(w)
		if trimmed != "" && strings.Contains(lowerHC, strings.ToLower(trimmed)) {
			return nil
		}
	}

	return reject(RejectionHardcodeSubtitles, fmt.Sprintf("Hardcode subs found: %s", hc), RejectionPermanent)
}

// NotSampleSpecification rejects small releases whose title indicates a sample (< 70 MiB).
type NotSampleSpecification struct{}

func (NotSampleSpecification) Name() string           { return "NotSampleSpecification" }
func (NotSampleSpecification) Priority() SpecPriority { return PriorityDefault }

func (NotSampleSpecification) IsSatisfiedBy(c Candidate, _ EvalContext) *Rejection {
	if strings.Contains(strings.ToLower(c.Release.Title), "sample") && c.Release.Size < 70*bytesPerMiB {
		return reject(RejectionSample, "Sample", RejectionPermanent)
	}
	return nil
}

// RequiredIndexerFlagsSpecification verifies torrent releases carry at least one required indexer flag.
type RequiredIndexerFlagsSpecification struct{}

func (RequiredIndexerFlagsSpecification) Name() string           { return "RequiredIndexerFlagsSpecification" }
func (RequiredIndexerFlagsSpecification) Priority() SpecPriority { return PriorityDefault }

func (RequiredIndexerFlagsSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	idx, ok := ctx.effectiveIndexer(c.Release.IndexerID)
	if !ok {
		return nil
	}
	ts, ok := idx.Settings.(domain.TorznabSettings)
	if !ok || len(ts.RequiredFlags) == 0 {
		return nil
	}

	for _, flag := range ts.RequiredFlags {
		if c.Release.IndexerFlags.Has(flag) {
			return nil
		}
	}

	return reject(RejectionRequiredFlags, "None of the required indexer flags were found", RejectionPermanent)
}

// TorrentSeedingSpecification rejects torrent releases below the indexer's MinimumSeeders threshold.
type TorrentSeedingSpecification struct{}

func (TorrentSeedingSpecification) Name() string           { return "TorrentSeedingSpecification" }
func (TorrentSeedingSpecification) Priority() SpecPriority { return PriorityDefault }

func (TorrentSeedingSpecification) IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection {
	if c.Release.Protocol != domain.ProtocolTorrent || c.Release.IndexerID == 0 {
		return nil
	}

	idx, ok := ctx.effectiveIndexer(c.Release.IndexerID)
	if !ok {
		return nil
	}

	ts, ok := idx.Settings.(domain.TorznabSettings)
	if !ok {
		return nil
	}

	if c.Release.Seeders != nil && *c.Release.Seeders < ts.MinimumSeeders {
		return reject(
			RejectionMinimumSeeders,
			fmt.Sprintf("Not enough seeders: %d. Minimum seeders: %d", *c.Release.Seeders, ts.MinimumSeeders),
			RejectionPermanent,
		)
	}
	return nil
}
