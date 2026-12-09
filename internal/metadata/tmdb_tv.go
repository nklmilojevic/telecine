package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// TMDBTVClient implements TVProvider against TMDB v3 TV endpoints.
type TMDBTVClient struct {
	client *TMDBClient
}

// NewTMDBTVClient constructs a TMDB v3 TV metadata provider reusing TMDBConfig.
func NewTMDBTVClient(cfg TMDBConfig) *TMDBTVClient {
	return &TMDBTVClient{
		client: NewTMDBClient(cfg),
	}
}

// SearchSeries queries TMDB /search/tv (or /find for tvdb:/imdb: prefixed queries).
func (c *TMDBTVClient) SearchSeries(ctx context.Context, query string) ([]domain.Series, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}

	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "tvdb:") {
		rawID := strings.TrimSpace(trimmed[len("tvdb:"):])
		tvdbID, err := strconv.Atoi(rawID)
		if err != nil || tvdbID <= 0 {
			return nil, fmt.Errorf("%w: invalid tvdb id %q", ErrNotFound, rawID)
		}
		results, err := c.findByExternalID(ctx, strconv.Itoa(tvdbID), "tvdb_id")
		if err != nil {
			return nil, err
		}
		out := make([]domain.Series, 0, len(results))
		for _, r := range results {
			s := c.mapSummarySeries(r)
			s.TVDBID = tvdbID
			out = append(out, s)
		}
		return out, nil
	}
	if strings.HasPrefix(lower, "imdb:") {
		rawID := strings.TrimSpace(trimmed[len("imdb:"):])
		norm := parser.NormalizeImdbID(rawID)
		if norm == "" {
			return nil, fmt.Errorf("%w: invalid imdb id %q", ErrNotFound, rawID)
		}
		results, err := c.findByExternalID(ctx, norm, "imdb_id")
		if err != nil {
			return nil, err
		}
		out := make([]domain.Series, 0, len(results))
		for _, r := range results {
			s := c.mapSummarySeries(r)
			s.IMDbID = norm
			out = append(out, s)
		}
		return out, nil
	}

	qText, year := splitSearchQueryYear(trimmed, c.client.nowFn().Year()+5)
	if qText == "" {
		return nil, nil
	}

	params := url.Values{}
	params.Set("query", qText)
	params.Set("language", c.client.language)
	params.Set("include_adult", "false")
	if year > 0 {
		params.Set("first_air_date_year", strconv.Itoa(year))
	}

	body, _, _, err := c.client.doGet(ctx, "/search/tv", params, "")
	if err != nil {
		return nil, err
	}

	var resp tmdbTVSearchResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, c.client.wrapErr(fmt.Errorf("decode tmdb tv search response: %w", err))
	}

	out := make([]domain.Series, 0, len(resp.Results))
	for _, r := range resp.Results {
		out = append(out, c.mapSummarySeries(r))
	}
	return out, nil
}

// LookupTVDB resolves a TVDB ID via TMDB /find/{tvdb_id}?external_source=tvdb_id
// and loads full series and season episode metadata.
func (c *TMDBTVClient) LookupTVDB(ctx context.Context, tvdbID int) (*TVSeriesDetails, error) {
	if tvdbID <= 0 {
		return nil, fmt.Errorf("%w: invalid tvdb id %d", ErrNotFound, tvdbID)
	}
	results, err := c.findByExternalID(ctx, strconv.Itoa(tvdbID), "tvdb_id")
	if err != nil {
		return nil, err
	}
	if len(results) == 0 || results[0].ID <= 0 {
		return nil, fmt.Errorf("%w: tvdb id %d", ErrNotFound, tvdbID)
	}
	return c.lookupTMDBSeries(ctx, results[0].ID, tvdbID)
}

// LookupIMDBSeries resolves an IMDb ID via TMDB /find/{imdb_id}?external_source=imdb_id
// and loads full series and season episode metadata.
func (c *TMDBTVClient) LookupIMDBSeries(ctx context.Context, imdbID string) (*TVSeriesDetails, error) {
	normalized := parser.NormalizeImdbID(strings.TrimSpace(imdbID))
	if normalized == "" {
		return nil, fmt.Errorf("%w: invalid imdb id %q", ErrNotFound, imdbID)
	}
	results, err := c.findByExternalID(ctx, normalized, "imdb_id")
	if err != nil {
		return nil, err
	}
	if len(results) == 0 || results[0].ID <= 0 {
		return nil, fmt.Errorf("%w: imdb id %s", ErrNotFound, normalized)
	}
	return c.lookupTMDBSeries(ctx, results[0].ID, 0)
}

func (c *TMDBTVClient) findByExternalID(ctx context.Context, externalID, source string) ([]tmdbTVSummary, error) {
	params := url.Values{}
	params.Set("external_source", source)

	body, _, _, err := c.client.doGet(ctx, "/find/"+url.PathEscape(externalID), params, "")
	if err != nil {
		return nil, err
	}

	var resp tmdbTVFindResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, c.client.wrapErr(fmt.Errorf("decode tmdb tv find response: %w", err))
	}
	return resp.TVResults, nil
}

func (c *TMDBTVClient) lookupTMDBSeries(ctx context.Context, tmdbID, knownTVDBID int) (*TVSeriesDetails, error) {
	if tmdbID <= 0 {
		return nil, fmt.Errorf("%w: invalid tmdb tv id %d", ErrNotFound, tmdbID)
	}

	params := url.Values{}
	params.Set("append_to_response", "external_ids,content_ratings,alternative_titles,images")
	params.Set("language", c.client.language)

	body, _, _, err := c.client.doGet(ctx, fmt.Sprintf("/tv/%d", tmdbID), params, "")
	if err != nil {
		return nil, err
	}

	var raw tmdbTVDetails
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, c.client.wrapErr(fmt.Errorf("decode tmdb tv %d: %w", tmdbID, err))
	}
	if raw.ID == 0 {
		return nil, fmt.Errorf("%w: tmdb tv %d", ErrNotFound, tmdbID)
	}

	series := c.mapDetailedSeries(raw, knownTVDBID)
	var episodes []domain.Episode
	for _, s := range raw.Seasons {
		seasonEps, err := c.fetchSeasonEpisodes(ctx, raw.ID, s.SeasonNumber)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, err
		}
		episodes = append(episodes, seasonEps...)
	}

	return &TVSeriesDetails{
		Series:   series,
		Episodes: episodes,
	}, nil
}

func (c *TMDBTVClient) fetchSeasonEpisodes(ctx context.Context, tmdbID, seasonNumber int) ([]domain.Episode, error) {
	params := url.Values{}
	params.Set("language", c.client.language)

	body, _, _, err := c.client.doGet(ctx, fmt.Sprintf("/tv/%d/season/%d", tmdbID, seasonNumber), params, "")
	if err != nil {
		return nil, err
	}

	var raw tmdbTVSeasonDetails
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, c.client.wrapErr(fmt.Errorf("decode tmdb tv %d season %d: %w", tmdbID, seasonNumber, err))
	}

	out := make([]domain.Episode, 0, len(raw.Episodes))
	for _, ep := range raw.Episodes {
		sn := ep.SeasonNumber
		if sn == 0 && seasonNumber != 0 {
			sn = seasonNumber
		}
		out = append(out, domain.Episode{
			SeasonNumber:  sn,
			EpisodeNumber: ep.EpisodeNumber,
			Title:         strings.TrimSpace(ep.Name),
			Overview:      strings.TrimSpace(ep.Overview),
			AirDate:       strings.TrimSpace(ep.AirDate),
			AirDateUTC:    parseTMDBDate(ep.AirDate),
			Runtime:       ep.Runtime,
			Monitored:     sn > 0,
		})
	}
	return out, nil
}

func (c *TMDBTVClient) mapSummarySeries(r tmdbTVSummary) domain.Series {
	firstAired := parseTMDBDate(r.FirstAirDate)
	year := parseReleaseYear(r.FirstAirDate)
	if year == 0 && firstAired != nil {
		year = firstAired.Year()
	}

	var rating *domain.Rating
	if r.VoteCount > 0 || r.VoteAverage > 0 {
		rating = &domain.Rating{
			Value: r.VoteAverage,
			Votes: r.VoteCount,
			Type:  domain.RatingTypeUser,
		}
	}

	status := domain.SeriesStatusContinuing
	if firstAired != nil && firstAired.After(c.client.nowFn().UTC()) {
		status = domain.SeriesStatusUpcoming
	}

	title := strings.TrimSpace(r.Name)
	return domain.Series{
		TMDBID:           r.ID,
		Title:            title,
		OriginalTitle:    strings.TrimSpace(r.OriginalName),
		SortTitle:        strings.ToLower(organizer.TitleThe(title)),
		CleanTitle:       parser.CleanMovieTitle(title),
		TitleSlug:        slugifyTitle(title),
		Year:             year,
		Overview:         strings.TrimSpace(r.Overview),
		Status:           status,
		SeriesType:       domain.SeriesTypeStandard,
		OriginalLanguage: mapISO6391(r.OriginalLanguage),
		Ratings:          domain.Ratings{TMDB: rating},
		Images:           c.client.buildImages(r.PosterPath, r.BackdropPath, nil),
		FirstAired:       firstAired,
	}
}

func (c *TMDBTVClient) mapDetailedSeries(raw tmdbTVDetails, knownTVDBID int) domain.Series {
	tvdbID := raw.ExternalIDs.TVDBID
	if tvdbID == 0 {
		tvdbID = knownTVDBID
	}
	imdbID := parser.NormalizeImdbID(strings.TrimSpace(raw.ExternalIDs.IMDbID))

	firstAired := parseTMDBDate(raw.FirstAirDate)
	year := parseReleaseYear(raw.FirstAirDate)
	if year == 0 && firstAired != nil {
		year = firstAired.Year()
	}

	runtime := 0
	if len(raw.EpisodeRunTime) > 0 {
		runtime = raw.EpisodeRunTime[0]
	}

	network := ""
	if len(raw.Networks) > 0 {
		network = strings.TrimSpace(raw.Networks[0].Name)
	}

	genres := make([]string, 0, len(raw.Genres))
	for _, g := range raw.Genres {
		if name := strings.TrimSpace(g.Name); name != "" {
			genres = append(genres, name)
		}
	}

	var tmdbRating *domain.Rating
	if raw.VoteCount > 0 || raw.VoteAverage > 0 {
		tmdbRating = &domain.Rating{
			Value: raw.VoteAverage,
			Votes: raw.VoteCount,
			Type:  domain.RatingTypeUser,
		}
	}

	seasons := make([]domain.Season, 0, len(raw.Seasons))
	for _, s := range raw.Seasons {
		seasons = append(seasons, domain.Season{
			SeasonNumber: s.SeasonNumber,
			Monitored:    s.SeasonNumber > 0,
		})
	}

	title := strings.TrimSpace(raw.Name)
	altTitles := extractTVAltTitles(title, raw.AlternativeTitles.Results)

	return domain.Series{
		TVDBID:           tvdbID,
		TMDBID:           raw.ID,
		IMDbID:           imdbID,
		Title:            title,
		OriginalTitle:    strings.TrimSpace(raw.OriginalName),
		SortTitle:        strings.ToLower(organizer.TitleThe(title)),
		CleanTitle:       parser.CleanMovieTitle(title),
		TitleSlug:        slugifyTitle(title),
		Year:             year,
		Overview:         strings.TrimSpace(raw.Overview),
		Runtime:          runtime,
		Network:          network,
		Certification:    pickTMDBTVContentRating(raw.ContentRatings.Results, c.client.country),
		Status:           mapTMDBTVStatus(raw.Status, firstAired, c.client.nowFn()),
		SeriesType:       domain.SeriesTypeStandard,
		OriginalLanguage: mapISO6391(raw.OriginalLanguage),
		Genres:           genres,
		Ratings:          domain.Ratings{TMDB: tmdbRating},
		Images:           c.client.buildImages(raw.PosterPath, raw.BackdropPath, &raw.Images),
		FirstAired:       firstAired,
		Seasons:          seasons,
		AlternateTitles:  altTitles,
	}
}

func mapTMDBTVStatus(rawStatus string, firstAired *time.Time, now time.Time) domain.SeriesStatus {
	switch strings.ToLower(strings.TrimSpace(rawStatus)) {
	case "ended", "canceled":
		return domain.SeriesStatusEnded
	case "planned", "in production":
		return domain.SeriesStatusUpcoming
	case "returning series", "pilot":
		return domain.SeriesStatusContinuing
	default:
		if firstAired != nil && firstAired.After(now.UTC()) {
			return domain.SeriesStatusUpcoming
		}
		return domain.SeriesStatusContinuing
	}
}

func pickTMDBTVContentRating(results []tmdbTVContentRating, country string) string {
	for _, r := range results {
		if strings.EqualFold(r.ISO3166_1, country) && strings.TrimSpace(r.Rating) != "" {
			return strings.TrimSpace(r.Rating)
		}
	}
	if !strings.EqualFold(country, "US") {
		for _, r := range results {
			if strings.EqualFold(r.ISO3166_1, "US") && strings.TrimSpace(r.Rating) != "" {
				return strings.TrimSpace(r.Rating)
			}
		}
	}
	for _, r := range results {
		if strings.TrimSpace(r.Rating) != "" {
			return strings.TrimSpace(r.Rating)
		}
	}
	return ""
}

func extractTVAltTitles(primaryTitle string, alts []tmdbAlternativeTitle) []domain.SeriesAltTitle {
	if len(alts) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(alts)+1)
	if p := strings.TrimSpace(primaryTitle); p != "" {
		seen[strings.ToLower(p)] = struct{}{}
	}
	var out []domain.SeriesAltTitle
	for _, at := range alts {
		trimmed := strings.TrimSpace(at.Title)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, domain.SeriesAltTitle{
			Title:      trimmed,
			CleanTitle: parser.CleanMovieTitle(trimmed),
		})
	}
	return out
}

type tmdbTVSearchResponse struct {
	Results []tmdbTVSummary `json:"results"`
}

type tmdbTVFindResponse struct {
	TVResults []tmdbTVSummary `json:"tv_results"`
}

type tmdbTVSummary struct {
	ID               int     `json:"id"`
	Name             string  `json:"name"`
	OriginalName     string  `json:"original_name"`
	OriginalLanguage string  `json:"original_language"`
	Overview         string  `json:"overview"`
	FirstAirDate     string  `json:"first_air_date"`
	PosterPath       string  `json:"poster_path"`
	BackdropPath     string  `json:"backdrop_path"`
	Popularity       float64 `json:"popularity"`
	VoteAverage      float64 `json:"vote_average"`
	VoteCount        int     `json:"vote_count"`
}

type tmdbTVDetails struct {
	ID                int                     `json:"id"`
	Name              string                  `json:"name"`
	OriginalName      string                  `json:"original_name"`
	OriginalLanguage  string                  `json:"original_language"`
	Overview          string                  `json:"overview"`
	FirstAirDate      string                  `json:"first_air_date"`
	LastAirDate       string                  `json:"last_air_date"`
	Status            string                  `json:"status"`
	EpisodeRunTime    []int                   `json:"episode_run_time"`
	PosterPath        string                  `json:"poster_path"`
	BackdropPath      string                  `json:"backdrop_path"`
	VoteAverage       float64                 `json:"vote_average"`
	VoteCount         int                     `json:"vote_count"`
	Genres            []tmdbNamedEntity       `json:"genres"`
	Networks          []tmdbNamedEntity       `json:"networks"`
	Seasons           []tmdbTVSeasonSummary   `json:"seasons"`
	ExternalIDs       tmdbTVExternalIDs       `json:"external_ids"`
	ContentRatings    tmdbTVContentRatings    `json:"content_ratings"`
	AlternativeTitles tmdbTVAlternativeTitles `json:"alternative_titles"`
	Images            tmdbImages              `json:"images"`
}

type tmdbTVSeasonSummary struct {
	SeasonNumber int `json:"season_number"`
}

type tmdbTVExternalIDs struct {
	IMDbID string `json:"imdb_id"`
	TVDBID int    `json:"tvdb_id"`
}

type tmdbTVContentRatings struct {
	Results []tmdbTVContentRating `json:"results"`
}

type tmdbTVContentRating struct {
	ISO3166_1 string `json:"iso_3166_1"`
	Rating    string `json:"rating"`
}

type tmdbTVAlternativeTitles struct {
	Results []tmdbAlternativeTitle `json:"results"`
}

type tmdbTVSeasonDetails struct {
	SeasonNumber int             `json:"season_number"`
	Episodes     []tmdbTVEpisode `json:"episodes"`
}

type tmdbTVEpisode struct {
	ID            int    `json:"id"`
	Name          string `json:"name"`
	Overview      string `json:"overview"`
	AirDate       string `json:"air_date"`
	SeasonNumber  int    `json:"season_number"`
	EpisodeNumber int    `json:"episode_number"`
	Runtime       int    `json:"runtime"`
}
