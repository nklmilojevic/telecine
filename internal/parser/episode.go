package parser

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
	"golang.org/x/text/unicode/norm"
)

// ReleaseType classifies a TV release by episode/season granularity.
type ReleaseType int

const (
	ReleaseTypeUnknown         ReleaseType = 0
	ReleaseTypeSingleEpisode   ReleaseType = 1
	ReleaseTypeMultiEpisode    ReleaseType = 2
	ReleaseTypeSeasonPack      ReleaseType = 3
	ReleaseTypeMultiSeasonPack ReleaseType = 4
)

// String returns the canonical Sonarr ReleaseType name.
func (rt ReleaseType) String() string {
	switch rt {
	case ReleaseTypeSingleEpisode:
		return "SingleEpisode"
	case ReleaseTypeMultiEpisode:
		return "MultiEpisode"
	case ReleaseTypeSeasonPack:
		return "SeasonPack"
	case ReleaseTypeMultiSeasonPack:
		return "MultiSeasonPack"
	default:
		return "Unknown"
	}
}

// SeriesTitleInfo captures parsed series title components and optional year.
type SeriesTitleInfo struct {
	Title            string   `json:"title"`
	TitleWithoutYear string   `json:"titleWithoutYear"`
	Year             int      `json:"year"`
	AllTitles        []string `json:"allTitles,omitempty"`
}

// EpisodeParseResult holds a parsed domain.ParsedEpisodeInfo together with
// Sonarr-specific metadata (full SeasonNumbers list, SeriesTitleInfo, IsSeasonTitle).
type EpisodeParseResult struct {
	Episode         *domain.ParsedEpisodeInfo
	QualityDetails  QualityParseResult
	SeasonNumbers   []int
	SeriesTitleInfo SeriesTitleInfo
	IsSeasonTitle   bool
}

// Quality returns the parsed quality model (convenience helper).
func (r *EpisodeParseResult) Quality() domain.QualityModel {
	if r == nil || r.Episode == nil {
		return domain.QualityModel{}
	}
	return r.Episode.Quality
}

var episodeMediaFileExtensions = map[string]domain.Quality{
	".mkv":  domain.QualityHDTV720p,
	".mk3d": domain.QualityWEBDL720p,
	".ts":   domain.QualityHDTV720p,
	".wtv":  domain.QualityHDTV720p,
}

var numberWords = map[string]int{
	"zero":  0,
	"one":   1,
	"two":   2,
	"three": 3,
	"four":  4,
	"five":  5,
	"six":   6,
	"seven": 7,
	"eight": 8,
	"nine":  9,
}

var shortMonths = map[string]int{
	"jan": 1,
	"feb": 2,
	"mar": 3,
	"apr": 4,
	"may": 5,
	"jun": 6,
	"jul": 7,
	"aug": 8,
	"sep": 9,
	"oct": 10,
	"nov": 11,
	"dec": 12,
}

var seriesDiacriticReplacer = strings.NewReplacer(
	"ð", "d",
	"Ð", "D",
	"þ", "th",
	"Þ", "Th",
	"ø", "o",
	"Ø", "O",
	"æ", "ae",
	"Æ", "Ae",
	"œ", "oe",
	"Œ", "Oe",
	"ł", "l",
	"Ł", "L",
	"đ", "d",
	"Đ", "D",
	"ß", "ss",
	"ı", "i",
)

// ParseEpisodeTitle parses structured TV episode or season-pack metadata from a release title or filename.
// Returns nil when the title cannot be parsed or matches a rejected hashed/crap pattern.
func ParseEpisodeTitle(title string) *domain.ParsedEpisodeInfo {
	res := ParseEpisodeTitleDetailed(title)
	if res == nil {
		return nil
	}
	return res.Episode
}

// ParseEpisodeTitleDetailed parses a TV release title and returns full Sonarr metadata
// including SeasonNumbers, SeriesTitleInfo, and IsSeasonTitle.
func ParseEpisodeTitleDetailed(title string) *EpisodeParseResult {
	return parseEpisodeTitleAt(title, time.Now())
}

// ParseEpisodePath parses structured TV episode metadata from a full file path,
// falling back to folder+filename and folder-name parsing as in Sonarr's Parser.ParsePath.
func ParseEpisodePath(path string) *domain.ParsedEpisodeInfo {
	res := ParseEpisodePathDetailed(path)
	if res == nil {
		return nil
	}
	return res.Episode
}

// ParseEpisodePathDetailed parses a full file path and returns full Sonarr metadata.
func ParseEpisodePathDetailed(path string) *EpisodeParseResult {
	dirName, fileName, ext := splitPathParts(path)

	for _, rep := range episodePathPreSubstitutionRegex {
		if updated, ok := rep.TryReplace(fileName); ok {
			fileName = updated
		}
	}

	result := ParseEpisodeTitleDetailed(fileName)

	// Parse using the folder and file separately, combining if both match.
	if epMatch := simpleEpisodeNumberRegex.FindMatch(fileName); epMatch != nil &&
		dirName != "" &&
		(result == nil || result.Episode.IsMiniSeries || len(result.Episode.AbsoluteEpisodeNumbers) > 0) {
		if seasonMatch := seasonFolderRegex.FindMatch(dirName); seasonMatch != nil {
			if seasonStr, ok := groupValue(seasonMatch, "season"); ok {
				epCaps := epMatch.GroupByName("episode").Captures
				if len(epCaps) > 0 {
					first, err1 := parseNumber(epCaps[0].String())
					last, err2 := parseNumber(epCaps[len(epCaps)-1].String())
					if err1 == nil && err2 == nil {
						pathTitle := fmt.Sprintf("S%sE%02d", seasonStr, first)
						if first != last {
							pathTitle += fmt.Sprintf("-E%02d", last)
						}
						if rem, ok := groupValue(epMatch, "remaining"); ok {
							pathTitle += " " + rem
						}
						return ParseEpisodeTitleDetailed(pathTitle)
					}
				}
			}
		}
	}

	fileNoExt := strings.TrimSuffix(fileName, ext)
	if result == nil && dirName != "" {
		if number, err := strconv.Atoi(fileNoExt); err == nil {
			dirResult := ParseEpisodeTitleDetailed(dirName)
			if dirResult != nil {
				if containsInt(dirResult.Episode.AbsoluteEpisodeNumbers, number) {
					dirResult.Episode.AbsoluteEpisodeNumbers = []int{number}
					result = dirResult
				} else if containsInt(dirResult.Episode.EpisodeNumbers, number) {
					dirResult.Episode.EpisodeNumbers = []int{number}
					result = dirResult
				}
			}
		}
	}

	if result == nil && dirName != "" {
		result = ParseEpisodeTitleDetailed(dirName + " " + fileName)
	}

	if result == nil && dirName != "" {
		result = ParseEpisodeTitleDetailed(dirName + ext)
	}

	return result
}

// ParseSeasonTitle parses an anime season pack named after the season's own title
// without explicit season or episode numbers.
func ParseSeasonTitle(title string) *EpisodeParseResult {
	releaseTitle := removeFileExtension(title)
	if animeSpecialMarkerRegex.IsMatch(releaseTitle) {
		return nil
	}

	seriesTitle := animeSeasonReleaseMetadataRegex.ReplaceAll(releaseTitle, " ")
	seriesTitle = duplicateSpacesRegex.ReplaceAll(seriesTitle, " ")
	seriesTitle = strings.TrimSpace(seriesTitle)

	if seriesTitle == "" || strings.ContainsAny(seriesTitle, "[](){}") {
		return nil
	}

	qualityRes := parseEpisodeQualityWithSources(title)
	langs := ParseLanguages(releaseTitle)
	rlsGroup := parseEpisodeReleaseGroup(releaseTitle)

	ep := &domain.ParsedEpisodeInfo{
		SeriesTitle:      seriesTitle,
		SeriesTitleClean: CleanSeriesTitle(seriesTitle),
		ReleaseTitle:     releaseTitle,
		FullSeason:       true,
		Quality:          qualityRes.Model,
		Languages:        langs,
		ReleaseGroup:     rlsGroup,
	}
	ep.IsPossibleSpecialEpisode = ComputeIsPossibleSpecialEpisode(ep, nil)

	return &EpisodeParseResult{
		Episode:        ep,
		QualityDetails: qualityRes,
		SeriesTitleInfo: SeriesTitleInfo{
			Title:            seriesTitle,
			TitleWithoutYear: seriesTitle,
		},
		IsSeasonTitle: true,
	}
}

// ParseSeriesName extracts the series title from a release title, falling back to CleanSeriesTitle.
func ParseSeriesName(title string) string {
	if res := ParseEpisodeTitleDetailed(title); res != nil {
		return res.Episode.SeriesTitle
	}
	return CleanSeriesTitle(title)
}

// ParseSeriesTitleFromPath extracts the series title from a file path using ParseEpisodePath,
// falling back to the directory or filename stem if unparseable.
func ParseSeriesTitleFromPath(path string) string {
	if res := ParseEpisodePath(path); res != nil && res.SeriesTitle != "" {
		return res.SeriesTitle
	}
	dirName, fileName, ext := splitPathParts(path)
	if dirName != "" {
		return ParseSeriesName(dirName)
	}
	return ParseSeriesName(strings.TrimSuffix(fileName, ext))
}

// ParseSeasonFolder extracts a season number from a season folder name.
func ParseSeasonFolder(folderName string) (int, bool) {
	if m := seasonFolderRegex.FindMatch(folderName); m != nil {
		if s, ok := groupValue(m, "season"); ok {
			if n, err := parseNumber(s); err == nil {
				return n, true
			}
		}
	}

	if info := ParseEpisodeTitleDetailed(folderName); info != nil &&
		info.Episode.FullSeason &&
		len(info.SeasonNumbers) == 1 {
		return info.SeasonNumbers[0], true
	}

	return 0, false
}

// CleanSeriesTitle normalizes a series title for fuzzy/canonical matching per Sonarr's CleanSeriesTitle.
func CleanSeriesTitle(title string) string {
	if strings.TrimSpace(title) == "" {
		return title
	}
	if _, err := strconv.ParseInt(title, 10, 64); err == nil {
		return title
	}

	title = percentRegex.ReplaceAll(title, "percent")
	cleaned := episodeNormalizeRegex.Replace(title)
	cleaned = strings.ToLower(cleaned)
	return removeSeriesDiacritics(cleaned)
}

// NormalizeEpisodeTitle normalizes an episode title per Sonarr's NormalizeEpisodeTitle.
func NormalizeEpisodeTitle(title string) string {
	for _, re := range specialEpisodeTitleRegex {
		if m := re.FindMatch(title); m != nil {
			if epTitle, ok := groupValue(m, "episodetitle"); ok {
				title = epTitle
				break
			}
		}
	}

	title = partRegex.ReplaceAll(title, "")
	title = punctuationRegex.ReplaceAll(title, " ")
	title = duplicateSpacesRegex.ReplaceAll(title, " ")
	return strings.ToLower(strings.TrimSpace(title))
}

// ValidateForSeriesType validates whether parsed episode info is compatible with a series type.
func ValidateForSeriesType(info *domain.ParsedEpisodeInfo, series domain.Series) bool {
	if info == nil {
		return false
	}
	if info.IsDaily && series.SeriesType == domain.SeriesTypeStandard {
		return false
	}
	return true
}

// ComputeIsPossibleSpecialEpisode mirrors Sonarr's ParsedEpisodeInfo.IsPossibleSpecialEpisode logic.
func ComputeIsPossibleSpecialEpisode(info *domain.ParsedEpisodeInfo, seasonNumbers []int) bool {
	if info == nil {
		return false
	}
	firstSeason := -1
	if len(seasonNumbers) > 0 {
		firstSeason = seasonNumbers[0]
	}

	noAirDate := strings.TrimSpace(info.AirDate) == ""
	noSeriesTitle := strings.TrimSpace(info.SeriesTitle) == ""

	return ((noAirDate && noSeriesTitle && (len(info.EpisodeNumbers) == 0 || firstSeason == 0)) ||
		(!noSeriesTitle && info.Special)) ||
		(len(info.EpisodeNumbers) == 1 && info.EpisodeNumbers[0] == 0)
}

// IsPossibleSceneSeasonSpecial mirrors Sonarr's ParsedEpisodeInfo.IsPossibleSceneSeasonSpecial.
func IsPossibleSceneSeasonSpecial(info *domain.ParsedEpisodeInfo, seasonNumbers ...int) bool {
	if info == nil {
		return false
	}
	firstSeason := info.SeasonNumber
	if len(seasonNumbers) > 0 {
		firstSeason = seasonNumbers[0]
	}
	return firstSeason != 0 && len(info.EpisodeNumbers) == 1 && info.EpisodeNumbers[0] == 0
}

// EpisodeReleaseType returns the ReleaseType classification for a ParsedEpisodeInfo.
func EpisodeReleaseType(info *domain.ParsedEpisodeInfo) ReleaseType {
	if info == nil {
		return ReleaseTypeUnknown
	}
	if len(info.EpisodeNumbers) > 1 || len(info.AbsoluteEpisodeNumbers) > 1 {
		return ReleaseTypeMultiEpisode
	}
	if len(info.EpisodeNumbers) == 1 || len(info.AbsoluteEpisodeNumbers) == 1 {
		return ReleaseTypeSingleEpisode
	}
	if info.FullSeason {
		if info.IsMultiSeason {
			return ReleaseTypeMultiSeasonPack
		}
		return ReleaseTypeSeasonPack
	}
	return ReleaseTypeUnknown
}

// FormatSeasonNumbers formats a slice of season numbers matching Sonarr's SeasonNumbersFormatter.
func FormatSeasonNumbers(seasonNumbers []int, twoDigit bool) string {
	if len(seasonNumbers) == 0 {
		return ""
	}
	seen := make(map[int]struct{}, len(seasonNumbers))
	seasons := make([]int, 0, len(seasonNumbers))
	for _, s := range seasonNumbers {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			seasons = append(seasons, s)
		}
	}
	sort.Ints(seasons)

	fmtNum := func(n int) string {
		if twoDigit {
			return fmt.Sprintf("%02d", n)
		}
		return strconv.Itoa(n)
	}

	if len(seasons) == 1 {
		return "Season " + fmtNum(seasons[0])
	}
	if seasons[len(seasons)-1]-seasons[0]+1 == len(seasons) {
		return fmt.Sprintf("Seasons %s-%s", fmtNum(seasons[0]), fmtNum(seasons[len(seasons)-1]))
	}
	parts := make([]string, len(seasons))
	for i, s := range seasons {
		parts[i] = fmtNum(s)
	}
	return "Seasons " + strings.Join(parts, ", ")
}

// FormatEpisodeInfo formats a ParsedEpisodeInfo matching Sonarr's ParsedEpisodeInfo.ToString().
func FormatEpisodeInfo(info *domain.ParsedEpisodeInfo, seasonNumbers ...int) string {
	if info == nil {
		return ""
	}
	seasons := seasonNumbers
	if len(seasons) == 0 && (info.SeasonNumber > 0 || len(info.EpisodeNumbers) > 0) {
		seasons = []int{info.SeasonNumber}
	}

	firstSeason := 0
	if len(seasons) > 0 {
		firstSeason = seasons[0]
	}

	episodeString := "[Unknown Episode]"
	switch {
	case info.IsDaily && len(info.EpisodeNumbers) == 0:
		episodeString = info.AirDate
	case info.FullSeason:
		if len(seasons) > 0 {
			episodeString = FormatSeasonNumbers(seasons, true)
		} else {
			episodeString = "[Unknown Season]"
		}
	case len(info.EpisodeNumbers) > 0:
		eps := make([]string, len(info.EpisodeNumbers))
		for i, e := range info.EpisodeNumbers {
			eps[i] = fmt.Sprintf("%02d", e)
		}
		episodeString = fmt.Sprintf("S%02dE%s", firstSeason, strings.Join(eps, "-"))
	case len(info.AbsoluteEpisodeNumbers) > 0:
		eps := make([]string, len(info.AbsoluteEpisodeNumbers))
		for i, e := range info.AbsoluteEpisodeNumbers {
			eps[i] = fmt.Sprintf("%03d", e)
		}
		episodeString = strings.Join(eps, "-")
	case info.Special:
		if firstSeason != 0 {
			episodeString = fmt.Sprintf("[Unknown Season %02d Special]", firstSeason)
		} else {
			episodeString = "[Unknown Special]"
		}
	}

	return fmt.Sprintf("%s - %s %s", info.SeriesTitle, episodeString, info.Quality.Quality.Name)
}

// ReplaceInvalidUnicode strips invalid XML/UTF-16 characters matching Sonarr's XmlCleaner.ReplaceUnicode.
func ReplaceInvalidUnicode(content string) string {
	return replaceInvalidUnicodeRegex.ReplaceAll(content, "")
}

func parseEpisodeTitleAt(title string, now time.Time) *EpisodeParseResult {
	if !validateEpisodeBeforeParsing(title) {
		return nil
	}

	if episodeReversedTitleRegex.IsMatch(title) {
		noExt := removeFileExtension(title)
		runes := []rune(noExt)
		for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
			runes[i], runes[j] = runes[j], runes[i]
		}
		title = string(runes) + title[len(noExt):]
	}

	releaseTitle := removeFileExtension(title)
	releaseTitle = strings.ReplaceAll(releaseTitle, "【", "[")
	releaseTitle = strings.ReplaceAll(releaseTitle, "】", "]")

	for _, rep := range episodePreSubstitutionRegex {
		if updated, ok := rep.TryReplace(releaseTitle); ok {
			releaseTitle = updated
		}
	}

	simpleTitle := simpleEpisodeTitleRegex.Replace(releaseTitle)
	simpleTitle = websitePrefixRegex.Replace(simpleTitle)
	simpleTitle = websitePostfixRegex.Replace(simpleTitle)
	simpleTitle = cleanTorrentSuffixRegex.Replace(simpleTitle)

	simpleTitle = cleanQualityBracketsRegex.ReplaceAllFunc(simpleTitle, func(m regexp2.Match) string {
		if parseQualityName(m.String()).Model.Quality.ID != domain.QualityUnknown.ID {
			return ""
		}
		return m.String()
	})

	if m := sixDigitAirDateRegex.FindMatch(simpleTitle); m != nil {
		airYear, okY := groupValue(m, "airyear")
		airMonth, okM := groupValue(m, "airmonth")
		airDay, okD := groupValue(m, "airday")
		airDateVal, okFull := groupValue(m, "airdate")
		if okY && okM && okD && okFull && (airMonth != "00" || airDay != "00") {
			fixedDate := fmt.Sprintf("20%s.%s.%s", airYear, airMonth, airDay)
			simpleTitle = strings.Replace(simpleTitle, airDateVal, fixedDate, 1)
		}
	}

	for _, re := range reportEpisodeTitleRegex {
		matches := re.FindAll(simpleTitle)
		if len(matches) == 0 {
			continue
		}

		res, invalidDate := parseEpisodeMatchCollection(matches, releaseTitle, simpleTitle, now)
		if invalidDate {
			break
		}
		if res == nil {
			continue
		}

		ep := res.Episode
		if ep.FullSeason && containsIgnoreCase(ep.ReleaseTokens, "Special") {
			ep.FullSeason = false
			ep.Special = true
		}

		ep.Languages = ParseLanguages(ep.ReleaseTokens)
		res.QualityDetails = parseEpisodeQualityWithSources(title)
		ep.Quality = res.QualityDetails.Model
		ep.ReleaseGroup = parseEpisodeReleaseGroup(releaseTitle)

		if subGroup := getSubGroup(matches[0]); strings.TrimSpace(subGroup) != "" {
			ep.ReleaseGroup = subGroup
		}

		ep.ReleaseHash = getEpisodeReleaseHash(matches[0])
		ep.IsPossibleSpecialEpisode = ComputeIsPossibleSpecialEpisode(ep, res.SeasonNumbers)

		return res
	}

	return nil
}

func parseEpisodeMatchCollection(matches []*regexp2.Match, releaseTitle, simpleTitle string, now time.Time) (res *EpisodeParseResult, invalidDate bool) {
	firstMatch := matches[0]
	rawTitle, _ := groupValue(firstMatch, "title")
	seriesName := strings.ReplaceAll(rawTitle, ".", " ")
	seriesName = strings.ReplaceAll(seriesName, "_", " ")
	seriesName = strings.Trim(requestInfoRegex.ReplaceAll(seriesName, ""), " ")

	airYearStr, _ := groupValue(firstMatch, "airyear")
	airYear, _ := strconv.Atoi(airYearStr)

	lastSeasonEpisodeIdx := 0
	if titleGroup := firstMatch.GroupByName("title"); titleGroup != nil && len(titleGroup.Captures) > 0 {
		lastSeasonEpisodeIdx = titleGroup.Index + titleGroup.Length
	}

	ep := &domain.ParsedEpisodeInfo{
		ReleaseTitle:       releaseTitle,
		SimpleReleaseTitle: simpleReleaseTitleRegex.ReplaceAll(releaseTitle, ""),
	}
	var seasonNumbers []int

	if airYear < 1900 {
		seasonNumbers = []int{0}

		for _, m := range matches {
			epGrp := m.GroupByName("episode")
			var epCaps []regexp2.Capture
			if epGrp != nil {
				epCaps = epGrp.Captures
			}

			absGrp := m.GroupByName("absoluteepisode")
			var absCaps []regexp2.Capture
			if absGrp != nil {
				absCaps = absGrp.Captures
			}

			if len(epCaps) > 0 {
				first, err1 := parseNumber(epCaps[0].String())
				last, err2 := parseNumber(epCaps[len(epCaps)-1].String())
				if err1 != nil || err2 != nil || first > last {
					return nil, false
				}

				ep.EpisodeNumbers = intRange(first, last)
				lastEnd := epCaps[len(epCaps)-1].Index + epCaps[len(epCaps)-1].Length
				if lastEnd > lastSeasonEpisodeIdx {
					lastSeasonEpisodeIdx = lastEnd
				}

				if _, ok := groupValue(m, "special"); ok {
					ep.Special = true
				}
				if _, ok := groupValue(m, "splitepisode"); ok {
					ep.IsSplitEpisode = true
				}
			}

			if len(absCaps) > 0 {
				first, err1 := parseDecimal(absCaps[0].String())
				last, err2 := parseDecimal(absCaps[len(absCaps)-1].String())
				if err1 != nil || err2 != nil || first > last {
					return nil, false
				}

				if math.Mod(first, 1) != 0 || math.Mod(last, 1) != 0 {
					if len(absCaps) != 1 {
						return nil, false
					}
					ep.SpecialAbsoluteEpisodeNumbers = []float64{first}
					ep.Special = true
					end := absCaps[0].Index + absCaps[0].Length
					if end > lastSeasonEpisodeIdx {
						lastSeasonEpisodeIdx = end
					}
				} else {
					ep.AbsoluteEpisodeNumbers = intRange(int(first), int(last))
					if _, ok := groupValue(m, "special"); ok {
						ep.Special = true
					}
					lastEnd := absCaps[len(absCaps)-1].Index + absCaps[len(absCaps)-1].Length
					if lastEnd > lastSeasonEpisodeIdx {
						lastSeasonEpisodeIdx = lastEnd
					}
				}
			}

			if len(epCaps) == 0 && len(absCaps) == 0 {
				if extrasVal, ok := groupValue(firstMatch, "extras"); ok && strings.TrimSpace(extrasVal) != "" {
					ep.IsSeasonExtra = true
				}
				if seasonPartStr, ok := groupValue(firstMatch, "seasonpart"); ok && strings.TrimSpace(seasonPartStr) != "" {
					if sp, err := strconv.Atoi(seasonPartStr); err == nil {
						ep.SeasonPart = sp
						ep.IsPartialSeason = true
					}
				} else if _, ok := groupValue(firstMatch, "special"); ok {
					ep.Special = true
				} else {
					ep.FullSeason = true
				}
			}

			if len(epCaps) == 2 {
				if epCount, ok := groupValue(firstMatch, "episodecount"); ok && epCaps[len(epCaps)-1].String() == epCount {
					ep.EpisodeNumbers = nil
					ep.FullSeason = true
				}
			}
		}

		var seasons []int
		if seasonGrp := firstMatch.GroupByName("season"); seasonGrp != nil {
			for _, c := range seasonGrp.Captures {
				if s, err := strconv.Atoi(c.String()); err == nil {
					seasons = append(seasons, s)
					end := c.Index + c.Length
					if end > lastSeasonEpisodeIdx {
						lastSeasonEpisodeIdx = end
					}
				}
			}
		}

		distinctSeasons := distinctSortedInts(seasons)
		switch {
		case len(distinctSeasons) == 1 || len(distinctSeasons) > 2:
			seasonNumbers = distinctSeasons
		case len(distinctSeasons) == 2:
			seasonNumbers = intRange(distinctSeasons[0], distinctSeasons[len(distinctSeasons)-1])
		case len(ep.AbsoluteEpisodeNumbers) == 0 && len(ep.EpisodeNumbers) > 0:
			seasonNumbers = []int{1}
			ep.IsMiniSeries = true
		}
	} else {
		var airMonth, airDay int

		ambMonthStr, okAmbM := groupValue(firstMatch, "ambiguousairmonth")
		ambDayStr, okAmbD := groupValue(firstMatch, "ambiguousairday")
		if okAmbM && okAmbD {
			ambM, _ := strconv.Atoi(ambMonthStr)
			ambD, _ := strconv.Atoi(ambDayStr)
			if ambD <= 12 && ambM <= 12 {
				return nil, true
			}
			airMonth = ambM
			airDay = ambD
		} else if shortMonthVal, okShort := groupValue(firstMatch, "shortairmonth"); okShort {
			mNum, ok := shortMonths[strings.ToLower(shortMonthVal)]
			if !ok {
				return nil, true
			}
			airMonth = mNum
			dayStr, _ := groupValue(firstMatch, "airday")
			airDay, _ = strconv.Atoi(dayStr)
		} else {
			mStr, _ := groupValue(firstMatch, "airmonth")
			dStr, _ := groupValue(firstMatch, "airday")
			airMonth, _ = strconv.Atoi(mStr)
			airDay, _ = strconv.Atoi(dStr)
		}

		if airMonth > 12 {
			airDay, airMonth = airMonth, airDay
		}

		airDate := time.Date(airYear, time.Month(airMonth), airDay, 0, 0, 0, 0, time.UTC)
		if airDate.Year() != airYear || int(airDate.Month()) != airMonth || airDate.Day() != airDay {
			return nil, true
		}

		futureLimit := now.AddDate(0, 0, 14)
		futureLimitDate := time.Date(futureLimit.Year(), futureLimit.Month(), futureLimit.Day(), 0, 0, 0, 0, time.UTC)
		if airDate.After(futureLimitDate) {
			return nil, true
		}

		minDate := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
		titleYear, _ := groupValue(firstMatch, "titleyear")
		if airDate.Before(minDate) && strings.TrimSpace(titleYear) == "" {
			return nil, true
		}

		for _, grpName := range []string{"airyear", "airmonth", "airday"} {
			if g := firstMatch.GroupByName(grpName); g != nil && len(g.Captures) > 0 {
				end := g.Index + g.Length
				if end > lastSeasonEpisodeIdx {
					lastSeasonEpisodeIdx = end
				}
			}
		}

		seasonNumbers = []int{0}
		ep.AirDate = airDate.Format("2006-01-02")
		ep.IsDaily = true

		if partVal, ok := groupValue(firstMatch, "part"); ok {
			if p, err := strconv.Atoi(partVal); err == nil {
				ep.DailyPart = &p
			}
		}
	}

	simpleRunes := []rune(simpleTitle)
	if lastSeasonEpisodeIdx >= 0 && lastSeasonEpisodeIdx <= len(simpleRunes) {
		ep.ReleaseTokens = string(simpleRunes[lastSeasonEpisodeIdx:])
	} else {
		ep.ReleaseTokens = simpleTitle
	}

	ep.SeriesTitle = seriesName
	ep.SeriesTitleClean = CleanSeriesTitle(seriesName)
	if len(seasonNumbers) > 0 {
		ep.SeasonNumber = seasonNumbers[0]
	}
	ep.IsMultiSeason = len(seasonNumbers) > 1
	ep.IsAbsoluteNumbering = len(ep.AbsoluteEpisodeNumbers) > 0

	titleInfo := getSeriesTitleInfo(seriesName, firstMatch)

	return &EpisodeParseResult{
		Episode:         ep,
		SeasonNumbers:   seasonNumbers,
		SeriesTitleInfo: titleInfo,
	}, false
}

func getSeriesTitleInfo(title string, firstMatch *regexp2.Match) SeriesTitleInfo {
	info := SeriesTitleInfo{
		Title: title,
	}

	if m := yearInTitleRegex.FindMatch(title); m != nil {
		info.TitleWithoutYear, _ = groupValue(m, "title")
		if yearStr, ok := groupValue(m, "year"); ok {
			info.Year, _ = strconv.Atoi(yearStr)
		}
	} else {
		info.TitleWithoutYear = title
	}

	if mc := titleComponentsRegex.FindMatch(info.TitleWithoutYear); mc != nil {
		if g := mc.GroupByName("title"); g != nil && len(g.Captures) > 0 {
			all := make([]string, len(g.Captures))
			for i, c := range g.Captures {
				all[i] = c.String()
			}
			info.AllTitles = all
		}
	} else if firstMatch != nil {
		if g := firstMatch.GroupByName("title"); g != nil && len(g.Captures) > 1 {
			all := make([]string, len(g.Captures))
			for i, c := range g.Captures {
				s := strings.ReplaceAll(c.String(), ".", " ")
				s = strings.ReplaceAll(s, "_", " ")
				all[i] = s
			}
			info.AllTitles = all
		}
	}

	return info
}

func validateEpisodeBeforeParsing(title string) bool {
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
	for _, re := range episodeRejectHashedReleasesRegex {
		if re.IsMatch(noExt) {
			return false
		}
	}
	for _, re := range seasonFolderExactRegexes {
		if re.IsMatch(noExt) {
			return false
		}
	}

	return true
}

func parseEpisodeQualityWithSources(name string) QualityParseResult {
	if strings.TrimSpace(name) == "" {
		return QualityParseResult{
			Model:                     domain.NewQualityModel(domain.QualityUnknown, domain.NewRevision()),
			SourceDetectionSource:     QualityDetectionUnknown,
			ResolutionDetectionSource: QualityDetectionUnknown,
			ModifierDetectionSource:   QualityDetectionUnknown,
			RevisionDetectionSource:   QualityDetectionUnknown,
		}
	}

	trimmed := strings.TrimSpace(name)
	result := parseQualityName(trimmed)

	if result.Model.Quality.ID == domain.QualityUnknown.ID && !strings.ContainsRune(trimmed, '\x00') {
		ext := strings.ToLower(standardPathExtension(trimmed))
		if q, ok := episodeMediaFileExtensions[ext]; ok {
			result.Model.Quality = q
		} else {
			result.Model.Quality = qualityForExtension(ext)
		}
		result.SourceDetectionSource = QualityDetectionExtension
		result.ResolutionDetectionSource = QualityDetectionExtension
		result.ModifierDetectionSource = QualityDetectionExtension
	}

	return result
}

func parseEpisodeReleaseGroup(title string) string {
	title = strings.TrimSpace(title)
	title = removeFileExtension(title)

	for _, rep := range episodePreSubstitutionRegex {
		if updated, ok := rep.TryReplace(title); ok {
			title = updated
			break
		}
	}

	title = websitePrefixRegex.Replace(title)
	title = cleanTorrentSuffixRegex.Replace(title)

	if m := animeReleaseGroupRegex.FindMatch(title); m != nil {
		if subgroup, ok := groupValue(m, "subgroup"); ok {
			return subgroup
		}
	}

	title = episodeCleanReleaseGroupRegex.Replace(title)

	if matches := episodeExceptionReleaseGroupRegex.FindAll(title); len(matches) > 0 {
		last := matches[len(matches)-1]
		if grp, ok := groupValue(last, "releasegroup"); ok {
			return grp
		}
	}

	if matches := episodeExceptionReleaseGroupExact.FindAll(title); len(matches) > 0 {
		last := matches[len(matches)-1]
		if grp, ok := groupValue(last, "releasegroup"); ok {
			return grp
		}
	}

	if matches := episodeReleaseGroupRegex.FindAll(title); len(matches) > 0 {
		last := matches[len(matches)-1]
		grp, ok := groupValue(last, "releasegroup")
		if !ok {
			return ""
		}
		if _, err := strconv.Atoi(grp); err == nil {
			return ""
		}
		if invalidReleaseGroupRegex.IsMatch(grp) {
			return ""
		}
		return grp
	}

	return ""
}

func getEpisodeReleaseHash(m *regexp2.Match) string {
	val, ok := groupValue(m, "hash")
	if !ok {
		return ""
	}
	trimmed := strings.Trim(val, "[]()")
	if trimmed == "1280x720" {
		return ""
	}
	return trimmed
}

func parseNumber(value string) (int, error) {
	normalized := convertToNumerals(norm.NFKC.String(value))
	if n, err := strconv.Atoi(normalized); err == nil {
		return n, nil
	}
	if n, ok := numberWords[strings.ToLower(value)]; ok {
		return n, nil
	}
	return 0, fmt.Errorf("%q is not a number", value)
}

func parseDecimal(value string) (float64, error) {
	normalized := convertToNumerals(norm.NFKC.String(value))
	if f, err := strconv.ParseFloat(normalized, 64); err == nil {
		return f, nil
	}
	return 0, fmt.Errorf("%q is not a decimal", value)
}

func convertToNumerals(input string) string {
	var b strings.Builder
	b.Grow(len(input))
	for _, r := range input {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
			continue
		}
		if d, ok := unicodeDigitValue(r); ok {
			b.WriteByte(byte('0' + d))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func unicodeDigitValue(r rune) (int, bool) {
	if !unicode.IsDigit(r) {
		return 0, false
	}
	for _, rng := range unicode.Digit.R16 {
		if r >= rune(rng.Lo) && r <= rune(rng.Hi) && rng.Stride == 1 {
			return int(r-rune(rng.Lo)) % 10, true
		}
	}
	for _, rng := range unicode.Digit.R32 {
		if uint32(r) >= rng.Lo && uint32(r) <= rng.Hi && rng.Stride == 1 {
			return int(uint32(r)-rng.Lo) % 10, true
		}
	}
	return 0, false
}

func removeSeriesDiacritics(s string) string {
	return removeAccent(seriesDiacriticReplacer.Replace(s))
}

func intRange(first, last int) []int {
	if last < first {
		return nil
	}
	out := make([]int, 0, last-first+1)
	for i := first; i <= last; i++ {
		out = append(out, i)
	}
	return out
}

func distinctSortedInts(vals []int) []int {
	if len(vals) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(vals))
	out := make([]int, 0, len(vals))
	for _, v := range vals {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	sort.Ints(out)
	return out
}

func containsInt(slice []int, target int) bool {
	for _, v := range slice {
		if v == target {
			return true
		}
	}
	return false
}
