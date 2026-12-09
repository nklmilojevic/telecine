package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
)

const (
	// DefaultTMDBBaseURL is the official TMDB v3 API base URL.
	DefaultTMDBBaseURL = "https://api.themoviedb.org/3"
	// DefaultTMDBImageBaseURL is the base URL for TMDB original-resolution artwork.
	DefaultTMDBImageBaseURL = "https://image.tmdb.org/t/p/original"

	defaultTMDBTimeout  = 15 * time.Second
	defaultMaxRetries   = 3
	defaultRetryDelay   = 150 * time.Millisecond
	maxTMDBResponseSize = 8 << 20 // 8 MiB
)

var trailingYearPattern = regexp.MustCompile(`^(.+?)\s+\(?((?:18|19|20)\d{2})\)?$`)

// TMDBConfig configures TMDBClient.
type TMDBConfig struct {
	BaseURL         string
	ImageBaseURL    string
	APIKey          string
	ReadAccessToken string
	Language        string
	Country         string
	HTTPClient      *http.Client
	RateLimiter     *RateLimiter
	Redactor        *config.Redactor
	MaxRetries      int
	Now             func() time.Time
}

// TMDBClient implements Provider directly against TMDB v3.
type TMDBClient struct {
	baseURL         string
	imageBaseURL    string
	apiKey          string
	readAccessToken string
	language        string
	country         string
	httpClient      *http.Client
	limiter         *RateLimiter
	redactor        *config.Redactor
	ownRedactor     *config.Redactor
	maxRetries      int
	nowFn           func() time.Time
}

// NewTMDBClient constructs a TMDB v3 metadata provider.
func NewTMDBClient(cfg TMDBConfig) *TMDBClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultTMDBBaseURL
	}
	imageBase := strings.TrimRight(strings.TrimSpace(cfg.ImageBaseURL), "/")
	if imageBase == "" {
		imageBase = DefaultTMDBImageBaseURL
	}
	lang := strings.TrimSpace(cfg.Language)
	if lang == "" {
		lang = "en-US"
	}
	country := strings.ToUpper(strings.TrimSpace(cfg.Country))
	if country == "" {
		country = "US"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTMDBTimeout}
	}
	limiter := cfg.RateLimiter
	if limiter == nil {
		limiter = NewRateLimiter(defaultRequestsPerSecond, 0)
	}
	maxRetries := cfg.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxRetries
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	secrets := make([]string, 0, 2)
	if cfg.APIKey != "" {
		secrets = append(secrets, cfg.APIKey)
	}
	if cfg.ReadAccessToken != "" {
		secrets = append(secrets, cfg.ReadAccessToken)
	}
	baseRedactor := cfg.Redactor
	if baseRedactor == nil {
		baseRedactor = config.NewRedactor()
	}

	return &TMDBClient{
		baseURL:         baseURL,
		imageBaseURL:    imageBase,
		apiKey:          cfg.APIKey,
		readAccessToken: cfg.ReadAccessToken,
		language:        lang,
		country:         country,
		httpClient:      httpClient,
		limiter:         limiter,
		redactor:        baseRedactor,
		ownRedactor:     config.NewRedactor(secrets...),
		maxRetries:      maxRetries,
		nowFn:           nowFn,
	}
}

func (c *TMDBClient) redactString(s string) string {
	out := c.redactor.RedactString(s)
	return c.ownRedactor.RedactString(out)
}

func (c *TMDBClient) wrapErr(err error) error {
	if err == nil {
		return nil
	}
	msg := c.redactString(err.Error())
	switch {
	case errors.Is(err, ErrNotFound):
		return fmt.Errorf("%w: %s", ErrNotFound, msg)
	case errors.Is(err, ErrUnauthorized):
		return fmt.Errorf("%w: %s", ErrUnauthorized, msg)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return errors.New(msg)
	}
}

// Search queries TMDB /search/movie, extracting a trailing 4-digit year when present.
func (c *TMDBClient) Search(ctx context.Context, query string) ([]domain.Movie, error) {
	qText, year := splitSearchQueryYear(query, c.nowFn().Year()+5)
	if qText == "" {
		return nil, nil
	}

	params := url.Values{}
	params.Set("query", qText)
	params.Set("language", c.language)
	params.Set("include_adult", "false")
	if year > 0 {
		params.Set("year", strconv.Itoa(year))
	}

	body, _, _, err := c.doGet(ctx, "/search/movie", params, "")
	if err != nil {
		return nil, err
	}

	var resp tmdbSearchResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, c.wrapErr(fmt.Errorf("decode tmdb search response: %w", err))
	}

	movies := make([]domain.Movie, 0, len(resp.Results))
	for _, r := range resp.Results {
		movies = append(movies, c.mapSummaryMovie(r))
	}
	return movies, nil
}

// LookupTMDB fetches full movie details from TMDB in a single append_to_response request.
func (c *TMDBClient) LookupTMDB(ctx context.Context, tmdbID int) (*domain.Movie, error) {
	movie, _, _, err := c.LookupTMDBConditional(ctx, tmdbID, "")
	return movie, err
}

// LookupTMDBConditional fetches movie details with optional ETag If-None-Match validation.
func (c *TMDBClient) LookupTMDBConditional(ctx context.Context, tmdbID int, etag string) (*domain.Movie, string, bool, error) {
	if tmdbID <= 0 {
		return nil, "", false, fmt.Errorf("%w: invalid tmdb id %d", ErrNotFound, tmdbID)
	}

	params := url.Values{}
	params.Set("append_to_response", "alternative_titles,external_ids,release_dates,images,translations")
	params.Set("language", c.language)

	path := fmt.Sprintf("/movie/%d", tmdbID)
	body, respETag, notModified, err := c.doGet(ctx, path, params, etag)
	if err != nil {
		return nil, "", false, err
	}
	if notModified {
		return nil, respETag, true, nil
	}

	var raw tmdbMovieDetails
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, "", false, c.wrapErr(fmt.Errorf("decode tmdb movie %d: %w", tmdbID, err))
	}
	if raw.ID == 0 {
		return nil, "", false, fmt.Errorf("%w: tmdb movie %d", ErrNotFound, tmdbID)
	}

	movie := c.mapDetailedMovie(raw)
	return &movie, respETag, false, nil
}

// LookupIMDB resolves an IMDb ID via /find/{imdb_id} and returns full TMDB movie details.
func (c *TMDBClient) LookupIMDB(ctx context.Context, imdbID string) (*domain.Movie, error) {
	normalized := parser.NormalizeImdbID(strings.TrimSpace(imdbID))
	if normalized == "" {
		return nil, fmt.Errorf("%w: invalid imdb id %q", ErrNotFound, imdbID)
	}

	params := url.Values{}
	params.Set("external_source", "imdb_id")

	body, _, _, err := c.doGet(ctx, "/find/"+url.PathEscape(normalized), params, "")
	if err != nil {
		return nil, err
	}

	var resp tmdbFindResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, c.wrapErr(fmt.Errorf("decode tmdb find response: %w", err))
	}
	if len(resp.MovieResults) == 0 || resp.MovieResults[0].ID <= 0 {
		return nil, fmt.Errorf("%w: imdb id %s", ErrNotFound, normalized)
	}

	return c.LookupTMDB(ctx, resp.MovieResults[0].ID)
}

// Collection fetches TMDB collection metadata and member movie summaries.
func (c *TMDBClient) Collection(ctx context.Context, collectionID int) (*domain.Collection, error) {
	if collectionID <= 0 {
		return nil, fmt.Errorf("%w: invalid collection id %d", ErrNotFound, collectionID)
	}

	params := url.Values{}
	params.Set("language", c.language)

	body, _, _, err := c.doGet(ctx, fmt.Sprintf("/collection/%d", collectionID), params, "")
	if err != nil {
		return nil, err
	}

	var raw tmdbCollectionResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, c.wrapErr(fmt.Errorf("decode tmdb collection %d: %w", collectionID, err))
	}
	if raw.ID == 0 {
		return nil, fmt.Errorf("%w: collection %d", ErrNotFound, collectionID)
	}

	col := &domain.Collection{
		TMDBID:     raw.ID,
		Title:      raw.Name,
		CleanTitle: parser.CleanMovieTitle(raw.Name),
		SortTitle:  strings.ToLower(organizer.TitleThe(raw.Name)),
		Overview:   raw.Overview,
		Images:     c.buildImages(raw.PosterPath, raw.BackdropPath, nil),
	}
	if len(raw.Parts) > 0 {
		col.Movies = make([]domain.Movie, 0, len(raw.Parts))
		for _, part := range raw.Parts {
			col.Movies = append(col.Movies, c.mapSummaryMovie(part))
		}
	}
	return col, nil
}

func (c *TMDBClient) doGet(ctx context.Context, path string, query url.Values, ifNoneMatch string) ([]byte, string, bool, error) {
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, "", false, c.wrapErr(err)
		}

		req, err := c.newRequest(ctx, path, query, ifNoneMatch)
		if err != nil {
			return nil, "", false, c.wrapErr(err)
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
				return nil, "", false, c.wrapErr(fmt.Errorf("tmdb rate limit exceeded (HTTP 429) on %s", path))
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
			return nil, "", false, c.wrapErr(fmt.Errorf("read tmdb response: %w", readErr))
		}

		switch resp.StatusCode {
		case http.StatusOK:
			return body, respETag, false, nil
		case http.StatusNotFound:
			return nil, "", false, fmt.Errorf("%w: tmdb HTTP 404 for %s", ErrNotFound, path)
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, "", false, fmt.Errorf("%w: tmdb HTTP %d for %s", ErrUnauthorized, resp.StatusCode, path)
		default:
			return nil, "", false, c.wrapErr(fmt.Errorf("tmdb HTTP %d for %s: %s", resp.StatusCode, path, strings.TrimSpace(string(body))))
		}
	}

	return nil, "", false, c.wrapErr(fmt.Errorf("tmdb request exhausted retries for %s", path))
}

func (c *TMDBClient) newRequest(ctx context.Context, path string, query url.Values, ifNoneMatch string) (*http.Request, error) {
	params := url.Values{}
	for k, vals := range query {
		for _, v := range vals {
			params.Add(k, v)
		}
	}

	bearer := strings.TrimSpace(c.readAccessToken)
	apiKey := strings.TrimSpace(c.apiKey)
	if bearer == "" && strings.Count(apiKey, ".") >= 2 {
		// TMDB v4/v3 read access tokens are JWTs (header.payload.signature).
		bearer = apiKey
		apiKey = ""
	}
	if apiKey != "" {
		params.Set("api_key", apiKey)
	}

	target := c.baseURL + path
	if encoded := params.Encode(); encoded != "" {
		target += "?" + encoded
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	return req, nil
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultRetryDelay
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := t.Sub(now)
		if d < 0 {
			return 0
		}
		return d
	}
	return defaultRetryDelay
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func splitSearchQueryYear(query string, maxYear int) (string, int) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return "", 0
	}
	m := trailingYearPattern.FindStringSubmatch(trimmed)
	if len(m) != 3 {
		return trimmed, 0
	}
	title := strings.TrimSpace(m[1])
	year, err := strconv.Atoi(m[2])
	if err != nil || title == "" || year < 1888 || year > maxYear {
		return trimmed, 0
	}
	return title, year
}

func (c *TMDBClient) mapSummaryMovie(r tmdbMovieSummary) domain.Movie {
	year := parseReleaseYear(r.ReleaseDate)
	lang := mapISO6391(r.OriginalLanguage)
	inCinemas := parseTMDBDate(r.ReleaseDate)
	status := computeTMDBStatus(inCinemas, nil, nil, "", c.nowFn())

	var rating *domain.Rating
	if r.VoteCount > 0 || r.VoteAverage > 0 {
		rating = &domain.Rating{
			Value: r.VoteAverage,
			Votes: r.VoteCount,
			Type:  domain.RatingTypeUser,
		}
	}

	return domain.Movie{
		TMDBID:           r.ID,
		Title:            r.Title,
		OriginalTitle:    r.OriginalTitle,
		SortTitle:        strings.ToLower(organizer.TitleThe(r.Title)),
		CleanTitle:       parser.CleanMovieTitle(r.Title),
		Year:             year,
		Overview:         r.Overview,
		Status:           status,
		OriginalLanguage: lang,
		Popularity:       r.Popularity,
		Ratings:          domain.Ratings{TMDB: rating},
		Images:           c.buildImages(r.PosterPath, r.BackdropPath, nil),
		InCinemas:        inCinemas,
	}
}

func (c *TMDBClient) mapDetailedMovie(raw tmdbMovieDetails) domain.Movie {
	imdbID := strings.TrimSpace(raw.IMDbID)
	if imdbID == "" {
		imdbID = strings.TrimSpace(raw.ExternalIDs.IMDbID)
	}
	if norm := parser.NormalizeImdbID(imdbID); norm != "" {
		imdbID = norm
	}

	year := parseReleaseYear(raw.ReleaseDate)
	inCinemas, digitalRelease, physicalRelease, cert := extractReleaseInfo(raw.ReleaseDates.Results, c.country)
	if inCinemas == nil {
		inCinemas = parseTMDBDate(raw.ReleaseDate)
	}
	if year == 0 && inCinemas != nil {
		year = inCinemas.Year()
	}

	genres := make([]string, 0, len(raw.Genres))
	for _, g := range raw.Genres {
		if name := strings.TrimSpace(g.Name); name != "" {
			genres = append(genres, name)
		}
	}

	studio := ""
	if len(raw.ProductionCompanies) > 0 {
		studio = strings.TrimSpace(raw.ProductionCompanies[0].Name)
	}

	var col *domain.Collection
	if raw.BelongsToCollection != nil && raw.BelongsToCollection.ID > 0 {
		col = &domain.Collection{
			TMDBID:     raw.BelongsToCollection.ID,
			Title:      raw.BelongsToCollection.Name,
			CleanTitle: parser.CleanMovieTitle(raw.BelongsToCollection.Name),
			SortTitle:  strings.ToLower(organizer.TitleThe(raw.BelongsToCollection.Name)),
			Images:     c.buildImages(raw.BelongsToCollection.PosterPath, raw.BelongsToCollection.BackdropPath, nil),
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

	status := computeTMDBStatus(inCinemas, digitalRelease, physicalRelease, raw.Status, c.nowFn())
	altTitles := extractAltTitles(raw.Title, raw.AlternativeTitles.Titles, raw.Translations.Translations)

	return domain.Movie{
		TMDBID:           raw.ID,
		IMDbID:           imdbID,
		Title:            raw.Title,
		OriginalTitle:    raw.OriginalTitle,
		SortTitle:        strings.ToLower(organizer.TitleThe(raw.Title)),
		CleanTitle:       parser.CleanMovieTitle(raw.Title),
		Year:             year,
		Overview:         raw.Overview,
		Runtime:          raw.Runtime,
		Status:           status,
		Collection:       col,
		OriginalLanguage: mapISO6391(raw.OriginalLanguage),
		Genres:           genres,
		Certification:    cert,
		Studio:           studio,
		Website:          strings.TrimSpace(raw.Homepage),
		Popularity:       raw.Popularity,
		Ratings:          domain.Ratings{TMDB: tmdbRating},
		Images:           c.buildImages(raw.PosterPath, raw.BackdropPath, &raw.Images),
		AlternateTitles:  altTitles,
		InCinemas:        inCinemas,
		DigitalRelease:   digitalRelease,
		PhysicalRelease:  physicalRelease,
	}
}

func mapISO6391(code string) domain.Language {
	if lang, ok := domain.LanguageByISO6391(code); ok {
		return lang
	}
	return domain.LanguageUnknown
}

func parseReleaseYear(releaseDate string) int {
	releaseDate = strings.TrimSpace(releaseDate)
	if len(releaseDate) < 4 {
		return 0
	}
	y, err := strconv.Atoi(releaseDate[:4])
	if err != nil || y < 1800 {
		return 0
	}
	return y
}

func parseTMDBDate(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			utc := t.UTC()
			return &utc
		}
	}
	return nil
}

func (c *TMDBClient) buildImages(posterPath, backdropPath string, gallery *tmdbImages) []domain.Image {
	if posterPath == "" && gallery != nil && len(gallery.Posters) > 0 {
		posterPath = gallery.Posters[0].FilePath
	}
	if backdropPath == "" && gallery != nil && len(gallery.Backdrops) > 0 {
		backdropPath = gallery.Backdrops[0].FilePath
	}

	var images []domain.Image
	if poster := strings.TrimSpace(posterPath); poster != "" {
		u := c.fullImageURL(poster)
		images = append(images, domain.Image{
			CoverType: domain.ImageTypePoster,
			URL:       u,
			RemoteURL: u,
		})
	}
	if backdrop := strings.TrimSpace(backdropPath); backdrop != "" {
		u := c.fullImageURL(backdrop)
		images = append(images, domain.Image{
			CoverType: domain.ImageTypeFanart,
			URL:       u,
			RemoteURL: u,
		})
	}
	return images
}

func (c *TMDBClient) fullImageURL(filePath string) string {
	if strings.HasPrefix(filePath, "http://") || strings.HasPrefix(filePath, "https://") {
		return filePath
	}
	if !strings.HasPrefix(filePath, "/") {
		filePath = "/" + filePath
	}
	return c.imageBaseURL + filePath
}

func extractReleaseInfo(results []tmdbCountryReleaseDates, country string) (inCinemas, digital, physical *time.Time, certification string) {
	if len(results) == 0 {
		return nil, nil, nil, ""
	}

	certification = findCertification(results, country)
	if certification == "" && !strings.EqualFold(country, "US") {
		certification = findCertification(results, "US")
	}

	inCinemas = findReleaseDate(results, country, 2, 3)
	digital = findReleaseDate(results, country, 4)
	physical = findReleaseDate(results, country, 5)
	return inCinemas, digital, physical, certification
}

func findCertification(results []tmdbCountryReleaseDates, country string) string {
	for _, entry := range results {
		if !strings.EqualFold(entry.ISO3166_1, country) {
			continue
		}
		dates := make([]tmdbReleaseDateItem, len(entry.ReleaseDates))
		copy(dates, entry.ReleaseDates)
		sort.SliceStable(dates, func(i, j int) bool {
			return releasePriority(dates[i].Type) < releasePriority(dates[j].Type)
		})
		for _, rd := range dates {
			if cert := strings.TrimSpace(rd.Certification); cert != "" {
				return cert
			}
		}
	}
	return ""
}

func releasePriority(releaseType int) int {
	switch releaseType {
	case 3: // Theatrical
		return 0
	case 2: // Theatrical limited
		return 1
	case 4: // Digital
		return 2
	case 5: // Physical
		return 3
	case 1: // Premiere
		return 4
	default:
		return 5
	}
}

func findReleaseDate(results []tmdbCountryReleaseDates, country string, types ...int) *time.Time {
	typeSet := make(map[int]struct{}, len(types))
	for _, t := range types {
		typeSet[t] = struct{}{}
	}

	if d := earliestDateForCountry(results, country, typeSet); d != nil {
		return d
	}
	if !strings.EqualFold(country, "US") {
		if d := earliestDateForCountry(results, "US", typeSet); d != nil {
			return d
		}
	}
	return earliestDateAnyCountry(results, typeSet)
}

func earliestDateForCountry(results []tmdbCountryReleaseDates, country string, types map[int]struct{}) *time.Time {
	var best *time.Time
	for _, entry := range results {
		if !strings.EqualFold(entry.ISO3166_1, country) {
			continue
		}
		for _, rd := range entry.ReleaseDates {
			if _, ok := types[rd.Type]; !ok {
				continue
			}
			parsed := parseTMDBDate(rd.ReleaseDate)
			if parsed == nil {
				continue
			}
			if best == nil || parsed.Before(*best) {
				best = parsed
			}
		}
	}
	return best
}

func earliestDateAnyCountry(results []tmdbCountryReleaseDates, types map[int]struct{}) *time.Time {
	var best *time.Time
	for _, entry := range results {
		for _, rd := range entry.ReleaseDates {
			if _, ok := types[rd.Type]; !ok {
				continue
			}
			parsed := parseTMDBDate(rd.ReleaseDate)
			if parsed == nil {
				continue
			}
			if best == nil || parsed.Before(*best) {
				best = parsed
			}
		}
	}
	return best
}

func computeTMDBStatus(inCinemas, digital, physical *time.Time, tmdbStatus string, now time.Time) domain.MovieStatus {
	utcNow := now.UTC()
	if (digital != nil && !digital.After(utcNow)) || (physical != nil && !physical.After(utcNow)) {
		return domain.MovieStatusReleased
	}
	if inCinemas != nil && !inCinemas.After(utcNow) {
		return domain.MovieStatusInCinemas
	}
	if inCinemas != nil || digital != nil || physical != nil {
		return domain.MovieStatusAnnounced
	}
	switch strings.ToLower(strings.TrimSpace(tmdbStatus)) {
	case "released":
		return domain.MovieStatusReleased
	case "in production", "post production", "planned":
		return domain.MovieStatusAnnounced
	default:
		return domain.MovieStatusTBA
	}
}

func extractAltTitles(primaryTitle string, altTitles []tmdbAlternativeTitle, translations []tmdbTranslation) []domain.MovieAltTitle {
	seen := make(map[string]struct{})
	if p := strings.TrimSpace(primaryTitle); p != "" {
		seen[strings.ToLower(p)] = struct{}{}
	}

	var out []domain.MovieAltTitle
	appendTitle := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		out = append(out, domain.MovieAltTitle{
			SourceType: domain.AltTitleSourceTMDB,
			Title:      trimmed,
			CleanTitle: parser.CleanMovieTitle(trimmed),
		})
	}

	for _, at := range altTitles {
		appendTitle(at.Title)
	}
	for _, tr := range translations {
		appendTitle(tr.Data.Title)
	}
	return out
}

type tmdbSearchResponse struct {
	Results []tmdbMovieSummary `json:"results"`
}

type tmdbFindResponse struct {
	MovieResults []tmdbMovieSummary `json:"movie_results"`
}

type tmdbMovieSummary struct {
	ID               int     `json:"id"`
	Title            string  `json:"title"`
	OriginalTitle    string  `json:"original_title"`
	OriginalLanguage string  `json:"original_language"`
	Overview         string  `json:"overview"`
	ReleaseDate      string  `json:"release_date"`
	PosterPath       string  `json:"poster_path"`
	BackdropPath     string  `json:"backdrop_path"`
	Popularity       float64 `json:"popularity"`
	VoteAverage      float64 `json:"vote_average"`
	VoteCount        int     `json:"vote_count"`
}

type tmdbMovieDetails struct {
	ID                  int                      `json:"id"`
	IMDbID              string                   `json:"imdb_id"`
	Title               string                   `json:"title"`
	OriginalTitle       string                   `json:"original_title"`
	OriginalLanguage    string                   `json:"original_language"`
	Overview            string                   `json:"overview"`
	ReleaseDate         string                   `json:"release_date"`
	Runtime             int                      `json:"runtime"`
	Status              string                   `json:"status"`
	Homepage            string                   `json:"homepage"`
	PosterPath          string                   `json:"poster_path"`
	BackdropPath        string                   `json:"backdrop_path"`
	Popularity          float64                  `json:"popularity"`
	VoteAverage         float64                  `json:"vote_average"`
	VoteCount           int                      `json:"vote_count"`
	Genres              []tmdbNamedEntity        `json:"genres"`
	ProductionCompanies []tmdbNamedEntity        `json:"production_companies"`
	BelongsToCollection *tmdbBelongsToCollection `json:"belongs_to_collection"`
	AlternativeTitles   tmdbAlternativeTitles    `json:"alternative_titles"`
	ExternalIDs         tmdbExternalIDs          `json:"external_ids"`
	ReleaseDates        tmdbReleaseDates         `json:"release_dates"`
	Images              tmdbImages               `json:"images"`
	Translations        tmdbTranslations         `json:"translations"`
}

type tmdbNamedEntity struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type tmdbBelongsToCollection struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	PosterPath   string `json:"poster_path"`
	BackdropPath string `json:"backdrop_path"`
}

type tmdbAlternativeTitles struct {
	Titles []tmdbAlternativeTitle `json:"titles"`
}

type tmdbAlternativeTitle struct {
	ISO3166_1 string `json:"iso_3166_1"`
	Title     string `json:"title"`
	Type      string `json:"type"`
}

type tmdbExternalIDs struct {
	IMDbID string `json:"imdb_id"`
}

type tmdbReleaseDates struct {
	Results []tmdbCountryReleaseDates `json:"results"`
}

type tmdbCountryReleaseDates struct {
	ISO3166_1    string                `json:"iso_3166_1"`
	ReleaseDates []tmdbReleaseDateItem `json:"release_dates"`
}

type tmdbReleaseDateItem struct {
	Certification string `json:"certification"`
	ISO639_1      string `json:"iso_639_1"`
	ReleaseDate   string `json:"release_date"`
	Type          int    `json:"type"`
}

type tmdbImages struct {
	Posters   []tmdbImageItem `json:"posters"`
	Backdrops []tmdbImageItem `json:"backdrops"`
}

type tmdbImageItem struct {
	FilePath string `json:"file_path"`
}

type tmdbTranslations struct {
	Translations []tmdbTranslation `json:"translations"`
}

type tmdbTranslation struct {
	ISO3166_1 string              `json:"iso_3166_1"`
	ISO639_1  string              `json:"iso_639_1"`
	Data      tmdbTranslationData `json:"data"`
}

type tmdbTranslationData struct {
	Title    string `json:"title"`
	Overview string `json:"overview"`
}

type tmdbCollectionResponse struct {
	ID           int                `json:"id"`
	Name         string             `json:"name"`
	Overview     string             `json:"overview"`
	PosterPath   string             `json:"poster_path"`
	BackdropPath string             `json:"backdrop_path"`
	Parts        []tmdbMovieSummary `json:"parts"`
}
