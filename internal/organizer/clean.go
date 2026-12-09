package organizer

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
)

var (
	fileNameCleanupRegex     = mustCompile(`([- ._])(\1)+`, regexp2.None)
	trimSeparatorsRegex      = mustCompile(`[- ._]+$`, regexp2.None)
	scenifyRemoveCharsRegex  = mustCompile(`(?<=\s)(,|<|>|\/|\\|;|:|'|"|\||`+"`"+`|’|~|!|\?|@|$|%|^|\*|-|_|=){1}(?=\s)|('|`+"`"+`|’|:|\?|,)(?=(?:(?:s|m|t|ve|ll|d|re)\s)|\s|$)|(\(|\)|\[|\]|\{|\})`, regexp2.IgnoreCase)
	scenifyReplaceCharsRegex = mustCompile(`[\/]`, regexp2.None)
	titlePrefixRegex         = mustCompile(`^(The|An|A) (.*?)((?: *\([^)]+\))*)$`, regexp2.IgnoreCase)
	yearSuffixRegex          = mustCompile(`\(\d{4}\)$`, regexp2.IgnoreCase)
	reservedDeviceNamesRegex = mustCompile(`^(?:aux|com[1-9]|con|lpt[1-9]|nul|prn)\.`, regexp2.IgnoreCase)
)

var badFileChars = []string{"\\", "/", "<", ">", "?", "*", "|", `"`}
var goodFileChars = []string{"+", "+", "", "", "!", "-", "", ""}

func mustCompile(pattern string, opts regexp2.RegexOptions) *regexp2.Regexp {
	re, err := regexp2.Compile(pattern, opts)
	if err != nil {
		panic(fmt.Sprintf("organizer: invalid regex %q: %v", pattern, err))
	}
	re.MatchTimeout = 250 * time.Millisecond
	return re
}

func regexReplaceAll(re *regexp2.Regexp, input, replacement string) string {
	out, err := re.Replace(input, replacement, -1, -1)
	if err != nil {
		return input
	}
	return out
}

func regexReplaceEval(re *regexp2.Regexp, input string, eval func(regexp2.Match) string) string {
	out, err := re.ReplaceFunc(input, eval, -1, -1)
	if err != nil {
		return input
	}
	return out
}

// CleanTitle converts a movie or collection title to its scene-friendly cleaned form.
func CleanTitle(title string) string {
	if title == "" {
		return ""
	}
	title = strings.ReplaceAll(title, "&", "and")
	title = regexReplaceAll(scenifyReplaceCharsRegex, title, " ")
	title = regexReplaceAll(scenifyRemoveCharsRegex, title, "")
	return removeDiacritics(title)
}

// TitleThe moves leading English articles ("The ", "An ", "A ") to the end before trailing parentheticals.
func TitleThe(title string) string {
	if strings.TrimSpace(title) == "" {
		return ""
	}
	return regexReplaceAll(titlePrefixRegex, title, "$2, $1$3")
}

// CleanTitleThe cleans a title and moves any leading English article to the end.
func CleanTitleThe(title string) string {
	if strings.TrimSpace(title) == "" {
		return ""
	}
	m, err := titlePrefixRegex.FindStringMatch(title)
	if err == nil && m != nil {
		groups := m.Groups()
		if len(groups) >= 4 {
			prefix := groups[1].String()
			body := strings.TrimSpace(CleanTitle(groups[2].String()))
			suffix := CleanTitle(groups[3].String())
			return fmt.Sprintf("%s, %s%s", body, prefix, suffix)
		}
	}
	return CleanTitle(title)
}

// TitleYear appends " (year)" when year is positive and title does not already end with a 4-digit year.
func TitleYear(title string, year int) string {
	if year == 0 {
		return title
	}
	if m, err := yearSuffixRegex.FindStringMatch(title); err == nil && m != nil {
		return title
	}
	return fmt.Sprintf("%s (%d)", title, year)
}

// CleanTitleTheYear cleans a title with leading article moved and appends its year without parentheses.
func CleanTitleTheYear(title string, year int) string {
	if year == 0 {
		return CleanTitleThe(title)
	}
	if m, err := yearSuffixRegex.FindStringMatch(title); err == nil && m != nil {
		prefix := strings.TrimSpace(title[:m.Index])
		yr := m.String()[1:5]
		return fmt.Sprintf("%s %s", CleanTitleThe(prefix), yr)
	}
	return fmt.Sprintf("%s %d", CleanTitleThe(title), year)
}

// TitleWithoutYear strips a trailing " (YYYY)" year suffix from title.
func TitleWithoutYear(title string) string {
	return regexReplaceAll(yearSuffixRegex, title, "")
}

// TitleFirstCharacter returns the uppercase ASCII/alphanumeric sorting character for title, or "_".
func TitleFirstCharacter(title string) string {
	runes := []rune(title)
	if len(runes) == 0 {
		return "_"
	}
	if unicode.IsLetter(runes[0]) || unicode.IsDigit(runes[0]) {
		clean := removeDiacritics(strings.ToUpper(string(runes[0])))
		cleanRunes := []rune(clean)
		if len(cleanRunes) > 0 {
			return string(cleanRunes[0])
		}
	}
	if len(runes) > 1 && (unicode.IsLetter(runes[1]) || unicode.IsDigit(runes[1])) {
		clean := removeDiacritics(strings.ToUpper(string(runes[1])))
		cleanRunes := []rune(clean)
		if len(cleanRunes) > 0 {
			return string(cleanRunes[0])
		}
	}
	return "_"
}

// CleanFileName sanitizes a filename using Radarr's default NamingConfig.
func CleanFileName(name string) string {
	return CleanFileNameWithConfig(name, DefaultNamingConfig())
}

// CleanFileNameWithConfig sanitizes a filename according to the given NamingConfig.
func CleanFileNameWithConfig(name string, cfg NamingConfig) string {
	return cleanFileName(name, cfg.ReplaceIllegalCharacters, cfg.ColonReplacementFormat, cfg.CustomColonReplacementFormat)
}

// CleanTVFileNameWithConfig sanitizes a filename according to the given TVNamingConfig.
func CleanTVFileNameWithConfig(name string, cfg domain.TVNamingConfig) string {
	colonFormat, _ := ParseColonReplacementFormat(string(cfg.ColonReplacementFormat))
	return cleanFileName(name, cfg.ReplaceIllegalCharacters, colonFormat, cfg.CustomColonReplacementFormat)
}

func cleanFileName(name string, replaceIllegal bool, colonFormat ColonReplacementFormat, customColon string) string {
	result := name

	if replaceIllegal {
		switch colonFormat {
		case ColonReplacementSmart:
			result = strings.ReplaceAll(result, ": ", " - ")
			result = strings.ReplaceAll(result, ":", "-")
		case ColonReplacementDash:
			result = strings.ReplaceAll(result, ":", "-")
		case ColonReplacementSpaceDash:
			result = strings.ReplaceAll(result, ":", " -")
		case ColonReplacementSpaceDashSpace:
			result = strings.ReplaceAll(result, ":", " - ")
		case ColonReplacementCustom:
			result = strings.ReplaceAll(result, ":", customColon)
		default: // ColonReplacementDelete
			result = strings.ReplaceAll(result, ":", "")
		}
	} else {
		result = strings.ReplaceAll(result, ":", "")
	}

	for i, bad := range badFileChars {
		repl := ""
		if replaceIllegal {
			repl = goodFileChars[i]
		}
		result = strings.ReplaceAll(result, bad, repl)
	}

	result = strings.TrimLeft(result, " .")
	result = strings.TrimRight(result, " ")
	return result
}

// CleanFolderName collapses repeated separators and trims leading/trailing spaces and dots.
func CleanFolderName(name string) string {
	name = regexReplaceEval(fileNameCleanupRegex, name, func(m regexp2.Match) string {
		s := m.String()
		if len(s) == 0 {
			return ""
		}
		return s[:1]
	})
	return strings.Trim(name, " .")
}

// ReplaceReservedDeviceNames rewrites leading Windows reserved device prefixes (e.g. "Con.Game" -> "Con_Game").
func ReplaceReservedDeviceNames(name string) string {
	return regexReplaceEval(reservedDeviceNamesRegex, name, func(m regexp2.Match) string {
		return strings.ReplaceAll(m.String(), ".", "_")
	})
}

// truncateToken truncates input to the byte limit encoded in formatter (e.g. "20" or "-13"),
// inserting a "{ellipsis}" marker before separator cleanup converts it to "...".
func truncateToken(input, formatter string) string {
	if strings.TrimSpace(input) == "" {
		return ""
	}
	maxLen, err := strconv.Atoi(strings.TrimSpace(formatter))
	if err != nil || maxLen == 0 {
		return input
	}

	absMax := maxLen
	if absMax < 0 {
		absMax = -absMax
	}
	if len([]rune(input)) <= absMax && len(input) <= absMax {
		return input
	}

	limit := absMax - 3
	if limit < 0 {
		limit = 0
	}

	if maxLen < 0 {
		rev := reverseRunes(input)
		revTrunc := truncateUTF8Bytes(rev, limit)
		revTrunc = strings.TrimRight(revTrunc, " .")
		return "{ellipsis}" + reverseRunes(revTrunc)
	}

	trunc := truncateUTF8Bytes(input, limit)
	trunc = strings.TrimRight(trunc, " .")
	return trunc + "{ellipsis}"
}

func reverseRunes(s string) string {
	runes := []rune(s)
	for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
		runes[i], runes[j] = runes[j], runes[i]
	}
	return string(runes)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	used := 0
	for i, r := range s {
		rl := utf8.RuneLen(r)
		if rl < 0 {
			rl = 1
		}
		if used+rl > maxBytes {
			return s[:i]
		}
		used += rl
	}
	return s
}

func truncateComponentBytes(component string, maxBytes int) string {
	if maxBytes <= 0 || len(component) <= maxBytes {
		return component
	}
	truncated := truncateUTF8Bytes(component, maxBytes)
	return strings.TrimRight(truncated, " ")
}
