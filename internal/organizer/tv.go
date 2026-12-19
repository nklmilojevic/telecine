package organizer

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
)

// MaxFilePathBytes is the byte limit a built file path's string is kept
// within. Linux's PATH_MAX of 4096 counts the terminating NUL, so the
// longest path a call accepts is one byte shorter.
const MaxFilePathBytes = 4095

var (
	sonarrTitleRegex = mustCompile(
		`(?<escaped>\{\{|\}\})|\{(?<prefix>[- ._\[(]*)(?<token>(?:[a-z0-9]+)(?:(?<separator>[- ._]+)(?:[a-z0-9]+))?)(?::(?<customFormat>[ ,a-z0-9+-]+(?<![- ])))?(?<suffix>[- ._)\]]*)\}`,
		regexp2.IgnoreCase,
	)
	episodeTokenRegex        = mustCompile(`(?<episode>\{episode(?:\:0+)?})`, regexp2.IgnoreCase)
	seasonTokenRegex         = mustCompile(`(?<season>\{season(?:\:0+)?})`, regexp2.IgnoreCase)
	absoluteEpisodeRegex     = mustCompile(`(?<absolute>\{absolute(?:\:0+)?})`, regexp2.IgnoreCase)
	seasonEpisodePatternRe   = mustCompile(`(?<separator>(?<=})[- ._]+?)?(?<seasonEpisode>s?{season(?:\:0+)?}(?<episodeSeparator>[- ._]?[ex])(?<episode>{episode(?:\:0+)?}))(?<separator>[- ._]+?(?={))?`, regexp2.IgnoreCase)
	absoluteEpisodePatternRe = mustCompile(`(?<separator>(?<=})[- ._]+?)?(?<absolute>{absolute(?:\:0+)?})(?<separator>[- ._]+?(?={))?`, regexp2.IgnoreCase)
	airDateTokenRegex        = mustCompile(`\{Air(\s|\W|_)Date\}`, regexp2.IgnoreCase)
	multiPartCleanupRegex    = mustCompile(`(?:\:?\s?(?:\(\d+\)|(Part|Pt\.?)\s?\d+))$`, regexp2.IgnoreCase)
)

var sonarrMinMediaInfoSchemaRevisions = map[string]int{
	"mediainfovideodynamicrange":     5,
	"mediainfovideodynamicrangetype": 11,
}

type tvTokenHandler func(tokenMatch) (string, bool)

// TVOptions configures optional dependencies for TVBuilder while keeping it pure.
type TVOptions struct {
	// QualityDefinitions overrides default quality titles keyed by Quality.ID.
	QualityDefinitions map[int]domain.QualityDefinition

	// SeasonTitles maps SeasonNumber to a localized/named season title for {Season Title} tokens.
	SeasonTitles map[int]string

	// ReleaseHash supplies an optional release hash for {Release Hash} tokens.
	ReleaseHash string

	// MediaInfoUpdater is called when a format references a MediaInfo token whose minimum
	// schema revision exceeds episodeFile.MediaInfo.SchemaRevision and series.Path is non-empty.
	MediaInfoUpdater func(episodeFile *domain.EpisodeFile, series domain.Series)

	// CustomFormatCalculator computes custom formats when customFormats is nil.
	CustomFormatCalculator func(episodeFile domain.EpisodeFile, series domain.Series) []domain.CustomFormat

	// MaxFileNameBytes overrides the per-component UTF-8 byte limit (defaults to 255 when <= 0).
	MaxFileNameBytes int

	// MaxFilePathBytes overrides the total path UTF-8 byte limit (defaults to the
	// package's MaxFilePathBytes when <= 0).
	MaxFilePathBytes int
}

// TVBuilder renders Sonarr-compatible episode file names, file paths, and series/season folder names.
type TVBuilder struct {
	config           domain.TVNamingConfig
	qualityDefs      map[int]domain.QualityDefinition
	seasonTitles     map[int]string
	releaseHash      string
	mediaInfoUpdater func(episodeFile *domain.EpisodeFile, series domain.Series)
	customFormatCalc func(episodeFile domain.EpisodeFile, series domain.Series) []domain.CustomFormat
	maxFileNameBytes int
	maxFilePathBytes int
}

// NewTVBuilder constructs a TVBuilder with the provided TVNamingConfig and optional dependencies.
func NewTVBuilder(config domain.TVNamingConfig, opts ...TVOptions) *TVBuilder {
	defs := make(map[int]domain.QualityDefinition)
	for _, qd := range domain.DefaultQualityDefinitions() {
		defs[qd.Quality.ID] = qd
	}

	b := &TVBuilder{
		config:           config,
		qualityDefs:      defs,
		maxFileNameBytes: MaxFileNameBytes,
		maxFilePathBytes: MaxFilePathBytes,
	}

	if len(opts) > 0 {
		opt := opts[0]
		for id, qd := range opt.QualityDefinitions {
			b.qualityDefs[id] = qd
		}
		if len(opt.SeasonTitles) > 0 {
			b.seasonTitles = opt.SeasonTitles
		}
		b.releaseHash = opt.ReleaseHash
		b.mediaInfoUpdater = opt.MediaInfoUpdater
		b.customFormatCalc = opt.CustomFormatCalculator
		if opt.MaxFileNameBytes > 0 {
			b.maxFileNameBytes = opt.MaxFileNameBytes
		}
		if opt.MaxFilePathBytes > 0 {
			b.maxFilePathBytes = opt.MaxFilePathBytes
		}
	}

	return b
}

// BuildEpisodeFileName renders the episode file base name (without extension) according to cfg.
func BuildEpisodeFileName(episodes []domain.Episode, series domain.Series, episodeFile domain.EpisodeFile, cfg domain.TVNamingConfig, customFormats []domain.CustomFormat) string {
	return NewTVBuilder(cfg).BuildFileName(episodes, series, episodeFile, "", customFormats)
}

// BuildEpisodeFilePath joins series.Path (and optional season folder) with the built episode filename and extension.
func BuildEpisodeFilePath(episodes []domain.Episode, series domain.Series, episodeFile domain.EpisodeFile, cfg domain.TVNamingConfig, ext string, customFormats []domain.CustomFormat) string {
	return NewTVBuilder(cfg).BuildFilePath(episodes, series, episodeFile, ext, customFormats)
}

// BuildSeriesFolderName renders the relative series folder name from SeriesFolderFormat.
func BuildSeriesFolderName(series domain.Series, cfg domain.TVNamingConfig) string {
	return NewTVBuilder(cfg).GetSeriesFolder(series)
}

// BuildSeasonFolderName renders the relative season folder name from SeasonFolderFormat or SpecialsFolderFormat.
func BuildSeasonFolderName(series domain.Series, seasonNumber int, cfg domain.TVNamingConfig) string {
	return NewTVBuilder(cfg).GetSeasonFolder(series, seasonNumber)
}

// RequiresEpisodeTitle reports whether the applicable episode format references an episode title token.
func RequiresEpisodeTitle(series domain.Series, episodes []domain.Episode, cfg domain.TVNamingConfig) bool {
	return NewTVBuilder(cfg).RequiresEpisodeTitle(series, episodes)
}

// RequiresAbsoluteEpisodeNumber reports whether AnimeEpisodeFormat references an {absolute} token.
func RequiresAbsoluteEpisodeNumber(cfg domain.TVNamingConfig) bool {
	return NewTVBuilder(cfg).RequiresAbsoluteEpisodeNumber()
}

// BuildFileName renders the episode file name (with optional ext) according to TVNamingConfig.
func (b *TVBuilder) BuildFileName(episodes []domain.Episode, series domain.Series, episodeFile domain.EpisodeFile, ext string, customFormats []domain.CustomFormat) string {
	return b.buildFileName(episodes, series, episodeFile, ext, b.maxFilePathBytes, customFormats)
}

func (b *TVBuilder) buildFileName(episodes []domain.Episode, series domain.Series, episodeFile domain.EpisodeFile, ext string, maxPath int, customFormats []domain.CustomFormat) string {
	if maxPath <= len(ext) {
		return ""
	}

	if !b.config.RenameEpisodes {
		orig := b.getOriginalTitle(episodeFile, true)
		limit := min(b.maxFileNameBytes, maxPath) - len(ext)
		if limit <= 0 || len(orig) > limit {
			return ""
		}
		if isUnsafeOrEmptySegment(orig) {
			return ""
		}
		return orig + ext
	}

	if len(episodes) == 0 {
		return ""
	}

	sortedEpisodes := make([]domain.Episode, len(episodes))
	copy(sortedEpisodes, episodes)
	sort.SliceStable(sortedEpisodes, func(i, j int) bool {
		if sortedEpisodes[i].SeasonNumber != sortedEpisodes[j].SeasonNumber {
			return sortedEpisodes[i].SeasonNumber < sortedEpisodes[j].SeasonNumber
		}
		return sortedEpisodes[i].EpisodeNumber < sortedEpisodes[j].EpisodeNumber
	})

	pattern := b.config.StandardEpisodeFormat
	if series.SeriesType == domain.SeriesTypeDaily && sortedEpisodes[0].SeasonNumber > 0 {
		pattern = b.config.DailyEpisodeFormat
	}
	if series.SeriesType == domain.SeriesTypeAnime && (allHaveAbsoluteNumbers(sortedEpisodes) || !b.RequiresAbsoluteEpisodeNumber()) {
		pattern = b.config.AnimeEpisodeFormat
	}
	if strings.TrimSpace(pattern) == "" {
		return ""
	}

	splitPatterns := splitPathSegments(pattern)
	if len(splitPatterns) == 0 {
		return ""
	}

	resolvedCFs := customFormats
	if resolvedCFs == nil && b.customFormatCalc != nil {
		resolvedCFs = b.customFormatCalc(episodeFile, series)
		if resolvedCFs == nil {
			resolvedCFs = []domain.CustomFormat{}
		}
	}

	// Determine which pattern segments actually survive before assigning extension
	// and per-segment path budgets, so dropped trailing tokens don't skip ext reservation.
	retainedPatterns := make([]string, 0, len(splitPatterns))
	for _, seg := range splitPatterns {
		b.updateMediaInfoIfNeeded(seg, &episodeFile, series)
		probe := b.renderSegmentOnce(seg, series, sortedEpisodes, episodeFile, resolvedCFs, b.maxFileNameBytes)
		if isUnsafeOrEmptySegment(probe) {
			continue
		}
		retainedPatterns = append(retainedPatterns, seg)
	}
	if len(retainedPatterns) == 0 {
		return ""
	}

	totalSegBudget := maxPath - (len(retainedPatterns) - 1) - len(ext)
	if totalSegBudget <= 0 {
		return ""
	}

	maxCompLens := make([]int, len(retainedPatterns))
	minCompLens := make([]int, len(retainedPatterns))
	totalMinLen := 0
	for i, seg := range retainedPatterns {
		maxComp := b.maxFileNameBytes
		if i == len(retainedPatterns)-1 {
			maxComp -= len(ext)
		}
		if maxComp <= 0 {
			return ""
		}
		maxCompLens[i] = maxComp

		minLen, ok := b.minSegmentLength(seg, series, sortedEpisodes, episodeFile, resolvedCFs, maxComp)
		if !ok {
			return ""
		}
		minCompLens[i] = minLen
		totalMinLen += minLen
	}
	if totalMinLen > totalSegBudget {
		return ""
	}

	requiredAfter := make([]int, len(retainedPatterns))
	for i := len(retainedPatterns) - 2; i >= 0; i-- {
		requiredAfter[i] = requiredAfter[i+1] + minCompLens[i+1]
	}

	remainingSegBudget := totalSegBudget
	components := make([]string, 0, len(retainedPatterns))
	for i, seg := range retainedPatterns {
		segBudget := min(maxCompLens[i], remainingSegBudget-requiredAfter[i])
		if segBudget <= 0 {
			return ""
		}

		component := b.renderTVSegment(seg, series, sortedEpisodes, episodeFile, resolvedCFs, segBudget)
		if isUnsafeOrEmptySegment(component) {
			return ""
		}

		components = append(components, component)
		remainingSegBudget -= len(component)
	}

	joined := strings.Join(components, string(filepath.Separator))
	if joined == "" {
		return ""
	}
	return joined + ext
}

func (b *TVBuilder) minSegmentLength(
	seg string,
	series domain.Series,
	sortedEpisodes []domain.Episode,
	episodeFile domain.EpisodeFile,
	customFormats []domain.CustomFormat,
	maxCompLen int,
) (int, bool) {
	if maxCompLen <= 0 {
		return 0, false
	}

	full := b.renderSegmentOnce(seg, series, sortedEpisodes, episodeFile, customFormats, maxCompLen)

	// Measure the non-shrinkable core (empty series titles and 0 episode title budget).
	cand0 := b.renderSegmentWithTitleBytes(seg, series, sortedEpisodes, episodeFile, customFormats, 0, 0)
	if !isUnsafeOrEmptySegment(cand0) {
		minLen := len(cand0)
		if !isUnsafeOrEmptySegment(full) && len(full) < minLen {
			minLen = len(full)
		}
		if minLen > maxCompLen {
			return 0, false
		}
		return minLen, true
	}

	// Segment consists solely of shrinkable title text; find the smallest valid rendering.
	if series.Title != "" || series.OriginalTitle != "" {
		maxTitleBytes := max(len(series.Title), len(series.OriginalTitle))
		lo, hi := 1, maxTitleBytes
		bestLen := 0
		found := false
		for lo <= hi {
			mid := lo + (hi-lo)/2
			cand := b.renderSegmentWithTitleBytes(seg, series, sortedEpisodes, episodeFile, customFormats, mid, 0)
			if !isUnsafeOrEmptySegment(cand) {
				bestLen = len(cand)
				found = true
				hi = mid - 1
			} else {
				lo = mid + 1
			}
		}
		if found && bestLen <= maxCompLen {
			return bestLen, true
		}
	}

	if !isUnsafeOrEmptySegment(full) {
		lo, hi := 1, maxCompLen
		bestBudget := 0
		found := false
		for lo <= hi {
			mid := lo + (hi-lo)/2
			cand := b.renderSegmentWithTitleBytes(seg, series, sortedEpisodes, episodeFile, customFormats, 0, mid)
			if !isUnsafeOrEmptySegment(cand) && len(cand) <= mid {
				bestBudget = mid
				found = true
				hi = mid - 1
			} else {
				lo = mid + 1
			}
		}
		if found && bestBudget <= maxCompLen {
			return bestBudget, true
		}
		if len(full) <= maxCompLen {
			return maxCompLen, true
		}
	}

	return 0, false
}

func (b *TVBuilder) renderTVSegment(
	seg string,
	series domain.Series,
	sortedEpisodes []domain.Episode,
	episodeFile domain.EpisodeFile,
	customFormats []domain.CustomFormat,
	maxSegLen int,
) string {
	if maxSegLen <= 0 {
		return ""
	}
	component := b.renderSegmentOnce(seg, series, sortedEpisodes, episodeFile, customFormats, maxSegLen)
	if len(component) <= maxSegLen {
		return component
	}
	if series.Title != "" || series.OriginalTitle != "" {
		maxLen := max(len(series.Title), len(series.OriginalTitle))
		lo, hi := 0, maxLen-1
		best := ""
		found := false
		for lo <= hi {
			mid := lo + (hi-lo)/2
			cand := b.renderSegmentWithTitleBytes(seg, series, sortedEpisodes, episodeFile, customFormats, mid, maxSegLen)
			if len(cand) <= maxSegLen {
				best = cand
				found = true
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		if found && !isUnsafeOrEmptySegment(best) {
			return best
		}
	}
	return ""
}

func (b *TVBuilder) renderSegmentWithTitleBytes(
	seg string,
	series domain.Series,
	sortedEpisodes []domain.Episode,
	episodeFile domain.EpisodeFile,
	customFormats []domain.CustomFormat,
	titleBytes int,
	maxSegLen int,
) string {
	shortSeries := series
	shortSeries.Title = truncateSeriesTitle(series.Title, titleBytes)
	shortSeries.OriginalTitle = truncateSeriesTitle(series.OriginalTitle, titleBytes)
	cand := b.renderSegmentOnce(seg, shortSeries, sortedEpisodes, episodeFile, customFormats, maxSegLen)
	if (series.Title != "" && shortSeries.Title == "") || (series.OriginalTitle != "" && shortSeries.OriginalTitle == "") {
		cand = strings.TrimLeft(cand, " -._")
	}
	return cand
}

func (b *TVBuilder) renderSegmentOnce(
	seg string,
	series domain.Series,
	sortedEpisodes []domain.Episode,
	episodeFile domain.EpisodeFile,
	customFormats []domain.CustomFormat,
	maxSegLen int,
) string {
	handlers := make(map[string]tvTokenHandler)
	hasEpisodeID := patternHasEpisodeIdentifier(seg)

	seg = addSeasonEpisodeNumberingTokens(seg, handlers, sortedEpisodes, b.config.MultiEpisodeStyle)
	seg = addAbsoluteNumberingTokens(seg, handlers, series, sortedEpisodes, b.config.MultiEpisodeStyle)
	seg = strings.ReplaceAll(seg, "...", "{{ellipsis}}")

	b.addSeriesTokens(handlers, series, series.Title)
	b.addIDTokens(handlers, series)
	b.addEpisodeTokens(handlers, sortedEpisodes)
	addEpisodeTitlePlaceholderTokens(handlers)
	b.addEpisodeFileTokens(handlers, episodeFile, !hasEpisodeID || episodeFile.ID == 0)
	b.addQualityTokens(handlers, series, episodeFile)
	b.addMediaInfoTokens(handlers, episodeFile)
	b.addCustomFormatTokens(handlers, series, episodeFile, customFormats)

	component := strings.TrimSpace(b.replaceTokens(seg, handlers, true))
	maxEpTitleLen := maxSegLen - b.getLengthWithoutEpisodeTitle(component)

	addEpisodeTitleTokens(handlers, sortedEpisodes, maxEpTitleLen)
	component = strings.TrimSpace(b.replaceTokens(component, handlers, false))

	component = collapseSeparators(component)
	component = regexReplaceAll(trimSeparatorsRegex, component, "")
	component = strings.ReplaceAll(component, "{ellipsis}", "...")
	component = ReplaceReservedDeviceNames(component)
	return component
}

func truncateSeriesTitle(title string, maxBytes int) string {
	if maxBytes <= 0 || title == "" {
		return ""
	}
	if len(title) <= maxBytes {
		return title
	}
	return strings.TrimRight(truncateUTF8Bytes(title, maxBytes), " .")
}

// BuildFilePath builds the full target path for an episode file including season folder and extension.
func (b *TVBuilder) BuildFilePath(episodes []domain.Episode, series domain.Series, episodeFile domain.EpisodeFile, ext string, customFormats []domain.CustomFormat) string {
	if len(episodes) == 0 {
		return ""
	}
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}

	sortedEpisodes := make([]domain.Episode, len(episodes))
	copy(sortedEpisodes, episodes)
	sort.SliceStable(sortedEpisodes, func(i, j int) bool {
		if sortedEpisodes[i].SeasonNumber != sortedEpisodes[j].SeasonNumber {
			return sortedEpisodes[i].SeasonNumber < sortedEpisodes[j].SeasonNumber
		}
		return sortedEpisodes[i].EpisodeNumber < sortedEpisodes[j].EpisodeNumber
	})

	seasonPath := b.BuildSeasonPath(series, sortedEpisodes[0].SeasonNumber)
	remainingPathLength := b.maxFilePathBytes
	if seasonPath != "" {
		remainingPathLength -= len(seasonPath) + 1
	}
	fileName := b.buildFileName(sortedEpisodes, series, episodeFile, ext, remainingPathLength, customFormats)
	if fileName == "" {
		return ""
	}

	return filepath.Join(seasonPath, fileName)
}

// BuildSeasonPath joins series.Path with the season folder when series.SeasonFolder is true.
func (b *TVBuilder) BuildSeasonPath(series domain.Series, seasonNumber int) string {
	path := series.Path
	if series.SeasonFolder {
		seasonFolder := b.GetSeasonFolder(series, seasonNumber)
		if seasonFolder != "" {
			segs := splitPathSegments(seasonFolder)
			cleaned := make([]string, 0, len(segs))
			for _, seg := range segs {
				seg = CleanTVFileNameWithConfig(seg, b.config)
				seg = truncateComponentBytes(seg, b.maxFileNameBytes)
				if isUnsafeOrEmptySegment(seg) {
					continue
				}
				cleaned = append(cleaned, seg)
			}
			if len(cleaned) > 0 {
				path = filepath.Join(append([]string{path}, cleaned...)...)
			}
		}
	}
	return path
}

// GetSeriesFolder renders the series folder name from SeriesFolderFormat.
func (b *TVBuilder) GetSeriesFolder(series domain.Series) string {
	if strings.TrimSpace(b.config.SeriesFolderFormat) == "" {
		return ""
	}

	handlers := make(map[string]tvTokenHandler)
	b.addSeriesTokens(handlers, series, series.Title)
	b.addIDTokens(handlers, series)

	splitPatterns := splitPathSegments(b.config.SeriesFolderFormat)
	components := make([]string, 0, len(splitPatterns))
	for _, seg := range splitPatterns {
		component := b.replaceTokens(seg, handlers, false)
		component = CleanFolderName(component)
		component = strings.ReplaceAll(component, "{ellipsis}", "...")
		component = ReplaceReservedDeviceNames(component)
		component = truncateComponentBytes(component, b.maxFileNameBytes)
		if isUnsafeOrEmptySegment(component) {
			continue
		}
		components = append(components, component)
	}

	if len(components) == 0 {
		return ""
	}
	return filepath.Join(components...)
}

// GetSeasonFolder renders the season folder name from SeasonFolderFormat or SpecialsFolderFormat.
func (b *TVBuilder) GetSeasonFolder(series domain.Series, seasonNumber int) string {
	format := b.config.SeasonFolderFormat
	if seasonNumber == 0 {
		format = b.config.SpecialsFolderFormat
	}
	if strings.TrimSpace(format) == "" {
		return ""
	}

	seasonTitle := ""
	if b.seasonTitles != nil {
		seasonTitle = b.seasonTitles[seasonNumber]
	}

	handlers := make(map[string]tvTokenHandler)
	b.addSeriesTokens(handlers, series, series.Title)
	b.addIDTokens(handlers, series)
	addSeasonNumberToken(handlers, seasonNumber)
	addSeasonTitleToken(handlers, seasonTitle)

	splitPatterns := splitPathSegments(format)
	components := make([]string, 0, len(splitPatterns))
	for _, seg := range splitPatterns {
		component := b.replaceTokens(seg, handlers, false)
		component = strings.Trim(CleanFolderName(component), " .-_")
		component = strings.ReplaceAll(component, "{ellipsis}", "...")
		component = ReplaceReservedDeviceNames(component)
		component = truncateComponentBytes(component, b.maxFileNameBytes)
		if isUnsafeOrEmptySegment(component) {
			continue
		}
		components = append(components, component)
	}

	if len(components) == 0 {
		return ""
	}
	return filepath.Join(components...)
}

// RequiresEpisodeTitle reports whether the applicable format contains an episode title token.
func (b *TVBuilder) RequiresEpisodeTitle(series domain.Series, episodes []domain.Episode) bool {
	if !b.config.RenameEpisodes {
		return false
	}

	pattern := b.config.StandardEpisodeFormat
	if series.SeriesType == domain.SeriesTypeDaily {
		pattern = b.config.DailyEpisodeFormat
	}
	if series.SeriesType == domain.SeriesTypeAnime && allHaveAbsoluteNumbers(episodes) {
		pattern = b.config.AnimeEpisodeFormat
	}

	m, err := sonarrTitleRegex.FindStringMatch(pattern)
	for err == nil && m != nil {
		if m.GroupByName("escaped").Length == 0 {
			tok := simplifyToken(m.GroupByName("token").String())
			if tok == "episodetitle" || tok == "episodecleantitle" {
				return true
			}
		}
		m, err = sonarrTitleRegex.FindNextMatch(m)
	}
	return false
}

// RequiresAbsoluteEpisodeNumber reports whether AnimeEpisodeFormat contains an {absolute} token.
func (b *TVBuilder) RequiresAbsoluteEpisodeNumber() bool {
	m, err := absoluteEpisodeRegex.FindStringMatch(b.config.AnimeEpisodeFormat)
	return err == nil && m != nil
}

func (b *TVBuilder) updateMediaInfoIfNeeded(pattern string, episodeFile *domain.EpisodeFile, series domain.Series) {
	if b.mediaInfoUpdater == nil {
		return
	}
	if needsMediaInfoUpdate(pattern, episodeFile.MediaInfo, series.Path, sonarrMinMediaInfoSchemaRevisions) {
		b.mediaInfoUpdater(episodeFile, series)
	}
}

func (b *TVBuilder) addSeriesTokens(handlers map[string]tvTokenHandler, series domain.Series, title string) {
	setTVHandler(handlers, "seriestitle", func(m tokenMatch) string {
		return truncateToken(title, m.customFormat)
	})
	setTVHandler(handlers, "seriescleantitle", func(m tokenMatch) string {
		return truncateToken(CleanTitle(title), m.customFormat)
	})
	setTVHandler(handlers, "seriestitleyear", func(m tokenMatch) string {
		return truncateToken(TitleYear(title, series.Year), m.customFormat)
	})
	setTVHandler(handlers, "seriescleantitleyear", func(m tokenMatch) string {
		return truncateToken(CleanTitle(TitleYear(title, series.Year)), m.customFormat)
	})
	setTVHandler(handlers, "seriestitlewithoutyear", func(m tokenMatch) string {
		return truncateToken(TitleWithoutYear(title), m.customFormat)
	})
	setTVHandler(handlers, "seriescleantitlewithoutyear", func(m tokenMatch) string {
		return truncateToken(CleanTitle(TitleWithoutYear(title)), m.customFormat)
	})
	setTVHandler(handlers, "seriestitlethe", func(m tokenMatch) string {
		return truncateToken(TitleThe(title), m.customFormat)
	})
	setTVHandler(handlers, "seriescleantitlethe", func(m tokenMatch) string {
		return truncateToken(CleanTitleThe(title), m.customFormat)
	})
	setTVHandler(handlers, "seriestitletheyear", func(m tokenMatch) string {
		return truncateToken(TitleYear(TitleThe(title), series.Year), m.customFormat)
	})
	setTVHandler(handlers, "seriescleantitletheyear", func(m tokenMatch) string {
		return truncateToken(CleanTitleTheYear(title, series.Year), m.customFormat)
	})
	setTVHandler(handlers, "seriestitlethewithoutyear", func(m tokenMatch) string {
		return truncateToken(TitleWithoutYear(TitleThe(title)), m.customFormat)
	})
	setTVHandler(handlers, "seriescleantitlethewithoutyear", func(m tokenMatch) string {
		return truncateToken(CleanTitleThe(TitleWithoutYear(title)), m.customFormat)
	})
	setTVHandler(handlers, "seriestitlefirstcharacter", func(m tokenMatch) string {
		return truncateToken(TitleFirstCharacter(TitleThe(title)), m.customFormat)
	})
	setTVHandler(handlers, "seriesyear", func(m tokenMatch) string {
		return strconv.Itoa(series.Year)
	})
	setTVHandler(handlers, "seriesoriginaltitle", func(m tokenMatch) string {
		return truncateToken(series.OriginalTitle, m.customFormat)
	})
	setTVHandler(handlers, "seriescleanoriginaltitle", func(m tokenMatch) string {
		return truncateToken(CleanTitle(series.OriginalTitle), m.customFormat)
	})
}

func (b *TVBuilder) addIDTokens(handlers map[string]tvTokenHandler, series domain.Series) {
	setTVHandler(handlers, "imdbid", func(m tokenMatch) string {
		return series.IMDbID
	})
	setTVHandler(handlers, "tvdbid", func(m tokenMatch) string {
		return strconv.Itoa(series.TVDBID)
	})
	setTVHandler(handlers, "tvmazeid", func(m tokenMatch) string {
		if series.TVMazeID > 0 {
			return strconv.Itoa(series.TVMazeID)
		}
		return ""
	})
	setTVHandler(handlers, "tmdbid", func(m tokenMatch) string {
		if series.TMDBID > 0 {
			return strconv.Itoa(series.TMDBID)
		}
		return ""
	})
}

func addSeasonNumberToken(handlers map[string]tvTokenHandler, seasonNumber int) {
	setTVHandler(handlers, "season", func(m tokenMatch) string {
		return formatZeroPaddedInt(seasonNumber, m.customFormat)
	})
}

func addSeasonTitleToken(handlers map[string]tvTokenHandler, title string) {
	setTVHandler(handlers, "seasontitle", func(m tokenMatch) string {
		if strings.TrimSpace(title) == "" {
			return ""
		}
		return truncateToken(title, m.customFormat)
	})
	setTVHandler(handlers, "seasoncleantitle", func(m tokenMatch) string {
		if strings.TrimSpace(title) == "" {
			return ""
		}
		return truncateToken(CleanTitle(title), m.customFormat)
	})
}

func (b *TVBuilder) addEpisodeTokens(handlers map[string]tvTokenHandler, episodes []domain.Episode) {
	airDate := episodes[0].AirDate
	setTVHandler(handlers, "airdate", func(m tokenMatch) string {
		if strings.TrimSpace(airDate) != "" {
			return strings.ReplaceAll(airDate, "-", " ")
		}
		return "Unknown"
	})
}

func addEpisodeTitlePlaceholderTokens(handlers map[string]tvTokenHandler) {
	handlers["episodetitle"] = func(m tokenMatch) (string, bool) { return "", false }
	handlers["episodecleantitle"] = func(m tokenMatch) (string, bool) { return "", false }
}

func addEpisodeTitleTokens(handlers map[string]tvTokenHandler, episodes []domain.Episode, maxLength int) {
	setTVHandler(handlers, "episodetitle", func(m tokenMatch) string {
		return formatEpisodeTitle(getEpisodeTitles(episodes), "+", maxLength, m.customFormat)
	})
	setTVHandler(handlers, "episodecleantitle", func(m tokenMatch) string {
		raw := getEpisodeTitles(episodes)
		cleaned := make([]string, len(raw))
		for i, t := range raw {
			cleaned[i] = CleanTitle(t)
		}
		return formatEpisodeTitle(cleaned, "and", maxLength, m.customFormat)
	})
}

func (b *TVBuilder) addEpisodeFileTokens(handlers map[string]tvTokenHandler, episodeFile domain.EpisodeFile, useCurrentFilenameAsFallback bool) {
	setTVHandler(handlers, "originaltitle", func(m tokenMatch) string {
		return b.getOriginalTitle(episodeFile, useCurrentFilenameAsFallback)
	})
	setTVHandler(handlers, "originalfilename", func(m tokenMatch) string {
		return getEpisodeOriginalFileName(episodeFile, useCurrentFilenameAsFallback)
	})
	setTVHandler(handlers, "releasegroup", func(m tokenMatch) string {
		if strings.TrimSpace(episodeFile.ReleaseGroup) == "" {
			return m.defaultValue("Sonarr")
		}
		return truncateToken(episodeFile.ReleaseGroup, m.customFormat)
	})
	setTVHandler(handlers, "releasehash", func(m tokenMatch) string {
		return b.releaseHash
	})
}

func (b *TVBuilder) addQualityTokens(handlers map[string]tvTokenHandler, series domain.Series, episodeFile domain.EpisodeFile) {
	if episodeFile.Quality.Quality.ID == 0 && episodeFile.Quality.Quality.Name == "" {
		setTVHandler(handlers, "qualityfull", func(m tokenMatch) string { return "" })
		setTVHandler(handlers, "qualitytitle", func(m tokenMatch) string { return "" })
		setTVHandler(handlers, "qualityproper", func(m tokenMatch) string { return "" })
		setTVHandler(handlers, "qualityreal", func(m tokenMatch) string { return "" })
		return
	}

	qualityTitle := episodeFile.Quality.Quality.Name
	if qd, ok := b.qualityDefs[episodeFile.Quality.Quality.ID]; ok && qd.Title != "" {
		qualityTitle = qd.Title
	}

	qualityProper := ""
	if episodeFile.Quality.Revision.Version > 1 {
		if series.SeriesType == domain.SeriesTypeAnime {
			qualityProper = "v" + strconv.Itoa(episodeFile.Quality.Revision.Version)
		} else {
			qualityProper = "Proper"
		}
	}

	qualityReal := ""
	if episodeFile.Quality.Revision.Real > 0 {
		qualityReal = "REAL"
	}

	setTVHandler(handlers, "qualityfull", func(m tokenMatch) string {
		return fmt.Sprintf("%s %s %s", qualityTitle, qualityProper, qualityReal)
	})
	setTVHandler(handlers, "qualitytitle", func(m tokenMatch) string { return qualityTitle })
	setTVHandler(handlers, "qualityproper", func(m tokenMatch) string { return qualityProper })
	setTVHandler(handlers, "qualityreal", func(m tokenMatch) string { return qualityReal })
}

func (b *TVBuilder) addMediaInfoTokens(handlers map[string]tvTokenHandler, episodeFile domain.EpisodeFile) {
	addCommonMediaInfoTokens(episodeFile.MediaInfo, getEpisodeSceneOrFileName(episodeFile), func(key string, fn tokenHandler) {
		setTVHandler(handlers, key, fn)
	})
}

func (b *TVBuilder) addCustomFormatTokens(handlers map[string]tvTokenHandler, series domain.Series, episodeFile domain.EpisodeFile, customFormats []domain.CustomFormat) {
	if customFormats == nil && b.customFormatCalc != nil {
		customFormats = b.customFormatCalc(episodeFile, series)
	}
	setTVHandler(handlers, "customformats", func(m tokenMatch) string {
		return formatCustomFormatsToken(customFormats, m.customFormat)
	})
	setTVHandler(handlers, "customformat", func(m tokenMatch) string {
		if strings.TrimSpace(m.customFormat) == "" {
			return ""
		}
		for _, cf := range customFormats {
			if cf.IncludeCustomFormatWhenRenaming && cf.Name == m.customFormat {
				return cf.Name
			}
		}
		return ""
	})
}

func (b *TVBuilder) getLengthWithoutEpisodeTitle(pattern string) int {
	handlers := make(map[string]tvTokenHandler)
	setTVHandler(handlers, "episodetitle", func(m tokenMatch) string { return "" })
	setTVHandler(handlers, "episodecleantitle", func(m tokenMatch) string { return "" })
	setTVHandler(handlers, "ellipsis", func(m tokenMatch) string { return "..." })

	result := b.replaceTokens(pattern, handlers, false)
	return len(result)
}

func (b *TVBuilder) replaceTokens(pattern string, handlers map[string]tvTokenHandler, escape bool) string {
	return regexReplaceEval(sonarrTitleRegex, pattern, func(m regexp2.Match) string {
		if m.GroupByName("escaped").Length > 0 {
			if escape {
				return m.String()
			}
			switch m.String() {
			case "{{":
				return "{"
			case "}}":
				return "}"
			}
		}

		tm := tokenMatch{
			prefix:       m.GroupByName("prefix").String(),
			separator:    m.GroupByName("separator").String(),
			suffix:       m.GroupByName("suffix").String(),
			token:        m.GroupByName("token").String(),
			customFormat: m.GroupByName("customFormat").String(),
		}
		if strings.TrimSpace(tm.customFormat) == "" {
			tm.customFormat = ""
		}

		key := simplifyToken(tm.token)
		handler, ok := handlers[key]
		if !ok {
			return ""
		}

		replacement, present := handler(tm)
		if !present {
			return m.String()
		}

		replacement = strings.TrimSpace(replacement)

		if allLettersLower(tm.token) {
			replacement = strings.ToLower(replacement)
		} else if allLettersUpper(tm.token) {
			replacement = strings.ToUpper(replacement)
		}

		if strings.TrimSpace(tm.separator) != "" {
			replacement = strings.ReplaceAll(replacement, " ", tm.separator)
		}

		replacement = CleanTVFileNameWithConfig(replacement, b.config)
		if strings.TrimSpace(replacement) != "" {
			replacement = tm.prefix + replacement + tm.suffix
		}

		if escape {
			replacement = strings.ReplaceAll(replacement, "{", "{{")
			replacement = strings.ReplaceAll(replacement, "}", "}}")
		}

		return replacement
	})
}

func (b *TVBuilder) getOriginalTitle(episodeFile domain.EpisodeFile, useCurrentFilenameAsFallback bool) string {
	if strings.TrimSpace(episodeFile.SceneName) == "" {
		return CleanTVFileNameWithConfig(getEpisodeOriginalFileName(episodeFile, useCurrentFilenameAsFallback), b.config)
	}
	return CleanTVFileNameWithConfig(episodeFile.SceneName, b.config)
}

func getEpisodeOriginalFileName(episodeFile domain.EpisodeFile, useCurrentFilenameAsFallback bool) string {
	if !useCurrentFilenameAsFallback {
		return ""
	}
	if strings.TrimSpace(episodeFile.RelativePath) == "" {
		return fileNameWithoutExtension(episodeFile.Path)
	}
	return fileNameWithoutExtension(episodeFile.RelativePath)
}

func getEpisodeSceneOrFileName(episodeFile domain.EpisodeFile) string {
	if strings.TrimSpace(episodeFile.SceneName) != "" {
		return episodeFile.SceneName
	}
	if strings.TrimSpace(episodeFile.RelativePath) != "" {
		return fileNameWithoutExtension(episodeFile.RelativePath)
	}
	if strings.TrimSpace(episodeFile.Path) != "" {
		return fileNameWithoutExtension(episodeFile.Path)
	}
	return ""
}

type episodeFormatMatch struct {
	separator            string
	episodePattern       string
	episodeSeparator     string
	seasonEpisodePattern string
}

type absoluteEpisodeFormatMatch struct {
	separator              string
	absoluteEpisodePattern string
}

func addSeasonEpisodeNumberingTokens(pattern string, handlers map[string]tvTokenHandler, episodes []domain.Episode, style domain.MultiEpisodeStyle) string {
	formats := getEpisodeFormats(pattern)
	index := 1
	for _, ef := range formats {
		var formatPattern string
		var rendered string

		switch style {
		case domain.MultiEpisodeStyleDuplicate:
			formatPattern = ef.separator + ef.seasonEpisodePattern
			rendered = formatNumberTokens(ef.seasonEpisodePattern, formatPattern, episodes)
		case domain.MultiEpisodeStyleRepeat:
			formatPattern = ef.episodeSeparator + ef.episodePattern
			rendered = formatNumberTokens(ef.seasonEpisodePattern, formatPattern, episodes)
		case domain.MultiEpisodeStyleScene:
			formatPattern = "-" + ef.episodeSeparator + ef.episodePattern
			rendered = formatNumberTokens(ef.seasonEpisodePattern, formatPattern, episodes)
		case domain.MultiEpisodeStyleRange:
			formatPattern = "-" + ef.episodePattern
			rendered = formatRangeNumberTokens(ef.seasonEpisodePattern, formatPattern, episodes)
		case domain.MultiEpisodeStylePrefixedRange:
			formatPattern = "-" + ef.episodeSeparator + ef.episodePattern
			rendered = formatRangeNumberTokens(ef.seasonEpisodePattern, formatPattern, episodes)
		default: // MultiEpisodeStyleExtend
			formatPattern = "-" + ef.episodePattern
			rendered = formatNumberTokens(ef.seasonEpisodePattern, formatPattern, episodes)
		}

		tok := fmt.Sprintf("{Season Episode%d}", index)
		index++
		pattern = strings.ReplaceAll(pattern, ef.seasonEpisodePattern, tok)
		key := simplifyToken(tok)
		val := rendered
		setTVHandler(handlers, key, func(m tokenMatch) string { return val })
	}

	addSeasonNumberToken(handlers, episodes[0].SeasonNumber)
	if len(episodes) > 1 {
		firstEp := episodes[0].EpisodeNumber
		lastEp := episodes[len(episodes)-1].EpisodeNumber
		setTVHandler(handlers, "episode", func(m tokenMatch) string {
			return formatZeroPaddedInt(firstEp, m.customFormat) + "-" + formatZeroPaddedInt(lastEp, m.customFormat)
		})
	} else {
		firstEp := episodes[0].EpisodeNumber
		setTVHandler(handlers, "episode", func(m tokenMatch) string {
			return formatZeroPaddedInt(firstEp, m.customFormat)
		})
	}

	return pattern
}

func addAbsoluteNumberingTokens(pattern string, handlers map[string]tvTokenHandler, series domain.Series, episodes []domain.Episode, style domain.MultiEpisodeStyle) string {
	formats := getAbsoluteFormats(pattern)
	index := 1
	hasAllAbs := allHaveAbsoluteNumbers(episodes)

	for _, af := range formats {
		if series.SeriesType != domain.SeriesTypeAnime || !hasAllAbs {
			pattern = strings.ReplaceAll(pattern, af.absoluteEpisodePattern, "")
			continue
		}

		var rendered string
		switch style {
		case domain.MultiEpisodeStyleDuplicate:
			formatPattern := af.separator + af.absoluteEpisodePattern
			rendered = formatAbsoluteNumberTokens(af.absoluteEpisodePattern, formatPattern, episodes)
		case domain.MultiEpisodeStyleRepeat:
			repeatSep := strings.TrimSpace(af.separator)
			if repeatSep == "" {
				repeatSep = " "
			}
			formatPattern := repeatSep + af.absoluteEpisodePattern
			rendered = formatAbsoluteNumberTokens(af.absoluteEpisodePattern, formatPattern, episodes)
		case domain.MultiEpisodeStyleScene:
			formatPattern := "-" + af.absoluteEpisodePattern
			rendered = formatAbsoluteNumberTokens(af.absoluteEpisodePattern, formatPattern, episodes)
		case domain.MultiEpisodeStyleRange, domain.MultiEpisodeStylePrefixedRange:
			formatPattern := "-" + af.absoluteEpisodePattern
			eps := []domain.Episode{episodes[0]}
			if len(episodes) > 1 {
				eps = append(eps, episodes[len(episodes)-1])
			}
			rendered = formatAbsoluteNumberTokens(af.absoluteEpisodePattern, formatPattern, eps)
		default: // MultiEpisodeStyleExtend
			formatPattern := "-" + af.absoluteEpisodePattern
			rendered = formatAbsoluteNumberTokens(af.absoluteEpisodePattern, formatPattern, episodes)
		}

		tok := fmt.Sprintf("{Absolute Pattern%d}", index)
		index++
		pattern = strings.ReplaceAll(pattern, af.absoluteEpisodePattern, tok)
		key := simplifyToken(tok)
		val := rendered
		setTVHandler(handlers, key, func(m tokenMatch) string { return val })
	}

	return pattern
}

func getEpisodeFormats(pattern string) []episodeFormatMatch {
	seen := make(map[string]struct{})
	var out []episodeFormatMatch
	m, err := seasonEpisodePatternRe.FindStringMatch(pattern)
	for err == nil && m != nil {
		sePat := m.GroupByName("seasonEpisode").String()
		if _, dup := seen[sePat]; !dup {
			seen[sePat] = struct{}{}
			out = append(out, episodeFormatMatch{
				separator:            m.GroupByName("separator").String(),
				episodePattern:       m.GroupByName("episode").String(),
				episodeSeparator:     m.GroupByName("episodeSeparator").String(),
				seasonEpisodePattern: sePat,
			})
		}
		m, err = seasonEpisodePatternRe.FindNextMatch(m)
	}
	return out
}

func getAbsoluteFormats(pattern string) []absoluteEpisodeFormatMatch {
	seen := make(map[string]struct{})
	var out []absoluteEpisodeFormatMatch
	m, err := absoluteEpisodePatternRe.FindStringMatch(pattern)
	for err == nil && m != nil {
		absPat := m.GroupByName("absolute").String()
		if _, dup := seen[absPat]; !dup {
			seen[absPat] = struct{}{}
			sep := m.GroupByName("separator").String()
			if strings.TrimSpace(sep) == "" {
				sep = "-"
			}
			out = append(out, absoluteEpisodeFormatMatch{
				separator:              sep,
				absoluteEpisodePattern: absPat,
			})
		}
		m, err = absoluteEpisodePatternRe.FindNextMatch(m)
	}
	return out
}

func formatNumberTokens(basePattern, formatPattern string, episodes []domain.Episode) string {
	var b strings.Builder
	for i, ep := range episodes {
		pat := basePattern
		if i > 0 {
			pat = formatPattern
		}
		epNum := ep.EpisodeNumber
		b.WriteString(regexReplaceEval(episodeTokenRegex, pat, func(m regexp2.Match) string {
			return replaceNumberToken(m.GroupByName("episode").String(), epNum)
		}))
	}
	return replaceSeasonTokens(b.String(), episodes[0].SeasonNumber)
}

func formatRangeNumberTokens(seasonEpisodePattern, formatPattern string, episodes []domain.Episode) string {
	eps := []domain.Episode{episodes[0]}
	if len(episodes) > 1 {
		eps = append(eps, episodes[len(episodes)-1])
	}
	return formatNumberTokens(seasonEpisodePattern, formatPattern, eps)
}

func formatAbsoluteNumberTokens(basePattern, formatPattern string, episodes []domain.Episode) string {
	var b strings.Builder
	for i, ep := range episodes {
		pat := basePattern
		if i > 0 {
			pat = formatPattern
		}
		absNum := *ep.AbsoluteEpisodeNumber
		b.WriteString(regexReplaceEval(absoluteEpisodeRegex, pat, func(m regexp2.Match) string {
			return replaceNumberToken(m.GroupByName("absolute").String(), absNum)
		}))
	}
	return replaceSeasonTokens(b.String(), episodes[0].SeasonNumber)
}

func replaceSeasonTokens(pattern string, seasonNumber int) string {
	return regexReplaceEval(seasonTokenRegex, pattern, func(m regexp2.Match) string {
		return replaceNumberToken(m.GroupByName("season").String(), seasonNumber)
	})
}

func replaceNumberToken(token string, value int) string {
	trimmed := strings.Trim(token, "{}")
	parts := strings.SplitN(trimmed, ":", 2)
	if len(parts) == 1 {
		return strconv.Itoa(value)
	}
	return formatZeroPaddedInt(value, parts[1])
}

func formatZeroPaddedInt(value int, format string) string {
	if format == "" {
		return strconv.Itoa(value)
	}
	return fmt.Sprintf("%0*d", len(format), value)
}

func patternHasEpisodeIdentifier(pattern string) bool {
	if m, err := seasonEpisodePatternRe.FindStringMatch(pattern); err == nil && m != nil {
		return true
	}
	if m, err := absoluteEpisodePatternRe.FindStringMatch(pattern); err == nil && m != nil {
		return true
	}
	if m, err := airDateTokenRegex.FindStringMatch(pattern); err == nil && m != nil {
		return true
	}
	return false
}

func allHaveAbsoluteNumbers(episodes []domain.Episode) bool {
	for _, ep := range episodes {
		if ep.AbsoluteEpisodeNumber == nil {
			return false
		}
	}
	return true
}

func getEpisodeTitles(episodes []domain.Episode) []string {
	if len(episodes) == 1 {
		return []string{strings.TrimRight(episodes[0].Title, " .?")}
	}

	seen := make(map[string]struct{}, len(episodes))
	titles := make([]string, 0, len(episodes))
	allBlank := true

	for _, ep := range episodes {
		cleaned := cleanupMultiPartEpisodeTitle(strings.TrimRight(ep.Title, " .?"))
		if strings.TrimSpace(cleaned) != "" {
			allBlank = false
		}
		if _, dup := seen[cleaned]; !dup {
			seen[cleaned] = struct{}{}
			titles = append(titles, cleaned)
		}
	}

	if allBlank {
		seen = make(map[string]struct{}, len(episodes))
		titles = titles[:0]
		for _, ep := range episodes {
			t := strings.TrimRight(ep.Title, " .?")
			if _, dup := seen[t]; !dup {
				seen[t] = struct{}{}
				titles = append(titles, t)
			}
		}
	}

	return titles
}

func cleanupMultiPartEpisodeTitle(title string) string {
	return strings.TrimSpace(regexReplaceAll(multiPartCleanupRegex, title, ""))
}

func formatEpisodeTitle(titles []string, separator string, maxLength int, formatter string) string {
	if len(titles) == 0 {
		return ""
	}
	if maxFmtLen, err := strconv.Atoi(strings.TrimSpace(formatter)); err == nil && maxFmtLen > 0 {
		if maxFmtLen < maxLength {
			maxLength = maxFmtLen
		}
	}
	if maxLength <= 0 {
		return ""
	}

	sep := " " + strings.TrimSpace(separator) + " "
	joined := strings.Join(titles, sep)
	if len(joined) <= maxLength {
		return joined
	}

	firstTitle := titles[0]
	if len(titles) >= 2 {
		lastTitle := titles[len(titles)-1]
		if len(firstTitle)+len(lastTitle)+3 <= maxLength {
			return strings.TrimRight(firstTitle, " .") + "{ellipsis}" + lastTitle
		}
	}

	if len(titles) > 1 && len(firstTitle)+3 <= maxLength {
		return strings.TrimRight(firstTitle, " .") + "{ellipsis}"
	}

	if len(titles) == 1 && len(firstTitle) <= maxLength {
		return firstTitle
	}

	limit := maxLength - 3
	if limit <= 0 {
		return ""
	}
	trunc := strings.TrimRight(truncateUTF8Bytes(firstTitle, limit), " .")
	if trunc == "" {
		return ""
	}
	return trunc + "{ellipsis}"
}

func setTVHandler(handlers map[string]tvTokenHandler, key string, fn tokenHandler) {
	handlers[key] = func(m tokenMatch) (string, bool) {
		return fn(m), true
	}
}
