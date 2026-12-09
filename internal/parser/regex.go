package parser

import (
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
)

// DefaultMatchTimeout is the per-match timeout enforced on all parser regular expressions
// to prevent catastrophic backtracking on untrusted inputs.
const DefaultMatchTimeout = 250 * time.Millisecond

var (
	registryMu      sync.Mutex
	compiledRegexes []*Regex
)

// Regex wraps regexp2.Regexp with an enforced per-match timeout.
type Regex struct {
	re *regexp2.Regexp
}

// CompileRegex compiles a .NET-compatible regular expression with the given options and match timeout.
// If timeout <= 0, DefaultMatchTimeout is used.
func CompileRegex(pattern string, opts regexp2.RegexOptions, timeout time.Duration) (*Regex, error) {
	if timeout <= 0 {
		timeout = DefaultMatchTimeout
	}
	re, err := regexp2.Compile(pattern, opts)
	if err != nil {
		return nil, err
	}
	re.MatchTimeout = timeout
	return &Regex{re: re}, nil
}

func mustCompile(pattern string, opts regexp2.RegexOptions) *Regex {
	r, err := CompileRegex(pattern, opts, DefaultMatchTimeout)
	if err != nil {
		panic("parser: invalid regex pattern: " + err.Error())
	}
	registryMu.Lock()
	compiledRegexes = append(compiledRegexes, r)
	registryMu.Unlock()
	return r
}

// CompiledRegexes returns a snapshot of all package-level compiled parser regexes.
func CompiledRegexes() []*Regex {
	registryMu.Lock()
	defer registryMu.Unlock()
	out := make([]*Regex, len(compiledRegexes))
	copy(out, compiledRegexes)
	return out
}

// Timeout returns the configured MatchTimeout on the underlying regexp2.Regexp.
func (r *Regex) Timeout() time.Duration {
	return r.re.MatchTimeout
}

// String returns the original pattern string.
func (r *Regex) String() string {
	return r.re.String()
}

// MatchString reports whether s matches the regular expression, returning any timeout error.
func (r *Regex) MatchString(s string) (bool, error) {
	return r.re.MatchString(s)
}

// IsMatch reports whether s matches the regular expression, returning false on error or timeout.
func (r *Regex) IsMatch(s string) bool {
	ok, err := r.re.MatchString(s)
	if err != nil {
		return false
	}
	return ok
}

// FindStringMatch returns the first match in s, or nil if none, returning any timeout error.
func (r *Regex) FindStringMatch(s string) (*regexp2.Match, error) {
	return r.re.FindStringMatch(s)
}

// FindMatch returns the first match in s, or nil on no match, error, or timeout.
func (r *Regex) FindMatch(s string) *regexp2.Match {
	m, err := r.re.FindStringMatch(s)
	if err != nil {
		return nil
	}
	return m
}

// FindAllMatches returns all non-overlapping matches in s, returning any timeout error.
func (r *Regex) FindAllMatches(s string) ([]*regexp2.Match, error) {
	var matches []*regexp2.Match
	m, err := r.re.FindStringMatch(s)
	if err != nil {
		return nil, err
	}
	for m != nil {
		matches = append(matches, m)
		m, err = r.re.FindNextMatch(m)
		if err != nil {
			return matches, err
		}
	}
	return matches, nil
}

// FindAll returns all non-overlapping matches in s, returning nil on error or timeout.
func (r *Regex) FindAll(s string) []*regexp2.Match {
	matches, err := r.FindAllMatches(s)
	if err != nil {
		return nil
	}
	return matches
}

// Replace replaces all occurrences of the pattern in input with replacement.
func (r *Regex) Replace(input, replacement string) (string, error) {
	return r.re.Replace(input, replacement, -1, -1)
}

// ReplaceAll replaces all occurrences of the pattern in input with replacement,
// returning input unchanged on error or timeout.
func (r *Regex) ReplaceAll(input, replacement string) string {
	out, err := r.re.Replace(input, replacement, -1, -1)
	if err != nil {
		return input
	}
	return out
}

// ReplaceFunc replaces all matches in input using fn.
func (r *Regex) ReplaceFunc(input string, fn regexp2.MatchEvaluator) (string, error) {
	return r.re.ReplaceFunc(input, fn, -1, -1)
}

// ReplaceAllFunc replaces all matches in input using fn, returning input unchanged on error or timeout.
func (r *Regex) ReplaceAllFunc(input string, fn regexp2.MatchEvaluator) string {
	out, err := r.re.ReplaceFunc(input, fn, -1, -1)
	if err != nil {
		return input
	}
	return out
}

// Split splits input around matches of r, matching .NET Regex.Split semantics for patterns
// without capturing groups.
func (r *Regex) Split(input string) ([]string, error) {
	matches, err := r.FindAllMatches(input)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return []string{input}, nil
	}
	runes := []rune(input)
	parts := make([]string, 0, len(matches)+1)
	last := 0
	for _, m := range matches {
		parts = append(parts, string(runes[last:m.Index]))
		last = m.Index + m.Length
	}
	parts = append(parts, string(runes[last:]))
	return parts, nil
}

type regexReplace struct {
	re          *Regex
	replacement string
}

func newRegexReplace(pattern, replacement string, opts regexp2.RegexOptions) regexReplace {
	return regexReplace{
		re:          mustCompile(pattern, opts),
		replacement: replacement,
	}
}

func (rr regexReplace) Replace(input string) string {
	return rr.re.ReplaceAll(input, rr.replacement)
}

func (rr regexReplace) TryReplace(input string) (string, bool) {
	matched := rr.re.IsMatch(input)
	if !matched {
		return input, false
	}
	return rr.re.ReplaceAll(input, rr.replacement), true
}

// Shared pre-cleaning patterns matching Radarr's ParserCommon.cs and FileExtensions.cs.
var (
	websitePrefixRegex = newRegexReplace(
		`^(?:(?:\[|\()\s*)?(?:www\.)?[-a-z0-9-]{1,256}\.(?<!Naruto-Kun\.)(?:[a-z]{2,6}\.[a-z]{2,6}|xn--[a-z0-9-]{4,}|[a-z]{2,})\b(?:\s*(?:\]|\))|[ -]{2,})[ -]*`,
		"",
		regexp2.IgnoreCase,
	)

	websitePostfixRegex = newRegexReplace(
		`(?:\[\s*)?(?:www\.)?[-a-z0-9-]{1,256}\.(?:xn--[a-z0-9-]{4,}|[a-z]{2,6})\b(?:\s*\])$`,
		"",
		regexp2.IgnoreCase,
	)

	cleanTorrentSuffixRegex = newRegexReplace(
		`\[(?:ettv|rartv|rarbg|cttv|publichd)\]$`,
		"",
		regexp2.IgnoreCase,
	)

	fileExtensionRegex = mustCompile(`\.[a-z0-9]{2,4}$`, regexp2.IgnoreCase)
)

var usenetExtensions = map[string]struct{}{
	".par2": {},
	".nzb":  {},
}

func removeFileExtension(title string) string {
	return fileExtensionRegex.ReplaceAllFunc(title, func(m regexp2.Match) string {
		ext := strings.ToLower(m.String())
		if _, ok := mediaFileExtensions[ext]; ok {
			return ""
		}
		if _, ok := usenetExtensions[ext]; ok {
			return ""
		}
		return m.String()
	})
}

func groupValue(m *regexp2.Match, name string) (string, bool) {
	if m == nil {
		return "", false
	}
	g := m.GroupByName(name)
	if g == nil || len(g.Captures) == 0 {
		return "", false
	}
	return g.String(), true
}
