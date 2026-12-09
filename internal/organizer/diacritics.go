package organizer

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// nonDecomposingLatinReplacements maps special Latin letters/ligatures that NFD
// does not decompose into ASCII base letters, matching Radarr's Diacritical library.
var nonDecomposingLatinReplacements = map[rune]string{
	'æ': "ae",
	'Æ': "AE",
	'œ': "oe",
	'Œ': "OE",
	'ß': "ss",
	'ø': "o",
	'Ø': "O",
	'ł': "l",
	'Ł': "L",
	'đ': "d",
	'Đ': "D",
	'ð': "d",
	'Ð': "D",
	'þ': "th",
	'Þ': "TH",
	'ı': "i",
}

// removeDiacritics strips combining marks and transliterates common non-decomposing Latin characters.
func removeDiacritics(s string) string {
	if s == "" {
		return ""
	}
	nfd := norm.NFD.String(s)
	var b strings.Builder
	b.Grow(len(nfd))
	for _, r := range nfd {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if repl, ok := nonDecomposingLatinReplacements[r]; ok {
			b.WriteString(repl)
			continue
		}
		b.WriteRune(r)
	}
	return norm.NFC.String(b.String())
}

// toTitleCase mirrors .NET TextInfo.ToTitleCase behavior on lowercased strings:
// it uppercases the first letter of each word while keeping apostrophes inside a word
// (e.g. "director's cut" -> "Director's Cut", "IMAX-edition" -> "IMAX-Edition").
func toTitleCase(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	startOfWord := true
	for _, r := range s {
		if unicode.IsLetter(r) {
			if startOfWord {
				b.WriteRune(unicode.ToTitle(r))
				startOfWord = false
			} else {
				b.WriteRune(unicode.ToLower(r))
			}
			continue
		}
		if unicode.IsDigit(r) {
			b.WriteRune(r)
			startOfWord = false
			continue
		}
		if (r == '\'' || r == '’') && !startOfWord {
			b.WriteRune(r)
			continue
		}
		b.WriteRune(r)
		startOfWord = true
	}
	return b.String()
}
