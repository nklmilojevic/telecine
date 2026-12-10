package parser

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
	"golang.org/x/text/unicode/norm"
)

var (
	hardcodedSubsRegex = mustCompile(
		`\b((?<hcsub>(\w+(?<!SOFT|MULTI|HORRIBLE)SUBS?))|(?<hc>(HC|SUBBED)))\b`,
		regexp2.IgnoreCase|regexp2.IgnorePatternWhitespace,
	)

	reportMovieTitleRegex = []*Regex{
		// Anime [Subgroup] with year explicitly in parentheses, e.g. [Sub] Title 1993 (1993) [VHS]
		mustCompile(`^(?:\[(?<subgroup>.+?)\][-_. ]?)(?<title>(?![(\[]).+?)\s*\((?<year>(1(8|9)|20)\d{2})\).*?(?<hash>\[\w{8}\])?(?:$|\.)`, regexp2.IgnoreCase),

		// Anime [Subgroup] and Year
		mustCompile(`^(?:\[(?<subgroup>.+?)\][-_. ]?)(?<title>(?![(\[]).+?)?(?:(?:[-_\W](?<![)\[!]))*(?<year>(1(8|9)|20)\d{2}(?!p|i|x|\d+|\]|\W\d+)))+.*?(?<hash>\[\w{8}\])?(?:$|\.)`, regexp2.IgnoreCase),

		// Anime [Subgroup] no year, versioned title, hash
		mustCompile(`^(?:\[(?<subgroup>.+?)\][-_. ]?)(?<title>(?![(\[]).+?)((v)(?:\d{1,2})(?:([-_. ])))(\[.*)?(?:[\[(][^])])?.*?(?<hash>\[\w{8}\])(?:$|\.)`, regexp2.IgnoreCase),

		// Anime [Subgroup] no year, info in double sets of brackets, hash
		mustCompile(`^(?:\[(?<subgroup>.+?)\][-_. ]?)(?<title>(?![(\[]).+?)(\[.*).*?(?<hash>\[\w{8}\])(?:$|\.)`, regexp2.IgnoreCase),

		// Anime [Subgroup] no year, info in parentheses or brackets, hash
		mustCompile(`^(?:\[(?<subgroup>.+?)\][-_. ]?)(?<title>(?![(\[]).+)(?:[\[(][^])]).*?(?<hash>\[\w{8}\])(?:$|\.)`, regexp2.IgnoreCase),

		// German or TrueFrench tracker formats
		mustCompile(`^(?<title>(?![(\[]).+?)((\W|_))(`+editionPattern+`.{1,3})?(?:(?<!(19|20)\d{2}.*?)(?<!(?:Good|The)[_ .-])(German|TrueFrench))(.+?)(?=((19|20)\d{2}|$))(?<year>(19|20)\d{2}(?!p|i|\d+|\]|\W\d+))?(\W+|_|$)(?!\\)`, regexp2.IgnoreCase),

		// Special, Despecialized, etc. Edition Movies before year, e.g: Mission.Impossible.3.Special.Edition.2011
		mustCompile(`^(?<title>(?![(\[]).+?)?(?:(?:[-_\W](?<![)\[!]))*`+editionPattern+`.{1,3}(?<year>(1(8|9)|20)\d{2}(?!p|i|\d+|\]|\W\d+)))+(\W+|_|$)(?!\\)`, regexp2.IgnoreCase),

		// Normal movie format, e.g: Mission.Impossible.3.2011
		mustCompile(`^(?<title>(?![(\[]).+?)?(?:(?:[-_\W](?<![)\[!]))*(?<year>(1(8|9)|20)\d{2}(?!p|i|(1(8|9)|20)\d{2}|\]|\W+(1(8|9)|20)\d{2})))+(\W+|_|$)(?!\\)`, regexp2.IgnoreCase),

		// PassThePopcorn Torrent names: Star.Wars[PassThePopcorn]
		mustCompile(`^(?<title>.+?)?(?:(?:[-_\W](?<![()\[!]))*(?<year>(\[\w *\])))+(\W+|_|$)(?!\\)`, regexp2.IgnoreCase),

		// Square-bracketed year fallback
		mustCompile(`^(?<title>(?![(\[]).+?)?(?:(?:[-_\W](?<![)!]))*(?<year>(1(8|9)|20)\d{2}(?!p|i|\d+|\W\d+)))+(\W+|_|$)(?!\\)`, regexp2.IgnoreCase),

		// Last resort for titles containing ( or [
		mustCompile(`^(?<title>.+?)?(?:(?:[-_\W](?<![)\[!]))*(?<year>(1(8|9)|20)\d{2}(?!p|i|\d+|\]|\W\d+)))+(\W+|_|$)(?!\\)`, regexp2.IgnoreCase),
	}

	reportMovieTitleFolderRegex = []*Regex{
		mustCompile(`^(?:(?:[-_\W](?<![)!]))*(?<year>(19|20)\d{2}(?!p|i|\d+|\W\d+)))+(\W+|_|$)(?<title>.+?)?$`, regexp2.None),
	}

	rejectHashedReleasesRegex = []*Regex{
		mustCompile(`^[0-9a-zA-Z]{32}`, regexp2.None),
		mustCompile(`^[a-z0-9]{24}$`, regexp2.None),
		mustCompile(`^[A-Z]{11}\d{3}$`, regexp2.None),
		mustCompile(`^[a-z]{12}\d{3}$`, regexp2.None),
		mustCompile(`^Backup_\d{5,}S\d{2}-\d{2}$`, regexp2.None),
		mustCompile(`^123$`, regexp2.None),
		mustCompile(`^abc$`, regexp2.IgnoreCase),
		mustCompile(`^abc[-_. ]xyz`, regexp2.IgnoreCase),
		mustCompile(`^b00bs$`, regexp2.IgnoreCase),
	}

	reversedTitleRegex             = mustCompile(`(?:^|[-._ ])(p027|p0801)[-._ ]`, regexp2.None)
	alternativeTitleRegex          = mustCompile(`[ ]+(?:AKA|\/)[ ]+`, regexp2.IgnoreCase)
	bracketedAlternativeTitleRegex = mustCompile(`(.*) \([ ]*AKA[ ]+(.*)\)`, regexp2.IgnoreCase)
	normalizeAlternativeTitleRegex = mustCompile(`[ ]+(?:A\.K\.A\.)[ ]+`, regexp2.IgnoreCase)

	normalizeRegex = mustCompile(
		`((?:\b|_)(?<!^|[^a-zA-Z0-9_']\w[^a-zA-Z0-9_'])([aà](?!$|[^a-zA-Z0-9_']\w[^a-zA-Z0-9_'])|an|the|and|or|of)(?!$)(?:\b|_))|\W|_`,
		regexp2.IgnoreCase,
	)

	reportImdbIDRegex  = mustCompile(`(?<imdbid>tt\d{7,8})`, regexp2.IgnoreCase)
	reportTmdbIDRegex  = mustCompile(`tmdb(id)?-(?<tmdbid>\d+)`, regexp2.IgnoreCase)
	normalizeImdbRegex = mustCompile(`^(\d{1,10}|(tt)\d{1,10})$`, regexp2.None)

	simpleTitleRegex = newRegexReplace(
		`(?:(480|540|576|720|1080|2160)[ip]|[xh][\W_]?26[456]|DD\W?5\W1|[<>?*]|848x480|1280x720|1920x1080|3840x2160|4096x2160|(8|10)b(it)?|10-bit)\s*?(?![a-b0-9])`,
		"",
		regexp2.IgnoreCase,
	)

	simpleReleaseTitleRegex   = mustCompile(`\s*(?:[<>?*|])`, regexp2.IgnoreCase)
	cleanQualityBracketsRegex = mustCompile(`\[[a-z0-9 ._-]+\]$`, regexp2.IgnoreCase)

	specialCharRegex        = mustCompile(`(\&|\:|\\|\/)+`, regexp2.None)
	punctuationRegex        = mustCompile(`[^\w\s]`, regexp2.None)
	articleWordRegex        = mustCompile(`^(a|an|the)\s`, regexp2.IgnoreCase)
	specialEpisodeWordRegex = mustCompile(`\b(part|special|edition|christmas)\b\s?`, regexp2.IgnoreCase)
	duplicateSpacesRegex    = mustCompile(`\s{2,}`, regexp2.None)
	requestInfoRegex        = mustCompile(`^(?:\[.+?\])+`, regexp2.None)
	multiRegex              = mustCompile(`[_. ](?<multi>multi)[_. ]`, regexp2.IgnoreCase)
)

// ParseMoviePath parses a full file path, falling back to directory+filename and directory name if needed.
func ParseMoviePath(path string) *domain.ParsedMovieInfo {
	dirName, fileName, ext := splitPathParts(path)

	if result := ParseMovieTitleWithDir(fileName, true); result != nil {
		return result
	}

	if dirName != "" {
		if result := ParseMovieTitle(dirName + " " + fileName); result != nil {
			return result
		}
		if result := ParseMovieTitle(dirName + ext); result != nil {
			return result
		}
	}

	return nil
}

// ParseMovieTitle parses structured movie metadata from a release title or filename.
func ParseMovieTitle(title string) *domain.ParsedMovieInfo {
	return ParseMovieTitleWithDir(title, false)
}

// ParseMovieTitleWithDir parses structured movie metadata, optionally enabling folder-name fallback patterns.
func ParseMovieTitleWithDir(title string, isDir bool) *domain.ParsedMovieInfo {
	originalTitle := title
	if !validateBeforeParsing(title) {
		return nil
	}

	if reversedTitleRegex.IsMatch(title) {
		noExt := removeFileExtension(title)
		runes := []rune(noExt)
		for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
			runes[i], runes[j] = runes[j], runes[i]
		}
		title = string(runes) + title[len(noExt):]
	}

	releaseTitle := removeFileExtension(title)
	releaseTitle = strings.Trim(releaseTitle, "-_")
	releaseTitle = strings.ReplaceAll(releaseTitle, "【", "[")
	releaseTitle = strings.ReplaceAll(releaseTitle, "】", "]")

	releaseRunes := []rune(releaseTitle)
	srcIdx := make([]int, len(releaseRunes))
	for i := range srcIdx {
		srcIdx[i] = i
	}

	simpleTitle := releaseTitle
	simpleTitle, srcIdx = stripMatchesTracked(simpleTitle, srcIdx, simpleTitleRegex.re, nil)
	simpleTitle, srcIdx = stripMatchesTracked(simpleTitle, srcIdx, websitePrefixRegex.re, nil)
	simpleTitle, srcIdx = stripMatchesTracked(simpleTitle, srcIdx, websitePostfixRegex.re, nil)
	simpleTitle, srcIdx = stripMatchesTracked(simpleTitle, srcIdx, cleanTorrentSuffixRegex.re, nil)
	simpleTitle, srcIdx = stripMatchesTracked(simpleTitle, srcIdx, cleanQualityBracketsRegex, func(m *regexp2.Match) bool {
		return parseQualityName(m.String()).Model.Quality.ID != domain.QualityUnknown.ID
	})

	regexes := make([]*Regex, 0, len(reportMovieTitleRegex)+len(reportMovieTitleFolderRegex))
	regexes = append(regexes, reportMovieTitleRegex...)
	if isDir {
		regexes = append(regexes, reportMovieTitleFolderRegex...)
	}

	for _, re := range regexes {
		m := re.FindMatch(simpleTitle)
		if m == nil {
			continue
		}

		result := parseMovieMatch(m)
		if result == nil {
			continue
		}

		titleGroup := m.GroupByName("title")
		hasTitleGroup := titleGroup != nil && len(titleGroup.Captures) > 0 && titleGroup.Length > 0
		replaceStr := result.PrimaryMovieTitle()
		if hasTitleGroup {
			replaceStr = titleGroup.String()
		}

		replacedReleaseTitle := releaseTitle
		if strings.TrimSpace(replaceStr) != "" {
			placeholder := "A Movie"
			if strings.Contains(replaceStr, ".") {
				placeholder = "A.Movie"
			}
			if hasTitleGroup && titleGroup.Index >= 0 && titleGroup.Index+titleGroup.Length <= len(srcIdx) {
				origStart := srcIdx[titleGroup.Index]
				origEnd := srcIdx[titleGroup.Index+titleGroup.Length-1] + 1
				replacedReleaseTitle = string(releaseRunes[:origStart]) + placeholder + string(releaseRunes[origEnd:])
			} else {
				replacedReleaseTitle = strings.ReplaceAll(replacedReleaseTitle, replaceStr, placeholder)
			}
		}
		simpleReleaseTitle := simpleReleaseTitleRegex.ReplaceAll(replacedReleaseTitle, "")

		result.ReleaseGroup = ParseReleaseGroup(simpleReleaseTitle)
		if subGroup := getSubGroup(m); strings.TrimSpace(subGroup) != "" {
			result.ReleaseGroup = subGroup
		}

		result.HardcodedSubs = ParseHardcodedSubs(title)

		langTitle := simpleReleaseTitle
		if strings.TrimSpace(result.ReleaseGroup) != "" {
			langTitle = strings.ReplaceAll(simpleReleaseTitle, result.ReleaseGroup, "RlsGrp")
		}
		result.Languages = ParseLanguages(langTitle)

		result.Quality = ParseQuality(title)

		if strings.TrimSpace(result.Edition) == "" {
			result.Edition = ParseEdition(simpleReleaseTitle)
		}

		result.ReleaseHash = getReleaseHash(m)
		result.OriginalTitle = originalTitle
		result.ReleaseTitle = releaseTitle
		result.SimpleReleaseTitle = simpleReleaseTitle
		result.IMDbID = ParseImdbID(simpleReleaseTitle)
		result.TMDBID = ParseTmdbID(simpleReleaseTitle)

		return result
	}

	return nil
}

// ParseImdbID extracts an IMDb ID (ttXXXXXXX or ttXXXXXXXX) from title, or "" if none is found.
func ParseImdbID(title string) string {
	m := reportImdbIDRegex.FindMatch(title)
	if m == nil {
		return ""
	}
	val, ok := groupValue(m, "imdbid")
	if !ok {
		return ""
	}
	if len(val) == 9 || len(val) == 10 {
		return val
	}
	return ""
}

// ParseTmdbID extracts a TMDB numeric ID from a title (e.g. tmdb-12345 or tmdbid-12345), or 0 if none is found.
func ParseTmdbID(title string) int {
	m := reportTmdbIDRegex.FindMatch(title)
	if m == nil {
		return 0
	}
	val, ok := groupValue(m, "tmdbid")
	if !ok {
		return 0
	}
	id, err := strconv.Atoi(val)
	if err != nil {
		return 0
	}
	return id
}

// NormalizeImdbID normalizes numeric or tt-prefixed IMDb IDs to canonical tt0000000 form.
// Returns "" if imdbID is invalid.
func NormalizeImdbID(imdbID string) string {
	if strings.TrimSpace(imdbID) == "" {
		return ""
	}
	if !normalizeImdbRegex.IsMatch(imdbID) {
		return ""
	}
	if len(imdbID) > 2 {
		digits := strings.TrimPrefix(imdbID, "tt")
		for len(digits) < 7 {
			digits = "0" + digits
		}
		return "tt" + digits
	}
	return ""
}

// CleanMovieTitle normalizes a movie title for fuzzy/canonical title matching.
func CleanMovieTitle(title string) string {
	if strings.TrimSpace(title) == "" {
		return title
	}
	if _, err := strconv.ParseInt(title, 10, 64); err == nil {
		return title
	}
	cleaned := normalizeRegex.ReplaceAll(title, "")
	cleaned = strings.ToLower(cleaned)
	cleaned = replaceGermanUmlauts(cleaned)
	return removeAccent(cleaned)
}

// NormalizeMovieTitle strips special episode words and punctuation and collapses whitespace.
func NormalizeMovieTitle(title string) string {
	title = specialEpisodeWordRegex.ReplaceAll(title, "")
	title = punctuationRegex.ReplaceAll(title, " ")
	title = duplicateSpacesRegex.ReplaceAll(title, " ")
	return strings.ToLower(strings.TrimSpace(title))
}

// NormalizeTitle strips punctuation, leading articles, duplicate spaces, and special characters.
func NormalizeTitle(title string) string {
	title = punctuationRegex.ReplaceAll(title, "")
	title = articleWordRegex.ReplaceAll(title, "")
	title = duplicateSpacesRegex.ReplaceAll(title, " ")
	title = specialCharRegex.ReplaceAll(title, "")
	return strings.ToLower(strings.TrimSpace(title))
}

// SimplifyTitle strips characters invalid for Custom Format / release matching (`< > ? * |` and preceding whitespace).
func SimplifyTitle(title string) string {
	return simpleReleaseTitleRegex.ReplaceAll(title, "")
}

// ParseHardcodedSubs extracts hardcoded subtitle markers (e.g. "KORSUB", "Generic Hardcoded Subs") from title.
func ParseHardcodedSubs(title string) string {
	matches := hardcodedSubsRegex.FindAll(title)
	if len(matches) == 0 {
		return ""
	}
	last := matches[len(matches)-1]
	if val, ok := groupValue(last, "hcsub"); ok {
		return val
	}
	if _, ok := groupValue(last, "hc"); ok {
		return "Generic Hardcoded Subs"
	}
	return ""
}

// HasMultipleLanguages reports whether title contains a multi-language marker.
func HasMultipleLanguages(title string) bool {
	return multiRegex.IsMatch(title)
}

func parseMovieMatch(m *regexp2.Match) *domain.ParsedMovieInfo {
	titleVal, ok := groupValue(m, "title")
	if !ok || titleVal == "(" {
		return nil
	}

	movieName := strings.ReplaceAll(titleVal, "_", " ")
	movieName = normalizeAlternativeTitleRegex.ReplaceAll(movieName, " AKA ")
	movieName = strings.TrimSpace(requestInfoRegex.ReplaceAll(movieName, ""))

	parts := strings.Split(movieName, ".")
	var builder strings.Builder
	previousAcronym := false

	for n, part := range parts {
		nextPart := ""
		if len(parts) >= n+2 {
			nextPart = parts[n+1]
		}

		_, partIsInt := strconv.Atoi(part)
		_, nextIsInt := strconv.Atoi(nextPart)
		lowerPart := strings.ToLower(part)

		if len(part) == 1 && lowerPart != "a" && partIsInt != nil &&
			(previousAcronym || n < len(parts)-1) &&
			(previousAcronym || len(nextPart) != 1 || nextIsInt != nil) {
			builder.WriteString(part)
			builder.WriteByte('.')
			previousAcronym = true
		} else if lowerPart == "a" && (previousAcronym || len(nextPart) == 1) {
			builder.WriteString(part)
			builder.WriteByte('.')
			previousAcronym = true
		} else if lowerPart == "dr" {
			builder.WriteString(part)
			builder.WriteByte('.')
			previousAcronym = true
		} else {
			if previousAcronym {
				builder.WriteByte(' ')
				previousAcronym = false
			}
			builder.WriteString(part)
			builder.WriteByte(' ')
		}
	}

	movieName = strings.TrimSpace(builder.String())

	year := 0
	if yearVal, ok := groupValue(m, "year"); ok {
		if y, err := strconv.Atoi(yearVal); err == nil {
			year = y
		}
	}

	result := &domain.ParsedMovieInfo{
		Year: year,
	}

	if edVal, ok := groupValue(m, "edition"); ok {
		result.Edition = strings.ReplaceAll(edVal, ".", " ")
	}

	movieTitles := []string{movieName}
	unbracketedName := bracketedAlternativeTitleRegex.ReplaceAll(movieName, "$1 AKA $2")
	if alts, err := alternativeTitleRegex.Split(unbracketedName); err == nil {
		for _, alt := range alts {
			if strings.TrimSpace(alt) != "" && alt != movieName {
				movieTitles = append(movieTitles, alt)
			}
		}
	}
	result.MovieTitles = movieTitles

	return result
}

func stripMatchesTracked(s string, srcIdx []int, re *Regex, shouldStrip func(*regexp2.Match) bool) (string, []int) {
	matches := re.FindAll(s)
	if len(matches) == 0 {
		return s, srcIdx
	}

	runes := []rune(s)
	outRunes := make([]rune, 0, len(runes))
	outIdx := make([]int, 0, len(srcIdx))
	cursor := 0
	for _, m := range matches {
		if m.Index < cursor || m.Index+m.Length > len(runes) {
			continue
		}
		if shouldStrip != nil && !shouldStrip(m) {
			continue
		}
		outRunes = append(outRunes, runes[cursor:m.Index]...)
		outIdx = append(outIdx, srcIdx[cursor:m.Index]...)
		cursor = m.Index + m.Length
	}
	outRunes = append(outRunes, runes[cursor:]...)
	outIdx = append(outIdx, srcIdx[cursor:]...)
	return string(outRunes), outIdx
}

func validateBeforeParsing(title string) bool {
	lower := strings.ToLower(title)
	if strings.Contains(lower, "password") && strings.Contains(lower, "yenc") {
		return false
	}

	hasAlnum := false
	for _, r := range title {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlnum = true
			break
		}
	}
	if !hasAlnum {
		return false
	}

	noExt := removeFileExtension(title)
	for _, re := range rejectHashedReleasesRegex {
		if re.IsMatch(noExt) {
			return false
		}
	}

	return true
}

func getSubGroup(m *regexp2.Match) string {
	val, ok := groupValue(m, "subgroup")
	if !ok {
		return ""
	}
	return val
}

func getReleaseHash(m *regexp2.Match) string {
	val, ok := groupValue(m, "hash")
	if !ok {
		return ""
	}
	trimmed := strings.Trim(val, "[]")
	if trimmed == "1280x720" {
		return ""
	}
	return trimmed
}

func replaceGermanUmlauts(s string) string {
	r := strings.NewReplacer(
		"ä", "ae",
		"ö", "oe",
		"ü", "ue",
		"Ä", "Ae",
		"Ö", "Oe",
		"Ü", "Ue",
		"ß", "ss",
	)
	return r.Replace(s)
}

func removeAccent(s string) string {
	nfd := norm.NFD.String(s)
	var b strings.Builder
	b.Grow(len(nfd))
	for _, r := range nfd {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return norm.NFC.String(b.String())
}

func splitPathParts(p string) (dirName, fileName, ext string) {
	lastSlash := strings.LastIndexAny(p, `/\`)
	if lastSlash == -1 {
		fileName = p
	} else {
		fileName = p[lastSlash+1:]
		dirPath := strings.TrimRight(p[:lastSlash], `/\`)
		if dirPath != "" {
			dirSlash := strings.LastIndexAny(dirPath, `/\`)
			if dirSlash == -1 {
				dirName = dirPath
			} else {
				dirName = dirPath[dirSlash+1:]
			}
		}
	}
	ext = standardPathExtension(fileName)
	return dirName, fileName, ext
}
