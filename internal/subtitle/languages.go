package subtitle

import "strings"

// LanguageInfo describes a supported subtitle language and its provider code mappings.
type LanguageInfo struct {
	Code2         string `json:"code2"`
	Code3         string `json:"code3"`
	Name          string `json:"name"`
	OpenSubtitles string `json:"-"`
	Gestdown      string `json:"-"`
	TVSubtitles   string `json:"-"`
}

var supportedLanguages = []LanguageInfo{
	{Code2: "en", Code3: "eng", Name: "English", OpenSubtitles: "en", Gestdown: "eng", TVSubtitles: "en"},
	{Code2: "sr", Code3: "srp", Name: "Serbian", OpenSubtitles: "sr", Gestdown: "srp", TVSubtitles: "sr"},
	{Code2: "hr", Code3: "hrv", Name: "Croatian", OpenSubtitles: "hr", Gestdown: "hrv", TVSubtitles: "hr"},
	{Code2: "bs", Code3: "bos", Name: "Bosnian", OpenSubtitles: "bs", Gestdown: "bos", TVSubtitles: "bs"},
	{Code2: "sl", Code3: "slv", Name: "Slovenian", OpenSubtitles: "sl", Gestdown: "slv", TVSubtitles: "sl"},
	{Code2: "mk", Code3: "mkd", Name: "Macedonian", OpenSubtitles: "mk", Gestdown: "mkd", TVSubtitles: "mk"},
	{Code2: "de", Code3: "deu", Name: "German", OpenSubtitles: "de", Gestdown: "deu", TVSubtitles: "de"},
	{Code2: "fr", Code3: "fra", Name: "French", OpenSubtitles: "fr", Gestdown: "fra", TVSubtitles: "fr"},
	{Code2: "es", Code3: "spa", Name: "Spanish", OpenSubtitles: "es", Gestdown: "spa", TVSubtitles: "es"},
	{Code2: "it", Code3: "ita", Name: "Italian", OpenSubtitles: "it", Gestdown: "ita", TVSubtitles: "it"},
	{Code2: "pt", Code3: "por", Name: "Portuguese", OpenSubtitles: "pt-pt", Gestdown: "por", TVSubtitles: "pt"},
	{Code2: "pb", Code3: "pob", Name: "Portuguese (Brazil)", OpenSubtitles: "pt-br", Gestdown: "por-br", TVSubtitles: "br"},
	{Code2: "nl", Code3: "nld", Name: "Dutch", OpenSubtitles: "nl", Gestdown: "nld", TVSubtitles: "nl"},
	{Code2: "pl", Code3: "pol", Name: "Polish", OpenSubtitles: "pl", Gestdown: "pol", TVSubtitles: "pl"},
	{Code2: "ru", Code3: "rus", Name: "Russian", OpenSubtitles: "ru", Gestdown: "rus", TVSubtitles: "ru"},
	{Code2: "uk", Code3: "ukr", Name: "Ukrainian", OpenSubtitles: "uk", Gestdown: "ukr", TVSubtitles: "ua"},
	{Code2: "cs", Code3: "ces", Name: "Czech", OpenSubtitles: "cs", Gestdown: "ces", TVSubtitles: "cz"},
	{Code2: "sk", Code3: "slk", Name: "Slovak", OpenSubtitles: "sk", Gestdown: "slk", TVSubtitles: "sk"},
	{Code2: "hu", Code3: "hun", Name: "Hungarian", OpenSubtitles: "hu", Gestdown: "hun", TVSubtitles: "hu"},
	{Code2: "ro", Code3: "ron", Name: "Romanian", OpenSubtitles: "ro", Gestdown: "ron", TVSubtitles: "ro"},
	{Code2: "bg", Code3: "bul", Name: "Bulgarian", OpenSubtitles: "bg", Gestdown: "bul", TVSubtitles: "bg"},
	{Code2: "el", Code3: "ell", Name: "Greek", OpenSubtitles: "el", Gestdown: "ell", TVSubtitles: "gr"},
	{Code2: "tr", Code3: "tur", Name: "Turkish", OpenSubtitles: "tr", Gestdown: "tur", TVSubtitles: "tr"},
	{Code2: "sv", Code3: "swe", Name: "Swedish", OpenSubtitles: "sv", Gestdown: "swe", TVSubtitles: "sv"},
	{Code2: "no", Code3: "nor", Name: "Norwegian", OpenSubtitles: "no", Gestdown: "nor", TVSubtitles: "no"},
	{Code2: "da", Code3: "dan", Name: "Danish", OpenSubtitles: "da", Gestdown: "dan", TVSubtitles: "da"},
	{Code2: "fi", Code3: "fin", Name: "Finnish", OpenSubtitles: "fi", Gestdown: "fin", TVSubtitles: "fi"},
	{Code2: "ar", Code3: "ara", Name: "Arabic", OpenSubtitles: "ar", Gestdown: "ara", TVSubtitles: "ar"},
	{Code2: "he", Code3: "heb", Name: "Hebrew", OpenSubtitles: "he", Gestdown: "heb", TVSubtitles: "he"},
	{Code2: "fa", Code3: "fas", Name: "Persian", OpenSubtitles: "fa", Gestdown: "fas", TVSubtitles: "fa"},
	{Code2: "ja", Code3: "jpn", Name: "Japanese", OpenSubtitles: "ja", Gestdown: "jpn", TVSubtitles: "jp"},
	{Code2: "ko", Code3: "kor", Name: "Korean", OpenSubtitles: "ko", Gestdown: "kor", TVSubtitles: "ko"},
	{Code2: "zh", Code3: "zho", Name: "Chinese", OpenSubtitles: "zh-cn", Gestdown: "zho", TVSubtitles: "cn"},
	{Code2: "vi", Code3: "vie", Name: "Vietnamese", OpenSubtitles: "vi", Gestdown: "vie", TVSubtitles: "vi"},
	{Code2: "id", Code3: "ind", Name: "Indonesian", OpenSubtitles: "id", Gestdown: "ind", TVSubtitles: "id"},
	{Code2: "th", Code3: "tha", Name: "Thai", OpenSubtitles: "th", Gestdown: "tha", TVSubtitles: "th"},
	{Code2: "sq", Code3: "sqi", Name: "Albanian", OpenSubtitles: "sq", Gestdown: "sqi", TVSubtitles: "sq"},
	{Code2: "ca", Code3: "cat", Name: "Catalan", OpenSubtitles: "ca", Gestdown: "cat", TVSubtitles: "ca"},
}

var (
	langByCode2 = map[string]LanguageInfo{}
	langAliases = map[string]string{}
)

func init() {
	for _, l := range supportedLanguages {
		langByCode2[l.Code2] = l
		langAliases[l.Code2] = l.Code2
		langAliases[l.Code3] = l.Code2
		langAliases[strings.ToLower(l.Name)] = l.Code2
		if l.OpenSubtitles != "" {
			langAliases[strings.ToLower(l.OpenSubtitles)] = l.Code2
		}
		if l.Gestdown != "" {
			langAliases[strings.ToLower(l.Gestdown)] = l.Code2
		}
		if l.TVSubtitles != "" {
			langAliases[strings.ToLower(l.TVSubtitles)] = l.Code2
		}
	}
	// ISO-639-2/B bibliographic & common regional aliases
	extraAliases := map[string]string{
		"scc": "sr", "sr-latn": "sr", "sr-cyrl": "sr", "serbian (latin)": "sr", "serbian (cyrillic)": "sr",
		"scr": "hr", "ger": "de", "fre": "fr", "dut": "nl", "cze": "cs", "slo": "sk",
		"rum": "ro", "gre": "el", "per": "fa", "chi": "zh", "alb": "sq", "mac": "mk",
		"pt-br": "pb", "pt_br": "pb", "pob": "pb", "pt-pt": "pt",
		"en-us": "en", "en-gb": "en", "es-es": "es", "es-mx": "es", "es-la": "es", "ea": "es",
		"fr-fr": "fr", "fr-ca": "fr", "zh-cn": "zh", "zh-tw": "zh", "zh-hans": "zh", "zh-hant": "zh",
		"nob": "no", "nno": "no", "nb": "no", "nn": "no",
		"us": "en", "uk_flag": "en", "gb": "en", "es_la": "es", "gr": "el", "cz": "cs", "ua": "uk", "jp": "ja", "cn": "zh", "br": "pb",
	}
	for k, v := range extraAliases {
		langAliases[k] = v
	}
}

// SupportedLanguages returns the ordered catalog of supported subtitle languages.
func SupportedLanguages() []LanguageInfo {
	out := make([]LanguageInfo, len(supportedLanguages))
	copy(out, supportedLanguages)
	return out
}

// NormalizeLanguageCode maps ISO-639-1, ISO-639-2/B/T, regional tags, or names into canonical Code2.
func NormalizeLanguageCode(raw string) (string, bool) {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	cleaned = strings.ReplaceAll(cleaned, "_", "-")
	if cleaned == "" {
		return "", false
	}
	if c, ok := langAliases[cleaned]; ok {
		return c, true
	}
	if base, _, hasDash := strings.Cut(cleaned, "-"); hasDash {
		if c, ok := langAliases[base]; ok {
			return c, true
		}
	}
	return "", false
}

// LookupLanguage returns LanguageInfo for any recognized code or alias.
func LookupLanguage(raw string) (LanguageInfo, bool) {
	code2, ok := NormalizeLanguageCode(raw)
	if !ok {
		return LanguageInfo{}, false
	}
	info, exists := langByCode2[code2]
	return info, exists
}

// LanguageDisplayName returns a human-readable name for code2, falling back to upper-case raw code.
func LanguageDisplayName(raw string) string {
	if info, ok := LookupLanguage(raw); ok {
		return info.Name
	}
	return strings.ToUpper(strings.TrimSpace(raw))
}
