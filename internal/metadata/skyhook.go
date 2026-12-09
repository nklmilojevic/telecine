package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// DefaultSkyHookBaseURL is the Sonarr SkyHook TVDB proxy base URL.
const DefaultSkyHookBaseURL = "https://skyhook.sonarr.tv/v1/tvdb"

const skyhookUserAgent = "Telecine/1.0"

// SkyHookConfig configures SkyHookClient.
type SkyHookConfig struct {
	BaseURL     string
	HTTPClient  *http.Client
	RateLimiter *RateLimiter
	Redactor    *config.Redactor
	MaxRetries  int
	Now         func() time.Time
}

// SkyHookClient implements TVProvider against Sonarr's SkyHook TVDB endpoints.
type SkyHookClient struct {
	baseURL    string
	httpClient *http.Client
	limiter    *RateLimiter
	redactor   *config.Redactor
	maxRetries int
	nowFn      func() time.Time
}

// NewSkyHookClient constructs a SkyHookClient with sensible defaults.
func NewSkyHookClient(cfg SkyHookConfig) *SkyHookClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultSkyHookBaseURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTMDBTimeout}
	}
	limiter := cfg.RateLimiter
	if limiter == nil {
		limiter = NewRateLimiter(defaultRequestsPerSecond, 0)
	}
	redactor := cfg.Redactor
	if redactor == nil {
		redactor = config.NewRedactor()
	}
	maxRetries := cfg.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxRetries
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &SkyHookClient{
		baseURL:    baseURL,
		httpClient: httpClient,
		limiter:    limiter,
		redactor:   redactor,
		maxRetries: maxRetries,
		nowFn:      nowFn,
	}
}

func (c *SkyHookClient) wrapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	msg := c.redactor.RedactString(err.Error())
	switch {
	case errors.Is(err, ErrNotFound):
		return fmt.Errorf("%w: %s", ErrNotFound, msg)
	case errors.Is(err, ErrUnauthorized):
		return fmt.Errorf("%w: %s", ErrUnauthorized, msg)
	default:
		return errors.New(msg)
	}
}

// SearchSeries queries GET {baseURL}/search/en/?term=<query>, normalizing tvdb:<id> and imdb:<tt...> prefixes.
func (c *SkyHookClient) SearchSeries(ctx context.Context, query string) ([]domain.Series, error) {
	term, ok := normalizeSkyHookSearchTerm(query)
	if !ok {
		return nil, nil
	}

	params := url.Values{}
	params.Set("term", term)

	body, _, _, err := c.doGet(ctx, "/search/en/", params, "")
	if err != nil {
		return nil, err
	}

	var raw []skyhookShow
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, c.wrapErr(fmt.Errorf("decode skyhook search response: %w", err))
	}

	out := make([]domain.Series, 0, len(raw))
	for i := range raw {
		if raw[i].TVDBID <= 0 && strings.TrimSpace(raw[i].Title) == "" {
			continue
		}
		out = append(out, mapSkyHookSeries(raw[i]))
	}
	return out, nil
}

// LookupTVDB fetches full series metadata and episodes from GET {baseURL}/shows/en/{tvdbId}.
func (c *SkyHookClient) LookupTVDB(ctx context.Context, tvdbID int) (*TVSeriesDetails, error) {
	details, _, _, err := c.LookupTVDBConditional(ctx, tvdbID, "")
	return details, err
}

// LookupTVDBConditional fetches series metadata with optional HTTP If-None-Match ETag validation.
func (c *SkyHookClient) LookupTVDBConditional(ctx context.Context, tvdbID int, etag string) (*TVSeriesDetails, string, bool, error) {
	if tvdbID <= 0 {
		return nil, "", false, fmt.Errorf("%w: invalid tvdb id %d", ErrNotFound, tvdbID)
	}

	path := fmt.Sprintf("/shows/en/%d", tvdbID)
	body, respETag, notModified, err := c.doGet(ctx, path, nil, etag)
	if err != nil {
		return nil, "", false, err
	}
	if notModified {
		return nil, respETag, true, nil
	}

	var raw skyhookShow
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, "", false, c.wrapErr(fmt.Errorf("decode skyhook show %d: %w", tvdbID, err))
	}
	if raw.TVDBID == 0 {
		return nil, "", false, fmt.Errorf("%w: tvdb show %d", ErrNotFound, tvdbID)
	}

	details := mapSkyHookDetails(raw)
	return &details, respETag, false, nil
}

// LookupIMDBSeries resolves an IMDb ID via SkyHook search and fetches full series details via LookupTVDB.
func (c *SkyHookClient) LookupIMDBSeries(ctx context.Context, imdbID string) (*TVSeriesDetails, error) {
	normalized := parser.NormalizeImdbID(strings.TrimSpace(imdbID))
	if normalized == "" {
		return nil, fmt.Errorf("%w: invalid imdb id %q", ErrNotFound, imdbID)
	}

	params := url.Values{}
	params.Set("term", "imdb:"+normalized)

	body, _, _, err := c.doGet(ctx, "/search/en/", params, "")
	if err != nil {
		return nil, err
	}

	var raw []skyhookShow
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, c.wrapErr(fmt.Errorf("decode skyhook imdb search response: %w", err))
	}
	for i := range raw {
		if raw[i].TVDBID > 0 {
			return c.LookupTVDB(ctx, raw[i].TVDBID)
		}
	}
	return nil, fmt.Errorf("%w: imdb id %s", ErrNotFound, normalized)
}

func (c *SkyHookClient) doGet(ctx context.Context, path string, query url.Values, ifNoneMatch string) ([]byte, string, bool, error) {
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, "", false, c.wrapErr(err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, "", false, c.wrapErr(err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", skyhookUserAgent)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, "", false, c.wrapErr(err)
		}

		if resp.StatusCode == http.StatusNotModified {
			respETag := resp.Header.Get("ETag")
			_ = resp.Body.Close()
			return nil, respETag, true, nil
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), c.nowFn())
			_ = resp.Body.Close()
			if attempt == c.maxRetries {
				return nil, "", false, c.wrapErr(fmt.Errorf("skyhook rate limit exceeded (HTTP 429) on %s", path))
			}
			if err := sleepWithContext(ctx, retryAfter); err != nil {
				return nil, "", false, c.wrapErr(err)
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTMDBResponseSize))
		respETag := resp.Header.Get("ETag")
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, "", false, c.wrapErr(fmt.Errorf("read skyhook response: %w", readErr))
		}

		switch resp.StatusCode {
		case http.StatusOK:
			return body, respETag, false, nil
		case http.StatusNotFound:
			return nil, "", false, fmt.Errorf("%w: skyhook HTTP 404 for %s", ErrNotFound, path)
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, "", false, fmt.Errorf("%w: skyhook HTTP %d for %s", ErrUnauthorized, resp.StatusCode, path)
		default:
			return nil, "", false, c.wrapErr(fmt.Errorf("skyhook HTTP %d for %s: %s", resp.StatusCode, path, strings.TrimSpace(string(body))))
		}
	}

	return nil, "", false, c.wrapErr(fmt.Errorf("skyhook request exhausted retries for %s", path))
}

func normalizeSkyHookSearchTerm(query string) (string, bool) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return "", false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "tvdb:") {
		rest := strings.TrimSpace(trimmed[len("tvdb:"):])
		if id, err := strconv.Atoi(rest); err == nil && id > 0 {
			return "tvdb:" + strconv.Itoa(id), true
		}
		if rest == "" {
			return "", false
		}
		return "tvdb:" + rest, true
	}
	if strings.HasPrefix(lower, "imdb:") {
		rest := strings.TrimSpace(trimmed[len("imdb:"):])
		if norm := parser.NormalizeImdbID(rest); norm != "" {
			return "imdb:" + norm, true
		}
		if rest == "" {
			return "", false
		}
		return "imdb:" + rest, true
	}
	return trimmed, true
}

func mapSkyHookDetails(raw skyhookShow) TVSeriesDetails {
	series := mapSkyHookSeries(raw)
	episodes := make([]domain.Episode, 0, len(raw.Episodes))
	for _, ep := range raw.Episodes {
		episodes = append(episodes, domain.Episode{
			TVDBID:        ep.TVDBID,
			SeasonNumber:  ep.SeasonNumber,
			EpisodeNumber: ep.EpisodeNumber,
			AbsoluteEpisodeNumber: func() *int {
				if ep.AbsoluteEpisodeNumber != nil {
					v := *ep.AbsoluteEpisodeNumber
					return &v
				}
				return nil
			}(),
			Title:      strings.TrimSpace(ep.Title),
			Overview:   strings.TrimSpace(ep.Overview),
			AirDate:    strings.TrimSpace(ep.AirDate),
			AirDateUTC: parseTMDBDate(ep.AirDateUTC),
			Runtime:    ep.Runtime,
			Monitored:  ep.SeasonNumber > 0,
			FinaleType: strings.TrimSpace(ep.FinaleType),
		})
	}
	return TVSeriesDetails{
		Series:   series,
		Episodes: episodes,
	}
}

func mapSkyHookSeries(raw skyhookShow) domain.Series {
	title := strings.TrimSpace(raw.Title)
	origTitle := strings.TrimSpace(raw.OriginalTitle)
	imdbID := parser.NormalizeImdbID(strings.TrimSpace(raw.IMDbID))
	if imdbID == "" {
		imdbID = strings.TrimSpace(raw.IMDbID)
	}

	firstAired := parseTMDBDate(raw.FirstAired)
	year := raw.Year
	if year == 0 {
		year = parseReleaseYear(raw.FirstAired)
	}
	if year == 0 && firstAired != nil {
		year = firstAired.Year()
	}

	network := strings.TrimSpace(raw.Network)
	if network == "" {
		network = strings.TrimSpace(raw.OriginalNetwork)
	}

	airTime := strings.TrimSpace(raw.AirTime)
	if airTime == "" && raw.TimeOfDay != nil {
		airTime = fmt.Sprintf("%02d:%02d", raw.TimeOfDay.Hours, raw.TimeOfDay.Minutes)
	}

	langCode := strings.TrimSpace(raw.OriginalLanguage)
	if langCode == "" {
		langCode = strings.TrimSpace(raw.Language)
	}

	slug := strings.TrimSpace(raw.Slug)
	if slug == "" {
		slug = slugifyTitle(title)
	}

	genres := make([]string, 0, len(raw.Genres))
	for _, g := range raw.Genres {
		if trimmed := strings.TrimSpace(g); trimmed != "" {
			genres = append(genres, trimmed)
		}
	}

	seasons := make([]domain.Season, 0, len(raw.Seasons))
	for _, s := range raw.Seasons {
		seasons = append(seasons, domain.Season{
			SeasonNumber: s.SeasonNumber,
			Monitored:    s.SeasonNumber > 0,
		})
	}

	altTitles := mapSkyHookAltTitles(raw.AlternativeTitles)
	images := normalizeSkyHookImages(raw.Images)
	ratings := parseSkyHookRatings(raw.Rating)

	seriesType := domain.SeriesTypeStandard
	if len(raw.MALIDs) > 0 || len(raw.AniDBIDs) > 0 || len(raw.AniListIDs) > 0 {
		seriesType = domain.SeriesTypeAnime
	}

	return domain.Series{
		TVDBID:           raw.TVDBID,
		TMDBID:           raw.TMDBID,
		IMDbID:           imdbID,
		TVMazeID:         raw.TVMazeID,
		Title:            title,
		OriginalTitle:    origTitle,
		SortTitle:        strings.ToLower(organizer.TitleThe(title)),
		CleanTitle:       parser.CleanMovieTitle(title),
		TitleSlug:        slug,
		Year:             year,
		Overview:         strings.TrimSpace(raw.Overview),
		Runtime:          raw.Runtime,
		Network:          network,
		AirTime:          airTime,
		Certification:    strings.TrimSpace(raw.ContentRating),
		Status:           mapSkyHookStatus(raw.Status),
		SeriesType:       seriesType,
		OriginalLanguage: mapLanguageCode(langCode),
		Genres:           genres,
		Ratings:          ratings,
		Images:           images,
		FirstAired:       firstAired,
		Seasons:          seasons,
		AlternateTitles:  altTitles,
	}
}

func mapSkyHookStatus(raw string) domain.SeriesStatus {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "continuing":
		return domain.SeriesStatusContinuing
	case "ended":
		return domain.SeriesStatusEnded
	case "upcoming":
		return domain.SeriesStatusUpcoming
	case "deleted":
		return domain.SeriesStatusDeleted
	default:
		return domain.SeriesStatusContinuing
	}
}

func normalizeSkyHookImages(images []skyhookImage) []domain.Image {
	if len(images) == 0 {
		return nil
	}
	out := make([]domain.Image, 0, len(images))
	for _, img := range images {
		u := strings.TrimSpace(img.URL)
		remote := strings.TrimSpace(img.RemoteURL)
		if u == "" {
			u = remote
		}
		if remote == "" {
			remote = u
		}
		if u == "" {
			continue
		}
		ct := domain.ImageType(strings.ToLower(strings.TrimSpace(img.CoverType)))
		if ct == "" {
			ct = domain.ImageTypeUnknown
		}
		out = append(out, domain.Image{
			CoverType: ct,
			URL:       u,
			RemoteURL: remote,
		})
	}
	return out
}

func mapSkyHookAltTitles(alts []skyhookAltTitle) []domain.SeriesAltTitle {
	if len(alts) == 0 {
		return nil
	}
	type altKey struct {
		title  string
		season int
		hasS   bool
	}
	seen := make(map[altKey]struct{}, len(alts))
	out := make([]domain.SeriesAltTitle, 0, len(alts))
	for _, at := range alts {
		trimmed := strings.TrimSpace(at.Title)
		if trimmed == "" {
			continue
		}
		var k altKey
		k.title = strings.ToLower(trimmed)
		if at.SeasonNumber != nil {
			k.season = *at.SeasonNumber
			k.hasS = true
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, domain.SeriesAltTitle{
			Title:             trimmed,
			CleanTitle:        parser.CleanMovieTitle(trimmed),
			SeasonNumber:      copyIntPtr(at.SeasonNumber),
			SceneSeasonNumber: copyIntPtr(at.SceneSeasonNumber),
		})
	}
	return out
}

func copyIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func parseSkyHookRatings(r *skyhookRating) domain.Ratings {
	if r == nil {
		return domain.Ratings{}
	}
	val := parseFlexibleFloat(r.Value)
	if r.Count == 0 && val == 0 {
		return domain.Ratings{}
	}
	return domain.Ratings{
		IMDb: &domain.Rating{
			Votes: r.Count,
			Value: val,
			Type:  domain.RatingTypeUser,
		},
	}
}

func parseFlexibleFloat(raw json.RawMessage) float64 {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
			if err == nil {
				return v
			}
		}
		return 0
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f
	}
	return 0
}

type skyhookShow struct {
	TVDBID            int               `json:"tvdbId"`
	TMDBID            int               `json:"tmdbId"`
	IMDbID            string            `json:"imdbId"`
	TVMazeID          int               `json:"tvMazeId"`
	Title             string            `json:"title"`
	OriginalTitle     string            `json:"originalTitle"`
	Slug              string            `json:"slug"`
	OriginalLanguage  string            `json:"originalLanguage"`
	Language          string            `json:"language"`
	FirstAired        string            `json:"firstAired"`
	LastAired         string            `json:"lastAired"`
	Year              int               `json:"year"`
	Overview          string            `json:"overview"`
	Runtime           int               `json:"runtime"`
	Status            string            `json:"status"`
	TimeOfDay         *skyhookTimeOfDay `json:"timeOfDay"`
	AirTime           string            `json:"airTime"`
	OriginalNetwork   string            `json:"originalNetwork"`
	Network           string            `json:"network"`
	Genres            []string          `json:"genres"`
	ContentRating     string            `json:"contentRating"`
	Rating            *skyhookRating    `json:"rating"`
	MALIDs            []int             `json:"malIds"`
	AniDBIDs          []int             `json:"anidbIds"`
	AniListIDs        []int             `json:"aniListIds"`
	AlternativeTitles []skyhookAltTitle `json:"alternativeTitles"`
	Images            []skyhookImage    `json:"images"`
	Seasons           []skyhookSeason   `json:"seasons"`
	Episodes          []skyhookEpisode  `json:"episodes"`
}

type skyhookTimeOfDay struct {
	Hours   int `json:"hours"`
	Minutes int `json:"minutes"`
}

type skyhookRating struct {
	Count int             `json:"count"`
	Value json.RawMessage `json:"value"`
}

type skyhookAltTitle struct {
	Title             string `json:"title"`
	SeasonNumber      *int   `json:"seasonNumber"`
	SceneSeasonNumber *int   `json:"sceneSeasonNumber"`
}

type skyhookImage struct {
	CoverType string `json:"coverType"`
	URL       string `json:"url"`
	RemoteURL string `json:"remoteUrl"`
}

type skyhookSeason struct {
	SeasonNumber int `json:"seasonNumber"`
}

type skyhookEpisode struct {
	TVDBShowID            int    `json:"tvdbShowId"`
	TVDBID                int    `json:"tvdbId"`
	SeasonNumber          int    `json:"seasonNumber"`
	EpisodeNumber         int    `json:"episodeNumber"`
	AbsoluteEpisodeNumber *int   `json:"absoluteEpisodeNumber"`
	Title                 string `json:"title"`
	AirDate               string `json:"airDate"`
	AirDateUTC            string `json:"airDateUtc"`
	Runtime               int    `json:"runtime"`
	FinaleType            string `json:"finaleType"`
	Overview              string `json:"overview"`
}
