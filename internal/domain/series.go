package domain

import "time"

// SeriesType classifies how a TV series orders and names episodes.
type SeriesType string

const (
	SeriesTypeStandard SeriesType = "standard"
	SeriesTypeDaily    SeriesType = "daily"
	SeriesTypeAnime    SeriesType = "anime"
)

// Valid reports whether t is a recognized SeriesType.
func (t SeriesType) Valid() bool {
	switch t {
	case SeriesTypeStandard, SeriesTypeDaily, SeriesTypeAnime:
		return true
	default:
		return false
	}
}

// SeriesStatus represents the broadcast lifecycle state of a TV series.
type SeriesStatus string

const (
	SeriesStatusContinuing SeriesStatus = "continuing"
	SeriesStatusEnded      SeriesStatus = "ended"
	SeriesStatusUpcoming   SeriesStatus = "upcoming"
	SeriesStatusDeleted    SeriesStatus = "deleted"
)

// Valid reports whether s is a recognized SeriesStatus.
func (s SeriesStatus) Valid() bool {
	switch s {
	case SeriesStatusContinuing, SeriesStatusEnded, SeriesStatusUpcoming, SeriesStatusDeleted:
		return true
	default:
		return false
	}
}

// MediaType distinguishes movie vs TV series resources such as root folders.
type MediaType string

const (
	MediaTypeMovie  MediaType = "movie"
	MediaTypeSeries MediaType = "series"
)

// Valid reports whether m is a recognized MediaType.
func (m MediaType) Valid() bool {
	switch m {
	case MediaTypeMovie, MediaTypeSeries:
		return true
	default:
		return false
	}
}

// SeriesAltTitle represents an alternative or scene title for a series or season.
type SeriesAltTitle struct {
	ID                int64  `json:"id"`
	SeriesID          int64  `json:"seriesId"`
	Title             string `json:"title"`
	CleanTitle        string `json:"cleanTitle"`
	SeasonNumber      *int   `json:"seasonNumber,omitempty"`
	SceneSeasonNumber *int   `json:"sceneSeasonNumber,omitempty"`
}

// Season represents monitoring state for a single season of a TV series.
type Season struct {
	ID           int64 `json:"id"`
	SeriesID     int64 `json:"seriesId"`
	SeasonNumber int   `json:"seasonNumber"`
	Monitored    bool  `json:"monitored"`
}

// Series represents a TV series tracked in the library.
type Series struct {
	ID                int64            `json:"id"`
	TVDBID            int              `json:"tvdbId"`
	TMDBID            int              `json:"tmdbId,omitempty"`
	IMDbID            string           `json:"imdbId,omitempty"`
	TVMazeID          int              `json:"tvMazeId,omitempty"`
	Title             string           `json:"title"`
	OriginalTitle     string           `json:"originalTitle,omitempty"`
	SortTitle         string           `json:"sortTitle,omitempty"`
	CleanTitle        string           `json:"cleanTitle,omitempty"`
	TitleSlug         string           `json:"titleSlug,omitempty"`
	Year              int              `json:"year"`
	Overview          string           `json:"overview,omitempty"`
	Runtime           int              `json:"runtime"`
	Network           string           `json:"network,omitempty"`
	AirTime           string           `json:"airTime,omitempty"`
	Certification     string           `json:"certification,omitempty"`
	Status            SeriesStatus     `json:"status"`
	SeriesType        SeriesType       `json:"seriesType"`
	Monitored         bool             `json:"monitored"`
	SeasonFolder      bool             `json:"seasonFolder"`
	UseSceneNumbering bool             `json:"useSceneNumbering"`
	Path              string           `json:"path"`
	RootFolderPath    string           `json:"rootFolderPath"`
	QualityProfileID  int64            `json:"qualityProfileId"`
	OriginalLanguage  Language         `json:"originalLanguage"`
	Genres            []string         `json:"genres,omitempty"`
	Tags              []int64          `json:"tags,omitempty"`
	Ratings           Ratings          `json:"ratings"`
	Images            []Image          `json:"images,omitempty"`
	FirstAired        *time.Time       `json:"firstAired,omitempty"`
	AddedAt           time.Time        `json:"addedAt"`
	LastInfoSync      *time.Time       `json:"lastInfoSync,omitempty"`
	Seasons           []Season         `json:"seasons,omitempty"`
	AlternateTitles   []SeriesAltTitle `json:"alternateTitles,omitempty"`
}

// Episode represents a single episode belonging to a TV series.
type Episode struct {
	ID                         int64      `json:"id"`
	SeriesID                   int64      `json:"seriesId"`
	TVDBID                     int        `json:"tvdbId"`
	SeasonNumber               int        `json:"seasonNumber"`
	EpisodeNumber              int        `json:"episodeNumber"`
	AbsoluteEpisodeNumber      *int       `json:"absoluteEpisodeNumber,omitempty"`
	SceneSeasonNumber          *int       `json:"sceneSeasonNumber,omitempty"`
	SceneEpisodeNumber         *int       `json:"sceneEpisodeNumber,omitempty"`
	SceneAbsoluteEpisodeNumber *int       `json:"sceneAbsoluteEpisodeNumber,omitempty"`
	Title                      string     `json:"title"`
	Overview                   string     `json:"overview,omitempty"`
	AirDate                    string     `json:"airDate,omitempty"`
	AirDateUTC                 *time.Time `json:"airDateUtc,omitempty"`
	Runtime                    int        `json:"runtime"`
	Monitored                  bool       `json:"monitored"`
	EpisodeFileID              *int64     `json:"episodeFileId,omitempty"`
	FinaleType                 string     `json:"finaleType,omitempty"`
	Grabbed                    bool       `json:"grabbed"`
}

// HasFile reports whether the episode currently links to an EpisodeFile.
func (e Episode) HasFile() bool {
	return e.EpisodeFileID != nil && *e.EpisodeFileID > 0
}

// EpisodeFile represents an imported video file on disk belonging to one or more episodes of a series.
type EpisodeFile struct {
	ID               int64        `json:"id"`
	SeriesID         int64        `json:"seriesId"`
	SeasonNumber     int          `json:"seasonNumber"`
	RelativePath     string       `json:"relativePath"`
	Path             string       `json:"path,omitempty"`
	Size             int64        `json:"size"`
	DateAdded        time.Time    `json:"dateAdded"`
	OriginalFilePath string       `json:"originalFilePath,omitempty"`
	SceneName        string       `json:"sceneName,omitempty"`
	ReleaseGroup     string       `json:"releaseGroup,omitempty"`
	Quality          QualityModel `json:"quality"`
	Languages        []Language   `json:"languages"`
	IndexerFlags     IndexerFlag  `json:"indexerFlags"`
	MediaInfo        *MediaInfo   `json:"mediaInfo,omitempty"`
}

// ParsedEpisodeInfo holds structured metadata extracted from a TV release title or filename.
type ParsedEpisodeInfo struct {
	SeriesTitle                   string       `json:"seriesTitle"`
	SeriesTitleClean              string       `json:"seriesTitleClean"`
	ReleaseTitle                  string       `json:"releaseTitle"`
	SimpleReleaseTitle            string       `json:"simpleReleaseTitle"`
	SeasonNumber                  int          `json:"seasonNumber"`
	EpisodeNumbers                []int        `json:"episodeNumbers,omitempty"`
	AbsoluteEpisodeNumbers        []int        `json:"absoluteEpisodeNumbers,omitempty"`
	SpecialAbsoluteEpisodeNumbers []float64    `json:"specialAbsoluteEpisodeNumbers,omitempty"`
	AirDate                       string       `json:"airDate,omitempty"`
	FullSeason                    bool         `json:"fullSeason"`
	IsPartialSeason               bool         `json:"isPartialSeason"`
	IsMultiSeason                 bool         `json:"isMultiSeason"`
	IsSeasonExtra                 bool         `json:"isSeasonExtra"`
	IsSplitEpisode                bool         `json:"isSplitEpisode"`
	IsMiniSeries                  bool         `json:"isMiniSeries"`
	Special                       bool         `json:"special"`
	IsDaily                       bool         `json:"isDaily"`
	IsAbsoluteNumbering           bool         `json:"isAbsoluteNumbering"`
	IsPossibleSpecialEpisode      bool         `json:"isPossibleSpecialEpisode"`
	SeasonPart                    int          `json:"seasonPart"`
	Quality                       QualityModel `json:"quality"`
	Languages                     []Language   `json:"languages"`
	ReleaseGroup                  string       `json:"releaseGroup,omitempty"`
	ReleaseHash                   string       `json:"releaseHash,omitempty"`
	ReleaseTokens                 string       `json:"releaseTokens,omitempty"`
	DailyPart                     *int         `json:"dailyPart,omitempty"`
}

// MultiEpisodeStyle controls how multi-episode files are formatted during renaming.
type MultiEpisodeStyle string

const (
	MultiEpisodeStyleExtend        MultiEpisodeStyle = "extend"
	MultiEpisodeStyleDuplicate     MultiEpisodeStyle = "duplicate"
	MultiEpisodeStyleRepeat        MultiEpisodeStyle = "repeat"
	MultiEpisodeStyleScene         MultiEpisodeStyle = "scene"
	MultiEpisodeStyleRange         MultiEpisodeStyle = "range"
	MultiEpisodeStylePrefixedRange MultiEpisodeStyle = "prefixedRange"
)

// Valid reports whether s is a recognized MultiEpisodeStyle.
func (s MultiEpisodeStyle) Valid() bool {
	switch s {
	case MultiEpisodeStyleExtend,
		MultiEpisodeStyleDuplicate,
		MultiEpisodeStyleRepeat,
		MultiEpisodeStyleScene,
		MultiEpisodeStyleRange,
		MultiEpisodeStylePrefixedRange:
		return true
	default:
		return false
	}
}

// ColonReplacementStyle controls how colons are sanitized in TV file and folder names.
type ColonReplacementStyle string

const (
	ColonReplacementStyleDelete         ColonReplacementStyle = "delete"
	ColonReplacementStyleDash           ColonReplacementStyle = "dash"
	ColonReplacementStyleSpaceDash      ColonReplacementStyle = "spaceDash"
	ColonReplacementStyleSpaceDashSpace ColonReplacementStyle = "spaceDashSpace"
	ColonReplacementStyleSmart          ColonReplacementStyle = "smart"
	ColonReplacementStyleCustom         ColonReplacementStyle = "custom"
)

// Valid reports whether c is a recognized ColonReplacementStyle.
func (c ColonReplacementStyle) Valid() bool {
	switch c {
	case ColonReplacementStyleDelete,
		ColonReplacementStyleDash,
		ColonReplacementStyleSpaceDash,
		ColonReplacementStyleSpaceDashSpace,
		ColonReplacementStyleSmart,
		ColonReplacementStyleCustom:
		return true
	default:
		return false
	}
}

// TVNamingConfig mirrors Sonarr's NamingConfig settings for series, seasons, and episode files.
type TVNamingConfig struct {
	RenameEpisodes               bool                  `json:"renameEpisodes"`
	ReplaceIllegalCharacters     bool                  `json:"replaceIllegalCharacters"`
	ColonReplacementFormat       ColonReplacementStyle `json:"colonReplacementFormat"`
	CustomColonReplacementFormat string                `json:"customColonReplacementFormat,omitempty"`
	MultiEpisodeStyle            MultiEpisodeStyle     `json:"multiEpisodeStyle"`
	StandardEpisodeFormat        string                `json:"standardEpisodeFormat"`
	DailyEpisodeFormat           string                `json:"dailyEpisodeFormat"`
	AnimeEpisodeFormat           string                `json:"animeEpisodeFormat"`
	SeriesFolderFormat           string                `json:"seriesFolderFormat"`
	SeasonFolderFormat           string                `json:"seasonFolderFormat"`
	SpecialsFolderFormat         string                `json:"specialsFolderFormat"`
}

// DefaultTVNamingConfig returns Sonarr's default TVNamingConfig values.
func DefaultTVNamingConfig() TVNamingConfig {
	return TVNamingConfig{
		RenameEpisodes:           false,
		ReplaceIllegalCharacters: true,
		ColonReplacementFormat:   ColonReplacementStyleSmart,
		MultiEpisodeStyle:        MultiEpisodeStyleExtend,
		StandardEpisodeFormat:    "{Series Title} - S{season:00}E{episode:00} - {Episode Title} {Quality Full}",
		DailyEpisodeFormat:       "{Series Title} - {Air-Date} - {Episode Title} {Quality Full}",
		AnimeEpisodeFormat:       "{Series Title} - S{season:00}E{episode:00} - {Episode Title} {Quality Full}",
		SeriesFolderFormat:       "{Series Title}",
		SeasonFolderFormat:       "Season {season}",
		SpecialsFolderFormat:     "Specials",
	}
}

// SeriesImportExclusion prevents an import list from re-adding an excluded TVDB series.
type SeriesImportExclusion struct {
	ID     int64  `json:"id"`
	TVDBID int    `json:"tvdbId"`
	Title  string `json:"title"`
}
