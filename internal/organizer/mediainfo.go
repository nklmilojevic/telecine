package organizer

import (
	"strconv"
	"strings"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
)

var positionRegex = mustCompile(`^(?<position>\d\.\d)`, regexp2.None)

// iso639BTMap maps ISO 639-2/B bibliographic codes (and Radarr aliases) to ISO 639-2/T codes.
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

// iso6392To6391 maps ISO 639-2/T three-letter codes to two-letter ISO 639-1 codes.
var iso6392To6391 = map[string]string{
	"aar": "aa", "abk": "ab", "afr": "af", "aka": "ak", "amh": "am", "ara": "ar",
	"arg": "an", "asm": "as", "ava": "av", "ave": "ae", "aym": "ay", "aze": "az",
	"bak": "ba", "bam": "bm", "bel": "be", "ben": "bn", "bih": "bh", "bis": "bi",
	"bod": "bo", "bos": "bs", "bre": "br", "bul": "bg", "cat": "ca", "ces": "cs",
	"cha": "ch", "che": "ce", "chu": "cu", "chv": "cv", "cor": "kw", "cos": "co",
	"cre": "cr", "cym": "cy", "dan": "da", "deu": "de", "div": "dv", "dzo": "dz",
	"ell": "el", "eng": "en", "epo": "eo", "est": "et", "eus": "eu", "ewe": "ee",
	"fao": "fo", "fas": "fa", "fij": "fj", "fin": "fi", "fra": "fr", "fry": "fy",
	"ful": "ff", "gla": "gd", "gle": "ga", "glg": "gl", "glv": "gv", "grn": "gn",
	"guj": "gu", "hat": "ht", "hau": "ha", "heb": "he", "her": "hz", "hin": "hi",
	"hmo": "ho", "hrv": "hr", "hun": "hu", "hye": "hy", "ibo": "ig", "ido": "io",
	"iii": "ii", "iku": "iu", "ile": "ie", "ina": "ia", "ind": "id", "ipk": "ik",
	"isl": "is", "ita": "it", "jav": "jv", "jpn": "ja", "kal": "kl", "kan": "kn",
	"kas": "ks", "kat": "ka", "kau": "kr", "kaz": "kk", "khm": "km", "kik": "ki",
	"kin": "rw", "kir": "ky", "kom": "kv", "kon": "kg", "kor": "ko", "kua": "kj",
	"kur": "ku", "lao": "lo", "lat": "la", "lav": "lv", "lim": "li", "lin": "ln",
	"lit": "lt", "ltz": "lb", "lub": "lu", "lug": "lg", "mah": "mh", "mal": "ml",
	"mar": "mr", "mkd": "mk", "mlg": "mg", "mlt": "mt", "mon": "mn", "mri": "mi",
	"msa": "ms", "mya": "my", "nau": "na", "nav": "nv", "nbl": "nr", "nde": "nd",
	"ndo": "ng", "nep": "ne", "nld": "nl", "nno": "nn", "nob": "nb", "nor": "no",
	"nya": "ny", "oci": "oc", "oji": "oj", "ori": "or", "orm": "om", "oss": "os",
	"pan": "pa", "pli": "pi", "pol": "pl", "por": "pt", "pus": "ps", "que": "qu",
	"roh": "rm", "ron": "ro", "run": "rn", "rus": "ru", "sag": "sg", "san": "sa",
	"sin": "si", "slk": "sk", "slv": "sl", "sme": "se", "smo": "sm", "sna": "sn",
	"snd": "sd", "som": "so", "sot": "st", "spa": "es", "sqi": "sq", "srd": "sc",
	"srp": "sr", "ssw": "ss", "sun": "su", "swa": "sw", "swe": "sv", "tah": "ty",
	"tam": "ta", "tat": "tt", "tel": "te", "tgk": "tg", "tgl": "tl", "tha": "th",
	"tir": "ti", "ton": "to", "tsn": "tn", "tso": "ts", "tuk": "tk", "tur": "tr",
	"twi": "tw", "uig": "ug", "ukr": "uk", "urd": "ur", "uzb": "uz", "ven": "ve",
	"vie": "vi", "vol": "vo", "wln": "wa", "wol": "wo", "xho": "xh", "yid": "yi",
	"yor": "yo", "zha": "za", "zho": "zh", "zul": "zu",
}

// isoLanguageEntry mirrors Radarr's IsoLanguages table for {Movie Title:XX} lookups.
type isoLanguageEntry struct {
	twoLetter   string
	countryCode string
	threeLetter string
	lang        domain.Language
}

var isoLanguageTable = []isoLanguageEntry{
	{twoLetter: "en", threeLetter: "eng", lang: domain.LanguageEnglish},
	{twoLetter: "fr", countryCode: "fr", threeLetter: "fra", lang: domain.LanguageFrench},
	{twoLetter: "es", threeLetter: "spa", lang: domain.LanguageSpanish},
	{twoLetter: "de", countryCode: "de", threeLetter: "deu", lang: domain.LanguageGerman},
	{twoLetter: "it", threeLetter: "ita", lang: domain.LanguageItalian},
	{twoLetter: "da", threeLetter: "dan", lang: domain.LanguageDanish},
	{twoLetter: "nl", threeLetter: "nld", lang: domain.LanguageDutch},
	{twoLetter: "ja", threeLetter: "jpn", lang: domain.LanguageJapanese},
	{twoLetter: "is", threeLetter: "isl", lang: domain.LanguageIcelandic},
	{twoLetter: "zh", countryCode: "cn", threeLetter: "zho", lang: domain.LanguageChinese},
	{twoLetter: "ru", threeLetter: "rus", lang: domain.LanguageRussian},
	{twoLetter: "pl", threeLetter: "pol", lang: domain.LanguagePolish},
	{twoLetter: "vi", threeLetter: "vie", lang: domain.LanguageVietnamese},
	{twoLetter: "sv", threeLetter: "swe", lang: domain.LanguageSwedish},
	{twoLetter: "no", threeLetter: "nor", lang: domain.LanguageNorwegian},
	{twoLetter: "nb", threeLetter: "nob", lang: domain.LanguageNorwegian},
	{twoLetter: "fi", threeLetter: "fin", lang: domain.LanguageFinnish},
	{twoLetter: "tr", threeLetter: "tur", lang: domain.LanguageTurkish},
	{twoLetter: "pt", countryCode: "pt", threeLetter: "por", lang: domain.LanguagePortuguese},
	{twoLetter: "el", threeLetter: "ell", lang: domain.LanguageGreek},
	{twoLetter: "ko", threeLetter: "kor", lang: domain.LanguageKorean},
	{twoLetter: "hu", threeLetter: "hun", lang: domain.LanguageHungarian},
	{twoLetter: "he", threeLetter: "heb", lang: domain.LanguageHebrew},
	{twoLetter: "cs", threeLetter: "ces", lang: domain.LanguageCzech},
	{twoLetter: "hi", threeLetter: "hin", lang: domain.LanguageHindi},
	{twoLetter: "th", threeLetter: "tha", lang: domain.LanguageThai},
	{twoLetter: "bg", threeLetter: "bul", lang: domain.LanguageBulgarian},
	{twoLetter: "ro", threeLetter: "ron", lang: domain.LanguageRomanian},
	{twoLetter: "pt", countryCode: "br", lang: domain.LanguagePortugueseBR},
	{twoLetter: "ar", threeLetter: "ara", lang: domain.LanguageArabic},
	{twoLetter: "uk", threeLetter: "ukr", lang: domain.LanguageUkrainian},
	{twoLetter: "fa", threeLetter: "fas", lang: domain.LanguagePersian},
	{twoLetter: "bn", threeLetter: "ben", lang: domain.LanguageBengali},
	{twoLetter: "lt", threeLetter: "lit", lang: domain.LanguageLithuanian},
	{twoLetter: "sk", threeLetter: "slk", lang: domain.LanguageSlovak},
	{twoLetter: "lv", threeLetter: "lav", lang: domain.LanguageLatvian},
	{twoLetter: "es", countryCode: "mx", threeLetter: "spa", lang: domain.LanguageSpanishLatino},
	{twoLetter: "ca", threeLetter: "cat", lang: domain.LanguageCatalan},
	{twoLetter: "hr", threeLetter: "hrv", lang: domain.LanguageCroatian},
	{twoLetter: "sr", threeLetter: "srp", lang: domain.LanguageSerbian},
	{twoLetter: "bs", threeLetter: "bos", lang: domain.LanguageBosnian},
	{twoLetter: "et", threeLetter: "est", lang: domain.LanguageEstonian},
	{twoLetter: "ta", threeLetter: "tam", lang: domain.LanguageTamil},
	{twoLetter: "id", threeLetter: "ind", lang: domain.LanguageIndonesian},
	{twoLetter: "te", threeLetter: "tel", lang: domain.LanguageTelugu},
	{twoLetter: "mk", threeLetter: "mkd", lang: domain.LanguageMacedonian},
	{twoLetter: "sl", threeLetter: "slv", lang: domain.LanguageSlovenian},
	{twoLetter: "ml", threeLetter: "mal", lang: domain.LanguageMalayalam},
	{twoLetter: "kn", threeLetter: "kan", lang: domain.LanguageKannada},
	{twoLetter: "sq", threeLetter: "sqi", lang: domain.LanguageAlbanian},
	{twoLetter: "af", threeLetter: "afr", lang: domain.LanguageAfrikaans},
	{twoLetter: "mr", threeLetter: "mar", lang: domain.LanguageMarathi},
	{twoLetter: "tl", threeLetter: "tgl", lang: domain.LanguageTagalog},
	{twoLetter: "ur", threeLetter: "urd", lang: domain.LanguageUrdu},
	{twoLetter: "rm", threeLetter: "roh", lang: domain.LanguageRomansh},
	{twoLetter: "mn", threeLetter: "mon", lang: domain.LanguageMongolian},
	{twoLetter: "ka", threeLetter: "kat", lang: domain.LanguageGeorgian},
	{twoLetter: "ga", threeLetter: "gle", lang: domain.LanguageIrish},
}

func findIsoLanguage(isoCode string) (domain.Language, bool) {
	trimmed := strings.TrimSpace(isoCode)
	if trimmed == "" {
		return domain.Language{}, false
	}
	lowerFull := strings.ToLower(trimmed)
	if lowerFull == "cn" {
		return domain.LanguageChinese, true
	}

	parts := strings.Split(trimmed, "-")
	langCode := strings.ToLower(parts[0])
	switch len(langCode) {
	case 2:
		var matches []isoLanguageEntry
		for _, entry := range isoLanguageTable {
			if entry.twoLetter == langCode {
				matches = append(matches, entry)
			}
		}
		if len(matches) == 0 {
			return domain.Language{}, false
		}
		if len(parts) > 1 {
			country := strings.ToLower(parts[1])
			for _, entry := range matches {
				if entry.countryCode == country {
					return entry.lang, true
				}
			}
			for _, entry := range matches {
				if entry.countryCode == "" {
					return entry.lang, true
				}
			}
		}
		return matches[0].lang, true
	case 3:
		if mapped, ok := iso639BTMap[langCode]; ok {
			langCode = mapped
		}
		for _, entry := range isoLanguageTable {
			if entry.threeLetter == langCode {
				return entry.lang, true
			}
		}
	}
	return domain.Language{}, false
}

// FormatVideoCodec formats the video codec string matching Radarr's MediaInfoFormatter.
func FormatVideoCodec(mi *domain.MediaInfo, sceneName string) string {
	if mi == nil || strings.TrimSpace(mi.VideoFormat) == "" {
		return ""
	}
	videoFormat := strings.TrimSpace(mi.VideoFormat)
	videoCodecID := mi.VideoCodecID

	if videoCodecID == "x264" {
		return "x264"
	}
	if videoFormat == "h264" {
		return getSceneNameMatch(sceneName, "AVC", "x264", "h264")
	}
	if videoCodecID == "x265" {
		return "x265"
	}
	if videoFormat == "hevc" {
		return getSceneNameMatch(sceneName, "HEVC", "x265", "h265")
	}
	if videoCodecID == "x266" {
		return "x266"
	}
	if videoFormat == "vvc" {
		return getSceneNameMatch(sceneName, "VVC", "x266", "h266")
	}
	if videoFormat == "mpeg2video" {
		return "MPEG2"
	}
	if videoFormat == "mpeg1video" {
		return "MPEG"
	}
	if videoFormat == "mpeg4" || strings.Contains(videoFormat, "msmpeg4") {
		upperID := strings.ToUpper(videoCodecID)
		if upperID == "XVID" {
			return "XviD"
		}
		if videoCodecID == "DIV3" || videoCodecID == "DX50" || upperID == "DIVX" {
			return "DivX"
		}
		return ""
	}
	if videoFormat == "vc1" {
		return "VC1"
	}
	if videoFormat == "av1" {
		return "AV1"
	}
	if strings.Contains(videoFormat, "vp6") {
		return "VP6"
	}
	if videoFormat == "vp7" || videoFormat == "vp8" || videoFormat == "vp9" {
		return strings.ToUpper(videoFormat)
	}
	if videoFormat == "wmv1" || videoFormat == "wmv2" || videoFormat == "wmv3" {
		return "WMV"
	}
	switch videoFormat {
	case "qtrle", "rpza", "rv10", "rv20", "rv30", "rv40", "cinepak", "rawvideo", "msvideo1":
		return ""
	}
	return videoFormat
}

// FormatAudioCodec formats the primary audio stream's codec matching Radarr's MediaInfoFormatter.
func FormatAudioCodec(audio *domain.AudioStream, sceneName string) string {
	_ = sceneName
	if audio == nil || strings.TrimSpace(audio.Format) == "" {
		return ""
	}
	audioFormat := strings.TrimSpace(audio.Format)
	audioCodecID := audio.CodecID
	audioProfile := audio.Profile

	if audioCodecID == "thd+" {
		return "TrueHD Atmos"
	}
	if audioFormat == "truehd" {
		if audioProfile == "Dolby TrueHD + Dolby Atmos" || audio.IsAtmos {
			return "TrueHD Atmos"
		}
		return "TrueHD"
	}
	if audioFormat == "flac" {
		return "FLAC"
	}
	if audioFormat == "dts" {
		switch audioProfile {
		case "DTS:X", "DTS-HD MA + DTS:X", "DTS-HD MA + DTS:X IMAX":
			return "DTS-X"
		case "DTS-HD MA":
			return "DTS-HD MA"
		case "DTS-ES":
			return "DTS-ES"
		case "DTS-HD HRA":
			return "DTS-HD HRA"
		case "DTS Express":
			return "DTS Express"
		case "DTS 96/24":
			return "DTS 96/24"
		default:
			return "DTS"
		}
	}
	if audioCodecID == "ec+3" {
		return "EAC3 Atmos"
	}
	if audioFormat == "eac3" {
		if audioProfile == "Dolby Digital Plus + Dolby Atmos" || audio.IsAtmos {
			return "EAC3 Atmos"
		}
		return "EAC3"
	}
	if audioFormat == "ac3" {
		return "AC3"
	}
	if audioFormat == "aac" {
		if audioCodecID == "A_AAC/MPEG4/LC/SBR" {
			return "HE-AAC"
		}
		switch audioProfile {
		case "HE-AAC":
			return "HE-AAC"
		case "xHE-AAC":
			return "xHE-AAC"
		default:
			return "AAC"
		}
	}
	if audioFormat == "mp3" {
		return "MP3"
	}
	if audioFormat == "mp2" {
		return "MP2"
	}
	if audioFormat == "opus" {
		return "Opus"
	}
	if strings.HasPrefix(audioFormat, "pcm_") || strings.HasPrefix(audioFormat, "adpcm_") {
		return "PCM"
	}
	if audioFormat == "vorbis" {
		return "Vorbis"
	}
	if audioFormat == "wmav1" || audioFormat == "wmav2" || audioFormat == "wmapro" {
		return "WMA"
	}
	return audioFormat
}

// FormatAudioChannels formats channel layout or integer channel count into a decimal representation (e.g. 5.1, 6.0).
func FormatAudioChannels(audio *domain.AudioStream) float64 {
	if audio == nil {
		return 0
	}
	if audio.ChannelPositions != "" {
		m, err := positionRegex.FindStringMatch(audio.ChannelPositions)
		if err == nil && m != nil {
			if pos, err := strconv.ParseFloat(m.GroupByName("position").String(), 64); err == nil && pos > 0 {
				return pos
			}
		}
	}
	return float64(audio.Channels)
}

// FormatVideoDynamicRange returns "HDR" when HDR metadata is present, or "".
func FormatVideoDynamicRange(mi *domain.MediaInfo) string {
	if mi != nil && mi.VideoHDRFormat != "" && mi.VideoHDRFormat != domain.HDRFormatNone {
		return "HDR"
	}
	return ""
}

// FormatVideoDynamicRangeType returns the specific HDR/DV type label (e.g. "DV HDR10", "HDR10Plus").
func FormatVideoDynamicRangeType(mi *domain.MediaInfo) string {
	if mi == nil {
		return ""
	}
	switch mi.VideoHDRFormat {
	case domain.HDRFormatDolbyVision:
		return "DV"
	case domain.HDRFormatDolbyVisionHDR10:
		return "DV HDR10"
	case domain.HDRFormatDolbyVisionHDR10Pl:
		return "DV HDR10Plus"
	case domain.HDRFormatDolbyVisionHLG:
		return "DV HLG"
	case domain.HDRFormatDolbyVisionSDR:
		return "DV SDR"
	case domain.HDRFormatHDR10:
		return "HDR10"
	case domain.HDRFormatHDR10Plus:
		return "HDR10Plus"
	case domain.HDRFormatHLG10:
		return "HLG"
	case domain.HDRFormatPQ10:
		return "PQ"
	default:
		return ""
	}
}

func primaryAudioStream(mi *domain.MediaInfo) *domain.AudioStream {
	if mi == nil {
		return nil
	}
	if len(mi.AudioStreams) > 0 {
		return &mi.AudioStreams[0]
	}
	if mi.AudioCodec != "" || mi.AudioChannels > 0 || mi.AudioAtmos {
		return &domain.AudioStream{
			Format:   mi.AudioCodec,
			Channels: mi.AudioChannels,
			IsAtmos:  mi.AudioAtmos,
		}
	}
	return nil
}

func extractAudioLanguages(mi *domain.MediaInfo) []string {
	if mi == nil {
		return nil
	}
	if len(mi.AudioStreams) > 0 {
		out := make([]string, 0, len(mi.AudioStreams))
		for _, s := range mi.AudioStreams {
			out = append(out, s.Language)
		}
		return out
	}
	return mi.AudioLanguages
}

func extractSubtitleLanguages(mi *domain.MediaInfo) []string {
	if mi == nil {
		return nil
	}
	if len(mi.SubtitleStreams) > 0 {
		out := make([]string, 0, len(mi.SubtitleStreams))
		for _, s := range mi.SubtitleStreams {
			out = append(out, s.Language)
		}
		return out
	}
	return mi.Subtitles
}

func formatLanguagesToken(rawLangs []string, filter string, skipEnglishOnly, quoted bool) string {
	seen := make(map[string]struct{}, len(rawLangs))
	tokens := make([]string, 0, len(rawLangs))

	for _, item := range rawLangs {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || trimmed == "und" {
			continue
		}
		code := normalizeToISO6391Upper(trimmed)
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		tokens = append(tokens, code)
	}

	filtered := tokens
	if strings.TrimSpace(filter) != "" {
		if strings.HasPrefix(filter, "-") {
			excluded := make(map[string]struct{})
			for _, part := range strings.Split(filter, "-") {
				excluded[part] = struct{}{}
			}
			filtered = make([]string, 0, len(tokens))
			for _, tok := range tokens {
				if _, skip := excluded[tok]; !skip {
					filtered = append(filtered, tok)
				}
			}
		} else {
			tokenSet := make(map[string]struct{}, len(tokens))
			for _, tok := range tokens {
				tokenSet[tok] = struct{}{}
			}
			filtered = make([]string, 0)
			seenFilter := make(map[string]struct{})
			for _, want := range strings.Split(filter, "+") {
				if _, ok := tokenSet[want]; ok {
					if _, dup := seenFilter[want]; !dup {
						seenFilter[want] = struct{}{}
						filtered = append(filtered, want)
					}
				}
			}
		}
	}

	if strings.TrimSpace(filter) != "" && strings.HasSuffix(filter, "+") && len(filtered) != len(tokens) {
		filtered = append(filtered, "--")
	}

	if skipEnglishOnly && len(filtered) == 1 && filtered[0] == "EN" {
		return ""
	}

	response := strings.Join(filtered, "+")
	if quoted && strings.TrimSpace(response) != "" {
		return "[" + response + "]"
	}
	return response
}

func normalizeToISO6391Upper(raw string) string {
	token := strings.ToLower(strings.TrimSpace(raw))
	if mapped, ok := iso639BTMap[token]; ok {
		token = mapped
	}
	if two, ok := iso6392To6391[token]; ok {
		return strings.ToUpper(two)
	}
	if len(token) == 2 {
		return strings.ToUpper(token)
	}
	if idx := strings.IndexAny(token, "-_"); idx == 2 {
		return strings.ToUpper(token[:2])
	}
	return strings.TrimSpace(raw)
}

func getSceneNameMatch(sceneName string, tokens ...string) string {
	if strings.TrimSpace(sceneName) != "" {
		sceneName = removeFileExtension(sceneName)
	} else {
		sceneName = ""
	}
	lowerScene := strings.ToLower(sceneName)
	for _, tok := range tokens {
		if strings.Contains(lowerScene, strings.ToLower(tok)) {
			return tok
		}
	}
	return tokens[len(tokens)-1]
}
