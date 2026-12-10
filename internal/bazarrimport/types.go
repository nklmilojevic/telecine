package bazarrimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// ErrInvalidInput marks caller-supplied Bazarr backup, URL, or option errors (mapped to HTTP 400).
var ErrInvalidInput = errors.New("invalid bazarr migration input")

// Options configures a Bazarr migration import run.
type Options struct {
	FromDB         string
	ConfigYAML     string
	BackupZip      string
	FromURL        string
	FromAPIKey     string
	TargetDB       string
	IncludeHistory bool
	DryRun         bool
	// SourceTimezone is an optional IANA timezone name (e.g. "America/New_York") used to
	// interpret naive wall-clock timestamps stored by Bazarr SQLite history/blocklist tables.
	// When empty, naive timestamps default to UTC.
	SourceTimezone string
	HTTPClient     *http.Client
	Redactor       *config.Redactor
	TargetStore    *store.Store
}

// EntityCounts summarizes import actions for a single entity type.
type EntityCounts struct {
	Total     int `json:"total"`
	Created   int `json:"created"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"`
}

// Counts groups entity counts across all Bazarr-imported entities.
type Counts struct {
	LanguageProfiles  EntityCounts `json:"languageProfiles"`
	Providers         EntityCounts `json:"providers"`
	Settings          EntityCounts `json:"settings"`
	MovieAssignments  EntityCounts `json:"movieAssignments"`
	SeriesAssignments EntityCounts `json:"seriesAssignments"`
	Blocklist         EntityCounts `json:"blocklist"`
	History           EntityCounts `json:"history"`
}

// SkippedProvider records an enabled Bazarr subtitle provider outside Telecine's supported set.
type SkippedProvider struct {
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	Implementation string `json:"implementation"`
	ConfigContract string `json:"configContract,omitempty"`
	Reason         string `json:"reason"`
}

// MaskedCredentialProvider records a provider whose credentials must be completed manually.
type MaskedCredentialProvider struct {
	Kind           string   `json:"kind"`
	Name           string   `json:"name"`
	Implementation string   `json:"implementation"`
	MaskedFields   []string `json:"maskedFields"`
}

// Report describes the outcome of a Bazarr import or dry-run.
type Report struct {
	Source             string                     `json:"source"`
	DryRun             bool                       `json:"dryRun"`
	Counts             Counts                     `json:"counts"`
	SkippedProviders   []SkippedProvider          `json:"skippedProviders"`
	MaskedSecretFields []MaskedCredentialProvider `json:"maskedSecretFields"`
	Warnings           []string                   `json:"warnings,omitempty"`
}

// FormatReportText formats a Report as a concise human-readable summary.
func FormatReportText(r Report) string {
	var b strings.Builder
	mode := "live"
	if r.DryRun {
		mode = "dry-run"
	}
	fmt.Fprintf(&b, "Bazarr import complete (%s, source=%s)\n", mode, r.Source)
	writeCount := func(label string, c EntityCounts) {
		fmt.Fprintf(&b, "  %-20s total=%d created=%d updated=%d unchanged=%d skipped=%d\n",
			label+":", c.Total, c.Created, c.Updated, c.Unchanged, c.Skipped)
	}
	writeCount("Language profiles", r.Counts.LanguageProfiles)
	writeCount("Providers", r.Counts.Providers)
	writeCount("Settings", r.Counts.Settings)
	writeCount("Movie profiles", r.Counts.MovieAssignments)
	writeCount("Series profiles", r.Counts.SeriesAssignments)
	writeCount("Blocklist", r.Counts.Blocklist)
	writeCount("History", r.Counts.History)

	if len(r.SkippedProviders) > 0 {
		b.WriteString("Skipped unsupported providers:\n")
		for _, sp := range r.SkippedProviders {
			fmt.Fprintf(&b, "  - [%s] %s: %s\n", sp.Kind, sp.Name, sp.Reason)
		}
	}
	if len(r.MaskedSecretFields) > 0 {
		b.WriteString("Providers requiring credentials in Telecine:\n")
		for _, mp := range r.MaskedSecretFields {
			fmt.Fprintf(&b, "  - [%s] %s: fields=%s\n", mp.Kind, mp.Name, strings.Join(mp.MaskedFields, ", "))
		}
	}
	if len(r.Warnings) > 0 {
		b.WriteString("Warnings:\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "  - %s\n", w)
		}
	}
	return b.String()
}

// --- Normalized Snapshot types ---

type Snapshot struct {
	Source             string
	Profiles           []BazarrProfile
	Providers          []BazarrProvider
	Settings           *BazarrSettings
	MovieAssignments   []BazarrMovieAssignment
	SeriesAssignments  []BazarrSeriesAssignment
	Blocklist          []BazarrBlocklistEntry
	History            []BazarrHistoryEntry
	SkippedProviders   []SkippedProvider
	MaskedSecretFields []MaskedCredentialProvider
	Warnings           []string
}

type BazarrProfile struct {
	BazarrID       int64
	Name           string
	Items          []subtitle.LanguageItem
	CutoffCode2    string
	MustContain    []string
	MustNotContain []string
}

type BazarrProvider struct {
	Kind               subtitle.ProviderKind
	Enabled            bool
	Priority           int
	OpenSubtitlesPatch *OpenSubtitlesPatch
}

// OpenSubtitlesPatch captures only the fields explicitly present in Bazarr's opensubtitlescom config
// so Telecine-specific fields (like baseUrl or an already-saved apiKey) are preserved.
type OpenSubtitlesPatch struct {
	APIKey                   string
	Username                 string
	Password                 string
	UseHash                  *bool
	IncludeAITranslated      *bool
	IncludeMachineTranslated *bool
}

type BazarrSettings struct {
	MinScoreMovie          *int
	MinScoreEpisode        *int
	UTF8Encode             *bool
	StripHearingImpaired   *bool
	UseEmbeddedSubtitles   *bool
	SingleLanguageNoSuffix *bool
	// DefaultMovieProfileSet distinguishes explicit enable/disable from absent config.
	// When true and DefaultMovieProfile == 0, Telecine's default profile is cleared.
	DefaultMovieProfileSet  bool
	DefaultMovieProfile     int64
	DefaultSeriesProfileSet bool
	DefaultSeriesProfile    int64
}

type BazarrMovieAssignment struct {
	TMDBID          int64
	IMDbID          string
	Title           string
	BazarrProfileID int64
}

type BazarrSeriesAssignment struct {
	TVDBID          int64
	IMDbID          string
	Title           string
	BazarrProfileID int64
}

type BazarrBlocklistEntry struct {
	MediaType     string // "movie" or "series"
	TMDBID        int64
	IMDbID        string
	TVDBID        int64
	SeasonNumber  int
	EpisodeNumber int
	Provider      string
	ProviderSubID string
	Language      string
	Timestamp     time.Time
}

type BazarrHistoryEntry struct {
	MediaType     string // "movie" or "series"
	TMDBID        int64
	IMDbID        string
	TVDBID        int64
	SeasonNumber  int
	EpisodeNumber int
	Action        string
	Provider      string
	Language      string
	Forced        bool
	HI            bool
	Score         float64
	SubtitlePath  string
	Description   string
	Timestamp     time.Time
	// SourceRef uniquely identifies the upstream Bazarr record (e.g. radarr:42) when
	// TMDB/TVDB/IMDb IDs are absent or not yet present in Telecine.
	SourceRef string
}

// --- Bazarr parsing helpers ---

type rawBazarrProfileItem struct {
	ID               any    `json:"id"`
	Language         string `json:"language"`
	HI               any    `json:"hi"`
	Forced           any    `json:"forced"`
	AudioExclude     any    `json:"audio_exclude"`
	AudioOnlyInclude any    `json:"audio_only_include"`
}

func parseBazarrProfileItems(profileName, rawJSON string, cutoffID *int64) ([]subtitle.LanguageItem, string, []string) {
	var rawItems []rawBazarrProfileItem
	if err := json.Unmarshal([]byte(strings.TrimSpace(rawJSON)), &rawItems); err != nil {
		return nil, "", nil
	}
	items := make([]subtitle.LanguageItem, 0, len(rawItems))
	var cutoffCode2 string
	var warnings []string
	trimmedName := strings.TrimSpace(profileName)
	if cutoffID != nil && *cutoffID == 65535 {
		warnings = append(warnings, fmt.Sprintf(
			"Bazarr profile %q uses Bazarr's \"Any\" language cutoff (65535), where any listed language satisfies the cutoff; Telecine omits that cutoff and will continue searching for all remaining missing languages in the profile",
			trimmedName,
		))
	}
	for _, ri := range rawItems {
		code2, ok := subtitle.NormalizeLanguageCode(ri.Language)
		if !ok {
			warnings = append(warnings, fmt.Sprintf("Skipped unsupported language %q in Bazarr profile %q", ri.Language, trimmedName))
			continue
		}
		forced := parseFlexBool(ri.Forced)
		hi := parseFlexBool(ri.HI)
		hiExcluded := isBazarrExcluded(ri.HI)
		if parseFlexBool(ri.AudioExclude) || parseFlexBool(ri.AudioOnlyInclude) {
			warnings = append(warnings, fmt.Sprintf(
				"Bazarr profile %q language %s uses audio_exclude/audio_only_include which Telecine does not model; imported without audio-track restriction",
				trimmedName, code2,
			))
		}
		items = append(items, subtitle.LanguageItem{
			Code2:  code2,
			Name:   subtitle.LanguageDisplayName(code2),
			Forced: forced,
			HI:     hi,
		})
		if cutoffID != nil && *cutoffID > 0 && *cutoffID != 65535 {
			if idVal, ok := parseFlexInt64(ri.ID); ok && idVal == *cutoffID {
				if forced || hi || hiExcluded {
					warnings = append(warnings, fmt.Sprintf(
						"Bazarr profile %q cutoff targets %s (forced=%t, hi=%t, hi_excluded=%t), which cannot be represented as a language-only cutoff in Telecine; omitted cutoff",
						trimmedName, code2, forced, hi, hiExcluded,
					))
				} else {
					cutoffCode2 = code2
				}
			}
		}
	}
	return items, cutoffCode2, warnings
}

func isBazarrExcluded(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(s), "excluded")
}

// parsePythonOrJSONStringList parses either a JSON array (["a","b"]) or a Python literal list
// (['Group, Inc.', 'O\'Brien']), preserving embedded commas and decoding standard backslash escapes.
func parsePythonOrJSONStringList(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "[]" || strings.EqualFold(s, "none") || strings.EqualFold(s, "null") {
		return []string{}
	}
	var arr []string
	if err := json.Unmarshal([]byte(s), &arr); err == nil {
		return trimNonEmpty(arr)
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		if parsed, ok := parsePythonQuotedList(s[1 : len(s)-1]); ok {
			return trimNonEmpty(parsed)
		}
	}
	return trimNonEmpty(strings.Split(s, ","))
}

func parsePythonQuotedList(inner string) ([]string, bool) {
	var out []string
	i := 0
	n := len(inner)
	for i < n {
		for i < n && (inner[i] == ' ' || inner[i] == '\t' || inner[i] == '\n' || inner[i] == '\r' || inner[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		if inner[i] == '\'' || inner[i] == '"' {
			quote := inner[i]
			i++
			var buf strings.Builder
			closed := false
			for i < n {
				ch := inner[i]
				if ch == '\\' && i+1 < n {
					i++
					switch inner[i] {
					case 'n':
						buf.WriteByte('\n')
					case 'r':
						buf.WriteByte('\r')
					case 't':
						buf.WriteByte('\t')
					case '\\', '\'', '"':
						buf.WriteByte(inner[i])
					default:
						buf.WriteByte('\\')
						buf.WriteByte(inner[i])
					}
					i++
					continue
				}
				if ch == quote {
					closed = true
					i++
					break
				}
				buf.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, false
			}
			out = append(out, buf.String())
		} else {
			start := i
			for i < n && inner[i] != ',' {
				i++
			}
			out = append(out, strings.TrimSpace(inner[start:i]))
		}
	}
	return out, true
}

func trimNonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseFlexBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return s == "true" || s == "1" || s == "yes"
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	default:
		return false
	}
}

func parseFlexInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case json.Number:
		i, err := x.Int64()
		return i, err == nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		i, err := strconv.ParseInt(s, 10, 64)
		return i, err == nil
	default:
		return 0, false
	}
}

// mapBazarrAction maps Bazarr v1.6.2 integer history action codes accurately.
func mapBazarrAction(action int) string {
	switch action {
	case 0:
		return "deleted"
	case 1:
		return "downloaded"
	case 2:
		return "manual"
	case 3:
		return "upgraded"
	case 4:
		return "uploaded"
	case 5:
		return "synced"
	case 6:
		return "translated"
	default:
		return fmt.Sprintf("action_%d", action)
	}
}

// parseBazarrTimestamp parses Bazarr timestamp strings in UTC without falling back to time.Now().
func parseBazarrTimestamp(raw string) (time.Time, bool) {
	t, ok, _ := parseBazarrTimestampInLocation(raw, time.UTC)
	return t, ok
}

// parseBazarrTimestampInLocation parses offset-bearing timestamps using their own offset
// and naive wall-clock timestamps using loc (returning wasNaive=true when loc was applied).
func parseBazarrTimestampInLocation(raw string, loc *time.Location) (time.Time, bool, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false, false
	}
	if loc == nil {
		loc = time.UTC
	}
	offsetLayouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999-07:00",
		"2006-01-02 15:04:05-07:00",
	}
	for _, layout := range offsetLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true, false
		}
	}
	naiveLayouts := []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range naiveLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t.UTC(), true, true
		}
	}
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil && sec > 0 {
		return time.Unix(sec, 0).UTC(), true, false
	}
	return time.Time{}, false, false
}

// formatTimestampCanonical encodes timestamps with full nanosecond precision when valid,
// or an explicit zero-time RFC3339 value when unknown so reruns stay deterministic.
func formatTimestampCanonical(t time.Time) string {
	if t.IsZero() {
		return time.Time{}.UTC().Format(time.RFC3339)
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// parseBazarrLangTag parses Bazarr language strings like "en", "en:hi", "en:forced", "pb".
func parseBazarrLangTag(raw string) (code2 string, forced, hi bool) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(raw)), ":")
	if len(parts) == 0 {
		return "", false, false
	}
	c, ok := subtitle.NormalizeLanguageCode(parts[0])
	if !ok {
		return "", false, false
	}
	for _, mod := range parts[1:] {
		switch mod {
		case "hi":
			hi = true
		case "forced":
			forced = true
		}
	}
	return c, forced, hi
}
