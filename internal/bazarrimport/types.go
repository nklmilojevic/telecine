package bazarrimport

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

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
	Kind     subtitle.ProviderKind
	Enabled  bool
	Priority int
	Settings json.RawMessage
}

type BazarrSettings struct {
	MinScoreMovie          *int
	MinScoreEpisode        *int
	UTF8Encode             *bool
	StripHearingImpaired   *bool
	UseEmbeddedSubtitles   *bool
	SingleLanguageNoSuffix *bool
	DefaultMovieProfile    *int64 // Bazarr profileId
	DefaultSeriesProfile   *int64 // Bazarr profileId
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
}

// --- Bazarr parsing helpers ---

type rawBazarrProfileItem struct {
	ID       any    `json:"id"`
	Language string `json:"language"`
	HI       any    `json:"hi"`
	Forced   any    `json:"forced"`
}

func parseBazarrProfileItems(rawJSON string, cutoffID *int64) ([]subtitle.LanguageItem, string) {
	var rawItems []rawBazarrProfileItem
	if err := json.Unmarshal([]byte(strings.TrimSpace(rawJSON)), &rawItems); err != nil {
		return nil, ""
	}
	items := make([]subtitle.LanguageItem, 0, len(rawItems))
	var cutoffCode2 string
	for _, ri := range rawItems {
		code2, ok := subtitle.NormalizeLanguageCode(ri.Language)
		if !ok {
			continue
		}
		items = append(items, subtitle.LanguageItem{
			Code2:  code2,
			Name:   subtitle.LanguageDisplayName(code2),
			Forced: parseFlexBool(ri.Forced),
			HI:     parseFlexBool(ri.HI),
		})
		if cutoffID != nil && *cutoffID > 0 && *cutoffID != 65535 {
			if idVal, ok := parseFlexInt64(ri.ID); ok && idVal == *cutoffID {
				cutoffCode2 = code2
			}
		}
	}
	return items, cutoffCode2
}

// parsePythonOrJSONStringList parses either a JSON array (["a","b"]) or a Python literal list (['a', 'b']).
func parsePythonOrJSONStringList(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "[]" || strings.EqualFold(s, "none") || strings.EqualFold(s, "null") {
		return []string{}
	}
	var arr []string
	if err := json.Unmarshal([]byte(s), &arr); err == nil {
		return trimNonEmpty(arr)
	}
	// Handle Python ast.literal_eval list format: ['WEB-DL', 'NTb']
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return []string{}
		}
		parts := strings.Split(inner, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			p = strings.Trim(p, `'"`)
			p = strings.TrimSpace(p)
			if p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	return trimNonEmpty(strings.Split(s, ","))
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

func mapBazarrAction(action int) string {
	switch action {
	case 0:
		return "deleted"
	case 3:
		return "upgraded"
	case 4:
		return "synced"
	default:
		return "downloaded"
	}
}

func parseBazarrTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Now().UTC()
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil && sec > 0 {
		return time.Unix(sec, 0).UTC()
	}
	return time.Now().UTC()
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
