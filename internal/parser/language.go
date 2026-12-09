package parser

import (
	"strconv"
	"strings"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
)

// SubtitleTitleInfo holds parsed metadata for a subtitle filename.
type SubtitleTitleInfo struct {
	LanguageTags []string
	Language     domain.Language
	RawTitle     string
	HasRawTitle  bool
	Title        string
	Copy         int
	TitleFirst   bool
}

type isoLanguageEntry struct {
	twoLetterCode   string
	countryCode     string
	threeLetterCode string
	englishName     string
	language        domain.Language
}

var allIsoLanguages = []isoLanguageEntry{
	{"en", "", "eng", "English", domain.LanguageEnglish},
	{"fr", "fr", "fra", "French", domain.LanguageFrench},
	{"es", "", "spa", "Spanish", domain.LanguageSpanish},
	{"de", "de", "deu", "German", domain.LanguageGerman},
	{"it", "", "ita", "Italian", domain.LanguageItalian},
	{"da", "", "dan", "Danish", domain.LanguageDanish},
	{"nl", "", "nld", "Dutch", domain.LanguageDutch},
	{"ja", "", "jpn", "Japanese", domain.LanguageJapanese},
	{"is", "", "isl", "Icelandic", domain.LanguageIcelandic},
	{"zh", "cn", "zho", "Chinese", domain.LanguageChinese},
	{"ru", "", "rus", "Russian", domain.LanguageRussian},
	{"pl", "", "pol", "Polish", domain.LanguagePolish},
	{"vi", "", "vie", "Vietnamese", domain.LanguageVietnamese},
	{"sv", "", "swe", "Swedish", domain.LanguageSwedish},
	{"no", "", "nor", "Norwegian", domain.LanguageNorwegian},
	{"nb", "", "nob", "Norwegian Bokmal", domain.LanguageNorwegian},
	{"fi", "", "fin", "Finnish", domain.LanguageFinnish},
	{"tr", "", "tur", "Turkish", domain.LanguageTurkish},
	{"pt", "pt", "por", "Portuguese", domain.LanguagePortuguese},
	{"el", "", "ell", "Greek", domain.LanguageGreek},
	{"ko", "", "kor", "Korean", domain.LanguageKorean},
	{"hu", "", "hun", "Hungarian", domain.LanguageHungarian},
	{"he", "", "heb", "Hebrew", domain.LanguageHebrew},
	{"cs", "", "ces", "Czech", domain.LanguageCzech},
	{"hi", "", "hin", "Hindi", domain.LanguageHindi},
	{"th", "", "tha", "Thai", domain.LanguageThai},
	{"bg", "", "bul", "Bulgarian", domain.LanguageBulgarian},
	{"ro", "", "ron", "Romanian", domain.LanguageRomanian},
	{"pt", "br", "", "Portuguese (Brazil)", domain.LanguagePortugueseBR},
	{"ar", "", "ara", "Arabic", domain.LanguageArabic},
	{"uk", "", "ukr", "Ukrainian", domain.LanguageUkrainian},
	{"fa", "", "fas", "Persian", domain.LanguagePersian},
	{"bn", "", "ben", "Bengali", domain.LanguageBengali},
	{"lt", "", "lit", "Lithuanian", domain.LanguageLithuanian},
	{"sk", "", "slk", "Slovak", domain.LanguageSlovak},
	{"lv", "", "lav", "Latvian", domain.LanguageLatvian},
	{"es", "mx", "spa", "Spanish (Latino)", domain.LanguageSpanishLatino},
	{"ca", "", "cat", "Catalan", domain.LanguageCatalan},
	{"hr", "", "hrv", "Croatian", domain.LanguageCroatian},
	{"sr", "", "srp", "Serbian", domain.LanguageSerbian},
	{"bs", "", "bos", "Bosnian", domain.LanguageBosnian},
	{"et", "", "est", "Estonian", domain.LanguageEstonian},
	{"ta", "", "tam", "Tamil", domain.LanguageTamil},
	{"id", "", "ind", "Indonesian", domain.LanguageIndonesian},
	{"te", "", "tel", "Telugu", domain.LanguageTelugu},
	{"mk", "", "mkd", "Macedonian", domain.LanguageMacedonian},
	{"sl", "", "slv", "Slovenian", domain.LanguageSlovenian},
	{"ml", "", "mal", "Malayalam", domain.LanguageMalayalam},
	{"kn", "", "kan", "Kannada", domain.LanguageKannada},
	{"sq", "", "sqi", "Albanian", domain.LanguageAlbanian},
	{"af", "", "afr", "Afrikaans", domain.LanguageAfrikaans},
	{"mr", "", "mar", "Marathi", domain.LanguageMarathi},
	{"tl", "", "tgl", "Tagalog", domain.LanguageTagalog},
	{"ur", "", "urd", "Urdu", domain.LanguageUrdu},
	{"rm", "", "roh", "Romansh", domain.LanguageRomansh},
	{"mn", "", "mon", "Mongolian", domain.LanguageMongolian},
	{"ka", "", "kat", "Georgian", domain.LanguageGeorgian},
	{"ga", "", "gle", "Irish", domain.LanguageIrish},
}

var iso639BTMap = map[string]string{
	"alb": "sqi",
	"arm": "hye",
	"baq": "eus",
	"bur": "mya",
	"chi": "zho",
	"cze": "ces",
	"dut": "nld",
	"fre": "fra",
	"geo": "kat",
	"ger": "deu",
	"gre": "ell",
	"gsw": "deu",
	"ice": "isl",
	"mac": "mkd",
	"mao": "mri",
	"may": "msa",
	"per": "fas",
	"rum": "ron",
	"slo": "slk",
	"tib": "bod",
	"wel": "cym",
	"khk": "mon",
	"mvf": "mon",
}

var alternateIsoCodeMappings = map[string]domain.Language{
	"cn": domain.LanguageChinese,
}

var (
	languageRegex = mustCompile(`(?:\W|_|^)(?<english>\beng\b)|
		(?<italian>\b(?:ita|italian)\b)|
		(?<german>(?:swiss)?german\b|videomann|ger[. ]dub|\bger\b)|
		(?<flemish>flemish)|
		(?<bulgarian>bgaudio)|
		(?<romanian>rodubbed)|
		(?<brazilian>\b(dublado|pt-BR)\b)|
		(?<greek>greek)|
		(?<french>\b(?:FR|VO|VF|VFF|VFQ|VFI|VF2|TRUEFRENCH|FRENCH|FRE|FRA)\b)|
		(?<russian>\b(?:rus|ru)\b)|
		(?<hungarian>\b(?:HUNDUB|HUN)\b)|
		(?<hebrew>\b(?:HebDub|HebDubbed)\b)|
		(?<polish>\b(?:PL\W?DUB|DUB\W?PL|LEK\W?PL|PL\W?LEK)\b)|
		(?<chinese>\[(?:CH[ST]|BIG5|GB)\]|简|繁|字幕)|
		(?<ukrainian>(?:(?:\dx)?UKR))|
		(?<spanish>\b(?:español|castellano)\b)|
		(?<catalan>\b(?:catalan?|catalán|català)\b)|
		(?<latvian>\b(?:lat|lav|lv)\b)|
		(?<telugu>\btel\b)|
		(?<vietnamese>\bVIE\b)|
		(?<japanese>\bJAP\b)|
		(?<korean>\bKOR\b)|
		(?<urdu>\burdu\b)|
		(?<romansh>\b(?:romansh|rumantsch|romansch)\b)|
		(?<mongolian>\b(?:mongolian|khalkha)\b)|
		(?<georgian>\b(?:georgian|geo|ka|kat)\b)|
		(?<irish>\b(?:irish|gaeilge)\b)|
		(?<original>\b(?:orig|original)\b)`,
		regexp2.IgnoreCase|regexp2.IgnorePatternWhitespace,
	)

	caseSensitiveLanguageRegex = mustCompile(`(?:(?i)(?<!SUB[\W|_|^]))(?:(?<english>\bEN\b)|
		(?<lithuanian>\bLT\b)|
		(?<czech>\bCZ\b)|
		(?<polish>\bPL\b)|
		(?<bulgarian>\bBG\b)|
		(?<slovak>\bSK\b)|
		(?<german>\bDE\b)|
		(?<spanish>\b(?<!DTS[._ -])ES\b))(?:(?i)(?![\W|_|^]SUB))`,
		regexp2.IgnorePatternWhitespace,
	)

	germanDualLanguageRegex  = mustCompile(`(?<!WEB[-_. ]?)\bDL\b`, regexp2.IgnoreCase)
	germanMultiLanguageRegex = mustCompile(`\bML\b`, regexp2.IgnoreCase)

	subtitleLanguageRegex = mustCompile(
		`.+?([-_. ](?<tags>forced|foreign|default|cc|psdh|sdh))*[-_. ](?<iso_code>[a-z]{2,3})([-_. ](?<tags>forced|foreign|default|cc|psdh|sdh))*$`,
		regexp2.IgnoreCase,
	)

	subtitleLanguageTitleRegex = mustCompile(
		`.+?(\.((?<tags1>forced|foreign|default|cc|psdh|sdh)|(?<iso_code>[a-z]{2,3})))*[-_. ](?<title>[^.]*)(\.((?<tags2>forced|foreign|default|cc|psdh|sdh)|(?<iso_code>[a-z]{2,3})))*$`,
		regexp2.IgnoreCase,
	)

	subtitleTitleRegex = mustCompile(`^((?<title>.+) - )?(?<copy>(?<!\d+)\d{1,3}(?!\d+))$`, regexp2.None)
)

var lowerTitleLanguageChecks = []struct {
	needle string
	lang   domain.Language
}{
	{"english", domain.LanguageEnglish},
	{"spanish", domain.LanguageSpanish},
	{"danish", domain.LanguageDanish},
	{"dutch", domain.LanguageDutch},
	{"japanese", domain.LanguageJapanese},
	{"icelandic", domain.LanguageIcelandic},
}

var lowerTitleLanguageChecksPostChinese = []struct {
	needle string
	lang   domain.Language
}{
	{"korean", domain.LanguageKorean},
	{"russian", domain.LanguageRussian},
	{"romanian", domain.LanguageRomanian},
	{"hindi", domain.LanguageHindi},
	{"arabic", domain.LanguageArabic},
	{"thai", domain.LanguageThai},
	{"bulgarian", domain.LanguageBulgarian},
	{"polish", domain.LanguagePolish},
	{"vietnamese", domain.LanguageVietnamese},
	{"swedish", domain.LanguageSwedish},
	{"norwegian", domain.LanguageNorwegian},
	{"finnish", domain.LanguageFinnish},
	{"turkish", domain.LanguageTurkish},
	{"portuguese", domain.LanguagePortuguese},
	{"brazilian", domain.LanguagePortugueseBR},
	{"hungarian", domain.LanguageHungarian},
	{"hebrew", domain.LanguageHebrew},
	{"ukrainian", domain.LanguageUkrainian},
	{"persian", domain.LanguagePersian},
	{"bengali", domain.LanguageBengali},
	{"slovak", domain.LanguageSlovak},
	{"latvian", domain.LanguageLatvian},
	{"latino", domain.LanguageSpanishLatino},
	{"tamil", domain.LanguageTamil},
	{"telugu", domain.LanguageTelugu},
	{"malayalam", domain.LanguageMalayalam},
	{"kannada", domain.LanguageKannada},
	{"albanian", domain.LanguageAlbanian},
	{"afrikaans", domain.LanguageAfrikaans},
	{"marathi", domain.LanguageMarathi},
	{"tagalog", domain.LanguageTagalog},
}

var caseSensitiveGroupOrder = []struct {
	group string
	lang  domain.Language
}{
	{"english", domain.LanguageEnglish},
	{"lithuanian", domain.LanguageLithuanian},
	{"czech", domain.LanguageCzech},
	{"polish", domain.LanguagePolish},
	{"bulgarian", domain.LanguageBulgarian},
	{"slovak", domain.LanguageSlovak},
	{"spanish", domain.LanguageSpanish},
	{"german", domain.LanguageGerman},
}

var languageRegexGroupOrder = []struct {
	group string
	lang  domain.Language
}{
	{"english", domain.LanguageEnglish},
	{"italian", domain.LanguageItalian},
	{"german", domain.LanguageGerman},
	{"flemish", domain.LanguageFlemish},
	{"greek", domain.LanguageGreek},
	{"french", domain.LanguageFrench},
	{"russian", domain.LanguageRussian},
	{"bulgarian", domain.LanguageBulgarian},
	{"brazilian", domain.LanguagePortugueseBR},
	{"dutch", domain.LanguageDutch},
	{"hungarian", domain.LanguageHungarian},
	{"hebrew", domain.LanguageHebrew},
	{"polish", domain.LanguagePolish},
	{"chinese", domain.LanguageChinese},
	{"spanish", domain.LanguageSpanish},
	{"catalan", domain.LanguageCatalan},
	{"ukrainian", domain.LanguageUkrainian},
	{"latvian", domain.LanguageLatvian},
	{"romanian", domain.LanguageRomanian},
	{"telugu", domain.LanguageTelugu},
	{"vietnamese", domain.LanguageVietnamese},
	{"japanese", domain.LanguageJapanese},
	{"korean", domain.LanguageKorean},
	{"urdu", domain.LanguageUrdu},
	{"romansh", domain.LanguageRomansh},
	{"mongolian", domain.LanguageMongolian},
	{"georgian", domain.LanguageGeorgian},
	{"irish", domain.LanguageIrish},
	{"original", domain.LanguageOriginal},
}

// ParseLanguages extracts all detected languages from a release title.
// Returns []domain.Language{domain.LanguageUnknown} if no language is detected.
func ParseLanguages(title string) []domain.Language {
	lowerTitle := strings.ToLower(title)
	var languages []domain.Language

	for _, c := range lowerTitleLanguageChecks {
		if strings.Contains(lowerTitle, c.needle) {
			languages = append(languages, c.lang)
		}
	}

	if strings.Contains(lowerTitle, "mandarin") || strings.Contains(lowerTitle, "cantonese") || strings.Contains(lowerTitle, "chinese") {
		languages = append(languages, domain.LanguageChinese)
	}

	for _, c := range lowerTitleLanguageChecksPostChinese {
		if strings.Contains(lowerTitle, c.needle) {
			languages = append(languages, c.lang)
		}
	}

	for _, m := range caseSensitiveLanguageRegex.FindAll(title) {
		for _, g := range caseSensitiveGroupOrder {
			if grp := m.GroupByName(g.group); grp != nil && len(grp.Captures) > 0 {
				languages = append(languages, g.lang)
			}
		}
	}

	for _, m := range languageRegex.FindAll(title) {
		for _, g := range languageRegexGroupOrder {
			if grp := m.GroupByName(g.group); grp != nil && len(grp.Captures) > 0 {
				languages = append(languages, g.lang)
			}
		}
	}

	if len(languages) == 0 {
		languages = append(languages, domain.LanguageUnknown)
	}

	if len(languages) == 1 && languages[0].ID == domain.LanguageGerman.ID {
		if germanDualLanguageRegex.IsMatch(title) {
			languages = append(languages, domain.LanguageOriginal)
		} else if germanMultiLanguageRegex.IsMatch(title) {
			languages = append(languages, domain.LanguageOriginal, domain.LanguageEnglish)
		}
	}

	return dedupeLanguages(languages)
}

func dedupeLanguages(langs []domain.Language) []domain.Language {
	seen := make(map[int]struct{}, len(langs))
	out := make([]domain.Language, 0, len(langs))
	for _, l := range langs {
		if _, ok := seen[l.ID]; ok {
			continue
		}
		seen[l.ID] = struct{}{}
		out = append(out, l)
	}
	return out
}

// ParseLanguageTags extracts subtitle modifier tags (e.g. "forced", "default", "sdh") from a filename.
func ParseLanguageTags(fileName string) []string {
	simple := fileNameWithoutExtension(fileName)
	m := subtitleLanguageRegex.FindMatch(simple)
	if m == nil {
		return nil
	}
	g := m.GroupByName("tags")
	if g == nil || len(g.Captures) == 0 {
		return nil
	}
	tags := make([]string, 0, len(g.Captures))
	for _, cap := range g.Captures {
		val := cap.String()
		if val != "" {
			tags = append(tags, strings.ToLower(val))
		}
	}
	return tags
}

// ParseSubtitleLanguage extracts the language from a subtitle filename.
func ParseSubtitleLanguage(fileName string) domain.Language {
	simple := fileNameWithoutExtension(fileName)
	if m := subtitleLanguageRegex.FindMatch(simple); m != nil {
		if isoCode, ok := groupValue(m, "iso_code"); ok {
			if lang, found := findIsoLanguage(strings.ToLower(isoCode)); found {
				return lang
			}
			return domain.LanguageUnknown
		}
	}

	lowerSimple := strings.ToLower(simple)
	for _, lang := range domain.AllLanguages() {
		if strings.HasSuffix(lowerSimple, strings.ToLower(lang.Name)) {
			return lang
		}
	}

	return domain.LanguageUnknown
}

// ParseSubtitleLanguageInformation parses tags, title, copy number, and language from a subtitle filename.
func ParseSubtitleLanguageInformation(fileName string) SubtitleTitleInfo {
	simple := fileNameWithoutExtension(fileName)
	m := subtitleLanguageTitleRegex.FindMatch(simple)
	if m == nil {
		return parseBasicSubtitle(fileName)
	}
	rawTitle, hasTitle := groupValue(m, "title")
	isoGroup := m.GroupByName("iso_code")
	if !hasTitle || isoGroup == nil || len(isoGroup.Captures) != 1 {
		return parseBasicSubtitle(fileName)
	}

	isoCode := isoGroup.String()
	lang, found := findIsoLanguage(strings.ToLower(isoCode))
	if !found {
		lang = domain.LanguageUnknown
	}

	var tags []string
	for _, grpName := range []string{"tags1", "tags2"} {
		if grp := m.GroupByName(grpName); grp != nil {
			for _, cap := range grp.Captures {
				if val := cap.String(); val != "" {
					tags = append(tags, strings.ToLower(val))
				}
			}
		}
	}

	tags1 := m.GroupByName("tags1")
	titleFirst := tags1 == nil || len(tags1.Captures) == 0

	info := SubtitleTitleInfo{
		LanguageTags: tags,
		Language:     lang,
		RawTitle:     rawTitle,
		HasRawTitle:  true,
		TitleFirst:   titleFirst,
	}
	updateTitleAndCopy(&info)
	return info
}

func parseBasicSubtitle(fileName string) SubtitleTitleInfo {
	return SubtitleTitleInfo{
		TitleFirst:   false,
		LanguageTags: ParseLanguageTags(fileName),
		Language:     ParseSubtitleLanguage(fileName),
	}
}

func updateTitleAndCopy(info *SubtitleTitleInfo) {
	if !info.HasRawTitle {
		info.Title = ""
		info.Copy = 0
		return
	}
	if m := subtitleTitleRegex.FindMatch(info.RawTitle); m != nil {
		if t, ok := groupValue(m, "title"); ok {
			info.Title = t
		}
		if cStr, ok := groupValue(m, "copy"); ok {
			if c, err := strconv.Atoi(cStr); err == nil {
				info.Copy = c
			}
		}
		return
	}
	info.Title = info.RawTitle
	info.Copy = 0
}

func findIsoLanguage(isoCode string) (domain.Language, bool) {
	if alt, ok := alternateIsoCodeMappings[isoCode]; ok {
		return alt, true
	}

	parts := strings.Split(isoCode, "-")
	langCode := strings.ToLower(parts[0])

	if len(langCode) == 2 {
		var matches []isoLanguageEntry
		for _, entry := range allIsoLanguages {
			if entry.twoLetterCode == langCode {
				matches = append(matches, entry)
			}
		}
		if len(parts) > 1 {
			country := strings.ToLower(parts[1])
			var exactCountry []isoLanguageEntry
			var emptyCountry []isoLanguageEntry
			for _, entry := range matches {
				switch entry.countryCode {
				case country:
					exactCountry = append(exactCountry, entry)
				case "":
					emptyCountry = append(emptyCountry, entry)
				}
			}
			if len(exactCountry) > 0 {
				return exactCountry[0].language, true
			}
			if len(emptyCountry) > 0 {
				return emptyCountry[0].language, true
			}
			return domain.Language{}, false
		}
		if len(matches) > 0 {
			return matches[0].language, true
		}
		return domain.Language{}, false
	}

	if len(langCode) == 3 {
		if mapped, ok := iso639BTMap[langCode]; ok {
			langCode = mapped
		}
		for _, entry := range allIsoLanguages {
			if entry.threeLetterCode == langCode {
				return entry.language, true
			}
		}
	}

	return domain.Language{}, false
}

func fileNameWithoutExtension(p string) string {
	base := pathBaseName(p)
	idx := strings.LastIndexByte(base, '.')
	if idx == -1 {
		return base
	}
	return base[:idx]
}

func pathBaseName(p string) string {
	idx := strings.LastIndexAny(p, `/\`)
	if idx == -1 {
		return p
	}
	return p[idx+1:]
}
