package parser

import (
	"strings"

	"github.com/dlclark/regexp2"
)

const editionPattern = `\(?\b(?<edition>(((Recut.|Extended.|Ultimate.)?(Director.?s|Collector.?s|Theatrical|Ultimate|Extended|Despecialized|(Special|Rouge|Final|Assembly|Imperial|Diamond|Signature|Hunter|Rekall)(?=(.(Cut|Edition|Version)))|\d{2,3}(th)?.Anniversary)(?:.(Cut|Edition|Version))?(.(Extended|Uncensored|Remastered|Unrated|Uncut|Open.?Matte|IMAX|Fan.?Edit))?|((Uncensored|Remastered|Unrated|Uncut|Open?.Matte|IMAX|Fan.?Edit|Restored|((2|3|4)in1))))))\b\)?`

var reportEditionRegex = mustCompile(`^.+?`+editionPattern, regexp2.IgnoreCase)

// ParseEdition extracts a movie release edition (e.g. "Directors Cut", "Extended") from a title.
// Returns an empty string if no edition is detected.
func ParseEdition(title string) string {
	m := reportEditionRegex.FindMatch(title)
	if m == nil {
		return ""
	}
	val, ok := groupValue(m, "edition")
	if !ok || strings.TrimSpace(val) == "" {
		return ""
	}
	return strings.ReplaceAll(val, ".", " ")
}
