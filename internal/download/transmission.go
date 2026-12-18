package download

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const transmissionSessionHeader = "X-Transmission-Session-Id"

type transmissionClient struct {
	cfg        domain.DownloadClientConfig
	settings   domain.TransmissionSettings
	categories categoryConfig
	rpcURL     string
	httpClient *http.Client
	userAgent  string
	scrubber   *secretScrubber

	mu         sync.Mutex
	sessionID  string
	sessionGen uint64
}

func newTransmissionClient(cfg domain.DownloadClientConfig, s domain.TransmissionSettings, opts clientOptions) (*transmissionClient, error) {
	baseURL, err := buildBaseURL(s.Host, s.Port, s.UseSSL, s.URLBase)
	if err != nil {
		return nil, err
	}
	return &transmissionClient{
		cfg:        cfg,
		settings:   s,
		categories: newCategoryConfig(s.Category, opts.movieCategory, firstNonEmptyCategory(opts.tvCategory, s.TVCategory)),
		rpcURL:     BuildTransmissionRPCURL(baseURL),
		httpClient: resolveHTTPClient(opts),
		userAgent:  opts.userAgent,
		scrubber:   newSecretScrubber(opts.redactor, s.Password),
	}, nil
}

// BuildTransmissionRPCURL resolves a Transmission base URL to its RPC endpoint.
func BuildTransmissionRPCURL(base *url.URL) string {
	p := strings.TrimRight(base.Path, "/")
	switch {
	case p == "":
		return joinURLPath(base, "transmission/rpc")
	case strings.HasSuffix(p, "/transmission/rpc"):
		u := *base
		u.Path = p
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	case strings.HasSuffix(p, "/transmission"):
		return joinURLPath(base, "rpc")
	default:
		return joinURLPath(base, "transmission/rpc")
	}
}

func (c *transmissionClient) Config() domain.DownloadClientConfig {
	return c.cfg
}

func (c *transmissionClient) Protocol() domain.Protocol {
	return domain.ProtocolTorrent
}

func (c *transmissionClient) CategoryForMedia(mediaType domain.MediaType) string {
	return c.categories.forMedia(mediaType)
}

type transmissionRPCRequest struct {
	Method    string `json:"method"`
	Arguments any    `json:"arguments,omitempty"`
}

type transmissionRPCResponse struct {
	Result    string          `json:"result"`
	Arguments json.RawMessage `json:"arguments"`
}

func (c *transmissionClient) callRPC(ctx context.Context, method string, args any, out any) error {
	payload, err := json.Marshal(transmissionRPCRequest{
		Method:    method,
		Arguments: args,
	})
	if err != nil {
		return c.scrubber.wrapErr(ErrRequestFailed, "encode transmission rpc request", err)
	}

	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpcURL, bytes.NewReader(payload))
		if err != nil {
			return c.scrubber.wrapErr(ErrRequestFailed, "build transmission rpc request", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if c.userAgent != "" {
			req.Header.Set("User-Agent", c.userAgent)
		}
		if c.settings.Username != "" || c.settings.Password != "" {
			req.SetBasicAuth(c.settings.Username, c.settings.Password)
		}

		c.mu.Lock()
		sid := c.sessionID
		gen := c.sessionGen
		c.mu.Unlock()
		if sid != "" {
			req.Header.Set(transmissionSessionHeader, sid)
		}

		status, headers, body, doErr := doHTTP(ctx, c.httpClient, req, c.scrubber)
		if doErr != nil {
			return doErr
		}

		if status == http.StatusConflict {
			newSID := strings.TrimSpace(headers.Get(transmissionSessionHeader))
			if newSID == "" {
				return c.scrubber.wrap(ErrRequestFailed, "transmission returned 409 without %s header", transmissionSessionHeader)
			}
			c.mu.Lock()
			if c.sessionGen == gen {
				c.sessionID = newSID
				c.sessionGen++
			}
			c.mu.Unlock()
			continue
		}

		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return c.scrubber.wrap(ErrAuth, "transmission returned status %d", status)
		}
		if status < 200 || status >= 300 {
			return c.scrubber.wrap(ErrRequestFailed, "transmission returned status %d: %s", status, strings.TrimSpace(string(body)))
		}

		var rpcResp transmissionRPCResponse
		if err := json.Unmarshal(body, &rpcResp); err != nil {
			return c.scrubber.wrapErr(ErrRequestFailed, "decode transmission rpc response", err)
		}
		if rpcResp.Result != "success" {
			return c.scrubber.wrap(ErrRequestFailed, "transmission %s failed: %s", method, rpcResp.Result)
		}
		if out != nil && len(rpcResp.Arguments) > 0 {
			if err := json.Unmarshal(rpcResp.Arguments, out); err != nil {
				return c.scrubber.wrapErr(ErrRequestFailed, "decode transmission rpc arguments", err)
			}
		}
		return nil
	}

	return c.scrubber.wrap(ErrRequestFailed, "transmission session negotiation exceeded retries")
}

func (c *transmissionClient) Test(ctx context.Context) (*ClientInfo, error) {
	var args struct {
		Version     string `json:"version"`
		DownloadDir string `json:"download-dir"`
	}
	if err := c.callRPC(ctx, "session-get", nil, &args); err != nil {
		return nil, err
	}

	var roots []string
	roots = appendUniqueString(roots, args.DownloadDir)
	roots = appendUniqueString(roots, c.settings.Directory)

	return &ClientInfo{
		Name:        c.cfg.Name,
		Version:     strings.TrimSpace(args.Version),
		OutputRoots: roots,
	}, nil
}

func (c *transmissionClient) Add(ctx context.Context, req AddRequest) (string, error) {
	args := make(map[string]any)
	switch {
	case len(req.Data) > 0:
		args["metainfo"] = base64.StdEncoding.EncodeToString(req.Data)
	case strings.TrimSpace(req.DownloadURL) != "":
		args["filename"] = strings.TrimSpace(req.DownloadURL)
	default:
		return "", c.scrubber.wrap(ErrInvalidConfig, "add request requires Data or DownloadURL")
	}

	args["paused"] = req.Paused || c.settings.AddPaused
	if dir := strings.TrimSpace(c.settings.Directory); dir != "" {
		args["download-dir"] = dir
	}

	if cat := c.categories.resolveAdd(req); cat != "" {
		args["labels"] = []string{cat}
	}

	var respArgs struct {
		TorrentAdded *struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			HashString string `json:"hashString"`
		} `json:"torrent-added"`
		TorrentDuplicate *struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			HashString string `json:"hashString"`
		} `json:"torrent-duplicate"`
	}
	if err := c.callRPC(ctx, "torrent-add", args, &respArgs); err != nil {
		return "", err
	}

	if respArgs.TorrentAdded != nil && respArgs.TorrentAdded.HashString != "" {
		return strings.ToUpper(strings.TrimSpace(respArgs.TorrentAdded.HashString)), nil
	}
	if respArgs.TorrentDuplicate != nil && respArgs.TorrentDuplicate.HashString != "" {
		return strings.ToUpper(strings.TrimSpace(respArgs.TorrentDuplicate.HashString)), nil
	}
	return "", c.scrubber.wrap(ErrRequestFailed, "transmission torrent-add returned neither torrent-added nor torrent-duplicate")
}

type transmissionTorrent struct {
	ID            int64    `json:"id"`
	HashString    string   `json:"hashString"`
	Name          string   `json:"name"`
	TotalSize     int64    `json:"totalSize"`
	LeftUntilDone int64    `json:"leftUntilDone"`
	Status        int      `json:"status"`
	ETA           int64    `json:"eta"`
	DownloadDir   string   `json:"downloadDir"`
	Error         int      `json:"error"`
	ErrorString   string   `json:"errorString"`
	IsFinished    bool     `json:"isFinished"`
	PercentDone   float64  `json:"percentDone"`
	UploadRatio   float64  `json:"uploadRatio"`
	Labels        []string `json:"labels"`
	AddedDate     int64    `json:"addedDate"`
}

var transmissionFields = []string{
	"id",
	"hashString",
	"name",
	"totalSize",
	"leftUntilDone",
	"status",
	"eta",
	"downloadDir",
	"error",
	"errorString",
	"isFinished",
	"percentDone",
	"uploadRatio",
	"labels",
	"addedDate",
}

func (c *transmissionClient) GetItems(ctx context.Context) ([]DownloadItem, error) {
	return c.GetItemsForCategories(ctx, c.categories.configuredCategories())
}

func (c *transmissionClient) GetItemsForCategories(ctx context.Context, categories []string) ([]DownloadItem, error) {
	var respArgs struct {
		Torrents []transmissionTorrent `json:"torrents"`
	}
	reqArgs := map[string]any{
		"fields": transmissionFields,
	}
	if err := c.callRPC(ctx, "torrent-get", reqArgs, &respArgs); err != nil {
		return nil, err
	}

	cats := normalizeCategories(categories)
	if len(cats) == 0 {
		cats = c.categories.configuredCategories()
	}

	items := make([]DownloadItem, 0, len(respArgs.Torrents))
	for _, t := range respArgs.Torrents {
		matchedCat, ok := matchingCategoryLabel(cats, t.Labels)
		if !ok {
			continue
		}
		items = append(items, mapTransmissionTorrent(t, matchedCat))
	}
	return items, nil
}

func mapTransmissionTorrent(t transmissionTorrent, filterCat string) DownloadItem {
	status, clientStatus, canMove, canRemove := mapTransmissionStatus(t)

	category := filterCat
	if category == "" && len(t.Labels) > 0 {
		category = t.Labels[0]
	}

	remaining := t.LeftUntilDone
	if remaining < 0 {
		remaining = 0
	}

	var remainingTime *time.Duration
	if t.ETA >= 0 {
		d := time.Duration(t.ETA) * time.Second
		remainingTime = &d
	}

	outputPath := strings.TrimSpace(t.DownloadDir)
	if outputPath != "" && strings.TrimSpace(t.Name) != "" {
		outputPath = path.Join(outputPath, strings.TrimSpace(t.Name))
	}

	var addedAt *time.Time
	if t.AddedDate > 0 {
		tm := time.Unix(t.AddedDate, 0).UTC()
		addedAt = &tm
	}

	return DownloadItem{
		DownloadID:    strings.ToUpper(strings.TrimSpace(t.HashString)),
		Title:         t.Name,
		Category:      category,
		Protocol:      domain.ProtocolTorrent,
		TotalSize:     t.TotalSize,
		RemainingSize: remaining,
		RemainingTime: remainingTime,
		OutputPath:    outputPath,
		Status:        status,
		ClientStatus:  clientStatus,
		Message:       t.ErrorString,
		CanMoveFiles:  canMove,
		CanBeRemoved:  canRemove,
		SeedRatio:     t.UploadRatio,
		AddedAt:       addedAt,
	}
}

func mapTransmissionStatus(t transmissionTorrent) (ItemStatus, string, bool, bool) {
	if t.Error >= 3 {
		return ItemStatusFailed, "failed", false, false
	}
	if t.Error > 0 {
		return ItemStatusWarning, "warning", false, false
	}

	switch t.Status {
	case 0: // stopped
		if t.IsFinished || (t.LeftUntilDone == 0 && t.PercentDone >= 1) {
			return ItemStatusCompleted, "completed", true, true
		}
		return ItemStatusPaused, "paused", false, false
	case 1: // check-wait
		return ItemStatusQueued, "queued", false, false
	case 2: // checking
		return ItemStatusDownloading, "checking", false, false
	case 3: // download-wait
		return ItemStatusQueued, "queued", false, false
	case 4: // downloading
		return ItemStatusDownloading, "downloading", false, false
	case 5, 6: // seed-wait, seeding
		return ItemStatusCompleted, "seeding", t.IsFinished, t.IsFinished
	default:
		return ItemStatusQueued, "queued", false, false
	}
}

func (c *transmissionClient) RemoveItem(ctx context.Context, downloadID string, deleteData bool) error {
	id := strings.TrimSpace(downloadID)
	if id == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "downloadID must not be empty")
	}
	args := map[string]any{
		"ids":               []string{strings.ToLower(id)},
		"delete-local-data": deleteData,
	}
	return c.callRPC(ctx, "torrent-remove", args, nil)
}

// PostImportCategory is the category a finished import moves an item to,
// "" when none is configured.
func (c *transmissionClient) PostImportCategory() string {
	return strings.TrimSpace(c.settings.PostImportCategory)
}

func (c *transmissionClient) MarkItemAsImported(ctx context.Context, downloadID string) error {
	postCat := strings.TrimSpace(c.settings.PostImportCategory)
	if postCat == "" {
		return nil
	}
	id := strings.TrimSpace(downloadID)
	if id == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "downloadID must not be empty")
	}
	args := map[string]any{
		"ids":    []string{strings.ToLower(id)},
		"labels": []string{postCat},
	}
	return c.callRPC(ctx, "torrent-set", args, nil)
}

var (
	_ Client              = (*transmissionClient)(nil)
	_ MediaCategoryClient = (*transmissionClient)(nil)
)
