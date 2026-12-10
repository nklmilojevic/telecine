package prowlarrimport

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
	"github.com/nklmilojevic/telecine/internal/store"
)

const maskedSecret = "********"

// Options configures a Prowlarr migration import run.
type Options struct {
	FromDB           string
	BackupZip        string
	ConfigXML        string
	FromURL          string
	FromAPIKey       string
	TargetDB         string
	TargetConfigPath string
	PreserveAPIKey   bool
	DryRun           bool
	HTTPClient       *http.Client
	Redactor         *config.Redactor
	TargetStore      *store.Store
}

// EntityCounts summarizes import actions for a single entity type.
type EntityCounts struct {
	Total     int `json:"total"`
	Created   int `json:"created"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"`
}

// Counts groups entity counts across all Prowlarr-imported tables.
type Counts struct {
	Indexers        EntityCounts `json:"indexers"`
	IndexerProxies  EntityCounts `json:"indexerProxies"`
	DownloadClients EntityCounts `json:"downloadClients"`
	Notifications   EntityCounts `json:"notifications"`
	Tags            EntityCounts `json:"tags"`
}

// SkippedProvider records a Prowlarr provider whose implementation is outside Telecine's supported set.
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

// ConfigXML holds fields extracted from Prowlarr's config.xml.
type ConfigXML struct {
	APIKey  string `xml:"ApiKey"`
	Port    int    `xml:"Port"`
	URLBase string `xml:"UrlBase"`
}

// ParseConfigXML parses Prowlarr's config.xml bytes.
func ParseConfigXML(data []byte) (ConfigXML, error) {
	var cfg ConfigXML
	if err := xml.Unmarshal(data, &cfg); err != nil {
		return ConfigXML{}, fmt.Errorf("parse config.xml: %w", err)
	}
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.URLBase = strings.TrimSpace(cfg.URLBase)
	return cfg, nil
}

// ReadConfigXMLFile reads and parses Prowlarr's config.xml from path.
func ReadConfigXMLFile(path string) (ConfigXML, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ConfigXML{}, fmt.Errorf("read config.xml %q: %w", path, err)
	}
	return ParseConfigXML(data)
}

// Report describes the outcome of a Prowlarr import or dry-run.
type Report struct {
	Source             string                     `json:"source"`
	DryRun             bool                       `json:"dryRun"`
	Counts             Counts                     `json:"counts"`
	SkippedProviders   []SkippedProvider          `json:"skippedProviders"`
	MaskedSecretFields []MaskedCredentialProvider `json:"maskedSecretFields"`
	Warnings           []string                   `json:"warnings,omitempty"`
	APIKeyPreserved    bool                       `json:"apiKeyPreserved"`
	ExtractedAPIKey    string                     `json:"-"`
}

// FormatReportText formats a Report as a concise human-readable summary.
func FormatReportText(r Report) string {
	var b strings.Builder
	mode := "live"
	if r.DryRun {
		mode = "dry-run"
	}
	fmt.Fprintf(&b, "Prowlarr import complete (%s, source=%s)\n", mode, r.Source)
	if r.APIKeyPreserved {
		b.WriteString("API key: preserved from Prowlarr\n")
	}
	writeCount := func(label string, c EntityCounts) {
		fmt.Fprintf(&b, "  %-20s total=%d created=%d updated=%d unchanged=%d skipped=%d\n",
			label+":", c.Total, c.Created, c.Updated, c.Unchanged, c.Skipped)
	}
	writeCount("Tags", r.Counts.Tags)
	writeCount("Indexers", r.Counts.Indexers)
	writeCount("Indexer proxies", r.Counts.IndexerProxies)
	writeCount("Download clients", r.Counts.DownloadClients)
	writeCount("Notifications", r.Counts.Notifications)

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
	if len(r.Warnings) > 0 {
		b.WriteString("Warnings:\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "  - %s\n", w)
		}
	}
	return b.String()
}

// Snapshot is the normalized intermediate representation extracted from either
// offline Prowlarr SQLite/zip backups or live Prowlarr /api/v1 endpoints.
type Snapshot struct {
	Source             string
	ProwlarrAPIKey     string
	Tags               []domain.Tag
	Indexers           []domain.IndexerConfig
	IndexerProxies     []domain.IndexerProxyConfig
	DownloadClients    []domain.DownloadClientConfig
	Notifications      []domain.NotificationConfig
	SkippedProviders   []SkippedProvider
	MaskedSecretFields []MaskedCredentialProvider
	Warnings           []string

	rejectedProxySelectors []rejectedProxySelector
}

type indexerProxySettingsPayload struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	RequestTimeout int    `json:"requestTimeout"`
}

// --- Shared field map & conversion helpers ---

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
		trimmed := strings.TrimSpace(x)
		if b, err := strconv.ParseBool(trimmed); err == nil {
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
			if n, err := extractIntElement(elem); err == nil {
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
		if strings.HasPrefix(trimmed, "[") {
			var arr []any
			if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
				out := make([]int, 0, len(arr))
				for _, elem := range arr {
					if n, err := extractIntElement(elem); err == nil {
						out = append(out, n)
					}
				}
				return out
			}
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

func extractIntElement(elem any) (int, error) {
	if m, ok := elem.(map[string]any); ok {
		sub := newPropMapFromMap(m)
		if v, exists := sub.get("id", "value"); exists {
			return toInt(v)
		}
		return 0, fmt.Errorf("object missing id/value")
	}
	return toInt(elem)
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
	case strings.EqualFold(impl, "Cardigann") || strings.EqualFold(contract, "CardigannSettings"):
		return domain.IndexerConfig{}, &SkippedProvider{
			Kind:           "indexer",
			Name:           name,
			Implementation: impl,
			ConfigContract: contract,
			Reason:         "Cardigann indexers are not supported directly; expose via Torznab/Newznab or configure natively",
		}, nil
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

func convertIndexerProxy(
	id int64,
	name, impl, contract string,
	tags []int64,
	pm propMap,
) (domain.IndexerProxyConfig, *SkippedProvider, *MaskedCredentialProvider) {
	var (
		kind        domain.IndexerProxyKind
		defaultPort int
	)
	switch {
	case strings.EqualFold(impl, "Http") || strings.EqualFold(contract, "HttpProxySettings"):
		kind = domain.IndexerProxyKindHTTP
		defaultPort = 8080
	case strings.EqualFold(impl, "Socks5") || strings.EqualFold(contract, "Socks5ProxySettings"):
		kind = domain.IndexerProxyKindSOCKS5
		defaultPort = 1080
	case strings.EqualFold(impl, "FlareSolverr") || strings.EqualFold(contract, "FlareSolverrSettings"):
		kind = domain.IndexerProxyKindFlareSolverr
		defaultPort = 8191
	default:
		return domain.IndexerProxyConfig{}, &SkippedProvider{
			Kind:           "indexer_proxy",
			Name:           name,
			Implementation: impl,
			ConfigContract: contract,
			Reason:         fmt.Sprintf("unsupported indexer proxy implementation %q", impl),
		}, nil
	}

	host := strings.TrimSpace(pm.str("", "host"))
	if host == "" {
		return domain.IndexerProxyConfig{}, &SkippedProvider{
			Kind:           "indexer_proxy",
			Name:           name,
			Implementation: impl,
			ConfigContract: contract,
			Reason:         "missing required host",
		}, nil
	}

	port := pm.intVal(0, "port")
	if port <= 0 && kind == domain.IndexerProxyKindFlareSolverr {
		port = extractPortFromHost(host)
	}
	if port < 1 || port > 65535 {
		port = defaultPort
	}

	requestTimeout := pm.intVal(0, "requestTimeout")
	if requestTimeout < 0 {
		requestTimeout = 0
	}

	var masked *MaskedCredentialProvider
	if mf := checkMaskedFields(pm, "password"); len(mf) > 0 {
		masked = &MaskedCredentialProvider{
			Kind:           "indexer_proxy",
			Name:           name,
			Implementation: impl,
			MaskedFields:   mf,
		}
	}

	return domain.IndexerProxyConfig{
		ID:             id,
		Kind:           kind,
		Name:           strings.TrimSpace(name),
		Host:           host,
		Port:           port,
		Username:       pm.str("", "username"),
		Password:       pm.str("", "password"),
		RequestTimeout: requestTimeout,
		Tags:           tags,
	}, nil, masked
}

func extractPortFromHost(host string) int {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return 0
	}
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err == nil && u.Port() != "" {
			if p, perr := strconv.Atoi(u.Port()); perr == nil && p >= 1 && p <= 65535 {
				return p
			}
		}
		return 0
	}
	if _, portStr, err := net.SplitHostPort(trimmed); err == nil {
		if p, perr := strconv.Atoi(portStr); perr == nil && p >= 1 && p <= 65535 {
			return p
		}
	}
	return 0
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
			Category:           pm.str("prowlarr", "category", "movieCategory"),
			PostImportCategory: pm.str("", "postImportCategory", "movieImportedCategory"),
			RecentPriority:     pm.intVal(0, "recentPriority", "recentMoviePriority"),
			OlderPriority:      pm.intVal(0, "olderPriority", "olderMoviePriority"),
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
			Category:           pm.str("prowlarr", "category", "movieCategory"),
			PostImportCategory: pm.str("", "postImportCategory", "movieImportedCategory"),
			Directory:          pm.str("", "directory", "movieDirectory"),
			RecentPriority:     pm.intVal(0, "recentPriority", "recentMoviePriority"),
			OlderPriority:      pm.intVal(0, "olderPriority", "olderMoviePriority"),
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
			Category:       pm.str("prowlarr", "category", "movieCategory"),
			RecentPriority: pm.intVal(-100, "recentPriority", "recentMoviePriority"),
			OlderPriority:  pm.intVal(-100, "olderPriority", "olderMoviePriority"),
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
			Category:       pm.str("prowlarr", "category", "movieCategory"),
			RecentPriority: pm.intVal(0, "recentPriority", "recentMoviePriority"),
			OlderPriority:  pm.intVal(0, "olderPriority", "olderMoviePriority"),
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

	return domain.NotificationConfig{
		ID:       id,
		Kind:     kind,
		Name:     strings.TrimSpace(name),
		Enabled:  enabled,
		Triggers: triggers,
		Tags:     tags,
		Settings: settings,
	}, nil, maskedProv
}

func normalizeBaseURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return trimmed
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = migrationcred.CanonicalURLHost(u.Scheme, u.Host)
	if u.Host == "" {
		return trimmed
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.TrimRight(u.String(), "/")
}
