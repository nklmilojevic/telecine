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

const (
	discordColorBlurple = 0x5865F2
	discordColorBlue    = 0x3498DB
	discordColorGreen   = 0x2ECC71
	discordColorPurple  = 0x9B59B6
	discordColorOrange  = 0xE67E22
	discordColorYellow  = 0xF39C12
	discordColorRed     = 0xE74C3C
)

type discordNotifier struct {
	cfg      domain.NotificationConfig
	settings domain.DiscordSettings
	client   *http.Client
	baseRed  *config.Redactor
	ownRed   *config.Redactor
	opts     options
}

func newDiscordNotifier(cfg domain.NotificationConfig, settings domain.DiscordSettings, o options) (*discordNotifier, error) {
	u, err := validateHTTPURL(settings.WebhookURL)
	if err != nil {
		return nil, fmt.Errorf("discord %q: %w", cfg.Name, err)
	}

	secrets := []string{settings.WebhookURL}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) > 0 && parts[len(parts)-1] != "" {
		secrets = append(secrets, parts[len(parts)-1])
	}

	return &discordNotifier{
		cfg:      cfg,
		settings: settings,
		client:   o.resolvedHTTPClient(),
		baseRed:  o.redactor,
		ownRed:   newSecretRedactor(secrets...),
		opts:     o,
	}, nil
}

func (d *discordNotifier) Config() domain.NotificationConfig {
	return d.cfg
}

func (d *discordNotifier) Test(ctx context.Context) error {
	return d.Notify(ctx, Event{Type: EventTest})
}

func (d *discordNotifier) Notify(ctx context.Context, event Event) error {
	ev := d.opts.normalizeEvent(event)
	payload := buildDiscordPayload(d.settings, ev)

	status, body, err := doJSONRequest(ctx, d.client, http.MethodPost, d.settings.WebhookURL, payload, nil, "", "")
	if err != nil {
		return combineRedactor(d.baseRed, d.ownRed, fmt.Errorf("discord %q request failed: %w", d.cfg.Name, err))
	}
	if err := checkHTTPStatus(status, body); err != nil {
		return combineRedactor(d.baseRed, d.ownRed, fmt.Errorf("discord %q: %w", d.cfg.Name, err))
	}
	return nil
}

type discordPayload struct {
	Username  string         `json:"username,omitempty"`
	AvatarURL string         `json:"avatar_url,omitempty"`
	Embeds    []discordEmbed `json:"embeds"`
}

type discordEmbed struct {
	Author      *discordAuthor `json:"author,omitempty"`
	Title       string         `json:"title,omitempty"`
	URL         string         `json:"url,omitempty"`
	Description string         `json:"description,omitempty"`
	Color       int            `json:"color,omitempty"`
	Fields      []discordField `json:"fields,omitempty"`
	Thumbnail   *discordImage  `json:"thumbnail,omitempty"`
	Timestamp   string         `json:"timestamp,omitempty"`
}

type discordAuthor struct {
	Name string `json:"name,omitempty"`
}

type discordField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline,omitempty"`
}

type discordImage struct {
	URL string `json:"url"`
}

func buildDiscordPayload(settings domain.DiscordSettings, ev Event) discordPayload {
	title, description := formatEventTitleAndBody(ev)

	embed := discordEmbed{
		Title:       title,
		Description: description,
		Color:       discordEventColor(ev),
		Fields:      buildDiscordFields(ev),
	}

	if settings.Author != "" {
		embed.Author = &discordAuthor{Name: settings.Author}
	}
	if ev.Movie != nil && ev.Movie.TMDBID > 0 {
		embed.URL = fmt.Sprintf("https://www.themoviedb.org/movie/%d", ev.Movie.TMDBID)
	} else if ev.Series != nil {
		if ev.Series.TVDBID > 0 {
			embed.URL = fmt.Sprintf("https://thetvdb.com/?tab=series&id=%d", ev.Series.TVDBID)
		} else if ev.Series.TMDBID > 0 {
			embed.URL = fmt.Sprintf("https://www.themoviedb.org/tv/%d", ev.Series.TMDBID)
		}
	}
	if poster := eventPosterRemoteURL(ev); poster != "" {
		embed.Thumbnail = &discordImage{URL: poster}
	}
	if !ev.Timestamp.IsZero() {
		embed.Timestamp = ev.Timestamp.UTC().Format(time.RFC3339)
	}

	return discordPayload{
		Username:  settings.Username,
		AvatarURL: settings.Avatar,
		Embeds:    []discordEmbed{embed},
	}
}

func discordEventColor(ev Event) int {
	switch ev.Type {
	case EventGrab:
		return discordColorBlue
	case EventDownload:
		if ev.isUpgrade() {
			return discordColorPurple
		}
		return discordColorGreen
	case EventUpgrade:
		return discordColorPurple
	case EventMovieDelete, EventMovieFileDelete, EventSeriesDelete, EventEpisodeFileDelete, EventEpisodeFileDeleteForUpgrade:
		return discordColorOrange
	case EventHealthIssue:
		if isHealthWarning(ev.HealthLevel) {
			return discordColorYellow
		}
		return discordColorRed
	case EventHealthRestored:
		return discordColorGreen
	case EventManualInteractionRequired:
		return discordColorOrange
	default:
		return discordColorBlurple
	}
}

type eventFileSummary struct {
	quality      string
	sceneName    string
	releaseGroup string
	size         int64
}

func extractEventFileSummary(ev Event) eventFileSummary {
	if ev.MovieFile != nil {
		return eventFileSummary{
			quality:      ev.MovieFile.Quality.Quality.Name,
			sceneName:    ev.MovieFile.SceneName,
			releaseGroup: ev.MovieFile.ReleaseGroup,
			size:         ev.MovieFile.Size,
		}
	}
	if ev.EpisodeFile != nil {
		return eventFileSummary{
			quality:      ev.EpisodeFile.Quality.Quality.Name,
			sceneName:    ev.EpisodeFile.SceneName,
			releaseGroup: ev.EpisodeFile.ReleaseGroup,
			size:         ev.EpisodeFile.Size,
		}
	}
	return eventFileSummary{}
}

func buildDiscordFields(ev Event) []discordField {
	var fields []discordField
	fileSummary := extractEventFileSummary(ev)

	if fileSummary.quality != "" {
		fields = append(fields, discordField{
			Name:   "Quality",
			Value:  fileSummary.quality,
			Inline: true,
		})
	}

	releaseTitle := ""
	if ev.Release != nil && ev.Release.Title != "" {
		releaseTitle = ev.Release.Title
	} else if fileSummary.sceneName != "" {
		releaseTitle = fileSummary.sceneName
	}
	if releaseTitle != "" {
		fields = append(fields, discordField{
			Name:  "Release",
			Value: releaseTitle,
		})
	}

	size := fileSummary.size
	if size <= 0 && ev.Release != nil && ev.Release.Size > 0 {
		size = ev.Release.Size
	}
	if size > 0 {
		fields = append(fields, discordField{
			Name:   "Size",
			Value:  formatBytes(size),
			Inline: true,
		})
	}

	if ev.Release != nil && ev.Release.Indexer != "" {
		fields = append(fields, discordField{
			Name:   "Indexer",
			Value:  ev.Release.Indexer,
			Inline: true,
		})
	}
	if fileSummary.releaseGroup != "" {
		fields = append(fields, discordField{
			Name:   "Release Group",
			Value:  fileSummary.releaseGroup,
			Inline: true,
		})
	}
	if ev.DownloadClient != "" {
		fields = append(fields, discordField{
			Name:   "Download Client",
			Value:  ev.DownloadClient,
			Inline: true,
		})
	}

	return fields
}

func formatEventTitleAndBody(ev Event) (string, string) {
	switch ev.Type {
	case EventTest:
		return "Test Notification", fmt.Sprintf("Test notification from %s", ev.InstanceName)
	case EventHealthIssue:
		msg := ev.HealthMessage
		if msg == "" {
			msg = "A health issue occurred"
		}
		if ev.HealthLevel != "" {
			return fmt.Sprintf("Health Issue (%s)", ev.HealthLevel), msg
		}
		return "Health Issue", msg
	case EventHealthRestored:
		msg := ev.HealthMessage
		if msg == "" {
			msg = "Health issue resolved"
		}
		return "Health Restored", msg
	}

	if ev.isSeriesEvent() {
		return formatSeriesTitleAndBody(ev)
	}

	movieLabel := "Movie"
	if ev.Movie != nil && ev.Movie.Title != "" {
		if ev.Movie.Year > 0 {
			movieLabel = fmt.Sprintf("%s (%d)", ev.Movie.Title, ev.Movie.Year)
		} else {
			movieLabel = ev.Movie.Title
		}
	}

	switch ev.Type {
	case EventGrab:
		title := fmt.Sprintf("Movie Grabbed: %s", movieLabel)
		if ev.Release != nil && ev.Release.Title != "" {
			return title, ev.Release.Title
		}
		return title, fmt.Sprintf("%s was grabbed", movieLabel)
	case EventDownload:
		if ev.IsUpgrade {
			return fmt.Sprintf("Movie Upgraded: %s", movieLabel), movieUpgradeDescription(movieLabel, ev)
		}
		return fmt.Sprintf("Movie Downloaded: %s", movieLabel), movieDownloadDescription(movieLabel, ev)
	case EventUpgrade:
		return fmt.Sprintf("Movie Upgraded: %s", movieLabel), movieUpgradeDescription(movieLabel, ev)
	case EventRename:
		return fmt.Sprintf("Movie Renamed: %s", movieLabel), fmt.Sprintf("%s files were renamed", movieLabel)
	case EventMovieAdded:
		return fmt.Sprintf("Movie Added: %s", movieLabel), fmt.Sprintf("%s was added to %s", movieLabel, ev.InstanceName)
	case EventMovieDelete:
		return fmt.Sprintf("Movie Deleted: %s", movieLabel), fmt.Sprintf("%s was deleted from %s", movieLabel, ev.InstanceName)
	case EventMovieFileDelete:
		return fmt.Sprintf("Movie File Deleted: %s", movieLabel), fmt.Sprintf("File for %s was deleted", movieLabel)
	case EventManualInteractionRequired:
		return fmt.Sprintf("Manual Interaction Required: %s", movieLabel), fmt.Sprintf("%s requires manual interaction", movieLabel)
	default:
		return fmt.Sprintf("Notification (%s)", ev.Type), movieLabel
	}
}

func formatSeriesTitleAndBody(ev Event) (string, string) {
	seriesLabel := "Series"
	if ev.Series != nil && ev.Series.Title != "" {
		seriesLabel = ev.Series.Title
	}
	episodeLabel := formatSeriesEpisodeLabel(seriesLabel, ev.Episodes)
	quality := extractEventFileSummary(ev).quality

	switch ev.Type {
	case EventGrab:
		title := fmt.Sprintf("Episode Grabbed: %s", episodeLabel)
		if len(ev.Episodes) == 0 {
			title = fmt.Sprintf("Series Grabbed: %s", seriesLabel)
		}
		if ev.Release != nil && ev.Release.Title != "" {
			return title, ev.Release.Title
		}
		return title, fmt.Sprintf("%s was grabbed", episodeLabel)
	case EventDownload:
		if ev.isUpgrade() {
			return fmt.Sprintf("Episode Upgraded: %s", episodeLabel), mediaQualityDescription(episodeLabel, "upgraded to", "was upgraded", quality)
		}
		return fmt.Sprintf("Episode Downloaded: %s", episodeLabel), mediaQualityDescription(episodeLabel, "downloaded in", "was downloaded", quality)
	case EventUpgrade:
		return fmt.Sprintf("Episode Upgraded: %s", episodeLabel), mediaQualityDescription(episodeLabel, "upgraded to", "was upgraded", quality)
	case EventRename:
		return fmt.Sprintf("Series Renamed: %s", seriesLabel), fmt.Sprintf("%s files were renamed", seriesLabel)
	case EventSeriesAdd:
		return fmt.Sprintf("Series Added: %s", seriesLabel), fmt.Sprintf("%s was added to %s", seriesLabel, ev.InstanceName)
	case EventSeriesDelete:
		return fmt.Sprintf("Series Deleted: %s", seriesLabel), fmt.Sprintf("%s was deleted from %s", seriesLabel, ev.InstanceName)
	case EventEpisodeFileDelete, EventEpisodeFileDeleteForUpgrade:
		return fmt.Sprintf("Episode File Deleted: %s", episodeLabel), fmt.Sprintf("File for %s was deleted", episodeLabel)
	case EventManualInteractionRequired:
		return fmt.Sprintf("Manual Interaction Required: %s", episodeLabel), fmt.Sprintf("%s requires manual interaction", episodeLabel)
	default:
		return fmt.Sprintf("Notification (%s)", ev.Type), episodeLabel
	}
}

func formatSeriesEpisodeLabel(seriesLabel string, episodes []domain.Episode) string {
	if len(episodes) == 0 {
		return seriesLabel
	}
	if len(episodes) == 1 {
		ep := episodes[0]
		code := fmt.Sprintf("S%02dE%02d", ep.SeasonNumber, ep.EpisodeNumber)
		if ep.Title != "" {
			return fmt.Sprintf("%s - %s - %s", seriesLabel, code, ep.Title)
		}
		return fmt.Sprintf("%s - %s", seriesLabel, code)
	}

	contiguousSameSeason := true
	season := episodes[0].SeasonNumber
	for i := 1; i < len(episodes); i++ {
		if episodes[i].SeasonNumber != season || episodes[i].EpisodeNumber != episodes[i-1].EpisodeNumber+1 {
			contiguousSameSeason = false
			break
		}
	}
	if contiguousSameSeason {
		return fmt.Sprintf("%s - S%02dE%02d-%02d", seriesLabel, season, episodes[0].EpisodeNumber, episodes[len(episodes)-1].EpisodeNumber)
	}

	codes := make([]string, 0, len(episodes))
	for _, ep := range episodes {
		codes = append(codes, fmt.Sprintf("S%02dE%02d", ep.SeasonNumber, ep.EpisodeNumber))
	}
	return fmt.Sprintf("%s - %s", seriesLabel, strings.Join(codes, ", "))
}

func mediaQualityDescription(label, withQualityVerb, withoutQualityVerb, quality string) string {
	if quality != "" {
		return fmt.Sprintf("%s %s %s", label, withQualityVerb, quality)
	}
	return fmt.Sprintf("%s %s", label, withoutQualityVerb)
}

func movieDownloadDescription(movieLabel string, ev Event) string {
	quality := ""
	if ev.MovieFile != nil {
		quality = ev.MovieFile.Quality.Quality.Name
	}
	return mediaQualityDescription(movieLabel, "downloaded in", "was downloaded", quality)
}

func movieUpgradeDescription(movieLabel string, ev Event) string {
	quality := ""
	if ev.MovieFile != nil {
		quality = ev.MovieFile.Quality.Quality.Name
	}
	return mediaQualityDescription(movieLabel, "upgraded to", "was upgraded", quality)
}
