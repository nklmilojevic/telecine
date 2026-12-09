package scheduler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var qbitTempPasswordRegex = regexp.MustCompile(`temporary password is provided for this session:\s*(\S+)`)

func TestDockerE2EQBittorrentEndToEnd(t *testing.T) {
	if os.Getenv("TELECINE_DOCKER_E2E") != "1" {
		t.Skip("set TELECINE_DOCKER_E2E=1 to run real Docker Compose qBittorrent E2E test")
	}
	requireFFmpegAndFFprobe(t)
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not found on PATH: %v", err)
	}

	composeFile, err := filepath.Abs(filepath.Join("..", "..", "test", "e2e", "docker-compose.qbittorrent.yml"))
	if err != nil {
		t.Fatalf("resolve compose file: %v", err)
	}
	if _, err := os.Stat(composeFile); err != nil {
		t.Fatalf("stat compose file %q: %v", composeFile, err)
	}

	tmpParent := filepath.Join(filepath.Dir(composeFile), ".tmp")
	if err := os.MkdirAll(tmpParent, 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", tmpParent, err)
	}
	baseDir, err := os.MkdirTemp(tmpParent, "run-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(baseDir)
	})
	if resolved, rerr := filepath.EvalSymlinks(baseDir); rerr == nil {
		baseDir = resolved
	}
	configDir := filepath.Join(baseDir, "qbit-config")
	downloadsDir := filepath.Join(baseDir, "downloads")
	moviesDir := filepath.Join(baseDir, "movies")
	dbDir := filepath.Join(baseDir, "db")
	for _, d := range []string{configDir, filepath.Join(configDir, "qBittorrent"), downloadsDir, moviesDir, dbDir} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	qbitPort := allocateFreePort(t)
	qbitConf := strings.Join([]string{
		"[BitTorrent]",
		"Session\\DefaultSavePath=/downloads/",
		"Session\\TempPathEnabled=false",
		"",
		"[LegalNotice]",
		"Accepted=true",
		"",
		"[Meta]",
		"MigrationVersion=12",
		"",
		"[WebUI]",
		"Address=*",
		fmt.Sprintf("Port=%d", qbitPort),
		"ServerDomains=*",
		"HostHeaderValidation=false",
		"CSRFProtection=false",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(configDir, "qBittorrent", "qBittorrent.conf"), []byte(qbitConf), 0o644); err != nil {
		t.Fatalf("write qBittorrent.conf: %v", err)
	}

	projectName := fmt.Sprintf("telecine-e2e-%d", time.Now().UnixNano())
	composeEnv := append(
		os.Environ(),
		fmt.Sprintf("QBIT_PORT=%d", qbitPort),
		fmt.Sprintf("E2E_CONFIG_DIR=%s", configDir),
		fmt.Sprintf("E2E_DOWNLOADS_DIR=%s", downloadsDir),
		fmt.Sprintf("E2E_MOVIES_DIR=%s", moviesDir),
		fmt.Sprintf("E2E_PUID=%d", os.Getuid()),
		fmt.Sprintf("E2E_PGID=%d", os.Getgid()),
	)

	runCompose := func(args ...string) (string, error) {
		fullArgs := append([]string{"compose", "-p", projectName, "-f", composeFile}, args...)
		cmd := exec.CommandContext(context.Background(), "docker", fullArgs...)
		cmd.Env = composeEnv
		out, cerr := cmd.CombinedOutput()
		return string(out), cerr
	}

	t.Cleanup(func() {
		out, derr := runCompose("down", "-v", "--remove-orphans")
		if derr != nil {
			t.Logf("docker compose down -v warning: %v\n%s", derr, out)
		}
	})

	if out, err := runCompose("up", "-d"); err != nil {
		t.Fatalf("docker compose up -d failed: %v\n%s", err, out)
	}

	qbitBaseURL := fmt.Sprintf("http://127.0.0.1:%d", qbitPort)
	password := waitForQBittorrentReady(t, qbitBaseURL, runCompose)
	configureQBittorrentSavePath(t, qbitBaseURL, "admin", password)

	// Generate real >=130s MKV and matching .torrent into qBittorrent's /downloads mount.
	releaseTitle := "Arrival.2016.1080p.BluRay.x264-SPARKS"
	mkvFileName := releaseTitle + ".mkv"
	srcVideoPath := filepath.Join(downloadsDir, mkvFileName)
	videoBytes := generateSampleMKV(t, srcVideoPath, 130)

	torrentBytes, err := indexer.BuildTorrent(mkvFileName, videoBytes, "http://127.0.0.1:19999/announce")
	if err != nil {
		t.Fatalf("BuildTorrent: %v", err)
	}
	torrentMeta, err := indexer.ParseTorrent(torrentBytes)
	if err != nil {
		t.Fatalf("ParseTorrent: %v", err)
	}
	expectedHash := strings.ToUpper(torrentMeta.InfoHash)

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			dlURL := torznabSrv.URL + "/download/arrival.torrent"
			item := torznabItemXML(
				releaseTitle,
				"e2e-guid-arrival-1",
				dlURL,
				1500*1024*1024,
				torrentMeta.InfoHash,
				329865,
				50,
			)
			_, _ = io.WriteString(w, buildTorznabFeedXML(item))
		case "/download/arrival.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.Header().Set("Content-Disposition", `attachment; filename="arrival.torrent"`)
			_, _ = w.Write(torrentBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	webhookRec := newWebhookRecorder(t)

	st := openTestStore(t, dbDir)
	ctx := context.Background()
	_, movieRow := seedTestProfileAndMovie(t, st, moviesDir, "Arrival", 2016, 329865, "tt2543164")

	if _, err := st.WriteQueries().UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
		QualityID: int64(domain.QualityBluray1080p.ID),
		Title:     domain.QualityBluray1080p.Name,
		Weight:    1,
		MinSize:   0,
	}); err != nil {
		t.Fatalf("UpsertQualityDefinition: %v", err)
	}

	seedTorznabIndexer(t, st, "E2ETorznab", torznabSrv.URL, 1)
	seedWebhookNotification(t, st, webhookRec.server.URL)

	qbitSettings := domain.QBittorrentSettings{
		Host:          "127.0.0.1",
		Port:          qbitPort,
		Username:      "admin",
		Password:      password,
		Category:      "movies",
		ContentLayout: 2, // NoSubfolder
	}
	qbitSettingsBytes, err := json.Marshal(qbitSettings)
	if err != nil {
		t.Fatalf("marshal qbittorrent settings: %v", err)
	}
	dlClientRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindQBittorrent),
		Name:                     "DockerQBittorrent",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 0,
		RemoveFailedDownloads:    1,
		SettingsJson:             string(qbitSettingsBytes),
		TagsJson:                 "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	if _, err := st.WriteQueries().CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
		Host:       "127.0.0.1",
		RemotePath: "/downloads",
		LocalPath:  downloadsDir,
	}); err != nil {
		t.Fatalf("CreateRemotePathMapping: %v", err)
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Run RssSync -> Decision Engine -> GrabRelease -> Real qBittorrent upload.
	rssRes, err := svc.RssSync(ctx)
	if err != nil {
		t.Fatalf("RssSync: %v", err)
	}
	if rssRes.Grabbed != 1 {
		t.Fatalf("RssSync = %+v, want Grabbed=1", rssRes)
	}

	// 2. Poll real qBittorrent until torrent verifies pieces and reaches 100% completed.
	realQBit, err := download.NewClient(domain.DownloadClientConfig{
		ID:       dlClientRow.ID,
		Kind:     domain.DownloadClientKindQBittorrent,
		Name:     dlClientRow.Name,
		Enabled:  true,
		Priority: 1,
		Settings: qbitSettings,
	})
	if err != nil {
		t.Fatalf("download.NewClient: %v", err)
	}

	waitDeadline := time.Now().Add(60 * time.Second)
	var completedItem *download.DownloadItem
	for time.Now().Before(waitDeadline) {
		items, gerr := realQBit.GetItems(ctx)
		if gerr == nil {
			for i := range items {
				if strings.EqualFold(items[i].DownloadID, expectedHash) &&
					items[i].Status == download.ItemStatusCompleted &&
					items[i].RemainingSize == 0 {
					it := items[i]
					completedItem = &it
					break
				}
			}
		}
		if completedItem != nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if completedItem == nil {
		items, _ := realQBit.GetItems(ctx)
		t.Fatalf("timed out waiting for qBittorrent torrent %s to complete; items=%+v", expectedHash, items)
	}
	t.Logf("qBittorrent completed item: id=%s status=%s outputPath=%q size=%d",
		completedItem.DownloadID, completedItem.Status, completedItem.OutputPath, completedItem.TotalSize)

	// 3. Run RefreshMonitoredDownloads -> RemotePathMapping -> Hardlink Import -> ffprobe -> History -> Webhook.
	importDeadline := time.Now().Add(30 * time.Second)
	var pollRes scheduler.DownloadPollResult
	for time.Now().Before(importDeadline) {
		pollRes, err = svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("RefreshMonitoredDownloads: %v", err)
		}
		if pollRes.Imported == 1 {
			break
		}
		time.Sleep(1 * time.Second)
	}
	if pollRes.Imported != 1 {
		t.Fatalf("RefreshMonitoredDownloads = %+v (want Imported=1), tracked=%+v", pollRes, svc.TrackedDownloads())
	}

	// 4. Verify hardlink shares exact inode, ffprobe MediaInfo, history, and webhooks.
	files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected 1 movie_file row, got %d err=%v", len(files), err)
	}
	srcStat, err := os.Stat(srcVideoPath)
	if err != nil {
		t.Fatalf("stat source %q: %v", srcVideoPath, err)
	}
	dstStat, err := os.Stat(files[0].Path)
	if err != nil {
		t.Fatalf("stat imported %q: %v", files[0].Path, err)
	}
	if !os.SameFile(srcStat, dstStat) {
		t.Fatalf("expected hardlink inode match between %q and %q", srcVideoPath, files[0].Path)
	}
	t.Logf("verified hardlink match: src=%q dst=%q size=%d", srcVideoPath, files[0].Path, dstStat.Size())

	if !files[0].MediaInfoJson.Valid {
		t.Fatal("expected movie_files.media_info_json to be populated")
	}
	var mi domain.MediaInfo
	if err := json.Unmarshal([]byte(files[0].MediaInfoJson.String), &mi); err != nil {
		t.Fatalf("unmarshal media_info_json: %v", err)
	}
	if mi.Width != 320 || mi.Height != 240 || mi.VideoFormat == "" || mi.RuntimeSeconds < 130 {
		t.Fatalf("unexpected ffprobe MediaInfo: %+v", mi)
	}
	t.Logf("verified ffprobe MediaInfo: codec=%s width=%d height=%d runtime=%ds audio=%s",
		mi.VideoFormat, mi.Width, mi.Height, mi.RuntimeSeconds, mi.AudioCodec)

	histRows, err := st.ReadQueries().ListHistoryByDownloadID(ctx, expectedHash)
	if err != nil {
		t.Fatalf("ListHistoryByDownloadID: %v", err)
	}
	var histTypes []string
	for _, h := range histRows {
		histTypes = append(histTypes, h.EventType)
	}
	if !slices.Contains(histTypes, string(domain.HistoryEventGrabbed)) ||
		!slices.Contains(histTypes, string(domain.HistoryEventImported)) {
		t.Fatalf("expected grabbed and imported history events for %s, got %v", expectedHash, histTypes)
	}
	t.Logf("verified history events for %s: %v", expectedHash, histTypes)

	webhooks := webhookRec.snapshot()
	var webhookEvents []string
	for _, ev := range webhooks {
		if et, ok := ev["eventType"].(string); ok {
			webhookEvents = append(webhookEvents, et)
		}
	}
	if !slices.Contains(webhookEvents, "Grab") || !slices.Contains(webhookEvents, "Download") {
		t.Fatalf("expected Grab and Download webhook deliveries, got %v", webhookEvents)
	}
	t.Logf("verified webhook deliveries: %v", webhookEvents)
}

func allocateFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port: %v", err)
	}
	defer func() {
		_ = ln.Close()
	}()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener addr type %T", ln.Addr())
	}
	return addr.Port
}

func waitForQBittorrentReady(t *testing.T, baseURL string, runCompose func(args ...string) (string, error)) string {
	t.Helper()
	httpClient := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(60 * time.Second)
	var (
		password   string
		lastStatus int
		lastBody   string
		lastErr    error
	)

	for time.Now().Before(deadline) {
		if password == "" {
			logs, err := runCompose("logs", "qbittorrent")
			if err == nil {
				if m := qbitTempPasswordRegex.FindStringSubmatch(logs); len(m) == 2 {
					password = strings.TrimSpace(m[1])
				}
			}
		}

		resp, err := httpClient.Get(baseURL + "/api/v2/app/version")
		lastErr = err
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			lastStatus = resp.StatusCode
			lastBody = strings.TrimSpace(string(b))
			if password != "" && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized) {
				return password
			}
		}
		time.Sleep(500 * time.Millisecond)
	}

	logs, _ := runCompose("logs", "qbittorrent")
	t.Fatalf("timed out waiting for qBittorrent WebUI at %s (passwordFound=%v lastStatus=%d lastBody=%q lastErr=%v)\nlogs:\n%s",
		baseURL, password != "", lastStatus, lastBody, lastErr, logs)
	return ""
}

func configureQBittorrentSavePath(t *testing.T, baseURL, username, password string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	hc := &http.Client{Jar: jar, Timeout: 10 * time.Second}

	loginForm := url.Values{}
	loginForm.Set("username", username)
	loginForm.Set("password", password)
	loginReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/api/v2/auth/login", strings.NewReader(loginForm.Encode()))
	if err != nil {
		t.Fatalf("build login request: %v", err)
	}
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.Header.Set("Referer", baseURL)
	loginResp, err := hc.Do(loginReq)
	if err != nil {
		t.Fatalf("login to qBittorrent: %v", err)
	}
	loginBody, _ := io.ReadAll(loginResp.Body)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK && loginResp.StatusCode != http.StatusNoContent {
		t.Fatalf("qBittorrent login failed: status=%d body=%q", loginResp.StatusCode, string(loginBody))
	}
	if trimmed := strings.TrimSpace(string(loginBody)); trimmed != "" && trimmed != "Ok." {
		t.Fatalf("qBittorrent login failed: status=%d body=%q", loginResp.StatusCode, string(loginBody))
	}

	prefsPayload, _ := json.Marshal(map[string]any{
		"save_path":         "/downloads",
		"temp_path_enabled": false,
		"autorun_enabled":   false,
	})
	prefsForm := url.Values{}
	prefsForm.Set("json", string(prefsPayload))
	prefsReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/api/v2/app/setPreferences", strings.NewReader(prefsForm.Encode()))
	if err != nil {
		t.Fatalf("build setPreferences request: %v", err)
	}
	prefsReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	prefsResp, err := hc.Do(prefsReq)
	if err != nil {
		t.Fatalf("setPreferences: %v", err)
	}
	_ = prefsResp.Body.Close()
	if prefsResp.StatusCode != http.StatusOK {
		t.Fatalf("setPreferences returned status %d", prefsResp.StatusCode)
	}

	catForm := url.Values{}
	catForm.Set("category", "movies")
	catForm.Set("savePath", "/downloads")
	catReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/api/v2/torrents/createCategory", strings.NewReader(catForm.Encode()))
	if err != nil {
		t.Fatalf("build createCategory request: %v", err)
	}
	catReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	catResp, err := hc.Do(catReq)
	if err != nil {
		t.Fatalf("createCategory: %v", err)
	}
	_ = catResp.Body.Close()
	if catResp.StatusCode != http.StatusOK && catResp.StatusCode != http.StatusConflict {
		t.Fatalf("createCategory returned status %s", strconv.Itoa(catResp.StatusCode))
	}
}
