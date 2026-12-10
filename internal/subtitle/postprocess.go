package subtitle

import (
	"bytes"
	"encoding/binary"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var (
	reHIBrackets = regexp.MustCompile(`(?i)\[[^\]]*\]`)
	reHIParens   = regexp.MustCompile(`(?i)\([^)]*\)`)
	reHIMusic    = regexp.MustCompile(`[♪♫]+[^♪♫\n]*[♪♫]*`)
	reHISpeaker  = regexp.MustCompile(`(?m)^([A-Z][A-Z0-9 .'-]{1,24}:)\s*`)
	reMultiSpace = regexp.MustCompile(`[ \t]{2,}`)
)

// PostProcess normalizes encoding to UTF-8 (when cfg.UTF8Encode is true) and optionally
// strips Hearing Impaired annotations (when cfg.StripHearingImpaired is true).
func PostProcess(raw []byte, cfg Settings) []byte {
	data := raw
	if cfg.UTF8Encode {
		data = normalizeUTF8(data)
	}
	// Normalize line endings to LF for clean cross-player playback.
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	data = bytes.ReplaceAll(data, []byte("\r"), []byte("\n"))

	if cfg.StripHearingImpaired {
		data = stripHearingImpairedSRT(data)
	}
	return data
}

func normalizeUTF8(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	// Strip UTF-8 BOM.
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		raw = raw[3:]
	}
	// Handle UTF-16 LE BOM.
	if bytes.HasPrefix(raw, []byte{0xFF, 0xFE}) {
		return decodeUTF16(raw[2:], binary.LittleEndian)
	}
	// Handle UTF-16 BE BOM.
	if bytes.HasPrefix(raw, []byte{0xFE, 0xFF}) {
		return decodeUTF16(raw[2:], binary.BigEndian)
	}
	if utf8.Valid(raw) {
		return raw
	}
	// Fallback: convert Windows-1252 / Latin-1 single-byte encodings to UTF-8.
	var b strings.Builder
	b.Grow(len(raw) + len(raw)/8)
	for _, c := range raw {
		if c < 0x80 {
			b.WriteByte(c)
		} else {
			b.WriteRune(cp1252ToRune(c))
		}
	}
	return []byte(b.String())
}

func decodeUTF16(raw []byte, order binary.ByteOrder) []byte {
	n := len(raw) / 2
	u16 := make([]uint16, n)
	for i := range n {
		u16[i] = order.Uint16(raw[i*2 : i*2+2])
	}
	return []byte(string(utf16.Decode(u16)))
}

var cp1252Extras = map[byte]rune{
	0x80: '€', 0x82: '‚', 0x83: 'ƒ', 0x84: '„', 0x85: '…', 0x86: '†', 0x87: '‡',
	0x88: 'ˆ', 0x89: '‰', 0x8A: 'Š', 0x8B: '‹', 0x8C: 'Œ', 0x8E: 'Ž',
	0x91: '‘', 0x92: '’', 0x93: '“', 0x94: '”', 0x95: '•', 0x96: '–', 0x97: '—',
	0x98: '˜', 0x99: '™', 0x9A: 'š', 0x9B: '›', 0x9C: 'œ', 0x9E: 'ž', 0x9F: 'Ÿ',
}

func cp1252ToRune(b byte) rune {
	if r, ok := cp1252Extras[b]; ok {
		return r
	}
	return rune(b)
}

func stripHearingImpairedSRT(raw []byte) []byte {
	blocks := strings.Split(string(raw), "\n\n")
	var kept []string
	seq := 1
	for _, block := range blocks {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		if len(lines) < 3 || !strings.Contains(lines[1], "-->") {
			if strings.TrimSpace(block) != "" {
				kept = append(kept, strings.TrimSpace(block))
			}
			continue
		}
		timing := lines[1]
		var cleanedText []string
		for _, line := range lines[2:] {
			s := reHIBrackets.ReplaceAllString(line, "")
			s = reHIParens.ReplaceAllString(s, "")
			s = reHIMusic.ReplaceAllString(s, "")
			s = strings.TrimSpace(s)
			s = reHISpeaker.ReplaceAllString(s, "")
			s = reMultiSpace.ReplaceAllString(s, " ")
			s = strings.TrimSpace(s)
			s = strings.TrimPrefix(s, "-")
			s = strings.TrimSpace(s)
			if s != "" {
				cleanedText = append(cleanedText, s)
			}
		}
		if len(cleanedText) == 0 {
			continue
		}
		kept = append(kept, strings.Join(append([]string{itoa(seq), timing}, cleanedText...), "\n"))
		seq++
	}
	return []byte(strings.Join(kept, "\n\n") + "\n")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
