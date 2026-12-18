package organizer

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
)

var (
	titleRegex = mustCompile(
		`(?<tag>\{(?<prefix>[-{ ._\[(]*)(?:imdb(?:id)?-|edition-))?\{(?<prefix>[-{ ._\[(]*)(?<token>(?:[a-z0-9]+)(?:(?<separator>[- ._]+)(?:[a-z0-9]+))?)(?::(?<customFormat>[ ,a-z0-9|+-]+(?<![- ])))?(?<suffix>[-} ._)\]]*)\}`,
		regexp2.IgnoreCase,
	)
	simpleTokenRegex     = mustCompile(`\s|_|\W`, regexp2.IgnoreCase)
	editionOrdinalsRegex = mustCompile(`((?:\b|_)\d{1,3}(?:st|th|rd|nd|mm)(?:\b|_))`, regexp2.IgnoreCase)
	editionUpperRegex    = mustCompile(`((?:\b|_)(?:IMAX|3D|SDR|HDR|DV)(?:\b|_))`, regexp2.IgnoreCase)
)

var minimumMediaInfoSchemaRevisions = map[string]int{
	"mediainfovideodynamicrange":     5,
	"mediainfovideodynamicrangetype": 13,
}

type tokenMatch struct {
	tag          string
	prefix       string
	separator    string
	suffix       string
	token        string
	customFormat string
}

func (m tokenMatch) defaultValue(def string) string {
	if m.prefix == "" && m.suffix == "" {
		return def
	}
	return ""
}

type tokenHandler func(tokenMatch) string

// Builder renders Radarr-compatible movie file names, file paths, and folder names.
type Builder struct {
	config           NamingConfig
	qualityDefs      map[int]domain.QualityDefinition
	translations     map[int64][]MovieTranslation
	translationFn    func(movie domain.Movie, lang domain.Language) string
	mediaInfoUpdater func(movieFile *domain.MovieFile, movie domain.Movie)
	maxFileNameBytes int
}

// NewBuilder constructs a Builder with the provided NamingConfig and optional dependencies.
func NewBuilder(config NamingConfig, opts ...Options) *Builder {
	defs := make(map[int]domain.QualityDefinition)
	for _, qd := range domain.DefaultQualityDefinitions() {
		defs[qd.Quality.ID] = qd
	}

	b := &Builder{
		config:           config,
		qualityDefs:      defs,
		maxFileNameBytes: MaxFileNameBytes,
	}

	if len(opts) > 0 {
		opt := opts[0]
		for id, qd := range opt.QualityDefinitions {
			b.qualityDefs[id] = qd
		}
		if len(opt.Translations) > 0 {
			b.translations = opt.Translations
		}
		b.translationFn = opt.TranslationLookup
		b.mediaInfoUpdater = opt.MediaInfoUpdater
		if opt.MaxFileNameBytes > 0 {
			b.maxFileNameBytes = opt.MaxFileNameBytes
		}
	}

	return b
}

// CleanFileName sanitizes name using the Builder's NamingConfig.
func (b *Builder) CleanFileName(name string) string {
	return CleanFileNameWithConfig(name, b.config)
}

// CleanFolderName collapses repeated separators and trims outer spaces/dots.
func (b *Builder) CleanFolderName(name string) string {
	return CleanFolderName(name)
}

// ReplaceReservedDeviceNames rewrites Windows reserved device prefixes in name.
func (b *Builder) ReplaceReservedDeviceNames(name string) string {
	return ReplaceReservedDeviceNames(name)
}

// BuildFileName renders the movie file base name (without extension) according to NamingConfig.
// Returns "" if RenameMovies is true and StandardMovieFormat is empty/whitespace.
func (b *Builder) BuildFileName(movie domain.Movie, movieFile domain.MovieFile, customFormats []domain.CustomFormat) string {
	if !b.config.RenameMovies {
		return b.getOriginalTitle(movieFile, false)
	}
	if strings.TrimSpace(b.config.StandardMovieFormat) == "" {
		return ""
	}

	pattern := b.config.StandardMovieFormat
	b.updateMediaInfoIfNeeded(pattern, &movieFile, movie)

	multipleTokens := countTitleMatches(pattern) > 1
	handlers := b.buildHandlers(movie, movieFile, customFormats, multipleTokens, true)

	splitPatterns := splitPathSegments(pattern)
	components := make([]string, 0, len(splitPatterns))
	for _, seg := range splitPatterns {
		if component, ok := b.renderComponent(seg, handlers); ok {
			components = append(components, component)
		}
	}

	if len(components) == 0 {
		return ""
	}
	return filepath.Join(components...)
}

// BuildFilePath joins movie.Path with the built filename and extension, ensuring the final
// filename + extension component stays within MaxFileNameBytes.
func (b *Builder) BuildFilePath(movie domain.Movie, movieFile domain.MovieFile, ext string, customFormats []domain.CustomFormat) string {
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	fileName := b.BuildFileName(movie, movieFile, customFormats)
	if ext != "" && b.maxFileNameBytes > 0 {
		dir, base := filepath.Split(fileName)
		maxBase := b.maxFileNameBytes - len(ext)
		if maxBase < 0 {
			maxBase = 0
		}
		base = truncateComponentBytes(base, maxBase)
		fileName = dir + base
	}
	return filepath.Join(movie.Path, fileName+ext)
}

// renderComponent renders one path segment of a naming format and cleans
// it as a path component; ok is false for a segment that renders to
// nothing, which BuildFileName drops.
func (b *Builder) renderComponent(seg string, handlers map[string]tokenHandler) (string, bool) {
	component := strings.TrimSpace(b.replaceTokens(seg, handlers))
	component = collapseSeparators(component)
	component = regexReplaceAll(trimSeparatorsRegex, component, "")
	component = strings.ReplaceAll(component, "{ellipsis}", "...")
	component = ReplaceReservedDeviceNames(component)
	component = truncateComponentBytes(component, b.maxFileNameBytes)
	return component, !isUnsafeOrEmptySegment(component)
}

// FileFolderIsReleaseIndependent reports whether the folder BuildFilePath
// puts a movie's file in is decided by the movie alone: no folder segment
// of StandardMovieFormat holds a token of the file (its quality, media
// info, release group, edition, custom formats). A file token decides the
// folder even where it renders empty for most files, as an HDR token does.
func (b *Builder) FileFolderIsReleaseIndependent(movie domain.Movie) bool {
	if !b.config.RenameMovies {
		// The file keeps its original name, which has no folder.
		return true
	}
	segments := splitPathSegments(b.config.StandardMovieFormat)
	if len(segments) < 2 {
		return true
	}
	movieOnly := b.buildHandlers(movie, domain.MovieFile{}, nil, false, false)
	// A file with an edition and media info registers every file token.
	all := b.buildHandlers(movie, domain.MovieFile{Edition: "x", MediaInfo: &domain.MediaInfo{}}, nil, false, true)
	// fileToken reports whether seg holds a token of the file.
	fileToken := func(seg string) (file, ok bool) {
		m, err := titleRegex.FindStringMatch(seg)
		for ; m != nil && err == nil; m, err = titleRegex.FindNextMatch(m) {
			key := simplifyToken(m.GroupByName("token").String())
			_, known := all[key]
			_, movieToken := movieOnly[key]
			if known && !movieToken {
				file = true
			}
		}
		return file, err == nil
	}
	for _, seg := range segments[:len(segments)-1] {
		if file, ok := fileToken(seg); file || !ok {
			return false
		}
	}
	// The file name segment is dropped when it renders empty, and the
	// folder segment before it names the file instead. One with file
	// tokens is kept for every file only if what is left of it with those
	// tokens empty, as BuildFileName cleans it, is still a name.
	last := segments[len(segments)-1]
	file, ok := fileToken(last)
	if !ok {
		return false
	}
	if !file {
		return true
	}
	_, kept := b.renderComponent(last, movieOnly)
	return kept
}

// BuildFolderName renders the relative movie folder name from MovieFolderFormat.
func (b *Builder) BuildFolderName(movie domain.Movie) string {
	if strings.TrimSpace(b.config.MovieFolderFormat) == "" {
		return ""
	}

	handlers := make(map[string]tokenHandler)
	b.addMovieTokens(handlers, movie)
	b.addReleaseDateTokens(handlers, movie.Year)
	b.addIDTokens(handlers, movie)

	splitPatterns := splitPathSegments(b.config.MovieFolderFormat)
	components := make([]string, 0, len(splitPatterns))
	for _, seg := range splitPatterns {
		component := b.replaceTokens(seg, handlers)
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

// NeedsMediaInfoUpdate reports whether pattern references a MediaInfo token requiring
// a newer MediaInfo.SchemaRevision than movieFile currently has, and movie.Path is non-empty.
func NeedsMediaInfoUpdate(pattern string, movieFile domain.MovieFile, movie domain.Movie) bool {
	return needsMediaInfoUpdate(pattern, movieFile.MediaInfo, movie.Path, minimumMediaInfoSchemaRevisions)
}

func needsMediaInfoUpdate(pattern string, mi *domain.MediaInfo, mediaPath string, minRevs map[string]int) bool {
	if strings.TrimSpace(mediaPath) == "" {
		return false
	}
	schemaRevision := 0
	if mi != nil {
		schemaRevision = mi.SchemaRevision
	}

	m, err := titleRegex.FindStringMatch(pattern)
	for err == nil && m != nil {
		tok := simplifyToken(m.GroupByName("token").String())
		if minRev, ok := minRevs[tok]; ok && schemaRevision < minRev {
			return true
		}
		m, err = titleRegex.FindNextMatch(m)
	}
	return false
}

func (b *Builder) updateMediaInfoIfNeeded(pattern string, movieFile *domain.MovieFile, movie domain.Movie) {
	if b.mediaInfoUpdater == nil {
		return
	}
	if NeedsMediaInfoUpdate(pattern, *movieFile, movie) {
		b.mediaInfoUpdater(movieFile, movie)
	}
}

func (b *Builder) buildHandlers(
	movie domain.Movie,
	movieFile domain.MovieFile,
	customFormats []domain.CustomFormat,
	multipleTokens bool,
	includeFileTokens bool,
) map[string]tokenHandler {
	handlers := make(map[string]tokenHandler)
	b.addMovieTokens(handlers, movie)
	b.addReleaseDateTokens(handlers, movie.Year)
	b.addIDTokens(handlers, movie)
	if includeFileTokens {
		b.addQualityTokens(handlers, movieFile)
		b.addMediaInfoTokens(handlers, movieFile)
		b.addMovieFileTokens(handlers, movieFile, multipleTokens)
		b.addEditionTagsTokens(handlers, movieFile)
		b.addCustomFormatTokens(handlers, customFormats)
	}
	return handlers
}

func (b *Builder) addMovieTokens(handlers map[string]tokenHandler, movie domain.Movie) {
	collectionTitle := ""
	if movie.Collection != nil {
		collectionTitle = movie.Collection.Title
	}

	handlers["movietitle"] = func(m tokenMatch) string {
		return truncateToken(b.getLanguageTitle(movie, m.customFormat), m.customFormat)
	}
	handlers["moviecleantitle"] = func(m tokenMatch) string {
		return truncateToken(CleanTitle(b.getLanguageTitle(movie, m.customFormat)), m.customFormat)
	}
	handlers["movietitlethe"] = func(m tokenMatch) string {
		return truncateToken(TitleThe(movie.Title), m.customFormat)
	}
	handlers["moviecleantitlethe"] = func(m tokenMatch) string {
		return truncateToken(CleanTitleThe(movie.Title), m.customFormat)
	}
	handlers["movietitlefirstcharacter"] = func(m tokenMatch) string {
		return TitleFirstCharacter(TitleThe(b.getLanguageTitle(movie, m.customFormat)))
	}
	handlers["movieoriginaltitle"] = func(m tokenMatch) string {
		return truncateToken(movie.OriginalTitle, m.customFormat)
	}
	handlers["moviecleanoriginaltitle"] = func(m tokenMatch) string {
		return truncateToken(CleanTitle(movie.OriginalTitle), m.customFormat)
	}
	handlers["moviecertification"] = func(m tokenMatch) string {
		return movie.Certification
	}
	handlers["moviecollection"] = func(m tokenMatch) string {
		return truncateToken(collectionTitle, m.customFormat)
	}
	handlers["moviecollectionthe"] = func(m tokenMatch) string {
		return truncateToken(TitleThe(collectionTitle), m.customFormat)
	}
	handlers["moviecleancollectionthe"] = func(m tokenMatch) string {
		return truncateToken(CleanTitleThe(collectionTitle), m.customFormat)
	}
}

func (b *Builder) getLanguageTitle(movie domain.Movie, isoCodes string) string {
	if strings.TrimSpace(isoCodes) == "" {
		return movie.Title
	}
	for _, isoCode := range strings.Split(isoCodes, "|") {
		lang, ok := findIsoLanguage(isoCode)
		if !ok {
			continue
		}
		if b.translationFn != nil {
			if title := b.translationFn(movie, lang); title != "" {
				return title
			}
			return movie.Title
		}
		if b.translations != nil {
			for _, tr := range b.translations[movie.ID] {
				if tr.Language.ID == lang.ID || (lang.Name != "" && strings.EqualFold(tr.Language.Name, lang.Name)) {
					if tr.Title != "" {
						return tr.Title
					}
					break
				}
			}
		}
		return movie.Title
	}
	return movie.Title
}

func (b *Builder) addReleaseDateTokens(handlers map[string]tokenHandler, year int) {
	handlers["releaseyear"] = func(m tokenMatch) string {
		if year == 0 {
			return ""
		}
		return strconv.Itoa(year)
	}
}

func (b *Builder) addIDTokens(handlers map[string]tokenHandler, movie domain.Movie) {
	handlers["imdbid"] = func(m tokenMatch) string {
		return movie.IMDbID
	}
	handlers["tmdbid"] = func(m tokenMatch) string {
		return strconv.Itoa(movie.TMDBID)
	}
}

func (b *Builder) addMovieFileTokens(handlers map[string]tokenHandler, movieFile domain.MovieFile, multipleTokens bool) {
	handlers["originaltitle"] = func(m tokenMatch) string {
		return b.getOriginalTitle(movieFile, multipleTokens)
	}
	handlers["originalfilename"] = func(m tokenMatch) string {
		return getOriginalFileName(movieFile, multipleTokens)
	}
	handlers["releasegroup"] = func(m tokenMatch) string {
		if strings.TrimSpace(movieFile.ReleaseGroup) == "" {
			return m.defaultValue("Radarr")
		}
		return truncateToken(movieFile.ReleaseGroup, m.customFormat)
	}
}

func (b *Builder) addQualityTokens(handlers map[string]tokenHandler, movieFile domain.MovieFile) {
	if movieFile.Quality.Quality.ID == 0 && movieFile.Quality.Quality.Name == "" {
		handlers["qualityfull"] = func(m tokenMatch) string { return "" }
		handlers["qualitytitle"] = func(m tokenMatch) string { return "" }
		handlers["qualityproper"] = func(m tokenMatch) string { return "" }
		handlers["qualityreal"] = func(m tokenMatch) string { return "" }
		return
	}

	qualityTitle := movieFile.Quality.Quality.Name
	if qd, ok := b.qualityDefs[movieFile.Quality.Quality.ID]; ok && qd.Title != "" {
		qualityTitle = qd.Title
	}

	qualityProper := ""
	if movieFile.Quality.Revision.Version > 1 {
		qualityProper = "Proper"
	}
	qualityReal := ""
	if movieFile.Quality.Revision.Real > 0 {
		qualityReal = "REAL"
	}

	handlers["qualityfull"] = func(m tokenMatch) string {
		return fmt.Sprintf("%s %s %s", qualityTitle, qualityProper, qualityReal)
	}
	handlers["qualitytitle"] = func(m tokenMatch) string { return qualityTitle }
	handlers["qualityproper"] = func(m tokenMatch) string { return qualityProper }
	handlers["qualityreal"] = func(m tokenMatch) string { return qualityReal }
}

func (b *Builder) addEditionTagsTokens(handlers map[string]tokenHandler, movieFile domain.MovieFile) {
	if strings.TrimSpace(movieFile.Edition) == "" {
		return
	}
	handlers["editiontags"] = func(m tokenMatch) string {
		return truncateToken(formatEditionToken(movieFile.Edition), m.customFormat)
	}
}

func formatEditionToken(raw string) string {
	edition := toTitleCase(strings.ToLower(raw))
	edition = regexReplaceEval(editionOrdinalsRegex, edition, func(m regexp2.Match) string {
		return strings.ToLower(m.String())
	})
	edition = regexReplaceEval(editionUpperRegex, edition, func(m regexp2.Match) string {
		return strings.ToUpper(m.String())
	})
	return edition
}

func (b *Builder) addMediaInfoTokens(handlers map[string]tokenHandler, movieFile domain.MovieFile) {
	addCommonMediaInfoTokens(movieFile.MediaInfo, getSceneOrFileName(movieFile), func(key string, fn tokenHandler) {
		handlers[key] = fn
	})
}

func addCommonMediaInfoTokens(mi *domain.MediaInfo, sceneName string, set func(string, tokenHandler)) {
	if mi == nil {
		return
	}

	videoCodec := FormatVideoCodec(mi, sceneName)
	primaryAudio := primaryAudioStream(mi)
	audioCodec := FormatAudioCodec(primaryAudio, sceneName)
	audioChannels := FormatAudioChannels(primaryAudio)
	audioLangs := extractAudioLanguages(mi)
	subLangs := extractSubtitleLanguages(mi)

	videoBitDepth := "8"
	if mi.VideoBitDepth > 0 {
		videoBitDepth = strconv.Itoa(mi.VideoBitDepth)
	}

	audioChannelsFormatted := ""
	if audioChannels > 0 {
		audioChannelsFormatted = strconv.FormatFloat(audioChannels, 'f', 1, 64)
	}

	mediaInfo3D := ""
	if mi.VideoMultiViewCount > 1 {
		mediaInfo3D = "3D"
	}

	set("mediainfovideo", func(m tokenMatch) string { return videoCodec })
	set("mediainfovideocodec", func(m tokenMatch) string { return videoCodec })
	set("mediainfovideobitdepth", func(m tokenMatch) string { return videoBitDepth })
	set("mediainfoaudio", func(m tokenMatch) string { return audioCodec })
	set("mediainfoaudiocodec", func(m tokenMatch) string { return audioCodec })
	set("mediainfoaudiochannels", func(m tokenMatch) string { return audioChannelsFormatted })
	set("mediainfoaudiolanguages", func(m tokenMatch) string {
		return formatLanguagesToken(audioLangs, m.customFormat, true, true)
	})
	set("mediainfoaudiolanguagesall", func(m tokenMatch) string {
		return formatLanguagesToken(audioLangs, m.customFormat, false, true)
	})
	set("mediainfosubtitlelanguages", func(m tokenMatch) string {
		return formatLanguagesToken(subLangs, m.customFormat, false, true)
	})
	set("mediainfosubtitlelanguagesall", func(m tokenMatch) string {
		return formatLanguagesToken(subLangs, m.customFormat, false, true)
	})
	set("mediainfo3d", func(m tokenMatch) string { return mediaInfo3D })
	set("mediainfosimple", func(m tokenMatch) string {
		return fmt.Sprintf("%s %s", videoCodec, audioCodec)
	})
	set("mediainfofull", func(m tokenMatch) string {
		return fmt.Sprintf(
			"%s %s%s %s",
			videoCodec,
			audioCodec,
			formatLanguagesToken(audioLangs, m.customFormat, true, true),
			formatLanguagesToken(subLangs, m.customFormat, false, true),
		)
	})
	set("mediainfovideodynamicrange", func(m tokenMatch) string {
		return FormatVideoDynamicRange(mi)
	})
	set("mediainfovideodynamicrangetype", func(m tokenMatch) string {
		return FormatVideoDynamicRangeType(mi)
	})
}

func (b *Builder) addCustomFormatTokens(handlers map[string]tokenHandler, customFormats []domain.CustomFormat) {
	handlers["customformats"] = func(m tokenMatch) string {
		return formatCustomFormatsToken(customFormats, m.customFormat)
	}
	handlers["customformat"] = func(m tokenMatch) string {
		if strings.TrimSpace(m.customFormat) == "" {
			return ""
		}
		for _, cf := range customFormats {
			if cf.IncludeCustomFormatWhenRenaming && cf.Name == m.customFormat {
				return cf.Name
			}
		}
		return ""
	}
}

func formatCustomFormatsToken(customFormats []domain.CustomFormat, filter string) string {
	included := make([]string, 0, len(customFormats))
	for _, cf := range customFormats {
		if cf.IncludeCustomFormatWhenRenaming {
			included = append(included, cf.Name)
		}
	}

	filtered := included
	if strings.TrimSpace(filter) != "" {
		if strings.HasPrefix(filter, "-") {
			excluded := make(map[string]struct{})
			for _, name := range strings.Split(filter[1:], ",") {
				excluded[name] = struct{}{}
			}
			filtered = make([]string, 0, len(included))
			for _, name := range included {
				if _, skip := excluded[name]; !skip {
					filtered = append(filtered, name)
				}
			}
		} else {
			wanted := make(map[string]struct{})
			for _, name := range strings.Split(filter, ",") {
				wanted[name] = struct{}{}
			}
			filtered = make([]string, 0, len(included))
			for _, name := range included {
				if _, keep := wanted[name]; keep {
					filtered = append(filtered, name)
				}
			}
		}
	}

	return strings.Join(filtered, " ")
}

func (b *Builder) replaceTokens(pattern string, handlers map[string]tokenHandler) string {
	return regexReplaceEval(titleRegex, pattern, func(m regexp2.Match) string {
		tm := tokenMatch{
			tag:          m.GroupByName("tag").String(),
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

		replacement := strings.TrimSpace(handler(tm))

		if allLettersLower(tm.token) {
			replacement = strings.ToLower(replacement)
		} else if allLettersUpper(tm.token) {
			replacement = strings.ToUpper(replacement)
		}

		if strings.TrimSpace(tm.separator) != "" {
			replacement = strings.ReplaceAll(replacement, " ", tm.separator)
		}

		replacement = CleanFileNameWithConfig(replacement, b.config)
		if strings.TrimSpace(replacement) != "" {
			return tm.tag + tm.prefix + replacement + tm.suffix
		}
		return ""
	})
}

func (b *Builder) getOriginalTitle(movieFile domain.MovieFile, multipleTokens bool) string {
	if strings.TrimSpace(movieFile.SceneName) == "" {
		return b.CleanFileName(getOriginalFileName(movieFile, multipleTokens))
	}
	return b.CleanFileName(movieFile.SceneName)
}

func getOriginalFileName(movieFile domain.MovieFile, multipleTokens bool) string {
	if multipleTokens {
		return ""
	}
	if strings.TrimSpace(movieFile.RelativePath) == "" {
		return fileNameWithoutExtension(movieFile.Path)
	}
	return fileNameWithoutExtension(movieFile.RelativePath)
}

func getSceneOrFileName(movieFile domain.MovieFile) string {
	if strings.TrimSpace(movieFile.SceneName) != "" {
		return movieFile.SceneName
	}
	if strings.TrimSpace(movieFile.RelativePath) != "" {
		return fileNameWithoutExtension(movieFile.RelativePath)
	}
	if strings.TrimSpace(movieFile.Path) != "" {
		return fileNameWithoutExtension(movieFile.Path)
	}
	return ""
}

func fileNameWithoutExtension(p string) string {
	if p == "" {
		return ""
	}
	idx := strings.LastIndexAny(p, `/\`)
	base := p
	if idx >= 0 {
		base = p[idx+1:]
	}
	return removeFileExtension(base)
}

func removeFileExtension(name string) string {
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return name
	}
	return name[:dot]
}

func splitPathSegments(pattern string) []string {
	parts := strings.FieldsFunc(pattern, func(r rune) bool {
		return r == '\\' || r == '/'
	})
	return parts
}

func isUnsafeOrEmptySegment(seg string) bool {
	return strings.TrimSpace(seg) == "" || seg == "." || seg == ".."
}

func collapseSeparators(s string) string {
	return regexReplaceEval(fileNameCleanupRegex, s, func(m regexp2.Match) string {
		val := m.String()
		if len(val) == 0 {
			return ""
		}
		return val[:1]
	})
}

func simplifyToken(tok string) string {
	return strings.ToLower(regexReplaceAll(simpleTokenRegex, tok, ""))
}

func countTitleMatches(pattern string) int {
	count := 0
	m, err := titleRegex.FindStringMatch(pattern)
	for err == nil && m != nil {
		count++
		m, err = titleRegex.FindNextMatch(m)
	}
	return count
}

func allLettersLower(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.IsLower(r) {
			return false
		}
	}
	return true
}

func allLettersUpper(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.IsUpper(r) {
			return false
		}
	}
	return true
}
