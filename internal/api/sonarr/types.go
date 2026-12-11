package sonarr

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
)

// PingResource matches Sonarr's PingResource schema.
type PingResource struct {
	Status string `json:"status"`
}

// ApiInfoResource matches Sonarr's ApiInfoResource schema.
type ApiInfoResource struct {
	Current    string   `json:"current"`
	Deprecated []string `json:"deprecated"`
}

// SystemResource matches Sonarr's SystemResource schema.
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
	Authentication                string `json:"authentication"`
	SQLiteVersion                 string `json:"sqliteVersion"`
	MigrationVersion              int    `json:"migrationVersion"`
	URLBase                       string `json:"urlBase"`
	RuntimeVersion                string `json:"runtimeVersion"`
	RuntimeName                   string `json:"runtimeName"`
	StartTime                     string `json:"startTime"`
	PackageVersion                string `json:"packageVersion"`
	PackageAuthor                 string `json:"packageAuthor"`
	PackageUpdateMechanism        string `json:"packageUpdateMechanism"`
	PackageUpdateMechanismMessage string `json:"packageUpdateMechanismMessage"`
	DatabaseVersion               string `json:"databaseVersion"`
	DatabaseType                  string `json:"databaseType"`
}

// HealthResource matches Sonarr's HealthResource schema.
type HealthResource struct {
	ID      int64  `json:"id"`
	Source  string `json:"source"`
	Type    string `json:"type"`
	Message string `json:"message"`
	WikiURL string `json:"wikiUrl"`
}

// DiskSpaceResource matches Sonarr's DiskSpaceResource schema.
type DiskSpaceResource struct {
	ID         int64  `json:"id"`
	Path       string `json:"path"`
	Label      string `json:"label"`
	FreeSpace  int64  `json:"freeSpace"`
	TotalSpace int64  `json:"totalSpace"`
}

// TaskResource matches Sonarr's TaskResource schema.
type TaskResource struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	TaskName      string `json:"taskName"`
	Interval      int    `json:"interval"`
	LastExecution string `json:"lastExecution"`
	LastStartTime string `json:"lastStartTime"`
	NextExecution string `json:"nextExecution"`
	LastDuration  string `json:"lastDuration"`
}

// LanguageDTO matches Sonarr's Language schema.
type LanguageDTO struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// LanguageResource matches Sonarr's LanguageResource schema.
type LanguageResource struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	NameLower string `json:"nameLower"`
}

// MediaCoverResource matches Sonarr's MediaCover schema.
type MediaCoverResource struct {
	CoverType string `json:"coverType"`
	URL       string `json:"url"`
	RemoteURL string `json:"remoteUrl"`
}

// RatingsResource matches Sonarr's Ratings schema.
type RatingsResource struct {
	Votes int     `json:"votes"`
	Value float64 `json:"value"`
}

// AlternateTitleResource matches Sonarr's AlternateTitleResource schema.
type AlternateTitleResource struct {
	Title             string `json:"title"`
	SeasonNumber      *int   `json:"seasonNumber,omitempty"`
	SceneSeasonNumber *int   `json:"sceneSeasonNumber,omitempty"`
	SceneOrigin       string `json:"sceneOrigin,omitempty"`
	Comment           string `json:"comment,omitempty"`
}

// SeasonStatisticsResource matches Sonarr's SeasonStatisticsResource schema.
type SeasonStatisticsResource struct {
	NextAiring        *string  `json:"nextAiring,omitempty"`
	PreviousAiring    *string  `json:"previousAiring,omitempty"`
	EpisodeFileCount  int      `json:"episodeFileCount"`
	EpisodeCount      int      `json:"episodeCount"`
	TotalEpisodeCount int      `json:"totalEpisodeCount"`
	SizeOnDisk        int64    `json:"sizeOnDisk"`
	ReleaseGroups     []string `json:"releaseGroups"`
	PercentOfEpisodes float64  `json:"percentOfEpisodes"`
}

// SeasonResource matches Sonarr's SeasonResource schema.
type SeasonResource struct {
	SeasonNumber int                       `json:"seasonNumber"`
	Monitored    bool                      `json:"monitored"`
	Title        string                    `json:"title,omitempty"`
	Statistics   *SeasonStatisticsResource `json:"statistics,omitempty"`
	Images       []MediaCoverResource      `json:"images"`
}

// SeriesStatisticsResource matches Sonarr's SeriesStatisticsResource schema.
type SeriesStatisticsResource struct {
	SeasonCount       int      `json:"seasonCount"`
	EpisodeFileCount  int      `json:"episodeFileCount"`
	EpisodeCount      int      `json:"episodeCount"`
	TotalEpisodeCount int      `json:"totalEpisodeCount"`
	SizeOnDisk        int64    `json:"sizeOnDisk"`
	ReleaseGroups     []string `json:"releaseGroups"`
	PercentOfEpisodes float64  `json:"percentOfEpisodes"`
}

// AddSeriesOptions matches Sonarr's AddSeriesOptions schema.
type AddSeriesOptions struct {
	IgnoreEpisodesWithFiles      bool   `json:"ignoreEpisodesWithFiles"`
	IgnoreEpisodesWithoutFiles   bool   `json:"ignoreEpisodesWithoutFiles"`
	Monitor                      string `json:"monitor"`
	SearchForMissingEpisodes     bool   `json:"searchForMissingEpisodes"`
	SearchForCutoffUnmetEpisodes bool   `json:"searchForCutoffUnmetEpisodes"`
}

// SeriesResource matches Sonarr's SeriesResource schema.
type SeriesResource struct {
	ID                 int64                     `json:"id"`
	Title              string                    `json:"title"`
	AlternateTitles    []AlternateTitleResource  `json:"alternateTitles"`
	SortTitle          string                    `json:"sortTitle"`
	Status             string                    `json:"status"`
	Ended              bool                      `json:"ended"`
	ProfileName        string                    `json:"profileName,omitempty"`
	Overview           string                    `json:"overview,omitempty"`
	NextAiring         *string                   `json:"nextAiring,omitempty"`
	PreviousAiring     *string                   `json:"previousAiring,omitempty"`
	Network            string                    `json:"network,omitempty"`
	AirTime            string                    `json:"airTime,omitempty"`
	Images             []MediaCoverResource      `json:"images"`
	Language           LanguageDTO               `json:"language"`
	OriginalLanguage   LanguageDTO               `json:"originalLanguage"`
	RemotePoster       string                    `json:"remotePoster,omitempty"`
	Seasons            []SeasonResource          `json:"seasons"`
	Year               int                       `json:"year"`
	Path               string                    `json:"path,omitempty"`
	QualityProfileID   int64                     `json:"qualityProfileId"`
	SeasonFolder       bool                      `json:"seasonFolder"`
	Monitored          bool                      `json:"monitored"`
	MonitorNewItems    string                    `json:"monitorNewItems"`
	UseSceneNumbering  bool                      `json:"useSceneNumbering"`
	Runtime            int                       `json:"runtime"`
	TVDBID             int                       `json:"tvdbId"`
	TVRageID           int                       `json:"tvRageId"`
	TVMazeID           int                       `json:"tvMazeId"`
	TMDBID             int                       `json:"tmdbId"`
	FirstAired         *string                   `json:"firstAired,omitempty"`
	LastAired          *string                   `json:"lastAired,omitempty"`
	SeriesType         string                    `json:"seriesType"`
	CleanTitle         string                    `json:"cleanTitle,omitempty"`
	OriginalTitle      string                    `json:"originalTitle,omitempty"`
	CleanOriginalTitle string                    `json:"cleanOriginalTitle,omitempty"`
	IMDbID             string                    `json:"imdbId,omitempty"`
	TitleSlug          string                    `json:"titleSlug,omitempty"`
	RootFolderPath     string                    `json:"rootFolderPath,omitempty"`
	Folder             string                    `json:"folder,omitempty"`
	Certification      string                    `json:"certification,omitempty"`
	Genres             []string                  `json:"genres"`
	Tags               []int64                   `json:"tags"`
	Added              string                    `json:"added"`
	AddOptions         *AddSeriesOptions         `json:"addOptions,omitempty"`
	Ratings            *RatingsResource          `json:"ratings,omitempty"`
	Statistics         *SeriesStatisticsResource `json:"statistics,omitempty"`
	EpisodesChanged    *bool                     `json:"episodesChanged,omitempty"`
	LanguageProfileID  int64                     `json:"languageProfileId"`
}

// QualityResource matches Sonarr's Quality schema.
type QualityResource struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Source     string `json:"source"`
	Resolution int    `json:"resolution"`
}

// RevisionResource matches Sonarr's Revision schema.
type RevisionResource struct {
	Version  int  `json:"version"`
	Real     int  `json:"real"`
	IsRepack bool `json:"isRepack"`
}

// QualityModelResource matches Sonarr's QualityModel schema.
type QualityModelResource struct {
	Quality  QualityResource  `json:"quality"`
	Revision RevisionResource `json:"revision"`
}

// MediaInfoResource matches Sonarr's MediaInfoResource schema.
type MediaInfoResource struct {
	ID                    int64   `json:"id"`
	AudioBitrate          int64   `json:"audioBitrate"`
	AudioChannels         float64 `json:"audioChannels"`
	AudioCodec            string  `json:"audioCodec,omitempty"`
	AudioLanguages        string  `json:"audioLanguages,omitempty"`
	AudioStreamCount      int     `json:"audioStreamCount"`
	VideoBitDepth         int     `json:"videoBitDepth"`
	VideoBitrate          int64   `json:"videoBitrate"`
	VideoCodec            string  `json:"videoCodec,omitempty"`
	VideoFps              float64 `json:"videoFps"`
	VideoDynamicRange     string  `json:"videoDynamicRange,omitempty"`
	VideoDynamicRangeType string  `json:"videoDynamicRangeType,omitempty"`
	Resolution            string  `json:"resolution,omitempty"`
	RunTime               string  `json:"runTime,omitempty"`
	ScanType              string  `json:"scanType,omitempty"`
	Subtitles             string  `json:"subtitles,omitempty"`
}

// EpisodeFileResource matches Sonarr's EpisodeFileResource schema.
type EpisodeFileResource struct {
	ID                  int64                  `json:"id"`
	SeriesID            int64                  `json:"seriesId"`
	SeasonNumber        int                    `json:"seasonNumber"`
	RelativePath        string                 `json:"relativePath"`
	Path                string                 `json:"path"`
	Size                int64                  `json:"size"`
	DateAdded           string                 `json:"dateAdded"`
	SceneName           string                 `json:"sceneName,omitempty"`
	ReleaseGroup        string                 `json:"releaseGroup,omitempty"`
	Languages           []LanguageDTO          `json:"languages"`
	Quality             *QualityModelResource  `json:"quality,omitempty"`
	CustomFormats       []CustomFormatResource `json:"customFormats"`
	CustomFormatScore   int                    `json:"customFormatScore"`
	IndexerFlags        *int                   `json:"indexerFlags,omitempty"`
	ReleaseType         string                 `json:"releaseType"`
	MediaInfo           *MediaInfoResource     `json:"mediaInfo,omitempty"`
	QualityCutoffNotMet bool                   `json:"qualityCutoffNotMet"`
}

// EpisodeResource matches Sonarr's EpisodeResource schema.
type EpisodeResource struct {
	ID                         int64                `json:"id"`
	SeriesID                   int64                `json:"seriesId"`
	TVDBID                     int                  `json:"tvdbId"`
	EpisodeFileID              int64                `json:"episodeFileId"`
	SeasonNumber               int                  `json:"seasonNumber"`
	EpisodeNumber              int                  `json:"episodeNumber"`
	Title                      string               `json:"title"`
	AirDate                    string               `json:"airDate,omitempty"`
	AirDateUTC                 *string              `json:"airDateUtc,omitempty"`
	LastSearchTime             *string              `json:"lastSearchTime,omitempty"`
	Runtime                    int                  `json:"runtime"`
	FinaleType                 string               `json:"finaleType,omitempty"`
	Overview                   string               `json:"overview,omitempty"`
	EpisodeFile                *EpisodeFileResource `json:"episodeFile,omitempty"`
	HasFile                    bool                 `json:"hasFile"`
	Monitored                  bool                 `json:"monitored"`
	AbsoluteEpisodeNumber      *int                 `json:"absoluteEpisodeNumber,omitempty"`
	SceneAbsoluteEpisodeNumber *int                 `json:"sceneAbsoluteEpisodeNumber,omitempty"`
	SceneEpisodeNumber         *int                 `json:"sceneEpisodeNumber,omitempty"`
	SceneSeasonNumber          *int                 `json:"sceneSeasonNumber,omitempty"`
	UnverifiedSceneNumbering   bool                 `json:"unverifiedSceneNumbering"`
	Series                     *SeriesResource      `json:"series,omitempty"`
	Images                     []MediaCoverResource `json:"images"`
}

// EpisodesMonitoredResource matches Sonarr's EpisodesMonitoredResource schema.
type EpisodesMonitoredResource struct {
	EpisodeIDs []int64 `json:"episodeIds"`
	Monitored  bool    `json:"monitored"`
}

// ReleaseEpisodeResource matches Sonarr's ReleaseEpisodeResource schema.
type ReleaseEpisodeResource struct {
	ID                    int64  `json:"id"`
	SeasonNumber          int    `json:"seasonNumber"`
	EpisodeNumber         int    `json:"episodeNumber"`
	AbsoluteEpisodeNumber *int   `json:"absoluteEpisodeNumber,omitempty"`
	Title                 string `json:"title,omitempty"`
}

// ReleaseResource matches Sonarr's ReleaseResource schema.
type ReleaseResource struct {
	ID                           int64                    `json:"id"`
	GUID                         string                   `json:"guid"`
	Quality                      *QualityModelResource    `json:"quality,omitempty"`
	QualityWeight                int                      `json:"qualityWeight"`
	Age                          int                      `json:"age"`
	AgeHours                     float64                  `json:"ageHours"`
	AgeMinutes                   float64                  `json:"ageMinutes"`
	Size                         int64                    `json:"size"`
	IndexerID                    int64                    `json:"indexerId"`
	Indexer                      string                   `json:"indexer"`
	ReleaseGroup                 string                   `json:"releaseGroup,omitempty"`
	SubGroup                     string                   `json:"subGroup,omitempty"`
	ReleaseHash                  string                   `json:"releaseHash,omitempty"`
	Title                        string                   `json:"title"`
	FullSeason                   bool                     `json:"fullSeason"`
	SceneSource                  bool                     `json:"sceneSource"`
	SeasonNumber                 int                      `json:"seasonNumber"`
	SeasonNumbers                []int                    `json:"seasonNumbers"`
	Languages                    []LanguageDTO            `json:"languages"`
	LanguageWeight               int                      `json:"languageWeight"`
	AirDate                      string                   `json:"airDate,omitempty"`
	SeriesTitle                  string                   `json:"seriesTitle,omitempty"`
	EpisodeNumbers               []int                    `json:"episodeNumbers"`
	AbsoluteEpisodeNumbers       []int                    `json:"absoluteEpisodeNumbers"`
	MappedSeasonNumber           *int                     `json:"mappedSeasonNumber,omitempty"`
	MappedEpisodeNumbers         []int                    `json:"mappedEpisodeNumbers"`
	MappedAbsoluteEpisodeNumbers []int                    `json:"mappedAbsoluteEpisodeNumbers"`
	MappedSeriesID               *int64                   `json:"mappedSeriesId,omitempty"`
	MappedEpisodeInfo            []ReleaseEpisodeResource `json:"mappedEpisodeInfo"`
	Approved                     bool                     `json:"approved"`
	TemporarilyRejected          bool                     `json:"temporarilyRejected"`
	Rejected                     bool                     `json:"rejected"`
	TVDBID                       int                      `json:"tvdbId"`
	TVRageID                     int                      `json:"tvRageId"`
	IMDbID                       string                   `json:"imdbId,omitempty"`
	TMDBID                       int                      `json:"tmdbId"`
	Rejections                   []string                 `json:"rejections"`
	PublishDate                  string                   `json:"publishDate"`
	CommentURL                   string                   `json:"commentUrl,omitempty"`
	DownloadURL                  string                   `json:"downloadUrl,omitempty"`
	InfoURL                      string                   `json:"infoUrl,omitempty"`
	EpisodeRequested             bool                     `json:"episodeRequested"`
	DownloadAllowed              bool                     `json:"downloadAllowed"`
	ReleaseWeight                int                      `json:"releaseWeight"`
	CustomFormats                []CustomFormatResource   `json:"customFormats"`
	CustomFormatScore            int                      `json:"customFormatScore"`
	SceneMapping                 *AlternateTitleResource  `json:"sceneMapping,omitempty"`
	MagnetURL                    string                   `json:"magnetUrl,omitempty"`
	InfoHash                     string                   `json:"infoHash,omitempty"`
	Seeders                      *int                     `json:"seeders,omitempty"`
	Leechers                     *int                     `json:"leechers,omitempty"`
	Protocol                     string                   `json:"protocol"`
	IndexerFlags                 int                      `json:"indexerFlags"`
	IsDaily                      bool                     `json:"isDaily"`
	IsAbsoluteNumbering          bool                     `json:"isAbsoluteNumbering"`
	IsPossibleSpecialEpisode     bool                     `json:"isPossibleSpecialEpisode"`
	Special                      bool                     `json:"special"`
	SeriesID                     *int64                   `json:"seriesId,omitempty"`
	EpisodeID                    *int64                   `json:"episodeId,omitempty"`
	EpisodeIDs                   []int64                  `json:"episodeIds"`
	DownloadClientID             *int64                   `json:"downloadClientId,omitempty"`
	DownloadClient               string                   `json:"downloadClient,omitempty"`
	ShouldOverride               *bool                    `json:"shouldOverride,omitempty"`
}

// TrackedDownloadStatusMessageResource matches Sonarr's TrackedDownloadStatusMessage schema.
type TrackedDownloadStatusMessageResource struct {
	Title    string   `json:"title"`
	Messages []string `json:"messages"`
}

// QueueResource matches Sonarr's QueueResource schema.
type QueueResource struct {
	ID                                  int64                                  `json:"id"`
	SeriesID                            *int64                                 `json:"seriesId,omitempty"`
	EpisodeID                           *int64                                 `json:"episodeId,omitempty"`
	SeasonNumber                        *int                                   `json:"seasonNumber,omitempty"`
	Series                              *SeriesResource                        `json:"series,omitempty"`
	Episode                             *EpisodeResource                       `json:"episode,omitempty"`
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
	EpisodeHasFile                      bool                                   `json:"episodeHasFile"`
	SizeLeft                            float64                                `json:"sizeleft"`
	TimeLeft                            *string                                `json:"timeleft,omitempty"`
}

// QueueStatusResource matches Sonarr's QueueStatusResource schema.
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

// HistoryResource matches Sonarr's HistoryResource schema.
type HistoryResource struct {
	ID                  int64                  `json:"id"`
	EpisodeID           int64                  `json:"episodeId"`
	SeriesID            int64                  `json:"seriesId"`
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
	Episode             *EpisodeResource       `json:"episode,omitempty"`
	Series              *SeriesResource        `json:"series,omitempty"`
}

// BlocklistResource matches Sonarr's BlocklistResource schema.
type BlocklistResource struct {
	ID            int64                  `json:"id"`
	SeriesID      int64                  `json:"seriesId"`
	EpisodeIDs    []int64                `json:"episodeIds"`
	SourceTitle   string                 `json:"sourceTitle"`
	Languages     []LanguageDTO          `json:"languages"`
	Quality       *QualityModelResource  `json:"quality,omitempty"`
	CustomFormats []CustomFormatResource `json:"customFormats"`
	Date          string                 `json:"date"`
	Protocol      string                 `json:"protocol"`
	Indexer       string                 `json:"indexer,omitempty"`
	Message       string                 `json:"message,omitempty"`
	Series        *SeriesResource        `json:"series,omitempty"`
}

// CommandBodyResource matches Sonarr's Command schema.
type CommandBodyResource struct {
	SendUpdatesToClient bool    `json:"sendUpdatesToClient"`
	UpdateScheduledTask bool    `json:"updateScheduledTask"`
	CompletionMessage   *string `json:"completionMessage,omitempty"`
	RequiresDiskAccess  bool    `json:"requiresDiskAccess"`
	IsExclusive         bool    `json:"isExclusive"`
	IsLongRunning       bool    `json:"isLongRunning"`
	Name                string  `json:"name"`
	LastExecutionTime   *string `json:"lastExecutionTime,omitempty"`
	LastStartTime       *string `json:"lastStartTime,omitempty"`
	Trigger             string  `json:"trigger"`
	SuppressMessages    bool    `json:"suppressMessages"`
	ClientUserAgent     *string `json:"clientUserAgent,omitempty"`
}

// CommandResource matches Sonarr's CommandResource schema.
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

// UnmappedFolderResource matches Sonarr's UnmappedFolder schema.
type UnmappedFolderResource struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	RelativePath string `json:"relativePath"`
}

// RootFolderResource matches Sonarr's RootFolderResource schema.
type RootFolderResource struct {
	ID              int64                    `json:"id"`
	Path            string                   `json:"path"`
	Accessible      bool                     `json:"accessible"`
	FreeSpace       *int64                   `json:"freeSpace,omitempty"`
	TotalSpace      *int64                   `json:"totalSpace,omitempty"`
	UnmappedFolders []UnmappedFolderResource `json:"unmappedFolders"`
}

// QualityProfileQualityItemResource matches Sonarr's QualityProfileQualityItemResource schema.
type QualityProfileQualityItemResource struct {
	ID            int                                 `json:"id,omitempty"`
	Name          string                              `json:"name,omitempty"`
	Quality       *QualityResource                    `json:"quality,omitempty"`
	Items         []QualityProfileQualityItemResource `json:"items"`
	Allowed       bool                                `json:"allowed"`
	MinSize       *float64                            `json:"minSize,omitempty"`
	MaxSize       *float64                            `json:"maxSize,omitempty"`
	PreferredSize *float64                            `json:"preferredSize,omitempty"`
}

// ProfileFormatItemResource matches Sonarr's ProfileFormatItemResource schema.
type ProfileFormatItemResource struct {
	ID     int64  `json:"id"`
	Format int64  `json:"format"`
	Name   string `json:"name"`
	Score  int    `json:"score"`
}

// QualityProfileResource matches Sonarr's QualityProfileResource schema (no language field).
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
}

// QualityDefinitionResource matches Sonarr's QualityDefinitionResource schema (no groupName field).
type QualityDefinitionResource struct {
	ID            int64            `json:"id"`
	Quality       *QualityResource `json:"quality,omitempty"`
	Title         string           `json:"title"`
	Weight        int              `json:"weight"`
	MinSize       *float64         `json:"minSize,omitempty"`
	MaxSize       *float64         `json:"maxSize,omitempty"`
	PreferredSize *float64         `json:"preferredSize,omitempty"`
}

// CustomFormatSpecificationSchema matches Sonarr's CustomFormatSpecificationSchema.
type CustomFormatSpecificationSchema struct {
	ID                 int64                             `json:"id"`
	Name               string                            `json:"name"`
	Implementation     string                            `json:"implementation"`
	ImplementationName string                            `json:"implementationName"`
	InfoLink           string                            `json:"infoLink,omitempty"`
	Negate             bool                              `json:"negate"`
	Required           bool                              `json:"required"`
	Fields             []FieldResource                   `json:"fields"`
	Presets            []CustomFormatSpecificationSchema `json:"presets,omitempty"`
}

// CustomFormatResource matches Sonarr's CustomFormatResource schema.
type CustomFormatResource struct {
	ID                              int64                             `json:"id"`
	Name                            string                            `json:"name"`
	IncludeCustomFormatWhenRenaming *bool                             `json:"includeCustomFormatWhenRenaming,omitempty"`
	Specifications                  []CustomFormatSpecificationSchema `json:"specifications"`
}

// TagResource matches Sonarr's TagResource schema.
type TagResource struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
}

// TagDetailsResource matches Sonarr's TagDetailsResource schema.
type TagDetailsResource struct {
	ID                        int64   `json:"id"`
	Label                     string  `json:"label"`
	DelayProfileIDs           []int64 `json:"delayProfileIds"`
	ImportListIDs             []int64 `json:"importListIds"`
	NotificationIDs           []int64 `json:"notificationIds"`
	RestrictionIDs            []int64 `json:"restrictionIds"`
	ExcludedReleaseProfileIDs []int64 `json:"excludedReleaseProfileIds"`
	IndexerIDs                []int64 `json:"indexerIds"`
	DownloadClientIDs         []int64 `json:"downloadClientIds"`
	AutoTagIDs                []int64 `json:"autoTagIds"`
	SeriesIDs                 []int64 `json:"seriesIds"`
}

// SelectOptionResource matches Sonarr's SelectOption schema.
type SelectOptionResource struct {
	Value any    `json:"value"`
	Name  string `json:"name"`
	Order int    `json:"order"`
	Hint  string `json:"hint,omitempty"`
}

// FieldResource matches Sonarr's Field schema.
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

// ProviderMessageResource matches Sonarr's ProviderMessage schema.
type ProviderMessageResource struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// IndexerResource matches Sonarr's IndexerResource schema.
type IndexerResource struct {
	ID                                  int64                    `json:"id"`
	Name                                string                   `json:"name"`
	Fields                              []FieldResource          `json:"fields"`
	ImplementationName                  string                   `json:"implementationName"`
	Implementation                      string                   `json:"implementation"`
	ConfigContract                      string                   `json:"configContract"`
	InfoLink                            string                   `json:"infoLink,omitempty"`
	Message                             *ProviderMessageResource `json:"message,omitempty"`
	Tags                                []int64                  `json:"tags"`
	Presets                             []IndexerResource        `json:"presets,omitempty"`
	EnableRss                           bool                     `json:"enableRss"`
	EnableAutomaticSearch               bool                     `json:"enableAutomaticSearch"`
	EnableInteractiveSearch             bool                     `json:"enableInteractiveSearch"`
	SupportsRss                         bool                     `json:"supportsRss"`
	SupportsSearch                      bool                     `json:"supportsSearch"`
	Protocol                            string                   `json:"protocol"`
	Priority                            int                      `json:"priority"`
	SeasonSearchMaximumSingleEpisodeAge int                      `json:"seasonSearchMaximumSingleEpisodeAge"`
	DownloadClientID                    int64                    `json:"downloadClientId"`
}

// DownloadClientResource matches Sonarr's DownloadClientResource schema.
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

// NotificationResource matches Sonarr's NotificationResource schema.
type NotificationResource struct {
	ID                                    int64                    `json:"id"`
	Name                                  string                   `json:"name"`
	Fields                                []FieldResource          `json:"fields"`
	ImplementationName                    string                   `json:"implementationName"`
	Implementation                        string                   `json:"implementation"`
	ConfigContract                        string                   `json:"configContract"`
	InfoLink                              string                   `json:"infoLink,omitempty"`
	Message                               *ProviderMessageResource `json:"message,omitempty"`
	Tags                                  []int64                  `json:"tags"`
	Presets                               []NotificationResource   `json:"presets,omitempty"`
	Link                                  string                   `json:"link,omitempty"`
	OnGrab                                bool                     `json:"onGrab"`
	OnDownload                            bool                     `json:"onDownload"`
	OnUpgrade                             bool                     `json:"onUpgrade"`
	OnImportComplete                      bool                     `json:"onImportComplete"`
	OnRename                              bool                     `json:"onRename"`
	OnSeriesAdd                           bool                     `json:"onSeriesAdd"`
	OnSeriesDelete                        bool                     `json:"onSeriesDelete"`
	OnEpisodeFileDelete                   bool                     `json:"onEpisodeFileDelete"`
	OnEpisodeFileDeleteForUpgrade         bool                     `json:"onEpisodeFileDeleteForUpgrade"`
	OnHealthIssue                         bool                     `json:"onHealthIssue"`
	IncludeHealthWarnings                 bool                     `json:"includeHealthWarnings"`
	OnHealthRestored                      bool                     `json:"onHealthRestored"`
	OnApplicationUpdate                   bool                     `json:"onApplicationUpdate"`
	OnManualInteractionRequired           bool                     `json:"onManualInteractionRequired"`
	SupportsOnGrab                        bool                     `json:"supportsOnGrab"`
	SupportsOnDownload                    bool                     `json:"supportsOnDownload"`
	SupportsOnUpgrade                     bool                     `json:"supportsOnUpgrade"`
	SupportsOnImportComplete              bool                     `json:"supportsOnImportComplete"`
	SupportsOnRename                      bool                     `json:"supportsOnRename"`
	SupportsOnSeriesAdd                   bool                     `json:"supportsOnSeriesAdd"`
	SupportsOnSeriesDelete                bool                     `json:"supportsOnSeriesDelete"`
	SupportsOnEpisodeFileDelete           bool                     `json:"supportsOnEpisodeFileDelete"`
	SupportsOnEpisodeFileDeleteForUpgrade bool                     `json:"supportsOnEpisodeFileDeleteForUpgrade"`
	SupportsOnHealthIssue                 bool                     `json:"supportsOnHealthIssue"`
	SupportsOnHealthRestored              bool                     `json:"supportsOnHealthRestored"`
	SupportsOnApplicationUpdate           bool                     `json:"supportsOnApplicationUpdate"`
	SupportsOnManualInteractionRequired   bool                     `json:"supportsOnManualInteractionRequired"`
	TestCommand                           string                   `json:"testCommand,omitempty"`
}

// NamingConfigResource matches Sonarr's NamingConfigResource schema.
type NamingConfigResource struct {
	ID                           int64  `json:"id"`
	RenameEpisodes               bool   `json:"renameEpisodes"`
	ReplaceIllegalCharacters     bool   `json:"replaceIllegalCharacters"`
	ColonReplacementFormat       int    `json:"colonReplacementFormat"`
	CustomColonReplacementFormat string `json:"customColonReplacementFormat,omitempty"`
	MultiEpisodeStyle            int    `json:"multiEpisodeStyle"`
	StandardEpisodeFormat        string `json:"standardEpisodeFormat"`
	DailyEpisodeFormat           string `json:"dailyEpisodeFormat"`
	AnimeEpisodeFormat           string `json:"animeEpisodeFormat"`
	SeriesFolderFormat           string `json:"seriesFolderFormat"`
	SeasonFolderFormat           string `json:"seasonFolderFormat"`
	SpecialsFolderFormat         string `json:"specialsFolderFormat"`
}

// HostConfigResource matches Sonarr's HostConfigResource schema.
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
	URLBase                   string `json:"urlBase,omitempty"`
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

// MediaManagementConfigResource matches Sonarr's MediaManagementConfigResource schema.
type MediaManagementConfigResource struct {
	ID                                        int64   `json:"id"`
	AutoUnmonitorPreviouslyDownloadedEpisodes bool    `json:"autoUnmonitorPreviouslyDownloadedEpisodes"`
	RecycleBin                                string  `json:"recycleBin"`
	RecycleBinCleanupDays                     int     `json:"recycleBinCleanupDays"`
	DownloadPropersAndRepacks                 string  `json:"downloadPropersAndRepacks"`
	CreateEmptySeriesFolders                  bool    `json:"createEmptySeriesFolders"`
	DeleteEmptyFolders                        bool    `json:"deleteEmptyFolders"`
	FileDate                                  string  `json:"fileDate"`
	RescanAfterRefresh                        string  `json:"rescanAfterRefresh"`
	SetPermissionsLinux                       bool    `json:"setPermissionsLinux"`
	ChmodFolder                               string  `json:"chmodFolder"`
	ChownGroup                                string  `json:"chownGroup"`
	EpisodeTitleRequired                      string  `json:"episodeTitleRequired"`
	SkipFreeSpaceCheckWhenGrabbing            bool    `json:"skipFreeSpaceCheckWhenGrabbing"`
	SkipFreeSpaceCheckWhenImporting           bool    `json:"skipFreeSpaceCheckWhenImporting"`
	MinimumFreeSpaceWhenImporting             int     `json:"minimumFreeSpaceWhenImporting"`
	CopyUsingHardlinks                        bool    `json:"copyUsingHardlinks"`
	UseScriptImport                           bool    `json:"useScriptImport"`
	ScriptImportPath                          string  `json:"scriptImportPath"`
	ImportExtraFiles                          bool    `json:"importExtraFiles"`
	ExtraFileExtensions                       string  `json:"extraFileExtensions"`
	EnableMediaInfo                           bool    `json:"enableMediaInfo"`
	UserRejectedExtensions                    string  `json:"userRejectedExtensions,omitempty"`
	SeasonPackUpgrade                         string  `json:"seasonPackUpgrade"`
	SeasonPackUpgradeThreshold                float64 `json:"seasonPackUpgradeThreshold"`
}

// ImportListExclusionResource matches Sonarr's ImportListExclusionResource schema.
type ImportListExclusionResource struct {
	ID     int64  `json:"id"`
	TVDBID int    `json:"tvdbId"`
	Title  string `json:"title"`
}

// BulkDeleteRequest matches Sonarr's bulk delete body (`{ "ids": [...] }`).
type BulkDeleteRequest struct {
	IDs []int64 `json:"ids"`
}

// PagingResource matches Sonarr's *PagingResource schemas.
type PagingResource[T any] struct {
	Page          int    `json:"page"`
	PageSize      int    `json:"pageSize"`
	SortKey       string `json:"sortKey"`
	SortDirection string `json:"sortDirection"`
	TotalRecords  int    `json:"totalRecords"`
	Records       []T    `json:"records"`
}

// --- Converters ---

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
	if len(langs) == 0 {
		return []LanguageDTO{}
	}
	out := make([]LanguageDTO, 0, len(langs))
	for _, l := range langs {
		out = append(out, languageToDTO(l))
	}
	return out
}

func languagesFromDTO(dtos []LanguageDTO) []domain.Language {
	if len(dtos) == 0 {
		return nil
	}
	out := make([]domain.Language, 0, len(dtos))
	for _, d := range dtos {
		if found, ok := domain.LanguageByID(d.ID); ok {
			out = append(out, found)
		} else if d.ID != 0 || d.Name != "" {
			out = append(out, domain.Language{ID: d.ID, Name: d.Name})
		}
	}
	return out
}

func sonarrQualitySource(q domain.Quality) string {
	switch q.Source {
	case domain.QualitySourceTV:
		if q.Modifier == domain.QualityModifierRawHD {
			return "televisionRaw"
		}
		return "television"
	case domain.QualitySourceWEBDL:
		return "web"
	case domain.QualitySourceWEBRip:
		return "webRip"
	case domain.QualitySourceDVD:
		return "dvd"
	case domain.QualitySourceBluray:
		if q.Modifier == domain.QualityModifierRemux || q.Modifier == domain.QualityModifierBRDisk {
			return "blurayRaw"
		}
		return "bluray"
	default:
		return "unknown"
	}
}

func sonarrQualityName(name string) string {
	switch name {
	case "Remux-1080p":
		return "Bluray-1080p Remux"
	case "Remux-2160p":
		return "Bluray-2160p Remux"
	default:
		return name
	}
}

func qualityToResource(q domain.Quality) QualityResource {
	if q.Name == "" || q.Source == "" {
		if found, ok := domain.QualityByID(q.ID); ok {
			if q.Name == "" {
				q.Name = found.Name
			}
			if q.Source == "" {
				q.Source = found.Source
			}
			if q.Resolution == 0 {
				q.Resolution = found.Resolution
			}
			if q.Modifier == "" {
				q.Modifier = found.Modifier
			}
		} else if q.Name == "" {
			q.Name = domain.QualityUnknown.Name
		}
	}
	return QualityResource{
		ID:         q.ID,
		Name:       sonarrQualityName(q.Name),
		Source:     sonarrQualitySource(q),
		Resolution: q.Resolution,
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

func qualityModelFromResource(r QualityModelResource) domain.QualityModel {
	q, ok := domain.QualityByID(r.Quality.ID)
	if !ok {
		q = domain.Quality{
			ID:         r.Quality.ID,
			Name:       r.Quality.Name,
			Resolution: r.Quality.Resolution,
		}
	}
	return domain.NewQualityModel(q, domain.Revision{
		Version:  r.Revision.Version,
		Real:     r.Revision.Real,
		IsRepack: r.Revision.IsRepack,
	})
}

func mediaInfoToResource(mi *domain.MediaInfo, sceneName string) *MediaInfoResource {
	if mi == nil {
		return nil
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

	return &MediaInfoResource{
		ID:                    0,
		AudioBitrate:          0,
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
	}
}

func joinNonEmpty(items []string, sep string) string {
	var parts []string
	for _, s := range items {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, sep)
}

func ratingsToResource(r domain.Ratings) *RatingsResource {
	if r.IMDb != nil {
		return &RatingsResource{Votes: r.IMDb.Votes, Value: r.IMDb.Value}
	}
	if r.TMDB != nil {
		return &RatingsResource{Votes: r.TMDB.Votes, Value: r.TMDB.Value}
	}
	if r.Trakt != nil {
		return &RatingsResource{Votes: r.Trakt.Votes, Value: r.Trakt.Value}
	}
	return &RatingsResource{}
}

func imagesToResource(imgs []domain.Image) ([]MediaCoverResource, string) {
	out := make([]MediaCoverResource, 0, len(imgs))
	remotePoster := ""
	for _, img := range imgs {
		ct := string(img.CoverType)
		if ct == "" {
			ct = string(domain.ImageTypeUnknown)
		}
		out = append(out, MediaCoverResource{
			CoverType: ct,
			URL:       img.URL,
			RemoteURL: img.RemoteURL,
		})
		if img.CoverType == domain.ImageTypePoster && remotePoster == "" {
			remotePoster = img.RemoteURL
		}
	}
	return out, remotePoster
}

func episodeFileToResource(
	ef domain.EpisodeFile,
	matchedCFs []domain.CustomFormat,
	cfScore int,
	cutoffNotMet bool,
	episodeCount int,
) EpisodeFileResource {
	qm := qualityModelToResource(ef.Quality)
	cfResources := make([]CustomFormatResource, 0, len(matchedCFs))
	for _, cf := range matchedCFs {
		cfResources = append(cfResources, customFormatToResource(cf))
	}
	langs := ef.Languages
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}
	flags := int(ef.IndexerFlags)
	relType := "singleEpisode"
	if episodeCount > 1 {
		relType = "multiEpisode"
	}
	return EpisodeFileResource{
		ID:                  ef.ID,
		SeriesID:            ef.SeriesID,
		SeasonNumber:        ef.SeasonNumber,
		RelativePath:        ef.RelativePath,
		Path:                ef.Path,
		Size:                ef.Size,
		DateAdded:           formatTimeUTC(ef.DateAdded),
		SceneName:           ef.SceneName,
		ReleaseGroup:        ef.ReleaseGroup,
		Languages:           languagesToDTO(langs),
		Quality:             &qm,
		CustomFormats:       cfResources,
		CustomFormatScore:   cfScore,
		IndexerFlags:        &flags,
		ReleaseType:         relType,
		MediaInfo:           mediaInfoToResource(ef.MediaInfo, ef.SceneName),
		QualityCutoffNotMet: cutoffNotMet,
	}
}

func episodeToResource(
	ep domain.Episode,
	efRes *EpisodeFileResource,
	serRes *SeriesResource,
) EpisodeResource {
	var efID int64
	if ep.EpisodeFileID != nil {
		efID = *ep.EpisodeFileID
	}
	return EpisodeResource{
		ID:                         ep.ID,
		SeriesID:                   ep.SeriesID,
		TVDBID:                     ep.TVDBID,
		EpisodeFileID:              efID,
		SeasonNumber:               ep.SeasonNumber,
		EpisodeNumber:              ep.EpisodeNumber,
		Title:                      ep.Title,
		AirDate:                    ep.AirDate,
		AirDateUTC:                 formatTimePtrUTC(ep.AirDateUTC),
		Runtime:                    ep.Runtime,
		FinaleType:                 ep.FinaleType,
		Overview:                   ep.Overview,
		EpisodeFile:                efRes,
		HasFile:                    ep.HasFile(),
		Monitored:                  ep.Monitored,
		AbsoluteEpisodeNumber:      ep.AbsoluteEpisodeNumber,
		SceneAbsoluteEpisodeNumber: ep.SceneAbsoluteEpisodeNumber,
		SceneEpisodeNumber:         ep.SceneEpisodeNumber,
		SceneSeasonNumber:          ep.SceneSeasonNumber,
		UnverifiedSceneNumbering:   false,
		Series:                     serRes,
		Images:                     []MediaCoverResource{},
	}
}

type seasonStatsAccumulator struct {
	nextAiring          *time.Time
	monitoredNextAiring *time.Time
	prevAiring          *time.Time
	epCount             int
	totalEps            int
	seriesTotalEps      int
	epsWFile            int
	fileCount           int
	sizeOnDisk          int64
	releaseGroups       map[string]struct{}
}

type seriesStatsAccumulator struct {
	seasons          map[int]*seasonStatsAccumulator
	totalFileCount   int
	totalSizeOnDisk  int64
	allReleaseGroups map[string]struct{}
}

func (a *seriesStatsAccumulator) season(seasonNumber int) *seasonStatsAccumulator {
	if a.seasons == nil {
		a.seasons = make(map[int]*seasonStatsAccumulator)
	}
	sa, ok := a.seasons[seasonNumber]
	if !ok {
		sa = &seasonStatsAccumulator{}
		a.seasons[seasonNumber] = sa
	}
	return sa
}

func (a *seriesStatsAccumulator) addEpisode(seasonNumber int, monitored bool, airDateUTC *time.Time, hasFile bool, now time.Time) {
	sa := a.season(seasonNumber)
	if airDateUTC != nil && !airDateUTC.IsZero() {
		air := airDateUTC.UTC()
		if air.After(now) {
			if sa.nextAiring == nil || air.Before(*sa.nextAiring) {
				t := air
				sa.nextAiring = &t
			}
			if monitored && (sa.monitoredNextAiring == nil || air.Before(*sa.monitoredNextAiring)) {
				t := air
				sa.monitoredNextAiring = &t
			}
		} else if sa.prevAiring == nil || air.After(*sa.prevAiring) {
			t := air
			sa.prevAiring = &t
		}
	}

	sa.totalEps++
	aired := airDateUTC != nil && !airDateUTC.IsZero() && !airDateUTC.After(now)
	if (monitored && aired) || hasFile {
		sa.epCount++
		if hasFile {
			sa.epsWFile++
		}
	}
	if seasonNumber != 0 || monitored || hasFile {
		sa.seriesTotalEps++
	}
}

func (a *seriesStatsAccumulator) addFile(seasonNumber int, size int64, releaseGroup string) {
	sa := a.season(seasonNumber)
	sa.fileCount++
	sa.sizeOnDisk += size
	a.totalFileCount++
	a.totalSizeOnDisk += size
	if rg := strings.TrimSpace(releaseGroup); rg != "" {
		if a.allReleaseGroups == nil {
			a.allReleaseGroups = make(map[string]struct{})
		}
		a.allReleaseGroups[rg] = struct{}{}
		if sa.releaseGroups == nil {
			sa.releaseGroups = make(map[string]struct{})
		}
		sa.releaseGroups[rg] = struct{}{}
	}
}

func seriesToResource(
	ser domain.Series,
	profileName string,
	episodes []domain.Episode,
	files []domain.EpisodeFile,
	now time.Time,
) SeriesResource {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var acc *seriesStatsAccumulator
	if len(episodes) > 0 || len(files) > 0 {
		acc = &seriesStatsAccumulator{}
		for _, ep := range episodes {
			acc.addEpisode(ep.SeasonNumber, ep.Monitored, ep.AirDateUTC, ep.HasFile(), now)
		}
		for _, f := range files {
			acc.addFile(f.SeasonNumber, f.Size, f.ReleaseGroup)
		}
	}
	return seriesToResourceFromStats(ser, profileName, acc)
}

func seriesToResourceFromStats(
	ser domain.Series,
	profileName string,
	acc *seriesStatsAccumulator,
) SeriesResource {
	status := string(ser.Status)
	if !ser.Status.Valid() {
		status = string(domain.SeriesStatusContinuing)
	}
	serType := string(ser.SeriesType)
	if !ser.SeriesType.Valid() {
		serType = string(domain.SeriesTypeStandard)
	}

	altTitles := make([]AlternateTitleResource, 0, len(ser.AlternateTitles))
	for _, at := range ser.AlternateTitles {
		altTitles = append(altTitles, AlternateTitleResource{
			Title:             at.Title,
			SeasonNumber:      at.SeasonNumber,
			SceneSeasonNumber: at.SceneSeasonNumber,
		})
	}

	images, remotePoster := imagesToResource(ser.Images)

	genres := make([]string, len(ser.Genres))
	copy(genres, ser.Genres)
	tags := make([]int64, len(ser.Tags))
	copy(tags, ser.Tags)

	origLang := ser.OriginalLanguage
	if origLang.ID == 0 && origLang.Name == "" {
		origLang = domain.LanguageEnglish
	}
	langDTO := languageToDTO(origLang)

	folderName := ""
	if strings.TrimSpace(ser.Path) != "" {
		folderName = filepath.Base(ser.Path)
	}
	titleSlug := ser.TitleSlug
	if titleSlug == "" && ser.TVDBID > 0 {
		titleSlug = strconv.Itoa(ser.TVDBID)
	}

	seasonsRes, statsRes, nextAiring, prevAiring, lastAired := computeSeriesAndSeasonStats(ser.Seasons, acc)

	return SeriesResource{
		ID:                 ser.ID,
		Title:              ser.Title,
		AlternateTitles:    altTitles,
		SortTitle:          ser.SortTitle,
		Status:             status,
		Ended:              ser.Status == domain.SeriesStatusEnded,
		ProfileName:        profileName,
		Overview:           ser.Overview,
		NextAiring:         nextAiring,
		PreviousAiring:     prevAiring,
		Network:            ser.Network,
		AirTime:            ser.AirTime,
		Images:             images,
		Language:           langDTO,
		OriginalLanguage:   langDTO,
		RemotePoster:       remotePoster,
		Seasons:            seasonsRes,
		Year:               ser.Year,
		Path:               ser.Path,
		QualityProfileID:   ser.QualityProfileID,
		SeasonFolder:       ser.SeasonFolder,
		Monitored:          ser.Monitored,
		MonitorNewItems:    "all",
		UseSceneNumbering:  ser.UseSceneNumbering,
		Runtime:            ser.Runtime,
		TVDBID:             ser.TVDBID,
		TVMazeID:           ser.TVMazeID,
		TMDBID:             ser.TMDBID,
		FirstAired:         formatTimePtrUTC(ser.FirstAired),
		LastAired:          lastAired,
		SeriesType:         serType,
		CleanTitle:         ser.CleanTitle,
		OriginalTitle:      ser.OriginalTitle,
		CleanOriginalTitle: ser.CleanTitle,
		IMDbID:             ser.IMDbID,
		TitleSlug:          titleSlug,
		RootFolderPath:     ser.RootFolderPath,
		Folder:             folderName,
		Certification:      ser.Certification,
		Genres:             genres,
		Tags:               tags,
		Added:              formatTimeUTC(ser.AddedAt),
		Ratings:            ratingsToResource(ser.Ratings),
		Statistics:         statsRes,
		LanguageProfileID:  1,
	}
}

func sortedReleaseGroups(set map[string]struct{}) []string {
	if len(set) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(set))
	for g := range set {
		out = append(out, g)
	}
	slices.Sort(out)
	return out
}

func computeSeriesAndSeasonStats(
	seasons []domain.Season,
	acc *seriesStatsAccumulator,
) (
	[]SeasonResource,
	*SeriesStatisticsResource,
	*string,
	*string,
	*string,
) {
	var (
		seriesNextAiring *time.Time
		seriesPrevAiring *time.Time
		seriesLastAired  *time.Time
		seriesEpCount    int
		seriesTotalEps   int
		seriesEpsWFile   int
		seasonCount      int
	)

	seasonRes := make([]SeasonResource, 0, len(seasons))
	for _, sec := range seasons {
		if sec.SeasonNumber > 0 {
			seasonCount++
		}
		var sa *seasonStatsAccumulator
		if acc != nil {
			sa = acc.seasons[sec.SeasonNumber]
		}

		var (
			secNext      *time.Time
			secPrev      *time.Time
			secFileCount int
			secEpCount   int
			secTotalEps  int
			secEpsWFile  int
			secSize      int64
			secGroups    = []string{}
			secPct       float64
		)
		if sa != nil {
			secNext = sa.nextAiring
			secPrev = sa.prevAiring
			secFileCount = sa.fileCount
			secEpCount = sa.epCount
			secTotalEps = sa.totalEps
			secEpsWFile = sa.epsWFile
			secSize = sa.sizeOnDisk
			secGroups = sortedReleaseGroups(sa.releaseGroups)

			if sa.monitoredNextAiring != nil && (seriesNextAiring == nil || sa.monitoredNextAiring.Before(*seriesNextAiring)) {
				t := *sa.monitoredNextAiring
				seriesNextAiring = &t
			}
			if sa.prevAiring != nil {
				if seriesPrevAiring == nil || sa.prevAiring.After(*seriesPrevAiring) {
					t := *sa.prevAiring
					seriesPrevAiring = &t
				}
				if seriesLastAired == nil || sa.prevAiring.After(*seriesLastAired) {
					t := *sa.prevAiring
					seriesLastAired = &t
				}
			}

			seriesTotalEps += sa.seriesTotalEps
			seriesEpCount += sa.epCount
			seriesEpsWFile += sa.epsWFile
		}

		if secEpCount > 0 {
			secPct = min(100.0, float64(secEpsWFile)/float64(secEpCount)*100.0)
		}

		seasonRes = append(seasonRes, SeasonResource{
			SeasonNumber: sec.SeasonNumber,
			Monitored:    sec.Monitored,
			Statistics: &SeasonStatisticsResource{
				NextAiring:        formatTimePtrUTC(secNext),
				PreviousAiring:    formatTimePtrUTC(secPrev),
				EpisodeFileCount:  secFileCount,
				EpisodeCount:      secEpCount,
				TotalEpisodeCount: secTotalEps,
				SizeOnDisk:        secSize,
				ReleaseGroups:     secGroups,
				PercentOfEpisodes: secPct,
			},
			Images: []MediaCoverResource{},
		})
	}

	seriesPct := 0.0
	if seriesEpCount > 0 {
		seriesPct = min(100.0, float64(seriesEpsWFile)/float64(seriesEpCount)*100.0)
	}

	var (
		totalFileCount  int
		totalSizeOnDisk int64
		allGroups       = []string{}
	)
	if acc != nil {
		totalFileCount = acc.totalFileCount
		totalSizeOnDisk = acc.totalSizeOnDisk
		allGroups = sortedReleaseGroups(acc.allReleaseGroups)
	}

	stats := &SeriesStatisticsResource{
		SeasonCount:       seasonCount,
		EpisodeFileCount:  totalFileCount,
		EpisodeCount:      seriesEpCount,
		TotalEpisodeCount: seriesTotalEps,
		SizeOnDisk:        totalSizeOnDisk,
		ReleaseGroups:     allGroups,
		PercentOfEpisodes: seriesPct,
	}

	return seasonRes, stats, formatTimePtrUTC(seriesNextAiring), formatTimePtrUTC(seriesPrevAiring), formatTimePtrUTC(seriesLastAired)
}
