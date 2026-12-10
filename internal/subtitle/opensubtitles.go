package subtitle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	defaultOpenSubtitlesBaseURL = "https://api.opensubtitles.com/api/v1"
	openSubtitlesUserAgent      = "Telecine v0.2"
	openSubtitlesTokenTTL       = 12 * time.Hour
	maxSubtitleResponseBytes    = 10 << 20 // 10 MiB
)

// OpenSubtitlesProvider implements Provider for OpenSubtitles.com REST API v1.
type OpenSubtitlesProvider struct {
	cfg        OpenSubtitlesSettings
	httpClient *http.Client

	mu          sync.Mutex
	token       string
	tokenExpiry time.Time
	apiBaseURL  string
}

// NewOpenSubtitlesProvider constructs an OpenSubtitles.com API v1 client.
func NewOpenSubtitlesProvider(cfg OpenSubtitlesSettings, httpClient *http.Client) *OpenSubtitlesProvider {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultOpenSubtitlesBaseURL
	}
	return &OpenSubtitlesProvider{
		cfg:        cfg,
		httpClient: httpClient,
		apiBaseURL: base,
	}
}

func (p *OpenSubtitlesProvider) Kind() ProviderKind   { return ProviderKindOpenSubtitles }
func (p *OpenSubtitlesProvider) SupportsMovies() bool { return true }
func (p *OpenSubtitlesProvider) SupportsSeries() bool { return true }

func (p *OpenSubtitlesProvider) baseURL() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.apiBaseURL != "" {
		return p.apiBaseURL
	}
	return defaultOpenSubtitlesBaseURL
}

func (p *OpenSubtitlesProvider) applyHeaders(req *http.Request, token string) {
	req.Header.Set("Api-Key", strings.TrimSpace(p.cfg.APIKey))
	req.Header.Set("User-Agent", openSubtitlesUserAgent)
	req.Header.Set("Accept", "application/json")
	if req.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func (p *OpenSubtitlesProvider) ensureToken(ctx context.Context, forceRefresh bool) (string, error) {
	if strings.TrimSpace(p.cfg.APIKey) == "" {
		return "", fmt.Errorf("%w: OpenSubtitles.com API key is required", ErrProviderNotConfigured)
	}
	if strings.TrimSpace(p.cfg.Username) == "" || strings.TrimSpace(p.cfg.Password) == "" {
		return "", fmt.Errorf("%w: OpenSubtitles.com username and password are required", ErrProviderNotConfigured)
	}

	p.mu.Lock()
	if !forceRefresh && p.token != "" && time.Now().Before(p.tokenExpiry) {
		tok := p.token
		p.mu.Unlock()
		return tok, nil
	}
	loginBase := strings.TrimRight(strings.TrimSpace(p.cfg.BaseURL), "/")
	if loginBase == "" {
		loginBase = defaultOpenSubtitlesBaseURL
	}
	p.mu.Unlock()

	payload, err := json.Marshal(map[string]string{
		"username": strings.TrimSpace(p.cfg.Username),
		"password": p.cfg.Password,
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginBase+"/login", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	p.applyHeaders(req, "")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("opensubtitles login request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read opensubtitles login response: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", fmt.Errorf("%w: HTTP %d", ErrUnauthorized, resp.StatusCode)
	case http.StatusTooManyRequests:
		return "", ErrRateLimited
	default:
		return "", fmt.Errorf("opensubtitles login failed: HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Token   string `json:"token"`
		BaseURL string `json:"base_url"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode opensubtitles login response: %w", err)
	}
	if strings.TrimSpace(parsed.Token) == "" {
		return "", fmt.Errorf("%w: empty token returned", ErrUnauthorized)
	}

	p.mu.Lock()
	p.token = parsed.Token
	p.tokenExpiry = time.Now().Add(openSubtitlesTokenTTL)
	// Honor VIP base_url redirect only when using the default production API host.
	if strings.TrimSpace(p.cfg.BaseURL) == "" && strings.TrimSpace(parsed.BaseURL) != "" {
		host := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(parsed.BaseURL), "https://"), "http://")
		host = strings.TrimRight(host, "/")
		if host != "" {
			if strings.HasSuffix(host, "/api/v1") {
				p.apiBaseURL = "https://" + host
			} else {
				p.apiBaseURL = "https://" + host + "/api/v1"
			}
		}
	}
	p.mu.Unlock()

	return parsed.Token, nil
}

// Test authenticates with OpenSubtitles.com to verify API key and credentials.
func (p *OpenSubtitlesProvider) Test(ctx context.Context) error {
	_, err := p.ensureToken(ctx, true)
	return err
}

// Search queries OpenSubtitles.com /subtitles with alphabetically sorted query parameters.
func (p *OpenSubtitlesProvider) Search(ctx context.Context, target SearchTarget, langs []LanguageItem) ([]Candidate, error) {
	if strings.TrimSpace(p.cfg.APIKey) == "" {
		return nil, fmt.Errorf("%w: OpenSubtitles.com API key is required", ErrProviderNotConfigured)
	}

	langCodes := make([]string, 0, len(langs))
	for _, item := range langs {
		info, ok := LookupLanguage(item.Code2)
		if !ok || info.OpenSubtitles == "" {
			continue
		}
		if !slices.Contains(langCodes, info.OpenSubtitles) {
			langCodes = append(langCodes, info.OpenSubtitles)
		}
	}
	if len(langCodes) == 0 {
		return []Candidate{}, nil
	}
	slices.Sort(langCodes)

	// OpenSubtitles.com expects alphabetically sorted query parameters to avoid 301 redirects.
	params := url.Values{}
	params.Set("languages", strings.Join(langCodes, ","))
	if !p.cfg.IncludeAITranslated {
		params.Set("ai_translated", "exclude")
	}
	if p.cfg.IncludeMachineTranslated {
		params.Set("machine_translated", "include")
	} else {
		params.Set("machine_translated", "exclude")
	}

	if p.cfg.UseHash && strings.TrimSpace(target.FileHash) != "" {
		params.Set("moviehash", strings.ToLower(strings.TrimSpace(target.FileHash)))
	}

	imdbDigits := cleanIMDbDigits(target.IMDbID)
	if target.MediaType == domain.MediaTypeSeries {
		if target.SeasonNumber > 0 {
			params.Set("season_number", strconv.Itoa(target.SeasonNumber))
		}
		if target.EpisodeNumber > 0 {
			params.Set("episode_number", strconv.Itoa(target.EpisodeNumber))
		}
		if imdbDigits != "" {
			params.Set("parent_imdb_id", imdbDigits)
		} else if target.TMDBID > 0 {
			params.Set("parent_tmdb_id", strconv.Itoa(target.TMDBID))
		} else if strings.TrimSpace(target.SeriesTitle) != "" {
			params.Set("query", strings.TrimSpace(target.SeriesTitle))
		}
	} else {
		if imdbDigits != "" {
			params.Set("imdb_id", imdbDigits)
		} else if target.TMDBID > 0 {
			params.Set("tmdb_id", strconv.Itoa(target.TMDBID))
		} else if strings.TrimSpace(target.Title) != "" {
			params.Set("query", strings.TrimSpace(target.Title))
		}
	}

	// Best-effort token attachment if credentials are present; search itself also works with Api-Key.
	var token string
	if strings.TrimSpace(p.cfg.Username) != "" && strings.TrimSpace(p.cfg.Password) != "" {
		if t, err := p.ensureToken(ctx, false); err == nil {
			token = t
		}
	}

	query := params.Encode()
	statusCode, body, err := p.executeSearchRequest(ctx, query, token)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusUnauthorized && token != "" {
		refreshed, refreshErr := p.ensureToken(ctx, true)
		if refreshErr != nil {
			return nil, refreshErr
		}
		statusCode, body, err = p.executeSearchRequest(ctx, query, refreshed)
		if err != nil {
			return nil, err
		}
	}

	switch statusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%w: HTTP %d", ErrUnauthorized, statusCode)
	case http.StatusTooManyRequests:
		return nil, ErrRateLimited
	case http.StatusNotAcceptable:
		return nil, ErrDownloadLimitReached
	default:
		return nil, fmt.Errorf("opensubtitles search failed: HTTP %d", statusCode)
	}

	var parsed struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Language         string `json:"language"`
				Release          string `json:"release"`
				HearingImpaired  bool   `json:"hearing_impaired"`
				ForeignPartsOnly bool   `json:"foreign_parts_only"`
				MovieHashMatch   bool   `json:"moviehash_match"`
				URL              string `json:"url"`
				Uploader         struct {
					Name string `json:"name"`
				} `json:"uploader"`
				Files []struct {
					FileID   int64  `json:"file_id"`
					FileName string `json:"file_name"`
				} `json:"files"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode opensubtitles search response: %w", err)
	}

	candidates := make([]Candidate, 0, len(parsed.Data))
	for _, row := range parsed.Data {
		if len(row.Attributes.Files) == 0 || row.Attributes.Files[0].FileID <= 0 {
			continue
		}
		code2, ok := NormalizeLanguageCode(row.Attributes.Language)
		if !ok {
			continue
		}
		rel := strings.TrimSpace(row.Attributes.Release)
		if rel == "" {
			rel = strings.TrimSpace(row.Attributes.Files[0].FileName)
		}
		subID := strconv.FormatInt(row.Attributes.Files[0].FileID, 10)
		candidates = append(candidates, Candidate{
			ID:              subID,
			Provider:        string(ProviderKindOpenSubtitles),
			Language:        code2,
			LanguageName:    LanguageDisplayName(code2),
			Forced:          row.Attributes.ForeignPartsOnly,
			HI:              row.Attributes.HearingImpaired,
			HearingImpaired: row.Attributes.HearingImpaired,
			ReleaseInfo:     rel,
			Uploader:        strings.TrimSpace(row.Attributes.Uploader.Name),
			PageURL:         strings.TrimSpace(row.Attributes.URL),
			FileID:          row.Attributes.Files[0].FileID,
			HashMatched:     row.Attributes.MovieHashMatch,
		})
	}
	return candidates, nil
}

func (p *OpenSubtitlesProvider) executeSearchRequest(ctx context.Context, query, token string) (int, []byte, error) {
	endpoint := p.baseURL() + "/subtitles?" + query
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, err
	}
	p.applyHeaders(req, token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("opensubtitles search request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("read opensubtitles search response: %w", err)
	}
	return resp.StatusCode, body, nil
}

// Download fetches a subtitle file via POST /download followed by GET on the returned temporary link.
func (p *OpenSubtitlesProvider) Download(ctx context.Context, candidate Candidate) ([]byte, error) {
	fileID := candidate.FileID
	if fileID <= 0 && candidate.ID != "" {
		if parsed, err := strconv.ParseInt(candidate.ID, 10, 64); err == nil {
			fileID = parsed
		}
	}
	if fileID <= 0 {
		return nil, fmt.Errorf("%w: missing OpenSubtitles file_id", ErrNotFound)
	}

	link, err := p.requestDownloadLink(ctx, fileID, false)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", openSubtitlesUserAgent)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download opensubtitles file: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("opensubtitles file download failed: HTTP %d", resp.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read opensubtitles file body: %w", err)
	}
	return content, nil
}

func (p *OpenSubtitlesProvider) requestDownloadLink(ctx context.Context, fileID int64, retried bool) (string, error) {
	token, err := p.ensureToken(ctx, retried)
	if err != nil {
		return "", err
	}

	payload, err := json.Marshal(map[string]any{
		"file_id":    fileID,
		"sub_format": "srt",
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL()+"/download", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	p.applyHeaders(req, token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("opensubtitles download link request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read opensubtitles download link response: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		if !retried {
			return p.requestDownloadLink(ctx, fileID, true)
		}
		return "", fmt.Errorf("%w: HTTP 401", ErrUnauthorized)
	case http.StatusNotAcceptable:
		return "", ErrDownloadLimitReached
	case http.StatusTooManyRequests:
		return "", ErrRateLimited
	default:
		return "", fmt.Errorf("opensubtitles download failed: HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Link      string `json:"link"`
		Remaining int    `json:"remaining"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode opensubtitles download response: %w", err)
	}
	if strings.TrimSpace(parsed.Link) == "" {
		return "", fmt.Errorf("opensubtitles returned empty download link")
	}
	return parsed.Link, nil
}

func cleanIMDbDigits(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	s = strings.TrimPrefix(s, "tt")
	var out strings.Builder
	for i := range len(s) {
		if s[i] >= '0' && s[i] <= '9' {
			out.WriteByte(s[i])
		}
	}
	return out.String()
}
