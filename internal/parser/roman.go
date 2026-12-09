package parser

import (
	"fmt"
	"strings"
)

const (
	// MinRomanNumeral is the smallest representable standard Roman numeral.
	MinRomanNumeral = 1
	// MaxRomanNumeral is the largest representable standard Roman numeral.
	MaxRomanNumeral = 3999

	defaultRomanMappingLimit = 20
)

var (
	romanThousands = []string{"MMM", "MM", "M"}
	romanHundreds  = []string{"CM", "DCCC", "DCC", "DC", "D", "CD", "CCC", "CC", "C"}
	romanTens      = []string{"XC", "LXXX", "LXX", "LX", "L", "XL", "XXX", "XX", "X"}
	romanUnits     = []string{"IX", "VIII", "VII", "VI", "V", "IV", "III", "II", "I"}
)

// ArabicRomanNumeral pairs an Arabic integer with its Roman numeral representation.
type ArabicRomanNumeral struct {
	Arabic       int
	ArabicString string
	Roman        string
	RomanLower   string
}

// ParseRomanNumeral converts a Roman numeral string into its integer value.
func ParseRomanNumeral(text string) (int, bool) {
	if text == "" {
		return 0, false
	}

	s := strings.ToUpper(text)
	value := 0

	consume := func(table []string, multiplier, maxLen int) {
		for i, prefix := range table {
			if strings.HasPrefix(s, prefix) {
				value += multiplier * (maxLen - i)
				s = s[len(prefix):]
				return
			}
		}
	}

	consume(romanThousands, 1000, 3)
	consume(romanHundreds, 100, 9)
	consume(romanTens, 10, 9)
	consume(romanUnits, 1, 9)

	if len(s) > 0 || value == 0 {
		return 0, false
	}
	return value, true
}

// FormatRomanNumeral formats n (1..3999) as an uppercase Roman numeral string.
func FormatRomanNumeral(n int) (string, error) {
	if n < MinRomanNumeral || n > MaxRomanNumeral {
		return "", fmt.Errorf("roman numeral out of range [%d..%d]: %d", MinRomanNumeral, MaxRomanNumeral, n)
	}

	thousands := n / 1000
	n %= 1000
	hundreds := n / 100
	n %= 100
	tens := n / 10
	units := n % 10

	var b strings.Builder
	if thousands > 0 {
		b.WriteString(romanThousands[3-thousands])
	}
	if hundreds > 0 {
		b.WriteString(romanHundreds[9-hundreds])
	}
	if tens > 0 {
		b.WriteString(romanTens[9-tens])
	}
	if units > 0 {
		b.WriteString(romanUnits[9-units])
	}
	return b.String(), nil
}

// ArabicRomanNumeralsMapping returns Arabic-to-Roman mappings from 1 up to upTo (defaults to 20 if <= 0).
func ArabicRomanNumeralsMapping(upTo int) []ArabicRomanNumeral {
	if upTo <= 0 {
		upTo = defaultRomanMappingLimit
	}
	if upTo > MaxRomanNumeral {
		upTo = MaxRomanNumeral
	}

	out := make([]ArabicRomanNumeral, 0, upTo)
	for i := 1; i <= upTo; i++ {
		roman, err := FormatRomanNumeral(i)
		if err != nil {
			break
		}
		out = append(out, ArabicRomanNumeral{
			Arabic:       i,
			ArabicString: fmt.Sprintf("%d", i),
			Roman:        roman,
			RomanLower:   strings.ToLower(roman),
		})
	}
	return out
}
