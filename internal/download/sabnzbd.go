package download

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const bytesPerMiB = 1024 * 1024

var sabQueueStatusMap = map[string]ItemStatus{
	"queued":      ItemStatusQueued,
	"grabbing":    ItemStatusQueued,
	"fetching":    ItemStatusQueued,
	"paused":      ItemStatusPaused,
	"downloading": ItemStatusDownloading,
	"checking":    ItemStatusDownloading,
	"extracting":  ItemStatusDownloading,
	"repairing":   ItemStatusDownloading,
	"verifying":   ItemStatusDownloading,
	"moving":      ItemStatusDownloading,
}

var sabHistoryStatusMap = map[string]ItemStatus{
	"completed":   ItemStatusCompleted,
	"failed":      ItemStatusFailed,
	"queued":      ItemStatusQueued,
	"grabbing":    ItemStatusQueued,
	"fetching":    ItemStatusQueued,
	"running":     ItemStatusDownloading,
	"downloading": ItemStatusDownloading,
	"extracting":  ItemStatusDownloading,
	"repairing":   ItemStatusDownloading,
	"verifying":   ItemStatusDownloading,
	"moving":      ItemStatusDownloading,
}

type sabnzbdClient struct {
	cfg        domain.DownloadClientConfig
	settings   domain.SABnzbdSettings
	categories categoryConfig
	apiURL     string
	httpClient *http.Client
	userAgent  string
	scrubber   *secretScrubber
}

func newSABnzbdClient(cfg domain.DownloadClientConfig, s domain.SABnzbdSettings, opts clientOptions) (*sabnzbdClient, error) {
	baseURL, err := buildBaseURL(s.Host, s.Port, s.UseSSL, s.URLBase)
	if err != nil {
		return nil, err
	}
	return &sabnzbdClient{
		cfg:        cfg,
		settings:   s,
		categories: newCategoryConfig(s.Category, opts.movieCategory, firstNonEmptyCategory(opts.tvCategory, s.TVCategory)),
		apiURL:     joinURLPath(baseURL, "api"),
		httpClient: resolveHTTPClient(opts),
		userAgent:  opts.userAgent,
		scrubber:   newSecretScrubber(opts.redactor, s.APIKey, s.Password),
	}, nil
}

func (c *sabnzbdClient) Config() domain.DownloadClientConfig {
	return c.cfg
}

func (c *sabnzbdClient) Protocol() domain.Protocol {
	return domain.ProtocolUsenet
}

func (c *sabnzbdClient) CategoryForMedia(mediaType domain.MediaType) string {
	return c.categories.forMedia(mediaType)
}

func (c *sabnzbdClient) buildQuery(mode string, extra url.Values) string {
	q := url.Values{}
	q.Set("mode", mode)
	q.Set("output", "json")
	if c.settings.APIKey != "" {
		q.Set("apikey", c.settings.APIKey)
	}
	if c.settings.APIKey == "" && (c.settings.Username != "" || c.settings.Password != "") {
		q.Set("ma_username", c.settings.Username)
		q.Set("ma_password", c.settings.Password)
	}
	for k, vals := range extra {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	return c.apiURL + "?" + q.Encode()
}

func (c *sabnzbdClient) doRequest(ctx context.Context, method, endpoint string, body []byte, contentType string) ([]byte, error) {
	var bodyReader *bytes.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	} else {
		bodyReader = bytes.NewReader(nil)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, c.scrubber.wrapErr(ErrRequestFailed, "build sabnzbd request", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if c.settings.Username != "" || c.settings.Password != "" {
		req.SetBasicAuth(c.settings.Username, c.settings.Password)
	}

	status, _, respBody, doErr := doHTTP(ctx, c.httpClient, req, c.scrubber)
	if doErr != nil {
		return nil, doErr
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, c.scrubber.wrap(ErrAuth, "sabnzbd returned status %d", status)
	}
	if status < 200 || status >= 300 {
		return nil, c.scrubber.wrap(ErrRequestFailed, "sabnzbd returned status %d: %s", status, strings.TrimSpace(string(respBody)))
	}

	var apiErr struct {
		Status *bool  `json:"status"`
		Error  string `json:"error"`
	}
	if len(respBody) > 0 && json.Unmarshal(respBody, &apiErr) == nil {
		if apiErr.Status != nil && !*apiErr.Status && apiErr.Error != "" {
			if isSABAuthError(apiErr.Error) {
				return nil, c.scrubber.wrap(ErrAuth, "sabnzbd error: %s", apiErr.Error)
			}
			return nil, c.scrubber.wrap(ErrRequestFailed, "sabnzbd error: %s", apiErr.Error)
		}
	}

	return respBody, nil
}

func isSABAuthError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "api key") || strings.Contains(lower, "apikey") || strings.Contains(lower, "auth") || strings.Contains(lower, "denied")
}

func (c *sabnzbdClient) Test(ctx context.Context) (*ClientInfo, error) {
	verBody, err := c.doRequest(ctx, http.MethodGet, c.buildQuery("version", nil), nil, "")
	if err != nil {
		return nil, err
	}
	var verResp struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(verBody, &verResp); err != nil {
		return nil, c.scrubber.wrapErr(ErrRequestFailed, "decode sabnzbd version", err)
	}

	cfgBody, err := c.doRequest(ctx, http.MethodGet, c.buildQuery("get_config", nil), nil, "")
	if err != nil {
		return nil, err
	}
	var cfgResp struct {
		Config struct {
			Misc struct {
				CompleteDir string `json:"complete_dir"`
			} `json:"misc"`
			Categories []struct {
				Name string `json:"name"`
				Dir  string `json:"dir"`
			} `json:"categories"`
		} `json:"config"`
	}
	if err := json.Unmarshal(cfgBody, &cfgResp); err != nil {
		return nil, c.scrubber.wrapErr(ErrRequestFailed, "decode sabnzbd config", err)
	}

	var roots []string
	completeDir := strings.TrimSpace(cfgResp.Config.Misc.CompleteDir)
	roots = appendUniqueString(roots, completeDir)

	targetCats := c.categories.configuredCategories()
	for _, cat := range cfgResp.Config.Categories {
		if len(targetCats) > 0 && !categoryMatches(targetCats, cat.Name) {
			continue
		}
		dir := strings.TrimSpace(cat.Dir)
		if dir == "" {
			continue
		}
		if !strings.HasPrefix(dir, "/") && completeDir != "" {
			dir = path.Join(completeDir, dir)
		}
		roots = appendUniqueString(roots, dir)
	}

	return &ClientInfo{
		Name:        c.cfg.Name,
		Version:     strings.TrimSpace(verResp.Version),
		OutputRoots: roots,
	}, nil
}

func (c *sabnzbdClient) Add(ctx context.Context, req AddRequest) (string, error) {
	if len(req.Data) == 0 && strings.TrimSpace(req.DownloadURL) == "" {
		return "", c.scrubber.wrap(ErrInvalidConfig, "add request requires Data or DownloadURL")
	}

	q := url.Values{}
	if cat := c.categories.resolveAdd(req); cat != "" {
		q.Set("cat", cat)
	}
	if title := strings.TrimSpace(req.Title); title != "" {
		q.Set("nzbname", title)
	}
	if req.Paused {
		q.Set("priority", "-2")
	} else if c.settings.RecentPriority != 0 {
		q.Set("priority", strconv.Itoa(c.settings.RecentPriority))
	}

	var respBody []byte
	if len(req.Data) > 0 {
		filename := strings.TrimSpace(req.Filename)
		if filename == "" {
			filename = "release.nzb"
		}
		payload, contentType, err := buildMultipartFile("name", filename, req.Data, nil)
		if err != nil {
			return "", c.scrubber.wrapErr(ErrRequestFailed, "build sabnzbd multipart payload", err)
		}
		endpoint := c.buildQuery("addfile", q)
		respBody, err = c.doRequest(ctx, http.MethodPost, endpoint, payload, contentType)
		if err != nil {
			return "", err
		}
	} else {
		q.Set("name", strings.TrimSpace(req.DownloadURL))
		endpoint := c.buildQuery("addurl", q)
		var err error
		respBody, err = c.doRequest(ctx, http.MethodGet, endpoint, nil, "")
		if err != nil {
			return "", err
		}
	}

	var addResp struct {
		Status bool     `json:"status"`
		NzoIDs []string `json:"nzo_ids"`
		Error  string   `json:"error"`
	}
	if err := json.Unmarshal(respBody, &addResp); err != nil {
		return "", c.scrubber.wrapErr(ErrRequestFailed, "decode sabnzbd add response", err)
	}
	if !addResp.Status || len(addResp.NzoIDs) == 0 || strings.TrimSpace(addResp.NzoIDs[0]) == "" {
		if addResp.Error != "" {
			return "", c.scrubber.wrap(ErrRequestFailed, "sabnzbd add failed: %s", addResp.Error)
		}
		return "", c.scrubber.wrap(ErrRequestFailed, "sabnzbd add returned no nzo_id")
	}

	return strings.TrimSpace(addResp.NzoIDs[0]), nil
}

type flexFloat float64

func (f *flexFloat) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) && strings.HasSuffix(trimmed, `"`) {
		unquoted, err := strconv.Unquote(trimmed)
		if err != nil {
			return err
		}
		trimmed = strings.TrimSpace(unquoted)
		if trimmed == "" {
			*f = 0
			return nil
		}
	}
	trimmed = strings.ReplaceAll(trimmed, ",", "")
	val, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return err
	}
	*f = flexFloat(val)
	return nil
}

type flexInt64 int64

func (i *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*i = 0
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) && strings.HasSuffix(trimmed, `"`) {
		unquoted, err := strconv.Unquote(trimmed)
		if err != nil {
			return err
		}
		trimmed = strings.TrimSpace(unquoted)
		if trimmed == "" {
			*i = 0
			return nil
		}
	}
	val, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return err
	}
	*i = flexInt64(val)
	return nil
}

type sabQueueSlot struct {
	NzoID    string    `json:"nzo_id"`
	Filename string    `json:"filename"`
	Cat      string    `json:"cat"`
	MB       flexFloat `json:"mb"`
	MBLeft   flexFloat `json:"mbleft"`
	TimeLeft string    `json:"timeleft"`
	Status   string    `json:"status"`
}

type sabHistorySlot struct {
	NzoID       string    `json:"nzo_id"`
	Name        string    `json:"name"`
	Category    string    `json:"category"`
	Bytes       flexInt64 `json:"bytes"`
	Storage     string    `json:"storage"`
	Status      string    `json:"status"`
	ActionLine  string    `json:"action_line"`
	FailMessage string    `json:"fail_message"`
	Completed   flexInt64 `json:"completed"`
}

func (c *sabnzbdClient) GetItems(ctx context.Context) ([]DownloadItem, error) {
	return c.GetItemsForCategories(ctx, c.categories.configuredCategories())
}

func (c *sabnzbdClient) GetItemsForCategories(ctx context.Context, categories []string) ([]DownloadItem, error) {
	qBody, err := c.doRequest(ctx, http.MethodGet, c.buildQuery("queue", nil), nil, "")
	if err != nil {
		return nil, err
	}
	var qResp struct {
		Queue struct {
			Slots []sabQueueSlot `json:"slots"`
		} `json:"queue"`
	}
	if err := json.Unmarshal(qBody, &qResp); err != nil {
		return nil, c.scrubber.wrapErr(ErrRequestFailed, "decode sabnzbd queue", err)
	}

	hBody, err := c.doRequest(ctx, http.MethodGet, c.buildQuery("history", url.Values{"limit": {"60"}}), nil, "")
	if err != nil {
		return nil, err
	}
	var hResp struct {
		History struct {
			Slots []sabHistorySlot `json:"slots"`
		} `json:"history"`
	}
	if err := json.Unmarshal(hBody, &hResp); err != nil {
		return nil, c.scrubber.wrapErr(ErrRequestFailed, "decode sabnzbd history", err)
	}

	cats := normalizeCategories(categories)
	if len(cats) == 0 {
		cats = c.categories.configuredCategories()
	}
	byID := make(map[string]int)
	items := make([]DownloadItem, 0, len(qResp.Queue.Slots)+len(hResp.History.Slots))

	for _, slot := range qResp.Queue.Slots {
		if !categoryMatches(cats, slot.Cat) {
			continue
		}
		item := mapSABQueueSlot(slot)
		byID[item.DownloadID] = len(items)
		items = append(items, item)
	}

	for _, slot := range hResp.History.Slots {
		if !categoryMatches(cats, slot.Category) {
			continue
		}
		item := mapSABHistorySlot(slot)
		if idx, exists := byID[item.DownloadID]; exists {
			items[idx] = item
			continue
		}
		byID[item.DownloadID] = len(items)
		items = append(items, item)
	}

	return items, nil
}

func mapSABClientStatus(raw string, fallback ItemStatus) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "extracting", "unpacking":
		return "unpacking"
	case "verifying", "quickcheck":
		return "verifying"
	case "repairing":
		return "repairing"
	case "moving":
		return "moving"
	case "checking":
		return "checking"
	case "running":
		return "postprocessing"
	case "fetching", "grabbing":
		return "fetching"
	case "paused":
		return "paused"
	case "queued":
		return "queued"
	case "downloading":
		return "downloading"
	case "completed":
		return "completed"
	case "failed":
		return "failed"
	default:
		return string(fallback)
	}
}

func mapSABQueueSlot(slot sabQueueSlot) DownloadItem {
	status, ok := sabQueueStatusMap[strings.ToLower(strings.TrimSpace(slot.Status))]
	if !ok {
		status = ItemStatusQueued
	}
	totalBytes := int64(float64(slot.MB) * bytesPerMiB)
	remBytes := int64(float64(slot.MBLeft) * bytesPerMiB)
	if remBytes < 0 {
		remBytes = 0
	}

	return DownloadItem{
		DownloadID:    strings.TrimSpace(slot.NzoID),
		Title:         slot.Filename,
		Category:      slot.Cat,
		Protocol:      domain.ProtocolUsenet,
		TotalSize:     totalBytes,
		RemainingSize: remBytes,
		RemainingTime: parseDurationHHMMSS(slot.TimeLeft),
		Status:        status,
		ClientStatus:  mapSABClientStatus(slot.Status, status),
	}
}

func mapSABHistorySlot(slot sabHistorySlot) DownloadItem {
	status, ok := sabHistoryStatusMap[strings.ToLower(strings.TrimSpace(slot.Status))]
	if !ok {
		status = ItemStatusQueued
	}
	var canMove, canRemove bool
	switch status {
	case ItemStatusCompleted:
		canMove = true
		canRemove = true
	case ItemStatusFailed:
		canRemove = true
	}

	var addedAt *time.Time
	if slot.Completed > 0 {
		tm := time.Unix(int64(slot.Completed), 0).UTC()
		addedAt = &tm
	}

	failMsg := strings.TrimSpace(slot.FailMessage)
	lowerMsg := strings.ToLower(failMsg)
	isEncrypted := strings.Contains(lowerMsg, "encrypted") || strings.Contains(lowerMsg, "password")

	return DownloadItem{
		DownloadID:         strings.TrimSpace(slot.NzoID),
		Title:              slot.Name,
		Category:           slot.Category,
		Protocol:           domain.ProtocolUsenet,
		TotalSize:          int64(slot.Bytes),
		OutputPath:         strings.TrimSpace(slot.Storage),
		Status:             status,
		ClientStatus:       mapSABClientStatus(slot.Status, status),
		ClientStatusDetail: strings.TrimSpace(slot.ActionLine),
		Message:            failMsg,
		CanMoveFiles:       canMove,
		CanBeRemoved:       canRemove,
		IsEncrypted:        isEncrypted,
		AddedAt:            addedAt,
	}
}

func (c *sabnzbdClient) RemoveItem(ctx context.Context, downloadID string, deleteData bool) error {
	id := strings.TrimSpace(downloadID)
	if id == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "downloadID must not be empty")
	}

	delFiles := "0"
	if deleteData {
		delFiles = "1"
	}

	deleted, err := c.deleteFromScope(ctx, "queue", id, delFiles)
	if err == nil && deleted {
		return nil
	}

	histDeleted, histErr := c.deleteFromScope(ctx, "history", id, delFiles)
	if histErr == nil && histDeleted {
		return nil
	}
	if histErr != nil {
		return histErr
	}
	if err != nil {
		return err
	}
	return c.scrubber.wrap(ErrNotFound, "sabnzbd item %q not found", id)
}

func (c *sabnzbdClient) deleteFromScope(ctx context.Context, mode, id, delFiles string) (bool, error) {
	q := url.Values{}
	q.Set("name", "delete")
	q.Set("value", id)
	q.Set("del_files", delFiles)

	body, err := c.doRequest(ctx, http.MethodGet, c.buildQuery(mode, q), nil, "")
	if err != nil {
		return false, err
	}
	var resp struct {
		Status bool     `json:"status"`
		NzoIDs []string `json:"nzo_ids"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return false, c.scrubber.wrapErr(ErrRequestFailed, "decode sabnzbd delete response", err)
	}
	if !resp.Status {
		return false, nil
	}
	if resp.NzoIDs != nil && len(resp.NzoIDs) == 0 {
		return false, nil
	}
	return true, nil
}

// PostImportCategory is "": telling the client an import finished does
// nothing.
func (c *sabnzbdClient) PostImportCategory() string { return "" }

func (c *sabnzbdClient) MarkItemAsImported(_ context.Context, _ string) error {
	return nil
}

var (
	_ Client              = (*sabnzbdClient)(nil)
	_ MediaCategoryClient = (*sabnzbdClient)(nil)
)
