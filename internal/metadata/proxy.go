package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// DefaultRadarrProxyBaseURL is the Radarr metadata proxy endpoint used by default when no TMDB API key is configured.
const DefaultRadarrProxyBaseURL = "https://api.radarr.video/v1"

// RadarrProxyConfig configures the RadarrAPI.TMDB-compatible proxy provider.
type RadarrProxyConfig struct {
	Enabled     bool
	BaseURL     string
	Country     string
	HTTPClient  *http.Client
	RateLimiter *RateLimiter
	Redactor    *config.Redactor
	Now         func() time.Time
}

// RadarrProxyProvider implements Provider against a RadarrAPI.TMDB-compatible endpoint
// such as https://api.radarr.video/v1 or a self-hosted proxy.
type RadarrProxyProvider struct {
	baseURL    string
	country    string
	httpClient *http.Client
	limiter    *RateLimiter
	redactor   *config.Redactor
	nowFn      func() time.Time
}

// NewRadarrProxyProvider validates and constructs a RadarrProxyProvider.
func NewRadarrProxyProvider(cfg RadarrProxyConfig) (*RadarrProxyProvider, error) {
	if !cfg.Enabled {
		return nil, ErrProxyDisabled
	}

	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		return nil, fmt.Errorf("%w: base_url is required", ErrProxyDisabled)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("%w: invalid proxy base_url", ErrProxyDisabled)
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
	redactor := cfg.Redactor
	if redactor == nil {
		redactor = config.NewRedactor()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	return &RadarrProxyProvider{
		baseURL:    strings.TrimRight(rawURL, "/"),
		country:    country,
		httpClient: httpClient,
		limiter:    limiter,
		redactor:   redactor,
		nowFn:      nowFn,
	}, nil
}

// Search queries the proxy's /search endpoint (falling back to /movie/search on 404).
func (p *RadarrProxyProvider) Search(ctx context.Context, query string) ([]domain.Movie, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}

	params := url.Values{}
	params.Set("q", trimmed)
	body, err := p.doGet(ctx, "/search", params)
	if errors.Is(err, ErrNotFound) {
		body, err = p.doGet(ctx, "/movie/search", params)
	}
	if err != nil {
		return nil, err
	}

	var raw []radarrProxyMovie
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode radarr_proxy search: %w", err)
	}

	out := make([]domain.Movie, 0, len(raw))
	for _, item := range raw {
		out = append(out, p.mapMovie(item))
	}
	return out, nil
}

// LookupTMDB queries the proxy's /movie/{tmdbId} endpoint.
func (p *RadarrProxyProvider) LookupTMDB(ctx context.Context, tmdbID int) (*domain.Movie, error) {
	if tmdbID <= 0 {
		return nil, fmt.Errorf("%w: invalid tmdb id %d", ErrNotFound, tmdbID)
	}
	body, err := p.doGet(ctx, fmt.Sprintf("/movie/%d", tmdbID), nil)
	if err != nil {
		return nil, err
	}

	var raw radarrProxyMovie
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode radarr_proxy movie %d: %w", tmdbID, err)
	}
	if raw.TMDBID == 0 {
		return nil, fmt.Errorf("%w: tmdb id %d", ErrNotFound, tmdbID)
	}
	movie := p.mapMovie(raw)
	return &movie, nil
}

// LookupIMDB queries the proxy's /movie/imdb/{imdbId} endpoint.
// api.radarr.video returns a JSON array; custom proxies may return a single object.
func (p *RadarrProxyProvider) LookupIMDB(ctx context.Context, imdbID string) (*domain.Movie, error) {
	normalized := parser.NormalizeImdbID(strings.TrimSpace(imdbID))
	if normalized == "" {
		return nil, fmt.Errorf("%w: invalid imdb id %q", ErrNotFound, imdbID)
	}
	body, err := p.doGet(ctx, "/movie/imdb/"+url.PathEscape(normalized), nil)
	if err != nil {
		return nil, err
	}

	trimmed := strings.TrimSpace(string(body))
	var raw radarrProxyMovie
	if strings.HasPrefix(trimmed, "[") {
		var list []radarrProxyMovie
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("decode radarr_proxy imdb %s: %w", normalized, err)
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("%w: imdb id %s", ErrNotFound, normalized)
		}
		raw = list[0]
	} else {
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("decode radarr_proxy imdb %s: %w", normalized, err)
		}
	}
	if raw.TMDBID == 0 {
		return nil, fmt.Errorf("%w: imdb id %s", ErrNotFound, normalized)
	}
	movie := p.mapMovie(raw)
	return &movie, nil
}

// Collection queries the proxy's /movie/collection/{collectionId} endpoint (falling back to /collection/{collectionId}).
func (p *RadarrProxyProvider) Collection(ctx context.Context, collectionID int) (*domain.Collection, error) {
	if collectionID <= 0 {
		return nil, fmt.Errorf("%w: invalid collection id %d", ErrNotFound, collectionID)
	}
	body, err := p.doGet(ctx, fmt.Sprintf("/movie/collection/%d", collectionID), nil)
	if errors.Is(err, ErrNotFound) {
		body, err = p.doGet(ctx, fmt.Sprintf("/collection/%d", collectionID), nil)
	}
	if err != nil {
		return nil, err
	}

	var raw radarrProxyCollection
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode radarr_proxy collection %d: %w", collectionID, err)
	}
	title := strings.TrimSpace(raw.Title)
	if title == "" {
		title = strings.TrimSpace(raw.Name)
	}
	if raw.TMDBID == 0 && title == "" {
		return nil, fmt.Errorf("%w: collection %d", ErrNotFound, collectionID)
	}

	col := &domain.Collection{
		TMDBID:     raw.TMDBID,
		Title:      title,
		CleanTitle: parser.CleanMovieTitle(title),
		SortTitle:  strings.ToLower(organizer.TitleThe(title)),
		Overview:   raw.Overview,
		Images:     normalizeProxyImages(raw.Images),
	}
	parts := raw.Movies
	if len(parts) == 0 {
		parts = raw.Parts
	}
	if len(parts) > 0 {
		col.Movies = make([]domain.Movie, 0, len(parts))
		for _, m := range parts {
			col.Movies = append(col.Movies, p.mapMovie(m))
		}
	}
	return col, nil
}

func (p *RadarrProxyProvider) doGet(ctx context.Context, path string, query url.Values) ([]byte, error) {
	if err := p.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	target := p.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, p.redactor.RedactError(err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Telecine/1.0")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, p.redactor.RedactError(err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTMDBResponseSize))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, p.redactor.RedactError(readErr)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return body, nil
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w: radarr_proxy HTTP 404 for %s", ErrNotFound, path)
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%w: radarr_proxy HTTP %d for %s", ErrUnauthorized, resp.StatusCode, path)
	default:
		return nil, errors.New(p.redactor.RedactString(fmt.Sprintf("radarr_proxy HTTP %d for %s", resp.StatusCode, path)))
	}
}

func (p *RadarrProxyProvider) mapMovie(raw radarrProxyMovie) domain.Movie {
	inCinemasRaw := raw.InCinemas
	if strings.TrimSpace(inCinemasRaw) == "" {
		inCinemasRaw = raw.InCinema
	}
	inCinemas := parseTMDBDate(inCinemasRaw)
	digital := parseTMDBDate(raw.DigitalRelease)
	physical := parseTMDBDate(raw.PhysicalRelease)

	lang := parseProxyLanguage(raw.OriginalLanguage)

	var col *domain.Collection
	if raw.Collection != nil && raw.Collection.TMDBID > 0 {
		colTitle := strings.TrimSpace(raw.Collection.Title)
		if colTitle == "" {
			colTitle = strings.TrimSpace(raw.Collection.Name)
		}
		col = &domain.Collection{
			TMDBID:     raw.Collection.TMDBID,
			Title:      colTitle,
			CleanTitle: parser.CleanMovieTitle(colTitle),
			SortTitle:  strings.ToLower(organizer.TitleThe(colTitle)),
			Overview:   raw.Collection.Overview,
			Images:     normalizeProxyImages(raw.Collection.Images),
		}
	}

	seenAlt := make(map[string]struct{})
	if primary := strings.TrimSpace(raw.Title); primary != "" {
		seenAlt[strings.ToLower(primary)] = struct{}{}
	}
	altTitles := make([]domain.MovieAltTitle, 0, len(raw.AlternativeTitles))
	appendAlt := func(title string) {
		trimmed := strings.TrimSpace(title)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, ok := seenAlt[key]; ok {
			return
		}
		seenAlt[key] = struct{}{}
		altTitles = append(altTitles, domain.MovieAltTitle{
			SourceType: domain.AltTitleSourceTMDB,
			Title:      trimmed,
			CleanTitle: parser.CleanMovieTitle(trimmed),
		})
	}
	for _, at := range raw.AlternativeTitles {
		appendAlt(at.Title)
	}
	overview := strings.TrimSpace(raw.Overview)
	for _, tr := range raw.Translations {
		appendAlt(tr.Title)
		if overview == "" && (strings.EqualFold(tr.Language, "en-US") || strings.EqualFold(tr.Language, "en")) && strings.TrimSpace(tr.Overview) != "" {
			overview = strings.TrimSpace(tr.Overview)
		}
	}

	cert := strings.TrimSpace(raw.Certification)
	if cert == "" && len(raw.Certifications) > 0 {
		cert = pickProxyCertification(raw.Certifications, p.country)
	}

	ratings := parseProxyRatings(raw.MovieRatings, raw.Ratings)

	year := raw.Year
	if year == 0 && inCinemas != nil {
		year = inCinemas.Year()
	}

	return domain.Movie{
		TMDBID:           raw.TMDBID,
		IMDbID:           parser.NormalizeImdbID(raw.IMDbID),
		Title:            raw.Title,
		OriginalTitle:    raw.OriginalTitle,
		SortTitle:        strings.ToLower(organizer.TitleThe(raw.Title)),
		CleanTitle:       parser.CleanMovieTitle(raw.Title),
		Year:             year,
		Overview:         overview,
		Runtime:          raw.Runtime,
		Status:           computeTMDBStatus(inCinemas, digital, physical, raw.Status, p.nowFn()),
		Collection:       col,
		OriginalLanguage: lang,
		Genres:           raw.Genres,
		Certification:    cert,
		Studio:           raw.Studio,
		Website:          raw.Website,
		YouTubeTrailerID: raw.YouTubeTrailerID,
		Popularity:       raw.Popularity,
		Ratings:          ratings,
		Images:           normalizeProxyImages(raw.Images),
		AlternateTitles:  altTitles,
		InCinemas:        inCinemas,
		DigitalRelease:   digital,
		PhysicalRelease:  physical,
	}
}

func parseProxyLanguage(raw json.RawMessage) domain.Language {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return domain.LanguageUnknown
	}
	if strings.HasPrefix(trimmed, `"`) {
		var code string
		if err := json.Unmarshal(raw, &code); err == nil {
			code = strings.TrimSpace(code)
			if l, ok := domain.LanguageByISO6391(code); ok {
				return l
			}
			if l, ok := domain.LanguageByName(code); ok {
				return l
			}
		}
		return domain.LanguageUnknown
	}
	var obj radarrProxyLang
	if err := json.Unmarshal(raw, &obj); err == nil {
		if obj.Name != "" {
			if l, ok := domain.LanguageByName(obj.Name); ok {
				return l
			}
		}
		if obj.ID != 0 {
			if l, ok := domain.LanguageByID(obj.ID); ok {
				return l
			}
		}
	}
	return domain.LanguageUnknown
}

func pickProxyCertification(certs []radarrProxyCert, country string) string {
	for _, c := range certs {
		if strings.EqualFold(c.Country, country) && strings.TrimSpace(c.Certification) != "" {
			return strings.TrimSpace(c.Certification)
		}
	}
	if !strings.EqualFold(country, "US") {
		for _, c := range certs {
			if strings.EqualFold(c.Country, "US") && strings.TrimSpace(c.Certification) != "" {
				return strings.TrimSpace(c.Certification)
			}
		}
	}
	for _, c := range certs {
		if strings.TrimSpace(c.Certification) != "" {
			return strings.TrimSpace(c.Certification)
		}
	}
	return ""
}

func normalizeProxyImages(images []radarrProxyImage) []domain.Image {
	if len(images) == 0 {
		return nil
	}
	out := make([]domain.Image, 0, len(images))
	for _, img := range images {
		remote := strings.TrimSpace(img.RemoteURL)
		u := strings.TrimSpace(img.URL)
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

func mapProxyRating(r *radarrProxyRating) *domain.Rating {
	if r == nil {
		return nil
	}
	votes := r.Votes
	if votes == 0 {
		votes = r.Count
	}
	if votes == 0 && r.Value == 0 {
		return nil
	}
	rt := domain.RatingTypeUser
	if strings.EqualFold(strings.TrimSpace(r.Type), string(domain.RatingTypeCritic)) {
		rt = domain.RatingTypeCritic
	}
	return &domain.Rating{
		Votes: votes,
		Value: r.Value,
		Type:  rt,
	}
}

func parseProxyRatings(movieRatings *radarrProxyMovieRatings, rawRatings json.RawMessage) domain.Ratings {
	var out domain.Ratings
	if movieRatings != nil {
		out.TMDB = mapProxyRating(movieRatings.TMDB)
		out.IMDb = mapProxyRating(movieRatings.IMDb)
		out.Metacritic = mapProxyRating(movieRatings.Metacritic)
		out.RottenTomatoes = mapProxyRating(movieRatings.RottenTomatoes)
		out.Trakt = mapProxyRating(movieRatings.Trakt)
	}

	trimmed := strings.TrimSpace(string(rawRatings))
	if trimmed == "" || trimmed == "null" {
		return out
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj radarrProxyMovieRatings
		if err := json.Unmarshal(rawRatings, &obj); err == nil {
			if out.TMDB == nil {
				out.TMDB = mapProxyRating(obj.TMDB)
			}
			if out.IMDb == nil {
				out.IMDb = mapProxyRating(obj.IMDb)
			}
			if out.Metacritic == nil {
				out.Metacritic = mapProxyRating(obj.Metacritic)
			}
			if out.RottenTomatoes == nil {
				out.RottenTomatoes = mapProxyRating(obj.RottenTomatoes)
			}
			if out.Trakt == nil {
				out.Trakt = mapProxyRating(obj.Trakt)
			}
		}
		return out
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []radarrProxyRatingItem
		if err := json.Unmarshal(rawRatings, &list); err == nil {
			for i := range list {
				item := list[i]
				mapped := mapProxyRating(&radarrProxyRating{
					Count: item.Count,
					Votes: item.Votes,
					Value: item.Value,
					Type:  item.Type,
				})
				if mapped == nil {
					continue
				}
				switch strings.ToLower(strings.TrimSpace(item.Origin)) {
				case "tmdb":
					if out.TMDB == nil {
						out.TMDB = mapped
					}
				case "imdb":
					if out.IMDb == nil {
						out.IMDb = mapped
					}
				case "metacritic":
					if out.Metacritic == nil {
						out.Metacritic = mapped
					}
				case "rottentomatoes":
					if out.RottenTomatoes == nil {
						out.RottenTomatoes = mapped
					}
				case "trakt":
					if out.Trakt == nil {
						out.Trakt = mapped
					}
				}
			}
		}
	}
	return out
}

type radarrProxyMovie struct {
	TMDBID            int                      `json:"tmdbId"`
	IMDbID            string                   `json:"imdbId"`
	Title             string                   `json:"title"`
	OriginalTitle     string                   `json:"originalTitle"`
	Year              int                      `json:"year"`
	Overview          string                   `json:"overview"`
	Runtime           int                      `json:"runtime"`
	Status            string                   `json:"status"`
	InCinemas         string                   `json:"inCinemas"`
	InCinema          string                   `json:"inCinema"`
	PhysicalRelease   string                   `json:"physicalRelease"`
	DigitalRelease    string                   `json:"digitalRelease"`
	Genres            []string                 `json:"genres"`
	Certification     string                   `json:"certification"`
	Certifications    []radarrProxyCert        `json:"certifications"`
	Studio            string                   `json:"studio"`
	Website           string                   `json:"website"`
	YouTubeTrailerID  string                   `json:"youTubeTrailerId"`
	Popularity        float64                  `json:"popularity"`
	MovieRatings      *radarrProxyMovieRatings `json:"movieRatings"`
	Ratings           json.RawMessage          `json:"ratings"`
	Images            []radarrProxyImage       `json:"images"`
	Collection        *radarrProxyColRef       `json:"collection"`
	OriginalLanguage  json.RawMessage          `json:"originalLanguage"`
	AlternativeTitles []radarrProxyAltTitle    `json:"alternativeTitles"`
	Translations      []radarrProxyTranslation `json:"translations"`
}

type radarrProxyCert struct {
	Country       string `json:"country"`
	Certification string `json:"certification"`
}

type radarrProxyImage struct {
	CoverType string `json:"coverType"`
	URL       string `json:"url"`
	RemoteURL string `json:"remoteUrl"`
}

type radarrProxyRating struct {
	Count int     `json:"count"`
	Votes int     `json:"votes"`
	Value float64 `json:"value"`
	Type  string  `json:"type"`
}

type radarrProxyRatingItem struct {
	Count  int     `json:"count"`
	Votes  int     `json:"votes"`
	Value  float64 `json:"value"`
	Origin string  `json:"origin"`
	Type   string  `json:"type"`
}

type radarrProxyMovieRatings struct {
	IMDb           *radarrProxyRating `json:"imdb"`
	TMDB           *radarrProxyRating `json:"tmdb"`
	Metacritic     *radarrProxyRating `json:"metacritic"`
	RottenTomatoes *radarrProxyRating `json:"rottenTomatoes"`
	Trakt          *radarrProxyRating `json:"trakt"`
}

type radarrProxyColRef struct {
	TMDBID   int                `json:"tmdbId"`
	Title    string             `json:"title"`
	Name     string             `json:"name"`
	Overview string             `json:"overview"`
	Images   []radarrProxyImage `json:"images"`
}

type radarrProxyLang struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type radarrProxyAltTitle struct {
	Title string `json:"title"`
}

type radarrProxyTranslation struct {
	Title    string `json:"title"`
	Overview string `json:"overview"`
	Language string `json:"language"`
}

type radarrProxyCollection struct {
	TMDBID   int                `json:"tmdbId"`
	Title    string             `json:"title"`
	Name     string             `json:"name"`
	Overview string             `json:"overview"`
	Images   []radarrProxyImage `json:"images"`
	Movies   []radarrProxyMovie `json:"movies"`
	Parts    []radarrProxyMovie `json:"parts"`
}
