package download

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const qbitInfiniteETA = 8640000

var qbitContentLayouts = map[int]string{
	1: "Original",
	2: "Subfolder",
	3: "NoSubfolder",
}

type qbitStateSpec struct {
	status       ItemStatus
	clientStatus string
	canMoveFiles bool
	canBeRemoved bool
	message      string
}

var qbitStateMap = map[string]qbitStateSpec{
	"queueddl":           {status: ItemStatusQueued, clientStatus: "queued"},
	"checkingresumedata": {status: ItemStatusQueued, clientStatus: "checking"},
	"downloading":        {status: ItemStatusDownloading, clientStatus: "downloading"},
	"stalleddl":          {status: ItemStatusDownloading, clientStatus: "stalled"},
	"metadl":             {status: ItemStatusDownloading, clientStatus: "metadata"},
	"forceddl":           {status: ItemStatusDownloading, clientStatus: "downloading"},
	"allocating":         {status: ItemStatusDownloading, clientStatus: "allocating"},
	"checkingdl":         {status: ItemStatusDownloading, clientStatus: "checking"},
	"moving":             {status: ItemStatusDownloading, clientStatus: "moving"},
	"pauseddl":           {status: ItemStatusPaused, clientStatus: "paused"},
	"stoppeddl":          {status: ItemStatusPaused, clientStatus: "paused"},
	"uploading":          {status: ItemStatusCompleted, clientStatus: "seeding"},
	"stalledup":          {status: ItemStatusCompleted, clientStatus: "seeding"},
	"forcedup":           {status: ItemStatusCompleted, clientStatus: "seeding"},
	"queuedup":           {status: ItemStatusCompleted, clientStatus: "seeding"},
	"checkingup":         {status: ItemStatusCompleted, clientStatus: "checking"},
	"pausedup":           {status: ItemStatusCompleted, clientStatus: "completed", canMoveFiles: true, canBeRemoved: true},
	"stoppedup":          {status: ItemStatusCompleted, clientStatus: "completed", canMoveFiles: true, canBeRemoved: true},
	"missingfiles":       {status: ItemStatusWarning, clientStatus: "warning", message: "Torrent files missing"},
	"error":              {status: ItemStatusFailed, clientStatus: "failed", message: "Torrent error"},
}

type qBittorrentClient struct {
	cfg        domain.DownloadClientConfig
	settings   domain.QBittorrentSettings
	categories categoryConfig
	baseURL    *url.URL
	httpClient *http.Client
	userAgent  string
	scrubber   *secretScrubber

	mu        sync.Mutex
	cookies   []*http.Cookie
	cookieGen uint64
}

func newQBittorrentClient(cfg domain.DownloadClientConfig, s domain.QBittorrentSettings, opts clientOptions) (*qBittorrentClient, error) {
	baseURL, err := buildBaseURL(s.Host, s.Port, s.UseSSL, s.URLBase)
	if err != nil {
		return nil, err
	}
	return &qBittorrentClient{
		cfg:        cfg,
		settings:   s,
		categories: newCategoryConfig(s.Category, opts.movieCategory, firstNonEmptyCategory(opts.tvCategory, s.TVCategory)),
		baseURL:    baseURL,
		httpClient: resolveHTTPClient(opts),
		userAgent:  opts.userAgent,
		scrubber:   newSecretScrubber(opts.redactor, s.APIKey, s.Password),
	}, nil
}

func (c *qBittorrentClient) Config() domain.DownloadClientConfig {
	return c.cfg
}

func (c *qBittorrentClient) Protocol() domain.Protocol {
	return domain.ProtocolTorrent
}

func (c *qBittorrentClient) CategoryForMedia(mediaType domain.MediaType) string {
	return c.categories.forMedia(mediaType)
}

func (c *qBittorrentClient) hasCredentials() bool {
	return c.settings.Username != "" || c.settings.Password != ""
}

func (c *qBittorrentClient) ensureAuthenticated(ctx context.Context) error {
	if !c.hasCredentials() {
		return nil
	}
	c.mu.Lock()
	hasCookie := len(c.cookies) > 0
	gen := c.cookieGen
	c.mu.Unlock()
	if hasCookie {
		return nil
	}
	return c.login(ctx, gen)
}

func (c *qBittorrentClient) login(ctx context.Context, expectedGen uint64) error {
	c.mu.Lock()
	if c.cookieGen != expectedGen && len(c.cookies) > 0 {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	form := url.Values{}
	form.Set("username", c.settings.Username)
	form.Set("password", c.settings.Password)

	endpoint := joinURLPath(c.baseURL, "api/v2/auth/login")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return c.scrubber.wrapErr(ErrRequestFailed, "build qbittorrent login request", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", c.baseURL.String())
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return c.scrubber.wrapErr(ErrRequestFailed, "qbittorrent login", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, readErr := readResponseBody(resp)
	if readErr != nil {
		return c.scrubber.wrapErr(ErrRequestFailed, "read qbittorrent login response", readErr)
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return c.scrubber.wrap(ErrAuth, "qbittorrent login rejected with status %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.scrubber.wrap(ErrRequestFailed, "qbittorrent login failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	trimmed := strings.TrimSpace(string(body))
	v5NoContentOK := resp.StatusCode == http.StatusNoContent && trimmed == "" && len(resp.Cookies()) > 0
	if trimmed != "Ok." && !v5NoContentOK {
		return c.scrubber.wrap(ErrAuth, "qbittorrent login rejected: %s", trimmed)
	}

	c.mu.Lock()
	if c.cookieGen == expectedGen {
		c.cookies = resp.Cookies()
		c.cookieGen++
	}
	c.mu.Unlock()
	return nil
}

func (c *qBittorrentClient) doAPI(ctx context.Context, buildReq func() (*http.Request, error)) (int, []byte, error) {
	if err := c.ensureAuthenticated(ctx); err != nil {
		return 0, nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		req, err := buildReq()
		if err != nil {
			return 0, nil, c.scrubber.wrapErr(ErrRequestFailed, "build qbittorrent request", err)
		}
		if c.userAgent != "" {
			req.Header.Set("User-Agent", c.userAgent)
		}
		if req.Header.Get("Referer") == "" {
			req.Header.Set("Referer", c.baseURL.String())
		}

		c.mu.Lock()
		cookies := make([]*http.Cookie, len(c.cookies))
		copy(cookies, c.cookies)
		gen := c.cookieGen
		c.mu.Unlock()

		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}

		status, _, body, doErr := doHTTP(ctx, c.httpClient, req, c.scrubber)
		if doErr != nil {
			return 0, nil, doErr
		}
		if status == http.StatusForbidden && attempt == 0 && c.hasCredentials() {
			if err := c.login(ctx, gen); err != nil {
				return status, body, err
			}
			continue
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return status, body, c.scrubber.wrap(ErrAuth, "qbittorrent returned status %d", status)
		}
		return status, body, nil
	}

	return 0, nil, c.scrubber.wrap(ErrAuth, "qbittorrent authentication retry exhausted")
}

func (c *qBittorrentClient) Test(ctx context.Context) (*ClientInfo, error) {
	verStatus, verBody, err := c.doAPI(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, joinURLPath(c.baseURL, "api/v2/app/version"), nil)
	})
	if err != nil {
		return nil, err
	}
	if verStatus < 200 || verStatus >= 300 {
		return nil, c.scrubber.wrap(ErrRequestFailed, "qbittorrent app/version returned status %d", verStatus)
	}

	prefStatus, prefBody, err := c.doAPI(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, joinURLPath(c.baseURL, "api/v2/app/preferences"), nil)
	})
	if err != nil {
		return nil, err
	}
	if prefStatus < 200 || prefStatus >= 300 {
		return nil, c.scrubber.wrap(ErrRequestFailed, "qbittorrent app/preferences returned status %d", prefStatus)
	}

	var prefs struct {
		SavePath string `json:"save_path"`
	}
	if len(prefBody) > 0 {
		if err := json.Unmarshal(prefBody, &prefs); err != nil {
			return nil, c.scrubber.wrapErr(ErrRequestFailed, "decode qbittorrent preferences", err)
		}
	}

	var roots []string
	savePath := strings.TrimSpace(prefs.SavePath)
	roots = appendUniqueString(roots, savePath)

	// Best-effort: include category-specific save paths so imports work when a category
	// writes outside the default save_path without requiring a Remote Path Mapping.
	if catStatus, catBody, cerr := c.doAPI(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, joinURLPath(c.baseURL, "api/v2/torrents/categories"), nil)
	}); cerr == nil && catStatus >= 200 && catStatus < 300 && len(catBody) > 0 {
		var cats map[string]struct {
			Name     string `json:"name"`
			SavePath string `json:"savePath"`
		}
		if json.Unmarshal(catBody, &cats) == nil {
			targetCats := c.categories.configuredCategories()
			for name, cat := range cats {
				catName := name
				if catName == "" {
					catName = cat.Name
				}
				if len(targetCats) > 0 && !categoryMatches(targetCats, catName) {
					continue
				}
				dir := strings.TrimSpace(cat.SavePath)
				if dir == "" {
					continue
				}
				if !strings.HasPrefix(dir, "/") && savePath != "" {
					dir = path.Join(savePath, dir)
				}
				roots = appendUniqueString(roots, dir)
			}
		}
	}

	return &ClientInfo{
		Name:        c.cfg.Name,
		Version:     strings.TrimSpace(string(verBody)),
		OutputRoots: roots,
	}, nil
}

type qbitTorrentInfo struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	Category    string  `json:"category"`
	Size        int64   `json:"size"`
	TotalSize   int64   `json:"total_size"`
	AmountLeft  int64   `json:"amount_left"`
	ETA         int64   `json:"eta"`
	State       string  `json:"state"`
	ContentPath string  `json:"content_path"`
	SavePath    string  `json:"save_path"`
	Ratio       float64 `json:"ratio"`
	AddedOn     int64   `json:"added_on"`
}

func (c *qBittorrentClient) GetItems(ctx context.Context) ([]DownloadItem, error) {
	return c.GetItemsForCategories(ctx, c.categories.configuredCategories())
}

func (c *qBittorrentClient) GetItemsForCategories(ctx context.Context, categories []string) ([]DownloadItem, error) {
	cats := normalizeCategories(categories)
	if len(cats) == 0 {
		cats = c.categories.configuredCategories()
	}

	endpoint := joinURLPath(c.baseURL, "api/v2/torrents/info")
	if len(cats) == 1 && cats[0] != "*" {
		endpoint += "?category=" + url.QueryEscape(cats[0])
	}

	status, body, err := c.doAPI(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, c.scrubber.wrap(ErrRequestFailed, "qbittorrent torrents/info returned status %d", status)
	}

	var torrents []qbitTorrentInfo
	if err := json.Unmarshal(body, &torrents); err != nil {
		return nil, c.scrubber.wrapErr(ErrRequestFailed, "decode qbittorrent torrents/info", err)
	}

	items := make([]DownloadItem, 0, len(torrents))
	for _, t := range torrents {
		if !categoryMatches(cats, t.Category) {
			continue
		}
		items = append(items, mapQBittorrentItem(t))
	}
	return items, nil
}

func mapQBittorrentItem(t qbitTorrentInfo) DownloadItem {
	spec, ok := qbitStateMap[strings.ToLower(strings.TrimSpace(t.State))]
	if !ok {
		if t.AmountLeft == 0 && (t.Size > 0 || t.TotalSize > 0) {
			spec = qbitStateSpec{status: ItemStatusCompleted}
		} else {
			spec = qbitStateSpec{status: ItemStatusQueued}
		}
	}

	totalSize := t.Size
	if totalSize <= 0 {
		totalSize = t.TotalSize
	}
	remaining := t.AmountLeft
	if remaining < 0 {
		remaining = 0
	}

	var remainingTime *time.Duration
	if t.ETA >= 0 && t.ETA < qbitInfiniteETA {
		d := time.Duration(t.ETA) * time.Second
		remainingTime = &d
	}

	outputPath := strings.TrimSpace(t.ContentPath)
	if outputPath == "" {
		outputPath = strings.TrimSpace(t.SavePath)
	}

	var addedAt *time.Time
	if t.AddedOn > 0 {
		tm := time.Unix(t.AddedOn, 0).UTC()
		addedAt = &tm
	}

	clientStatus := spec.clientStatus
	if clientStatus == "" {
		clientStatus = string(spec.status)
	}

	return DownloadItem{
		DownloadID:    strings.ToUpper(strings.TrimSpace(t.Hash)),
		Title:         t.Name,
		Category:      t.Category,
		Protocol:      domain.ProtocolTorrent,
		TotalSize:     totalSize,
		RemainingSize: remaining,
		RemainingTime: remainingTime,
		OutputPath:    outputPath,
		Status:        spec.status,
		ClientStatus:  clientStatus,
		Message:       spec.message,
		CanMoveFiles:  spec.canMoveFiles,
		CanBeRemoved:  spec.canBeRemoved,
		SeedRatio:     t.Ratio,
		AddedAt:       addedAt,
	}
}

func (c *qBittorrentClient) Add(ctx context.Context, req AddRequest) (string, error) {
	if len(req.Data) == 0 && strings.TrimSpace(req.DownloadURL) == "" {
		return "", c.scrubber.wrap(ErrInvalidConfig, "add request requires Data or DownloadURL")
	}

	category := c.categories.resolveAdd(req)
	paused := req.Paused || c.settings.InitialState == 2

	fields := map[string]string{
		"paused":  strconv.FormatBool(paused),
		"stopped": strconv.FormatBool(paused),
	}
	if category != "" {
		fields["category"] = category
	}
	if c.settings.SequentialOrder {
		fields["sequentialDownload"] = "true"
	}
	if c.settings.FirstAndLast {
		fields["firstLastPiecePrio"] = "true"
	}
	if layout, ok := qbitContentLayouts[c.settings.ContentLayout]; ok {
		fields["contentLayout"] = layout
	}

	endpoint := joinURLPath(c.baseURL, "api/v2/torrents/add")
	var payload []byte
	var contentType string

	if len(req.Data) > 0 {
		filename := strings.TrimSpace(req.Filename)
		if filename == "" {
			filename = "release.torrent"
		}
		var err error
		payload, contentType, err = buildMultipartFile("torrents", filename, req.Data, fields)
		if err != nil {
			return "", c.scrubber.wrapErr(ErrRequestFailed, "build qbittorrent multipart payload", err)
		}
	} else {
		form := url.Values{}
		form.Set("urls", strings.TrimSpace(req.DownloadURL))
		for k, v := range fields {
			form.Set(k, v)
		}
		payload = []byte(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	}

	status, body, err := c.doAPI(ctx, func() (*http.Request, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if reqErr != nil {
			return nil, reqErr
		}
		httpReq.Header.Set("Content-Type", contentType)
		return httpReq, nil
	})
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", c.scrubber.wrap(ErrRequestFailed, "qbittorrent torrents/add returned status %d: %s", status, strings.TrimSpace(string(body)))
	}
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "{") {
		var addResp struct {
			AddedTorrentIDs []string `json:"added_torrent_ids"`
			FailureCount    int      `json:"failure_count"`
			PendingCount    int      `json:"pending_count"`
			SuccessCount    int      `json:"success_count"`
		}
		if err := json.Unmarshal([]byte(trimmed), &addResp); err != nil {
			return "", c.scrubber.wrapErr(ErrRequestFailed, "decode qbittorrent torrents/add response", err)
		}
		if addResp.FailureCount > 0 && addResp.SuccessCount == 0 && addResp.PendingCount == 0 {
			return "", c.scrubber.wrap(ErrRequestFailed, "qbittorrent torrents/add rejected: %s", trimmed)
		}
		if len(addResp.AddedTorrentIDs) > 0 && strings.TrimSpace(addResp.AddedTorrentIDs[0]) != "" {
			return strings.ToUpper(strings.TrimSpace(addResp.AddedTorrentIDs[0])), nil
		}
	} else if trimmed != "" && trimmed != "Ok." {
		return "", c.scrubber.wrap(ErrRequestFailed, "qbittorrent torrents/add rejected: %s", trimmed)
	}

	return c.resolveAddedHash(ctx, req), nil
}

func (c *qBittorrentClient) resolveAddedHash(ctx context.Context, req AddRequest) string {
	if hash := strings.TrimSpace(req.InfoHash); hash != "" {
		return strings.ToUpper(hash)
	}
	if hash := extractMagnetInfoHash(req.DownloadURL); hash != "" {
		return hash
	}
	if hash, ok := extractTorrentInfoHash(req.Data); ok {
		return hash
	}

	var items []DownloadItem
	var err error
	if cat := c.categories.resolveAdd(req); cat != "" {
		items, err = c.GetItemsForCategories(ctx, []string{cat})
	} else {
		items, err = c.GetItems(ctx)
	}
	if err != nil || len(items) == 0 {
		return ""
	}
	if title := strings.TrimSpace(req.Title); title != "" {
		for _, item := range items {
			if strings.EqualFold(item.Title, title) && item.DownloadID != "" {
				return item.DownloadID
			}
		}
	}
	if len(items) == 1 {
		return items[0].DownloadID
	}
	return ""
}

func (c *qBittorrentClient) RemoveItem(ctx context.Context, downloadID string, deleteData bool) error {
	id := strings.TrimSpace(downloadID)
	if id == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "downloadID must not be empty")
	}

	form := url.Values{}
	form.Set("hashes", strings.ToLower(id))
	form.Set("deleteFiles", strconv.FormatBool(deleteData))
	encoded := form.Encode()

	endpoint := joinURLPath(c.baseURL, "api/v2/torrents/delete")
	status, body, err := c.doAPI(ctx, func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(encoded))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req, nil
	})
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return c.scrubber.wrap(ErrRequestFailed, "qbittorrent torrents/delete returned status %d: %s", status, strings.TrimSpace(string(body)))
	}
	return nil
}

// PostImportCategory is the category a finished import moves an item to,
// "" when none is configured.
func (c *qBittorrentClient) PostImportCategory() string {
	return strings.TrimSpace(c.settings.PostImportCategory)
}

func (c *qBittorrentClient) MarkItemAsImported(ctx context.Context, downloadID string) error {
	postCat := strings.TrimSpace(c.settings.PostImportCategory)
	if postCat == "" {
		return nil
	}
	id := strings.TrimSpace(downloadID)
	if id == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "downloadID must not be empty")
	}

	form := url.Values{}
	form.Set("hashes", strings.ToLower(id))
	form.Set("category", postCat)
	encoded := form.Encode()

	endpoint := joinURLPath(c.baseURL, "api/v2/torrents/setCategory")
	status, body, err := c.doAPI(ctx, func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(encoded))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req, nil
	})
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		return c.scrubber.wrap(ErrRequestFailed, "qbittorrent post-import category %q does not exist", postCat)
	}
	if status < 200 || status >= 300 {
		return c.scrubber.wrap(ErrRequestFailed, "qbittorrent torrents/setCategory returned status %d: %s", status, strings.TrimSpace(string(body)))
	}
	return nil
}

// Ensure interface satisfaction at compile time.
var (
	_ Client              = (*qBittorrentClient)(nil)
	_ MediaCategoryClient = (*qBittorrentClient)(nil)
)

// Keep fmt referenced cleanly if unused in future edits.
var _ = fmt.Sprintf
