package customformat

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// DefaultMatchTimeout is the per-match timeout enforced on all Custom Format regex evaluations
// to prevent catastrophic backtracking on untrusted patterns or release titles.
const DefaultMatchTimeout = 250 * time.Millisecond

const bytesPerGiB = 1024 * 1024 * 1024

var defaultEvaluator = NewEvaluator()

// Input holds all metadata fields evaluated by Custom Format specifications.
type Input struct {
	SimpleReleaseTitle string
	Filename           string
	ReleaseGroup       string
	Edition            string
	Quality            domain.QualityModel
	Languages          []domain.Language
	OriginalLanguage   domain.Language
	IndexerFlags       domain.IndexerFlag
	Size               int64
	Year               int
}

// NewInputFromRelease constructs an evaluation Input from a movie, its parsed release info, and indexer release metadata.
func NewInputFromRelease(movie domain.Movie, parsed domain.ParsedMovieInfo, release domain.ReleaseInfo) Input {
	simpleTitle := parsed.SimpleReleaseTitle
	if simpleTitle == "" {
		if parsed.ReleaseTitle != "" {
			simpleTitle = parser.SimplifyTitle(parsed.ReleaseTitle)
		} else if release.Title != "" {
			simpleTitle = parser.SimplifyTitle(release.Title)
		}
	}

	languages := parsed.Languages
	if len(languages) == 0 {
		languages = release.Languages
	}

	year := parsed.Year
	if year <= 0 {
		year = movie.Year
	}

	return Input{
		SimpleReleaseTitle: simpleTitle,
		ReleaseGroup:       parsed.ReleaseGroup,
		Edition:            parsed.Edition,
		Quality:            parsed.Quality,
		Languages:          languages,
		OriginalLanguage:   movie.OriginalLanguage,
		IndexerFlags:       release.IndexerFlags,
		Size:               release.Size,
		Year:               year,
	}
}

// NewInputFromMovieFile constructs an evaluation Input from a movie and an imported MovieFile.
func NewInputFromMovieFile(movie domain.Movie, file domain.MovieFile) Input {
	var releaseTitle string
	switch {
	case strings.TrimSpace(file.SceneName) != "":
		releaseTitle = file.SceneName
	case strings.TrimSpace(file.OriginalFilePath) != "":
		releaseTitle = baseName(file.OriginalFilePath)
	case strings.TrimSpace(file.RelativePath) != "":
		releaseTitle = baseName(file.RelativePath)
	}

	return Input{
		SimpleReleaseTitle: parser.SimplifyTitle(releaseTitle),
		Filename:           baseName(file.RelativePath),
		ReleaseGroup:       file.ReleaseGroup,
		Edition:            file.Edition,
		Quality:            file.Quality,
		Languages:          file.Languages,
		OriginalLanguage:   movie.OriginalLanguage,
		IndexerFlags:       file.IndexerFlags,
		Size:               file.Size,
		Year:               movie.Year,
	}
}

// Option configures an Evaluator.
type Option func(*Evaluator)

// WithMatchTimeout sets the per-match timeout enforced on compiled regular expressions.
// Non-positive durations are ignored and leave the timeout unchanged.
func WithMatchTimeout(d time.Duration) Option {
	return func(e *Evaluator) {
		if d > 0 {
			e.matchTimeout = d
		}
	}
}

// Evaluator evaluates Custom Formats and caches compiled regular expressions safely across goroutines.
type Evaluator struct {
	matchTimeout time.Duration
	mu           sync.RWMutex
	regexCache   map[string]*regexp2.Regexp
}

// NewEvaluator constructs an Evaluator with DefaultMatchTimeout (250ms) unless overridden via options.
func NewEvaluator(opts ...Option) *Evaluator {
	e := &Evaluator{
		matchTimeout: DefaultMatchTimeout,
		regexCache:   make(map[string]*regexp2.Regexp),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// MatchTimeout returns the per-match regex timeout configured on this Evaluator.
func (e *Evaluator) MatchTimeout() time.Duration {
	return e.matchTimeout
}

// EvaluateSpec evaluates a single CustomFormatSpec against input using the default Evaluator.
func EvaluateSpec(spec domain.CustomFormatSpec, input Input) (bool, error) {
	return defaultEvaluator.EvaluateSpec(spec, input)
}

// Matches reports whether cf matches input using the default Evaluator.
func Matches(cf domain.CustomFormat, input Input) (bool, error) {
	return defaultEvaluator.Matches(cf, input)
}

// Calculate returns all formats matching input sorted alphabetically by Name using the default Evaluator.
func Calculate(formats []domain.CustomFormat, input Input) ([]domain.CustomFormat, error) {
	return defaultEvaluator.Calculate(formats, input)
}

// EvaluateSpec evaluates a single CustomFormatSpec against input, applying its Negate flag.
func (e *Evaluator) EvaluateSpec(spec domain.CustomFormatSpec, input Input) (bool, error) {
	unwrapped, err := unwrapSpec(spec)
	if err != nil {
		return false, err
	}

	var matched bool
	switch s := unwrapped.(type) {
	case domain.ReleaseTitleSpecification:
		matched, err = e.matchAny(s.Pattern, input.SimpleReleaseTitle, input.Filename)
		if err != nil {
			return false, err
		}
		return applyNegate(matched, s.Negate), nil

	case domain.ReleaseGroupSpecification:
		matched, err = e.matchString(s.Pattern, input.ReleaseGroup)
		if err != nil {
			return false, err
		}
		return applyNegate(matched, s.Negate), nil

	case domain.EditionSpecification:
		matched, err = e.matchString(s.Pattern, input.Edition)
		if err != nil {
			return false, err
		}
		return applyNegate(matched, s.Negate), nil

	case domain.SourceSpecification:
		src := input.Quality.Quality.Source
		if src == "" {
			src = domain.QualitySourceUnknown
		}
		mod := input.Quality.Quality.Modifier
		var ok bool
		switch s.Source {
		case domain.QualitySourceTVRaw:
			ok = src == domain.QualitySourceTV && mod == domain.QualityModifierRawHD
		case domain.QualitySourceBlurayRaw:
			ok = src == domain.QualitySourceBluray && (mod == domain.QualityModifierRemux || mod == domain.QualityModifierBRDisk)
		case domain.QualitySourceTV:
			ok = src == domain.QualitySourceTV && (!s.DistinguishRaw || mod != domain.QualityModifierRawHD)
		case domain.QualitySourceBluray:
			ok = src == domain.QualitySourceBluray && (!s.DistinguishRaw || (mod != domain.QualityModifierRemux && mod != domain.QualityModifierBRDisk))
		default:
			ok = src == s.Source
		}
		return applyNegate(ok, s.Negate), nil

	case domain.ResolutionSpecification:
		return applyNegate(input.Quality.Quality.Resolution == s.Resolution, s.Negate), nil

	case domain.QualityModifierSpecification:
		mod := input.Quality.Quality.Modifier
		if mod == "" {
			mod = domain.QualityModifierNone
		}
		return applyNegate(mod == s.Modifier, s.Negate), nil

	case domain.LanguageSpecification:
		return applyNegate(matchLanguage(s, input), s.Negate), nil

	case domain.IndexerFlagSpecification:
		return applyNegate(input.IndexerFlags.Has(s.Flag), s.Negate), nil

	case domain.SizeSpecification:
		minBytes := gigabytesToBytes(s.Min)
		maxBytes := gigabytesToBytes(s.Max)
		return applyNegate(input.Size > minBytes && input.Size <= maxBytes, s.Negate), nil

	case domain.YearSpecification:
		return applyNegate(input.Year >= s.Min && input.Year <= s.Max, s.Negate), nil

	default:
		return false, fmt.Errorf("unsupported custom format specification %T", spec)
	}
}

type groupResult struct {
	allRequiredMatched    bool
	hasNonRequired        bool
	anyNonRequiredMatched bool
}

// Matches reports whether cf matches input.
//
// Specifications are grouped by SpecType(). Every required specification in every group
// must evaluate to true (after Negate), and within each group that contains non-required
// specifications, at least one non-required specification must evaluate to true (after Negate).
// An empty specification list never matches.
func (e *Evaluator) Matches(cf domain.CustomFormat, input Input) (bool, error) {
	if len(cf.Specifications) == 0 {
		return false, nil
	}

	groups := make(map[domain.CustomFormatSpecType]*groupResult)
	order := make([]domain.CustomFormatSpecType, 0, len(cf.Specifications))

	for i, wrapped := range cf.Specifications {
		if wrapped.Spec == nil {
			return false, fmt.Errorf("custom format %q specification[%d] is nil", cf.Name, i)
		}

		ok, err := e.EvaluateSpec(wrapped.Spec, input)
		if err != nil {
			return false, fmt.Errorf("custom format %q specification[%d] (%s): %w", cf.Name, i, wrapped.Spec.SpecType(), err)
		}

		specType := wrapped.Spec.SpecType()
		grp, exists := groups[specType]
		if !exists {
			grp = &groupResult{allRequiredMatched: true}
			groups[specType] = grp
			order = append(order, specType)
		}

		meta := wrapped.Spec.Meta()
		if meta.Required {
			if !ok {
				grp.allRequiredMatched = false
			}
		} else {
			grp.hasNonRequired = true
			if ok {
				grp.anyNonRequiredMatched = true
			}
		}
	}

	for _, specType := range order {
		grp := groups[specType]
		if !grp.allRequiredMatched {
			return false, nil
		}
		if grp.hasNonRequired && !grp.anyNonRequiredMatched {
			return false, nil
		}
	}

	return true, nil
}

// Calculate evaluates all formats against input and returns the matching formats sorted alphabetically by Name.
func (e *Evaluator) Calculate(formats []domain.CustomFormat, input Input) ([]domain.CustomFormat, error) {
	matched := make([]domain.CustomFormat, 0)
	for _, cf := range formats {
		ok, err := e.Matches(cf, input)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, cf)
		}
	}

	slices.SortStableFunc(matched, func(a, b domain.CustomFormat) int {
		return strings.Compare(a.Name, b.Name)
	})
	return matched, nil
}

// Score computes the total Custom Format score for matched formats within profile.
func Score(profile domain.QualityProfile, matched []domain.CustomFormat) int {
	if len(matched) == 0 || len(profile.FormatItems) == 0 {
		return 0
	}

	matchedIDs := make(map[int64]struct{}, len(matched))
	matchedNames := make(map[string]struct{}, len(matched))
	for _, cf := range matched {
		if cf.ID != 0 {
			matchedIDs[cf.ID] = struct{}{}
		}
		if cf.Name != "" {
			matchedNames[cf.Name] = struct{}{}
		}
	}

	total := 0
	for _, item := range profile.FormatItems {
		if item.FormatID != 0 {
			if _, ok := matchedIDs[item.FormatID]; ok {
				total += item.Score
			}
			continue
		}
		if item.FormatName != "" {
			if _, ok := matchedNames[item.FormatName]; ok {
				total += item.Score
			}
		}
	}
	return total
}

// FormatNamesForRenaming returns the names of matched formats configured with IncludeCustomFormatWhenRenaming.
func FormatNamesForRenaming(matched []domain.CustomFormat) []string {
	names := make([]string, 0, len(matched))
	for _, cf := range matched {
		if cf.IncludeCustomFormatWhenRenaming {
			names = append(names, cf.Name)
		}
	}
	return names
}

type regexCacheKey struct {
	pattern string
	timeout time.Duration
}

var sharedRegexCache sync.Map // map[regexCacheKey]*regexp2.Regexp

// ValidatePattern verifies that pattern is a non-empty, valid .NET/PCRE2 regex
// accepted by the Custom Format evaluator.
func ValidatePattern(pattern string) error {
	if pattern == "" {
		return errors.New("regex pattern must not be empty")
	}
	if _, err := regexp2.Compile(pattern, regexp2.IgnoreCase); err != nil {
		return fmt.Errorf("invalid regex %q: %w", pattern, err)
	}
	return nil
}

func (e *Evaluator) compileRegex(pattern string) (*regexp2.Regexp, error) {
	if pattern == "" {
		return nil, errors.New("regex pattern must not be empty")
	}

	key := regexCacheKey{pattern: pattern, timeout: e.matchTimeout}
	if cached, ok := sharedRegexCache.Load(key); ok {
		if re, typeOK := cached.(*regexp2.Regexp); typeOK {
			return re, nil
		}
	}

	e.mu.RLock()
	re, ok := e.regexCache[pattern]
	e.mu.RUnlock()
	if ok {
		return re, nil
	}

	compiled, err := regexp2.Compile(pattern, regexp2.IgnoreCase)
	if err != nil {
		return nil, fmt.Errorf("invalid regex %q: %w", pattern, err)
	}
	compiled.MatchTimeout = e.matchTimeout

	actual, _ := sharedRegexCache.LoadOrStore(key, compiled)
	if stored, typeOK := actual.(*regexp2.Regexp); typeOK {
		re = stored
	} else {
		re = compiled
	}

	e.mu.Lock()
	e.regexCache[pattern] = re
	e.mu.Unlock()
	return re, nil
}

func (e *Evaluator) matchString(pattern, target string) (bool, error) {
	re, err := e.compileRegex(pattern)
	if err != nil {
		return false, err
	}
	// Radarr passes null when fields like ReleaseGroup, Edition, or Filename are absent,
	// and RegexSpecificationBase.MatchString(null) returns false without invoking Regex.IsMatch.
	if target == "" {
		return false, nil
	}
	return re.MatchString(target)
}

func (e *Evaluator) matchAny(pattern string, targets ...string) (bool, error) {
	re, err := e.compileRegex(pattern)
	if err != nil {
		return false, err
	}
	for _, target := range targets {
		if target == "" {
			continue
		}
		ok, err := re.MatchString(target)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func matchLanguage(spec domain.LanguageSpecification, input Input) bool {
	comparedID := spec.LanguageID
	if spec.IsOriginalLanguage() && input.OriginalLanguage.ID != 0 && input.OriginalLanguage.ID != domain.LanguageUnknown.ID {
		comparedID = input.OriginalLanguage.ID
	}

	if spec.ExceptLanguage {
		for _, lang := range input.Languages {
			if lang.ID != comparedID {
				return true
			}
		}
		return false
	}

	for _, lang := range input.Languages {
		if lang.ID == comparedID {
			return true
		}
	}
	return false
}

func applyNegate(matched, negate bool) bool {
	if negate {
		return !matched
	}
	return matched
}

func gigabytesToBytes(gb float64) int64 {
	scaled := gb * float64(bytesPerGiB)
	if scaled >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	if scaled <= float64(math.MinInt64) {
		return math.MinInt64
	}
	return int64(math.RoundToEven(scaled))
}

func baseName(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndexAny(trimmed, `/\`); idx >= 0 {
		return trimmed[idx+1:]
	}
	return trimmed
}

func unwrapSpec(spec domain.CustomFormatSpec) (domain.CustomFormatSpec, error) {
	if spec == nil {
		return nil, errors.New("custom format specification is nil")
	}
	switch s := spec.(type) {
	case *domain.ReleaseTitleSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.ReleaseGroupSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.EditionSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.SourceSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.ResolutionSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.QualityModifierSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.LanguageSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.IndexerFlagSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.SizeSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	case *domain.YearSpecification:
		if s == nil {
			return nil, errors.New("custom format specification is nil")
		}
		return *s, nil
	default:
		return spec, nil
	}
}
