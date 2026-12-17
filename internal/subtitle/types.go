package subtitle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// ProviderKind identifies a supported subtitle provider.
type ProviderKind string

const (
	ProviderKindOpenSubtitles ProviderKind = "opensubtitlescom"
	ProviderKindGestdown      ProviderKind = "gestdown"
	ProviderKindTVSubtitles   ProviderKind = "tvsubtitles"
)

// Valid reports whether k is a supported subtitle provider kind.
func (k ProviderKind) Valid() bool {
	switch k {
	case ProviderKindOpenSubtitles, ProviderKindGestdown, ProviderKindTVSubtitles:
		return true
	default:
		return false
	}
}

// Sentinel errors returned by subtitle providers and service operations.
var (
	ErrProviderNotConfigured = errors.New("subtitle provider is not configured")
	ErrUnauthorized          = errors.New("subtitle provider authentication failed")
	ErrRateLimited           = errors.New("subtitle provider rate limited")
	ErrDownloadLimitReached  = errors.New("subtitle provider daily download limit reached")
	ErrNotFound              = errors.New("subtitle resource not found")
	ErrNoMediaFile           = errors.New("media item has no imported video file on disk")
	ErrStaleMediaFile        = errors.New("media file changed while subtitle download was in progress")
	ErrInvalidSubtitlePath   = errors.New("subtitle path is invalid or outside video directory")
	ErrInvalidDownloadURL    = errors.New("subtitle download URL is invalid or outside configured provider origin")
)

// LanguageItem defines a single desired language entry inside a subtitle profile.
type LanguageItem struct {
	Code2  string `json:"code2"`
	Name   string `json:"name,omitempty"`
	Forced bool   `json:"forced"`
	HI     bool   `json:"hi"`
}

// Profile is a Bazarr-style subtitle language profile assignable to movies and series.
type Profile struct {
	ID             int64          `json:"id"`
	Name           string         `json:"name"`
	Items          []LanguageItem `json:"items"`
	CutoffCode2    string         `json:"cutoffCode2"`
	MustContain    []string       `json:"mustContain"`
	MustNotContain []string       `json:"mustNotContain"`
}

// Settings holds global subtitle automation and post-processing preferences stored under setting key "subtitles".
type Settings struct {
	AutoSearchOnImport     bool  `json:"autoSearchOnImport"`
	DefaultMovieProfileID  int64 `json:"defaultMovieProfileId"`
	DefaultSeriesProfileID int64 `json:"defaultSeriesProfileId"`
	MinScoreMovie          int   `json:"minScoreMovie"`
	MinScoreEpisode        int   `json:"minScoreEpisode"`
	UTF8Encode             bool  `json:"utf8Encode"`
	StripHearingImpaired   bool  `json:"stripHearingImpaired"`
	UseEmbeddedSubtitles   bool  `json:"useEmbeddedSubtitles"`
	IgnoreEmbeddedForced   bool  `json:"ignoreEmbeddedForced"`
	SingleLanguageNoSuffix bool  `json:"singleLanguageNoSuffix"`
}

// DefaultSettings returns sensible default subtitle preferences.
func DefaultSettings() Settings {
	return Settings{
		AutoSearchOnImport:     true,
		DefaultMovieProfileID:  0,
		DefaultSeriesProfileID: 0,
		MinScoreMovie:          50,
		MinScoreEpisode:        50,
		UTF8Encode:             true,
		StripHearingImpaired:   false,
		UseEmbeddedSubtitles:   true,
		IgnoreEmbeddedForced:   false,
		SingleLanguageNoSuffix: false,
	}
}

// OpenSubtitlesSettings holds typed settings for OpenSubtitles.com REST API v1.
type OpenSubtitlesSettings struct {
	BaseURL                  string `json:"baseUrl,omitempty"`
	APIKey                   string `json:"apiKey,omitempty"`
	Username                 string `json:"username,omitempty"`
	Password                 string `json:"password,omitempty"`
	UseHash                  bool   `json:"useHash"`
	IncludeAITranslated      bool   `json:"includeAiTranslated"`
	IncludeMachineTranslated bool   `json:"includeMachineTranslated"`
}

// GestdownSettings holds typed settings for Gestdown (Addic7ed proxy).
type GestdownSettings struct {
	BaseURL string `json:"baseUrl,omitempty"`
}

// TVSubtitlesSettings holds typed settings for TVSubtitles.net.
type TVSubtitlesSettings struct {
	BaseURL string `json:"baseUrl,omitempty"`
}

// ProviderConfig represents a persisted subtitle provider row.
type ProviderConfig struct {
	ID             int64           `json:"id"`
	Kind           ProviderKind    `json:"kind"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	SupportsMovies bool            `json:"supportsMovies"`
	SupportsSeries bool            `json:"supportsSeries"`
	Enabled        bool            `json:"enabled"`
	Priority       int             `json:"priority"`
	Settings       json.RawMessage `json:"settings"`
}

// SearchTarget captures all metadata for a movie or episode video file being searched for subtitles.
type SearchTarget struct {
	MediaType     domain.MediaType
	MovieID       int64
	MovieFileID   int64
	SeriesID      int64
	EpisodeID     int64
	// EpisodeFileID is the episode's file row: an upgrade links the episode
	// to another, a rename keeps it.
	EpisodeFileID int64
	Title         string
	SeriesTitle   string
	Year          int
	SeasonNumber  int
	EpisodeNumber int
	IMDbID        string
	TMDBID        int
	TVDBID        int
	VideoPath     string
	SceneName     string
	ReleaseGroup  string
	Resolution    string
	Source        string
	VideoCodec    string
	AudioCodec    string
	FileSize      int64
	FileHash      string
}

// Candidate represents a single subtitle match returned by a provider.
type Candidate struct {
	ID              string   `json:"id"`
	Provider        string   `json:"provider"`
	Language        string   `json:"language"`
	LanguageName    string   `json:"languageName"`
	Forced          bool     `json:"forced"`
	HI              bool     `json:"hi"`
	ReleaseInfo     string   `json:"releaseInfo"`
	Uploader        string   `json:"uploader,omitempty"`
	PageURL         string   `json:"pageUrl,omitempty"`
	DownloadURL     string   `json:"downloadUrl,omitempty"`
	FileID          int64    `json:"fileId,omitempty"`
	HashMatched     bool     `json:"hashMatched"`
	Score           int      `json:"score"`
	Matches         []string `json:"matches"`
	HearingImpaired bool     `json:"hearingImpaired,omitempty"`
}

// DiskSubtitle represents an existing embedded or sidecar subtitle track for a video file.
type DiskSubtitle struct {
	Language     string `json:"language"`
	LanguageName string `json:"languageName"`
	Forced       bool   `json:"forced"`
	HI           bool   `json:"hi"`
	Format       string `json:"format,omitempty"`
	Path         string `json:"path,omitempty"`
	Embedded     bool   `json:"embedded"`
}

// MediaSubtitles summarizes existing, missing, and profile configuration for a movie or episode.
type MediaSubtitles struct {
	MediaType   domain.MediaType `json:"mediaType"`
	MovieID     int64            `json:"movieId,omitempty"`
	SeriesID    int64            `json:"seriesId,omitempty"`
	EpisodeID   int64            `json:"episodeId,omitempty"`
	Title       string           `json:"title"`
	VideoPath   string           `json:"videoPath"`
	ProfileID   int64            `json:"profileId"`
	ProfileName string           `json:"profileName,omitempty"`
	Existing    []DiskSubtitle   `json:"existing"`
	Missing     []LanguageItem   `json:"missing"`
}

// WantedItem represents a movie or episode missing one or more required subtitle languages.
type WantedItem struct {
	MediaType     domain.MediaType `json:"mediaType"`
	MovieID       int64            `json:"movieId,omitempty"`
	SeriesID      int64            `json:"seriesId,omitempty"`
	EpisodeID     int64            `json:"episodeId,omitempty"`
	Title         string           `json:"title"`
	SeriesTitle   string           `json:"seriesTitle,omitempty"`
	SeasonNumber  int              `json:"seasonNumber,omitempty"`
	EpisodeNumber int              `json:"episodeNumber,omitempty"`
	Year          int              `json:"year,omitempty"`
	VideoPath     string           `json:"videoPath"`
	ProfileID     int64            `json:"profileId"`
	ProfileName   string           `json:"profileName"`
	Missing       []LanguageItem   `json:"missing"`
}

// HistoryItem represents a subtitle event recorded in subtitle_history.
type HistoryItem struct {
	ID           int64     `json:"id"`
	MediaType    string    `json:"mediaType"`
	MovieID      *int64    `json:"movieId,omitempty"`
	SeriesID     *int64    `json:"seriesId,omitempty"`
	EpisodeID    *int64    `json:"episodeId,omitempty"`
	Action       string    `json:"action"`
	Provider     string    `json:"provider"`
	Language     string    `json:"language"`
	LanguageName string    `json:"languageName"`
	Forced       bool      `json:"forced"`
	HI           bool      `json:"hi"`
	Score        float64   `json:"score"`
	SubtitlePath string    `json:"subtitlePath"`
	Description  string    `json:"description"`
	CreatedAt    time.Time `json:"createdAt"`
}

// BlocklistItem represents a blocklisted subtitle entry.
type BlocklistItem struct {
	ID            int64     `json:"id"`
	MediaType     string    `json:"mediaType"`
	MovieID       *int64    `json:"movieId,omitempty"`
	EpisodeID     *int64    `json:"episodeId,omitempty"`
	Provider      string    `json:"provider"`
	ProviderSubID string    `json:"providerSubId"`
	Language      string    `json:"language"`
	LanguageName  string    `json:"languageName"`
	CreatedAt     time.Time `json:"createdAt"`
}

// AutoSearchResult summarizes an automated subtitle search for one video file.
type AutoSearchResult struct {
	Downloaded []DiskSubtitle `json:"downloaded"`
	Missing    []LanguageItem `json:"missing"`
	Errors     []string       `json:"errors,omitempty"`
}

// Provider is implemented by every subtitle backend (OpenSubtitles.com, Gestdown, TVSubtitles).
type Provider interface {
	Kind() ProviderKind
	SupportsMovies() bool
	SupportsSeries() bool
	Test(ctx context.Context) error
	Search(ctx context.Context, target SearchTarget, langs []LanguageItem) ([]Candidate, error)
	Download(ctx context.Context, candidate Candidate) ([]byte, error)
}

func providerMetadata(kind ProviderKind) (name, desc string, movies, series bool) {
	switch kind {
	case ProviderKindOpenSubtitles:
		return "OpenSubtitles.com", "Official OpenSubtitles REST API v1 with movie hash matching for Movies and TV.", true, true
	case ProviderKindGestdown:
		return "Gestdown (Addic7ed proxy)", "Proxy for Addic7ed TV subtitles. No login or cookies required.", false, true
	case ProviderKindTVSubtitles:
		return "TVSubtitles", "Community TV show subtitle archive (tvsubtitles.net). No login required.", false, true
	default:
		return string(kind), fmt.Sprintf("Subtitle provider %s", kind), false, false
	}
}
