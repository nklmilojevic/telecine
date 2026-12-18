package sonarrimport

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/store"
)

const maskedSecret = "********"

// Options configures a Sonarr migration import run.
type Options struct {
	FromDB           string
	BackupZip        string
	ConfigXML        string
	FromURL          string
	FromAPIKey       string
	TargetDB         string
	TargetConfigPath string
	TargetStore      *store.Store
	PreserveAPIKey   bool
	DryRun           bool
	// SkipMissingFiles confirms skipping episode files the source catalog lists that
	// are not on disk. Without it such a migration fails; its dry run lists them.
	SkipMissingFiles bool
	// ReviewedMissingFiles is the MissingFilesFingerprint of the preview the
	// user confirmed. When set, the migration fails unless the files missing
	// now are exactly those; when empty, SkipMissingFiles covers any.
	ReviewedMissingFiles string
	HTTPClient           *http.Client
	Redactor             *config.Redactor
	// Snapshot, when set, is the source already read, which Run applies
	// instead of reading it again.
	Snapshot *Snapshot
}

// EntityCounts summarizes import actions for a single entity type.
type EntityCounts struct {
	Total     int `json:"total"`
	Created   int `json:"created"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"`
}

// Counts holds per-entity migration counters for a Sonarr import.
type Counts struct {
	Series           EntityCounts `json:"series"`
	Seasons          EntityCounts `json:"seasons"`
	Episodes         EntityCounts `json:"episodes"`
	EpisodeFiles     EntityCounts `json:"episodeFiles"`
	QualityProfiles  EntityCounts `json:"qualityProfiles"`
	CustomFormats    EntityCounts `json:"customFormats"`
	RootFolders      EntityCounts `json:"rootFolders"`
	Indexers         EntityCounts `json:"indexers"`
	DownloadClients  EntityCounts `json:"downloadClients"`
	Notifications    EntityCounts `json:"notifications"`
	Tags             EntityCounts `json:"tags"`
	ImportExclusions EntityCounts `json:"importExclusions"`
	Blocklist        EntityCounts `json:"blocklist"`
	History          EntityCounts `json:"history"`
	NamingConfig     EntityCounts `json:"namingConfig"`
}

// SkippedProvider records a Sonarr provider whose implementation is outside telecine's curated set.
type SkippedProvider struct {
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	Implementation string `json:"implementation"`
	ConfigContract string `json:"configContract,omitempty"`
	Reason         string `json:"reason"`
}

// MaskedCredentialProvider records a provider imported from live API with masked secret fields.
type MaskedCredentialProvider struct {
	Kind           string   `json:"kind"`
	Name           string   `json:"name"`
	Implementation string   `json:"implementation"`
	MaskedFields   []string `json:"maskedFields"`
}

// ConfigXML holds fields extracted from Sonarr's config.xml.
type ConfigXML struct {
	APIKey  string `xml:"ApiKey"`
	Port    int    `xml:"Port"`
	URLBase string `xml:"UrlBase"`
}

// ParseConfigXML parses Sonarr's config.xml bytes.
func ParseConfigXML(data []byte) (ConfigXML, error) {
	var cfg ConfigXML
	if err := xml.Unmarshal(data, &cfg); err != nil {
		return ConfigXML{}, fmt.Errorf("parse config.xml: %w", err)
	}
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.URLBase = strings.TrimSpace(cfg.URLBase)
	return cfg, nil
}

// ReadConfigXMLFile reads and parses Sonarr's config.xml from path.
func ReadConfigXMLFile(path string) (ConfigXML, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ConfigXML{}, fmt.Errorf("read config.xml %q: %w", path, err)
	}
	return ParseConfigXML(data)
}

// Report describes the outcome of a Sonarr import or dry-run.
type Report struct {
	Source             string                     `json:"source"`
	DryRun             bool                       `json:"dryRun"`
	Counts             Counts                     `json:"counts"`
	SkippedProviders   []SkippedProvider          `json:"skippedProviders"`
	MaskedSecretFields []MaskedCredentialProvider `json:"maskedSecretFields"`
	Warnings           []string                   `json:"warnings,omitempty"`
	// MissingFiles lists episode files the source lists that are not on
	// disk; their rows are neither added nor updated, and existing rows are
	// kept.
	MissingFiles []migrationfiles.MissingFile `json:"missingFiles"`
	// MissingFilesFingerprint identifies MissingFiles for ReviewedMissingFiles.
	MissingFilesFingerprint string `json:"missingFilesFingerprint"`
	APIKeyPreserved         bool   `json:"apiKeyPreserved"`
	ExtractedAPIKey         string `json:"-"`
}

// SeriesBlocklistItem represents a Sonarr blocklist entry before mapping into Telecine's series_blocklist table.
type SeriesBlocklistItem struct {
	ID              int64
	SeriesID        int64
	EpisodeIDs      []int64
	SourceTitle     string
	Quality         domain.QualityModel
	Languages       []domain.Language
	Protocol        domain.Protocol
	Indexer         string
	IndexerFlags    domain.IndexerFlag
	TorrentInfoHash string
	Message         string
	PublishedDate   *time.Time
	Date            time.Time
}

// SeriesHistoryEvent represents a Sonarr history record before mapping into Telecine's history table.
type SeriesHistoryEvent struct {
	ID          int64
	SeriesID    int64
	EpisodeID   *int64
	SourceTitle string
	Quality     domain.QualityModel
	Languages   []domain.Language
	EventType   domain.HistoryEventType
	DownloadID  string
	Data        map[string]string
	Date        time.Time
}

// Snapshot is the normalized intermediate representation extracted from either
// offline Sonarr SQLite/zip backups or live Sonarr /api/v3 endpoints.
type Snapshot struct {
	Source             string
	SonarrAPIKey       string
	RootFolders        []domain.RootFolder
	Tags               []domain.Tag
	Naming             *domain.TVNamingConfig
	QualityDefinitions []domain.QualityDefinition
	CustomFormats      []domain.CustomFormat
	QualityProfiles    []domain.QualityProfile
	ImportExclusions   []domain.SeriesImportExclusion
	Series             []domain.Series
	Episodes           []domain.Episode
	EpisodeFiles       []domain.EpisodeFile
	Indexers           []domain.IndexerConfig
	DownloadClients    []domain.DownloadClientConfig
	Notifications      []domain.NotificationConfig
	Blocklist          []SeriesBlocklistItem
	History            []SeriesHistoryEvent
	SkippedProviders   []SkippedProvider
	MaskedSecretFields []MaskedCredentialProvider
	Warnings           []string
}

// FormatReportText formats a Report as a concise human-readable summary.
func FormatReportText(r Report) string {
	var b strings.Builder
	mode := "live"
	if r.DryRun {
		mode = "dry-run"
	}
	fmt.Fprintf(&b, "Sonarr import complete (%s, source=%s)\n", mode, r.Source)
	if r.APIKeyPreserved {
		b.WriteString("API key: preserved from Sonarr\n")
	}
	writeCount := func(label string, c EntityCounts) {
		fmt.Fprintf(&b, "  %-22s total=%d created=%d updated=%d unchanged=%d skipped=%d\n",
			label+":", c.Total, c.Created, c.Updated, c.Unchanged, c.Skipped)
	}
	writeCount("Root folders", r.Counts.RootFolders)
	writeCount("Tags", r.Counts.Tags)
	writeCount("Custom formats", r.Counts.CustomFormats)
	writeCount("Quality profiles", r.Counts.QualityProfiles)
	writeCount("Import exclusions", r.Counts.ImportExclusions)
	writeCount("Series", r.Counts.Series)
	writeCount("Seasons", r.Counts.Seasons)
	writeCount("Episode files", r.Counts.EpisodeFiles)
	writeCount("Episodes", r.Counts.Episodes)
	writeCount("Indexers", r.Counts.Indexers)
	writeCount("Download clients", r.Counts.DownloadClients)
	writeCount("Notifications", r.Counts.Notifications)
	writeCount("Blocklist", r.Counts.Blocklist)
	writeCount("History", r.Counts.History)
	writeCount("Naming config", r.Counts.NamingConfig)

	if len(r.SkippedProviders) > 0 {
		b.WriteString("Skipped unsupported providers:\n")
		for _, sp := range r.SkippedProviders {
			fmt.Fprintf(&b, "  - [%s] %s (%s): %s\n", sp.Kind, sp.Name, sp.Implementation, sp.Reason)
		}
	}
	if len(r.MaskedSecretFields) > 0 {
		b.WriteString("Providers with masked credentials (re-enter secrets in telecine):\n")
		for _, mp := range r.MaskedSecretFields {
			fmt.Fprintf(&b, "  - [%s] %s (%s): fields=%s\n", mp.Kind, mp.Name, mp.Implementation, strings.Join(mp.MaskedFields, ", "))
		}
	}
	b.WriteString(migrationfiles.FormatText(r.MissingFiles))
	if len(r.Warnings) > 0 {
		b.WriteString("Warnings:\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "  - %s\n", w)
		}
	}
	return b.String()
}

// --- Shared conversion helpers ---

func redactString(r *config.Redactor, s string) string {
	if r == nil || s == "" {
		return s
	}
	return r.RedactString(s)
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string        { return e.msg }
func (e *redactedError) Is(target error) bool { return errors.Is(e.cause, target) }

func redactErr(r *config.Redactor, err error) error {
	if r == nil || err == nil {
		return err
	}
	return &redactedError{msg: r.RedactString(err.Error()), cause: err}
}

func cleanPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}

func deriveRootFolderPath(itemPath string, sortedRootFolders []string) string {
	for _, rf := range sortedRootFolders {
		if itemPath == rf || strings.HasPrefix(itemPath, rf+string(filepath.Separator)) || (rf == "/" && strings.HasPrefix(itemPath, "/")) {
			return rf
		}
	}
	if itemPath == "" {
		return ""
	}
	return filepath.Dir(itemPath)
}

func parseSonarrTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999Z",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05Z",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func mapSonarrSeriesStatusInt(v int) domain.SeriesStatus {
	switch v {
	case 0:
		return domain.SeriesStatusContinuing
	case 1:
		return domain.SeriesStatusEnded
	case 2:
		return domain.SeriesStatusUpcoming
	case -1:
		return domain.SeriesStatusDeleted
	default:
		return domain.SeriesStatusContinuing
	}
}

func mapSonarrSeriesStatusString(raw string) domain.SeriesStatus {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "continuing", "0":
		return domain.SeriesStatusContinuing
	case "ended", "1":
		return domain.SeriesStatusEnded
	case "upcoming", "2":
		return domain.SeriesStatusUpcoming
	case "deleted", "-1":
		return domain.SeriesStatusDeleted
	default:
		return domain.SeriesStatusContinuing
	}
}

func mapSonarrSeriesStatusAny(raw any) domain.SeriesStatus {
	if raw == nil {
		return domain.SeriesStatusContinuing
	}
	if s, ok := raw.(string); ok {
		return mapSonarrSeriesStatusString(s)
	}
	if n, err := toInt(raw); err == nil {
		return mapSonarrSeriesStatusInt(n)
	}
	return domain.SeriesStatusContinuing
}

func mapSonarrSeriesTypeInt(v int) domain.SeriesType {
	switch v {
	case 0:
		return domain.SeriesTypeStandard
	case 1:
		return domain.SeriesTypeDaily
	case 2:
		return domain.SeriesTypeAnime
	default:
		return domain.SeriesTypeStandard
	}
}

func mapSonarrSeriesTypeString(raw string) domain.SeriesType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "standard", "0":
		return domain.SeriesTypeStandard
	case "daily", "1":
		return domain.SeriesTypeDaily
	case "anime", "2":
		return domain.SeriesTypeAnime
	default:
		return domain.SeriesTypeStandard
	}
}

func mapSonarrSeriesTypeAny(raw any) domain.SeriesType {
	if raw == nil {
		return domain.SeriesTypeStandard
	}
	if s, ok := raw.(string); ok {
		return mapSonarrSeriesTypeString(s)
	}
	if n, err := toInt(raw); err == nil {
		return mapSonarrSeriesTypeInt(n)
	}
	return domain.SeriesTypeStandard
}

func parseSonarrColonReplacement(raw any) domain.ColonReplacementStyle {
	if raw == nil {
		return domain.ColonReplacementStyleSmart
	}
	if s, ok := raw.(string); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "0", "delete":
			return domain.ColonReplacementStyleDelete
		case "1", "dash":
			return domain.ColonReplacementStyleDash
		case "2", "spacedash", "space_dash", "space-dash":
			return domain.ColonReplacementStyleSpaceDash
		case "3", "spacedashspace", "space_dash_space", "space-dash-space":
			return domain.ColonReplacementStyleSpaceDashSpace
		case "4", "smart":
			return domain.ColonReplacementStyleSmart
		case "5", "custom":
			return domain.ColonReplacementStyleCustom
		}
		return domain.ColonReplacementStyleSmart
	}
	if n, err := toInt(raw); err == nil {
		switch n {
		case 0:
			return domain.ColonReplacementStyleDelete
		case 1:
			return domain.ColonReplacementStyleDash
		case 2:
			return domain.ColonReplacementStyleSpaceDash
		case 3:
			return domain.ColonReplacementStyleSpaceDashSpace
		case 4:
			return domain.ColonReplacementStyleSmart
		case 5:
			return domain.ColonReplacementStyleCustom
		}
	}
	return domain.ColonReplacementStyleSmart
}

func parseSonarrMultiEpisodeStyle(raw any) domain.MultiEpisodeStyle {
	if raw == nil {
		return domain.MultiEpisodeStyleExtend
	}
	if s, ok := raw.(string); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "0", "extend":
			return domain.MultiEpisodeStyleExtend
		case "1", "duplicate":
			return domain.MultiEpisodeStyleDuplicate
		case "2", "repeat":
			return domain.MultiEpisodeStyleRepeat
		case "3", "scene":
			return domain.MultiEpisodeStyleScene
		case "4", "range":
			return domain.MultiEpisodeStyleRange
		case "5", "prefixedrange", "prefixed_range", "prefixed-range":
			return domain.MultiEpisodeStylePrefixedRange
		}
		return domain.MultiEpisodeStyleExtend
	}
	if n, err := toInt(raw); err == nil {
		switch n {
		case 0:
			return domain.MultiEpisodeStyleExtend
		case 1:
			return domain.MultiEpisodeStyleDuplicate
		case 2:
			return domain.MultiEpisodeStyleRepeat
		case 3:
			return domain.MultiEpisodeStyleScene
		case 4:
			return domain.MultiEpisodeStyleRange
		case 5:
			return domain.MultiEpisodeStylePrefixedRange
		}
	}
	return domain.MultiEpisodeStyleExtend
}

func mapSonarrProtocolString(raw string) domain.Protocol {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "usenet", "1":
		return domain.ProtocolUsenet
	case "torrent", "2":
		return domain.ProtocolTorrent
	default:
		return domain.ProtocolUnknown
	}
}

func mapSonarrHistoryEventTypeInt(v int) (domain.HistoryEventType, bool) {
	switch v {
	case 1:
		return domain.HistoryEventGrabbed, true
	case 2, 3:
		return domain.HistoryEventImported, true
	case 4:
		return domain.HistoryEventFailed, true
	case 5:
		return domain.HistoryEventDeleted, true
	case 6, 8:
		return domain.HistoryEventRenamed, true
	default:
		return "", false
	}
}

func mapSonarrHistoryEventTypeString(raw string) (domain.HistoryEventType, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "grabbed", "1":
		return domain.HistoryEventGrabbed, true
	case "seriesfolderimported", "downloadfolderimported", "imported", "2", "3":
		return domain.HistoryEventImported, true
	case "downloadfailed", "failed", "4":
		return domain.HistoryEventFailed, true
	case "episodefiledeleted", "deleted", "5":
		return domain.HistoryEventDeleted, true
	case "episodefilerenamed", "seriesfolderrenamed", "renamed", "6", "8":
		return domain.HistoryEventRenamed, true
	default:
		return "", false
	}
}

func mapSonarrHDRFormat(raw any) domain.HDRFormat {
	if raw == nil {
		return domain.HDRFormatNone
	}
	if s, ok := raw.(string); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "", "none", "0":
			return domain.HDRFormatNone
		case "pq10", "1":
			return domain.HDRFormatPQ10
		case "hdr10", "2":
			return domain.HDRFormatHDR10
		case "hdr10plus", "hdr10_plus", "3":
			return domain.HDRFormatHDR10Plus
		case "hlg10", "4":
			return domain.HDRFormatHLG10
		case "dolbyvision", "dolby_vision", "5":
			return domain.HDRFormatDolbyVision
		case "dolbyvisionhdr10", "dolby_vision_hdr10", "6":
			return domain.HDRFormatDolbyVisionHDR10
		case "dolbyvisionsdr", "dolby_vision_sdr", "7":
			return domain.HDRFormatDolbyVisionSDR
		case "dolbyvisionhlg", "dolby_vision_hlg", "8":
			return domain.HDRFormatDolbyVisionHLG
		case "dolbyvisionhdr10plus", "dolby_vision_hdr10_plus", "9":
			return domain.HDRFormatDolbyVisionHDR10Pl
		default:
			return domain.HDRFormatNone
		}
	}
	if n, err := toInt(raw); err == nil {
		switch n {
		case 1:
			return domain.HDRFormatPQ10
		case 2:
			return domain.HDRFormatHDR10
		case 3:
			return domain.HDRFormatHDR10Plus
		case 4:
			return domain.HDRFormatHLG10
		case 5:
			return domain.HDRFormatDolbyVision
		case 6:
			return domain.HDRFormatDolbyVisionHDR10
		case 7:
			return domain.HDRFormatDolbyVisionSDR
		case 8:
			return domain.HDRFormatDolbyVisionHLG
		case 9:
			return domain.HDRFormatDolbyVisionHDR10Pl
		}
	}
	return domain.HDRFormatNone
}

func parseClockDurationSeconds(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	parts := strings.Split(trimmed, ":")
	if len(parts) != 3 {
		return 0
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	secFloat, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0
	}
	return int(math.Round(float64(h*3600+m*60) + secFloat))
}

func languagesFromIDList(ids []int) []domain.Language {
	if len(ids) == 0 {
		return []domain.Language{domain.LanguageUnknown}
	}
	out := make([]domain.Language, 0, len(ids))
	for _, id := range ids {
		if l, ok := domain.LanguageByID(id); ok {
			out = append(out, l)
		} else {
			out = append(out, domain.Language{ID: id, Name: fmt.Sprintf("Language-%d", id)})
		}
	}
	return out
}

func qualityByIDOrUnknown(id int) domain.Quality {
	if q, ok := domain.QualityByID(id); ok {
		return q
	}
	return domain.Quality{ID: id, Name: domain.QualityUnknown.Name, Source: domain.QualitySourceUnknown, Modifier: domain.QualityModifierNone}
}

func parseSonarrRatingsJSON(raw string) domain.Ratings {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return domain.Ratings{}
	}
	var structured domain.Ratings
	if err := json.Unmarshal([]byte(trimmed), &structured); err == nil {
		if structured.IMDb != nil || structured.TMDB != nil || structured.Metacritic != nil || structured.RottenTomatoes != nil || structured.Trakt != nil {
			return structured
		}
	}
	var flat struct {
		Votes int     `json:"votes"`
		Value float64 `json:"value"`
	}
	if err := json.Unmarshal([]byte(trimmed), &flat); err == nil && (flat.Votes > 0 || flat.Value > 0) {
		return domain.Ratings{
			IMDb: &domain.Rating{
				Votes: flat.Votes,
				Value: flat.Value,
				Type:  domain.RatingTypeUser,
			},
		}
	}
	return domain.Ratings{}
}

// --- Shared field map & provider conversion ---

type propMap map[string]any

func newPropMapFromMap(raw map[string]any) propMap {
	pm := make(propMap, len(raw))
	for k, v := range raw {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk != "" {
			pm[lk] = v
		}
	}
	return pm
}

func (pm propMap) get(names ...string) (any, bool) {
	for _, n := range names {
		if v, ok := pm[strings.ToLower(n)]; ok {
			return v, true
		}
	}
	return nil, false
}

func (pm propMap) str(def string, names ...string) string {
	v, ok := pm.get(names...)
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(x)
	}
}

func (pm propMap) intVal(def int, names ...string) int {
	v, ok := pm.get(names...)
	if !ok || v == nil {
		return def
	}
	n, err := toInt(v)
	if err != nil {
		return def
	}
	return n
}

func (pm propMap) intPtr(names ...string) *int {
	v, ok := pm.get(names...)
	if !ok || v == nil {
		return nil
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
		return nil
	}
	n, err := toInt(v)
	if err != nil {
		return nil
	}
	return &n
}

func (pm propMap) floatVal(def float64, names ...string) float64 {
	v, ok := pm.get(names...)
	if !ok || v == nil {
		return def
	}
	f, err := toFloat(v)
	if err != nil {
		return def
	}
	return f
}

func (pm propMap) floatPtr(names ...string) *float64 {
	v, ok := pm.get(names...)
	if !ok || v == nil {
		return nil
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
		return nil
	}
	f, err := toFloat(v)
	if err != nil {
		return nil
	}
	return &f
}

func (pm propMap) boolVal(def bool, names ...string) bool {
	v, ok := pm.get(names...)
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(x)); err == nil {
			return b
		}
		return def
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	default:
		return def
	}
}

func (pm propMap) intSlice(def []int, names ...string) []int {
	v, ok := pm.get(names...)
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case []any:
		out := make([]int, 0, len(x))
		for _, elem := range x {
			if n, err := toInt(elem); err == nil {
				out = append(out, n)
			}
		}
		return out
	case []int:
		return append([]int(nil), x...)
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return []int{}
		}
		parts := strings.Split(trimmed, ",")
		out := make([]int, 0, len(parts))
		for _, part := range parts {
			if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil {
				out = append(out, n)
			}
		}
		return out
	default:
		return def
	}
}

func (pm propMap) strSlice(def []string, names ...string) []string {
	v, ok := pm.get(names...)
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, elem := range x {
			s := strings.TrimSpace(fmt.Sprint(elem))
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), x...)
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return []string{}
		}
		parts := strings.Split(trimmed, ",")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return def
	}
}

func toInt(v any) (int, error) {
	switch x := v.(type) {
	case int:
		return x, nil
	case int64:
		return int(x), nil
	case float64:
		return int(x), nil
	case json.Number:
		i, err := x.Int64()
		if err == nil {
			return int(i), nil
		}
		f, ferr := x.Float64()
		if ferr != nil {
			return 0, ferr
		}
		return int(f), nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, fmt.Errorf("empty integer string")
		}
		return strconv.Atoi(s)
	default:
		return 0, fmt.Errorf("cannot convert %T to int", v)
	}
}

func toFloat(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case int:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case json.Number:
		return x.Float64()
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, fmt.Errorf("empty float string")
		}
		return strconv.ParseFloat(s, 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to float64", v)
	}
}

func radarrFallbackQualitySourceFromID(id int) (domain.QualitySource, bool) {
	// Importer-only fallbacks for Radarr numeric enum IDs that may appear in mixed backups.
	switch id {
	case 8:
		return domain.QualitySourceWEBRip, true
	case 9:
		return domain.QualitySourceBluray, true
	default:
		return "", false
	}
}

func convertCustomFormatSpec(specType, name string, negate, required bool, pm propMap) (domain.CustomFormatSpec, error) {
	if idx := strings.LastIndex(specType, "."); idx >= 0 {
		specType = specType[idx+1:]
	}
	switch domain.CustomFormatSpecType(strings.TrimSpace(specType)) {
	case domain.CustomFormatSpecReleaseTitle:
		return domain.ReleaseTitleSpecification{
			Name:     name,
			Negate:   negate,
			Required: required,
			Pattern:  pm.str("", "value"),
		}, nil
	case domain.CustomFormatSpecReleaseGroup:
		return domain.ReleaseGroupSpecification{
			Name:     name,
			Negate:   negate,
			Required: required,
			Pattern:  pm.str("", "value"),
		}, nil
	case domain.CustomFormatSpecEdition:
		return domain.EditionSpecification{
			Name:     name,
			Negate:   negate,
			Required: required,
			Pattern:  pm.str("", "value"),
		}, nil
	case domain.CustomFormatSpecSource:
		src := domain.QualitySourceUnknown
		useSonarrSemantics := true
		if v, ok := pm.get("value"); ok && v != nil {
			if n, err := toInt(v); err == nil {
				if mapped, valid := domain.QualitySourceFromSonarrID(n); valid {
					src = mapped
				} else if mapped, valid := radarrFallbackQualitySourceFromID(n); valid {
					src = mapped
					useSonarrSemantics = false
				} else {
					return nil, fmt.Errorf("unknown quality source id %d", n)
				}
			} else if s, ok := v.(string); ok {
				mapped, valid := domain.QualitySourceFromSonarrName(s)
				if !valid {
					return nil, fmt.Errorf("unknown quality source %q", s)
				}
				src = mapped
			}
		}
		if useSonarrSemantics {
			return domain.NewSonarrSourceSpecification(name, negate, required, src), nil
		}
		return domain.SourceSpecification{
			Name:     name,
			Negate:   negate,
			Required: required,
			Source:   src,
		}, nil
	case domain.CustomFormatSpecResolution:
		return domain.ResolutionSpecification{
			Name:       name,
			Negate:     negate,
			Required:   required,
			Resolution: pm.intVal(0, "value"),
		}, nil
	case domain.CustomFormatSpecQualityModifier:
		mod := domain.QualityModifierNone
		if v, ok := pm.get("value"); ok && v != nil {
			if n, err := toInt(v); err == nil {
				if mapped, valid := domain.QualityModifierFromRadarrID(n); valid {
					mod = mapped
				} else {
					return nil, fmt.Errorf("unknown quality modifier id %d", n)
				}
			} else if s, ok := v.(string); ok {
				cand := domain.QualityModifier(strings.ToLower(strings.TrimSpace(s)))
				if !cand.Valid() {
					return nil, fmt.Errorf("unknown quality modifier %q", s)
				}
				mod = cand
			}
		}
		return domain.QualityModifierSpecification{
			Name:     name,
			Negate:   negate,
			Required: required,
			Modifier: mod,
		}, nil
	case domain.CustomFormatSpecLanguage:
		return domain.LanguageSpecification{
			Name:           name,
			Negate:         negate,
			Required:       required,
			LanguageID:     pm.intVal(0, "value"),
			ExceptLanguage: pm.boolVal(false, "exceptLanguage"),
		}, nil
	case domain.CustomFormatSpecIndexerFlag:
		return domain.IndexerFlagSpecification{
			Name:     name,
			Negate:   negate,
			Required: required,
			Flag:     domain.IndexerFlag(pm.intVal(0, "value")),
		}, nil
	case domain.CustomFormatSpecSize:
		return domain.SizeSpecification{
			Name:     name,
			Negate:   negate,
			Required: required,
			Min:      pm.floatVal(0, "min"),
			Max:      pm.floatVal(0, "max"),
		}, nil
	case domain.CustomFormatSpecYear:
		return domain.YearSpecification{
			Name:     name,
			Negate:   negate,
			Required: required,
			Min:      pm.intVal(0, "min"),
			Max:      pm.intVal(0, "max"),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported custom format specification %q", specType)
	}
}

func checkMaskedFields(pm propMap, candidates ...string) []string {
	var masked []string
	for _, field := range candidates {
		val := strings.TrimSpace(pm.str("", field))
		if val == maskedSecret {
			masked = append(masked, field)
		}
	}
	return masked
}

func scrubMasked(val string) string {
	if strings.TrimSpace(val) == maskedSecret {
		return ""
	}
	return val
}

func convertIndexer(
	id int64,
	name, impl, contract string,
	enableRSS, enableAuto, enableInteractive bool,
	priority int,
	tags []int64,
	pm propMap,
) (domain.IndexerConfig, *SkippedProvider, *MaskedCredentialProvider) {
	var kind domain.IndexerKind
	switch {
	case strings.EqualFold(impl, "Torznab") || strings.EqualFold(contract, "TorznabSettings"):
		kind = domain.IndexerKindTorznab
	case strings.EqualFold(impl, "Newznab") || strings.EqualFold(contract, "NewznabSettings"):
		kind = domain.IndexerKindNewznab
	default:
		return domain.IndexerConfig{}, &SkippedProvider{
			Kind:           "indexer",
			Name:           name,
			Implementation: impl,
			ConfigContract: contract,
			Reason:         fmt.Sprintf("unsupported indexer implementation %q", impl),
		}, nil
	}

	maskedFields := checkMaskedFields(pm, "apiKey")

	baseURL := strings.TrimSpace(pm.str("", "baseUrl"))
	apiPath := strings.TrimSpace(pm.str("/api", "apiPath"))
	if apiPath == "" {
		apiPath = "/api"
	}
	apiKey := scrubMasked(pm.str("", "apiKey"))
	cats := pm.intSlice([]int{5000, 5030, 5040}, "categories")
	addParams := pm.str("", "additionalParameters")
	multiLangs := pm.intSlice(nil, "multiLanguages")
	failDls := pm.intSlice(nil, "failDownloads")
	removeYear := pm.boolVal(false, "removeYear")

	var settings domain.IndexerSettings
	if kind == domain.IndexerKindTorznab {
		seedRatio := pm.floatPtr("seedCriteria.seedRatio", "seedRatio")
		seedTime := pm.intPtr("seedCriteria.seedTime", "seedTimeMinutes", "seedTime")
		if scRaw, ok := pm.get("seedCriteria"); ok && scRaw != nil {
			if scMap, ok := scRaw.(map[string]any); ok {
				scPM := newPropMapFromMap(scMap)
				if seedRatio == nil {
					seedRatio = scPM.floatPtr("seedRatio")
				}
				if seedTime == nil {
					seedTime = scPM.intPtr("seedTime", "seedTimeMinutes")
				}
			}
		}
		reqFlagInts := pm.intSlice(nil, "requiredFlags")
		reqFlags := make([]domain.IndexerFlag, 0, len(reqFlagInts))
		for _, rf := range reqFlagInts {
			reqFlags = append(reqFlags, domain.IndexerFlag(rf))
		}
		settings = domain.TorznabSettings{
			BaseURL:                              baseURL,
			APIPath:                              apiPath,
			APIKey:                               apiKey,
			Categories:                           cats,
			AdditionalParameters:                 addParams,
			MultiLanguages:                       multiLangs,
			FailDownloads:                        failDls,
			RemoveYear:                           removeYear,
			MinimumSeeders:                       pm.intVal(1, "minimumSeeders"),
			SeedRatio:                            seedRatio,
			SeedTimeMinutes:                      seedTime,
			RejectBlocklistedTorrentHashesOnGrab: pm.boolVal(false, "rejectBlocklistedTorrentHashesWhileGrabbing", "rejectBlocklistedTorrentHashesOnGrab"),
			RequiredFlags:                        reqFlags,
		}
	} else {
		settings = domain.NewznabSettings{
			BaseURL:              baseURL,
			APIPath:              apiPath,
			APIKey:               apiKey,
			Categories:           cats,
			AdditionalParameters: addParams,
			MultiLanguages:       multiLangs,
			FailDownloads:        failDls,
			RemoveYear:           removeYear,
		}
	}

	if priority <= 0 {
		priority = 25
	}
	enabled := enableRSS || enableAuto || enableInteractive

	var masked *MaskedCredentialProvider
	if len(maskedFields) > 0 {
		masked = &MaskedCredentialProvider{
			Kind:           "indexer",
			Name:           strings.TrimSpace(name),
			Implementation: impl,
			MaskedFields:   maskedFields,
		}
	}

	return domain.IndexerConfig{
		ID:                      id,
		Kind:                    kind,
		Name:                    strings.TrimSpace(name),
		Enabled:                 enabled,
		EnableRSS:               enableRSS,
		EnableAutomaticSearch:   enableAuto,
		EnableInteractiveSearch: enableInteractive,
		Priority:                priority,
		Tags:                    tags,
		Settings:                settings,
	}, nil, masked
}

func convertDownloadClient(
	id int64,
	name, impl, contract string,
	enable bool,
	priority int,
	removeCompleted, removeFailed bool,
	tags []int64,
	pm propMap,
) (domain.DownloadClientConfig, *SkippedProvider, *MaskedCredentialProvider) {
	var (
		kind     domain.DownloadClientKind
		settings domain.DownloadClientSettings
		masked   []string
	)

	switch {
	case strings.EqualFold(impl, "QBittorrent") || strings.EqualFold(contract, "QBittorrentSettings"):
		kind = domain.DownloadClientKindQBittorrent
		masked = checkMaskedFields(pm, "apiKey", "password")
		tvCat := pm.str("tv-sonarr", "tvCategory", "category", "movieCategory")
		settings = domain.QBittorrentSettings{
			Host:               strings.TrimSpace(pm.str("localhost", "host")),
			Port:               pm.intVal(8080, "port"),
			UseSSL:             pm.boolVal(false, "useSsl"),
			URLBase:            strings.TrimSpace(pm.str("", "urlBase")),
			APIKey:             scrubMasked(pm.str("", "apiKey")),
			Username:           pm.str("", "username"),
			Password:           scrubMasked(pm.str("", "password")),
			Category:           tvCat,
			TVCategory:         tvCat,
			PostImportCategory: pm.str("", "tvImportedCategory", "postImportCategory", "movieImportedCategory"),
			RecentPriority:     pm.intVal(0, "recentTvPriority", "recentPriority", "recentMoviePriority"),
			OlderPriority:      pm.intVal(0, "olderTvPriority", "olderPriority", "olderMoviePriority"),
			InitialState:       pm.intVal(0, "initialState"),
			SequentialOrder:    pm.boolVal(false, "sequentialOrder"),
			FirstAndLast:       pm.boolVal(false, "firstAndLast"),
			ContentLayout:      pm.intVal(0, "contentLayout"),
		}

	case strings.EqualFold(impl, "Transmission") || strings.EqualFold(contract, "TransmissionSettings"):
		kind = domain.DownloadClientKindTransmission
		masked = checkMaskedFields(pm, "password")
		tvCat := pm.str("tv-sonarr", "tvCategory", "category", "movieCategory")
		settings = domain.TransmissionSettings{
			Host:               strings.TrimSpace(pm.str("localhost", "host")),
			Port:               pm.intVal(9091, "port"),
			UseSSL:             pm.boolVal(false, "useSsl"),
			URLBase:            pm.str("/transmission/", "urlBase"),
			Username:           pm.str("", "username"),
			Password:           scrubMasked(pm.str("", "password")),
			Category:           tvCat,
			TVCategory:         tvCat,
			PostImportCategory: pm.str("", "tvImportedCategory", "postImportCategory", "movieImportedCategory"),
			Directory:          pm.str("", "tvDirectory", "directory", "movieDirectory"),
			RecentPriority:     pm.intVal(0, "recentTvPriority", "recentPriority", "recentMoviePriority"),
			OlderPriority:      pm.intVal(0, "olderTvPriority", "olderPriority", "olderMoviePriority"),
			AddPaused:          pm.boolVal(false, "addPaused"),
		}

	case strings.EqualFold(impl, "Sabnzbd") || strings.EqualFold(contract, "SabnzbdSettings"):
		kind = domain.DownloadClientKindSABnzbd
		masked = checkMaskedFields(pm, "apiKey", "password")
		tvCat := pm.str("tv", "tvCategory", "category", "movieCategory")
		settings = domain.SABnzbdSettings{
			Host:           strings.TrimSpace(pm.str("localhost", "host")),
			Port:           pm.intVal(8080, "port"),
			UseSSL:         pm.boolVal(false, "useSsl"),
			URLBase:        strings.TrimSpace(pm.str("", "urlBase")),
			APIKey:         scrubMasked(pm.str("", "apiKey")),
			Username:       pm.str("", "username"),
			Password:       scrubMasked(pm.str("", "password")),
			Category:       tvCat,
			TVCategory:     tvCat,
			RecentPriority: pm.intVal(-100, "recentTvPriority", "recentPriority", "recentMoviePriority"),
			OlderPriority:  pm.intVal(-100, "olderTvPriority", "olderPriority", "olderMoviePriority"),
		}

	case strings.EqualFold(impl, "Nzbget") || strings.EqualFold(contract, "NzbgetSettings"):
		kind = domain.DownloadClientKindNZBGet
		masked = checkMaskedFields(pm, "password")
		tvCat := pm.str("TV", "tvCategory", "category", "movieCategory")
		settings = domain.NZBGetSettings{
			Host:           strings.TrimSpace(pm.str("localhost", "host")),
			Port:           pm.intVal(6789, "port"),
			UseSSL:         pm.boolVal(false, "useSsl"),
			URLBase:        strings.TrimSpace(pm.str("", "urlBase")),
			Username:       pm.str("nzbget", "username"),
			Password:       scrubMasked(pm.str("", "password")),
			Category:       tvCat,
			TVCategory:     tvCat,
			RecentPriority: pm.intVal(0, "recentTvPriority", "recentPriority", "recentMoviePriority"),
			OlderPriority:  pm.intVal(0, "olderTvPriority", "olderPriority", "olderMoviePriority"),
			AddPaused:      pm.boolVal(false, "addPaused"),
		}

	case strings.EqualFold(impl, "TorrentBlackhole") || strings.EqualFold(contract, "TorrentBlackholeSettings"):
		kind = domain.DownloadClientKindBlackhole
		ext := strings.TrimSpace(pm.str(".magnet", "magnetFileExtension"))
		if ext == "" {
			ext = ".magnet"
		}
		settings = domain.BlackholeSettings{
			Protocol:            domain.ProtocolTorrent,
			Folder:              strings.TrimSpace(pm.str("", "torrentFolder", "folder")),
			WatchFolder:         strings.TrimSpace(pm.str("", "watchFolder")),
			SaveMagnetFiles:     pm.boolVal(false, "saveMagnetFiles"),
			MagnetFileExtension: ext,
			ReadOnly:            pm.boolVal(true, "readOnly"),
		}

	case strings.EqualFold(impl, "UsenetBlackhole") || strings.EqualFold(contract, "UsenetBlackholeSettings"):
		kind = domain.DownloadClientKindBlackhole
		settings = domain.BlackholeSettings{
			Protocol:    domain.ProtocolUsenet,
			Folder:      strings.TrimSpace(pm.str("", "nzbFolder", "folder")),
			WatchFolder: strings.TrimSpace(pm.str("", "watchFolder")),
		}

	default:
		return domain.DownloadClientConfig{}, &SkippedProvider{
			Kind:           "download_client",
			Name:           name,
			Implementation: impl,
			ConfigContract: contract,
			Reason:         fmt.Sprintf("unsupported download client implementation %q", impl),
		}, nil
	}

	if priority <= 0 {
		priority = 1
	}

	var maskedProv *MaskedCredentialProvider
	if len(masked) > 0 {
		maskedProv = &MaskedCredentialProvider{
			Kind:           "download_client",
			Name:           strings.TrimSpace(name),
			Implementation: impl,
			MaskedFields:   masked,
		}
	}

	return domain.DownloadClientConfig{
		ID:                       id,
		Kind:                     kind,
		Name:                     strings.TrimSpace(name),
		Enabled:                  enable,
		Priority:                 priority,
		RemoveCompletedDownloads: removeCompleted,
		RemoveFailedDownloads:    removeFailed,
		Tags:                     tags,
		Settings:                 settings,
	}, nil, maskedProv
}

func convertNotification(
	id int64,
	name, impl, contract string,
	triggers domain.NotificationTriggers,
	tags []int64,
	pm propMap,
) (domain.NotificationConfig, *SkippedProvider, *MaskedCredentialProvider) {
	var (
		kind     domain.NotificationKind
		settings domain.NotificationSettings
		masked   []string
	)

	switch {
	case strings.EqualFold(impl, "Webhook") || strings.EqualFold(contract, "WebhookSettings"):
		kind = domain.NotificationKindWebhook
		method := "POST"
		if strings.EqualFold(strings.TrimSpace(pm.str("1", "method")), "PUT") || pm.intVal(1, "method") == 2 {
			method = "PUT"
		}
		var headers []domain.WebhookHeader
		if hRaw, ok := pm.get("headers"); ok && hRaw != nil {
			if arr, ok := hRaw.([]any); ok {
				for _, elem := range arr {
					if m, ok := elem.(map[string]any); ok {
						rawKey, ok := m["key"]
						if !ok || rawKey == nil {
							continue
						}
						k := strings.TrimSpace(fmt.Sprint(rawKey))
						if k == "" {
							continue
						}
						val := ""
						if rawVal, ok := m["value"]; ok && rawVal != nil {
							val = fmt.Sprint(rawVal)
						}
						headers = append(headers, domain.WebhookHeader{Key: k, Value: val})
					}
				}
			}
		}
		masked = checkMaskedFields(pm, "password")
		settings = domain.WebhookSettings{
			URL:      strings.TrimSpace(pm.str("", "url")),
			Method:   method,
			Username: pm.str("", "username"),
			Password: scrubMasked(pm.str("", "password")),
			Headers:  headers,
		}

	case strings.EqualFold(impl, "Discord") || strings.EqualFold(contract, "DiscordSettings"):
		kind = domain.NotificationKindDiscord
		settings = domain.DiscordSettings{
			WebhookURL:              strings.TrimSpace(pm.str("", "webHookUrl", "webhookUrl")),
			Username:                pm.str("", "username"),
			Avatar:                  pm.str("", "avatar"),
			Author:                  pm.str("", "author"),
			GrabFields:              pm.intSlice(nil, "grabFields"),
			ImportFields:            pm.intSlice(nil, "importFields"),
			ManualInteractionFields: pm.intSlice(nil, "manualInteractionFields"),
		}

	case strings.EqualFold(impl, "Apprise") || strings.EqualFold(contract, "AppriseSettings"):
		kind = domain.NotificationKindApprise
		notifType := "info"
		switch strings.ToLower(strings.TrimSpace(pm.str("0", "notificationType"))) {
		case "1", "success":
			notifType = "success"
		case "2", "warning":
			notifType = "warning"
		case "3", "failure":
			notifType = "failure"
		}
		masked = checkMaskedFields(pm, "authPassword")
		settings = domain.AppriseSettings{
			ServerURL:        strings.TrimSpace(pm.str("", "serverUrl")),
			ConfigurationKey: strings.TrimSpace(pm.str("", "configurationKey")),
			StatelessURLs:    strings.TrimSpace(pm.str("", "statelessUrls")),
			NotificationType: notifType,
			Tags:             pm.strSlice(nil, "tags"),
			IncludePoster:    pm.boolVal(false, "includePoster"),
			AuthUsername:     pm.str("", "authUsername"),
			AuthPassword:     scrubMasked(pm.str("", "authPassword")),
		}

	case strings.EqualFold(impl, "PlexServer") || strings.EqualFold(contract, "PlexServerSettings"):
		kind = domain.NotificationKindPlex
		masked = checkMaskedFields(pm, "authToken")
		settings = domain.PlexSettings{
			Host:          strings.TrimSpace(pm.str("", "host")),
			Port:          pm.intVal(32400, "port"),
			UseSSL:        pm.boolVal(false, "useSsl"),
			URLBase:       strings.TrimSpace(pm.str("", "urlBase")),
			AuthToken:     scrubMasked(pm.str("", "authToken")),
			UpdateLibrary: pm.boolVal(true, "updateLibrary"),
			MapFrom:       pm.str("", "mapFrom"),
			MapTo:         pm.str("", "mapTo"),
		}

	case strings.EqualFold(impl, "MediaBrowser") || strings.EqualFold(contract, "MediaBrowserSettings"):
		kind = domain.NotificationKindJellyfin
		host := strings.TrimSpace(pm.str("", "host"))
		port := pm.intVal(8096, "port")
		if host == "" {
			if addr := strings.TrimSpace(pm.str("", "address")); addr != "" {
				host = addr
			}
		}
		masked = checkMaskedFields(pm, "apiKey")
		settings = domain.JellyfinSettings{
			Host:          host,
			Port:          port,
			UseSSL:        pm.boolVal(false, "useSsl"),
			URLBase:       strings.TrimSpace(pm.str("", "urlBase")),
			APIKey:        scrubMasked(strings.TrimSpace(pm.str("", "apiKey"))),
			Notify:        pm.boolVal(false, "notify"),
			UpdateLibrary: pm.boolVal(true, "updateLibrary"),
			MapFrom:       pm.str("", "mapFrom"),
			MapTo:         pm.str("", "mapTo"),
		}

	case strings.EqualFold(impl, "CustomScript") || strings.EqualFold(contract, "CustomScriptSettings"):
		kind = domain.NotificationKindCustomScript
		settings = domain.CustomScriptSettings{
			Path: strings.TrimSpace(pm.str("", "path")),
		}

	default:
		return domain.NotificationConfig{}, &SkippedProvider{
			Kind:           "notification",
			Name:           name,
			Implementation: impl,
			ConfigContract: contract,
			Reason:         fmt.Sprintf("unsupported notification implementation %q", impl),
		}, nil
	}

	enabled := triggers.OnGrab || triggers.OnDownload || triggers.OnUpgrade || triggers.OnRename ||
		triggers.OnMovieAdded || triggers.OnMovieDelete || triggers.OnMovieFileDelete ||
		triggers.OnMovieFileDeleteForUpgrade || triggers.OnHealthIssue || triggers.OnHealthRestored ||
		triggers.OnApplicationUpdate || triggers.OnManualInteractionRequired

	var maskedProv *MaskedCredentialProvider
	if len(masked) > 0 {
		maskedProv = &MaskedCredentialProvider{
			Kind:           "notification",
			Name:           strings.TrimSpace(name),
			Implementation: impl,
			MaskedFields:   masked,
		}
	}

	var mediaScope domain.MediaType
	if kind == domain.NotificationKindWebhook {
		mediaScope = domain.MediaTypeSeries
	}

	return domain.NotificationConfig{
		ID:         id,
		Kind:       kind,
		Name:       strings.TrimSpace(name),
		Enabled:    enabled,
		MediaScope: mediaScope,
		Triggers:   triggers,
		Tags:       tags,
		Settings:   settings,
	}, nil, maskedProv
}
