package decision

import (
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// MovieMapper resolves a parsed release to a library Movie.
// Returning (nil, nil) means no matching movie exists in the library.
type MovieMapper func(parsed domain.ParsedMovieInfo, release domain.ReleaseInfo, ctx EvalContext) (*domain.Movie, error)

// Engine evaluates releases and candidates against an ordered set of Specifications.
type Engine struct {
	specs  []Specification
	mapper MovieMapper
}

// DefaultSpecifications returns all standard Radarr download decision specifications.
func DefaultSpecifications() []Specification {
	return []Specification{
		QualityAllowedByProfileSpecification{},
		CustomFormatAllowedByProfileSpecification{},
		UpgradeAllowedSpecification{},
		UpgradeDiskSpecification{},
		ProperSpecification{},
		RepackSpecification{},
		AcceptableSizeSpecification{},
		MaximumSizeSpecification{},
		LanguageSpecification{},
		MonitoredMovieSpecification{},
		AvailabilitySpecification{},
		MovieSpecification{},
		AlreadyImportedSpecification{},
		HistorySpecification{},
		QueueSpecification{},
		PendingSpecification{},
		BlockedIndexerSpecification{},
		IndexerTagSpecification{},
		ProtocolSpecification{},
		DelaySpecification{},
		MinimumAgeSpecification{},
		RetentionSpecification{},
		RawDiskSpecification{},
		NewReleaseRestrictionsSpecification(),
		RequiredIndexerFlagsSpecification{},
		TorrentSeedingSpecification{},
		HardcodeSubsSpecification{},
		NotSampleSpecification{},
		BlocklistSpecification{},
		FreeSpaceSpecification{},
		DeletedMovieFileSpecification{},
	}
}

// NewEngine constructs an Engine with the given specifications, or DefaultSpecifications when none are passed.
func NewEngine(specs ...Specification) *Engine {
	return NewEngineWithMapper(nil, specs...)
}

// NewEngineWithMapper constructs an Engine with a custom MovieMapper and specification list.
func NewEngineWithMapper(mapper MovieMapper, specs ...Specification) *Engine {
	if len(specs) == 0 {
		specs = DefaultSpecifications()
	}
	if mapper == nil {
		mapper = defaultMovieMapper
	}
	copied := make([]Specification, len(specs))
	copy(copied, specs)
	return &Engine{
		specs:  copied,
		mapper: mapper,
	}
}

// Evaluate parses, maps, scores, and runs specifications against a batch of indexer releases.
func (e *Engine) Evaluate(releases []domain.ReleaseInfo, ctx EvalContext) []Decision {
	source := resolveReleaseSource(ctx)
	decisions := make([]Decision, 0, len(releases))

	for _, rel := range releases {
		parsed := parser.ParseMovieTitle(rel.Title)

		if parsed == nil || strings.TrimSpace(parsed.PrimaryMovieTitle()) == "" {
			if ctx.IsSearch {
				fallback := domain.ParsedMovieInfo{
					ReleaseTitle: rel.Title,
					Languages:    parser.ParseLanguages(rel.Title),
					Quality:      parser.ParseQuality(rel.Title),
				}
				c := Candidate{
					Release:       rel,
					Parsed:        fallback,
					Languages:     fallback.Languages,
					ReleaseSource: source,
				}
				decisions = append(decisions, newDecision(c, []Rejection{
					*reject(RejectionUnableToParse, "Unable to parse release", RejectionPermanent),
				}))
			}
			continue
		}

		movie, err := e.mapper(*parsed, rel, ctx)
		if err != nil {
			c := Candidate{
				Release:       rel,
				Parsed:        *parsed,
				Languages:     parsed.Languages,
				ReleaseSource: source,
			}
			decisions = append(decisions, newDecision(c, []Rejection{
				*reject(RejectionError, "Unexpected error processing release: "+err.Error(), RejectionPermanent),
			}))
			continue
		}

		if movie == nil {
			msg := "Unknown Movie. Unable to match to correct movie using release title."
			if ctx.IsPushedRelease {
				msg = "Unknown Movie. Unable to match to existing movie in Library using release title."
			}
			c := Candidate{
				Release:       rel,
				Parsed:        *parsed,
				Languages:     parsed.Languages,
				ReleaseSource: source,
			}
			decisions = append(decisions, newDecision(c, []Rejection{
				*reject(RejectionUnknownMovie, msg, RejectionPermanent),
			}))
			continue
		}

		c := Candidate{
			Movie:           movie,
			Release:         rel,
			Parsed:          *parsed,
			Languages:       aggregateLanguages(movie, *parsed, rel, ctx),
			ReleaseSource:   source,
			DownloadAllowed: true,
		}
		decisions = append(decisions, e.EvaluateCandidate(c, ctx))
	}

	return decisions
}

// EvaluateCandidates evaluates a batch of pre-mapped Candidates.
func (e *Engine) EvaluateCandidates(candidates []Candidate, ctx EvalContext) []Decision {
	out := make([]Decision, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, e.EvaluateCandidate(c, ctx))
	}
	return out
}

// EvaluateCandidate computes Custom Formats if needed and evaluates all specifications by priority group.
func (e *Engine) EvaluateCandidate(c Candidate, ctx EvalContext) Decision {
	if c.Movie == nil {
		return newDecision(c, []Rejection{
			*reject(RejectionUnknownMovie, "Unknown Movie. Unable to match to movie.", RejectionPermanent),
		})
	}

	if len(c.Languages) == 0 {
		c.Languages = aggregateLanguages(c.Movie, c.Parsed, c.Release, ctx)
	}

	if len(c.MatchedCustomFormats) == 0 && len(ctx.CustomFormats) > 0 {
		input := customformat.NewInputFromRelease(*c.Movie, c.Parsed, c.Release)
		input.Languages = c.Languages
		if matched, err := ctx.formatEvaluator().Calculate(ctx.CustomFormats, input); err == nil {
			c.MatchedCustomFormats = matched
			c.CustomFormatScore = customformat.Score(ctx.effectiveProfile(c), matched)
		}
	}

	groups := e.groupedSpecs()
	var rejections []Rejection

	for _, group := range groups {
		var groupRejections []Rejection
		for _, spec := range group.specs {
			if r := spec.IsSatisfiedBy(c, ctx); r != nil {
				groupRejections = append(groupRejections, *r)
			}
		}
		if len(groupRejections) > 0 {
			rejections = groupRejections
			break
		}
	}

	return newDecision(c, rejections)
}

type specGroup struct {
	priority SpecPriority
	specs    []Specification
}

func (e *Engine) groupedSpecs() []specGroup {
	if len(e.specs) == 0 {
		return nil
	}

	byPriority := make(map[SpecPriority][]Specification)
	priorities := make([]SpecPriority, 0, 2)

	for _, s := range e.specs {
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
	groups := make([]specGroup, 0, len(priorities))
	for _, p := range priorities {
		groups = append(groups, specGroup{
			priority: p,
			specs:    byPriority[p],
		})
	}
	return groups
}

func resolveReleaseSource(ctx EvalContext) ReleaseSource {
	if ctx.IsInteractive {
		return ReleaseSourceInteractiveSearch
	}
	if ctx.IsUserInvokedSearch {
		return ReleaseSourceUserInvokedSearch
	}
	if ctx.IsSearch {
		return ReleaseSourceSearch
	}
	if ctx.IsPushedRelease {
		return ReleaseSourceReleasePush
	}
	return ReleaseSourceRSS
}

func defaultMovieMapper(parsed domain.ParsedMovieInfo, release domain.ReleaseInfo, ctx EvalContext) (*domain.Movie, error) {
	candidates := ctx.Movies
	if len(candidates) == 0 && ctx.Movie != nil {
		candidates = []domain.Movie{*ctx.Movie}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	tmdbID := release.TMDBID
	if tmdbID == 0 {
		tmdbID = parsed.TMDBID
	}
	imdbID := release.IMDbID
	if imdbID == "" {
		imdbID = parsed.IMDbID
	}

	for i := range candidates {
		m := candidates[i]
		if tmdbID != 0 && m.TMDBID == tmdbID {
			return &m, nil
		}
		if imdbID != "" && m.IMDbID != "" && strings.EqualFold(imdbID, m.IMDbID) {
			return &m, nil
		}
	}

	for i := range candidates {
		m := candidates[i]
		if movieMatchesParsed(m, parsed) {
			return &m, nil
		}
	}

	return nil, nil
}

func movieMatchesParsed(m domain.Movie, parsed domain.ParsedMovieInfo) bool {
	if m.Title == "" && m.OriginalTitle == "" && m.CleanTitle == "" {
		return true
	}

	if parsed.Year > 0 && m.Year > 0 {
		diff := parsed.Year - m.Year
		if diff < -1 || diff > 1 {
			return false
		}
	}

	targetTitles := []string{
		parser.NormalizeTitle(m.Title),
		parser.NormalizeTitle(m.OriginalTitle),
		parser.NormalizeTitle(m.CleanTitle),
	}

	for _, pt := range parsed.MovieTitles {
		norm := parser.NormalizeTitle(pt)
		if norm == "" {
			continue
		}
		for _, target := range targetTitles {
			if target != "" && norm == target {
				return true
			}
		}
	}

	return false
}

// aggregateLanguages mirrors Radarr's AggregateLanguages augmenter: prefers indexer-provided
// languages, expands multi-language indexer tags, falls back to movie.OriginalLanguage when
// parsed languages are empty or Unknown, and resolves LanguageOriginal tokens.
func aggregateLanguages(movie *domain.Movie, parsed domain.ParsedMovieInfo, release domain.ReleaseInfo, ctx EvalContext) []domain.Language {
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

	if movie != nil && movie.OriginalLanguage.ID != 0 {
		if len(langs) == 0 || (len(langs) == 1 && langs[0].ID == domain.LanguageUnknown.ID) {
			langs = []domain.Language{movie.OriginalLanguage}
		} else if containsLanguage(langs, domain.LanguageOriginal) {
			filtered := make([]domain.Language, 0, len(langs))
			for _, l := range langs {
				if l.ID != domain.LanguageOriginal.ID {
					filtered = append(filtered, l)
				}
			}
			if !containsLanguage(filtered, movie.OriginalLanguage) {
				filtered = append(filtered, movie.OriginalLanguage)
			} else {
				filtered = append(filtered, domain.LanguageUnknown)
			}
			langs = filtered
		}
	}

	return langs
}
