package domain

import "time"

// MovieStatus represents the release lifecycle state of a movie.
type MovieStatus string

const (
	MovieStatusTBA       MovieStatus = "tba"
	MovieStatusAnnounced MovieStatus = "announced"
	MovieStatusInCinemas MovieStatus = "inCinemas"
	MovieStatusReleased  MovieStatus = "released"
	MovieStatusDeleted   MovieStatus = "deleted"
)

// Valid reports whether s is a recognized MovieStatus.
func (s MovieStatus) Valid() bool {
	switch s {
	case MovieStatusTBA, MovieStatusAnnounced, MovieStatusInCinemas, MovieStatusReleased, MovieStatusDeleted:
		return true
	default:
		return false
	}
}

// ImageType identifies the role of a media cover image.
type ImageType string

const (
	ImageTypeUnknown    ImageType = "unknown"
	ImageTypePoster     ImageType = "poster"
	ImageTypeBanner     ImageType = "banner"
	ImageTypeFanart     ImageType = "fanart"
	ImageTypeScreenshot ImageType = "screenshot"
	ImageTypeHeadshot   ImageType = "headshot"
	ImageTypeClearlogo  ImageType = "clearlogo"
)

// Image holds cover art URLs for a movie or collection.
type Image struct {
	CoverType ImageType `json:"coverType"`
	URL       string    `json:"url"`
	RemoteURL string    `json:"remoteUrl"`
}

// RatingType distinguishes user vs critic ratings.
type RatingType string

const (
	RatingTypeUser   RatingType = "user"
	RatingTypeCritic RatingType = "critic"
)

// Rating represents a single source rating.
type Rating struct {
	Votes int        `json:"votes"`
	Value float64    `json:"value"`
	Type  RatingType `json:"type"`
}

// Ratings aggregates ratings across supported metadata sources.
type Ratings struct {
	IMDb           *Rating `json:"imdb,omitempty"`
	TMDB           *Rating `json:"tmdb,omitempty"`
	Metacritic     *Rating `json:"metacritic,omitempty"`
	RottenTomatoes *Rating `json:"rottenTomatoes,omitempty"`
	Trakt          *Rating `json:"trakt,omitempty"`
}

// Collection represents a TMDB movie collection.
type Collection struct {
	TMDBID              int         `json:"tmdbId"`
	Title               string      `json:"title"`
	CleanTitle          string      `json:"cleanTitle,omitempty"`
	SortTitle           string      `json:"sortTitle,omitempty"`
	Overview            string      `json:"overview,omitempty"`
	Monitored           bool        `json:"monitored"`
	QualityProfileID    int64       `json:"qualityProfileId,omitempty"`
	RootFolderPath      string      `json:"rootFolderPath,omitempty"`
	SearchOnAdd         bool        `json:"searchOnAdd,omitempty"`
	MinimumAvailability MovieStatus `json:"minimumAvailability,omitempty"`
	Images              []Image     `json:"images,omitempty"`
	Movies              []Movie     `json:"movies,omitempty"`
}

// AltTitleSource identifies where an alternative movie title originated.
type AltTitleSource string

const (
	AltTitleSourceTMDB     AltTitleSource = "tmdb"
	AltTitleSourceMappings AltTitleSource = "mappings"
	AltTitleSourceUser     AltTitleSource = "user"
	AltTitleSourceIndexer  AltTitleSource = "indexer"
)

// MovieAltTitle represents an alternative or localized title for matching releases.
type MovieAltTitle struct {
	ID         int64          `json:"id"`
	MovieID    int64          `json:"movieId"`
	SourceType AltTitleSource `json:"sourceType"`
	Title      string         `json:"title"`
	CleanTitle string         `json:"cleanTitle"`
}

// Movie represents a movie tracked in the library.
type Movie struct {
	ID                  int64           `json:"id"`
	TMDBID              int             `json:"tmdbId"`
	IMDbID              string          `json:"imdbId,omitempty"`
	Title               string          `json:"title"`
	OriginalTitle       string          `json:"originalTitle,omitempty"`
	SortTitle           string          `json:"sortTitle,omitempty"`
	CleanTitle          string          `json:"cleanTitle,omitempty"`
	Year                int             `json:"year"`
	SecondaryYear       *int            `json:"secondaryYear,omitempty"`
	Overview            string          `json:"overview,omitempty"`
	Runtime             int             `json:"runtime"`
	Status              MovieStatus     `json:"status"`
	MinimumAvailability MovieStatus     `json:"minimumAvailability"`
	Monitored           bool            `json:"monitored"`
	Path                string          `json:"path"`
	RootFolderPath      string          `json:"rootFolderPath"`
	QualityProfileID    int64           `json:"qualityProfileId"`
	MovieFileID         *int64          `json:"movieFileId,omitempty"`
	Collection          *Collection     `json:"collection,omitempty"`
	OriginalLanguage    Language        `json:"originalLanguage"`
	Genres              []string        `json:"genres,omitempty"`
	Certification       string          `json:"certification,omitempty"`
	Studio              string          `json:"studio,omitempty"`
	Website             string          `json:"website,omitempty"`
	YouTubeTrailerID    string          `json:"youTubeTrailerId,omitempty"`
	Popularity          float64         `json:"popularity,omitempty"`
	Ratings             Ratings         `json:"ratings"`
	Images              []Image         `json:"images,omitempty"`
	AlternateTitles     []MovieAltTitle `json:"alternateTitles,omitempty"`
	Tags                []int64         `json:"tags,omitempty"`
	InCinemas           *time.Time      `json:"inCinemas,omitempty"`
	PhysicalRelease     *time.Time      `json:"physicalRelease,omitempty"`
	DigitalRelease      *time.Time      `json:"digitalRelease,omitempty"`
	AddedAt             time.Time       `json:"addedAt"`
	LastInfoSync        *time.Time      `json:"lastInfoSync,omitempty"`
	LastSearchTime      *time.Time      `json:"lastSearchTime,omitempty"`
}

// HasFile reports whether the movie currently links to a MovieFile.
func (m Movie) HasFile() bool {
	return m.MovieFileID != nil && *m.MovieFileID > 0
}

// HDRFormat identifies the dynamic range format detected in a video stream.
type HDRFormat string

const (
	HDRFormatNone               HDRFormat = "none"
	HDRFormatPQ10               HDRFormat = "pq10"
	HDRFormatHDR10              HDRFormat = "hdr10"
	HDRFormatHDR10Plus          HDRFormat = "hdr10_plus"
	HDRFormatHLG10              HDRFormat = "hlg10"
	HDRFormatDolbyVision        HDRFormat = "dolby_vision"
	HDRFormatDolbyVisionHDR10   HDRFormat = "dolby_vision_hdr10"
	HDRFormatDolbyVisionSDR     HDRFormat = "dolby_vision_sdr"
	HDRFormatDolbyVisionHLG     HDRFormat = "dolby_vision_hlg"
	HDRFormatDolbyVisionHDR10Pl HDRFormat = "dolby_vision_hdr10_plus"
)

// AudioStream holds probed metadata for a single audio track.
type AudioStream struct {
	Language         string `json:"language,omitempty"`
	Format           string `json:"format,omitempty"`
	CodecID          string `json:"codecId,omitempty"`
	Profile          string `json:"profile,omitempty"`
	Bitrate          int64  `json:"bitrate,omitempty"`
	Channels         int    `json:"channels,omitempty"`
	ChannelPositions string `json:"channelPositions,omitempty"`
	Title            string `json:"title,omitempty"`
	IsAtmos          bool   `json:"isAtmos,omitempty"`
	IsCommentary     bool   `json:"isCommentary,omitempty"`
}

// SubtitleStream holds probed metadata for a single subtitle track.
type SubtitleStream struct {
	Language        string `json:"language,omitempty"`
	Format          string `json:"format,omitempty"`
	Title           string `json:"title,omitempty"`
	Forced          bool   `json:"forced,omitempty"`
	HearingImpaired bool   `json:"hearingImpaired,omitempty"`
}

// MediaInfo stores probed video, audio, and subtitle technical details.
type MediaInfo struct {
	SchemaRevision               int              `json:"schemaRevision"`
	ContainerFormat              string           `json:"containerFormat,omitempty"`
	VideoFormat                  string           `json:"videoFormat,omitempty"`
	VideoCodecID                 string           `json:"videoCodecId,omitempty"`
	VideoProfile                 string           `json:"videoProfile,omitempty"`
	VideoBitrate                 int64            `json:"videoBitrate,omitempty"`
	VideoBitDepth                int              `json:"videoBitDepth,omitempty"`
	VideoMultiViewCount          int              `json:"videoMultiViewCount,omitempty"`
	VideoColourPrimaries         string           `json:"videoColourPrimaries,omitempty"`
	VideoTransferCharacteristics string           `json:"videoTransferCharacteristics,omitempty"`
	VideoHDRFormat               HDRFormat        `json:"videoHdrFormat"`
	Height                       int              `json:"height,omitempty"`
	Width                        int              `json:"width,omitempty"`
	Resolution                   string           `json:"resolution,omitempty"`
	RuntimeSeconds               int              `json:"runtimeSeconds,omitempty"`
	VideoFPS                     float64          `json:"videoFps,omitempty"`
	ScanType                     string           `json:"scanType,omitempty"`
	AudioCodec                   string           `json:"audioCodec,omitempty"`
	AudioChannels                int              `json:"audioChannels,omitempty"`
	AudioAtmos                   bool             `json:"audioAtmos,omitempty"`
	AudioLanguages               []string         `json:"audioLanguages,omitempty"`
	Subtitles                    []string         `json:"subtitles,omitempty"`
	AudioStreams                 []AudioStream    `json:"audioStreams,omitempty"`
	SubtitleStreams              []SubtitleStream `json:"subtitleStreams,omitempty"`
}

// MovieFile represents an imported video file on disk belonging to a movie.
type MovieFile struct {
	ID               int64        `json:"id"`
	MovieID          int64        `json:"movieId"`
	RelativePath     string       `json:"relativePath"`
	Path             string       `json:"path,omitempty"`
	Size             int64        `json:"size"`
	DateAdded        time.Time    `json:"dateAdded"`
	OriginalFilePath string       `json:"originalFilePath,omitempty"`
	SceneName        string       `json:"sceneName,omitempty"`
	ReleaseGroup     string       `json:"releaseGroup,omitempty"`
	Edition          string       `json:"edition,omitempty"`
	Quality          QualityModel `json:"quality"`
	Languages        []Language   `json:"languages"`
	IndexerFlags     IndexerFlag  `json:"indexerFlags"`
	MediaInfo        *MediaInfo   `json:"mediaInfo,omitempty"`
}

// RootFolder represents a managed library root directory.
type RootFolder struct {
	ID         int64  `json:"id"`
	Path       string `json:"path"`
	Accessible bool   `json:"accessible"`
	FreeSpace  *int64 `json:"freeSpace,omitempty"`
	TotalSpace *int64 `json:"totalSpace,omitempty"`
}

// Tag is a user label attachable to media items and providers.
type Tag struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
}

// ImportExclusion prevents an import list from re-adding an excluded TMDB movie.
type ImportExclusion struct {
	ID         int64  `json:"id"`
	TMDBID     int    `json:"tmdbId"`
	MovieTitle string `json:"movieTitle"`
	MovieYear  int    `json:"movieYear"`
}

// RemotePathMapping translates a download client's reported path to a local filesystem path.
type RemotePathMapping struct {
	ID         int64  `json:"id"`
	Host       string `json:"host"`
	RemotePath string `json:"remotePath"`
	LocalPath  string `json:"localPath"`
}
