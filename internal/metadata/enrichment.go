package metadata

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	// DefaultOMDbBaseURL is the default OMDb API base URL.
	DefaultOMDbBaseURL = "https://www.omdbapi.com"
	defaultOMDbTimeout = 5 * time.Second
)

// RatingEnricher optionally augments a movie's Ratings from secondary sources.
type RatingEnricher interface {
	Enrich(ctx context.Context, movie *domain.Movie) error
}

// OMDbConfig configures OMDbEnricher.
type OMDbConfig struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
}

// OMDbEnricher merges IMDb, Rotten Tomatoes, and Metacritic ratings into movie.Ratings.
// When APIKey is empty, enrichment is disabled and Enrich is a no-op.
// Network, timeout, and decode errors degrade gracefully and return nil.
type OMDbEnricher struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
}

// NewOMDbEnricher constructs an OMDb rating enricher.
func NewOMDbEnricher(cfg OMDbConfig) *OMDbEnricher {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultOMDbBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultOMDbTimeout}
	}
	return &OMDbEnricher{
		apiKey:     strings.TrimSpace(cfg.APIKey),
		baseURL:    baseURL,
		httpClient: client,
	}
}

// Enrich fetches ratings from OMDb by movie.IMDbID and merges them into movie.Ratings.
// Errors are non-fatal and return nil.
func (e *OMDbEnricher) Enrich(ctx context.Context, movie *domain.Movie) error {
	if e == nil || e.apiKey == "" || movie == nil || strings.TrimSpace(movie.IMDbID) == "" {
		return nil
	}
	payload, ok := e.fetch(ctx, strings.TrimSpace(movie.IMDbID))
	if !ok {
		return nil
	}
	applyOMDbRatings(&movie.Ratings, payload)
	return nil
}

func (e *OMDbEnricher) fetch(ctx context.Context, imdbID string) (omdbResponse, bool) {
	params := url.Values{}
	params.Set("i", imdbID)
	params.Set("apikey", e.apiKey)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.baseURL+"/?"+params.Encode(), nil)
	if err != nil {
		return omdbResponse{}, false
	}
	req.Header.Set("Accept", "application/json")

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return omdbResponse{}, false
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK {
		return omdbResponse{}, false
	}

	var payload omdbResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return omdbResponse{}, false
	}
	if !strings.EqualFold(payload.Response, "True") {
		return omdbResponse{}, false
	}
	return payload, true
}

func applyOMDbRatings(dst *domain.Ratings, src omdbResponse) {
	if val, err := strconv.ParseFloat(strings.TrimSpace(src.IMDbRating), 64); err == nil && val > 0 {
		votes := parseCommaInt(src.IMDbVotes)
		dst.IMDb = &domain.Rating{
			Value: val,
			Votes: votes,
			Type:  domain.RatingTypeUser,
		}
	}

	for _, r := range src.Ratings {
		switch strings.ToLower(strings.TrimSpace(r.Source)) {
		case "rotten tomatoes":
			if pct, ok := parsePercent(r.Value); ok {
				dst.RottenTomatoes = &domain.Rating{
					Value: pct,
					Type:  domain.RatingTypeCritic,
				}
			}
		case "metacritic":
			if score, ok := parseSlashScore(r.Value); ok {
				dst.Metacritic = &domain.Rating{
					Value: score,
					Type:  domain.RatingTypeCritic,
				}
			}
		}
	}

	if dst.Metacritic == nil {
		if score, err := strconv.ParseFloat(strings.TrimSpace(src.Metascore), 64); err == nil && score > 0 {
			dst.Metacritic = &domain.Rating{
				Value: score,
				Type:  domain.RatingTypeCritic,
			}
		}
	}
}

func parseCommaInt(raw string) int {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), ",", "")
	v, err := strconv.Atoi(cleaned)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func parsePercent(raw string) (float64, bool) {
	trimmed := strings.TrimSuffix(strings.TrimSpace(raw), "%")
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseSlashScore(raw string) (float64, bool) {
	parts := strings.SplitN(strings.TrimSpace(raw), "/", 2)
	v, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

type omdbResponse struct {
	Response   string       `json:"Response"`
	IMDbRating string       `json:"imdbRating"`
	IMDbVotes  string       `json:"imdbVotes"`
	Metascore  string       `json:"Metascore"`
	Ratings    []omdbRating `json:"Ratings"`
}

type omdbRating struct {
	Source string `json:"Source"`
	Value  string `json:"Value"`
}
