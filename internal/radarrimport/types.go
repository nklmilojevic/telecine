package radarrimport

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/organizer"
)

const maskedSecret = "********"

// Options configures a Radarr migration import run.
type Options struct {
	BackupZipPath  string
	DBPath         string
	ConfigXMLPath  string
	URL            string
	APIKey         string
	IncludeHistory bool
	PreserveAPIKey bool
	DryRun         bool
	// SkipMissingFiles confirms skipping movie files the source catalog lists that
	// are not on disk. Without it such a migration fails; its dry run lists them.
	SkipMissingFiles bool
	// ReviewedMissingFiles is the MissingFilesFingerprint of the preview the
	// user confirmed. When set, the migration fails unless the files missing
	// now are exactly those; when empty, SkipMissingFiles covers any.
	ReviewedMissingFiles string
}

// EntityCounts summarizes import actions for a single entity type.
type EntityCounts struct {
	Total     int `json:"total"`
	Created   int `json:"created"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"`
}

// SkippedProvider records a Radarr provider whose implementation is outside telecine's curated set.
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

// Report describes the outcome of a Radarr import or dry-run.
type Report struct {
	Source                 string                     `json:"source"`
	DryRun                 bool                       `json:"dryRun"`
	IncludeHistory         bool                       `json:"includeHistory"`
	PreservedAPIKey        bool                       `json:"preservedApiKey"`
	ExtractedAPIKey        string                     `json:"-"`
	RootFolders            EntityCounts               `json:"rootFolders"`
	Tags                   EntityCounts               `json:"tags"`
	QualityDefinitions     EntityCounts               `json:"qualityDefinitions"`
	CustomFormats          EntityCounts               `json:"customFormats"`
	QualityProfiles        EntityCounts               `json:"qualityProfiles"`
	RemotePathMappings     EntityCounts               `json:"remotePathMappings"`
	ImportExclusions       EntityCounts               `json:"importExclusions"`
	Movies                 EntityCounts               `json:"movies"`
	MovieAltTitles         EntityCounts               `json:"movieAltTitles"`
	MovieFiles             EntityCounts               `json:"movieFiles"`
	Indexers               EntityCounts               `json:"indexers"`
	DownloadClients        EntityCounts               `json:"downloadClients"`
	Notifications          EntityCounts               `json:"notifications"`
	Blocklist              EntityCounts               `json:"blocklist"`
	History                EntityCounts               `json:"history"`
	NamingUpdated          bool                       `json:"namingUpdated"`
	MediaManagementUpdated bool                       `json:"mediaManagementUpdated"`
	SkippedProviders       []SkippedProvider          `json:"skippedProviders"`
	MaskedSecretProviders  []MaskedCredentialProvider `json:"maskedSecretProviders"`
	Warnings               []string                   `json:"warnings,omitempty"`
	// MissingFiles lists movie files the source lists that are not on disk;
	// their rows are neither added nor updated, and existing rows are kept.
	MissingFiles []migrationfiles.MissingFile `json:"missingFiles"`
	// MissingFilesFingerprint identifies MissingFiles for ReviewedMissingFiles.
	MissingFilesFingerprint string `json:"missingFilesFingerprint"`

	// UnresolvedSecretProviders lists only fields that need re-entry at the destination.
	UnresolvedSecretProviders []MaskedCredentialProvider `json:"unresolvedSecretProviders"`
}

// ConfigXML holds fields extracted from Radarr's config.xml.
type ConfigXML struct {
	APIKey  string `xml:"ApiKey"`
	Port    int    `xml:"Port"`
	URLBase string `xml:"UrlBase"`
}

// ParseConfigXML parses Radarr's config.xml bytes.
func ParseConfigXML(data []byte) (ConfigXML, error) {
	var cfg ConfigXML
	if err := xml.Unmarshal(data, &cfg); err != nil {
		return ConfigXML{}, fmt.Errorf("parse config.xml: %w", err)
	}
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.URLBase = strings.TrimSpace(cfg.URLBase)
	return cfg, nil
}

// ReadConfigXMLFile reads and parses Radarr's config.xml from path.
func ReadConfigXMLFile(path string) (ConfigXML, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ConfigXML{}, fmt.Errorf("read config.xml %q: %w", path, err)
	}
	return ParseConfigXML(data)
}

// Snapshot is the normalized intermediate representation extracted from either
// offline Radarr SQLite/zip backups or live Radarr /api/v3 endpoints.
type Snapshot struct {
	Source                string
	RadarrAPIKey          string
	RootFolders           []domain.RootFolder
	Tags                  []domain.Tag
	Naming                *organizer.NamingConfig
	MediaManagement       *MediaManagementSnapshot
	RemotePathMappings    []domain.RemotePathMapping
	QualityDefinitions    []domain.QualityDefinition
	CustomFormats         []domain.CustomFormat
	QualityProfiles       []domain.QualityProfile
	ImportExclusions      []domain.ImportExclusion
	Movies                []domain.Movie
	MovieFiles            []domain.MovieFile
	Indexers              []domain.IndexerConfig
	DownloadClients       []domain.DownloadClientConfig
	Notifications         []domain.NotificationConfig
	Blocklist             []domain.BlocklistItem
	History               []domain.HistoryEvent
	SkippedProviders      []SkippedProvider
	MaskedSecretProviders []MaskedCredentialProvider
	Warnings              []string
}

// MediaManagementSnapshot holds Radarr media management & decision settings mapped to telecine's settings store.
type MediaManagementSnapshot struct {
	AutoUnmonitorPreviouslyDownloadedMovies bool     `json:"autoUnmonitorPreviouslyDownloadedMovies"`
	RecycleBin                              string   `json:"recycleBin"`
	RecycleBinCleanupDays                   int      `json:"recycleBinCleanupDays"`
	DownloadPropersAndRepacks               string   `json:"downloadPropersAndRepacks"`
	CreateEmptyMovieFolders                 bool     `json:"createEmptyMovieFolders"`
	DeleteEmptyFolders                      bool     `json:"deleteEmptyFolders"`
	FileDate                                string   `json:"fileDate"`
	RescanAfterRefresh                      string   `json:"rescanAfterRefresh"`
	AutoRenameFolders                       bool     `json:"autoRenameFolders"`
	PathsDefaultStatic                      bool     `json:"pathsDefaultStatic"`
	SetPermissionsLinux                     bool     `json:"setPermissionsLinux"`
	ChmodFolder                             string   `json:"chmodFolder"`
	ChownGroup                              string   `json:"chownGroup"`
	SkipFreeSpaceCheckWhenImporting         bool     `json:"skipFreeSpaceCheckWhenImporting"`
	MinimumFreeSpaceWhenImporting           int64    `json:"minimumFreeSpaceWhenImporting"`
	CopyUsingHardlinks                      bool     `json:"copyUsingHardlinks"`
	UseScriptImport                         bool     `json:"useScriptImport"`
	ScriptImportPath                        string   `json:"scriptImportPath"`
	ImportExtraFiles                        bool     `json:"importExtraFiles"`
	ExtraFileExtensions                     string   `json:"extraFileExtensions"`
	EnableMediaInfo                         bool     `json:"enableMediaInfo"`
	HardlinkEnabled                         *bool    `json:"hardlinkEnabled,omitempty"`
	RecycleBinPath                          string   `json:"recycleBinPath,omitempty"`
	EnableCompletedDownloadHandling         *bool    `json:"enableCompletedDownloadHandling,omitempty"`
	PreferIndexerFlags                      bool     `json:"preferIndexerFlags,omitempty"`
	MaximumSize                             int      `json:"maximumSize,omitempty"`
	MinimumAge                              int      `json:"minimumAge,omitempty"`
	Retention                               int      `json:"retention,omitempty"`
	AvailabilityDelay                       int      `json:"availabilityDelay,omitempty"`
	AllowHardcodedSubs                      bool     `json:"allowHardcodedSubs,omitempty"`
	WhitelistedHardcodedSubs                []string `json:"whitelistedHardcodedSubs,omitempty"`
}

func defaultMediaManagementSnapshot() MediaManagementSnapshot {
	hardlink := true
	cdh := true
	return MediaManagementSnapshot{
		RecycleBinCleanupDays:           7,
		DownloadPropersAndRepacks:       "preferAndUpgrade",
		FileDate:                        "none",
		RescanAfterRefresh:              "always",
		ChmodFolder:                     "755",
		MinimumFreeSpaceWhenImporting:   100,
		CopyUsingHardlinks:              true,
		ExtraFileExtensions:             "srt",
		EnableMediaInfo:                 true,
		HardlinkEnabled:                 &hardlink,
		EnableCompletedDownloadHandling: &cdh,
	}
}

// FormatReportText formats a Report as a concise human-readable summary.
func FormatReportText(r Report) string {
	var b strings.Builder
	mode := "live"
	if r.DryRun {
		mode = "dry-run"
	}
	fmt.Fprintf(&b, "Radarr import complete (%s, source=%s)\n", mode, r.Source)
	if r.PreservedAPIKey {
		b.WriteString("API key: preserved from Radarr\n")
	}
	writeCount := func(label string, c EntityCounts) {
		fmt.Fprintf(&b, "  %-22s total=%d created=%d updated=%d unchanged=%d skipped=%d\n",
			label+":", c.Total, c.Created, c.Updated, c.Unchanged, c.Skipped)
	}
	writeCount("Root folders", r.RootFolders)
	writeCount("Tags", r.Tags)
	writeCount("Quality definitions", r.QualityDefinitions)
	writeCount("Custom formats", r.CustomFormats)
	writeCount("Quality profiles", r.QualityProfiles)
	writeCount("Remote path mappings", r.RemotePathMappings)
	writeCount("Import exclusions", r.ImportExclusions)
	writeCount("Movies", r.Movies)
	writeCount("Alt titles", r.MovieAltTitles)
	writeCount("Movie files", r.MovieFiles)
	writeCount("Indexers", r.Indexers)
	writeCount("Download clients", r.DownloadClients)
	writeCount("Notifications", r.Notifications)
	writeCount("Blocklist", r.Blocklist)
	if r.IncludeHistory {
		writeCount("History", r.History)
	}
	fmt.Fprintf(&b, "  %-22s updated=%t\n", "Naming config:", r.NamingUpdated)
	fmt.Fprintf(&b, "  %-22s updated=%t\n", "Media management:", r.MediaManagementUpdated)

	if len(r.SkippedProviders) > 0 {
		b.WriteString("Skipped unsupported providers:\n")
		for _, sp := range r.SkippedProviders {
			fmt.Fprintf(&b, "  - [%s] %s (%s): %s\n", sp.Kind, sp.Name, sp.Implementation, sp.Reason)
		}
	}
	if len(r.UnresolvedSecretProviders) > 0 {
		b.WriteString("Providers needing credentials (re-enter secrets in Telecine):\n")
		for _, mp := range r.UnresolvedSecretProviders {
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

func cleanPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}

func parseRadarrTime(raw string) (time.Time, bool) {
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

func mapRadarrMovieStatusInt(v int) domain.MovieStatus {
	switch v {
	case -1:
		return domain.MovieStatusDeleted
	case 0:
		return domain.MovieStatusTBA
	case 1:
		return domain.MovieStatusAnnounced
	case 2:
		return domain.MovieStatusInCinemas
	case 3:
		return domain.MovieStatusReleased
	default:
		return domain.MovieStatusAnnounced
	}
}

func mapRadarrMovieStatusString(raw string) domain.MovieStatus {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "deleted":
		return domain.MovieStatusDeleted
	case "tba":
		return domain.MovieStatusTBA
	case "announced":
		return domain.MovieStatusAnnounced
	case "incinemas", "in_cinemas":
		return domain.MovieStatusInCinemas
	case "released":
		return domain.MovieStatusReleased
	default:
		return domain.MovieStatusAnnounced
	}
}

func mapRadarrAltTitleSourceInt(v int) domain.AltTitleSource {
	switch v {
	case 1:
		return domain.AltTitleSourceMappings
	case 2:
		return domain.AltTitleSourceUser
	case 3:
		return domain.AltTitleSourceIndexer
	default:
		return domain.AltTitleSourceTMDB
	}
}

func mapRadarrAltTitleSourceString(raw string) domain.AltTitleSource {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mappings":
		return domain.AltTitleSourceMappings
	case "user":
		return domain.AltTitleSourceUser
	case "indexer":
		return domain.AltTitleSourceIndexer
	default:
		return domain.AltTitleSourceTMDB
	}
}

func mapRadarrProtocolInt(v int) domain.Protocol {
	switch v {
	case 1:
		return domain.ProtocolUsenet
	case 2:
		return domain.ProtocolTorrent
	default:
		return domain.ProtocolUnknown
	}
}

func mapRadarrProtocolString(raw string) domain.Protocol {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "usenet":
		return domain.ProtocolUsenet
	case "torrent":
		return domain.ProtocolTorrent
	default:
		return domain.ProtocolUnknown
	}
}

func mapRadarrHistoryEventTypeInt(v int) (domain.HistoryEventType, bool) {
	switch v {
	case 1:
		return domain.HistoryEventGrabbed, true
	case 3:
		return domain.HistoryEventImported, true
	case 4:
		return domain.HistoryEventFailed, true
	case 6:
		return domain.HistoryEventDeleted, true
	case 8:
		return domain.HistoryEventRenamed, true
	default:
		return "", false
	}
}

func mapRadarrHistoryEventTypeString(raw string) (domain.HistoryEventType, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "grabbed":
		return domain.HistoryEventGrabbed, true
	case "downloadfolderimported", "imported":
		return domain.HistoryEventImported, true
	case "downloadfailed", "failed":
		return domain.HistoryEventFailed, true
	case "moviefiledeleted", "deleted":
		return domain.HistoryEventDeleted, true
	case "moviefilerenamed", "renamed":
		return domain.HistoryEventRenamed, true
	default:
		return "", false
	}
}

func mapRadarrHDRFormat(raw any) domain.HDRFormat {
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
	// Format is typically "HH:MM:SS.fffffff"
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

func mapRadarrMediaManagementEnum(val string, valid ...string) string {
	low := strings.ToLower(strings.TrimSpace(val))
	for _, v := range valid {
		if low == strings.ToLower(v) {
			return v
		}
	}
	if len(valid) > 0 {
		return valid[0]
	}
	return ""
}

func parseRadarrColonReplacement(raw any) organizer.ColonReplacementFormat {
	if raw == nil {
		return organizer.ColonReplacementSmart
	}
	switch x := raw.(type) {
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			if organizer.ColonReplacementFormat(n).Valid() {
				return organizer.ColonReplacementFormat(n)
			}
		}
		if f, ok := organizer.ParseColonReplacementFormat(x); ok {
			return f
		}
	default:
		if n, err := toInt(raw); err == nil && organizer.ColonReplacementFormat(n).Valid() {
			return organizer.ColonReplacementFormat(n)
		}
	}
	return organizer.ColonReplacementSmart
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
		if v, ok := pm.get("value"); ok && v != nil {
			if n, err := toInt(v); err == nil {
				if mapped, valid := domain.QualitySourceFromRadarrID(n); valid {
					src = mapped
				} else {
					return nil, fmt.Errorf("unknown quality source id %d", n)
				}
			} else if s, ok := v.(string); ok {
				cand := domain.QualitySource(strings.ToLower(strings.TrimSpace(s)))
				if !cand.Valid() {
					return nil, fmt.Errorf("unknown quality source %q", s)
				}
				src = cand
			}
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

	baseURL := strings.TrimSpace(pm.str("", "baseUrl"))
	apiPath := strings.TrimSpace(pm.str("/api", "apiPath"))
	if apiPath == "" {
		apiPath = "/api"
	}
	apiKey := pm.str("", "apiKey")
	cats := pm.intSlice([]int{2000, 2010, 2020, 2030, 2040, 2045, 2050, 2060}, "categories")
	addParams := pm.str("", "additionalParameters")
	multiLangs := pm.intSlice(nil, "multiLanguages")
	failDls := pm.intSlice(nil, "failDownloads")
	removeYear := pm.boolVal(false, "removeYear")

	var settings domain.IndexerSettings
	if kind == domain.IndexerKindTorznab {
		// In Radarr SQLite, seedCriteria is a nested object {"seedRatio": ..., "seedTime": ...}.
		// In Radarr API v3, fields are flattened as "seedCriteria.seedRatio" and "seedCriteria.seedTime".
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
	if mf := checkMaskedFields(pm, "apiKey"); len(mf) > 0 {
		masked = &MaskedCredentialProvider{
			Kind:           "indexer",
			Name:           name,
			Implementation: impl,
			MaskedFields:   mf,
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
		settings = domain.QBittorrentSettings{
			Host:               strings.TrimSpace(pm.str("localhost", "host")),
			Port:               pm.intVal(8080, "port"),
			UseSSL:             pm.boolVal(false, "useSsl"),
			URLBase:            strings.TrimSpace(pm.str("", "urlBase")),
			APIKey:             pm.str("", "apiKey"),
			Username:           pm.str("", "username"),
			Password:           pm.str("", "password"),
			Category:           pm.str("radarr", "movieCategory", "category"),
			PostImportCategory: pm.str("", "movieImportedCategory", "postImportCategory"),
			RecentPriority:     pm.intVal(0, "recentMoviePriority", "recentPriority"),
			OlderPriority:      pm.intVal(0, "olderMoviePriority", "olderPriority"),
			InitialState:       pm.intVal(0, "initialState"),
			SequentialOrder:    pm.boolVal(false, "sequentialOrder"),
			FirstAndLast:       pm.boolVal(false, "firstAndLast"),
			ContentLayout:      pm.intVal(0, "contentLayout"),
		}
		masked = checkMaskedFields(pm, "apiKey", "password")

	case strings.EqualFold(impl, "Transmission") || strings.EqualFold(contract, "TransmissionSettings"):
		kind = domain.DownloadClientKindTransmission
		settings = domain.TransmissionSettings{
			Host:               strings.TrimSpace(pm.str("localhost", "host")),
			Port:               pm.intVal(9091, "port"),
			UseSSL:             pm.boolVal(false, "useSsl"),
			URLBase:            pm.str("/transmission/", "urlBase"),
			Username:           pm.str("", "username"),
			Password:           pm.str("", "password"),
			Category:           pm.str("radarr", "movieCategory", "category"),
			PostImportCategory: pm.str("", "movieImportedCategory", "postImportCategory"),
			Directory:          pm.str("", "movieDirectory", "directory"),
			RecentPriority:     pm.intVal(0, "recentMoviePriority", "recentPriority"),
			OlderPriority:      pm.intVal(0, "olderMoviePriority", "olderPriority"),
			AddPaused:          pm.boolVal(false, "addPaused"),
		}
		masked = checkMaskedFields(pm, "password")

	case strings.EqualFold(impl, "Sabnzbd") || strings.EqualFold(contract, "SabnzbdSettings"):
		kind = domain.DownloadClientKindSABnzbd
		settings = domain.SABnzbdSettings{
			Host:           strings.TrimSpace(pm.str("localhost", "host")),
			Port:           pm.intVal(8080, "port"),
			UseSSL:         pm.boolVal(false, "useSsl"),
			URLBase:        strings.TrimSpace(pm.str("", "urlBase")),
			APIKey:         pm.str("", "apiKey"),
			Username:       pm.str("", "username"),
			Password:       pm.str("", "password"),
			Category:       pm.str("movies", "movieCategory", "category"),
			RecentPriority: pm.intVal(-100, "recentMoviePriority", "recentPriority"),
			OlderPriority:  pm.intVal(-100, "olderMoviePriority", "olderPriority"),
		}
		masked = checkMaskedFields(pm, "apiKey", "password")

	case strings.EqualFold(impl, "Nzbget") || strings.EqualFold(contract, "NzbgetSettings"):
		kind = domain.DownloadClientKindNZBGet
		settings = domain.NZBGetSettings{
			Host:           strings.TrimSpace(pm.str("localhost", "host")),
			Port:           pm.intVal(6789, "port"),
			UseSSL:         pm.boolVal(false, "useSsl"),
			URLBase:        strings.TrimSpace(pm.str("", "urlBase")),
			Username:       pm.str("nzbget", "username"),
			Password:       pm.str("", "password"),
			Category:       pm.str("Movies", "movieCategory", "category"),
			RecentPriority: pm.intVal(0, "recentMoviePriority", "recentPriority"),
			OlderPriority:  pm.intVal(0, "olderMoviePriority", "olderPriority"),
			AddPaused:      pm.boolVal(false, "addPaused"),
		}
		masked = checkMaskedFields(pm, "password")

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
			Name:           name,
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
		settings = domain.WebhookSettings{
			URL:      strings.TrimSpace(pm.str("", "url")),
			Method:   method,
			Username: pm.str("", "username"),
			Password: pm.str("", "password"),
			Headers:  headers,
		}
		masked = checkMaskedFields(pm, "password")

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
		settings = domain.AppriseSettings{
			ServerURL:        strings.TrimSpace(pm.str("", "serverUrl")),
			ConfigurationKey: strings.TrimSpace(pm.str("", "configurationKey")),
			StatelessURLs:    strings.TrimSpace(pm.str("", "statelessUrls")),
			NotificationType: notifType,
			Tags:             pm.strSlice(nil, "tags"),
			IncludePoster:    pm.boolVal(false, "includePoster"),
			AuthUsername:     pm.str("", "authUsername"),
			AuthPassword:     pm.str("", "authPassword"),
		}
		masked = checkMaskedFields(pm, "authPassword")

	case strings.EqualFold(impl, "PlexServer") || strings.EqualFold(contract, "PlexServerSettings"):
		kind = domain.NotificationKindPlex
		settings = domain.PlexSettings{
			Host:          strings.TrimSpace(pm.str("", "host")),
			Port:          pm.intVal(32400, "port"),
			UseSSL:        pm.boolVal(false, "useSsl"),
			URLBase:       strings.TrimSpace(pm.str("", "urlBase")),
			AuthToken:     pm.str("", "authToken"),
			UpdateLibrary: pm.boolVal(true, "updateLibrary"),
			MapFrom:       pm.str("", "mapFrom"),
			MapTo:         pm.str("", "mapTo"),
		}
		masked = checkMaskedFields(pm, "authToken")

	case strings.EqualFold(impl, "MediaBrowser") || strings.EqualFold(contract, "MediaBrowserSettings"):
		kind = domain.NotificationKindJellyfin
		host := strings.TrimSpace(pm.str("", "host"))
		port := pm.intVal(8096, "port")
		if host == "" {
			if addr := strings.TrimSpace(pm.str("", "address")); addr != "" {
				host = addr
			}
		}
		settings = domain.JellyfinSettings{
			Host:          host,
			Port:          port,
			UseSSL:        pm.boolVal(false, "useSsl"),
			URLBase:       strings.TrimSpace(pm.str("", "urlBase")),
			APIKey:        strings.TrimSpace(pm.str("", "apiKey")),
			Notify:        pm.boolVal(false, "notify"),
			UpdateLibrary: pm.boolVal(true, "updateLibrary"),
			MapFrom:       pm.str("", "mapFrom"),
			MapTo:         pm.str("", "mapTo"),
		}
		masked = checkMaskedFields(pm, "apiKey")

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
			Name:           name,
			Implementation: impl,
			MaskedFields:   masked,
		}
	}

	var mediaScope domain.MediaType
	if kind == domain.NotificationKindWebhook {
		mediaScope = domain.MediaTypeMovie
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
