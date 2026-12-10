package domain

import (
	"encoding/json"
	"fmt"
	"time"
)

// Protocol identifies a release transfer protocol.
type Protocol string

const (
	ProtocolUnknown Protocol = "unknown"
	ProtocolUsenet  Protocol = "usenet"
	ProtocolTorrent Protocol = "torrent"
)

// Valid reports whether p is a recognized Protocol.
func (p Protocol) Valid() bool {
	switch p {
	case ProtocolUnknown, ProtocolUsenet, ProtocolTorrent:
		return true
	default:
		return false
	}
}

// IndexerKind identifies supported indexer implementations.
type IndexerKind string

const (
	IndexerKindTorznab IndexerKind = "torznab"
	IndexerKindNewznab IndexerKind = "newznab"
)

// Valid reports whether k is a supported IndexerKind.
func (k IndexerKind) Valid() bool {
	return k == IndexerKindTorznab || k == IndexerKindNewznab
}

// IndexerSettings is a sealed interface for typed indexer settings.
type IndexerSettings interface {
	IndexerKind() IndexerKind
	isIndexerSettings()
}

// NewznabSettings holds typed configuration for a Newznab indexer.
type NewznabSettings struct {
	BaseURL              string `json:"baseUrl"`
	APIPath              string `json:"apiPath"`
	APIKey               string `json:"apiKey"`
	Categories           []int  `json:"categories"`
	AdditionalParameters string `json:"additionalParameters,omitempty"`
	MultiLanguages       []int  `json:"multiLanguages,omitempty"`
	FailDownloads        []int  `json:"failDownloads,omitempty"`
	RemoveYear           bool   `json:"removeYear"`
}

func (NewznabSettings) IndexerKind() IndexerKind { return IndexerKindNewznab }
func (NewznabSettings) isIndexerSettings()       {}

// TorznabSettings holds typed configuration for a Torznab indexer.
type TorznabSettings struct {
	BaseURL                              string        `json:"baseUrl"`
	APIPath                              string        `json:"apiPath"`
	APIKey                               string        `json:"apiKey"`
	Categories                           []int         `json:"categories"`
	AdditionalParameters                 string        `json:"additionalParameters,omitempty"`
	MultiLanguages                       []int         `json:"multiLanguages,omitempty"`
	FailDownloads                        []int         `json:"failDownloads,omitempty"`
	RemoveYear                           bool          `json:"removeYear"`
	MinimumSeeders                       int           `json:"minimumSeeders"`
	SeedRatio                            *float64      `json:"seedRatio,omitempty"`
	SeedTimeMinutes                      *int          `json:"seedTimeMinutes,omitempty"`
	RejectBlocklistedTorrentHashesOnGrab bool          `json:"rejectBlocklistedTorrentHashesOnGrab"`
	RequiredFlags                        []IndexerFlag `json:"requiredFlags,omitempty"`
}

func (TorznabSettings) IndexerKind() IndexerKind { return IndexerKindTorznab }
func (TorznabSettings) isIndexerSettings()       {}

// IndexerConfig stores a configured indexer and its typed settings.
type IndexerConfig struct {
	ID                      int64           `json:"id"`
	Kind                    IndexerKind     `json:"kind"`
	Name                    string          `json:"name"`
	Enabled                 bool            `json:"enabled"`
	EnableRSS               bool            `json:"enableRss"`
	EnableAutomaticSearch   bool            `json:"enableAutomaticSearch"`
	EnableInteractiveSearch bool            `json:"enableInteractiveSearch"`
	Priority                int             `json:"priority"`
	Tags                    []int64         `json:"tags,omitempty"`
	Settings                IndexerSettings `json:"settings"`
}

// Validate checks that Kind and Settings match and are valid.
func (c IndexerConfig) Validate() error {
	if !c.Kind.Valid() {
		return fmt.Errorf("unknown indexer kind %q", c.Kind)
	}
	if c.Settings == nil {
		return fmt.Errorf("indexer %q requires settings", c.Name)
	}
	if c.Settings.IndexerKind() != c.Kind {
		return fmt.Errorf("indexer kind %q does not match settings kind %q", c.Kind, c.Settings.IndexerKind())
	}
	return nil
}

// UnmarshalIndexerSettings decodes settings JSON according to kind.
func UnmarshalIndexerSettings(kind IndexerKind, data []byte) (IndexerSettings, error) {
	switch kind {
	case IndexerKindNewznab:
		var s NewznabSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case IndexerKindTorznab:
		var s TorznabSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unknown indexer kind %q", kind)
	}
}

// DownloadClientKind identifies supported download client implementations.
type DownloadClientKind string

const (
	DownloadClientKindQBittorrent  DownloadClientKind = "qbittorrent"
	DownloadClientKindTransmission DownloadClientKind = "transmission"
	DownloadClientKindSABnzbd      DownloadClientKind = "sabnzbd"
	DownloadClientKindNZBGet       DownloadClientKind = "nzbget"
	DownloadClientKindBlackhole    DownloadClientKind = "blackhole"
)

// Valid reports whether k is a supported DownloadClientKind.
func (k DownloadClientKind) Valid() bool {
	switch k {
	case DownloadClientKindQBittorrent, DownloadClientKindTransmission, DownloadClientKindSABnzbd, DownloadClientKindNZBGet, DownloadClientKindBlackhole:
		return true
	default:
		return false
	}
}

// DownloadClientSettings is a sealed interface for typed download client settings.
type DownloadClientSettings interface {
	DownloadClientKind() DownloadClientKind
	isDownloadClientSettings()
}

// QBittorrentSettings holds typed configuration for qBittorrent.
type QBittorrentSettings struct {
	Host               string `json:"host"`
	Port               int    `json:"port"`
	UseSSL             bool   `json:"useSsl"`
	URLBase            string `json:"urlBase,omitempty"`
	APIKey             string `json:"apiKey,omitempty"`
	Username           string `json:"username,omitempty"`
	Password           string `json:"password,omitempty"`
	Category           string `json:"category"`
	TVCategory         string `json:"tvCategory,omitempty"`
	PostImportCategory string `json:"postImportCategory,omitempty"`
	RecentPriority     int    `json:"recentPriority"`
	OlderPriority      int    `json:"olderPriority"`
	InitialState       int    `json:"initialState"`
	SequentialOrder    bool   `json:"sequentialOrder"`
	FirstAndLast       bool   `json:"firstAndLast"`
	ContentLayout      int    `json:"contentLayout"`
}

func (QBittorrentSettings) DownloadClientKind() DownloadClientKind {
	return DownloadClientKindQBittorrent
}
func (QBittorrentSettings) isDownloadClientSettings() {}

// TransmissionSettings holds typed configuration for Transmission.
type TransmissionSettings struct {
	Host               string `json:"host"`
	Port               int    `json:"port"`
	UseSSL             bool   `json:"useSsl"`
	URLBase            string `json:"urlBase"`
	Username           string `json:"username,omitempty"`
	Password           string `json:"password,omitempty"`
	Category           string `json:"category,omitempty"`
	TVCategory         string `json:"tvCategory,omitempty"`
	PostImportCategory string `json:"postImportCategory,omitempty"`
	Directory          string `json:"directory,omitempty"`
	RecentPriority     int    `json:"recentPriority"`
	OlderPriority      int    `json:"olderPriority"`
	AddPaused          bool   `json:"addPaused"`
}

func (TransmissionSettings) DownloadClientKind() DownloadClientKind {
	return DownloadClientKindTransmission
}
func (TransmissionSettings) isDownloadClientSettings() {}

// SABnzbdSettings holds typed configuration for SABnzbd.
type SABnzbdSettings struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	UseSSL         bool   `json:"useSsl"`
	URLBase        string `json:"urlBase,omitempty"`
	APIKey         string `json:"apiKey,omitempty"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	Category       string `json:"category"`
	TVCategory     string `json:"tvCategory,omitempty"`
	RecentPriority int    `json:"recentPriority"`
	OlderPriority  int    `json:"olderPriority"`
}

func (SABnzbdSettings) DownloadClientKind() DownloadClientKind { return DownloadClientKindSABnzbd }
func (SABnzbdSettings) isDownloadClientSettings()              {}

// NZBGetSettings holds typed configuration for NZBGet.
type NZBGetSettings struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	UseSSL         bool   `json:"useSsl"`
	URLBase        string `json:"urlBase,omitempty"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	Category       string `json:"category"`
	TVCategory     string `json:"tvCategory,omitempty"`
	RecentPriority int    `json:"recentPriority"`
	OlderPriority  int    `json:"olderPriority"`
	AddPaused      bool   `json:"addPaused"`
}

func (NZBGetSettings) DownloadClientKind() DownloadClientKind { return DownloadClientKindNZBGet }
func (NZBGetSettings) isDownloadClientSettings()              {}

// BlackholeSettings holds typed configuration for torrent/usenet blackhole folders.
type BlackholeSettings struct {
	Protocol            Protocol `json:"protocol"`
	Folder              string   `json:"folder"`
	WatchFolder         string   `json:"watchFolder"`
	SaveMagnetFiles     bool     `json:"saveMagnetFiles"`
	MagnetFileExtension string   `json:"magnetFileExtension,omitempty"`
	ReadOnly            bool     `json:"readOnly"`
}

func (BlackholeSettings) DownloadClientKind() DownloadClientKind { return DownloadClientKindBlackhole }
func (BlackholeSettings) isDownloadClientSettings()              {}

// DownloadClientConfig stores a configured download client and its typed settings.
type DownloadClientConfig struct {
	ID                       int64                  `json:"id"`
	Kind                     DownloadClientKind     `json:"kind"`
	Name                     string                 `json:"name"`
	Enabled                  bool                   `json:"enabled"`
	Priority                 int                    `json:"priority"`
	RemoveCompletedDownloads bool                   `json:"removeCompletedDownloads"`
	RemoveFailedDownloads    bool                   `json:"removeFailedDownloads"`
	Tags                     []int64                `json:"tags,omitempty"`
	Settings                 DownloadClientSettings `json:"settings"`
}

// Validate checks that Kind and Settings match and are valid.
func (c DownloadClientConfig) Validate() error {
	if !c.Kind.Valid() {
		return fmt.Errorf("unknown download client kind %q", c.Kind)
	}
	if c.Settings == nil {
		return fmt.Errorf("download client %q requires settings", c.Name)
	}
	if c.Settings.DownloadClientKind() != c.Kind {
		return fmt.Errorf("download client kind %q does not match settings kind %q", c.Kind, c.Settings.DownloadClientKind())
	}
	return nil
}

// UnmarshalDownloadClientSettings decodes settings JSON according to kind.
func UnmarshalDownloadClientSettings(kind DownloadClientKind, data []byte) (DownloadClientSettings, error) {
	switch kind {
	case DownloadClientKindQBittorrent:
		var s QBittorrentSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case DownloadClientKindTransmission:
		var s TransmissionSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case DownloadClientKindSABnzbd:
		var s SABnzbdSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case DownloadClientKindNZBGet:
		var s NZBGetSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case DownloadClientKindBlackhole:
		var s BlackholeSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unknown download client kind %q", kind)
	}
}

// NotificationKind identifies supported notification and media server connections.
type NotificationKind string

const (
	NotificationKindWebhook      NotificationKind = "webhook"
	NotificationKindDiscord      NotificationKind = "discord"
	NotificationKindApprise      NotificationKind = "apprise"
	NotificationKindPlex         NotificationKind = "plex"
	NotificationKindJellyfin     NotificationKind = "jellyfin"
	NotificationKindCustomScript NotificationKind = "custom_script"
)

// Valid reports whether k is a supported NotificationKind.
func (k NotificationKind) Valid() bool {
	switch k {
	case NotificationKindWebhook, NotificationKindDiscord, NotificationKindApprise, NotificationKindPlex, NotificationKindJellyfin, NotificationKindCustomScript:
		return true
	default:
		return false
	}
}

// NotificationSettings is a sealed interface for typed notification settings.
type NotificationSettings interface {
	NotificationKind() NotificationKind
	isNotificationSettings()
}

// WebhookHeader defines an HTTP header key-value pair for webhook requests.
type WebhookHeader struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// WebhookSettings holds typed configuration for an HTTP webhook notifier.
type WebhookSettings struct {
	URL      string          `json:"url"`
	Method   string          `json:"method"`
	Username string          `json:"username,omitempty"`
	Password string          `json:"password,omitempty"`
	Headers  []WebhookHeader `json:"headers,omitempty"`
}

func (WebhookSettings) NotificationKind() NotificationKind { return NotificationKindWebhook }
func (WebhookSettings) isNotificationSettings()            {}

// DiscordSettings holds typed configuration for a Discord webhook notifier.
type DiscordSettings struct {
	WebhookURL              string `json:"webhookUrl"`
	Username                string `json:"username,omitempty"`
	Avatar                  string `json:"avatar,omitempty"`
	Author                  string `json:"author,omitempty"`
	GrabFields              []int  `json:"grabFields,omitempty"`
	ImportFields            []int  `json:"importFields,omitempty"`
	ManualInteractionFields []int  `json:"manualInteractionFields,omitempty"`
}

func (DiscordSettings) NotificationKind() NotificationKind { return NotificationKindDiscord }
func (DiscordSettings) isNotificationSettings()            {}

// AppriseSettings holds typed configuration for an Apprise server notifier.
type AppriseSettings struct {
	ServerURL        string   `json:"serverUrl"`
	ConfigurationKey string   `json:"configurationKey,omitempty"`
	StatelessURLs    string   `json:"statelessUrls,omitempty"`
	NotificationType string   `json:"notificationType"`
	Tags             []string `json:"tags,omitempty"`
	IncludePoster    bool     `json:"includePoster"`
	AuthUsername     string   `json:"authUsername,omitempty"`
	AuthPassword     string   `json:"authPassword,omitempty"`
}

func (AppriseSettings) NotificationKind() NotificationKind { return NotificationKindApprise }
func (AppriseSettings) isNotificationSettings()            {}

// PlexSettings holds typed configuration for Plex Media Server library updates.
type PlexSettings struct {
	Host          string `json:"host"`
	Port          int    `json:"port"`
	UseSSL        bool   `json:"useSsl"`
	URLBase       string `json:"urlBase,omitempty"`
	AuthToken     string `json:"authToken"`
	UpdateLibrary bool   `json:"updateLibrary"`
	MapFrom       string `json:"mapFrom,omitempty"`
	MapTo         string `json:"mapTo,omitempty"`
}

func (PlexSettings) NotificationKind() NotificationKind { return NotificationKindPlex }
func (PlexSettings) isNotificationSettings()            {}

// JellyfinSettings holds typed configuration for Jellyfin or Emby connections.
type JellyfinSettings struct {
	Host          string `json:"host"`
	Port          int    `json:"port"`
	UseSSL        bool   `json:"useSsl"`
	URLBase       string `json:"urlBase,omitempty"`
	APIKey        string `json:"apiKey"`
	Notify        bool   `json:"notify"`
	UpdateLibrary bool   `json:"updateLibrary"`
	MapFrom       string `json:"mapFrom,omitempty"`
	MapTo         string `json:"mapTo,omitempty"`
}

func (JellyfinSettings) NotificationKind() NotificationKind { return NotificationKindJellyfin }
func (JellyfinSettings) isNotificationSettings()            {}

// CustomScriptSettings holds typed configuration for executing a local notification script.
type CustomScriptSettings struct {
	Path string `json:"path"`
}

func (CustomScriptSettings) NotificationKind() NotificationKind { return NotificationKindCustomScript }
func (CustomScriptSettings) isNotificationSettings()            {}

// NotificationTriggers defines which lifecycle events trigger a notification connection.
type NotificationTriggers struct {
	OnGrab                      bool `json:"onGrab"`
	OnDownload                  bool `json:"onDownload"`
	OnUpgrade                   bool `json:"onUpgrade"`
	OnRename                    bool `json:"onRename"`
	OnMovieAdded                bool `json:"onMovieAdded"`
	OnMovieDelete               bool `json:"onMovieDelete"`
	OnMovieFileDelete           bool `json:"onMovieFileDelete"`
	OnMovieFileDeleteForUpgrade bool `json:"onMovieFileDeleteForUpgrade"`
	OnHealthIssue               bool `json:"onHealthIssue"`
	OnHealthRestored            bool `json:"onHealthRestored"`
	OnApplicationUpdate         bool `json:"onApplicationUpdate"`
	OnManualInteractionRequired bool `json:"onManualInteractionRequired"`
	IncludeHealthWarnings       bool `json:"includeHealthWarnings"`
}

// NotificationConfig stores a configured notification connection and its typed settings.
type NotificationConfig struct {
	ID         int64                `json:"id"`
	Kind       NotificationKind     `json:"kind"`
	Name       string               `json:"name"`
	Enabled    bool                 `json:"enabled"`
	MediaScope MediaType            `json:"mediaScope,omitempty"`
	Triggers   NotificationTriggers `json:"triggers"`
	Tags       []int64              `json:"tags,omitempty"`
	Settings   NotificationSettings `json:"settings"`
}

// Validate checks that Kind and Settings match and are valid.
func (c NotificationConfig) Validate() error {
	if !c.Kind.Valid() {
		return fmt.Errorf("unknown notification kind %q", c.Kind)
	}
	if c.MediaScope != "" && !c.MediaScope.Valid() {
		return fmt.Errorf("unknown notification mediaScope %q", c.MediaScope)
	}
	if c.Settings == nil {
		return fmt.Errorf("notification %q requires settings", c.Name)
	}
	if c.Settings.NotificationKind() != c.Kind {
		return fmt.Errorf("notification kind %q does not match settings kind %q", c.Kind, c.Settings.NotificationKind())
	}
	return nil
}

// UnmarshalNotificationSettings decodes settings JSON according to kind.
func UnmarshalNotificationSettings(kind NotificationKind, data []byte) (NotificationSettings, error) {
	switch kind {
	case NotificationKindWebhook:
		var s WebhookSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case NotificationKindDiscord:
		var s DiscordSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case NotificationKindApprise:
		var s AppriseSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case NotificationKindPlex:
		var s PlexSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case NotificationKindJellyfin:
		var s JellyfinSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case NotificationKindCustomScript:
		var s CustomScriptSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unknown notification kind %q", kind)
	}
}

// ImportListKind identifies supported import list implementations.
type ImportListKind string

const (
	ImportListKindTMDB ImportListKind = "tmdb"
	ImportListKindRSS  ImportListKind = "rss"
)

// Valid reports whether k is a supported ImportListKind.
func (k ImportListKind) Valid() bool {
	return k == ImportListKindTMDB || k == ImportListKindRSS
}

// ImportListSettings is a sealed interface for typed import list settings.
type ImportListSettings interface {
	ImportListKind() ImportListKind
	isImportListSettings()
}

// TMDBImportListSettings holds typed configuration for TMDB lists or discovery sources.
type TMDBImportListSettings struct {
	Source          string   `json:"source"`
	ListID          string   `json:"listId,omitempty"`
	LanguageCode    string   `json:"languageCode,omitempty"`
	MinVoteAverage  *float64 `json:"minVoteAverage,omitempty"`
	MinVotes        *int     `json:"minVotes,omitempty"`
	IncludeGenreIDs []int    `json:"includeGenreIds,omitempty"`
	ExcludeGenreIDs []int    `json:"excludeGenreIds,omitempty"`
}

func (TMDBImportListSettings) ImportListKind() ImportListKind { return ImportListKindTMDB }
func (TMDBImportListSettings) isImportListSettings()          {}

// RSSImportListSettings holds typed configuration for an RSS import feed.
type RSSImportListSettings struct {
	Link string `json:"link"`
}

func (RSSImportListSettings) ImportListKind() ImportListKind { return ImportListKindRSS }
func (RSSImportListSettings) isImportListSettings()          {}

// ImportListConfig stores a configured import list and its typed settings.
type ImportListConfig struct {
	ID                  int64              `json:"id"`
	Kind                ImportListKind     `json:"kind"`
	Name                string             `json:"name"`
	Enabled             bool               `json:"enabled"`
	EnableAuto          bool               `json:"enableAuto"`
	QualityProfileID    int64              `json:"qualityProfileId"`
	RootFolderPath      string             `json:"rootFolderPath"`
	MinimumAvailability MovieStatus        `json:"minimumAvailability"`
	SearchOnAdd         bool               `json:"searchOnAdd"`
	Tags                []int64            `json:"tags,omitempty"`
	Settings            ImportListSettings `json:"settings"`
}

// Validate checks that Kind and Settings match and are valid.
func (c ImportListConfig) Validate() error {
	if !c.Kind.Valid() {
		return fmt.Errorf("unknown import list kind %q", c.Kind)
	}
	if c.Settings == nil {
		return fmt.Errorf("import list %q requires settings", c.Name)
	}
	if c.Settings.ImportListKind() != c.Kind {
		return fmt.Errorf("import list kind %q does not match settings kind %q", c.Kind, c.Settings.ImportListKind())
	}
	return nil
}

// UnmarshalImportListSettings decodes settings JSON according to kind.
func UnmarshalImportListSettings(kind ImportListKind, data []byte) (ImportListSettings, error) {
	switch kind {
	case ImportListKindTMDB:
		var s TMDBImportListSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	case ImportListKindRSS:
		var s RSSImportListSettings
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unknown import list kind %q", kind)
	}
}

// HistoryEventType classifies library/download history records.
type HistoryEventType string

const (
	HistoryEventGrabbed  HistoryEventType = "grabbed"
	HistoryEventImported HistoryEventType = "imported"
	HistoryEventFailed   HistoryEventType = "failed"
	HistoryEventDeleted  HistoryEventType = "deleted"
	HistoryEventRenamed  HistoryEventType = "renamed"
)

// Valid reports whether e is a recognized HistoryEventType.
func (e HistoryEventType) Valid() bool {
	switch e {
	case HistoryEventGrabbed, HistoryEventImported, HistoryEventFailed, HistoryEventDeleted, HistoryEventRenamed:
		return true
	default:
		return false
	}
}

// HistoryEvent records an auditable library or download event.
type HistoryEvent struct {
	ID          int64             `json:"id"`
	MovieID     *int64            `json:"movieId,omitempty"`
	SourceTitle string            `json:"sourceTitle"`
	Quality     QualityModel      `json:"quality"`
	Languages   []Language        `json:"languages"`
	EventType   HistoryEventType  `json:"eventType"`
	DownloadID  string            `json:"downloadId,omitempty"`
	Data        map[string]string `json:"data,omitempty"`
	Date        time.Time         `json:"date"`
}

// BlocklistItem records a rejected release so it is not grabbed again.
type BlocklistItem struct {
	ID              int64        `json:"id"`
	MovieID         int64        `json:"movieId"`
	SourceTitle     string       `json:"sourceTitle"`
	Quality         QualityModel `json:"quality"`
	Languages       []Language   `json:"languages"`
	Protocol        Protocol     `json:"protocol"`
	Indexer         string       `json:"indexer"`
	IndexerFlags    IndexerFlag  `json:"indexerFlags"`
	TorrentInfoHash string       `json:"torrentInfoHash,omitempty"`
	Message         string       `json:"message,omitempty"`
	PublishedDate   *time.Time   `json:"publishedDate,omitempty"`
	Date            time.Time    `json:"date"`
}

// ReleaseInfo represents a candidate release returned from an indexer or RSS feed.
type ReleaseInfo struct {
	GUID            string      `json:"guid"`
	Title           string      `json:"title"`
	Size            int64       `json:"size"`
	DownloadURL     string      `json:"downloadUrl,omitempty"`
	InfoURL         string      `json:"infoUrl,omitempty"`
	CommentURL      string      `json:"commentUrl,omitempty"`
	IndexerID       int64       `json:"indexerId"`
	Indexer         string      `json:"indexer"`
	IndexerPriority int         `json:"indexerPriority"`
	Protocol        Protocol    `json:"protocol"`
	TMDBID          int         `json:"tmdbId,omitempty"`
	IMDbID          string      `json:"imdbId,omitempty"`
	PublishDate     time.Time   `json:"publishDate"`
	Origin          string      `json:"origin,omitempty"`
	Source          string      `json:"source,omitempty"`
	Container       string      `json:"container,omitempty"`
	Codec           string      `json:"codec,omitempty"`
	Resolution      string      `json:"resolution,omitempty"`
	Languages       []Language  `json:"languages,omitempty"`
	IndexerFlags    IndexerFlag `json:"indexerFlags"`
	MagnetURL       string      `json:"magnetUrl,omitempty"`
	InfoHash        string      `json:"infoHash,omitempty"`
	Seeders         *int        `json:"seeders,omitempty"`
	Peers           *int        `json:"peers,omitempty"`
}

// ParsedMovieInfo holds structured metadata extracted from a release title or filename.
type ParsedMovieInfo struct {
	MovieTitles        []string     `json:"movieTitles"`
	OriginalTitle      string       `json:"originalTitle,omitempty"`
	ReleaseTitle       string       `json:"releaseTitle"`
	SimpleReleaseTitle string       `json:"simpleReleaseTitle"`
	Quality            QualityModel `json:"quality"`
	Languages          []Language   `json:"languages"`
	ReleaseGroup       string       `json:"releaseGroup,omitempty"`
	ReleaseHash        string       `json:"releaseHash,omitempty"`
	Edition            string       `json:"edition,omitempty"`
	Year               int          `json:"year"`
	IMDbID             string       `json:"imdbId,omitempty"`
	TMDBID             int          `json:"tmdbId,omitempty"`
	HardcodedSubs      string       `json:"hardcodedSubs,omitempty"`
}

// PrimaryMovieTitle returns the primary parsed title or empty string if none were found.
func (p ParsedMovieInfo) PrimaryMovieTitle() string {
	if len(p.MovieTitles) == 0 {
		return ""
	}
	return p.MovieTitles[0]
}
