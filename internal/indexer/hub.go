package indexer

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	defaultHubConcurrency = 8
	defaultHubTimeout     = 30 * time.Second
	torznabXMLNamespace   = "http://torznab.com/schemas/2015/feed"
)

// ClientFactory builds an indexer Client for cfg optionally routed through proxy.
type ClientFactory func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (Client, error)

// HubOption configures a Hub.
type HubOption func(*Hub)

// WithHubBackoff sets the BackoffTracker shared across Hub queries.
func WithHubBackoff(b *BackoffTracker) HubOption {
	return func(h *Hub) {
		if b != nil {
			h.backoff = b
		}
	}
}

// WithHubStats attaches a StatsRecorder to log query, RSS, and grab telemetry.
func WithHubStats(s StatsRecorder) HubOption {
	return func(h *Hub) {
		h.stats = s
	}
}

// WithHubConcurrency bounds the number of indexers queried in parallel.
func WithHubConcurrency(n int) HubOption {
	return func(h *Hub) {
		if n > 0 {
			h.maxConc = n
		}
	}
}

// WithHubTimeout sets the per-indexer request timeout.
func WithHubTimeout(d time.Duration) HubOption {
	return func(h *Hub) {
		if d > 0 {
			h.perIdxTimeout = d
		}
	}
}

// WithHubClock overrides the clock used for measuring latency and recording telemetry timestamps.
func WithHubClock(now func() time.Time) HubOption {
	return func(h *Hub) {
		if now != nil {
			h.nowFn = now
		}
	}
}

// WithHubClientFactory overrides how the Hub constructs per-indexer Clients.
func WithHubClientFactory(fn ClientFactory) HubOption {
	return func(h *Hub) {
		if fn != nil {
			h.clientFactory = fn
		}
	}
}

// WithHubRedactor attaches an additional secret redactor for Hub error messages and stats.
func WithHubRedactor(r *config.Redactor) HubOption {
	return func(h *Hub) {
		if r != nil {
			h.redactor = r
		}
	}
}

// IndexerErrorDetail describes a non-fatal per-indexer failure or backoff skip during a Hub query.
type IndexerErrorDetail struct {
	IndexerID   int64  `json:"indexerId"`
	IndexerName string `json:"indexerName"`
	Blocked     bool   `json:"blocked,omitempty"`
	Error       string `json:"error"`
	Err         error  `json:"-"`
}

// HubSearchResult aggregates deduplicated releases and partial per-indexer errors.
type HubSearchResult struct {
	Releases  []domain.ReleaseInfo `json:"releases"`
	Parsed    []ParsedRelease      `json:"parsed,omitempty"`
	AllParsed []ParsedRelease      `json:"-"`
	Errors    []IndexerErrorDetail `json:"errors,omitempty"`
}

// Hub coordinates parallel multi-indexer search, backoff, proxy selection, deduplication, and stats telemetry.
type Hub struct {
	backoff       *BackoffTracker
	stats         StatsRecorder
	maxConc       int
	perIdxTimeout time.Duration
	nowFn         func() time.Time
	clientFactory ClientFactory
	redactor      *config.Redactor
}

// NewHub constructs a Prowlarr-style indexer Hub.
func NewHub(opts ...HubOption) *Hub {
	h := &Hub{
		backoff:       NewBackoffTracker(),
		maxConc:       defaultHubConcurrency,
		perIdxTimeout: defaultHubTimeout,
		nowFn:         func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.clientFactory == nil {
		h.clientFactory = h.defaultClientFactory
	}
	return h
}

// Backoff returns the Hub's BackoffTracker.
func (h *Hub) Backoff() *BackoffTracker {
	return h.backoff
}

// Stats returns the Hub's StatsRecorder (may be nil).
func (h *Hub) Stats() StatsRecorder {
	return h.stats
}

func (h *Hub) defaultClientFactory(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (Client, error) {
	httpClient, err := NewProxyHTTPClient(proxy, h.perIdxTimeout)
	if err != nil {
		return nil, err
	}
	opts := []Option{
		WithHTTPClient(httpClient),
		WithTimeout(h.perIdxTimeout),
		WithClock(h.nowFn),
	}
	if h.redactor != nil {
		opts = append(opts, WithRedactor(h.redactor))
	}
	client, err := NewClient(cfg, opts...)
	if err != nil {
		if httpClient.Transport != nil {
			httpClient.CloseIdleConnections()
		}
		return nil, err
	}
	if httpClient.Transport != nil {
		if nc, ok := client.(*nabClient); ok {
			nc.ownsTransport = true
		}
	}
	return client, nil
}

// TestIndexer tests an indexer with the same client and proxy selection used for search.
func (h *Hub) TestIndexer(ctx context.Context, cfg domain.IndexerConfig, proxies []domain.IndexerProxyConfig) error {
	client, err := h.clientFactory(cfg, ResolveProxy(cfg.Tags, proxies))
	if err != nil {
		return err
	}
	if closer, ok := client.(interface{ closeIdleConnections() }); ok {
		defer closer.closeIdleConnections()
	}
	ctx, cancel := context.WithTimeout(ctx, h.perIdxTimeout)
	defer cancel()
	_, err = client.Test(ctx)
	return err
}

// SearchMovies fans out a movie search across all enabled indexers.
func (h *Hub) SearchMovies(
	ctx context.Context,
	indexers []domain.IndexerConfig,
	proxies []domain.IndexerProxyConfig,
	query MovieQuery,
) HubSearchResult {
	summary := query.Title
	if summary == "" && query.TMDBID > 0 {
		summary = fmt.Sprintf("tmdbid:%d", query.TMDBID)
	} else if summary == "" && query.IMDbID != "" {
		summary = query.IMDbID
	}

	return h.fanOut(ctx, indexers, proxies, domain.IndexerStatEventQuery, summary, nil, func(idxCtx context.Context, cfg domain.IndexerConfig, client Client) ([]ParsedRelease, error) {
		if nc, ok := client.(*nabClient); ok {
			params := urlValuesForMovie(query, nc.removeYear)
			reqURL := nc.buildQueryURL("movie", params)
			body, err := nc.fetchAPI(idxCtx, reqURL)
			if err != nil {
				return nil, err
			}
			return nc.parseRSSFeedDetailed(body)
		}
		rels, err := client.SearchMovie(idxCtx, query)
		if err != nil {
			return nil, err
		}
		return wrapReleases(rels), nil
	})
}

// SearchTV fans out a t=tvsearch query across all enabled indexers.
func (h *Hub) SearchTV(
	ctx context.Context,
	indexers []domain.IndexerConfig,
	proxies []domain.IndexerProxyConfig,
	query TVSearchQuery,
) HubSearchResult {
	summary := query.Title
	if summary == "" && query.TVDBID > 0 {
		summary = fmt.Sprintf("tvdbid:%d", query.TVDBID)
	} else if summary == "" && query.IMDbID != "" {
		summary = query.IMDbID
	}
	cats := query.Categories
	if len(cats) == 0 {
		cats = defaultTVCategories
	}

	return h.fanOut(ctx, indexers, proxies, domain.IndexerStatEventQuery, summary, cats, func(idxCtx context.Context, cfg domain.IndexerConfig, client Client) ([]ParsedRelease, error) {
		if nc, ok := client.(*nabClient); ok {
			return nc.SearchParsed(idxCtx, SearchQuery{
				Type:       QueryTypeTVSearch,
				MediaType:  domain.MediaTypeSeries,
				Query:      tvFallbackQuery(query),
				TVDBID:     query.TVDBID,
				IMDbID:     query.IMDbID,
				Season:     query.Season,
				Episode:    query.Episode,
				Categories: query.Categories,
			})
		}
		if sc, ok := client.(SearchClient); ok {
			rels, err := sc.SearchTV(idxCtx, query)
			if err != nil {
				return nil, err
			}
			return wrapReleases(rels), nil
		}
		return nil, fmt.Errorf("indexer %q client does not support tvsearch", cfg.Name)
	})
}

// SearchGeneral fans out a unified SearchQuery (t=search, t=movie, or t=tvsearch) across enabled indexers.
func (h *Hub) SearchGeneral(
	ctx context.Context,
	indexers []domain.IndexerConfig,
	proxies []domain.IndexerProxyConfig,
	query SearchQuery,
) HubSearchResult {
	summary := strings.TrimSpace(query.Query)
	if summary == "" {
		switch {
		case query.TVDBID > 0:
			summary = fmt.Sprintf("tvdbid:%d", query.TVDBID)
		case query.TMDBID > 0:
			summary = fmt.Sprintf("tmdbid:%d", query.TMDBID)
		case query.IMDbID != "":
			summary = query.IMDbID
		}
	}

	return h.fanOut(ctx, indexers, proxies, domain.IndexerStatEventQuery, summary, query.Categories, func(idxCtx context.Context, cfg domain.IndexerConfig, client Client) ([]ParsedRelease, error) {
		if sc, ok := client.(SearchClient); ok {
			return sc.SearchParsed(idxCtx, query)
		}
		if resolveQueryType(query) == QueryTypeMovie {
			rels, err := client.SearchMovie(idxCtx, MovieQuery{
				Title:  query.Query,
				Year:   query.Year,
				TMDBID: query.TMDBID,
				IMDbID: query.IMDbID,
			})
			if err != nil {
				return nil, err
			}
			return wrapReleases(rels), nil
		}
		return nil, fmt.Errorf("indexer %q client does not support general search", cfg.Name)
	})
}

// FetchRSS fetches recent movie RSS releases across all enabled indexers.
func (h *Hub) FetchRSS(
	ctx context.Context,
	indexers []domain.IndexerConfig,
	proxies []domain.IndexerProxyConfig,
) HubSearchResult {
	return h.fanOut(ctx, indexers, proxies, domain.IndexerStatEventRSS, "", nil, func(idxCtx context.Context, _ domain.IndexerConfig, client Client) ([]ParsedRelease, error) {
		if sc, ok := client.(SearchClient); ok {
			return sc.FetchRSSParsed(idxCtx, domain.MediaTypeMovie)
		}
		rels, err := client.FetchRSS(idxCtx)
		if err != nil {
			return nil, err
		}
		return wrapReleases(rels), nil
	})
}

// FetchRSSTV fetches recent TV RSS releases (t=tvsearch) across all enabled indexers.
func (h *Hub) FetchRSSTV(
	ctx context.Context,
	indexers []domain.IndexerConfig,
	proxies []domain.IndexerProxyConfig,
) HubSearchResult {
	return h.fanOut(ctx, indexers, proxies, domain.IndexerStatEventRSS, "", defaultTVCategories, func(idxCtx context.Context, cfg domain.IndexerConfig, client Client) ([]ParsedRelease, error) {
		if sc, ok := client.(SearchClient); ok {
			return sc.FetchRSSParsed(idxCtx, domain.MediaTypeSeries)
		}
		return nil, fmt.Errorf("indexer %q client does not support TV RSS", cfg.Name)
	})
}

// RecordGrab records a release grab outcome into the Hub's StatsRecorder (no-op if StatsRecorder is nil).
func (h *Hub) RecordGrab(
	ctx context.Context,
	indexerID int64,
	query string,
	categories []int,
	ok bool,
	elapsed time.Duration,
	errMsg string,
) error {
	if h == nil || h.stats == nil {
		return nil
	}
	var resultCount int
	if ok {
		resultCount = 1
	}
	return h.stats.Record(ctx, domain.IndexerStatEvent{
		IndexerID:    indexerID,
		EventType:    domain.IndexerStatEventGrab,
		Query:        query,
		Categories:   categories,
		Successful:   ok,
		ElapsedMS:    max(0, elapsed.Milliseconds()),
		ResultCount:  resultCount,
		ErrorMessage: h.redactText(errMsg),
		Date:         h.nowFn(),
	})
}

func (h *Hub) fanOut(
	ctx context.Context,
	indexers []domain.IndexerConfig,
	proxies []domain.IndexerProxyConfig,
	eventType domain.IndexerStatEventType,
	queryText string,
	categories []int,
	fn func(ctx context.Context, cfg domain.IndexerConfig, client Client) ([]ParsedRelease, error),
) HubSearchResult {
	var enabled []domain.IndexerConfig
	for _, cfg := range indexers {
		if cfg.Enabled {
			enabled = append(enabled, cfg)
		}
	}
	if len(enabled) == 0 {
		return HubSearchResult{}
	}

	sem := make(chan struct{}, max(1, h.maxConc))
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		allParsed []ParsedRelease
		allErrors []IndexerErrorDetail
	)

	for _, cfg := range enabled {
		wg.Add(1)
		go func(idxCfg domain.IndexerConfig) {
			defer wg.Done()

			if h.backoff != nil {
				if blocked, until := h.backoff.IsBlocked(idxCfg.ID); blocked {
					mu.Lock()
					allErrors = append(allErrors, IndexerErrorDetail{
						IndexerID:   idxCfg.ID,
						IndexerName: idxCfg.Name,
						Blocked:     true,
						Error:       fmt.Sprintf("indexer %q in backoff until %s", idxCfg.Name, until.UTC().Format(time.RFC3339)),
					})
					mu.Unlock()
					return
				}
			}

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				allErrors = append(allErrors, IndexerErrorDetail{
					IndexerID:   idxCfg.ID,
					IndexerName: idxCfg.Name,
					Error:       ctx.Err().Error(),
					Err:         ctx.Err(),
				})
				mu.Unlock()
				return
			}

			proxy := ResolveProxy(idxCfg.Tags, proxies)
			start := h.nowFn()
			client, err := h.clientFactory(idxCfg, proxy)
			if err != nil {
				elapsedMS := max(0, h.nowFn().Sub(start).Milliseconds())
				redactedErr := h.redactForConfig(idxCfg, proxy, err.Error())
				recordStat(ctx, h.stats, domain.IndexerStatEvent{
					IndexerID:    idxCfg.ID,
					EventType:    eventType,
					Query:        queryText,
					Categories:   categories,
					Successful:   false,
					ElapsedMS:    elapsedMS,
					ErrorMessage: redactedErr,
					Date:         h.nowFn(),
				})
				mu.Lock()
				allErrors = append(allErrors, IndexerErrorDetail{
					IndexerID:   idxCfg.ID,
					IndexerName: idxCfg.Name,
					Error:       redactedErr,
					Err:         err,
				})
				mu.Unlock()
				return
			}
			if closer, ok := client.(interface{ closeIdleConnections() }); ok {
				defer closer.closeIdleConnections()
			}

			idxCtx, cancel := context.WithTimeout(ctx, h.perIdxTimeout)
			defer cancel()

			parsed, err := fn(idxCtx, idxCfg, client)
			elapsedMS := max(0, h.nowFn().Sub(start).Milliseconds())

			if err != nil {
				if h.backoff != nil && ctx.Err() == nil {
					var retryAfter time.Duration
					var idxErr *IndexerError
					if errors.As(err, &idxErr) {
						retryAfter = idxErr.RetryAfter
					}
					h.backoff.RecordFailure(idxCfg.ID, retryAfter)
				}
				redactedErr := h.redactForConfig(idxCfg, proxy, err.Error())
				recordStat(ctx, h.stats, domain.IndexerStatEvent{
					IndexerID:    idxCfg.ID,
					EventType:    eventType,
					Query:        queryText,
					Categories:   categories,
					Successful:   false,
					ElapsedMS:    elapsedMS,
					ErrorMessage: redactedErr,
					Date:         h.nowFn(),
				})
				mu.Lock()
				allErrors = append(allErrors, IndexerErrorDetail{
					IndexerID:   idxCfg.ID,
					IndexerName: idxCfg.Name,
					Error:       redactedErr,
					Err:         err,
				})
				mu.Unlock()
				return
			}

			if h.backoff != nil {
				h.backoff.RecordSuccess(idxCfg.ID)
			}
			for i := range parsed {
				if parsed[i].Release.IndexerID == 0 {
					parsed[i].Release.IndexerID = idxCfg.ID
				}
				if parsed[i].Release.Indexer == "" {
					parsed[i].Release.Indexer = idxCfg.Name
				}
				if parsed[i].Release.IndexerPriority == 0 {
					parsed[i].Release.IndexerPriority = idxCfg.Priority
				}
			}

			recordStat(ctx, h.stats, domain.IndexerStatEvent{
				IndexerID:   idxCfg.ID,
				EventType:   eventType,
				Query:       queryText,
				Categories:  categories,
				Successful:  true,
				ElapsedMS:   elapsedMS,
				ResultCount: len(parsed),
				Date:        h.nowFn(),
			})

			mu.Lock()
			allParsed = append(allParsed, parsed...)
			mu.Unlock()
		}(cfg)
	}

	wg.Wait()

	deduped := deduplicateAndSortReleases(allParsed)
	sortedAll := sortParsedReleases(allParsed)
	sort.Slice(allErrors, func(i, j int) bool {
		return allErrors[i].IndexerID < allErrors[j].IndexerID
	})

	return HubSearchResult{
		Releases:  extractReleases(deduped),
		Parsed:    deduped,
		AllParsed: sortedAll,
		Errors:    allErrors,
	}
}

func (h *Hub) redactText(s string) string {
	if s == "" {
		return ""
	}
	if h.redactor != nil {
		return h.redactor.RedactString(s)
	}
	return config.NewRedactor().RedactString(s)
}

func (h *Hub) redactForConfig(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig, s string) string {
	if s == "" {
		return ""
	}
	var secrets []string
	switch st := cfg.Settings.(type) {
	case domain.TorznabSettings:
		if st.APIKey != "" {
			secrets = append(secrets, st.APIKey)
		}
	case domain.NewznabSettings:
		if st.APIKey != "" {
			secrets = append(secrets, st.APIKey)
		}
	}
	if proxy != nil && proxy.Password != "" {
		secrets = append(secrets, proxy.Password)
	}
	out := config.NewRedactor(secrets...).RedactString(s)
	if h.redactor != nil {
		out = h.redactor.RedactString(out)
	}
	return out
}

func urlValuesForMovie(query MovieQuery, removeYear bool) map[string][]string {
	params := make(map[string][]string)
	title := strings.TrimSpace(query.Title)
	imdbDigits := normalizeIMDbDigits(query.IMDbID)
	if query.TMDBID > 0 {
		params["tmdbid"] = []string{strconv.Itoa(query.TMDBID)}
	}
	if imdbDigits != "" {
		params["imdbid"] = []string{imdbDigits}
	}
	if query.TMDBID <= 0 && imdbDigits == "" && title != "" {
		q := title
		if query.Year > 0 && !removeYear {
			q = fmt.Sprintf("%s %d", title, query.Year)
		}
		params["q"] = []string{q}
	}
	return params
}

func tvFallbackQuery(query TVSearchQuery) string {
	if query.TVDBID > 0 || normalizeIMDbDigits(query.IMDbID) != "" {
		return ""
	}
	return strings.TrimSpace(query.Title)
}

func wrapReleases(rels []domain.ReleaseInfo) []ParsedRelease {
	out := make([]ParsedRelease, len(rels))
	for i := range rels {
		out[i] = ParsedRelease{Release: rels[i]}
	}
	return out
}

func deduplicateAndSortReleases(items []ParsedRelease) []ParsedRelease {
	if len(items) == 0 {
		return nil
	}

	deduped := make([]ParsedRelease, 0, len(items))
	byHash := make(map[string]int, len(items))
	byGUID := make(map[string]int, len(items))

	for _, item := range items {
		hashKey := strings.ToLower(strings.TrimSpace(item.Release.InfoHash))
		guidKey := strings.TrimSpace(item.Release.GUID)

		existingIdx := -1
		if hashKey != "" {
			if idx, ok := byHash[hashKey]; ok {
				existingIdx = idx
			}
		}
		if existingIdx < 0 && guidKey != "" {
			if idx, ok := byGUID[guidKey]; ok {
				existingIdx = idx
			}
		}

		if existingIdx >= 0 {
			if isBetterRelease(item.Release, deduped[existingIdx].Release) {
				deduped[existingIdx] = item
				if hashKey != "" {
					byHash[hashKey] = existingIdx
				}
				if guidKey != "" {
					byGUID[guidKey] = existingIdx
				}
			}
			continue
		}

		idx := len(deduped)
		deduped = append(deduped, item)
		if hashKey != "" {
			byHash[hashKey] = idx
		}
		if guidKey != "" {
			byGUID[guidKey] = idx
		}
	}

	return sortParsedReleases(deduped)
}

func sortParsedReleases(items []ParsedRelease) []ParsedRelease {
	if len(items) == 0 {
		return nil
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i].Release, items[j].Release
		sa, sb := effectiveSeeders(a.Seeders), effectiveSeeders(b.Seeders)
		if sa != sb {
			return sa > sb
		}
		if a.IndexerPriority != b.IndexerPriority {
			return a.IndexerPriority < b.IndexerPriority
		}
		if !a.PublishDate.Equal(b.PublishDate) {
			return a.PublishDate.After(b.PublishDate)
		}
		if a.Size != b.Size {
			return a.Size > b.Size
		}
		return a.Title < b.Title
	})
	return items
}

func isBetterRelease(cand, cur domain.ReleaseInfo) bool {
	cs, es := effectiveSeeders(cand.Seeders), effectiveSeeders(cur.Seeders)
	if cs != es {
		return cs > es
	}
	if cand.IndexerPriority != cur.IndexerPriority {
		return cand.IndexerPriority < cur.IndexerPriority
	}
	if cand.Size != cur.Size {
		return cand.Size > cur.Size
	}
	return cand.PublishDate.After(cur.PublishDate)
}

func effectiveSeeders(s *int) int {
	if s == nil {
		return -1
	}
	return *s
}

type rssOutDocument struct {
	XMLName xml.Name      `xml:"rss"`
	Version string        `xml:"version,attr"`
	Torznab string        `xml:"xmlns:torznab,attr"`
	Channel rssOutChannel `xml:"channel"`
}

type rssOutChannel struct {
	Title       string       `xml:"title"`
	Description string       `xml:"description,omitempty"`
	Items       []rssOutItem `xml:"item"`
}

type rssOutItem struct {
	Title     string            `xml:"title"`
	GUID      rssOutGUID        `xml:"guid"`
	Link      string            `xml:"link,omitempty"`
	Comments  string            `xml:"comments,omitempty"`
	PubDate   string            `xml:"pubDate,omitempty"`
	Size      int64             `xml:"size,omitempty"`
	Enclosure *rssOutEnclosure  `xml:"enclosure,omitempty"`
	Attrs     []rssOutTorznabAt `xml:"torznab:attr"`
}

type rssOutGUID struct {
	IsPermaLink string `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

type rssOutEnclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type rssOutTorznabAt struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

// RenderTorznabXML serializes releases into a Torznab/Newznab RSS 2.0 XML document.
func RenderTorznabXML(releases []domain.ReleaseInfo, title string) ([]byte, error) {
	return RenderTorznabXMLWithAttrs(wrapReleases(releases), title)
}

// RenderTorznabXMLWithAttrs serializes ParsedRelease items (including TV attributes) into Torznab RSS 2.0 XML.
func RenderTorznabXMLWithAttrs(releases []ParsedRelease, title string) ([]byte, error) {
	feedTitle := strings.TrimSpace(title)
	if feedTitle == "" {
		feedTitle = "Telecine Torznab"
	}

	items := make([]rssOutItem, 0, len(releases))
	for _, entry := range releases {
		rel := entry.Release
		attrs := entry.Attrs

		guidVal := rel.GUID
		if guidVal == "" {
			guidVal = rel.DownloadURL
		}
		if guidVal == "" {
			guidVal = rel.Title
		}

		linkVal := rel.InfoURL
		if linkVal == "" && rel.DownloadURL != "" {
			linkVal = rel.DownloadURL
		}

		var enc *rssOutEnclosure
		if rel.DownloadURL != "" {
			mimeType := "application/x-bittorrent"
			if rel.Protocol == domain.ProtocolUsenet {
				mimeType = "application/x-nzb"
			}
			enc = &rssOutEnclosure{
				URL:    rel.DownloadURL,
				Length: max(0, rel.Size),
				Type:   mimeType,
			}
		}

		pubDate := ""
		if !rel.PublishDate.IsZero() {
			pubDate = rel.PublishDate.UTC().Format(time.RFC1123Z)
		}

		var outAttrs []rssOutTorznabAt
		if rel.Size > 0 {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "size", Value: strconv.FormatInt(rel.Size, 10)})
		}
		for _, cat := range attrs.Categories {
			if cat > 0 {
				outAttrs = append(outAttrs, rssOutTorznabAt{Name: "category", Value: strconv.Itoa(cat)})
			}
		}
		if rel.Seeders != nil {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "seeders", Value: strconv.Itoa(*rel.Seeders)})
		}
		if rel.Peers != nil {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "peers", Value: strconv.Itoa(*rel.Peers)})
		}
		if attrs.Grabs != nil {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "grabs", Value: strconv.Itoa(*attrs.Grabs)})
		}
		if rel.InfoHash != "" {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "infohash", Value: strings.ToLower(rel.InfoHash)})
		}
		if rel.MagnetURL != "" {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "magneturl", Value: rel.MagnetURL})
		}
		if rel.TMDBID > 0 {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "tmdbid", Value: strconv.Itoa(rel.TMDBID)})
		}
		if imdbDigits := formatIMDbDigits(rel.IMDbID); imdbDigits != "" {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "imdb", Value: imdbDigits})
		}
		if attrs.TVDBID > 0 {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "tvdbid", Value: strconv.Itoa(attrs.TVDBID)})
		}
		if attrs.RageID > 0 {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "rageid", Value: strconv.Itoa(attrs.RageID)})
		}
		if attrs.TVMazeID > 0 {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "tvmazeid", Value: strconv.Itoa(attrs.TVMazeID)})
		}
		if attrs.Season != nil {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "season", Value: strconv.Itoa(*attrs.Season)})
		}
		if attrs.Episode != nil {
			outAttrs = append(outAttrs, rssOutTorznabAt{Name: "episode", Value: strconv.Itoa(*attrs.Episode)})
		}

		outAttrs = append(outAttrs, renderFlagAttrs(rel.IndexerFlags)...)

		if len(rel.Languages) > 0 {
			names := make([]string, 0, len(rel.Languages))
			for _, lang := range rel.Languages {
				if lang.Name != "" && lang.ID != domain.LanguageUnknown.ID {
					names = append(names, lang.Name)
				}
			}
			if len(names) > 0 {
				outAttrs = append(outAttrs, rssOutTorznabAt{Name: "language", Value: strings.Join(names, ", ")})
			}
		}

		items = append(items, rssOutItem{
			Title:     rel.Title,
			GUID:      rssOutGUID{IsPermaLink: "false", Value: guidVal},
			Link:      linkVal,
			Comments:  rel.CommentURL,
			PubDate:   pubDate,
			Size:      max(0, rel.Size),
			Enclosure: enc,
			Attrs:     outAttrs,
		})
	}

	doc := rssOutDocument{
		Version: "2.0",
		Torznab: torznabXMLNamespace,
		Channel: rssOutChannel{
			Title:       feedTitle,
			Description: feedTitle,
			Items:       items,
		},
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode torznab xml: %w", err)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func renderFlagAttrs(flags domain.IndexerFlag) []rssOutTorznabAt {
	if flags == 0 {
		return nil
	}
	var attrs []rssOutTorznabAt
	switch {
	case flags.Has(domain.IndexerFlagGFreeleech):
		attrs = append(attrs, rssOutTorznabAt{Name: "downloadvolumefactor", Value: "0"})
	case flags.Has(domain.IndexerFlagGFreeleech75):
		attrs = append(attrs, rssOutTorznabAt{Name: "downloadvolumefactor", Value: "0.25"})
	case flags.Has(domain.IndexerFlagGHalfleech):
		attrs = append(attrs, rssOutTorznabAt{Name: "downloadvolumefactor", Value: "0.5"})
	case flags.Has(domain.IndexerFlagGFreeleech25):
		attrs = append(attrs, rssOutTorznabAt{Name: "downloadvolumefactor", Value: "0.75"})
	}
	if flags.Has(domain.IndexerFlagGDoubleUpload) {
		attrs = append(attrs, rssOutTorznabAt{Name: "uploadvolumefactor", Value: "2"})
	}

	var tags []string
	if flags.Has(domain.IndexerFlagGInternal) {
		tags = append(tags, "internal")
	}
	if flags.Has(domain.IndexerFlagGScene) {
		tags = append(tags, "scene")
	}
	if flags.Has(domain.IndexerFlagNuked) {
		tags = append(tags, "nuked")
	}
	if flags.Has(domain.IndexerFlagPTPGolden) {
		tags = append(tags, "ptp_golden")
	}
	if flags.Has(domain.IndexerFlagPTPApproved) {
		tags = append(tags, "ptp_approved")
	}
	for _, tag := range tags {
		attrs = append(attrs, rssOutTorznabAt{Name: "tag", Value: tag})
	}
	return attrs
}

type capsOutDocument struct {
	XMLName    xml.Name         `xml:"caps"`
	Server     capsOutServer    `xml:"server"`
	Limits     capsOutLimits    `xml:"limits"`
	Searching  capsOutSearching `xml:"searching"`
	Categories capsOutCats      `xml:"categories"`
}

type capsOutServer struct {
	Version string `xml:"version,attr"`
	Title   string `xml:"title,attr"`
}

type capsOutLimits struct {
	Max     int `xml:"max,attr"`
	Default int `xml:"default,attr"`
}

type capsOutSearching struct {
	Search      *capsOutSearch `xml:"search,omitempty"`
	TVSearch    *capsOutSearch `xml:"tv-search,omitempty"`
	MovieSearch *capsOutSearch `xml:"movie-search,omitempty"`
}

type capsOutSearch struct {
	Available       string `xml:"available,attr"`
	SupportedParams string `xml:"supportedParams,attr"`
}

type capsOutCats struct {
	Categories []capsOutCat `xml:"category"`
}

type capsOutCat struct {
	ID      int          `xml:"id,attr"`
	Name    string       `xml:"name,attr"`
	Subcats []capsOutCat `xml:"subcat,omitempty"`
}

// RenderTorznabCapsXML serializes Capabilities into a Torznab/Newznab t=caps XML document.
func RenderTorznabCapsXML(caps Capabilities, title string) ([]byte, error) {
	serverTitle := strings.TrimSpace(title)
	if serverTitle == "" {
		serverTitle = "Telecine"
	}

	searchParams := "q"
	movieParams := strings.Join(caps.MovieSupportedParams, ",")
	if movieParams == "" {
		var p []string
		p = append(p, "q")
		if caps.SupportsIMDbID {
			p = append(p, "imdbid")
		}
		if caps.SupportsTMDBID {
			p = append(p, "tmdbid")
		}
		movieParams = strings.Join(p, ",")
	}

	tvParams := strings.Join(caps.TVSupportedParams, ",")
	if tvParams == "" {
		var p []string
		p = append(p, "q")
		if caps.SupportsTVDBID {
			p = append(p, "tvdbid")
		}
		if caps.SupportsIMDbID {
			p = append(p, "imdbid")
		}
		if caps.SupportsRageID {
			p = append(p, "rageid")
		}
		if caps.SupportsTVMazeID {
			p = append(p, "tvmazeid")
		}
		p = append(p, "season", "ep")
		tvParams = strings.Join(p, ",")
	}

	doc := capsOutDocument{
		Server: capsOutServer{
			Version: "1.0",
			Title:   serverTitle,
		},
		Limits: capsOutLimits{
			Max:     100,
			Default: 100,
		},
		Searching: capsOutSearching{
			Search: &capsOutSearch{
				Available:       boolToYesNo(caps.SearchAvailable),
				SupportedParams: searchParams,
			},
			TVSearch: &capsOutSearch{
				Available:       boolToYesNo(caps.TVSearchAvailable),
				SupportedParams: tvParams,
			},
			MovieSearch: &capsOutSearch{
				Available:       boolToYesNo(caps.MovieSearchAvailable),
				SupportedParams: movieParams,
			},
		},
		Categories: capsOutCats{
			Categories: convertOutCategories(caps.Categories),
		},
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode torznab caps xml: %w", err)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func boolToYesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func convertOutCategories(cats []Category) []capsOutCat {
	if len(cats) == 0 {
		return nil
	}
	out := make([]capsOutCat, len(cats))
	for i, c := range cats {
		out[i] = capsOutCat{
			ID:      c.ID,
			Name:    c.Name,
			Subcats: convertOutCategories(c.Subcategories),
		}
	}
	return out
}
