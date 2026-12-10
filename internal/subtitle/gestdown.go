package subtitle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	defaultGestdownBaseURL = "https://api.gestdown.info"
	gestdownUserAgent      = "Telecine/0.2"
)

// GestdownProvider implements Provider for Gestdown (Addic7ed proxy) TV subtitles.
type GestdownProvider struct {
	baseURL    string
	httpClient *http.Client
	retryWait  time.Duration

	mu        sync.RWMutex
	showCache map[string]string
}

// NewGestdownProvider constructs a Gestdown (Addic7ed proxy) client.
func NewGestdownProvider(cfg GestdownSettings, httpClient *http.Client) *GestdownProvider {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultGestdownBaseURL
	}
	return &GestdownProvider{
		baseURL:    base,
		httpClient: httpClient,
		retryWait:  2 * time.Second,
		showCache:  make(map[string]string),
	}
}

func (p *GestdownProvider) Kind() ProviderKind   { return ProviderKindGestdown }
func (p *GestdownProvider) SupportsMovies() bool { return false }
func (p *GestdownProvider) SupportsSeries() bool { return true }

// Test verifies reachability against the Gestdown API.
func (p *GestdownProvider) Test(ctx context.Context) error {
	endpoint := p.baseURL + "/shows/search/" + url.PathEscape("Breaking Bad")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", gestdownUserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gestdown reachability check: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode == http.StatusTooManyRequests {
		return ErrRateLimited
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gestdown test failed: HTTP %d", resp.StatusCode)
	}
	return nil
}

// Search finds TV episode subtitles via Gestdown show lookup + /subtitles/get/{showId}/{season}/{episode}/{lang}.
func (p *GestdownProvider) Search(ctx context.Context, target SearchTarget, langs []LanguageItem) ([]Candidate, error) {
	if target.MediaType != domain.MediaTypeSeries || target.SeasonNumber <= 0 || target.EpisodeNumber <= 0 {
		return []Candidate{}, nil
	}

	showID, err := p.resolveShowID(ctx, target)
	if err != nil || showID == "" {
		return []Candidate{}, err
	}

	seenLangs := make([]string, 0, len(langs))
	candidates := make([]Candidate, 0, 8)
	for _, item := range langs {
		info, ok := LookupLanguage(item.Code2)
		if !ok || info.Gestdown == "" {
			continue
		}
		if slices.Contains(seenLangs, info.Gestdown) {
			continue
		}
		seenLangs = append(seenLangs, info.Gestdown)

		found, err := p.searchEpisodeLang(ctx, showID, target.SeasonNumber, target.EpisodeNumber, info)
		if err != nil {
			return candidates, err
		}
		candidates = append(candidates, found...)
	}
	return candidates, nil
}

func (p *GestdownProvider) resolveShowID(ctx context.Context, target SearchTarget) (string, error) {
	cacheKey := ""
	if target.TVDBID > 0 {
		cacheKey = "tvdb:" + strconv.Itoa(target.TVDBID)
	} else if strings.TrimSpace(target.SeriesTitle) != "" {
		cacheKey = "title:" + strings.ToLower(strings.TrimSpace(target.SeriesTitle))
	}
	if cacheKey == "" {
		return "", nil
	}

	p.mu.RLock()
	if id, ok := p.showCache[cacheKey]; ok {
		p.mu.RUnlock()
		return id, nil
	}
	p.mu.RUnlock()

	var showID string
	if target.TVDBID > 0 {
		id, err := p.fetchShowID(ctx, fmt.Sprintf("%s/shows/external/tvdb/%d", p.baseURL, target.TVDBID), target.SeriesTitle)
		if err != nil {
			return "", err
		}
		showID = id
	}
	if showID == "" && strings.TrimSpace(target.SeriesTitle) != "" {
		id, err := p.fetchShowID(ctx, p.baseURL+"/shows/search/"+url.PathEscape(strings.TrimSpace(target.SeriesTitle)), target.SeriesTitle)
		if err != nil {
			return "", err
		}
		showID = id
	}

	if showID != "" {
		p.mu.Lock()
		p.showCache[cacheKey] = showID
		p.mu.Unlock()
	}
	return showID, nil
}

func (p *GestdownProvider) fetchShowID(ctx context.Context, endpoint, wantedTitle string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", gestdownUserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gestdown show lookup: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", ErrRateLimited
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gestdown show lookup failed: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read gestdown show lookup: %w", err)
	}
	var parsed struct {
		Shows []struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			TVDBID int    `json:"tvDbId"`
		} `json:"shows"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode gestdown show lookup: %w", err)
	}
	if len(parsed.Shows) == 0 {
		return "", nil
	}

	normWanted := normalizeTitleForMatch(wantedTitle)
	for _, s := range parsed.Shows {
		if normWanted != "" && normalizeTitleForMatch(s.Name) == normWanted {
			return s.ID, nil
		}
	}
	return parsed.Shows[0].ID, nil
}

func (p *GestdownProvider) searchEpisodeLang(ctx context.Context, showID string, season, episode int, lang LanguageInfo) ([]Candidate, error) {
	endpoint := fmt.Sprintf("%s/subtitles/get/%s/%d/%d/%s", p.baseURL, url.PathEscape(showID), season, episode, url.PathEscape(lang.Gestdown))

	const maxAttempts = 3
	for attempt := range maxAttempts {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", gestdownUserAgent)
		req.Header.Set("Accept", "application/json")

		resp, err := p.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("gestdown search request: %w", err)
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read gestdown search response: %w", readErr)
		}

		switch resp.StatusCode {
		case http.StatusOK:
			return parseGestdownSubtitles(body, lang.Code2)
		case http.StatusNotFound:
			return []Candidate{}, nil
		case http.StatusLocked: // 423: Gestdown is refreshing Addic7ed cache
			if attempt+1 < maxAttempts {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(p.retryWait):
					continue
				}
			}
			return []Candidate{}, nil
		case http.StatusTooManyRequests:
			return nil, ErrRateLimited
		default:
			return nil, fmt.Errorf("gestdown search failed: HTTP %d", resp.StatusCode)
		}
	}
	return []Candidate{}, nil
}

func parseGestdownSubtitles(body []byte, fallbackCode2 string) ([]Candidate, error) {
	var parsed struct {
		MatchingSubtitles []struct {
			SubtitleID      string   `json:"subtitleId"`
			Version         string   `json:"version"`
			Completed       bool     `json:"completed"`
			HearingImpaired bool     `json:"hearingImpaired"`
			Language        string   `json:"language"`
			DownloadURI     string   `json:"downloadUri"`
			Qualities       []string `json:"qualities"`
		} `json:"matchingSubtitles"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode gestdown search response: %w", err)
	}

	out := make([]Candidate, 0, len(parsed.MatchingSubtitles))
	for _, sub := range parsed.MatchingSubtitles {
		if !sub.Completed || strings.TrimSpace(sub.DownloadURI) == "" {
			continue
		}
		code2 := fallbackCode2
		if norm, ok := NormalizeLanguageCode(sub.Language); ok {
			code2 = norm
		}
		rel := strings.TrimSpace(sub.Version)
		if len(sub.Qualities) > 0 {
			qual := strings.Join(sub.Qualities, " ")
			if rel != "" {
				rel += " " + qual
			} else {
				rel = qual
			}
		}
		id := strings.TrimSpace(sub.SubtitleID)
		if id == "" {
			id = strings.TrimSpace(sub.DownloadURI)
		}
		out = append(out, Candidate{
			ID:              id,
			Provider:        string(ProviderKindGestdown),
			Language:        code2,
			LanguageName:    LanguageDisplayName(code2),
			Forced:          false,
			HI:              sub.HearingImpaired,
			HearingImpaired: sub.HearingImpaired,
			ReleaseInfo:     rel,
			DownloadURL:     strings.TrimSpace(sub.DownloadURI),
		})
	}
	return out, nil
}

// Download fetches the raw .srt bytes from Gestdown.
func (p *GestdownProvider) Download(ctx context.Context, candidate Candidate) ([]byte, error) {
	dl := strings.TrimSpace(candidate.DownloadURL)
	if id := strings.TrimSpace(candidate.ID); dl == "" && id != "" {
		dl = "/subtitles/download/" + url.PathEscape(id)
	}
	if dl == "" {
		return nil, fmt.Errorf("%w: missing gestdown downloadUri", ErrNotFound)
	}

	resolvedURL, baseOrigin, err := resolveSameOriginDownloadURL(p.baseURL, dl)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resolvedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", gestdownUserAgent)

	client := sameOriginHTTPClient(p.httpClient, baseOrigin)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gestdown download request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, ErrRateLimited
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gestdown download failed: HTTP %d", resp.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read gestdown subtitle: %w", err)
	}
	return content, nil
}

func resolveSameOriginDownloadURL(baseURLStr, rawDL string) (string, *url.URL, error) {
	baseOrigin, err := url.Parse(strings.TrimSpace(baseURLStr))
	if err != nil || (!strings.EqualFold(baseOrigin.Scheme, "http") && !strings.EqualFold(baseOrigin.Scheme, "https")) || baseOrigin.Host == "" {
		return "", nil, fmt.Errorf("%w: invalid provider base URL", ErrInvalidDownloadURL)
	}

	dl := strings.TrimSpace(rawDL)
	if dl == "" {
		return "", nil, fmt.Errorf("%w: empty download URL", ErrInvalidDownloadURL)
	}

	parsed, err := url.Parse(dl)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrInvalidDownloadURL, err)
	}
	if parsed.User != nil {
		return "", nil, fmt.Errorf("%w: userinfo not allowed in download URL", ErrInvalidDownloadURL)
	}

	if parsed.Scheme != "" || parsed.Host != "" {
		if !isSameOrigin(baseOrigin, parsed) {
			return "", nil, fmt.Errorf("%w: download URL origin mismatch", ErrInvalidDownloadURL)
		}
		return parsed.String(), baseOrigin, nil
	}

	if !strings.HasPrefix(dl, "/") {
		dl = "/" + dl
	}
	joined := strings.TrimRight(strings.TrimSpace(baseURLStr), "/") + dl
	finalURL, err := url.Parse(joined)
	if err != nil || finalURL.User != nil || !isSameOrigin(baseOrigin, finalURL) {
		return "", nil, fmt.Errorf("%w: resolved download URL outside provider origin", ErrInvalidDownloadURL)
	}
	return finalURL.String(), baseOrigin, nil
}

func isSameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	schemeA := strings.ToLower(a.Scheme)
	schemeB := strings.ToLower(b.Scheme)
	if schemeA == "" || schemeA != schemeB {
		return false
	}
	hostA := canonicalHost(a)
	hostB := canonicalHost(b)
	if hostA == "" || hostA != hostB {
		return false
	}
	return effectivePort(schemeA, a.Port()) == effectivePort(schemeB, b.Port())
}

func canonicalHost(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	return host
}

func effectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func sameOriginHTTPClient(baseClient *http.Client, baseOrigin *url.URL) *http.Client {
	c := *baseClient
	prevCheck := baseClient.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !isSameOrigin(baseOrigin, req.URL) || req.URL.User != nil {
			return fmt.Errorf("%w: cross-origin redirect blocked to %s", ErrInvalidDownloadURL, req.URL.Redacted())
		}
		if prevCheck != nil {
			return prevCheck(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}

func normalizeTitleForMatch(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
