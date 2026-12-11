package v3

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// PingResource matches Radarr's PingResource schema.
type PingResource struct {
	Status string `json:"status"`
}

// ApiInfoResource matches Radarr's ApiInfoResource schema.
type ApiInfoResource struct {
	Current    string   `json:"current"`
	Deprecated []string `json:"deprecated"`
}

// SystemResource matches Radarr's SystemResource schema.
type SystemResource struct {
	AppName                       string `json:"appName"`
	InstanceName                  string `json:"instanceName"`
	Version                       string `json:"version"`
	BuildTime                     string `json:"buildTime"`
	IsDebug                       bool   `json:"isDebug"`
	IsProduction                  bool   `json:"isProduction"`
	IsAdmin                       bool   `json:"isAdmin"`
	IsUserInteractive             bool   `json:"isUserInteractive"`
	StartupPath                   string `json:"startupPath"`
	AppData                       string `json:"appData"`
	OsName                        string `json:"osName"`
	OsVersion                     string `json:"osVersion"`
	IsNetCore                     bool   `json:"isNetCore"`
	IsLinux                       bool   `json:"isLinux"`
	IsOsx                         bool   `json:"isOsx"`
	IsWindows                     bool   `json:"isWindows"`
	IsDocker                      bool   `json:"isDocker"`
	IsContainerized               bool   `json:"isContainerized"`
	Mode                          string `json:"mode"`
	Branch                        string `json:"branch"`
	DatabaseType                  string `json:"databaseType"`
	DatabaseVersion               string `json:"databaseVersion"`
	Authentication                string `json:"authentication"`
	MigrationVersion              int    `json:"migrationVersion"`
	URLBase                       string `json:"urlBase"`
	RuntimeVersion                string `json:"runtimeVersion"`
	RuntimeName                   string `json:"runtimeName"`
	StartTime                     string `json:"startTime"`
	PackageVersion                string `json:"packageVersion"`
	PackageAuthor                 string `json:"packageAuthor"`
	PackageUpdateMechanism        string `json:"packageUpdateMechanism"`
	PackageUpdateMechanismMessage string `json:"packageUpdateMechanismMessage"`
}

// HealthResource matches Radarr's HealthResource schema.
type HealthResource struct {
	ID      int64  `json:"id"`
	Source  string `json:"source"`
	Type    string `json:"type"`
	Message string `json:"message"`
	WikiURL string `json:"wikiUrl"`
}

// DiskSpaceResource matches Radarr's DiskSpaceResource schema.
type DiskSpaceResource struct {
	ID         int64  `json:"id"`
	Path       string `json:"path"`
	Label      string `json:"label"`
	FreeSpace  int64  `json:"freeSpace"`
	TotalSpace int64  `json:"totalSpace"`
}

// TaskResource matches Radarr's TaskResource schema.
type TaskResource struct {
	ID            int64   `json:"id"`
	Name          string  `json:"name"`
	TaskName      string  `json:"taskName"`
	Interval      int     `json:"interval"`
	LastExecution *string `json:"lastExecution,omitempty"`
	LastStartTime *string `json:"lastStartTime,omitempty"`
	NextExecution string  `json:"nextExecution"`
	LastDuration  string  `json:"lastDuration"`
}

// LanguageDTO matches Radarr's nested Language schema (without extra fields).
type LanguageDTO struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// LanguageResource matches Radarr's /api/v3/language response item.
type LanguageResource struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	NameLower string `json:"nameLower"`
}

// ParseResource matches Radarr's ParseResource schema.
type ParseResource struct {
	ID                int64                    `json:"id"`
	Title             string                   `json:"title"`
	ParsedMovieInfo   *ParsedMovieInfoResource `json:"parsedMovieInfo,omitempty"`
	Movie             *MovieResource           `json:"movie,omitempty"`
	Languages         []LanguageDTO            `json:"languages"`
	CustomFormats     []CustomFormatResource   `json:"customFormats"`
	CustomFormatScore int                      `json:"customFormatScore"`
}

// ParsedMovieInfoResource matches Radarr's ParsedMovieInfo schema.
type ParsedMovieInfoResource struct {
	MovieTitles        []string              `json:"movieTitles"`
	OriginalTitle      string                `json:"originalTitle,omitempty"`
	ReleaseTitle       string                `json:"releaseTitle"`
	SimpleReleaseTitle string                `json:"simpleReleaseTitle"`
	Quality            *QualityModelResource `json:"quality,omitempty"`
	Languages          []LanguageDTO         `json:"languages"`
	ReleaseGroup       string                `json:"releaseGroup,omitempty"`
	ReleaseHash        string                `json:"releaseHash,omitempty"`
	Edition            string                `json:"edition,omitempty"`
	Year               int                   `json:"year"`
	IMDbID             string                `json:"imdbId,omitempty"`
	TMDBID             int                   `json:"tmdbId"`
	HardcodedSubs      string                `json:"hardcodedSubs,omitempty"`
	MovieTitle         string                `json:"movieTitle"`
	PrimaryMovieTitle  string                `json:"primaryMovieTitle"`
}

// CommandBodyResource matches Radarr's Command schema.
type CommandBodyResource struct {
	SendUpdatesToClient bool    `json:"sendUpdatesToClient"`
	UpdateScheduledTask bool    `json:"updateScheduledTask"`
	CompletionMessage   *string `json:"completionMessage,omitempty"`
	RequiresDiskAccess  bool    `json:"requiresDiskAccess"`
	IsExclusive         bool    `json:"isExclusive"`
	IsTypeExclusive     bool    `json:"isTypeExclusive"`
	IsLongRunning       bool    `json:"isLongRunning"`
	Name                string  `json:"name"`
	LastExecutionTime   *string `json:"lastExecutionTime,omitempty"`
	LastStartTime       *string `json:"lastStartTime,omitempty"`
	Trigger             string  `json:"trigger"`
	SuppressMessages    bool    `json:"suppressMessages"`
	ClientUserAgent     *string `json:"clientUserAgent,omitempty"`
}

// CommandResource matches Radarr's CommandResource schema.
type CommandResource struct {
	ID                  int64                `json:"id"`
	Name                string               `json:"name"`
	CommandName         string               `json:"commandName"`
	Message             string               `json:"message,omitempty"`
	Body                *CommandBodyResource `json:"body,omitempty"`
	Priority            string               `json:"priority"`
	Status              string               `json:"status"`
	Result              string               `json:"result"`
	Queued              string               `json:"queued"`
	Started             *string              `json:"started,omitempty"`
	Ended               *string              `json:"ended,omitempty"`
	Duration            *string              `json:"duration,omitempty"`
	Exception           string               `json:"exception,omitempty"`
	Trigger             string               `json:"trigger"`
	ClientUserAgent     *string              `json:"clientUserAgent,omitempty"`
	StateChangeTime     *string              `json:"stateChangeTime,omitempty"`
	SendUpdatesToClient bool                 `json:"sendUpdatesToClient"`
	UpdateScheduledTask bool                 `json:"updateScheduledTask"`
	LastExecutionTime   *string              `json:"lastExecutionTime,omitempty"`
}

// CommandPostRequest decodes POST /api/v3/command requests.
type CommandPostRequest struct {
	Name             string  `json:"name"`
	MovieID          int64   `json:"movieId,omitempty"`
	MovieIDs         []int64 `json:"movieIds,omitempty"`
	Files            []int64 `json:"files,omitempty"`
	Path             string  `json:"path,omitempty"`
	DownloadClientID int64   `json:"downloadClientId,omitempty"`
	ImportMode       string  `json:"importMode,omitempty"`
}

// MovieResource matches Radarr's MovieResource schema.
type MovieResource struct {
	ID                    int64                      `json:"id"`
	Title                 string                     `json:"title"`
	OriginalTitle         string                     `json:"originalTitle,omitempty"`
	OriginalLanguage      LanguageDTO                `json:"originalLanguage"`
	AlternateTitles       []AlternativeTitleResource `json:"alternateTitles"`
	SecondaryYear         *int                       `json:"secondaryYear,omitempty"`
	SecondaryYearSourceID int                        `json:"secondaryYearSourceId"`
	SortTitle             string                     `json:"sortTitle"`
	SizeOnDisk            int64                      `json:"sizeOnDisk"`
	Status                string                     `json:"status"`
	Overview              string                     `json:"overview,omitempty"`
	InCinemas             *string                    `json:"inCinemas,omitempty"`
	PhysicalRelease       *string                    `json:"physicalRelease,omitempty"`
	DigitalRelease        *string                    `json:"digitalRelease,omitempty"`
	ReleaseDate           *string                    `json:"releaseDate,omitempty"`
	PhysicalReleaseNote   *string                    `json:"physicalReleaseNote,omitempty"`
	Images                []MediaCoverResource       `json:"images"`
	Website               string                     `json:"website,omitempty"`
	RemotePoster          string                     `json:"remotePoster,omitempty"`
	Year                  int                        `json:"year"`
	YouTubeTrailerID      string                     `json:"youTubeTrailerId,omitempty"`
	Studio                string                     `json:"studio,omitempty"`
	Path                  string                     `json:"path,omitempty"`
	QualityProfileID      int64                      `json:"qualityProfileId"`
	HasFile               bool                       `json:"hasFile"`
	MovieFileID           int64                      `json:"movieFileId"`
	Monitored             bool                       `json:"monitored"`
	MinimumAvailability   string                     `json:"minimumAvailability"`
	IsAvailable           bool                       `json:"isAvailable"`
	FolderName            string                     `json:"folderName,omitempty"`
	Runtime               int                        `json:"runtime"`
	CleanTitle            string                     `json:"cleanTitle,omitempty"`
	IMDbID                string                     `json:"imdbId,omitempty"`
	TMDBID                int                        `json:"tmdbId"`
	TitleSlug             string                     `json:"titleSlug,omitempty"`
	RootFolderPath        string                     `json:"rootFolderPath,omitempty"`
	Folder                string                     `json:"folder,omitempty"`
	Certification         string                     `json:"certification,omitempty"`
	Genres                []string                   `json:"genres"`
	Keywords              []string                   `json:"keywords"`
	Tags                  []int64                    `json:"tags"`
	Added                 string                     `json:"added"`
	AddOptions            *AddMovieOptions           `json:"addOptions,omitempty"`
	Ratings               *RatingsResource           `json:"ratings,omitempty"`
	MovieFile             *MovieFileResource         `json:"movieFile,omitempty"`
	Collection            *MovieCollectionResource   `json:"collection,omitempty"`
	Popularity            float64                    `json:"popularity"`
	LastSearchTime        *string                    `json:"lastSearchTime,omitempty"`
	Statistics            *MovieStatisticsResource   `json:"statistics,omitempty"`
}

// MovieStatisticsResource matches Radarr's MovieStatisticsResource schema.
type MovieStatisticsResource struct {
	MovieFileCount     int               `json:"movieFileCount"`
	SizeOnDisk         int64             `json:"sizeOnDisk"`
	ReleaseGroups      []string          `json:"releaseGroups"`
	MovieFileQualities []QualityResource `json:"movieFileQualities"`
}

// MovieCollectionResource matches Radarr's MovieCollectionResource schema.
type MovieCollectionResource struct {
	Title  string `json:"title"`
	TMDBID int    `json:"tmdbId"`
}

// AddMovieOptions matches Radarr's AddMovieOptions schema.
type AddMovieOptions struct {
	IgnoreEpisodesWithFiles    bool   `json:"ignoreEpisodesWithFiles"`
	IgnoreEpisodesWithoutFiles bool   `json:"ignoreEpisodesWithoutFiles"`
	Monitor                    string `json:"monitor,omitempty"`
	SearchForMovie             bool   `json:"searchForMovie"`
	AddMethod                  string `json:"addMethod,omitempty"`
}

// RatingsResource matches Radarr's Ratings schema.
type RatingsResource struct {
	IMDb           *RatingChildResource `json:"imdb,omitempty"`
	TMDB           *RatingChildResource `json:"tmdb,omitempty"`
	Metacritic     *RatingChildResource `json:"metacritic,omitempty"`
	RottenTomatoes *RatingChildResource `json:"rottenTomatoes,omitempty"`
	Trakt          *RatingChildResource `json:"trakt,omitempty"`
}

// RatingChildResource matches Radarr's RatingChild schema.
type RatingChildResource struct {
	Votes int     `json:"votes"`
	Value float64 `json:"value"`
	Type  string  `json:"type"`
}

// MediaCoverResource matches Radarr's MediaCover schema.
type MediaCoverResource struct {
	CoverType string `json:"coverType"`
	URL       string `json:"url"`
	RemoteURL string `json:"remoteUrl"`
}

// AlternativeTitleResource matches Radarr's AlternativeTitleResource schema.
type AlternativeTitleResource struct {
	ID              int64  `json:"id"`
	SourceType      string `json:"sourceType"`
	MovieMetadataID int64  `json:"movieMetadataId"`
	Title           string `json:"title"`
	CleanTitle      string `json:"cleanTitle"`
}

// MovieEditorResource matches Radarr's MovieEditorResource schema.
type MovieEditorResource struct {
	MovieIDs            []int64 `json:"movieIds"`
	Monitored           *bool   `json:"monitored,omitempty"`
	QualityProfileID    *int64  `json:"qualityProfileId,omitempty"`
	MinimumAvailability *string `json:"minimumAvailability,omitempty"`
	RootFolderPath      *string `json:"rootFolderPath,omitempty"`
	Tags                []int64 `json:"tags,omitempty"`
	ApplyTags           string  `json:"applyTags,omitempty"`
	MoveFiles           *bool   `json:"moveFiles,omitempty"`
	DeleteFiles         *bool   `json:"deleteFiles,omitempty"`
	AddImportExclusion  *bool   `json:"addImportExclusion,omitempty"`
}

// MovieFileResource matches Radarr's MovieFileResource schema.
type MovieFileResource struct {
	ID                  int64                  `json:"id"`
	MovieID             int64                  `json:"movieId"`
	RelativePath        string                 `json:"relativePath"`
	Path                string                 `json:"path"`
	Size                int64                  `json:"size"`
	DateAdded           string                 `json:"dateAdded"`
	SceneName           string                 `json:"sceneName,omitempty"`
	ReleaseGroup        string                 `json:"releaseGroup,omitempty"`
	Edition             string                 `json:"edition,omitempty"`
	Languages           []LanguageDTO          `json:"languages"`
	Quality             *QualityModelResource  `json:"quality,omitempty"`
	CustomFormats       []CustomFormatResource `json:"customFormats"`
	CustomFormatScore   int                    `json:"customFormatScore"`
	IndexerFlags        int                    `json:"indexerFlags"`
	MediaInfo           *MediaInfoResource     `json:"mediaInfo,omitempty"`
	OriginalFilePath    string                 `json:"originalFilePath,omitempty"`
	QualityCutoffNotMet bool                   `json:"qualityCutoffNotMet"`
}

// MediaInfoResource matches Radarr's MediaInfoResource schema.
type MediaInfoResource struct {
	ID                    int64                             `json:"id"`
	AudioBitrate          int64                             `json:"audioBitrate"`
	AudioChannels         float64                           `json:"audioChannels"`
	AudioCodec            string                            `json:"audioCodec,omitempty"`
	AudioLanguages        string                            `json:"audioLanguages,omitempty"`
	AudioStreamCount      int                               `json:"audioStreamCount"`
	VideoBitDepth         int                               `json:"videoBitDepth"`
	VideoBitrate          int64                             `json:"videoBitrate"`
	VideoCodec            string                            `json:"videoCodec,omitempty"`
	VideoFps              float64                           `json:"videoFps"`
	VideoDynamicRange     string                            `json:"videoDynamicRange,omitempty"`
	VideoDynamicRangeType string                            `json:"videoDynamicRangeType,omitempty"`
	Resolution            string                            `json:"resolution,omitempty"`
	RunTime               string                            `json:"runTime,omitempty"`
	ScanType              string                            `json:"scanType,omitempty"`
	Subtitles             string                            `json:"subtitles,omitempty"`
	AudioStreams          []MediaInfoAudioStreamResource    `json:"audioStreams"`
	SubtitleStreams       []MediaInfoSubtitleStreamResource `json:"subtitleStreams"`
}

// MediaInfoAudioStreamResource matches Radarr's MediaInfoAudioStreamResource schema.
type MediaInfoAudioStreamResource struct {
	Language         string  `json:"language,omitempty"`
	Codec            string  `json:"codec,omitempty"`
	Profile          string  `json:"profile,omitempty"`
	Bitrate          int64   `json:"bitrate"`
	Channels         float64 `json:"channels"`
	ChannelPositions string  `json:"channelPositions,omitempty"`
	Title            string  `json:"title,omitempty"`
}

// MediaInfoSubtitleStreamResource matches Radarr's MediaInfoSubtitleStreamResource schema.
type MediaInfoSubtitleStreamResource struct {
	Language        string `json:"language,omitempty"`
	Format          string `json:"format,omitempty"`
	Title           string `json:"title,omitempty"`
	Forced          *bool  `json:"forced,omitempty"`
	HearingImpaired *bool  `json:"hearingImpaired,omitempty"`
}

// QualityModelResource matches Radarr's QualityModel schema.
type QualityModelResource struct {
	Quality  QualityResource  `json:"quality"`
	Revision RevisionResource `json:"revision"`
}

// QualityResource matches Radarr's Quality schema.
type QualityResource struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Source     string `json:"source"`
	Resolution int    `json:"resolution"`
	Modifier   string `json:"modifier"`
}

// RevisionResource matches Radarr's Revision schema.
type RevisionResource struct {
	Version  int  `json:"version"`
	Real     int  `json:"real"`
	IsRepack bool `json:"isRepack"`
}

// QualityDefinitionResource matches Radarr's QualityDefinitionResource schema.
type QualityDefinitionResource struct {
	ID            int64           `json:"id"`
	Quality       QualityResource `json:"quality"`
	Title         string          `json:"title"`
	Weight        int             `json:"weight"`
	MinSize       *float64        `json:"minSize"`
	MaxSize       *float64        `json:"maxSize"`
	PreferredSize *float64        `json:"preferredSize"`
}

// QualityDefinitionLimitsResource matches Radarr's QualityDefinitionLimitsResource schema.
type QualityDefinitionLimitsResource struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// QualityProfileResource matches Radarr's QualityProfileResource schema.
type QualityProfileResource struct {
	ID                    int64                               `json:"id"`
	Name                  string                              `json:"name"`
	UpgradeAllowed        bool                                `json:"upgradeAllowed"`
	Cutoff                int                                 `json:"cutoff"`
	Items                 []QualityProfileQualityItemResource `json:"items"`
	MinFormatScore        int                                 `json:"minFormatScore"`
	CutoffFormatScore     int                                 `json:"cutoffFormatScore"`
	MinUpgradeFormatScore int                                 `json:"minUpgradeFormatScore"`
	FormatItems           []ProfileFormatItemResource         `json:"formatItems"`
	Language              LanguageDTO                         `json:"language"`
}

// QualityProfileQualityItemResource matches Radarr's QualityProfileQualityItemResource schema.
type QualityProfileQualityItemResource struct {
	ID      int                                 `json:"id,omitempty"`
	Name    string                              `json:"name,omitempty"`
	Quality *QualityResource                    `json:"quality,omitempty"`
	Items   []QualityProfileQualityItemResource `json:"items"`
	Allowed bool                                `json:"allowed"`
}

// ProfileFormatItemResource matches Radarr's ProfileFormatItemResource schema.
type ProfileFormatItemResource struct {
	ID     int64  `json:"id"`
	Format int64  `json:"format"`
	Name   string `json:"name"`
	Score  int    `json:"score"`
}

// CustomFormatResource matches Radarr's CustomFormatResource schema.
type CustomFormatResource struct {
	ID                              int64                             `json:"id"`
	Name                            string                            `json:"name"`
	IncludeCustomFormatWhenRenaming bool                              `json:"includeCustomFormatWhenRenaming"`
	Specifications                  []CustomFormatSpecificationSchema `json:"specifications"`
}

// CustomFormatSpecificationSchema matches Radarr's CustomFormatSpecificationSchema schema.
type CustomFormatSpecificationSchema struct {
	ID                 int64                             `json:"id"`
	Name               string                            `json:"name,omitempty"`
	Implementation     string                            `json:"implementation"`
	ImplementationName string                            `json:"implementationName"`
	InfoLink           string                            `json:"infoLink,omitempty"`
	Negate             bool                              `json:"negate"`
	Required           bool                              `json:"required"`
	Fields             []FieldResource                   `json:"fields"`
	Presets            []CustomFormatSpecificationSchema `json:"presets,omitempty"`
}

// NamingConfigResource matches Radarr's NamingConfigResource schema.
type NamingConfigResource struct {
	ID                       int64  `json:"id"`
	RenameMovies             bool   `json:"renameMovies"`
	ReplaceIllegalCharacters bool   `json:"replaceIllegalCharacters"`
	ColonReplacementFormat   string `json:"colonReplacementFormat"`
	StandardMovieFormat      string `json:"standardMovieFormat"`
	MovieFolderFormat        string `json:"movieFolderFormat"`
}

// NamingExampleResource matches Radarr's NamingExampleResource schema.
type NamingExampleResource struct {
	MovieExample       string `json:"movieExample"`
	MovieFolderExample string `json:"movieFolderExample"`
}

// MediaManagementConfigResource matches Radarr's MediaManagementConfigResource schema.
type MediaManagementConfigResource struct {
	ID                                      int64  `json:"id"`
	AutoUnmonitorPreviouslyDownloadedMovies bool   `json:"autoUnmonitorPreviouslyDownloadedMovies"`
	RecycleBin                              string `json:"recycleBin"`
	RecycleBinCleanupDays                   int    `json:"recycleBinCleanupDays"`
	DownloadPropersAndRepacks               string `json:"downloadPropersAndRepacks"`
	CreateEmptyMovieFolders                 bool   `json:"createEmptyMovieFolders"`
	DeleteEmptyFolders                      bool   `json:"deleteEmptyFolders"`
	FileDate                                string `json:"fileDate"`
	RescanAfterRefresh                      string `json:"rescanAfterRefresh"`
	AutoRenameFolders                       bool   `json:"autoRenameFolders"`
	PathsDefaultStatic                      bool   `json:"pathsDefaultStatic"`
	SetPermissionsLinux                     bool   `json:"setPermissionsLinux"`
	ChmodFolder                             string `json:"chmodFolder"`
	ChownGroup                              string `json:"chownGroup"`
	SkipFreeSpaceCheckWhenImporting         bool   `json:"skipFreeSpaceCheckWhenImporting"`
	MinimumFreeSpaceWhenImporting           int64  `json:"minimumFreeSpaceWhenImporting"`
	CopyUsingHardlinks                      bool   `json:"copyUsingHardlinks"`
	UseScriptImport                         bool   `json:"useScriptImport"`
	ScriptImportPath                        string `json:"scriptImportPath"`
	ImportExtraFiles                        bool   `json:"importExtraFiles"`
	ExtraFileExtensions                     string `json:"extraFileExtensions"`
	EnableMediaInfo                         bool   `json:"enableMediaInfo"`
}

// HostConfigResource matches Radarr's HostConfigResource schema.
type HostConfigResource struct {
	ID                        int64  `json:"id"`
	BindAddress               string `json:"bindAddress"`
	Port                      int    `json:"port"`
	SSLPort                   int    `json:"sslPort"`
	EnableSSL                 bool   `json:"enableSsl"`
	LaunchBrowser             bool   `json:"launchBrowser"`
	AuthenticationMethod      string `json:"authenticationMethod"`
	AuthenticationRequired    string `json:"authenticationRequired"`
	AllowedHosts              string `json:"allowedHosts"`
	AnalyticsEnabled          bool   `json:"analyticsEnabled"`
	Username                  string `json:"username,omitempty"`
	Password                  string `json:"password,omitempty"`
	PasswordConfirmation      string `json:"passwordConfirmation,omitempty"`
	OIDCAuthority             string `json:"oidcAuthority,omitempty"`
	OIDCClientID              string `json:"oidcClientId,omitempty"`
	OIDCClientSecret          string `json:"oidcClientSecret,omitempty"`
	OIDCUserIdentifier        string `json:"oidcUserIdentifier,omitempty"`
	OIDCScopes                string `json:"oidcScopes,omitempty"`
	LogLevel                  string `json:"logLevel"`
	LogSizeLimit              int    `json:"logSizeLimit"`
	ConsoleLogLevel           string `json:"consoleLogLevel"`
	Branch                    string `json:"branch"`
	APIKey                    string `json:"apiKey"`
	SSLCertPath               string `json:"sslCertPath,omitempty"`
	SSLKeyPath                string `json:"sslKeyPath,omitempty"`
	SSLCertPassword           string `json:"sslCertPassword,omitempty"`
	URLBase                   string `json:"urlBase"`
	TrustedNetworks           string `json:"trustedNetworks,omitempty"`
	InstanceName              string `json:"instanceName"`
	ApplicationURL            string `json:"applicationUrl,omitempty"`
	UpdateAutomatically       bool   `json:"updateAutomatically"`
	UpdateMechanism           string `json:"updateMechanism"`
	UpdateScriptPath          string `json:"updateScriptPath,omitempty"`
	ProxyEnabled              bool   `json:"proxyEnabled"`
	ProxyType                 string `json:"proxyType"`
	ProxyHostname             string `json:"proxyHostname,omitempty"`
	ProxyPort                 int    `json:"proxyPort"`
	ProxyUsername             string `json:"proxyUsername,omitempty"`
	ProxyPassword             string `json:"proxyPassword,omitempty"`
	ProxyBypassFilter         string `json:"proxyBypassFilter,omitempty"`
	ProxyBypassLocalAddresses bool   `json:"proxyBypassLocalAddresses"`
	CertificateValidation     string `json:"certificateValidation"`
	BackupFolder              string `json:"backupFolder"`
	BackupInterval            int    `json:"backupInterval"`
	BackupRetention           int    `json:"backupRetention"`
	TrustCgnatIPAddresses     bool   `json:"trustCgnatIpAddresses"`
}

// RootFolderResource matches Radarr's RootFolderResource schema.
type RootFolderResource struct {
	ID              int64                    `json:"id"`
	Path            string                   `json:"path"`
	Accessible      bool                     `json:"accessible"`
	FreeSpace       *int64                   `json:"freeSpace"`
	UnmappedFolders []UnmappedFolderResource `json:"unmappedFolders"`
}

// UnmappedFolderResource matches Radarr's UnmappedFolder schema.
type UnmappedFolderResource struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	RelativePath string `json:"relativePath"`
}

// TagResource matches Radarr's TagResource schema.
type TagResource struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
}

// TagDetailsResource matches Radarr's TagDetailsResource schema.
type TagDetailsResource struct {
	ID                int64   `json:"id"`
	Label             string  `json:"label"`
	DelayProfileIDs   []int64 `json:"delayProfileIds"`
	ImportListIDs     []int64 `json:"importListIds"`
	NotificationIDs   []int64 `json:"notificationIds"`
	ReleaseProfileIDs []int64 `json:"releaseProfileIds"`
	IndexerIDs        []int64 `json:"indexerIds"`
	DownloadClientIDs []int64 `json:"downloadClientIds"`
	AutoTagIDs        []int64 `json:"autoTagIds"`
	MovieIDs          []int64 `json:"movieIds"`
}

// ImportListExclusionResource matches Radarr's ImportListExclusionResource schema.
type ImportListExclusionResource struct {
	ID                 int64                         `json:"id"`
	Name               string                        `json:"name,omitempty"`
	Fields             []FieldResource               `json:"fields"`
	ImplementationName string                        `json:"implementationName,omitempty"`
	Implementation     string                        `json:"implementation,omitempty"`
	ConfigContract     string                        `json:"configContract,omitempty"`
	InfoLink           string                        `json:"infoLink,omitempty"`
	Message            *ProviderMessageResource      `json:"message,omitempty"`
	Tags               []int64                       `json:"tags"`
	Presets            []ImportListExclusionResource `json:"presets,omitempty"`
	TMDBID             int                           `json:"tmdbId"`
	MovieTitle         string                        `json:"movieTitle"`
	MovieYear          int                           `json:"movieYear"`
}

// BulkDeleteRequest matches Radarr's bulk delete body (`{ "ids": [...] }`).
type BulkDeleteRequest struct {
	IDs []int64 `json:"ids"`
}

// FieldResource matches Radarr's ThingiProvider Field schema.
type FieldResource struct {
	Order                       int                    `json:"order"`
	Name                        string                 `json:"name"`
	Label                       string                 `json:"label,omitempty"`
	Unit                        string                 `json:"unit,omitempty"`
	HelpText                    string                 `json:"helpText,omitempty"`
	HelpTextWarning             string                 `json:"helpTextWarning,omitempty"`
	HelpLink                    string                 `json:"helpLink,omitempty"`
	Value                       any                    `json:"value,omitzero"`
	Type                        string                 `json:"type"`
	Advanced                    bool                   `json:"advanced"`
	SelectOptions               []SelectOptionResource `json:"selectOptions,omitempty"`
	SelectOptionsProviderAction string                 `json:"selectOptionsProviderAction,omitempty"`
	Section                     string                 `json:"section,omitempty"`
	Hidden                      string                 `json:"hidden,omitempty"`
	Privacy                     string                 `json:"privacy"`
	Placeholder                 string                 `json:"placeholder,omitempty"`
	IsFloat                     bool                   `json:"isFloat"`
}

// SelectOptionResource matches Radarr's SelectOption schema.
type SelectOptionResource struct {
	Value        any    `json:"value"`
	Name         string `json:"name"`
	Order        int    `json:"order"`
	Hint         string `json:"hint,omitempty"`
	DividerAfter bool   `json:"dividerAfter"`
}

// ProviderMessageResource matches Radarr's ProviderMessage schema.
type ProviderMessageResource struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// IndexerResource matches Radarr's IndexerResource schema.
type IndexerResource struct {
	ID                      int64                    `json:"id"`
	Name                    string                   `json:"name"`
	Fields                  []FieldResource          `json:"fields"`
	ImplementationName      string                   `json:"implementationName"`
	Implementation          string                   `json:"implementation"`
	ConfigContract          string                   `json:"configContract"`
	InfoLink                string                   `json:"infoLink,omitempty"`
	Message                 *ProviderMessageResource `json:"message,omitempty"`
	Tags                    []int64                  `json:"tags"`
	Presets                 []IndexerResource        `json:"presets,omitempty"`
	EnableRss               bool                     `json:"enableRss"`
	EnableAutomaticSearch   bool                     `json:"enableAutomaticSearch"`
	EnableInteractiveSearch bool                     `json:"enableInteractiveSearch"`
	SupportsRss             bool                     `json:"supportsRss"`
	SupportsSearch          bool                     `json:"supportsSearch"`
	Protocol                string                   `json:"protocol"`
	Priority                int                      `json:"priority"`
	DownloadClientID        int64                    `json:"downloadClientId"`
}

// ReleaseResource matches Radarr's ReleaseResource schema.
type ReleaseResource struct {
	ID                  int64                   `json:"id"`
	GUID                string                  `json:"guid"`
	Quality             *QualityModelResource   `json:"quality,omitempty"`
	CustomFormats       []CustomFormatResource  `json:"customFormats"`
	CustomFormatScore   int                     `json:"customFormatScore"`
	History             *ReleaseHistoryResource `json:"history,omitempty"`
	QualityWeight       int                     `json:"qualityWeight"`
	Age                 int                     `json:"age"`
	AgeHours            float64                 `json:"ageHours"`
	AgeMinutes          float64                 `json:"ageMinutes"`
	Size                int64                   `json:"size"`
	IndexerID           int64                   `json:"indexerId"`
	Indexer             string                  `json:"indexer"`
	ReleaseGroup        string                  `json:"releaseGroup,omitempty"`
	SubGroup            string                  `json:"subGroup,omitempty"`
	ReleaseHash         string                  `json:"releaseHash,omitempty"`
	Title               string                  `json:"title"`
	SceneSource         bool                    `json:"sceneSource"`
	MovieTitles         []string                `json:"movieTitles"`
	Languages           []LanguageDTO           `json:"languages"`
	MappedMovieID       *int64                  `json:"mappedMovieId,omitempty"`
	Approved            bool                    `json:"approved"`
	TemporarilyRejected bool                    `json:"temporarilyRejected"`
	Rejected            bool                    `json:"rejected"`
	TMDBID              int                     `json:"tmdbId"`
	IMDbID              int                     `json:"imdbId"`
	Rejections          []string                `json:"rejections"`
	PublishDate         string                  `json:"publishDate"`
	CommentURL          string                  `json:"commentUrl,omitempty"`
	DownloadURL         string                  `json:"downloadUrl,omitempty"`
	InfoURL             string                  `json:"infoUrl,omitempty"`
	MovieRequested      bool                    `json:"movieRequested"`
	DownloadAllowed     bool                    `json:"downloadAllowed"`
	ReleaseWeight       int                     `json:"releaseWeight"`
	Edition             string                  `json:"edition,omitempty"`
	MagnetURL           string                  `json:"magnetUrl,omitempty"`
	InfoHash            string                  `json:"infoHash,omitempty"`
	Seeders             *int                    `json:"seeders,omitempty"`
	Leechers            *int                    `json:"leechers,omitempty"`
	Protocol            string                  `json:"protocol"`
	IndexerFlags        int                     `json:"indexerFlags"`
	MovieID             *int64                  `json:"movieId,omitempty"`
	DownloadClientID    *int64                  `json:"downloadClientId,omitempty"`
	DownloadClient      string                  `json:"downloadClient,omitempty"`
	ShouldOverride      *bool                   `json:"shouldOverride,omitempty"`
}

// ReleaseHistoryResource matches Radarr's ReleaseHistoryResource schema.
type ReleaseHistoryResource struct {
	Grabbed *string `json:"grabbed,omitempty"`
	Failed  *string `json:"failed,omitempty"`
}

// IndexerFlagResource matches Radarr's IndexerFlagResource schema.
type IndexerFlagResource struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	NameLower string `json:"nameLower"`
}

// DownloadClientResource matches Radarr's DownloadClientResource schema.
type DownloadClientResource struct {
	ID                       int64                    `json:"id"`
	Name                     string                   `json:"name"`
	Fields                   []FieldResource          `json:"fields"`
	ImplementationName       string                   `json:"implementationName"`
	Implementation           string                   `json:"implementation"`
	ConfigContract           string                   `json:"configContract"`
	InfoLink                 string                   `json:"infoLink,omitempty"`
	Message                  *ProviderMessageResource `json:"message,omitempty"`
	Tags                     []int64                  `json:"tags"`
	Presets                  []DownloadClientResource `json:"presets,omitempty"`
	Enable                   bool                     `json:"enable"`
	Protocol                 string                   `json:"protocol"`
	Priority                 int                      `json:"priority"`
	RemoveCompletedDownloads bool                     `json:"removeCompletedDownloads"`
	RemoveFailedDownloads    bool                     `json:"removeFailedDownloads"`
}

// QueueResource matches Radarr's QueueResource schema.
type QueueResource struct {
	ID                                  int64                                  `json:"id"`
	MovieID                             *int64                                 `json:"movieId,omitempty"`
	Movie                               *MovieResource                         `json:"movie,omitempty"`
	Languages                           []LanguageDTO                          `json:"languages"`
	Quality                             *QualityModelResource                  `json:"quality,omitempty"`
	CustomFormats                       []CustomFormatResource                 `json:"customFormats"`
	CustomFormatScore                   int                                    `json:"customFormatScore"`
	Size                                float64                                `json:"size"`
	Title                               string                                 `json:"title"`
	EstimatedCompletionTime             *string                                `json:"estimatedCompletionTime,omitempty"`
	Added                               *string                                `json:"added,omitempty"`
	Status                              string                                 `json:"status"`
	ClientStatus                        string                                 `json:"clientStatus,omitempty"`
	ClientStatusDetail                  string                                 `json:"clientStatusDetail,omitempty"`
	TrackedDownloadStatus               string                                 `json:"trackedDownloadStatus"`
	TrackedDownloadState                string                                 `json:"trackedDownloadState"`
	StatusMessages                      []TrackedDownloadStatusMessageResource `json:"statusMessages"`
	ErrorMessage                        string                                 `json:"errorMessage,omitempty"`
	DownloadID                          string                                 `json:"downloadId"`
	Protocol                            string                                 `json:"protocol"`
	DownloadClient                      string                                 `json:"downloadClient,omitempty"`
	DownloadClientHasPostImportCategory bool                                   `json:"downloadClientHasPostImportCategory"`
	Indexer                             string                                 `json:"indexer,omitempty"`
	OutputPath                          string                                 `json:"outputPath,omitempty"`
	SizeLeft                            float64                                `json:"sizeleft"`
	TimeLeft                            *string                                `json:"timeleft,omitempty"`
}

// QueueStatusResource matches Radarr's QueueStatusResource schema.
type QueueStatusResource struct {
	ID              int64 `json:"id"`
	TotalCount      int   `json:"totalCount"`
	Count           int   `json:"count"`
	UnknownCount    int   `json:"unknownCount"`
	Errors          bool  `json:"errors"`
	Warnings        bool  `json:"warnings"`
	UnknownErrors   bool  `json:"unknownErrors"`
	UnknownWarnings bool  `json:"unknownWarnings"`
}

// TrackedDownloadStatusMessageResource matches Radarr's TrackedDownloadStatusMessage schema.
type TrackedDownloadStatusMessageResource struct {
	Title    string   `json:"title"`
	Messages []string `json:"messages"`
}

// HistoryResource matches Radarr's HistoryResource schema.
type HistoryResource struct {
	ID                  int64                  `json:"id"`
	MovieID             int64                  `json:"movieId"`
	SourceTitle         string                 `json:"sourceTitle"`
	Languages           []LanguageDTO          `json:"languages"`
	Quality             *QualityModelResource  `json:"quality,omitempty"`
	CustomFormats       []CustomFormatResource `json:"customFormats"`
	CustomFormatScore   int                    `json:"customFormatScore"`
	QualityCutoffNotMet bool                   `json:"qualityCutoffNotMet"`
	Date                string                 `json:"date"`
	DownloadID          string                 `json:"downloadId,omitempty"`
	EventType           string                 `json:"eventType"`
	Data                map[string]string      `json:"data"`
	Movie               *MovieResource         `json:"movie,omitempty"`
}

// BlocklistResource matches Radarr's BlocklistResource schema.
type BlocklistResource struct {
	ID            int64                  `json:"id"`
	MovieID       int64                  `json:"movieId"`
	SourceTitle   string                 `json:"sourceTitle"`
	Languages     []LanguageDTO          `json:"languages"`
	Quality       *QualityModelResource  `json:"quality,omitempty"`
	CustomFormats []CustomFormatResource `json:"customFormats"`
	Date          string                 `json:"date"`
	Protocol      string                 `json:"protocol"`
	Indexer       string                 `json:"indexer,omitempty"`
	Message       string                 `json:"message,omitempty"`
	Movie         *MovieResource         `json:"movie,omitempty"`
}

// ManualImportResource matches Radarr's ManualImportResource schema.
type ManualImportResource struct {
	ID                int64                     `json:"id"`
	Path              string                    `json:"path"`
	RelativePath      string                    `json:"relativePath"`
	FolderName        string                    `json:"folderName"`
	Name              string                    `json:"name"`
	Size              int64                     `json:"size"`
	Movie             *MovieResource            `json:"movie,omitempty"`
	MovieFileID       *int64                    `json:"movieFileId,omitempty"`
	ReleaseGroup      string                    `json:"releaseGroup,omitempty"`
	Quality           *QualityModelResource     `json:"quality,omitempty"`
	Languages         []LanguageDTO             `json:"languages"`
	QualityWeight     int                       `json:"qualityWeight"`
	DownloadID        string                    `json:"downloadId,omitempty"`
	CustomFormats     []CustomFormatResource    `json:"customFormats"`
	CustomFormatScore int                       `json:"customFormatScore"`
	IndexerFlags      int                       `json:"indexerFlags"`
	Rejections        []ImportRejectionResource `json:"rejections"`
}

// ManualImportReprocessResource matches Radarr's ManualImportReprocessResource schema.
type ManualImportReprocessResource struct {
	ID                int64                     `json:"id"`
	Path              string                    `json:"path"`
	MovieID           int64                     `json:"movieId"`
	Movie             *MovieResource            `json:"movie,omitempty"`
	Quality           *QualityModelResource     `json:"quality,omitempty"`
	Languages         []LanguageDTO             `json:"languages"`
	ReleaseGroup      string                    `json:"releaseGroup,omitempty"`
	DownloadID        string                    `json:"downloadId,omitempty"`
	CustomFormats     []CustomFormatResource    `json:"customFormats"`
	CustomFormatScore int                       `json:"customFormatScore"`
	IndexerFlags      int                       `json:"indexerFlags"`
	Rejections        []ImportRejectionResource `json:"rejections"`
}

// ImportRejectionResource matches Radarr's ImportRejectionResource schema.
type ImportRejectionResource struct {
	Reason string `json:"reason"`
	Type   string `json:"type"`
}

// RemotePathMappingResource matches Radarr's RemotePathMappingResource schema.
type RemotePathMappingResource struct {
	ID         int64  `json:"id"`
	Host       string `json:"host"`
	RemotePath string `json:"remotePath"`
	LocalPath  string `json:"localPath"`
}

// NotificationResource matches Radarr's NotificationResource schema.
type NotificationResource struct {
	ID                                  int64                    `json:"id"`
	Name                                string                   `json:"name"`
	Fields                              []FieldResource          `json:"fields"`
	ImplementationName                  string                   `json:"implementationName"`
	Implementation                      string                   `json:"implementation"`
	ConfigContract                      string                   `json:"configContract"`
	InfoLink                            string                   `json:"infoLink,omitempty"`
	Message                             *ProviderMessageResource `json:"message,omitempty"`
	Tags                                []int64                  `json:"tags"`
	Presets                             []NotificationResource   `json:"presets,omitempty"`
	Link                                string                   `json:"link,omitempty"`
	OnGrab                              bool                     `json:"onGrab"`
	OnDownload                          bool                     `json:"onDownload"`
	OnUpgrade                           bool                     `json:"onUpgrade"`
	OnRename                            bool                     `json:"onRename"`
	OnMovieAdded                        bool                     `json:"onMovieAdded"`
	OnMovieDelete                       bool                     `json:"onMovieDelete"`
	OnMovieFileDelete                   bool                     `json:"onMovieFileDelete"`
	OnMovieFileDeleteForUpgrade         bool                     `json:"onMovieFileDeleteForUpgrade"`
	OnHealthIssue                       bool                     `json:"onHealthIssue"`
	IncludeHealthWarnings               bool                     `json:"includeHealthWarnings"`
	OnHealthRestored                    bool                     `json:"onHealthRestored"`
	OnApplicationUpdate                 bool                     `json:"onApplicationUpdate"`
	OnManualInteractionRequired         bool                     `json:"onManualInteractionRequired"`
	SupportsOnGrab                      bool                     `json:"supportsOnGrab"`
	SupportsOnDownload                  bool                     `json:"supportsOnDownload"`
	SupportsOnUpgrade                   bool                     `json:"supportsOnUpgrade"`
	SupportsOnRename                    bool                     `json:"supportsOnRename"`
	SupportsOnMovieAdded                bool                     `json:"supportsOnMovieAdded"`
	SupportsOnMovieDelete               bool                     `json:"supportsOnMovieDelete"`
	SupportsOnMovieFileDelete           bool                     `json:"supportsOnMovieFileDelete"`
	SupportsOnMovieFileDeleteForUpgrade bool                     `json:"supportsOnMovieFileDeleteForUpgrade"`
	SupportsOnHealthIssue               bool                     `json:"supportsOnHealthIssue"`
	SupportsOnHealthRestored            bool                     `json:"supportsOnHealthRestored"`
	SupportsOnApplicationUpdate         bool                     `json:"supportsOnApplicationUpdate"`
	SupportsOnManualInteractionRequired bool                     `json:"supportsOnManualInteractionRequired"`
	TestCommand                         string                   `json:"testCommand,omitempty"`
}

// PagingResource matches Radarr's *PagingResource schemas.
type PagingResource[T any] struct {
	Page          int    `json:"page"`
	PageSize      int    `json:"pageSize"`
	SortKey       string `json:"sortKey"`
	SortDirection string `json:"sortDirection"`
	TotalRecords  int    `json:"totalRecords"`
	Records       []T    `json:"records"`
}

// --- Domain -> API DTO converters ---

func languageToDTO(l domain.Language) LanguageDTO {
	name := l.Name
	if name == "" {
		if found, ok := domain.LanguageByID(l.ID); ok {
			name = found.Name
		} else {
			name = domain.LanguageUnknown.Name
		}
	}
	return LanguageDTO{
		ID:   l.ID,
		Name: name,
	}
}

func languagesToDTO(langs []domain.Language) []LanguageDTO {
	out := make([]LanguageDTO, 0, len(langs))
	for _, l := range langs {
		out = append(out, languageToDTO(l))
	}
	return out
}

func qualityToResource(q domain.Quality) QualityResource {
	src := string(q.Source)
	if !q.Source.Valid() {
		src = string(domain.QualitySourceUnknown)
	}
	mod := string(q.Modifier)
	if !q.Modifier.Valid() {
		mod = string(domain.QualityModifierNone)
	}
	name := q.Name
	if name == "" {
		if found, ok := domain.QualityByID(q.ID); ok {
			name = found.Name
			if q.Source == "" {
				src = string(found.Source)
			}
			if q.Resolution == 0 {
				q.Resolution = found.Resolution
			}
			if q.Modifier == "" {
				mod = string(found.Modifier)
			}
		} else {
			name = domain.QualityUnknown.Name
		}
	}
	return QualityResource{
		ID:         q.ID,
		Name:       name,
		Source:     src,
		Resolution: q.Resolution,
		Modifier:   mod,
	}
}

func qualityModelToResource(qm domain.QualityModel) QualityModelResource {
	rev := qm.Revision
	if rev.Version == 0 && rev.Real == 0 && !rev.IsRepack {
		rev.Version = 1
	}
	return QualityModelResource{
		Quality: qualityToResource(qm.Quality),
		Revision: RevisionResource{
			Version:  rev.Version,
			Real:     rev.Real,
			IsRepack: rev.IsRepack,
		},
	}
}

func mediaInfoToResource(mi *domain.MediaInfo, sceneName string) *MediaInfoResource {
	if mi == nil {
		return nil
	}
	audioStreams := make([]MediaInfoAudioStreamResource, 0, len(mi.AudioStreams))
	for i := range mi.AudioStreams {
		st := mi.AudioStreams[i]
		audioStreams = append(audioStreams, MediaInfoAudioStreamResource{
			Language:         st.Language,
			Codec:            organizer.FormatAudioCodec(&st, sceneName),
			Profile:          st.Profile,
			Bitrate:          st.Bitrate,
			Channels:         organizer.FormatAudioChannels(&st),
			ChannelPositions: st.ChannelPositions,
			Title:            st.Title,
		})
	}

	subStreams := make([]MediaInfoSubtitleStreamResource, 0, len(mi.SubtitleStreams))
	for _, st := range mi.SubtitleStreams {
		forced := st.Forced
		hi := st.HearingImpaired
		subStreams = append(subStreams, MediaInfoSubtitleStreamResource{
			Language:        st.Language,
			Format:          st.Format,
			Title:           st.Title,
			Forced:          &forced,
			HearingImpaired: &hi,
		})
	}

	var primaryAudio *domain.AudioStream
	if len(mi.AudioStreams) > 0 {
		primaryAudio = &mi.AudioStreams[0]
	} else if mi.AudioCodec != "" || mi.AudioChannels > 0 || mi.AudioAtmos {
		primaryAudio = &domain.AudioStream{
			Format:   mi.AudioCodec,
			Channels: mi.AudioChannels,
			IsAtmos:  mi.AudioAtmos,
		}
	}

	audioCodec := organizer.FormatAudioCodec(primaryAudio, sceneName)
	audioChannels := float64(mi.AudioChannels)
	if len(mi.AudioStreams) > 0 {
		audioChannels = organizer.FormatAudioChannels(primaryAudio)
	}
	audioStreamCount := len(mi.AudioStreams)
	if audioStreamCount == 0 && (mi.AudioCodec != "" || mi.AudioChannels > 0) {
		audioStreamCount = 1
	}

	videoCodec := organizer.FormatVideoCodec(mi, sceneName)
	if videoCodec == "" {
		videoCodec = mi.VideoFormat
	}

	var audioBitrate int64
	if primaryAudio != nil {
		audioBitrate = primaryAudio.Bitrate
	}

	return &MediaInfoResource{
		ID:                    0,
		AudioBitrate:          audioBitrate,
		AudioChannels:         audioChannels,
		AudioCodec:            audioCodec,
		AudioLanguages:        joinNonEmpty(mi.AudioLanguages, " / "),
		AudioStreamCount:      audioStreamCount,
		VideoBitDepth:         mi.VideoBitDepth,
		VideoBitrate:          mi.VideoBitrate,
		VideoCodec:            videoCodec,
		VideoFps:              mi.VideoFPS,
		VideoDynamicRange:     organizer.FormatVideoDynamicRange(mi),
		VideoDynamicRangeType: organizer.FormatVideoDynamicRangeType(mi),
		Resolution:            mi.Resolution,
		RunTime:               formatTimeSpan(time.Duration(mi.RuntimeSeconds) * time.Second),
		ScanType:              mi.ScanType,
		Subtitles:             joinNonEmpty(mi.Subtitles, " / "),
		AudioStreams:          audioStreams,
		SubtitleStreams:       subStreams,
	}
}

func movieFileToResource(
	mf domain.MovieFile,
	matchedCFs []domain.CustomFormat,
	cfScore *int,
	cutoffNotMet bool,
) MovieFileResource {
	qm := qualityModelToResource(mf.Quality)
	cfResources := make([]CustomFormatResource, 0, len(matchedCFs))
	for _, cf := range matchedCFs {
		cfResources = append(cfResources, customFormatToResource(cf))
	}
	score := 0
	if cfScore != nil {
		score = *cfScore
	}
	langs := mf.Languages
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}
	return MovieFileResource{
		ID:                  mf.ID,
		MovieID:             mf.MovieID,
		RelativePath:        mf.RelativePath,
		Path:                mf.Path,
		Size:                mf.Size,
		DateAdded:           formatTimeUTC(mf.DateAdded),
		SceneName:           mf.SceneName,
		ReleaseGroup:        mf.ReleaseGroup,
		Edition:             mf.Edition,
		Languages:           languagesToDTO(langs),
		Quality:             &qm,
		CustomFormats:       cfResources,
		CustomFormatScore:   score,
		IndexerFlags:        int(mf.IndexerFlags),
		MediaInfo:           mediaInfoToResource(mf.MediaInfo, mf.SceneName),
		OriginalFilePath:    mf.OriginalFilePath,
		QualityCutoffNotMet: cutoffNotMet,
	}
}

func movieToResource(
	m domain.Movie,
	mf *domain.MovieFile,
	matchedCFs []domain.CustomFormat,
	cfScore int,
	cutoffNotMet bool,
	now time.Time,
) MovieResource {
	if now.IsZero() {
		now = time.Now().UTC()
	}

	status := string(m.Status)
	if !m.Status.Valid() {
		status = string(domain.MovieStatusTBA)
	}
	minAvail := string(m.MinimumAvailability)
	if !m.MinimumAvailability.Valid() {
		minAvail = string(domain.MovieStatusAnnounced)
	}

	altTitles := make([]AlternativeTitleResource, 0, len(m.AlternateTitles))
	for _, at := range m.AlternateTitles {
		src := string(at.SourceType)
		if src == "" {
			src = string(domain.AltTitleSourceTMDB)
		}
		altTitles = append(altTitles, AlternativeTitleResource{
			ID:              at.ID,
			SourceType:      src,
			MovieMetadataID: m.ID,
			Title:           at.Title,
			CleanTitle:      at.CleanTitle,
		})
	}

	images := make([]MediaCoverResource, 0, len(m.Images))
	remotePoster := ""
	for _, img := range m.Images {
		ct := string(img.CoverType)
		if ct == "" {
			ct = string(domain.ImageTypeUnknown)
		}
		images = append(images, MediaCoverResource{
			CoverType: ct,
			URL:       img.URL,
			RemoteURL: img.RemoteURL,
		})
		if img.CoverType == domain.ImageTypePoster && remotePoster == "" {
			remotePoster = img.RemoteURL
		}
	}

	genres := make([]string, len(m.Genres))
	copy(genres, m.Genres)

	tags := make([]int64, len(m.Tags))
	copy(tags, m.Tags)

	var col *MovieCollectionResource
	if m.Collection != nil && m.Collection.TMDBID > 0 {
		col = &MovieCollectionResource{
			Title:  m.Collection.Title,
			TMDBID: m.Collection.TMDBID,
		}
	}

	ratings := ratingsToResource(m.Ratings)

	var mfRes *MovieFileResource
	var mfID int64
	var sizeOnDisk int64
	var hasFile bool
	releaseGroups := []string{}
	qualities := []QualityResource{}

	if mf != nil {
		hasFile = true
		mfID = mf.ID
		sizeOnDisk = mf.Size
		converted := movieFileToResource(*mf, matchedCFs, &cfScore, cutoffNotMet)
		mfRes = &converted
		if strings.TrimSpace(mf.ReleaseGroup) != "" {
			releaseGroups = append(releaseGroups, mf.ReleaseGroup)
		}
		qualities = append(qualities, qualityToResource(mf.Quality.Quality))
	} else if m.MovieFileID != nil && *m.MovieFileID > 0 {
		mfID = *m.MovieFileID
		hasFile = true
	}

	movieFileCount := 0
	if hasFile {
		movieFileCount = 1
	}

	var releaseDate *string
	switch {
	case m.DigitalRelease != nil && !m.DigitalRelease.IsZero():
		releaseDate = formatTimePtrUTC(m.DigitalRelease)
	case m.PhysicalRelease != nil && !m.PhysicalRelease.IsZero():
		releaseDate = formatTimePtrUTC(m.PhysicalRelease)
	case m.InCinemas != nil && !m.InCinemas.IsZero():
		releaseDate = formatTimePtrUTC(m.InCinemas)
	}

	folderName := ""
	if strings.TrimSpace(m.Path) != "" {
		folderName = filepath.Base(m.Path)
	}
	titleSlug := ""
	if m.TMDBID > 0 {
		titleSlug = strconv.Itoa(m.TMDBID)
	}

	origLang := m.OriginalLanguage
	if origLang.ID == 0 && origLang.Name == "" {
		origLang = domain.LanguageUnknown
	}

	return MovieResource{
		ID:                  m.ID,
		Title:               m.Title,
		OriginalTitle:       m.OriginalTitle,
		OriginalLanguage:    languageToDTO(origLang),
		AlternateTitles:     altTitles,
		SecondaryYear:       m.SecondaryYear,
		SortTitle:           m.SortTitle,
		SizeOnDisk:          sizeOnDisk,
		Status:              status,
		Overview:            m.Overview,
		InCinemas:           formatTimePtrUTC(m.InCinemas),
		PhysicalRelease:     formatTimePtrUTC(m.PhysicalRelease),
		DigitalRelease:      formatTimePtrUTC(m.DigitalRelease),
		ReleaseDate:         releaseDate,
		Images:              images,
		Website:             m.Website,
		RemotePoster:        remotePoster,
		Year:                m.Year,
		YouTubeTrailerID:    m.YouTubeTrailerID,
		Studio:              m.Studio,
		Path:                m.Path,
		QualityProfileID:    m.QualityProfileID,
		HasFile:             hasFile,
		MovieFileID:         mfID,
		Monitored:           m.Monitored,
		MinimumAvailability: minAvail,
		IsAvailable:         library.IsAvailable(m, 0, now),
		FolderName:          folderName,
		Runtime:             m.Runtime,
		CleanTitle:          m.CleanTitle,
		IMDbID:              m.IMDbID,
		TMDBID:              m.TMDBID,
		TitleSlug:           titleSlug,
		RootFolderPath:      m.RootFolderPath,
		Folder:              folderName,
		Certification:       m.Certification,
		Genres:              genres,
		Keywords:            []string{},
		Tags:                tags,
		Added:               formatTimeUTC(m.AddedAt),
		Ratings:             ratings,
		MovieFile:           mfRes,
		Collection:          col,
		Popularity:          m.Popularity,
		LastSearchTime:      formatTimePtrUTC(m.LastSearchTime),
		Statistics: &MovieStatisticsResource{
			MovieFileCount:     movieFileCount,
			SizeOnDisk:         sizeOnDisk,
			ReleaseGroups:      releaseGroups,
			MovieFileQualities: qualities,
		},
	}
}

func ratingsToResource(r domain.Ratings) *RatingsResource {
	if r.IMDb == nil && r.TMDB == nil && r.Metacritic == nil && r.RottenTomatoes == nil && r.Trakt == nil {
		return nil
	}
	toChild := func(rt *domain.Rating) *RatingChildResource {
		if rt == nil {
			return nil
		}
		typ := string(rt.Type)
		if typ == "" {
			typ = string(domain.RatingTypeUser)
		}
		return &RatingChildResource{
			Votes: rt.Votes,
			Value: rt.Value,
			Type:  typ,
		}
	}
	return &RatingsResource{
		IMDb:           toChild(r.IMDb),
		TMDB:           toChild(r.TMDB),
		Metacritic:     toChild(r.Metacritic),
		RottenTomatoes: toChild(r.RottenTomatoes),
		Trakt:          toChild(r.Trakt),
	}
}

func customFormatToResource(cf domain.CustomFormat) CustomFormatResource {
	specs := make([]CustomFormatSpecificationSchema, 0, len(cf.Specifications))
	for _, spec := range cf.Specifications {
		if spec.Spec == nil {
			continue
		}
		specs = append(specs, customFormatSpecToSchema(spec.Spec))
	}
	return CustomFormatResource{
		ID:                              cf.ID,
		Name:                            cf.Name,
		IncludeCustomFormatWhenRenaming: cf.IncludeCustomFormatWhenRenaming,
		Specifications:                  specs,
	}
}

func qualityProfileToResource(qp domain.QualityProfile, cfNames map[int64]string) QualityProfileResource {
	items := make([]QualityProfileQualityItemResource, 0, len(qp.Items))
	for _, it := range qp.Items {
		items = append(items, qualityProfileItemToResource(it))
	}
	formatItems := make([]ProfileFormatItemResource, 0, max(len(qp.FormatItems), len(cfNames)))
	seen := make(map[int64]struct{}, len(qp.FormatItems))
	for _, fi := range qp.FormatItems {
		name := fi.FormatName
		if name == "" && cfNames != nil {
			name = cfNames[fi.FormatID]
		}
		seen[fi.FormatID] = struct{}{}
		formatItems = append(formatItems, ProfileFormatItemResource{
			ID:     fi.FormatID,
			Format: fi.FormatID,
			Name:   name,
			Score:  fi.Score,
		})
	}
	if len(cfNames) > 0 {
		var missingIDs []int64
		for cfID := range cfNames {
			if _, ok := seen[cfID]; !ok {
				missingIDs = append(missingIDs, cfID)
			}
		}
		slices.Sort(missingIDs)
		for _, cfID := range missingIDs {
			formatItems = append(formatItems, ProfileFormatItemResource{
				ID:     cfID,
				Format: cfID,
				Name:   cfNames[cfID],
				Score:  0,
			})
		}
	}
	lang := qp.Language
	if lang.ID == 0 && lang.Name == "" {
		lang = domain.LanguageAny
	}
	return QualityProfileResource{
		ID:                    qp.ID,
		Name:                  qp.Name,
		UpgradeAllowed:        qp.UpgradeAllowed,
		Cutoff:                qp.Cutoff,
		Items:                 items,
		MinFormatScore:        qp.MinFormatScore,
		CutoffFormatScore:     qp.CutoffFormatScore,
		MinUpgradeFormatScore: qp.MinUpgradeFormatScore,
		FormatItems:           formatItems,
		Language:              languageToDTO(lang),
	}
}

func qualityProfileItemToResource(it domain.QualityProfileItem) QualityProfileQualityItemResource {
	var qRes *QualityResource
	if it.Quality != nil {
		qr := qualityToResource(*it.Quality)
		qRes = &qr
	}
	children := make([]QualityProfileQualityItemResource, 0, len(it.Items))
	for _, child := range it.Items {
		children = append(children, qualityProfileItemToResource(child))
	}
	return QualityProfileQualityItemResource{
		ID:      it.ID,
		Name:    it.Name,
		Quality: qRes,
		Items:   children,
		Allowed: it.Allowed,
	}
}

func historyToResource(
	ev domain.HistoryEvent,
	movie *MovieResource,
	matchedCFs []domain.CustomFormat,
	cfScore int,
	cutoffNotMet bool,
) HistoryResource {
	qm := qualityModelToResource(ev.Quality)
	cfs := make([]CustomFormatResource, 0, len(matchedCFs))
	for _, cf := range matchedCFs {
		cfs = append(cfs, customFormatToResource(cf))
	}
	langs := ev.Languages
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}
	data := make(map[string]string, len(ev.Data))
	for k, v := range ev.Data {
		data[k] = v
	}
	var movieID int64
	if ev.MovieID != nil {
		movieID = *ev.MovieID
	}
	return HistoryResource{
		ID:                  ev.ID,
		MovieID:             movieID,
		SourceTitle:         ev.SourceTitle,
		Languages:           languagesToDTO(langs),
		Quality:             &qm,
		CustomFormats:       cfs,
		CustomFormatScore:   cfScore,
		QualityCutoffNotMet: cutoffNotMet,
		Date:                formatTimeUTC(ev.Date),
		DownloadID:          ev.DownloadID,
		EventType:           historyEventTypeToRadarr(ev.EventType),
		Data:                data,
		Movie:               movie,
	}
}

func historyEventTypeToRadarr(t domain.HistoryEventType) string {
	switch t {
	case domain.HistoryEventGrabbed:
		return "grabbed"
	case domain.HistoryEventImported:
		return "downloadFolderImported"
	case domain.HistoryEventFailed:
		return "downloadFailed"
	case domain.HistoryEventDeleted:
		return "movieFileDeleted"
	case domain.HistoryEventRenamed:
		return "movieFileRenamed"
	default:
		return "unknown"
	}
}

func blocklistToResource(
	b domain.BlocklistItem,
	movie *MovieResource,
	matchedCFs []domain.CustomFormat,
) BlocklistResource {
	qm := qualityModelToResource(b.Quality)
	cfs := make([]CustomFormatResource, 0, len(matchedCFs))
	for _, cf := range matchedCFs {
		cfs = append(cfs, customFormatToResource(cf))
	}
	langs := b.Languages
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}
	proto := string(b.Protocol)
	if !b.Protocol.Valid() {
		proto = string(domain.ProtocolUnknown)
	}
	return BlocklistResource{
		ID:            b.ID,
		MovieID:       b.MovieID,
		SourceTitle:   b.SourceTitle,
		Languages:     languagesToDTO(langs),
		Quality:       &qm,
		CustomFormats: cfs,
		Date:          formatTimeUTC(b.Date),
		Protocol:      proto,
		Indexer:       b.Indexer,
		Message:       b.Message,
		Movie:         movie,
	}
}

func trackedDownloadToQueueResource(
	td domain.TrackedDownload,
	movie *MovieResource,
	clientName string,
	hasPostImportCategory bool,
	matchedCFs []domain.CustomFormat,
	cfScore int,
	langs []domain.Language,
	now time.Time,
) QueueResource {
	var qm *QualityModelResource
	if td.Quality != nil {
		conv := qualityModelToResource(*td.Quality)
		qm = &conv
	}
	cfs := make([]CustomFormatResource, 0, len(matchedCFs))
	for _, cf := range matchedCFs {
		cfs = append(cfs, customFormatToResource(cf))
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}
	msgs := make([]TrackedDownloadStatusMessageResource, 0, len(td.StatusMessages))
	var errMsg string
	for _, sm := range td.StatusMessages {
		mCopy := make([]string, len(sm.Messages))
		copy(mCopy, sm.Messages)
		msgs = append(msgs, TrackedDownloadStatusMessageResource{
			Title:    sm.Title,
			Messages: mCopy,
		})
		if errMsg == "" && len(sm.Messages) > 0 && td.Status == domain.TrackedDownloadStatusError {
			errMsg = sm.Messages[0]
		}
	}
	proto := string(td.Protocol)
	if !td.Protocol.Valid() {
		proto = string(domain.ProtocolUnknown)
	}
	tdStatus := string(td.Status)
	if tdStatus == "" {
		tdStatus = string(domain.TrackedDownloadStatusOk)
	}
	var timeLeft *string
	var estCompletion *string
	if td.TimeLeft != nil && *td.TimeLeft > 0 {
		d := *td.TimeLeft
		if d >= time.Second {
			d = d.Truncate(time.Second)
		}
		tl := formatTimeSpan(d)
		timeLeft = &tl
		if now.IsZero() {
			now = time.Now().UTC()
		}
		est := now.Add(*td.TimeLeft).UTC().Format(time.RFC3339)
		estCompletion = &est
	}
	return QueueResource{
		ID:                                  scheduler.QueueItemID(td.DownloadClientID, td.ID),
		MovieID:                             td.MovieID,
		Movie:                               movie,
		Languages:                           languagesToDTO(langs),
		Quality:                             qm,
		CustomFormats:                       cfs,
		CustomFormatScore:                   cfScore,
		Size:                                float64(td.Size),
		Title:                               td.Title,
		EstimatedCompletionTime:             estCompletion,
		Added:                               formatTimePtrUTC(&td.AddedAt),
		Status:                              trackedStateToQueueStatus(td.State),
		ClientStatus:                        td.ClientStatus,
		ClientStatusDetail:                  td.ClientStatusDetail,
		TrackedDownloadStatus:               tdStatus,
		TrackedDownloadState:                trackedStateToRadarr(td.State),
		StatusMessages:                      msgs,
		ErrorMessage:                        errMsg,
		DownloadID:                          td.ID,
		Protocol:                            proto,
		DownloadClient:                      clientName,
		DownloadClientHasPostImportCategory: hasPostImportCategory,
		Indexer:                             td.Indexer,
		OutputPath:                          td.OutputPath,
		SizeLeft:                            float64(td.SizeLeft),
		TimeLeft:                            timeLeft,
	}
}

func trackedStateToQueueStatus(st domain.TrackedDownloadState) string {
	switch st {
	case domain.TrackedDownloadStateQueued:
		return "queued"
	case domain.TrackedDownloadStateDownloading:
		return "downloading"
	case domain.TrackedDownloadStateImportPending, domain.TrackedDownloadStateImporting, domain.TrackedDownloadStateImported, domain.TrackedDownloadStateIgnored:
		return "completed"
	case domain.TrackedDownloadStateImportBlocked:
		return "warning"
	case domain.TrackedDownloadStateFailed:
		return "failed"
	default:
		return "unknown"
	}
}

func trackedStateToRadarr(st domain.TrackedDownloadState) string {
	switch st {
	case domain.TrackedDownloadStateQueued, domain.TrackedDownloadStateDownloading:
		return "downloading"
	case domain.TrackedDownloadStateImportPending:
		return "importPending"
	case domain.TrackedDownloadStateImporting:
		return "importing"
	case domain.TrackedDownloadStateImported:
		return "imported"
	case domain.TrackedDownloadStateImportBlocked:
		return "importBlocked"
	case domain.TrackedDownloadStateFailed:
		return "failed"
	case domain.TrackedDownloadStateIgnored:
		return "ignored"
	default:
		return "downloading"
	}
}

func commandToResource(cmd domain.Command) CommandResource {
	priority := "normal"
	if cmd.Priority > 0 {
		priority = "high"
	} else if cmd.Priority < 0 {
		priority = "low"
	}

	status := string(cmd.Status)
	if !cmd.Status.Valid() {
		status = string(domain.CommandStatusQueued)
	}

	result := "unknown"
	switch cmd.Status {
	case domain.CommandStatusCompleted:
		result = "successful"
	case domain.CommandStatusFailed, domain.CommandStatusAborted:
		result = "unsuccessful"
	}

	trigger := string(cmd.Trigger)
	if trigger == "" {
		trigger = string(domain.CommandTriggerManual)
	}

	queued := formatTimeUTC(cmd.QueuedAt)
	started := formatTimePtrUTC(cmd.StartedAt)
	ended := formatTimePtrUTC(cmd.EndedAt)

	var duration *string
	if cmd.StartedAt != nil && cmd.EndedAt != nil {
		d := formatTimeSpan(cmd.EndedAt.Sub(*cmd.StartedAt))
		duration = &d
	}

	stateChange := &queued
	if ended != nil {
		stateChange = ended
	} else if started != nil {
		stateChange = started
	}

	var completionMsg *string
	if cmd.Message != "" {
		m := cmd.Message
		completionMsg = &m
	}

	return CommandResource{
		ID:          cmd.ID,
		Name:        cmd.Name,
		CommandName: cmd.Name,
		Message:     cmd.Message,
		Body: &CommandBodyResource{
			SendUpdatesToClient: true,
			UpdateScheduledTask: true,
			CompletionMessage:   completionMsg,
			Name:                cmd.Name,
			LastExecutionTime:   ended,
			LastStartTime:       started,
			Trigger:             trigger,
		},
		Priority:            priority,
		Status:              status,
		Result:              result,
		Queued:              queued,
		Started:             started,
		Ended:               ended,
		Duration:            duration,
		Exception:           cmd.Exception,
		Trigger:             trigger,
		StateChangeTime:     stateChange,
		SendUpdatesToClient: true,
		UpdateScheduledTask: true,
		LastExecutionTime:   ended,
	}
}

func joinNonEmpty(items []string, sep string) string {
	var filtered []string
	for _, it := range items {
		if t := strings.TrimSpace(it); t != "" {
			filtered = append(filtered, t)
		}
	}
	return strings.Join(filtered, sep)
}
