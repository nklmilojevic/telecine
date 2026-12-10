package subtitle

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	defaultTVSubtitlesBaseURL             = "https://www.tvsubtitles.net"
	tvSubtitlesUserAgent                  = "Telecine/0.2"
	defaultTVSubtitlesEpisodeCacheTTL     = 1 * time.Hour
	defaultTVSubtitlesMissingEpisodeRetry = 5 * time.Minute
)

var (
	reTVSubShowLink   = regexp.MustCompile(`(?i)<a\s+[^>]*href="/?tvshow-(\d+)\.html"[^>]*>(.*?)</a>`)
	reTVSubYearSuffix = regexp.MustCompile(`\s*\((\d{4})[^)]*\)\s*$`)
	reTVSubEpisodeRow = regexp.MustCompile(`(?is)<tr[^>]*>.*?(\d+)x(\d+).*?<a\s+[^>]*href="/?episode-(\d+)\.html"[^>]*>.*?</tr>`)
	reTVSubCardLink   = regexp.MustCompile(`(?is)<a\s+[^>]*href="/?subtitle-(\d+)\.html"[^>]*>(.*?)</a>`)
	reTVSubFlag       = regexp.MustCompile(`(?i)images/flags/([a-z0-9_-]+)\.gif`)
	reTVSubH5         = regexp.MustCompile(`(?is)<h5[^>]*>(.*?)</h5>`)
	reTVSubRip        = regexp.MustCompile(`(?is)<p[^>]*title="rip"[^>]*>(.*?)</p>`)
	reTVSubAuthor     = regexp.MustCompile(`(?is)<p[^>]*title="author"[^>]*>(.*?)</p>`)
	reHTMLTags        = regexp.MustCompile(`<[^>]+>`)
)

type cachedSeasonEpisodes struct {
	episodes  map[int]int
	fetchedAt time.Time
}

// TVSubtitlesProvider implements Provider for tvsubtitles.net (TV episodes).
type TVSubtitlesProvider struct {
	baseURL             string
	httpClient          *http.Client
	now                 func() time.Time
	episodeCacheTTL     time.Duration
	missingEpisodeRetry time.Duration

	mu           sync.RWMutex
	showCache    map[string]int
	episodeCache map[string]cachedSeasonEpisodes
}

// NewTVSubtitlesProvider constructs a tvsubtitles.net client.
func NewTVSubtitlesProvider(cfg TVSubtitlesSettings, httpClient *http.Client) *TVSubtitlesProvider {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultTVSubtitlesBaseURL
	}
	return &TVSubtitlesProvider{
		baseURL:             base,
		httpClient:          httpClient,
		now:                 time.Now,
		episodeCacheTTL:     defaultTVSubtitlesEpisodeCacheTTL,
		missingEpisodeRetry: defaultTVSubtitlesMissingEpisodeRetry,
		showCache:           make(map[string]int),
		episodeCache:        make(map[string]cachedSeasonEpisodes),
	}
}

func (p *TVSubtitlesProvider) Kind() ProviderKind   { return ProviderKindTVSubtitles }
func (p *TVSubtitlesProvider) SupportsMovies() bool { return false }
func (p *TVSubtitlesProvider) SupportsSeries() bool { return true }

// Test verifies tvsubtitles.net is reachable.
func (p *TVSubtitlesProvider) Test(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/", nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", tvSubtitlesUserAgent)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("tvsubtitles reachability check: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tvsubtitles test failed: HTTP %d", resp.StatusCode)
	}
	return nil
}

// Search queries tvsubtitles.net for a TV episode's subtitles.
func (p *TVSubtitlesProvider) Search(ctx context.Context, target SearchTarget, langs []LanguageItem) ([]Candidate, error) {
	if target.MediaType != domain.MediaTypeSeries || strings.TrimSpace(target.SeriesTitle) == "" || target.SeasonNumber <= 0 || target.EpisodeNumber <= 0 {
		return []Candidate{}, nil
	}

	wantedCodes := make([]string, 0, len(langs))
	for _, item := range langs {
		if code2, ok := NormalizeLanguageCode(item.Code2); ok && !slices.Contains(wantedCodes, code2) {
			wantedCodes = append(wantedCodes, code2)
		}
	}
	if len(wantedCodes) == 0 {
		return []Candidate{}, nil
	}

	showID, err := p.resolveShowID(ctx, target.SeriesTitle, target.Year)
	if err != nil || showID <= 0 {
		return []Candidate{}, err
	}

	epID, err := p.resolveEpisodeID(ctx, showID, target.SeasonNumber, target.EpisodeNumber)
	if err != nil || epID <= 0 {
		return []Candidate{}, err
	}

	return p.fetchEpisodeSubtitles(ctx, epID, wantedCodes)
}

func (p *TVSubtitlesProvider) resolveShowID(ctx context.Context, seriesTitle string, year int) (int, error) {
	cacheKey := strings.ToLower(strings.TrimSpace(seriesTitle)) + ":" + strconv.Itoa(year)
	p.mu.RLock()
	if id, ok := p.showCache[cacheKey]; ok {
		p.mu.RUnlock()
		return id, nil
	}
	p.mu.RUnlock()

	form := url.Values{"qs": {strings.TrimSpace(seriesTitle)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/search1.php", strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", tvSubtitlesUserAgent)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("tvsubtitles show search: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("tvsubtitles show search failed: HTTP %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return 0, fmt.Errorf("read tvsubtitles show search: %w", err)
	}

	showID := matchTVSubtitlesShow(string(bodyBytes), seriesTitle, year)
	if showID > 0 {
		p.mu.Lock()
		p.showCache[cacheKey] = showID
		p.mu.Unlock()
	}
	return showID, nil
}

func matchTVSubtitlesShow(pageHTML, seriesTitle string, year int) int {
	wantedNorm := normalizeTitleForMatch(seriesTitle)
	matches := reTVSubShowLink.FindAllStringSubmatch(pageHTML, -1)
	bestID := 0
	for _, m := range matches {
		id, err := strconv.Atoi(m[1])
		if err != nil || id <= 0 {
			continue
		}
		rawLabel := cleanHTMLText(m[2])
		foundYear := 0
		if ym := reTVSubYearSuffix.FindStringSubmatch(rawLabel); len(ym) == 2 {
			foundYear, _ = strconv.Atoi(ym[1])
		}
		cleanTitle := reTVSubYearSuffix.ReplaceAllString(rawLabel, "")
		if normalizeTitleForMatch(cleanTitle) != wantedNorm {
			continue
		}
		if year > 0 && foundYear == year {
			return id
		}
		if bestID == 0 {
			bestID = id
		}
	}
	return bestID
}

func (p *TVSubtitlesProvider) resolveEpisodeID(ctx context.Context, showID, season, episode int) (int, error) {
	cacheKey := fmt.Sprintf("%d:%d", showID, season)
	nowFn := p.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	p.mu.RLock()
	if entry, ok := p.episodeCache[cacheKey]; ok {
		age := now.Sub(entry.fetchedAt)
		id := entry.episodes[episode]
		if id > 0 && age < p.episodeCacheTTL {
			p.mu.RUnlock()
			return id, nil
		}
		if id == 0 && age < p.missingEpisodeRetry {
			p.mu.RUnlock()
			return 0, nil
		}
	}
	p.mu.RUnlock()

	endpoint := fmt.Sprintf("%s/tvshow-%d-%d.html", p.baseURL, showID, season)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", tvSubtitlesUserAgent)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("tvsubtitles season lookup: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var epMap map[int]int
	switch resp.StatusCode {
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		epMap = map[int]int{}
	case http.StatusOK:
		bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		if err != nil {
			return 0, fmt.Errorf("read tvsubtitles season page: %w", err)
		}
		epMap = parseTVSubtitlesSeasonPage(string(bodyBytes), season)
	default:
		return 0, fmt.Errorf("tvsubtitles season lookup failed: HTTP %d", resp.StatusCode)
	}

	p.mu.Lock()
	p.episodeCache[cacheKey] = cachedSeasonEpisodes{
		episodes:  epMap,
		fetchedAt: nowFn(),
	}
	p.mu.Unlock()
	return epMap[episode], nil
}

func parseTVSubtitlesSeasonPage(pageHTML string, wantedSeason int) map[int]int {
	epMap := make(map[int]int)
	for _, m := range reTVSubEpisodeRow.FindAllStringSubmatch(pageHTML, -1) {
		sNum, err1 := strconv.Atoi(m[1])
		eNum, err2 := strconv.Atoi(m[2])
		epID, err3 := strconv.Atoi(m[3])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		if sNum == wantedSeason && epID > 0 {
			epMap[eNum] = epID
		}
	}
	return epMap
}

func (p *TVSubtitlesProvider) fetchEpisodeSubtitles(ctx context.Context, epID int, wantedCodes []string) ([]Candidate, error) {
	endpoint := fmt.Sprintf("%s/episode-%d.html", p.baseURL, epID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", tvSubtitlesUserAgent)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tvsubtitles episode lookup: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return []Candidate{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tvsubtitles episode lookup failed: HTTP %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, fmt.Errorf("read tvsubtitles episode page: %w", err)
	}

	return parseTVSubtitlesEpisodePage(string(bodyBytes), p.baseURL, wantedCodes), nil
}

func parseTVSubtitlesEpisodePage(pageHTML, baseURL string, wantedCodes []string) []Candidate {
	cards := reTVSubCardLink.FindAllStringSubmatch(pageHTML, -1)
	out := make([]Candidate, 0, len(cards))
	for _, m := range cards {
		subID := m[1]
		inner := m[2]
		flagMatch := reTVSubFlag.FindStringSubmatch(inner)
		if len(flagMatch) < 2 {
			continue
		}
		code2, ok := NormalizeLanguageCode(flagMatch[1])
		if !ok || !slices.Contains(wantedCodes, code2) {
			continue
		}
		release := ""
		if h5 := reTVSubH5.FindStringSubmatch(inner); len(h5) == 2 {
			release = cleanHTMLText(h5[1])
		}
		if rip := reTVSubRip.FindStringSubmatch(inner); len(rip) == 2 {
			ripText := cleanHTMLText(rip[1])
			if ripText != "" {
				if release != "" {
					release += " " + ripText
				} else {
					release = ripText
				}
			}
		}
		uploader := ""
		if au := reTVSubAuthor.FindStringSubmatch(inner); len(au) == 2 {
			uploader = cleanHTMLText(au[1])
		}

		out = append(out, Candidate{
			ID:           subID,
			Provider:     string(ProviderKindTVSubtitles),
			Language:     code2,
			LanguageName: LanguageDisplayName(code2),
			Forced:       false,
			HI:           false,
			ReleaseInfo:  release,
			Uploader:     uploader,
			PageURL:      fmt.Sprintf("%s/subtitle-%s.html", baseURL, subID),
			DownloadURL:  fmt.Sprintf("%s/download-%s.html", baseURL, subID),
		})
	}
	return out
}

// Download fetches the ZIP archive from /download-{id}.html and extracts the subtitle file safely in-memory.
func (p *TVSubtitlesProvider) Download(ctx context.Context, candidate Candidate) ([]byte, error) {
	dl := strings.TrimSpace(candidate.DownloadURL)
	if dl == "" && candidate.ID != "" {
		subID := strings.TrimSpace(candidate.ID)
		if !isDigitsOnly(subID) {
			return nil, fmt.Errorf("%w: invalid tvsubtitles subtitle id %q", ErrInvalidDownloadURL, candidate.ID)
		}
		dl = fmt.Sprintf("%s/download-%s.html", p.baseURL, subID)
	}
	if dl == "" {
		return nil, fmt.Errorf("%w: missing tvsubtitles download URL", ErrNotFound)
	}

	resolvedURL, baseOrigin, err := resolveSameOriginDownloadURL(p.baseURL, dl)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resolvedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", tvSubtitlesUserAgent)

	client := sameOriginHTTPClient(p.httpClient, baseOrigin)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tvsubtitles download request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tvsubtitles download failed: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read tvsubtitles archive: %w", err)
	}
	return extractSubtitleFromZipOrRaw(raw)
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func extractSubtitleFromZipOrRaw(raw []byte) ([]byte, error) {
	if len(raw) < 4 || !bytes.Equal(raw[:2], []byte{'P', 'K'}) {
		return raw, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("open tvsubtitles zip: %w", err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(f.Name))
		if _, ok := subtitleExtensions[ext]; !ok {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("open zipped subtitle %q: %w", f.Name, err)
		}
		content, readErr := io.ReadAll(io.LimitReader(rc, maxSubtitleResponseBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read zipped subtitle %q: %w", f.Name, readErr)
		}
		if len(content) > maxSubtitleResponseBytes {
			return nil, fmt.Errorf("zipped subtitle %q exceeds safety size limit", f.Name)
		}
		return content, nil
	}
	return nil, fmt.Errorf("%w: no subtitle file found inside tvsubtitles zip", ErrNotFound)
}

func cleanHTMLText(s string) string {
	stripped := reHTMLTags.ReplaceAllString(s, " ")
	unescaped := html.UnescapeString(stripped)
	return strings.TrimSpace(strings.Join(strings.Fields(unescaped), " "))
}
