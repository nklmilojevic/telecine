package notify

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

type webhookNotifier struct {
	cfg      domain.NotificationConfig
	settings domain.WebhookSettings
	method   string
	headers  map[string]string
	client   *http.Client
	baseRed  *config.Redactor
	ownRed   *config.Redactor
	opts     options
}

func newWebhookNotifier(cfg domain.NotificationConfig, settings domain.WebhookSettings, o options) (*webhookNotifier, error) {
	u, err := validateHTTPURL(settings.URL)
	if err != nil {
		return nil, fmt.Errorf("webhook %q: %w", cfg.Name, err)
	}

	method := strings.ToUpper(strings.TrimSpace(settings.Method))
	if method == "" {
		method = http.MethodPost
	}
	if method != http.MethodPost && method != http.MethodPut {
		return nil, fmt.Errorf("webhook %q: unsupported HTTP method %q (expected POST or PUT)", cfg.Name, settings.Method)
	}

	secrets := make([]string, 0, 2+len(settings.Headers))
	if settings.Password != "" {
		secrets = append(secrets, settings.Password)
	}
	if u.User != nil {
		if pass, ok := u.User.Password(); ok && pass != "" {
			secrets = append(secrets, pass)
		}
	}

	headers := make(map[string]string, len(settings.Headers))
	for _, h := range settings.Headers {
		key := strings.TrimSpace(h.Key)
		if key == "" {
			continue
		}
		headers[key] = h.Value
		if isSensitiveHeaderKey(key) && h.Value != "" {
			secrets = append(secrets, h.Value)
		}
	}

	return &webhookNotifier{
		cfg:      cfg,
		settings: settings,
		method:   method,
		headers:  headers,
		client:   o.resolvedHTTPClient(),
		baseRed:  o.redactor,
		ownRed:   newSecretRedactor(secrets...),
		opts:     o,
	}, nil
}

func (w *webhookNotifier) Config() domain.NotificationConfig {
	return w.cfg
}

func (w *webhookNotifier) Test(ctx context.Context) error {
	return w.Notify(ctx, Event{Type: EventTest})
}

func (w *webhookNotifier) Notify(ctx context.Context, event Event) error {
	ev := w.opts.normalizeEvent(event)
	payload := buildWebhookPayload(ev)

	status, body, err := doJSONRequest(
		ctx,
		w.client,
		w.method,
		w.settings.URL,
		payload,
		w.headers,
		w.settings.Username,
		w.settings.Password,
	)
	if err != nil {
		return combineRedactor(w.baseRed, w.ownRed, fmt.Errorf("webhook %q request failed: %w", w.cfg.Name, err))
	}
	if err := checkHTTPStatus(status, body); err != nil {
		return combineRedactor(w.baseRed, w.ownRed, fmt.Errorf("webhook %q: %w", w.cfg.Name, err))
	}
	return nil
}

type webhookPayload struct {
	EventType      string              `json:"eventType"`
	InstanceName   string              `json:"instanceName"`
	ApplicationURL string              `json:"applicationUrl"`
	Movie          *webhookMovie       `json:"movie,omitempty"`
	RemoteMovie    *webhookRemoteMovie `json:"remoteMovie,omitempty"`
	Series         *webhookSeries      `json:"series,omitempty"`
	Episodes       []webhookEpisode    `json:"episodes,omitempty"`
	Release        *webhookRelease     `json:"release,omitempty"`
	MovieFile      *webhookMediaFile   `json:"movieFile,omitempty"`
	EpisodeFile    *webhookMediaFile   `json:"episodeFile,omitempty"`
	DeletedFiles   []webhookMediaFile  `json:"deletedFiles,omitempty"`
	IsUpgrade      *bool               `json:"isUpgrade,omitempty"`
	DownloadClient string              `json:"downloadClient,omitempty"`
	DownloadID     string              `json:"downloadId,omitempty"`
	Level          string              `json:"level,omitempty"`
	Message        string              `json:"message,omitempty"`
}

type webhookSeries struct {
	ID        int64    `json:"id"`
	Title     string   `json:"title"`
	TitleSlug string   `json:"titleSlug,omitempty"`
	Path      string   `json:"path,omitempty"`
	TVDBID    int      `json:"tvdbId"`
	TVMazeID  int      `json:"tvMazeId,omitempty"`
	TMDBID    int      `json:"tmdbId,omitempty"`
	IMDbID    string   `json:"imdbId,omitempty"`
	Type      string   `json:"type,omitempty"`
	Year      int      `json:"year,omitempty"`
	Genres    []string `json:"genres,omitempty"`
	Overview  string   `json:"overview,omitempty"`
}

type webhookEpisode struct {
	ID            int64      `json:"id"`
	EpisodeNumber int        `json:"episodeNumber"`
	SeasonNumber  int        `json:"seasonNumber"`
	Title         string     `json:"title"`
	Overview      string     `json:"overview,omitempty"`
	AirDate       string     `json:"airDate,omitempty"`
	AirDateUTC    *time.Time `json:"airDateUtc,omitempty"`
	SeriesID      int64      `json:"seriesId"`
	TVDBID        int        `json:"tvdbId,omitempty"`
}

type webhookMovie struct {
	ID         int64    `json:"id"`
	Title      string   `json:"title"`
	Year       int      `json:"year"`
	FilePath   string   `json:"filePath,omitempty"`
	FolderPath string   `json:"folderPath,omitempty"`
	TMDBID     int      `json:"tmdbId"`
	IMDbID     string   `json:"imdbId,omitempty"`
	Overview   string   `json:"overview,omitempty"`
	Genres     []string `json:"genres,omitempty"`
}

type webhookRemoteMovie struct {
	TMDBID int    `json:"tmdbId,omitempty"`
	IMDbID string `json:"imdbId,omitempty"`
	Title  string `json:"title,omitempty"`
	Year   int    `json:"year,omitempty"`
}

type webhookRelease struct {
	Quality        string   `json:"quality,omitempty"`
	QualityVersion int      `json:"qualityVersion,omitempty"`
	ReleaseGroup   string   `json:"releaseGroup,omitempty"`
	ReleaseTitle   string   `json:"releaseTitle,omitempty"`
	Indexer        string   `json:"indexer,omitempty"`
	Size           int64    `json:"size,omitempty"`
	Languages      []string `json:"languages,omitempty"`
}

type webhookMediaFile struct {
	ID             int64             `json:"id"`
	SeriesID       int64             `json:"seriesId,omitempty"`
	SeasonNumber   *int              `json:"seasonNumber,omitempty"`
	RelativePath   string            `json:"relativePath,omitempty"`
	Path           string            `json:"path,omitempty"`
	Quality        string            `json:"quality,omitempty"`
	QualityVersion int               `json:"qualityVersion,omitempty"`
	ReleaseGroup   string            `json:"releaseGroup,omitempty"`
	SceneName      string            `json:"sceneName,omitempty"`
	Size           int64             `json:"size,omitempty"`
	DateAdded      *time.Time        `json:"dateAdded,omitempty"`
	Languages      []webhookLanguage `json:"languages,omitempty"`
	MediaInfo      *webhookMediaInfo `json:"mediaInfo,omitempty"`
}

type webhookLanguage struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type webhookMediaInfo struct {
	AudioChannels         float64  `json:"audioChannels,omitempty"`
	AudioCodec            string   `json:"audioCodec,omitempty"`
	AudioLanguages        []string `json:"audioLanguages,omitempty"`
	Height                int      `json:"height,omitempty"`
	Width                 int      `json:"width,omitempty"`
	Subtitles             []string `json:"subtitles,omitempty"`
	VideoCodec            string   `json:"videoCodec,omitempty"`
	VideoDynamicRange     string   `json:"videoDynamicRange,omitempty"`
	VideoDynamicRangeType string   `json:"videoDynamicRangeType,omitempty"`
}

func buildWebhookPayload(ev Event) webhookPayload {
	eventType := ev.Type.RadarrEventType()
	if ev.isSeriesEvent() {
		eventType = ev.Type.SonarrEventType()
	}

	p := webhookPayload{
		EventType:      eventType,
		InstanceName:   ev.InstanceName,
		ApplicationURL: ev.ApplicationURL,
		DownloadClient: ev.DownloadClient,
		DownloadID:     ev.DownloadID,
	}

	if ev.Movie != nil {
		filePath := ""
		if ev.MovieFile != nil {
			filePath = ev.MovieFile.Path
		}
		p.Movie = &webhookMovie{
			ID:         ev.Movie.ID,
			Title:      ev.Movie.Title,
			Year:       ev.Movie.Year,
			FilePath:   filePath,
			FolderPath: ev.Movie.Path,
			TMDBID:     ev.Movie.TMDBID,
			IMDbID:     ev.Movie.IMDbID,
			Overview:   ev.Movie.Overview,
			Genres:     ev.Movie.Genres,
		}
		p.RemoteMovie = &webhookRemoteMovie{
			TMDBID: ev.Movie.TMDBID,
			IMDbID: ev.Movie.IMDbID,
			Title:  ev.Movie.Title,
			Year:   ev.Movie.Year,
		}
	}

	if ev.Series != nil {
		p.Series = &webhookSeries{
			ID:        ev.Series.ID,
			Title:     ev.Series.Title,
			TitleSlug: ev.Series.TitleSlug,
			Path:      ev.Series.Path,
			TVDBID:    ev.Series.TVDBID,
			TVMazeID:  ev.Series.TVMazeID,
			TMDBID:    ev.Series.TMDBID,
			IMDbID:    ev.Series.IMDbID,
			Type:      string(ev.Series.SeriesType),
			Year:      ev.Series.Year,
			Genres:    ev.Series.Genres,
			Overview:  ev.Series.Overview,
		}
	}

	if len(ev.Episodes) > 0 {
		eps := make([]webhookEpisode, 0, len(ev.Episodes))
		for _, ep := range ev.Episodes {
			we := webhookEpisode{
				ID:            ep.ID,
				EpisodeNumber: ep.EpisodeNumber,
				SeasonNumber:  ep.SeasonNumber,
				Title:         ep.Title,
				Overview:      ep.Overview,
				AirDate:       ep.AirDate,
				SeriesID:      ep.SeriesID,
				TVDBID:        ep.TVDBID,
			}
			if ep.AirDateUTC != nil && !ep.AirDateUTC.IsZero() {
				t := ep.AirDateUTC.UTC()
				we.AirDateUTC = &t
			}
			eps = append(eps, we)
		}
		p.Episodes = eps
	}

	if ev.Release != nil {
		langs := make([]string, 0, len(ev.Release.Languages))
		for _, l := range ev.Release.Languages {
			if l.Name != "" {
				langs = append(langs, l.Name)
			}
		}
		rel := &webhookRelease{
			ReleaseTitle: ev.Release.Title,
			Indexer:      ev.Release.Indexer,
			Size:         ev.Release.Size,
			Languages:    langs,
		}
		if ev.MovieFile != nil {
			rel.Quality = ev.MovieFile.Quality.Quality.Name
			rel.QualityVersion = ev.MovieFile.Quality.Revision.Version
			rel.ReleaseGroup = ev.MovieFile.ReleaseGroup
		} else if ev.EpisodeFile != nil {
			rel.Quality = ev.EpisodeFile.Quality.Quality.Name
			rel.QualityVersion = ev.EpisodeFile.Quality.Revision.Version
			rel.ReleaseGroup = ev.EpisodeFile.ReleaseGroup
		}
		p.Release = rel
		if !ev.isSeriesEvent() && p.RemoteMovie == nil && (ev.Release.TMDBID > 0 || ev.Release.IMDbID != "" || ev.Release.Title != "") {
			p.RemoteMovie = &webhookRemoteMovie{
				TMDBID: ev.Release.TMDBID,
				IMDbID: ev.Release.IMDbID,
				Title:  ev.Release.Title,
			}
		}
	}

	if ev.MovieFile != nil {
		mf := convertWebhookMovieFile(*ev.MovieFile)
		p.MovieFile = &mf
	}

	if ev.EpisodeFile != nil {
		ef := convertWebhookEpisodeFile(*ev.EpisodeFile)
		p.EpisodeFile = &ef
	}

	if len(ev.DeletedFiles) > 0 {
		deleted := make([]webhookMediaFile, 0, len(ev.DeletedFiles))
		for _, f := range ev.DeletedFiles {
			deleted = append(deleted, convertWebhookMovieFile(f))
		}
		p.DeletedFiles = deleted
	} else if len(ev.DeletedEpisodeFiles) > 0 {
		deleted := make([]webhookMediaFile, 0, len(ev.DeletedEpisodeFiles))
		for _, f := range ev.DeletedEpisodeFiles {
			deleted = append(deleted, convertWebhookEpisodeFile(f))
		}
		p.DeletedFiles = deleted
	}

	if ev.Type == EventDownload || ev.Type == EventUpgrade || ev.Type == EventEpisodeFileDeleteForUpgrade || ev.IsUpgrade {
		isUpgrade := ev.isUpgrade()
		p.IsUpgrade = &isUpgrade
	}

	if ev.Type == EventHealthIssue || ev.Type == EventHealthRestored {
		p.Level = ev.HealthLevel
		p.Message = ev.HealthMessage
	}

	return p
}

func convertWebhookMovieFile(mf domain.MovieFile) webhookMediaFile {
	return buildWebhookMediaFile(
		mf.ID, 0, nil, mf.RelativePath, mf.Path, mf.Quality,
		mf.ReleaseGroup, mf.SceneName, mf.Size, mf.DateAdded, mf.Languages, mf.MediaInfo,
	)
}

func convertWebhookEpisodeFile(ef domain.EpisodeFile) webhookMediaFile {
	season := ef.SeasonNumber
	return buildWebhookMediaFile(
		ef.ID, ef.SeriesID, &season, ef.RelativePath, ef.Path, ef.Quality,
		ef.ReleaseGroup, ef.SceneName, ef.Size, ef.DateAdded, ef.Languages, ef.MediaInfo,
	)
}

func buildWebhookMediaFile(
	id, seriesID int64,
	seasonNumber *int,
	relativePath, filePath string,
	quality domain.QualityModel,
	releaseGroup, sceneName string,
	size int64,
	dateAdded time.Time,
	languages []domain.Language,
	mediaInfo *domain.MediaInfo,
) webhookMediaFile {
	out := webhookMediaFile{
		ID:             id,
		SeriesID:       seriesID,
		SeasonNumber:   seasonNumber,
		RelativePath:   relativePath,
		Path:           filePath,
		Quality:        quality.Quality.Name,
		QualityVersion: quality.Revision.Version,
		ReleaseGroup:   releaseGroup,
		SceneName:      sceneName,
		Size:           size,
	}
	if !dateAdded.IsZero() {
		t := dateAdded.UTC()
		out.DateAdded = &t
	}
	if len(languages) > 0 {
		out.Languages = make([]webhookLanguage, 0, len(languages))
		for _, l := range languages {
			out.Languages = append(out.Languages, webhookLanguage{
				ID:   l.ID,
				Name: l.Name,
			})
		}
	}
	if mediaInfo != nil {
		hdr := ""
		if mediaInfo.VideoHDRFormat != "" && mediaInfo.VideoHDRFormat != domain.HDRFormatNone {
			hdr = string(mediaInfo.VideoHDRFormat)
		}
		out.MediaInfo = &webhookMediaInfo{
			AudioChannels:         float64(mediaInfo.AudioChannels),
			AudioCodec:            mediaInfo.AudioCodec,
			AudioLanguages:        mediaInfo.AudioLanguages,
			Height:                mediaInfo.Height,
			Width:                 mediaInfo.Width,
			Subtitles:             mediaInfo.Subtitles,
			VideoCodec:            mediaInfo.VideoFormat,
			VideoDynamicRangeType: hdr,
		}
	}
	return out
}
