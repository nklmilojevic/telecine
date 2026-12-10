package indexer

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

const (
	defaultIndexerTimeout = 30 * time.Second
	defaultUserAgent      = "telecine/1.0"
	maxAPIResponseSize    = 16 << 20 // 16 MiB
	maxDownloadSize       = 16 << 20 // 16 MiB
	maxHTTPDirections     = 10
)

var defaultTVCategories = []int{5000, 5030, 5040}

type nabClient struct {
	cfg                  domain.IndexerConfig
	endpointURL          *url.URL
	apiKey               string
	categories           []int
	additionalParameters string
	removeYear           bool
	httpClient           *http.Client
	ownsTransport        bool
	userAgent            string
	nowFn                func() time.Time
	redact               func(string) string
}

func (c *nabClient) closeIdleConnections() {
	if c != nil && c.ownsTransport && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *nabClient) Config() domain.IndexerConfig {
	return c.cfg
}

func (c *nabClient) protocol() domain.Protocol {
	if c.cfg.Kind == domain.IndexerKindTorznab {
		return domain.ProtocolTorrent
	}
	return domain.ProtocolUsenet
}

func (c *nabClient) Test(ctx context.Context) (*Capabilities, error) {
	reqURL := c.buildQueryURL("caps", nil)
	body, err := c.fetchAPI(ctx, reqURL)
	if err != nil {
		return nil, err
	}
	return parseCapabilitiesXML(body, c.redact)
}

func (c *nabClient) FetchRSS(ctx context.Context) ([]domain.ReleaseInfo, error) {
	parsed, err := c.FetchRSSParsed(ctx, domain.MediaTypeMovie)
	if err != nil {
		return nil, err
	}
	return extractReleases(parsed), nil
}

func (c *nabClient) FetchRSSTV(ctx context.Context) ([]domain.ReleaseInfo, error) {
	parsed, err := c.FetchRSSParsed(ctx, domain.MediaTypeSeries)
	if err != nil {
		return nil, err
	}
	return extractReleases(parsed), nil
}

func (c *nabClient) FetchRSSParsed(ctx context.Context, mediaType domain.MediaType) ([]ParsedRelease, error) {
	action := "movie"
	var extra url.Values
	if mediaType == domain.MediaTypeSeries {
		action = string(QueryTypeTVSearch)
		extra = url.Values{}
		setCategoryParam(extra, c.resolveTVCategories(nil))
	}
	reqURL := c.buildQueryURL(action, extra)
	body, err := c.fetchAPI(ctx, reqURL)
	if err != nil {
		return nil, err
	}
	return c.parseRSSFeedDetailed(body)
}

func (c *nabClient) SearchMovie(ctx context.Context, query MovieQuery) ([]domain.ReleaseInfo, error) {
	title := strings.TrimSpace(query.Title)
	imdbDigits := normalizeIMDbDigits(query.IMDbID)
	if query.TMDBID <= 0 && imdbDigits == "" && title == "" {
		return nil, errors.New("movie query requires title, tmdbId, or imdbId")
	}

	params := url.Values{}
	if query.TMDBID > 0 {
		params.Set("tmdbid", strconv.Itoa(query.TMDBID))
	}
	if imdbDigits != "" {
		params.Set("imdbid", imdbDigits)
	}
	if query.TMDBID <= 0 && imdbDigits == "" && title != "" {
		q := title
		if query.Year > 0 && !c.removeYear {
			q = fmt.Sprintf("%s %d", title, query.Year)
		}
		params.Set("q", q)
	}

	reqURL := c.buildQueryURL("movie", params)
	body, err := c.fetchAPI(ctx, reqURL)
	if err != nil {
		return nil, err
	}
	return c.parseRSSFeed(body)
}

func (c *nabClient) SearchTV(ctx context.Context, query TVSearchQuery) ([]domain.ReleaseInfo, error) {
	title := strings.TrimSpace(query.Title)
	imdbDigits := normalizeIMDbDigits(query.IMDbID)
	if query.TVDBID <= 0 && imdbDigits == "" && title == "" {
		return nil, errors.New("tv search requires title, tvdbId, or imdbId")
	}

	params := url.Values{}
	if query.TVDBID > 0 {
		params.Set("tvdbid", strconv.Itoa(query.TVDBID))
	}
	if imdbDigits != "" {
		params.Set("imdbid", imdbDigits)
	}
	if query.Season != nil {
		params.Set("season", strconv.Itoa(*query.Season))
	}
	if query.Episode != nil {
		params.Set("ep", strconv.Itoa(*query.Episode))
	}
	if query.TVDBID <= 0 && imdbDigits == "" && title != "" {
		params.Set("q", title)
	}
	setCategoryParam(params, c.resolveTVCategories(query.Categories))

	reqURL := c.buildQueryURL(string(QueryTypeTVSearch), params)
	body, err := c.fetchAPI(ctx, reqURL)
	if err != nil {
		return nil, err
	}
	return c.parseRSSFeed(body)
}

func (c *nabClient) SearchGeneral(ctx context.Context, query SearchQuery) ([]domain.ReleaseInfo, error) {
	parsed, err := c.SearchParsed(ctx, query)
	if err != nil {
		return nil, err
	}
	return extractReleases(parsed), nil
}

func (c *nabClient) SearchParsed(ctx context.Context, query SearchQuery) ([]ParsedRelease, error) {
	action := resolveQueryType(query)
	if action != QueryTypeSearch && action != QueryTypeMovie && action != QueryTypeTVSearch {
		return nil, fmt.Errorf("unsupported search query type %q", action)
	}

	params := url.Values{}
	title := strings.TrimSpace(query.Query)
	imdbDigits := normalizeIMDbDigits(query.IMDbID)

	if query.TMDBID > 0 {
		params.Set("tmdbid", strconv.Itoa(query.TMDBID))
	}
	if query.TVDBID > 0 {
		params.Set("tvdbid", strconv.Itoa(query.TVDBID))
	}
	if imdbDigits != "" {
		params.Set("imdbid", imdbDigits)
	}
	if query.Season != nil {
		params.Set("season", strconv.Itoa(*query.Season))
	}
	if query.Episode != nil {
		params.Set("ep", strconv.Itoa(*query.Episode))
	}
	if title != "" {
		q := title
		if action == QueryTypeMovie && query.TMDBID <= 0 && imdbDigits == "" && query.Year > 0 && !c.removeYear {
			q = fmt.Sprintf("%s %d", title, query.Year)
		}
		params.Set("q", q)
	}
	if query.Limit > 0 {
		params.Set("limit", strconv.Itoa(query.Limit))
	}
	if query.Offset > 0 {
		params.Set("offset", strconv.Itoa(query.Offset))
	}

	switch action {
	case QueryTypeTVSearch:
		setCategoryParam(params, c.resolveTVCategories(query.Categories))
	default:
		if len(query.Categories) > 0 {
			setCategoryParam(params, query.Categories)
		}
	}

	reqURL := c.buildQueryURL(string(action), params)
	body, err := c.fetchAPI(ctx, reqURL)
	if err != nil {
		return nil, err
	}
	return c.parseRSSFeedDetailed(body)
}

func resolveQueryType(q SearchQuery) QueryType {
	if q.Type != "" {
		return q.Type
	}
	switch q.MediaType {
	case domain.MediaTypeSeries:
		return QueryTypeTVSearch
	case domain.MediaTypeMovie:
		return QueryTypeMovie
	}
	if q.TVDBID > 0 || q.Season != nil || q.Episode != nil {
		return QueryTypeTVSearch
	}
	if q.TMDBID > 0 {
		return QueryTypeMovie
	}
	return QueryTypeSearch
}

func (c *nabClient) resolveTVCategories(override []int) []int {
	if len(override) > 0 {
		return override
	}
	var tvCats []int
	for _, cat := range c.categories {
		if cat >= 5000 && cat < 6000 {
			tvCats = append(tvCats, cat)
		}
	}
	if len(tvCats) > 0 {
		return tvCats
	}
	return defaultTVCategories
}

func setCategoryParam(params url.Values, cats []int) {
	if len(cats) == 0 {
		return
	}
	parts := make([]string, len(cats))
	for i, cat := range cats {
		parts[i] = strconv.Itoa(cat)
	}
	params.Set("cat", strings.Join(parts, ","))
}

func extractReleases(parsed []ParsedRelease) []domain.ReleaseInfo {
	out := make([]domain.ReleaseInfo, len(parsed))
	for i := range parsed {
		out[i] = parsed[i].Release
	}
	return out
}

func (c *nabClient) FetchDownload(ctx context.Context, downloadURL string) (*DownloadedPayload, error) {
	trimmed := strings.TrimSpace(downloadURL)
	if trimmed == "" {
		return nil, errors.New("download URL is required")
	}

	if isMagnetURI(trimmed) {
		magnet, err := ParseMagnet(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%s", c.redact(err.Error()))
		}
		return &DownloadedPayload{
			Protocol:  domain.ProtocolTorrent,
			MagnetURL: trimmed,
			Magnet:    magnet,
		}, nil
	}

	parsedURL, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid download URL: %s", c.redact(err.Error()))
	}
	if !strings.EqualFold(parsedURL.Scheme, "http") && !strings.EqualFold(parsedURL.Scheme, "https") {
		return nil, fmt.Errorf("unsupported download URL scheme %q", parsedURL.Scheme)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmed, nil)
	if err != nil {
		return nil, fmt.Errorf("build download request: %s", c.redact(err.Error()))
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}

	client := c.downloadHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, c.wrapTransportError(ctx, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if isMagnetURI(loc) {
			magnet, err := ParseMagnet(loc)
			if err != nil {
				return nil, fmt.Errorf("%s", c.redact(err.Error()))
			}
			return &DownloadedPayload{
				Protocol:  domain.ProtocolTorrent,
				MagnetURL: loc,
				Magnet:    magnet,
			}, nil
		}
		return nil, &IndexerError{
			Kind:       ErrInvalidResponse,
			StatusCode: resp.StatusCode,
			Message:    c.redact(fmt.Sprintf("unexpected redirect to %q", loc)),
		}
	}

	body, err := readBoundedBody(resp.Body, maxDownloadSize)
	if err != nil {
		return nil, &IndexerError{
			Kind:       ErrInvalidResponse,
			StatusCode: resp.StatusCode,
			Message:    c.redact(err.Error()),
		}
	}

	if resp.StatusCode >= 400 {
		return nil, c.classifyHTTPError(resp.StatusCode, resp.Header, body)
	}

	if xmlErr, ok := parseXMLError(body, resp.StatusCode, c.redact); ok {
		return nil, &xmlErr
	}

	if len(body) == 0 {
		return nil, &IndexerError{
			Kind:       ErrInvalidResponse,
			StatusCode: resp.StatusCode,
			Message:    "empty download payload",
		}
	}

	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	filename := parseFilenameFromHeaders(resp.Header, parsedURL)

	if isTorrentPayload(c.cfg.Kind, contentType, filename, body) {
		torrent, err := ParseTorrent(body)
		if err != nil {
			return nil, &IndexerError{
				Kind:    ErrInvalidResponse,
				Message: c.redact(err.Error()),
				Err:     errors.New(c.redact(err.Error())),
			}
		}
		return &DownloadedPayload{
			Protocol:    domain.ProtocolTorrent,
			Filename:    filename,
			ContentType: contentType,
			Data:        body,
			Torrent:     torrent,
		}, nil
	}

	if err := validateNZBPayload(body); err != nil {
		return nil, &IndexerError{
			Kind:    ErrInvalidResponse,
			Message: c.redact(err.Error()),
		}
	}

	return &DownloadedPayload{
		Protocol:    domain.ProtocolUsenet,
		Filename:    filename,
		ContentType: contentType,
		Data:        body,
	}, nil
}

func (c *nabClient) downloadHTTPClient() *http.Client {
	base := *c.httpClient
	origCheck := c.httpClient.CheckRedirect
	base.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req != nil && req.URL != nil && strings.EqualFold(req.URL.Scheme, "magnet") {
			return http.ErrUseLastResponse
		}
		if origCheck != nil {
			return origCheck(req, via)
		}
		if len(via) >= maxHTTPDirections {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &base
}

func (c *nabClient) buildQueryURL(action string, extra url.Values) string {
	u := *c.endpointURL
	q := url.Values{}

	if rawExtra := strings.TrimLeft(strings.TrimSpace(c.additionalParameters), "?&"); rawExtra != "" {
		if parsed, err := url.ParseQuery(rawExtra); err == nil {
			for k, vals := range parsed {
				if k == "" {
					continue
				}
				for _, v := range vals {
					q.Add(k, v)
				}
			}
		}
	}

	q.Set("t", action)
	if c.apiKey != "" {
		q.Set("apikey", c.apiKey)
	}
	if action != "caps" && len(c.categories) > 0 {
		cats := make([]string, len(c.categories))
		for i, cat := range c.categories {
			cats[i] = strconv.Itoa(cat)
		}
		q.Set("cat", strings.Join(cats, ","))
	}
	for k, vals := range extra {
		q.Del(k)
		for _, v := range vals {
			q.Add(k, v)
		}
	}

	u.RawQuery = q.Encode()
	return u.String()
}

func (c *nabClient) fetchAPI(ctx context.Context, reqURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build indexer request: %s", c.redact(err.Error()))
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, c.wrapTransportError(ctx, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, maxAPIResponseSize)
	if err != nil {
		return nil, &IndexerError{
			Kind:       ErrInvalidResponse,
			StatusCode: resp.StatusCode,
			Message:    c.redact(err.Error()),
		}
	}

	if resp.StatusCode >= 400 {
		return nil, c.classifyHTTPError(resp.StatusCode, resp.Header, body)
	}

	if xmlErr, ok := parseXMLError(body, resp.StatusCode, c.redact); ok {
		return nil, &xmlErr
	}

	return body, nil
}

func (c *nabClient) wrapTransportError(ctx context.Context, err error) error {
	redactedMsg := c.redact(err.Error())
	var underlying error
	if ctx != nil && ctx.Err() != nil {
		underlying = ctx.Err()
	} else {
		underlying = errors.New(redactedMsg)
	}
	return &IndexerError{
		Kind:    ErrTransient,
		Message: redactedMsg,
		Err:     underlying,
	}
}

func (c *nabClient) classifyHTTPError(statusCode int, headers http.Header, body []byte) error {
	retryAfter := parseRetryAfter(headers.Get("Retry-After"), c.nowFn())

	var kind error
	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		kind = ErrUnauthorized
	case http.StatusTooManyRequests:
		kind = ErrRateLimited
	case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		kind = ErrTransient
	}

	if xmlErr, ok := parseXMLError(body, statusCode, c.redact); ok {
		if kind != nil && xmlErr.Kind == nil {
			xmlErr.Kind = kind
		} else if statusCode == http.StatusTooManyRequests {
			xmlErr.Kind = ErrRateLimited
		} else if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
			xmlErr.Kind = ErrUnauthorized
		}
		xmlErr.RetryAfter = retryAfter
		return &xmlErr
	}

	msg := strings.TrimSpace(string(bytes.TrimSpace(body)))
	if len(msg) > 256 {
		msg = msg[:256] + "..."
	}
	if msg == "" {
		msg = http.StatusText(statusCode)
	}

	return &IndexerError{
		Kind:       kind,
		StatusCode: statusCode,
		RetryAfter: retryAfter,
		Message:    c.redact(msg),
	}
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds maximum allowed size of %d bytes", maxBytes)
	}
	return data, nil
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(trimmed); err == nil {
		d := t.Sub(now)
		if d > 0 {
			return d
		}
	}
	return 0
}

type xmlErrorElem struct {
	Code        string `xml:"code,attr"`
	Description string `xml:"description,attr"`
	Text        string `xml:",chardata"`
}

func parseXMLError(body []byte, statusCode int, redact func(string) string) (IndexerError, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '<' {
		return IndexerError{}, false
	}

	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	for {
		tok, tokenErr := dec.Token()
		if tokenErr != nil {
			return IndexerError{}, false
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if strings.EqualFold(se.Name.Local, "error") {
			var elem xmlErrorElem
			if decodeErr := dec.DecodeElement(&elem, &se); decodeErr != nil {
				return IndexerError{}, false
			}
			apiCode, _ := strconv.Atoi(strings.TrimSpace(elem.Code))
			desc := strings.TrimSpace(elem.Description)
			if desc == "" {
				desc = strings.TrimSpace(elem.Text)
			}
			kind := classifyAPICode(apiCode)
			return IndexerError{
				Kind:       kind,
				StatusCode: statusCode,
				APICode:    apiCode,
				Message:    redact(desc),
			}, true
		}
		// Only stop scanning early if this is clearly not an error wrapper (e.g., <caps> or <channel>/<item>).
		if strings.EqualFold(se.Name.Local, "caps") || strings.EqualFold(se.Name.Local, "item") || strings.EqualFold(se.Name.Local, "nzb") {
			return IndexerError{}, false
		}
	}
}

func classifyAPICode(code int) error {
	switch {
	case code >= 100 && code <= 199:
		return ErrUnauthorized
	case code == 429 || code == 500 || code == 501:
		return ErrRateLimited
	case code == 900 || code == 910:
		return ErrTransient
	default:
		return nil
	}
}

type capsDocument struct {
	XMLName   xml.Name `xml:"caps"`
	Searching struct {
		Search      *capsSearchElem `xml:"search"`
		MovieSearch *capsSearchElem `xml:"movie-search"`
		TVSearch    *capsSearchElem `xml:"tv-search"`
	} `xml:"searching"`
	Categories struct {
		Items []capsCategoryElem `xml:"category"`
	} `xml:"categories"`
}

type capsSearchElem struct {
	Available       string `xml:"available,attr"`
	SupportedParams string `xml:"supportedParams,attr"`
}

type capsCategoryElem struct {
	ID      int                `xml:"id,attr"`
	Name    string             `xml:"name,attr"`
	Subcats []capsCategoryElem `xml:"subcat"`
}

// ParseCapsXML decodes a Newznab/Torznab t=caps XML payload into Capabilities.
func ParseCapsXML(body []byte) (*Capabilities, error) {
	return parseCapabilitiesXML(body, func(s string) string { return s })
}

func parseCapabilitiesXML(body []byte, redact func(string) string) (*Capabilities, error) {
	var doc capsDocument
	if err := xml.Unmarshal(body, &doc); err != nil {
		return nil, &IndexerError{
			Kind:    ErrInvalidResponse,
			Message: redact(fmt.Sprintf("parse caps xml: %v", err)),
		}
	}
	if !strings.EqualFold(doc.XMLName.Local, "caps") {
		return nil, &IndexerError{
			Kind:    ErrInvalidResponse,
			Message: redact(fmt.Sprintf("unexpected root XML element %q, expected caps", doc.XMLName.Local)),
		}
	}

	caps := &Capabilities{}
	var allParams []string
	if doc.Searching.Search != nil {
		caps.SearchAvailable = parseCapsBool(doc.Searching.Search.Available)
		allParams = append(allParams, splitSupportedParams(doc.Searching.Search.SupportedParams)...)
	}
	if doc.Searching.MovieSearch != nil {
		caps.MovieSearchAvailable = parseCapsBool(doc.Searching.MovieSearch.Available)
		caps.MovieSupportedParams = splitSupportedParams(doc.Searching.MovieSearch.SupportedParams)
		caps.SupportedParams = append([]string(nil), caps.MovieSupportedParams...)
		allParams = append(allParams, caps.MovieSupportedParams...)
	}
	if doc.Searching.TVSearch != nil {
		caps.TVSearchAvailable = parseCapsBool(doc.Searching.TVSearch.Available)
		caps.TVSupportedParams = splitSupportedParams(doc.Searching.TVSearch.SupportedParams)
		allParams = append(allParams, caps.TVSupportedParams...)
	}
	if len(caps.SupportedParams) == 0 {
		if len(caps.TVSupportedParams) > 0 {
			caps.SupportedParams = append([]string(nil), caps.TVSupportedParams...)
		} else if doc.Searching.Search != nil {
			caps.SupportedParams = splitSupportedParams(doc.Searching.Search.SupportedParams)
		}
	}

	for _, p := range allParams {
		switch p {
		case "tmdbid":
			caps.SupportsTMDBID = true
		case "imdbid":
			caps.SupportsIMDbID = true
		case "tvdbid":
			caps.SupportsTVDBID = true
		case "rageid":
			caps.SupportsRageID = true
		case "tvmazeid":
			caps.SupportsTVMazeID = true
		}
	}

	for _, cat := range doc.Categories.Items {
		caps.Categories = append(caps.Categories, convertCapsCategory(cat))
	}

	return caps, nil
}

func convertCapsCategory(c capsCategoryElem) Category {
	out := Category{
		ID:   c.ID,
		Name: strings.TrimSpace(c.Name),
	}
	for _, sub := range c.Subcats {
		out.Subcategories = append(out.Subcategories, convertCapsCategory(sub))
	}
	return out
}

func parseCapsBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yes", "true", "1":
		return true
	default:
		return false
	}
}

func splitSupportedParams(raw string) []string {
	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	var out []string
	for _, part := range parts {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// ParseTorznabXML parses a Newznab/Torznab RSS XML payload into domain.ReleaseInfo items.
func ParseTorznabXML(body []byte, cfg domain.IndexerConfig) ([]domain.ReleaseInfo, error) {
	parsed, err := ParseTorznabXMLWithAttrs(body, cfg)
	if err != nil {
		return nil, err
	}
	return extractReleases(parsed), nil
}

// ParseTorznabXMLWithAttrs parses a Newznab/Torznab RSS XML payload into ParsedRelease items.
func ParseTorznabXMLWithAttrs(body []byte, cfg domain.IndexerConfig) ([]ParsedRelease, error) {
	helper := &nabClient{
		cfg:    cfg,
		redact: func(s string) string { return s },
	}
	if helper.cfg.Kind == "" {
		helper.cfg.Kind = domain.IndexerKindTorznab
	}
	return helper.parseRSSFeedDetailed(body)
}

func (c *nabClient) parseRSSFeed(body []byte) ([]domain.ReleaseInfo, error) {
	parsed, err := c.parseRSSFeedDetailed(body)
	if err != nil {
		return nil, err
	}
	return extractReleases(parsed), nil
}

func (c *nabClient) parseRSSFeedDetailed(body []byte) ([]ParsedRelease, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	var releases []ParsedRelease
	sawRSSOrFeed := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, &IndexerError{
				Kind:    ErrInvalidResponse,
				Message: c.redact(fmt.Sprintf("parse rss xml: %v", err)),
			}
		}

		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch strings.ToLower(se.Name.Local) {
		case "rss", "feed", "channel":
			sawRSSOrFeed = true
		case "item":
			sawRSSOrFeed = true
			rel, err := c.decodeRSSItem(dec)
			if err != nil {
				return nil, &IndexerError{
					Kind:    ErrInvalidResponse,
					Message: c.redact(fmt.Sprintf("parse rss item: %v", err)),
				}
			}
			releases = append(releases, rel)
		}
	}

	if !sawRSSOrFeed {
		return nil, &IndexerError{
			Kind:    ErrInvalidResponse,
			Message: "response is not a valid RSS feed",
		}
	}

	return releases, nil
}

func (c *nabClient) decodeRSSItem(dec *xml.Decoder) (ParsedRelease, error) {
	rel := domain.ReleaseInfo{
		IndexerID:       c.cfg.ID,
		Indexer:         c.cfg.Name,
		IndexerPriority: c.cfg.Priority,
		Protocol:        c.protocol(),
	}
	var attrs ReleaseAttrs

	var (
		link            string
		guid            string
		guidIsPermaLink bool
		enclosureURL    string
		enclosureLen    int64
		elemSize        int64
		hasElemSize     bool
		attrSize        int64
		hasAttrSize     bool
		leechers        *int
	)

	for {
		tok, err := dec.Token()
		if err != nil {
			return ParsedRelease{}, err
		}

		switch t := tok.(type) {
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, "item") {
				finalizeReleaseInfo(&rel, link, guid, guidIsPermaLink, enclosureURL, enclosureLen, elemSize, hasElemSize, attrSize, hasAttrSize, leechers)
				return ParsedRelease{Release: rel, Attrs: attrs}, nil
			}
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			switch local {
			case "title":
				val, err := readElemText(dec)
				if err != nil {
					return ParsedRelease{}, err
				}
				rel.Title = strings.TrimSpace(val)
			case "guid":
				for _, attr := range t.Attr {
					if strings.EqualFold(attr.Name.Local, "isPermaLink") {
						guidIsPermaLink = strings.EqualFold(strings.TrimSpace(attr.Value), "true")
					}
				}
				val, err := readElemText(dec)
				if err != nil {
					return ParsedRelease{}, err
				}
				guid = strings.TrimSpace(val)
			case "link":
				if t.Name.Space != "" {
					if err := dec.Skip(); err != nil {
						return ParsedRelease{}, err
					}
					continue
				}
				val, err := readElemText(dec)
				if err != nil {
					return ParsedRelease{}, err
				}
				link = strings.TrimSpace(val)
			case "comments":
				val, err := readElemText(dec)
				if err != nil {
					return ParsedRelease{}, err
				}
				rel.CommentURL = strings.TrimSpace(val)
			case "pubdate":
				val, err := readElemText(dec)
				if err != nil {
					return ParsedRelease{}, err
				}
				if ts, ok := parsePubDate(val); ok {
					rel.PublishDate = ts
				}
			case "size":
				val, err := readElemText(dec)
				if err != nil {
					return ParsedRelease{}, err
				}
				if sz, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil && sz >= 0 {
					elemSize = sz
					hasElemSize = true
				}
			case "enclosure":
				for _, attr := range t.Attr {
					switch strings.ToLower(attr.Name.Local) {
					case "url":
						enclosureURL = strings.TrimSpace(attr.Value)
					case "length":
						if sz, err := strconv.ParseInt(strings.TrimSpace(attr.Value), 10, 64); err == nil && sz >= 0 {
							enclosureLen = sz
						}
					}
				}
				if err := dec.Skip(); err != nil {
					return ParsedRelease{}, err
				}
			case "attr":
				if isNabAttrNamespace(t.Name.Space) {
					var name, value string
					for _, attr := range t.Attr {
						switch strings.ToLower(attr.Name.Local) {
						case "name":
							name = strings.ToLower(strings.TrimSpace(attr.Value))
						case "value":
							value = strings.TrimSpace(attr.Value)
						}
					}
					applyNabAttr(&rel, &attrs, name, value, &attrSize, &hasAttrSize, &leechers)
				}
				if err := dec.Skip(); err != nil {
					return ParsedRelease{}, err
				}
			default:
				if err := dec.Skip(); err != nil {
					return ParsedRelease{}, err
				}
			}
		}
	}
}

func readElemText(dec *xml.Decoder) (string, error) {
	var sb strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 1 {
				sb.Write(t)
			}
		}
	}
	return sb.String(), nil
}

func isNabAttrNamespace(space string) bool {
	if space == "" {
		return true
	}
	lower := strings.ToLower(space)
	return strings.Contains(lower, "torznab") || strings.Contains(lower, "newznab")
}

func applyNabAttr(rel *domain.ReleaseInfo, attrs *ReleaseAttrs, name, value string, attrSize *int64, hasAttrSize *bool, leechers **int) {
	if name == "" || value == "" {
		return
	}
	switch name {
	case "size":
		if sz, err := strconv.ParseInt(value, 10, 64); err == nil && sz >= 0 {
			*attrSize = sz
			*hasAttrSize = true
		}
	case "seeders":
		if n, err := strconv.Atoi(value); err == nil && n >= 0 {
			rel.Seeders = &n
		}
	case "peers":
		if n, err := strconv.Atoi(value); err == nil && n >= 0 {
			rel.Peers = &n
		}
	case "leechers":
		if n, err := strconv.Atoi(value); err == nil && n >= 0 {
			*leechers = &n
		}
	case "grabs":
		if n, err := strconv.Atoi(value); err == nil && n >= 0 {
			attrs.Grabs = &n
		}
	case "infohash":
		rel.InfoHash = strings.ToLower(value)
	case "magneturl":
		rel.MagnetURL = value
	case "imdb", "imdbid":
		if formatted := formatIMDbID(value); formatted != "" {
			rel.IMDbID = formatted
		}
	case "tmdbid":
		if id, err := strconv.Atoi(value); err == nil && id > 0 {
			rel.TMDBID = id
		}
	case "tvdbid":
		if id, err := strconv.Atoi(value); err == nil && id > 0 {
			attrs.TVDBID = id
		}
	case "rageid":
		if id, err := strconv.Atoi(value); err == nil && id > 0 {
			attrs.RageID = id
		}
	case "tvmazeid":
		if id, err := strconv.Atoi(value); err == nil && id > 0 {
			attrs.TVMazeID = id
		}
	case "season":
		if n, ok := parseSeasonOrEpisodeAttr(value, 's'); ok {
			attrs.Season = &n
		}
	case "episode", "ep":
		if n, ok := parseSeasonOrEpisodeAttr(value, 'e'); ok {
			attrs.Episode = &n
		}
	case "category":
		if cat, err := strconv.Atoi(value); err == nil && cat > 0 {
			for _, existing := range attrs.Categories {
				if existing == cat {
					return
				}
			}
			attrs.Categories = append(attrs.Categories, cat)
		}
	case "downloadvolumefactor":
		if factor, err := strconv.ParseFloat(value, 64); err == nil {
			switch factor {
			case 0:
				rel.IndexerFlags |= domain.IndexerFlagGFreeleech
			case 0.25:
				rel.IndexerFlags |= domain.IndexerFlagGFreeleech75
			case 0.5:
				rel.IndexerFlags |= domain.IndexerFlagGHalfleech
			case 0.75:
				rel.IndexerFlags |= domain.IndexerFlagGFreeleech25
			}
		}
	case "uploadvolumefactor":
		if factor, err := strconv.ParseFloat(value, 64); err == nil && factor >= 2 {
			rel.IndexerFlags |= domain.IndexerFlagGDoubleUpload
		}
	case "tag":
		for _, part := range strings.Split(value, ",") {
			switch strings.ToLower(strings.TrimSpace(part)) {
			case "internal":
				rel.IndexerFlags |= domain.IndexerFlagGInternal
			case "scene":
				rel.IndexerFlags |= domain.IndexerFlagGScene
			case "freeleech":
				rel.IndexerFlags |= domain.IndexerFlagGFreeleech
			case "halfleech":
				rel.IndexerFlags |= domain.IndexerFlagGHalfleech
			case "doubleupload":
				rel.IndexerFlags |= domain.IndexerFlagGDoubleUpload
			case "nuked":
				rel.IndexerFlags |= domain.IndexerFlagNuked
			case "ptp_golden", "golden":
				rel.IndexerFlags |= domain.IndexerFlagPTPGolden
			case "ptp_approved":
				rel.IndexerFlags |= domain.IndexerFlagPTPApproved
			}
		}
	case "language":
		parsed := parser.ParseLanguages(value)
		for _, l := range parsed {
			if l.ID == domain.LanguageUnknown.ID {
				continue
			}
			exists := false
			for _, existing := range rel.Languages {
				if existing.ID == l.ID {
					exists = true
					break
				}
			}
			if !exists {
				rel.Languages = append(rel.Languages, l)
			}
		}
	}
}

func finalizeReleaseInfo(
	rel *domain.ReleaseInfo,
	link string,
	guid string,
	guidIsPermaLink bool,
	enclosureURL string,
	enclosureLen int64,
	elemSize int64,
	hasElemSize bool,
	attrSize int64,
	hasAttrSize bool,
	leechers *int,
) {
	if enclosureURL != "" {
		rel.DownloadURL = enclosureURL
		if link != "" && link != enclosureURL {
			rel.InfoURL = link
		}
	} else if link != "" {
		rel.DownloadURL = link
	}

	if rel.InfoURL == "" && guidIsPermaLink && guid != "" {
		rel.InfoURL = guid
	}
	if rel.InfoURL == "" && rel.CommentURL != "" {
		rel.InfoURL = rel.CommentURL
	}

	switch {
	case guid != "":
		rel.GUID = guid
	case rel.DownloadURL != "":
		rel.GUID = rel.DownloadURL
	default:
		rel.GUID = rel.Title
	}

	switch {
	case hasAttrSize:
		rel.Size = attrSize
	case hasElemSize:
		rel.Size = elemSize
	case enclosureLen > 0:
		rel.Size = enclosureLen
	}

	if isMagnetURI(rel.DownloadURL) && rel.MagnetURL == "" {
		rel.MagnetURL = rel.DownloadURL
	}
	if rel.InfoHash == "" && rel.MagnetURL != "" {
		if m, err := ParseMagnet(rel.MagnetURL); err == nil {
			rel.InfoHash = m.InfoHash
		}
	}

	if rel.Peers == nil && leechers != nil {
		total := *leechers
		if rel.Seeders != nil {
			total += *rel.Seeders
		}
		rel.Peers = &total
	}
}

func parsePubDate(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		time.RFC3339,
		time.RFC3339Nano,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"2 Jan 2006 15:04:05 -0700",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if ts, err := time.Parse(layout, trimmed); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}

func normalizeIMDbDigits(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) >= 2 && strings.EqualFold(s[:2], "tt") {
		s = s[2:]
	}
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return ""
		}
	}
	if s == "" || strings.TrimLeft(s, "0") == "" {
		return ""
	}
	return s
}

func formatIMDbDigits(raw string) string {
	digits := normalizeIMDbDigits(raw)
	if digits == "" {
		return ""
	}
	for len(digits) < 7 {
		digits = "0" + digits
	}
	return digits
}

func formatIMDbID(raw string) string {
	digits := formatIMDbDigits(raw)
	if digits == "" {
		return ""
	}
	return "tt" + digits
}

func isMagnetURI(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return len(trimmed) >= len("magnet:") && strings.EqualFold(trimmed[:len("magnet:")], "magnet:")
}

func parseFilenameFromHeaders(headers http.Header, u *url.URL) string {
	if cd := headers.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if name := strings.TrimSpace(params["filename"]); name != "" {
				return path.Base(name)
			}
		}
	}
	if u != nil && u.Path != "" {
		base := path.Base(u.Path)
		if base != "." && base != "/" {
			return base
		}
	}
	return ""
}

func isTorrentPayload(kind domain.IndexerKind, contentType, filename string, body []byte) bool {
	lowerCT := strings.ToLower(contentType)
	lowerName := strings.ToLower(filename)
	if strings.Contains(lowerCT, "bittorrent") || strings.HasSuffix(lowerName, ".torrent") {
		return true
	}
	if strings.Contains(lowerCT, "nzb") || strings.HasSuffix(lowerName, ".nzb") {
		return false
	}
	if kind == domain.IndexerKindTorznab {
		return true
	}
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) > 0 && trimmed[0] == 'd'
}

func parseSeasonOrEpisodeAttr(raw string, prefix byte) (int, bool) {
	s := strings.TrimSpace(raw)
	if len(s) > 1 && (s[0] == prefix || s[0] == prefix-('a'-'A')) {
		s = s[1:]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func validateNZBPayload(body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return errors.New("empty nzb payload")
	}
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	for {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("invalid nzb xml: %w", err)
		}
		if se, ok := tok.(xml.StartElement); ok {
			if !strings.EqualFold(se.Name.Local, "nzb") {
				return fmt.Errorf("unexpected nzb root element %q", se.Name.Local)
			}
			return nil
		}
	}
}
