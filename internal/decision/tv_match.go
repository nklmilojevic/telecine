package decision

import (
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// SeriesTitleMatcher holds pre-normalized canonical and alias titles for a single series
// so repeated release checks during a search avoid re-normalizing the target series titles.
type SeriesTitleMatcher struct {
	titles map[string]struct{}
}

// NewSeriesTitleMatcher precomputes the set of normalized titles for ser.
func NewSeriesTitleMatcher(ser domain.Series) SeriesTitleMatcher {
	titles := make(map[string]struct{}, 3+len(ser.AlternateTitles)*2)
	addClean := func(s string) {
		if s != "" {
			titles[s] = struct{}{}
		}
	}
	if ser.Title != "" {
		addClean(parser.CleanSeriesTitle(ser.Title))
	}
	addClean(ser.CleanTitle)
	if ser.OriginalTitle != "" {
		addClean(parser.CleanSeriesTitle(ser.OriginalTitle))
	}
	for _, at := range ser.AlternateTitles {
		addClean(at.CleanTitle)
		if at.Title != "" {
			addClean(parser.CleanSeriesTitle(at.Title))
		}
	}
	return SeriesTitleMatcher{titles: titles}
}

// MatchesCleanTitle reports whether cleanParsed matches any pre-normalized title of the series.
func (m SeriesTitleMatcher) MatchesCleanTitle(cleanParsed string) bool {
	if cleanParsed == "" {
		return false
	}
	_, ok := m.titles[cleanParsed]
	return ok
}

// SeriesMatchesCanonicalTitle reports whether cleanParsed matches the series' primary or clean title.
func SeriesMatchesCanonicalTitle(ser domain.Series, cleanParsed string) bool {
	if cleanParsed == "" {
		return false
	}
	if parser.CleanSeriesTitle(ser.Title) == cleanParsed {
		return true
	}
	return ser.CleanTitle != "" && ser.CleanTitle == cleanParsed
}

// SeriesMatchesAliasTitle reports whether cleanParsed matches the series' original or alternate titles.
func SeriesMatchesAliasTitle(ser domain.Series, cleanParsed string) bool {
	if cleanParsed == "" {
		return false
	}
	if ser.OriginalTitle != "" && parser.CleanSeriesTitle(ser.OriginalTitle) == cleanParsed {
		return true
	}
	for _, at := range ser.AlternateTitles {
		if at.CleanTitle != "" && at.CleanTitle == cleanParsed {
			return true
		}
		if at.Title != "" && parser.CleanSeriesTitle(at.Title) == cleanParsed {
			return true
		}
	}
	return false
}

// SeriesMatchesCleanTitle reports whether cleanParsed matches the series' canonical title or any alias.
func SeriesMatchesCleanTitle(ser domain.Series, cleanParsed string) bool {
	return SeriesMatchesCanonicalTitle(ser, cleanParsed) || SeriesMatchesAliasTitle(ser, cleanParsed)
}

// MatchSeriesCandidatesByCleanTitle returns matching series, preferring canonical titles over aliases.
func MatchSeriesCandidatesByCleanTitle(seriesList []domain.Series, cleanParsed string) []domain.Series {
	if cleanParsed == "" || len(seriesList) == 0 {
		return nil
	}
	var canonical []domain.Series
	for i := range seriesList {
		if SeriesMatchesCanonicalTitle(seriesList[i], cleanParsed) {
			canonical = append(canonical, seriesList[i])
		}
	}
	if len(canonical) > 0 {
		return canonical
	}
	var aliases []domain.Series
	for i := range seriesList {
		if SeriesMatchesAliasTitle(seriesList[i], cleanParsed) {
			aliases = append(aliases, seriesList[i])
		}
	}
	return aliases
}

// MatchSeriesByCleanTitle resolves cleanParsed to a single series, preferring canonical titles
// and rejecting ambiguous alias-only matches.
func MatchSeriesByCleanTitle(seriesList []domain.Series, cleanParsed string) *domain.Series {
	matches := MatchSeriesCandidatesByCleanTitle(seriesList, cleanParsed)
	if len(matches) != 1 {
		return nil
	}
	cp := matches[0]
	return &cp
}

// NumberingPreference controls whether scene or canonical numbering takes precedence
// when resolving parsed episode numbers against a series with UseSceneNumbering enabled.
type NumberingPreference int

const (
	// PreferSceneNumbering resolves scene mappings first and falls back to canonical numbering.
	PreferSceneNumbering NumberingPreference = iota
	// PreferCanonicalNumbering resolves canonical numbering first and falls back to scene mappings.
	PreferCanonicalNumbering
)

// MatchParsedEpisodes resolves parsed episode numbers against a series' episodes.
// When UseSceneNumbering is enabled, each parsed season or episode number resolves against
// scene mappings first and falls back to canonical numbering only when that number has no scene match.
func MatchParsedEpisodes(ser domain.Series, episodes []domain.Episode, parsed *domain.ParsedEpisodeInfo, seasonNumbers []int) []domain.Episode {
	return MatchParsedEpisodesWithPreference(ser, episodes, parsed, seasonNumbers, PreferSceneNumbering)
}

// MatchParsedEpisodesWithPreference resolves parsed episode numbers against a series' episodes
// using the requested scene/canonical precedence.
func MatchParsedEpisodesWithPreference(
	ser domain.Series,
	episodes []domain.Episode,
	parsed *domain.ParsedEpisodeInfo,
	seasonNumbers []int,
	pref NumberingPreference,
) []domain.Episode {
	if parsed == nil || len(episodes) == 0 {
		return nil
	}

	var matched []domain.Episode
	seen := make(map[int64]struct{})
	add := func(ep domain.Episode) {
		if _, ok := seen[ep.ID]; ok {
			return
		}
		seen[ep.ID] = struct{}{}
		matched = append(matched, ep)
	}

	if parsed.FullSeason {
		targetSeasons := seasonNumbers
		if len(targetSeasons) == 0 {
			targetSeasons = []int{parsed.SeasonNumber}
		}
		wanted := make(map[int]struct{}, len(targetSeasons))
		for _, sn := range targetSeasons {
			wanted[sn] = struct{}{}
		}
		if !ser.UseSceneNumbering {
			bySeason := make(map[int][]int, len(wanted))
			for i, ep := range episodes {
				if _, ok := wanted[ep.SeasonNumber]; ok {
					bySeason[ep.SeasonNumber] = append(bySeason[ep.SeasonNumber], i)
				}
			}
			for _, sn := range targetSeasons {
				for _, i := range bySeason[sn] {
					add(episodes[i])
				}
			}
			return matched
		}

		type seasonEpKey struct {
			season  int
			episode int
		}
		sceneBySeason := make(map[int][]int, len(wanted))
		sceneClaimed := make(map[seasonEpKey]struct{})
		canonicalBySeason := make(map[int][]int, len(wanted))
		canonicalClaimed := make(map[seasonEpKey]struct{})

		for i, ep := range episodes {
			if ep.SceneSeasonNumber != nil && ep.SceneEpisodeNumber != nil {
				if _, ok := wanted[*ep.SceneSeasonNumber]; ok {
					sceneBySeason[*ep.SceneSeasonNumber] = append(sceneBySeason[*ep.SceneSeasonNumber], i)
					sceneClaimed[seasonEpKey{*ep.SceneSeasonNumber, *ep.SceneEpisodeNumber}] = struct{}{}
				}
			}
			if _, ok := wanted[ep.SeasonNumber]; ok {
				canonicalBySeason[ep.SeasonNumber] = append(canonicalBySeason[ep.SeasonNumber], i)
				canonicalClaimed[seasonEpKey{ep.SeasonNumber, ep.EpisodeNumber}] = struct{}{}
			}
		}

		for _, sn := range targetSeasons {
			if pref == PreferCanonicalNumbering {
				for _, i := range canonicalBySeason[sn] {
					add(episodes[i])
				}
				for _, i := range sceneBySeason[sn] {
					ep := episodes[i]
					if _, taken := canonicalClaimed[seasonEpKey{sn, *ep.SceneEpisodeNumber}]; taken {
						continue
					}
					add(ep)
				}
				continue
			}

			for _, i := range sceneBySeason[sn] {
				add(episodes[i])
			}
			for _, i := range canonicalBySeason[sn] {
				ep := episodes[i]
				if _, taken := sceneClaimed[seasonEpKey{sn, ep.EpisodeNumber}]; taken {
					continue
				}
				add(ep)
			}
		}
		return matched
	}

	if (ser.SeriesType == domain.SeriesTypeDaily || parsed.IsDaily) && strings.TrimSpace(parsed.AirDate) != "" {
		targetDate := strings.TrimSpace(parsed.AirDate)
		for _, ep := range episodes {
			if strings.TrimSpace(ep.AirDate) == targetDate {
				add(ep)
			}
		}
		if len(matched) > 0 {
			return matched
		}
	}

	if (ser.SeriesType == domain.SeriesTypeAnime || (parsed.IsAbsoluteNumbering && len(parsed.EpisodeNumbers) == 0)) && len(parsed.AbsoluteEpisodeNumbers) > 0 {
		matchIndexedNumbers(
			episodes,
			parsed.AbsoluteEpisodeNumbers,
			ser.UseSceneNumbering,
			pref,
			add,
			func(ep domain.Episode) (int, bool) {
				if ep.SceneAbsoluteEpisodeNumber == nil {
					return 0, false
				}
				return *ep.SceneAbsoluteEpisodeNumber, true
			},
			func(ep domain.Episode) (int, bool) {
				if ep.AbsoluteEpisodeNumber == nil {
					return 0, false
				}
				return *ep.AbsoluteEpisodeNumber, true
			},
		)
		if len(matched) > 0 {
			return matched
		}
	}

	if len(parsed.EpisodeNumbers) > 0 {
		matchIndexedNumbers(
			episodes,
			parsed.EpisodeNumbers,
			ser.UseSceneNumbering,
			pref,
			add,
			func(ep domain.Episode) (int, bool) {
				if ep.SceneSeasonNumber == nil || ep.SceneEpisodeNumber == nil || *ep.SceneSeasonNumber != parsed.SeasonNumber {
					return 0, false
				}
				return *ep.SceneEpisodeNumber, true
			},
			func(ep domain.Episode) (int, bool) {
				if ep.SeasonNumber != parsed.SeasonNumber {
					return 0, false
				}
				return ep.EpisodeNumber, true
			},
		)
	}

	return matched
}

func matchIndexedNumbers(
	episodes []domain.Episode,
	nums []int,
	useScene bool,
	pref NumberingPreference,
	add func(domain.Episode),
	sceneKey func(domain.Episode) (int, bool),
	canonicalKey func(domain.Episode) (int, bool),
) {
	if len(nums) == 0 || len(episodes) == 0 {
		return
	}
	if len(nums) == 1 {
		target := nums[0]
		var primary, fallback []int
		for i, ep := range episodes {
			sceneMatch := false
			if useScene {
				if k, ok := sceneKey(ep); ok && k == target {
					sceneMatch = true
				}
			}
			canonMatch := false
			if k, ok := canonicalKey(ep); ok && k == target {
				canonMatch = true
			}
			if pref == PreferCanonicalNumbering {
				if canonMatch {
					primary = append(primary, i)
				} else if sceneMatch {
					fallback = append(fallback, i)
				}
			} else {
				if sceneMatch {
					primary = append(primary, i)
				} else if canonMatch {
					fallback = append(fallback, i)
				}
			}
		}
		chosen := primary
		if len(chosen) == 0 {
			chosen = fallback
		}
		for _, i := range chosen {
			add(episodes[i])
		}
		return
	}

	wanted := make(map[int]struct{}, len(nums))
	for _, n := range nums {
		wanted[n] = struct{}{}
	}
	var byScene map[int][]int
	if useScene {
		byScene = make(map[int][]int, len(wanted))
	}
	byCanonical := make(map[int][]int, len(wanted))
	for i, ep := range episodes {
		if useScene {
			if k, ok := sceneKey(ep); ok {
				if _, want := wanted[k]; want {
					byScene[k] = append(byScene[k], i)
				}
			}
		}
		if k, ok := canonicalKey(ep); ok {
			if _, want := wanted[k]; want {
				byCanonical[k] = append(byCanonical[k], i)
			}
		}
	}
	for _, n := range nums {
		primary, fallback := byScene[n], byCanonical[n]
		if pref == PreferCanonicalNumbering {
			primary, fallback = byCanonical[n], byScene[n]
		}
		chosen := primary
		if len(chosen) == 0 {
			chosen = fallback
		}
		for _, i := range chosen {
			add(episodes[i])
		}
	}
}
