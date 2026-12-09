package domain

import "strings"

// Language represents a canonical Radarr language entry.
type Language struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	ISO6391 string `json:"iso6391,omitempty"`
}

// Canonical Radarr language constants matching Language.cs.
var (
	LanguageOriginal      = Language{ID: -2, Name: "Original"}
	LanguageAny           = Language{ID: -1, Name: "Any"}
	LanguageUnknown       = Language{ID: 0, Name: "Unknown"}
	LanguageEnglish       = Language{ID: 1, Name: "English", ISO6391: "en"}
	LanguageFrench        = Language{ID: 2, Name: "French", ISO6391: "fr"}
	LanguageSpanish       = Language{ID: 3, Name: "Spanish", ISO6391: "es"}
	LanguageGerman        = Language{ID: 4, Name: "German", ISO6391: "de"}
	LanguageItalian       = Language{ID: 5, Name: "Italian", ISO6391: "it"}
	LanguageDanish        = Language{ID: 6, Name: "Danish", ISO6391: "da"}
	LanguageDutch         = Language{ID: 7, Name: "Dutch", ISO6391: "nl"}
	LanguageJapanese      = Language{ID: 8, Name: "Japanese", ISO6391: "ja"}
	LanguageIcelandic     = Language{ID: 9, Name: "Icelandic", ISO6391: "is"}
	LanguageChinese       = Language{ID: 10, Name: "Chinese", ISO6391: "zh"}
	LanguageRussian       = Language{ID: 11, Name: "Russian", ISO6391: "ru"}
	LanguagePolish        = Language{ID: 12, Name: "Polish", ISO6391: "pl"}
	LanguageVietnamese    = Language{ID: 13, Name: "Vietnamese", ISO6391: "vi"}
	LanguageSwedish       = Language{ID: 14, Name: "Swedish", ISO6391: "sv"}
	LanguageNorwegian     = Language{ID: 15, Name: "Norwegian", ISO6391: "no"}
	LanguageFinnish       = Language{ID: 16, Name: "Finnish", ISO6391: "fi"}
	LanguageTurkish       = Language{ID: 17, Name: "Turkish", ISO6391: "tr"}
	LanguagePortuguese    = Language{ID: 18, Name: "Portuguese", ISO6391: "pt"}
	LanguageFlemish       = Language{ID: 19, Name: "Flemish", ISO6391: "nl"}
	LanguageGreek         = Language{ID: 20, Name: "Greek", ISO6391: "el"}
	LanguageKorean        = Language{ID: 21, Name: "Korean", ISO6391: "ko"}
	LanguageHungarian     = Language{ID: 22, Name: "Hungarian", ISO6391: "hu"}
	LanguageHebrew        = Language{ID: 23, Name: "Hebrew", ISO6391: "he"}
	LanguageLithuanian    = Language{ID: 24, Name: "Lithuanian", ISO6391: "lt"}
	LanguageCzech         = Language{ID: 25, Name: "Czech", ISO6391: "cs"}
	LanguageHindi         = Language{ID: 26, Name: "Hindi", ISO6391: "hi"}
	LanguageRomanian      = Language{ID: 27, Name: "Romanian", ISO6391: "ro"}
	LanguageThai          = Language{ID: 28, Name: "Thai", ISO6391: "th"}
	LanguageBulgarian     = Language{ID: 29, Name: "Bulgarian", ISO6391: "bg"}
	LanguagePortugueseBR  = Language{ID: 30, Name: "Portuguese (Brazil)", ISO6391: "pt"}
	LanguageArabic        = Language{ID: 31, Name: "Arabic", ISO6391: "ar"}
	LanguageUkrainian     = Language{ID: 32, Name: "Ukrainian", ISO6391: "uk"}
	LanguagePersian       = Language{ID: 33, Name: "Persian", ISO6391: "fa"}
	LanguageBengali       = Language{ID: 34, Name: "Bengali", ISO6391: "bn"}
	LanguageSlovak        = Language{ID: 35, Name: "Slovak", ISO6391: "sk"}
	LanguageLatvian       = Language{ID: 36, Name: "Latvian", ISO6391: "lv"}
	LanguageSpanishLatino = Language{ID: 37, Name: "Spanish (Latino)", ISO6391: "es"}
	LanguageCatalan       = Language{ID: 38, Name: "Catalan", ISO6391: "ca"}
	LanguageCroatian      = Language{ID: 39, Name: "Croatian", ISO6391: "hr"}
	LanguageSerbian       = Language{ID: 40, Name: "Serbian", ISO6391: "sr"}
	LanguageBosnian       = Language{ID: 41, Name: "Bosnian", ISO6391: "bs"}
	LanguageEstonian      = Language{ID: 42, Name: "Estonian", ISO6391: "et"}
	LanguageTamil         = Language{ID: 43, Name: "Tamil", ISO6391: "ta"}
	LanguageIndonesian    = Language{ID: 44, Name: "Indonesian", ISO6391: "id"}
	LanguageTelugu        = Language{ID: 45, Name: "Telugu", ISO6391: "te"}
	LanguageMacedonian    = Language{ID: 46, Name: "Macedonian", ISO6391: "mk"}
	LanguageSlovenian     = Language{ID: 47, Name: "Slovenian", ISO6391: "sl"}
	LanguageMalayalam     = Language{ID: 48, Name: "Malayalam", ISO6391: "ml"}
	LanguageKannada       = Language{ID: 49, Name: "Kannada", ISO6391: "kn"}
	LanguageAlbanian      = Language{ID: 50, Name: "Albanian", ISO6391: "sq"}
	LanguageAfrikaans     = Language{ID: 51, Name: "Afrikaans", ISO6391: "af"}
	LanguageMarathi       = Language{ID: 52, Name: "Marathi", ISO6391: "mr"}
	LanguageTagalog       = Language{ID: 53, Name: "Tagalog", ISO6391: "tl"}
	LanguageUrdu          = Language{ID: 54, Name: "Urdu", ISO6391: "ur"}
	LanguageRomansh       = Language{ID: 55, Name: "Romansh", ISO6391: "rm"}
	LanguageMongolian     = Language{ID: 56, Name: "Mongolian", ISO6391: "mn"}
	LanguageGeorgian      = Language{ID: 57, Name: "Georgian", ISO6391: "ka"}
	LanguageIrish         = Language{ID: 58, Name: "Irish", ISO6391: "ga"}
)

var allLanguages = []Language{
	LanguageUnknown,
	LanguageEnglish,
	LanguageFrench,
	LanguageSpanish,
	LanguageGerman,
	LanguageItalian,
	LanguageDanish,
	LanguageDutch,
	LanguageJapanese,
	LanguageIcelandic,
	LanguageChinese,
	LanguageRussian,
	LanguagePolish,
	LanguageVietnamese,
	LanguageSwedish,
	LanguageNorwegian,
	LanguageFinnish,
	LanguageTurkish,
	LanguagePortuguese,
	LanguageFlemish,
	LanguageGreek,
	LanguageKorean,
	LanguageHungarian,
	LanguageHebrew,
	LanguageLithuanian,
	LanguageCzech,
	LanguageRomanian,
	LanguageHindi,
	LanguageThai,
	LanguageBulgarian,
	LanguagePortugueseBR,
	LanguageArabic,
	LanguageUkrainian,
	LanguagePersian,
	LanguageBengali,
	LanguageSlovak,
	LanguageLatvian,
	LanguageSpanishLatino,
	LanguageCatalan,
	LanguageCroatian,
	LanguageSerbian,
	LanguageBosnian,
	LanguageEstonian,
	LanguageTamil,
	LanguageIndonesian,
	LanguageTelugu,
	LanguageMacedonian,
	LanguageSlovenian,
	LanguageMalayalam,
	LanguageKannada,
	LanguageAlbanian,
	LanguageAfrikaans,
	LanguageMarathi,
	LanguageTagalog,
	LanguageUrdu,
	LanguageRomansh,
	LanguageMongolian,
	LanguageGeorgian,
	LanguageIrish,
	LanguageAny,
	LanguageOriginal,
}

var (
	languagesByID      map[int]Language
	languagesByName    map[string]Language
	languagesByISO6391 map[string]Language
)

func init() {
	languagesByID = make(map[int]Language, len(allLanguages))
	languagesByName = make(map[string]Language, len(allLanguages))
	languagesByISO6391 = make(map[string]Language, len(allLanguages))
	for _, lang := range allLanguages {
		languagesByID[lang.ID] = lang
		languagesByName[strings.ToLower(lang.Name)] = lang
		if lang.ISO6391 != "" {
			if _, exists := languagesByISO6391[lang.ISO6391]; !exists {
				languagesByISO6391[lang.ISO6391] = lang
			}
		}
	}
}

// AllLanguages returns a copy of all canonical Radarr languages.
func AllLanguages() []Language {
	out := make([]Language, len(allLanguages))
	copy(out, allLanguages)
	return out
}

// LanguageByID looks up a canonical language by its Radarr numeric ID.
func LanguageByID(id int) (Language, bool) {
	lang, ok := languagesByID[id]
	return lang, ok
}

// LanguageByName looks up a canonical language by name (case-insensitive).
func LanguageByName(name string) (Language, bool) {
	lang, ok := languagesByName[strings.ToLower(strings.TrimSpace(name))]
	return lang, ok
}

// LanguageByISO6391 looks up the primary canonical language for an ISO 639-1 code.
func LanguageByISO6391(code string) (Language, bool) {
	lang, ok := languagesByISO6391[strings.ToLower(strings.TrimSpace(code))]
	return lang, ok
}
