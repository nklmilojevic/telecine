package download

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

var nzbgetQueueStatusMap = map[string]ItemStatus{
	"PAUSED":             ItemStatusPaused,
	"QUEUED":             ItemStatusQueued,
	"PP_QUEUED":          ItemStatusQueued,
	"FETCHING":           ItemStatusQueued,
	"DOWNLOADING":        ItemStatusDownloading,
	"LOADING_PARS":       ItemStatusDownloading,
	"VERIFYING_SOURCES":  ItemStatusDownloading,
	"REPAIRING":          ItemStatusDownloading,
	"VERIFYING_REPAIRED": ItemStatusDownloading,
	"UNPACKING":          ItemStatusDownloading,
	"MOVING":             ItemStatusDownloading,
	"EXECUTING_SCRIPT":   ItemStatusDownloading,
}

type nzbgetClient struct {
	cfg        domain.DownloadClientConfig
	settings   domain.NZBGetSettings
	categories categoryConfig
	rpcURL     string
	httpClient *http.Client
	userAgent  string
	scrubber   *secretScrubber
}

func newNZBGetClient(cfg domain.DownloadClientConfig, s domain.NZBGetSettings, opts clientOptions) (*nzbgetClient, error) {
	baseURL, err := buildBaseURL(s.Host, s.Port, s.UseSSL, s.URLBase)
	if err != nil {
		return nil, err
	}
	return &nzbgetClient{
		cfg:        cfg,
		settings:   s,
		categories: newCategoryConfig(s.Category, opts.movieCategory, firstNonEmptyCategory(opts.tvCategory, s.TVCategory)),
		rpcURL:     joinURLPath(baseURL, "jsonrpc"),
		httpClient: resolveHTTPClient(opts),
		userAgent:  opts.userAgent,
		scrubber:   newSecretScrubber(opts.redactor, s.Password),
	}, nil
}

func (c *nzbgetClient) Config() domain.DownloadClientConfig {
	return c.cfg
}

func (c *nzbgetClient) Protocol() domain.Protocol {
	return domain.ProtocolUsenet
}

func (c *nzbgetClient) CategoryForMedia(mediaType domain.MediaType) string {
	return c.categories.forMedia(mediaType)
}

type nzbgetRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
	ID      int    `json:"id"`
}

type nzbgetRPCError struct {
	Name    string `json:"name"`
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type nzbgetRPCResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *nzbgetRPCError `json:"error"`
}

func (c *nzbgetClient) callRPC(ctx context.Context, method string, params []any, out any) error {
	if params == nil {
		params = []any{}
	}
	payload, err := json.Marshal(nzbgetRPCRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
		ID:      1,
	})
	if err != nil {
		return c.scrubber.wrapErr(ErrRequestFailed, "encode nzbget rpc request", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpcURL, bytes.NewReader(payload))
	if err != nil {
		return c.scrubber.wrapErr(ErrRequestFailed, "build nzbget rpc request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if c.settings.Username != "" || c.settings.Password != "" {
		req.SetBasicAuth(c.settings.Username, c.settings.Password)
	}

	status, _, body, doErr := doHTTP(ctx, c.httpClient, req, c.scrubber)
	if doErr != nil {
		return doErr
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return c.scrubber.wrap(ErrAuth, "nzbget returned status %d", status)
	}
	if status < 200 || status >= 300 {
		return c.scrubber.wrap(ErrRequestFailed, "nzbget returned status %d: %s", status, strings.TrimSpace(string(body)))
	}

	var rpcResp nzbgetRPCResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return c.scrubber.wrapErr(ErrRequestFailed, "decode nzbget rpc response", err)
	}
	if rpcResp.Error != nil {
		return c.scrubber.wrap(ErrRequestFailed, "nzbget %s failed (%d): %s", method, rpcResp.Error.Code, rpcResp.Error.Message)
	}
	if out != nil && len(rpcResp.Result) > 0 {
		if err := json.Unmarshal(rpcResp.Result, out); err != nil {
			return c.scrubber.wrapErr(ErrRequestFailed, "decode nzbget %s result", err)
		}
	}
	return nil
}

func (c *nzbgetClient) Test(ctx context.Context) (*ClientInfo, error) {
	var version string
	if err := c.callRPC(ctx, "version", nil, &version); err != nil {
		return nil, err
	}

	var status struct {
		ServerStandBy bool `json:"ServerStandBy"`
	}
	if err := c.callRPC(ctx, "status", nil, &status); err != nil {
		return nil, err
	}

	var cfgEntries []struct {
		Name  string `json:"Name"`
		Value string `json:"Value"`
	}
	if err := c.callRPC(ctx, "config", nil, &cfgEntries); err != nil {
		return nil, err
	}

	cfgMap := make(map[string]string, len(cfgEntries))
	for _, entry := range cfgEntries {
		cfgMap[entry.Name] = entry.Value
	}

	mainDir := cfgMap["MainDir"]
	expandMainDir := func(v string) string {
		if mainDir != "" {
			return strings.ReplaceAll(v, "${MainDir}", mainDir)
		}
		return v
	}

	var roots []string
	roots = appendUniqueString(roots, expandMainDir(cfgMap["DestDir"]))

	targetCats := c.categories.configuredCategories()
	for _, entry := range cfgEntries {
		if !strings.HasPrefix(entry.Name, "Category") || !strings.HasSuffix(entry.Name, ".Name") {
			continue
		}
		if len(targetCats) > 0 && !categoryMatches(targetCats, entry.Value) {
			continue
		}
		prefix := strings.TrimSuffix(entry.Name, ".Name")
		if dest := expandMainDir(cfgMap[prefix+".DestDir"]); dest != "" {
			roots = appendUniqueString(roots, dest)
		}
	}

	return &ClientInfo{
		Name:        c.cfg.Name,
		Version:     strings.TrimSpace(version),
		OutputRoots: roots,
	}, nil
}

func (c *nzbgetClient) Add(ctx context.Context, req AddRequest) (string, error) {
	var content string
	switch {
	case len(req.Data) > 0:
		content = base64.StdEncoding.EncodeToString(req.Data)
	case strings.TrimSpace(req.DownloadURL) != "":
		content = strings.TrimSpace(req.DownloadURL)
	default:
		return "", c.scrubber.wrap(ErrInvalidConfig, "add request requires Data or DownloadURL")
	}

	filename := strings.TrimSpace(req.Filename)
	if filename == "" {
		filename = strings.TrimSpace(req.Title)
	}
	if filename == "" {
		filename = "release.nzb"
	}

	category := c.categories.resolveAdd(req)

	paused := req.Paused || c.settings.AddPaused
	params := []any{
		filename,
		content,
		category,
		c.settings.RecentPriority,
		false, // AddToTop
		paused,
		"",    // DupeKey
		0,     // DupeScore
		"ALL", // DupeMode
		[]any{},
	}

	var nzbID int64
	if err := c.callRPC(ctx, "append", params, &nzbID); err != nil {
		return "", err
	}
	if nzbID <= 0 {
		return "", c.scrubber.wrap(ErrRequestFailed, "nzbget append returned invalid id %d", nzbID)
	}
	return strconv.FormatInt(nzbID, 10), nil
}

type nzbgetGroup struct {
	NZBID           int64   `json:"NZBID"`
	NZBName         string  `json:"NZBName"`
	Category        string  `json:"Category"`
	DestDir         string  `json:"DestDir"`
	Status          string  `json:"Status"`
	FileSizeLo      uint32  `json:"FileSizeLo"`
	FileSizeHi      uint32  `json:"FileSizeHi"`
	FileSizeMB      float64 `json:"FileSizeMB"`
	RemainingSizeLo uint32  `json:"RemainingSizeLo"`
	RemainingSizeHi uint32  `json:"RemainingSizeHi"`
	RemainingSizeMB float64 `json:"RemainingSizeMB"`
	MinPostTime     int64   `json:"MinPostTime"`
}

type nzbgetHistoryItem struct {
	NZBID       int64   `json:"NZBID"`
	Name        string  `json:"Name"`
	NZBName     string  `json:"NZBName"`
	Category    string  `json:"Category"`
	DestDir     string  `json:"DestDir"`
	FinalDir    string  `json:"FinalDir"`
	Status      string  `json:"Status"`
	FileSizeLo  uint32  `json:"FileSizeLo"`
	FileSizeHi  uint32  `json:"FileSizeHi"`
	FileSizeMB  float64 `json:"FileSizeMB"`
	HistoryTime int64   `json:"HistoryTime"`
}

func (c *nzbgetClient) GetItems(ctx context.Context) ([]DownloadItem, error) {
	return c.GetItemsForCategories(ctx, c.categories.configuredCategories())
}

func (c *nzbgetClient) GetItemsForCategories(ctx context.Context, categories []string) ([]DownloadItem, error) {
	var groups []nzbgetGroup
	if err := c.callRPC(ctx, "listgroups", []any{0}, &groups); err != nil {
		return nil, err
	}

	var history []nzbgetHistoryItem
	if err := c.callRPC(ctx, "history", []any{false}, &history); err != nil {
		return nil, err
	}

	cats := normalizeCategories(categories)
	if len(cats) == 0 {
		cats = c.categories.configuredCategories()
	}
	byID := make(map[string]int)
	items := make([]DownloadItem, 0, len(groups)+len(history))

	for _, g := range groups {
		if !categoryMatches(cats, g.Category) {
			continue
		}
		item := mapNZBGetGroup(g)
		byID[item.DownloadID] = len(items)
		items = append(items, item)
	}

	for _, h := range history {
		if !categoryMatches(cats, h.Category) {
			continue
		}
		item := mapNZBGetHistory(h)
		if idx, exists := byID[item.DownloadID]; exists {
			items[idx] = item
			continue
		}
		byID[item.DownloadID] = len(items)
		items = append(items, item)
	}

	return items, nil
}

func nzbgetSizeBytes(lo, hi uint32, mb float64) int64 {
	if lo != 0 || hi != 0 {
		return (int64(hi) << 32) | int64(lo)
	}
	return int64(mb * bytesPerMiB)
}

func mapNZBGetClientStatus(raw string, fallback ItemStatus) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "UNPACKING":
		return "unpacking"
	case "VERIFYING_SOURCES", "VERIFYING_REPAIRED", "LOADING_PARS":
		return "verifying"
	case "REPAIRING":
		return "repairing"
	case "MOVING":
		return "moving"
	case "EXECUTING_SCRIPT":
		return "postprocessing"
	case "PAUSED":
		return "paused"
	case "QUEUED", "PP_QUEUED":
		return "queued"
	case "FETCHING":
		return "fetching"
	case "DOWNLOADING":
		return "downloading"
	default:
		return string(fallback)
	}
}

func mapNZBGetGroup(g nzbgetGroup) DownloadItem {
	status, ok := nzbgetQueueStatusMap[strings.ToUpper(strings.TrimSpace(g.Status))]
	if !ok {
		status = ItemStatusQueued
	}

	var addedAt *time.Time
	if g.MinPostTime > 0 {
		tm := time.Unix(g.MinPostTime, 0).UTC()
		addedAt = &tm
	}

	return DownloadItem{
		DownloadID:    strconv.FormatInt(g.NZBID, 10),
		Title:         g.NZBName,
		Category:      g.Category,
		Protocol:      domain.ProtocolUsenet,
		TotalSize:     nzbgetSizeBytes(g.FileSizeLo, g.FileSizeHi, g.FileSizeMB),
		RemainingSize: nzbgetSizeBytes(g.RemainingSizeLo, g.RemainingSizeHi, g.RemainingSizeMB),
		OutputPath:    strings.TrimSpace(g.DestDir),
		Status:        status,
		ClientStatus:  mapNZBGetClientStatus(g.Status, status),
		AddedAt:       addedAt,
	}
}

func mapNZBGetHistory(h nzbgetHistoryItem) DownloadItem {
	title := strings.TrimSpace(h.Name)
	if title == "" {
		title = strings.TrimSpace(h.NZBName)
	}
	outputPath := strings.TrimSpace(h.FinalDir)
	if outputPath == "" {
		outputPath = strings.TrimSpace(h.DestDir)
	}

	upper := strings.ToUpper(strings.TrimSpace(h.Status))
	major, _, _ := strings.Cut(upper, "/")

	var status ItemStatus
	var canMove, canRemove bool
	var message string
	switch major {
	case "SUCCESS":
		status = ItemStatusCompleted
		canMove = true
		canRemove = true
	case "WARNING":
		status = ItemStatusWarning
		canRemove = true
		message = h.Status
	case "FAILURE", "BAD", "DELETED":
		status = ItemStatusFailed
		canRemove = true
		message = h.Status
	default:
		status = ItemStatusFailed
		canRemove = true
		message = h.Status
	}

	isEncrypted := strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "ENCRYPT")

	var addedAt *time.Time
	if h.HistoryTime > 0 {
		tm := time.Unix(h.HistoryTime, 0).UTC()
		addedAt = &tm
	}

	return DownloadItem{
		DownloadID:   strconv.FormatInt(h.NZBID, 10),
		Title:        title,
		Category:     h.Category,
		Protocol:     domain.ProtocolUsenet,
		TotalSize:    nzbgetSizeBytes(h.FileSizeLo, h.FileSizeHi, h.FileSizeMB),
		OutputPath:   outputPath,
		Status:       status,
		Message:      message,
		CanMoveFiles: canMove,
		CanBeRemoved: canRemove,
		IsEncrypted:  isEncrypted,
		AddedAt:      addedAt,
	}
}

func (c *nzbgetClient) RemoveItem(ctx context.Context, downloadID string, deleteData bool) error {
	id, err := strconv.ParseInt(strings.TrimSpace(downloadID), 10, 64)
	if err != nil || id <= 0 {
		return c.scrubber.wrap(ErrInvalidConfig, "invalid nzbget downloadID %q", downloadID)
	}

	groupCmd := "GroupDelete"
	historyCmd := "HistoryDelete"
	if deleteData {
		groupCmd = "GroupFinalDelete"
		historyCmd = "HistoryFinalDelete"
	}

	var ok bool
	if err := c.callRPC(ctx, "editqueue", []any{groupCmd, "", []int64{id}}, &ok); err != nil {
		return err
	}
	if ok {
		return nil
	}

	if err := c.callRPC(ctx, "editqueue", []any{historyCmd, "", []int64{id}}, &ok); err != nil {
		return err
	}
	if ok {
		return nil
	}
	return c.scrubber.wrap(ErrNotFound, "nzbget item %d not found", id)
}

// PostImportCategory is "": telling the client an import finished does
// nothing.
func (c *nzbgetClient) PostImportCategory() string { return "" }

func (c *nzbgetClient) MarkItemAsImported(_ context.Context, _ string) error {
	return nil
}

var (
	_ Client              = (*nzbgetClient)(nil)
	_ MediaCategoryClient = (*nzbgetClient)(nil)
)
