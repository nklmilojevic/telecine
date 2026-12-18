package scheduler_test

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type mockDownloadClient struct {
	cfg domain.DownloadClientConfig
	// protocol is the one the client takes; torrent when unset.
	protocol domain.Protocol

	mu             sync.Mutex
	items          []download.DownloadItem
	added          []download.AddRequest
	removed        []string
	markedImported []string
	outputRoots    []string
	testCalls      int
	listCalls      int
	// markMovesOut makes MarkItemAsImported take the item out of the
	// listing, as a qBittorrent post-import category does.
	markMovesOut bool
	// removeErr fails the next RemoveItem, once.
	removeErr error
}

func (m *mockDownloadClient) Config() domain.DownloadClientConfig { return m.cfg }
func (m *mockDownloadClient) Protocol() domain.Protocol {
	if m.protocol != "" {
		return m.protocol
	}
	return domain.ProtocolTorrent
}
func (m *mockDownloadClient) Test(context.Context) (*download.ClientInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.testCalls++
	return &download.ClientInfo{
		Name:        m.cfg.Name,
		Version:     "mock",
		OutputRoots: append([]string(nil), m.outputRoots...),
	}, nil
}

func (m *mockDownloadClient) Add(_ context.Context, req download.AddRequest) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.added = append(m.added, req)
	id := strings.ToUpper(strings.TrimSpace(req.InfoHash))
	if id == "" {
		sum := sha1.Sum([]byte(req.Title))
		id = strings.ToUpper(hex.EncodeToString(sum[:]))
	}
	return id, nil
}

func (m *mockDownloadClient) GetItems(context.Context) ([]download.DownloadItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listCalls++
	out := make([]download.DownloadItem, len(m.items))
	copy(out, m.items)
	return out, nil
}

func (m *mockDownloadClient) RemoveItem(_ context.Context, downloadID string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.removeErr; err != nil {
		m.removeErr = nil
		return err
	}
	m.removed = append(m.removed, downloadID)
	filtered := m.items[:0]
	for _, it := range m.items {
		if !strings.EqualFold(it.DownloadID, downloadID) {
			filtered = append(filtered, it)
		}
	}
	m.items = filtered
	return nil
}

func (m *mockDownloadClient) MarkItemAsImported(_ context.Context, downloadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.markedImported = append(m.markedImported, downloadID)
	if m.markMovesOut {
		filtered := m.items[:0]
		for _, it := range m.items {
			if !strings.EqualFold(it.DownloadID, downloadID) {
				filtered = append(filtered, it)
			}
		}
		m.items = filtered
	}
	return nil
}

func (m *mockDownloadClient) setItems(items ...download.DownloadItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = append([]download.DownloadItem(nil), items...)
}

func (m *mockDownloadClient) snapshotAdded() []download.AddRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]download.AddRequest(nil), m.added...)
}

func (m *mockDownloadClient) snapshotListCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listCalls
}

func (m *mockDownloadClient) snapshotRemoved() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.removed...)
}

func (m *mockDownloadClient) snapshotMarked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.markedImported...)
}

type webhookRecorder struct {
	mu     sync.Mutex
	events []map[string]any
	server *httptest.Server
}

func newWebhookRecorder(t *testing.T) *webhookRecorder {
	t.Helper()
	rec := &webhookRecorder{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rec.mu.Lock()
		rec.events = append(rec.events, decoded)
		rec.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

func (r *webhookRecorder) snapshot() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]map[string]any(nil), r.events...)
}

func requireFFmpegAndFFprobe(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed on PATH")
	}
}

func generateSampleMKV(t *testing.T, outPath string, durationSec int) []byte {
	t.Helper()
	requireFFmpegAndFFprobe(t)

	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(outPath), err)
	}
	cmd := exec.CommandContext(
		context.Background(),
		"ffmpeg",
		"-y",
		"-f", "lavfi",
		"-i", fmt.Sprintf("color=c=black:s=320x240:r=1:d=%d", durationSec),
		"-f", "lavfi",
		"-i", fmt.Sprintf("anullsrc=r=44100:cl=stereo:d=%d", durationSec),
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-pix_fmt", "yuv420p",
		"-c:a", "aac",
		"-shortest",
		outPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate %q: %v\n%s", outPath, err, string(out))
	}

	old := time.Now().Add(-30 * time.Second)
	if err := os.Chtimes(outPath, old, old); err != nil {
		t.Fatalf("chtimes %q: %v", outPath, err)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated mkv: %v", err)
	}
	return data
}

func openTestStore(t *testing.T, baseDir string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(baseDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

func seedTestProfileAndMovie(t *testing.T, st *store.Store, rootDir string, title string, year int, tmdbID int, imdbID string) (domain.QualityProfile, sqlc.Movie) {
	t.Helper()
	ctx := context.Background()
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)

	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}

	items := []domain.QualityProfileItem{
		{Quality: &domain.QualityWEBDL1080p, Allowed: true},
		{Quality: &domain.QualityBluray1080p, Allowed: true},
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal profile items: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         int64(domain.QualityBluray1080p.ID),
		ItemsJson:      string(itemsJSON),
		LanguageID:     int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieDir := filepath.Join(rootDir, fmt.Sprintf("%s (%d)", title, year))
	if err := os.MkdirAll(movieDir, 0o750); err != nil {
		t.Fatalf("mkdir movieDir: %v", err)
	}
	relDate := time.Date(year, 6, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              int64(tmdbID),
		ImdbID:              imdbID,
		Title:               title,
		OriginalTitle:       title,
		SortTitle:           strings.ToLower(title),
		CleanTitle:          strings.ToLower(strings.ReplaceAll(title, " ", "")),
		Year:                int64(year),
		Runtime:             0,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                movieDir,
		RootFolderPath:      rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  int64(domain.LanguageEnglish.ID),
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		InCinemas:           sql.NullString{String: relDate, Valid: true},
		PhysicalRelease:     sql.NullString{String: relDate, Valid: true},
		DigitalRelease:      sql.NullString{String: relDate, Valid: true},
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	return domain.QualityProfile{
		ID:             qp.ID,
		Name:           qp.Name,
		UpgradeAllowed: true,
		Cutoff:         int(qp.Cutoff),
		Items:          items,
		Language:       domain.LanguageEnglish,
	}, movieRow
}

func seedTorznabIndexer(t *testing.T, st *store.Store, name, baseURL string, priority int) int64 {
	t.Helper()
	settingsBytes, err := json.Marshal(domain.TorznabSettings{
		BaseURL:        baseURL,
		APIPath:        "/api",
		APIKey:         "test-torznab-key",
		Categories:     []int{2000},
		MinimumSeeders: 1,
	})
	if err != nil {
		t.Fatalf("marshal torznab settings: %v", err)
	}
	row, err := st.WriteQueries().CreateIndexer(context.Background(), sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    name,
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                int64(priority),
		SettingsJson:            string(settingsBytes),
		TagsJson:                "[]",
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}
	return row.ID
}

func seedWebhookNotification(t *testing.T, st *store.Store, webhookURL string) {
	t.Helper()
	triggers, err := json.Marshal(domain.NotificationTriggers{
		OnGrab:     true,
		OnDownload: true,
		OnUpgrade:  true,
		OnRename:   true,
	})
	if err != nil {
		t.Fatalf("marshal triggers: %v", err)
	}
	settings, err := json.Marshal(domain.WebhookSettings{
		URL:    webhookURL,
		Method: http.MethodPost,
	})
	if err != nil {
		t.Fatalf("marshal webhook settings: %v", err)
	}
	if _, err := st.WriteQueries().CreateNotification(context.Background(), sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindWebhook),
		Name:         "Test Webhook",
		Enabled:      1,
		TriggersJson: string(triggers),
		SettingsJson: string(settings),
		TagsJson:     "[]",
	}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}
}

func buildTorznabFeedXML(items ...string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>Mock Torznab</title>
    %s
  </channel>
</rss>`, strings.Join(items, "\n"))
}

func torznabItemXML(title, guid, downloadURL string, size int64, infoHash string, tmdbID int, seeders int) string {
	return fmt.Sprintf(`<item>
      <title>%s</title>
      <guid isPermaLink="false">%s</guid>
      <link>%s</link>
      <pubDate>Wed, 09 Dec 2026 18:00:00 +0000</pubDate>
      <enclosure url="%s" length="%d" type="application/x-bittorrent" />
      <torznab:attr name="size" value="%d" />
      <torznab:attr name="seeders" value="%d" />
      <torznab:attr name="peers" value="%d" />
      <torznab:attr name="infohash" value="%s" />
      <torznab:attr name="tmdbid" value="%d" />
    </item>`, title, guid, downloadURL, downloadURL, size, size, seeders, seeders+5, infoHash, tmdbID)
}

func TestRSSSyncGrabPollHardlinkImportWebhookLoop(t *testing.T) {
	base := t.TempDir()
	rootDir := filepath.Join(base, "movies")
	dlRemoteDir := "/remote-downloads"
	dlLocalDir := filepath.Join(base, "downloads")
	if err := os.MkdirAll(rootDir, 0o750); err != nil {
		t.Fatalf("mkdir rootDir: %v", err)
	}

	releaseName := "Arrival.2016.1080p.BluRay.x264-SPARKS"
	srcVideoPath := filepath.Join(dlLocalDir, releaseName, releaseName+".mkv")
	videoBytes := generateSampleMKV(t, srcVideoPath, 130)

	torrentBytes, err := indexer.BuildTorrent(releaseName+".mkv", videoBytes, "http://127.0.0.1:9999/announce")
	if err != nil {
		t.Fatalf("BuildTorrent: %v", err)
	}
	torrentMeta, err := indexer.ParseTorrent(torrentBytes)
	if err != nil {
		t.Fatalf("ParseTorrent: %v", err)
	}

	st := openTestStore(t, base)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")
	ctx := context.Background()

	// Add an alternate title so we also verify alt-title matching when IDs are absent.
	if _, err := st.WriteQueries().AddMovieAltTitle(ctx, sqlc.AddMovieAltTitleParams{
		MovieID:    movieRow.ID,
		SourceType: string(domain.AltTitleSourceTMDB),
		Title:      "Story of Your Life",
		CleanTitle: "storyofyourlife",
	}); err != nil {
		t.Fatalf("AddMovieAltTitle: %v", err)
	}

	// Set size bounds wide enough to cover the tiny 130s generated mkv.
	if _, err := st.WriteQueries().UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
		QualityID: int64(domain.QualityBluray1080p.ID),
		Title:     domain.QualityBluray1080p.Name,
		Weight:    1,
		MinSize:   0,
	}); err != nil {
		t.Fatalf("UpsertQualityDefinition: %v", err)
	}

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			dlURL := torznabSrv.URL + "/download/arrival.torrent"
			// Match using alt title ("Story.of.Your.Life.2016...") and tmdbid=0 to exercise alt-title matching too!
			item := torznabItemXML(
				"Story.of.Your.Life.2016.1080p.BluRay.x264-SPARKS",
				"guid-arrival-1",
				dlURL,
				1500*1024*1024,
				torrentMeta.InfoHash,
				0,
				25,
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

	seedTorznabIndexer(t, st, "MockTorznab", torznabSrv.URL, 10)
	webhookRec := newWebhookRecorder(t)
	seedWebhookNotification(t, st, webhookRec.server.URL)

	if _, err := st.WriteQueries().CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
		Host:       "qbit-host",
		RemotePath: dlRemoteDir,
		LocalPath:  dlLocalDir,
	}); err != nil {
		t.Fatalf("CreateRemotePathMapping: %v", err)
	}

	qbitSettingsBytes, _ := json.Marshal(domain.QBittorrentSettings{
		Host:     "qbit-host",
		Port:     8080,
		Category: "movies",
	})
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindQBittorrent),
		Name:                     "MockQBit",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 1,
		RemoveFailedDownloads:    1,
		SettingsJson:             string(qbitSettingsBytes),
		TagsJson:                 "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	mockClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                       dlRow.ID,
			Kind:                     domain.DownloadClientKindQBittorrent,
			Name:                     dlRow.Name,
			Enabled:                  true,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
			Settings:                 domain.QBittorrentSettings{Host: "qbit-host", Port: 8080, Category: "movies"},
		},
	}

	bus := scheduler.NewEventBus()
	defer bus.Close()
	eventsCh, unsub := bus.Subscribe(32)
	defer unsub()

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:    st,
		EventBus: bus,
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			return mockClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	rssRes, err := svc.RssSync(ctx)
	if err != nil {
		t.Fatalf("RssSync: %v", err)
	}
	if rssRes.Grabbed != 1 {
		t.Fatalf("RssSync grabbed = %d, want 1", rssRes.Grabbed)
	}

	added := mockClient.snapshotAdded()
	if len(added) != 1 || len(added[0].Data) == 0 {
		t.Fatalf("expected 1 torrent payload added, got %+v", added)
	}

	// Simulate download completion in remote client path. The torrent's
	// added time is its generation: without one it would never be removed.
	addedAt := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	mockClient.setItems(download.DownloadItem{
		AddedAt:      &addedAt,
		DownloadID:   strings.ToUpper(torrentMeta.InfoHash),
		Title:        "Story.of.Your.Life.2016.1080p.BluRay.x264-SPARKS",
		Protocol:     domain.ProtocolTorrent,
		TotalSize:    int64(len(videoBytes)),
		OutputPath:   dlRemoteDir + "/" + releaseName,
		Status:       download.ItemStatusCompleted,
		CanBeRemoved: true,
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 1 {
		t.Fatalf("RefreshMonitoredDownloads = %+v (want Imported=1), tracked=%+v", pollRes, svc.TrackedDownloads())
	}

	// Verify hardlink shares exact inode with source video file.
	files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected 1 movie_file row, got %d, err=%v", len(files), err)
	}
	srcInfo, err := os.Stat(srcVideoPath)
	if err != nil {
		t.Fatalf("stat source video: %v", err)
	}
	dstInfo, err := os.Stat(files[0].Path)
	if err != nil {
		t.Fatalf("stat imported movie file %q: %v", files[0].Path, err)
	}
	if !os.SameFile(srcInfo, dstInfo) {
		t.Fatalf("expected hardlink inode match between %q and %q", srcVideoPath, files[0].Path)
	}

	// Verify ffprobe MediaInfo persisted.
	if !files[0].MediaInfoJson.Valid {
		t.Fatal("expected media_info_json to be populated")
	}
	var mi domain.MediaInfo
	if err := json.Unmarshal([]byte(files[0].MediaInfoJson.String), &mi); err != nil {
		t.Fatalf("unmarshal media_info_json: %v", err)
	}
	if mi.Width != 320 || mi.Height != 240 || mi.VideoFormat == "" {
		t.Fatalf("unexpected ffprobe MediaInfo: %+v", mi)
	}

	// Verify history has grabbed and imported events.
	histRows, err := st.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: movieRow.ID, Valid: true})
	if err != nil {
		t.Fatalf("ListHistoryByMovie: %v", err)
	}
	var eventTypes []string
	for _, h := range histRows {
		eventTypes = append(eventTypes, h.EventType)
	}
	if !slices.Contains(eventTypes, string(domain.HistoryEventGrabbed)) || !slices.Contains(eventTypes, string(domain.HistoryEventImported)) {
		t.Fatalf("expected grabbed and imported history events, got %v", eventTypes)
	}

	// Verify RemoveItem called once; a removed item is not marked imported.
	if len(mockClient.snapshotMarked()) != 0 || len(mockClient.snapshotRemoved()) != 1 {
		t.Fatalf("expected RemoveItem called once and no MarkItemAsImported, marked=%v removed=%v", mockClient.snapshotMarked(), mockClient.snapshotRemoved())
	}

	// Verify webhooks delivered for Grab and Download.
	webhooks := webhookRec.snapshot()
	var webhookTypes []string
	for _, ev := range webhooks {
		if et, ok := ev["eventType"].(string); ok {
			webhookTypes = append(webhookTypes, et)
		}
	}
	if !slices.Contains(webhookTypes, "Grab") || !slices.Contains(webhookTypes, "Download") {
		t.Fatalf("expected Grab and Download webhooks, got %v", webhookTypes)
	}

	// Verify EventBus emitted queue and movieFile events.
	var busTypes []scheduler.EventType
	drain := true
	for drain {
		select {
		case ev := <-eventsCh:
			busTypes = append(busTypes, ev.Type)
		default:
			drain = false
		}
	}
	if !slices.Contains(busTypes, scheduler.EventQueue) || !slices.Contains(busTypes, scheduler.EventMovieFile) {
		t.Fatalf("expected queue and movieFile events on EventBus, got %v", busTypes)
	}
}

func TestFailedDownloadBlocklistsAndRetriesSecondRelease(t *testing.T) {
	base := t.TempDir()
	rootDir := filepath.Join(base, "movies")
	st := openTestStore(t, base)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Dune", 2021, 438631, "tt1160419")
	ctx := context.Background()

	if _, err := st.WriteQueries().UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
		QualityID: int64(domain.QualityBluray1080p.ID),
		Title:     domain.QualityBluray1080p.Name,
		Weight:    1,
		MinSize:   0,
	}); err != nil {
		t.Fatalf("UpsertQualityDefinition: %v", err)
	}
	if _, err := st.WriteQueries().UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
		QualityID: int64(domain.QualityWEBDL1080p.ID),
		Title:     domain.QualityWEBDL1080p.Name,
		Weight:    1,
		MinSize:   0,
	}); err != nil {
		t.Fatalf("UpsertQualityDefinition: %v", err)
	}

	torrentBad, err := indexer.BuildTorrent("Dune.2021.1080p.BluRay.x264-BAD.mkv", []byte("bad-release-content"), "http://tracker/ann")
	if err != nil {
		t.Fatalf("BuildTorrent bad: %v", err)
	}
	metaBad, err := indexer.ParseTorrent(torrentBad)
	if err != nil {
		t.Fatalf("ParseTorrent bad: %v", err)
	}

	torrentGood, err := indexer.BuildTorrent("Dune.2021.1080p.WEB-DL.x264-GOOD.mkv", []byte("good-release-content"), "http://tracker/ann")
	if err != nil {
		t.Fatalf("BuildTorrent good: %v", err)
	}
	metaGood, err := indexer.ParseTorrent(torrentGood)
	if err != nil {
		t.Fatalf("ParseTorrent good: %v", err)
	}

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			item1 := torznabItemXML("Dune.2021.1080p.BluRay.x264-BAD", "guid-bad", torznabSrv.URL+"/dl/bad.torrent", 2000*1024*1024, metaBad.InfoHash, 438631, 40)
			item2 := torznabItemXML("Dune.2021.1080p.WEB-DL.x264-GOOD", "guid-good", torznabSrv.URL+"/dl/good.torrent", 1800*1024*1024, metaGood.InfoHash, 438631, 30)
			_, _ = io.WriteString(w, buildTorznabFeedXML(item1, item2))
		case "/dl/bad.torrent":
			_, _ = w.Write(torrentBad)
		case "/dl/good.torrent":
			_, _ = w.Write(torrentGood)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	seedTorznabIndexer(t, st, "SearchTorznab", torznabSrv.URL, 10)
	qbitSettings, _ := json.Marshal(domain.QBittorrentSettings{Host: "localhost", Port: 8080})
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                  string(domain.DownloadClientKindQBittorrent),
		Name:                  "MockQBit",
		Enabled:               1,
		Priority:              1,
		RemoveFailedDownloads: 1,
		SettingsJson:          string(qbitSettings),
		TagsJson:              "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	mockClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                    dlRow.ID,
			Kind:                  domain.DownloadClientKindQBittorrent,
			Name:                  dlRow.Name,
			Enabled:               true,
			Priority:              1,
			RemoveFailedDownloads: true,
			Settings:              domain.QBittorrentSettings{Host: "localhost", Port: 8080},
		},
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			return mockClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Step 1: initial search grabs higher-ranked BluRay BAD release.
	grabbed, err := svc.SearchMovies(ctx, []int64{movieRow.ID}, true)
	if err != nil || grabbed != 1 {
		t.Fatalf("initial SearchMovies grabbed=%d err=%v, want 1", grabbed, err)
	}
	if len(mockClient.snapshotAdded()) != 1 || !strings.EqualFold(mockClient.snapshotAdded()[0].InfoHash, metaBad.InfoHash) {
		t.Fatalf("expected BAD release grabbed first, got %+v", mockClient.snapshotAdded())
	}

	// Step 2: report BAD release as failed in download client. Its added
	// time names the torrent, so its cleanup is of a known generation.
	badAdded := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	mockClient.setItems(download.DownloadItem{
		AddedAt:    &badAdded,
		DownloadID: strings.ToUpper(metaBad.InfoHash),
		Title:      "Dune.2021.1080p.BluRay.x264-BAD",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusFailed,
		Message:    "Corrupted archive",
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Failed != 1 || pollRes.Retried != 1 {
		t.Fatalf("expected Failed=1 and Retried=1, got %+v", pollRes)
	}

	// Assert BAD release is blocklisted, removed from client, failed in history, and GOOD release was grabbed.
	bl, err := st.ReadQueries().ListBlocklistByMovie(ctx, movieRow.ID)
	if err != nil || len(bl) != 1 {
		t.Fatalf("expected 1 blocklist item, got %d err=%v", len(bl), err)
	}
	if !strings.EqualFold(bl[0].TorrentInfohash, metaBad.InfoHash) {
		t.Fatalf("blocklist hash = %q, want %q", bl[0].TorrentInfohash, metaBad.InfoHash)
	}

	removed := mockClient.snapshotRemoved()
	if len(removed) != 1 || !strings.EqualFold(removed[0], metaBad.InfoHash) {
		t.Fatalf("expected BAD release removed from client, got %v", removed)
	}

	added := mockClient.snapshotAdded()
	if len(added) != 2 || !strings.EqualFold(added[1].InfoHash, metaGood.InfoHash) {
		t.Fatalf("expected second grab to be GOOD release (%s), got %+v", metaGood.InfoHash, added)
	}

	hist, err := st.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: movieRow.ID, Valid: true})
	if err != nil {
		t.Fatalf("ListHistoryByMovie: %v", err)
	}
	var eventTypes []string
	for _, h := range hist {
		eventTypes = append(eventTypes, h.EventType)
	}
	if !slices.Contains(eventTypes, string(domain.HistoryEventFailed)) {
		t.Fatalf("expected failed history event, got %v", eventTypes)
	}
}

func TestCommandRunnerDeduplicationAbortRenameHousekeepingAndScheduler(t *testing.T) {
	base := t.TempDir()
	rootDir := filepath.Join(base, "movies")
	st := openTestStore(t, base)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Inception", 2010, 27205, "tt1375666")
	ctx := context.Background()

	// Seed a movie file on disk for RenameFiles test.
	oldPath := filepath.Join(movieRow.Path, "inception-old-name.mkv")
	if err := os.WriteFile(oldPath, []byte("video-bytes"), 0o644); err != nil {
		t.Fatalf("write old movie file: %v", err)
	}
	qualJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p, Revision: domain.Revision{Version: 1}})
	langJSON, _ := json.Marshal([]domain.Language{domain.LanguageEnglish})
	mfRow, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  "inception-old-name.mkv",
		Path:          oldPath,
		Size:          11,
		DateAdded:     time.Now().UTC().Format(time.RFC3339Nano),
		SceneName:     "Inception.2010.1080p.BluRay-SPARKS",
		ReleaseGroup:  "SPARKS",
		QualityJson:   string(qualJSON),
		LanguagesJson: string(langJSON),
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Seed expired metadata cache + temp file + old completed command for Housekeeping.
	now := time.Now().UTC()
	if _, err := st.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    "expired-key",
		PayloadJson: "{}",
		FetchedAt:   now.Add(-48 * time.Hour).Format(time.RFC3339),
		ExpiresAt:   now.Add(-1 * time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("UpsertMetadataCache expired: %v", err)
	}
	if _, err := st.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    "fresh-key",
		PayloadJson: "{}",
		FetchedAt:   now.Format(time.RFC3339),
		ExpiresAt:   now.Add(24 * time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("UpsertMetadataCache fresh: %v", err)
	}
	oldEnded := now.Add(-10 * 24 * time.Hour).Format(time.RFC3339Nano)
	oldCmdRow, err := st.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
		Name:             scheduler.CommandHousekeeping,
		BodyJson:         "{}",
		Status:           string(domain.CommandStatusCompleted),
		TriggerSource:    string(domain.CommandTriggerManual),
		DeduplicationKey: "old-hk",
		QueuedAt:         oldEnded,
		EndedAt:          sql.NullString{String: oldEnded, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateCommand old: %v", err)
	}
	staleTmp := filepath.Join(movieRow.Path, "leftover"+fsjournal.TempFileSuffix)
	if err := os.WriteFile(staleTmp, []byte("tmp"), 0o644); err != nil {
		t.Fatalf("write stale tmp: %v", err)
	}

	// Configure StandardMovieFormat so RenameFiles renames cleanly.
	namingBytes, _ := json.Marshal(organizer.NamingConfig{
		RenameMovies:             true,
		ReplaceIllegalCharacters: true,
		ColonReplacementFormat:   organizer.ColonReplacementSmart,
		MovieFolderFormat:        "{Movie Title} ({Release Year})",
		StandardMovieFormat:      "{Movie Title} ({Release Year}) - {Quality Title}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "naming",
		ValueJson: string(namingBytes),
		UpdatedAt: now.Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("UpsertSetting naming: %v", err)
	}

	bus := scheduler.NewEventBus()
	defer bus.Close()

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:            st,
		EventBus:         bus,
		CommandRetention: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	runner := scheduler.NewCommandRunner(st, bus, scheduler.WithWorkerCount(2))
	runner.RegisterServiceHandlers(svc)

	// Register a blocking test command to test concurrent deduplication and AbortCommand.
	startedCh := make(chan struct{})
	var closeOnce sync.Once
	runner.RegisterHandler("SlowOp", func(cmdCtx context.Context, _ domain.Command) (string, error) {
		closeOnce.Do(func() { close(startedCh) })
		<-cmdCtx.Done()
		return "", cmdCtx.Err()
	})

	// Test queued deduplication BEFORE Start(): two concurrent Enqueues with same IDs (different order) -> same command ID!
	c1, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandMoviesSearch,
		Body: scheduler.MoviesSearchBody{MovieIDs: []int64{2, 1}},
	})
	if err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	c2, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandMoviesSearch,
		Body: scheduler.MoviesSearchBody{MovieIDs: []int64{1, 2}},
	})
	if err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if c1.ID != c2.ID {
		t.Fatalf("expected deduplicated command IDs %d == %d", c1.ID, c2.ID)
	}
	// Abort queued command before Start.
	abortedQueued, err := runner.AbortCommand(ctx, c1.ID)
	if err != nil {
		t.Fatalf("AbortCommand queued: %v", err)
	}
	if abortedQueued.Status != domain.CommandStatusAborted {
		t.Fatalf("expected queued command status aborted, got %s", abortedQueued.Status)
	}

	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	// Enqueue SlowOp and abort while running.
	slowCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{Name: "SlowOp"})
	if err != nil {
		t.Fatalf("Enqueue SlowOp: %v", err)
	}
	slowDup, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{Name: "SlowOp"})
	if err != nil || slowDup.ID != slowCmd.ID {
		t.Fatalf("expected SlowOp dedup, got %d vs %d (err=%v)", slowCmd.ID, slowDup.ID, err)
	}
	<-startedCh
	abortedRunning, err := runner.AbortCommand(ctx, slowCmd.ID)
	if err != nil {
		t.Fatalf("AbortCommand running: %v", err)
	}
	if abortedRunning.Status != domain.CommandStatusAborted {
		t.Fatalf("expected running command status aborted, got %s", abortedRunning.Status)
	}

	// Enqueue RenameFiles and wait for completion.
	renameCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandRenameFiles,
		Body: scheduler.RenameFilesBody{MovieID: movieRow.ID, Files: []int64{mfRow.ID}},
	})
	if err != nil {
		t.Fatalf("Enqueue RenameFiles: %v", err)
	}
	renameFinal := waitCommandTerminal(t, runner, renameCmd.ID)
	if renameFinal.Status != domain.CommandStatusCompleted {
		t.Fatalf("RenameFiles status=%s exception=%s", renameFinal.Status, renameFinal.Exception)
	}

	expectedRenamed := filepath.Join(movieRow.Path, "Inception (2010) - Bluray-1080p.mkv")
	if _, err := os.Stat(expectedRenamed); err != nil {
		t.Fatalf("expected renamed file at %q: %v", expectedRenamed, err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("expected old path %q to be moved away, err=%v", oldPath, err)
	}

	// Enqueue Housekeeping and wait for completion.
	hkCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{Name: scheduler.CommandHousekeeping})
	if err != nil {
		t.Fatalf("Enqueue Housekeeping: %v", err)
	}
	hkFinal := waitCommandTerminal(t, runner, hkCmd.ID)
	if hkFinal.Status != domain.CommandStatusCompleted {
		t.Fatalf("Housekeeping status=%s exception=%s", hkFinal.Status, hkFinal.Exception)
	}

	// A temp file may belong to an import in flight; only startup recovery,
	// when none can be, removes it.
	if _, err := os.Stat(staleTmp); err != nil {
		t.Fatalf("housekeeping touched temp file %q: %v", staleTmp, err)
	}
	if _, err := st.ReadQueries().GetMetadataCache(ctx, "expired-key"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected expired-key deleted, err=%v", err)
	}
	if _, err := st.ReadQueries().GetMetadataCache(ctx, "fresh-key"); err != nil {
		t.Fatalf("expected fresh-key preserved, err=%v", err)
	}
	if _, err := runner.GetCommand(ctx, oldCmdRow.ID); !errors.Is(err, scheduler.ErrCommandNotFound) {
		t.Fatalf("expected old command pruned, err=%v", err)
	}

	// Periodic Scheduler start/stop & ListTasks under -race.
	var rssCalls atomic.Int32
	runner.RegisterHandler(scheduler.CommandRssSync, func(context.Context, domain.Command) (string, error) {
		rssCalls.Add(1)
		return "ok", nil
	})
	sched := scheduler.NewScheduler(runner, scheduler.ScheduleConfig{
		RssSync:                   20 * time.Millisecond,
		RefreshMonitoredDownloads: 200 * time.Millisecond,
		RefreshMovie:              time.Hour,
		RefreshSeries:             time.Hour,
		Housekeeping:              time.Hour,
	})
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("sched.Start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for rssCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	tasks := sched.ListTasks()
	sched.Stop()
	if rssCalls.Load() == 0 {
		t.Fatal("expected periodic RssSync task to execute at least once")
	}
	if len(tasks) != 6 {
		t.Fatalf("ListTasks count = %d, want 6", len(tasks))
	}
}

func TestIndexerBackoffSkipsFailingIndexer(t *testing.T) {
	base := t.TempDir()
	st := openTestStore(t, base)

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	seedTorznabIndexer(t, st, "FlakyIndexer", srv.URL, 1)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:   st,
		Backoff: indexer.NewBackoffTracker(indexer.WithInitialBackoff(time.Minute)),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	ctx := context.Background()
	if _, err := svc.RssSync(ctx); err == nil {
		t.Fatal("expected error on first RssSync when only indexer returns 429")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", calls.Load())
	}

	// Second RssSync must skip the backed-off indexer without making an HTTP call.
	res, err := svc.RssSync(ctx)
	if err != nil {
		t.Fatalf("second RssSync unexpected error: %v", err)
	}
	if res.IndexersQueried != 0 || calls.Load() != 1 {
		t.Fatalf("expected backed-off indexer skipped, IndexersQueried=%d calls=%d", res.IndexersQueried, calls.Load())
	}
}

func waitCommandTerminal(t *testing.T, runner *scheduler.CommandRunner, id int64) domain.Command {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cmd, err := runner.GetCommand(context.Background(), id)
		if err != nil {
			t.Fatalf("GetCommand(%d): %v", id, err)
		}
		if cmd.Status.IsTerminal() {
			return cmd
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for command %d to complete", id)
	return domain.Command{}
}

func TestTrackedProgressPropagationAndDebouncedRefresh(t *testing.T) {
	base := t.TempDir()
	st := openTestStore(t, base)
	ctx := context.Background()
	_, movieRow := seedTestProfileAndMovie(t, st, filepath.Join(base, "movies"), "Progress Film", 2024, 998877, "tt998877")

	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"localhost","port":8080,"category":"movies"}`,
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	var pollCalls atomic.Int32
	var mu sync.Mutex
	currentNow := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     "qBit",
			Enabled:  true,
			Settings: domain.QBittorrentSettings{Category: "movies"},
		},
	}

	bus := scheduler.NewEventBus()
	evCh, unsub := bus.Subscribe(32)
	defer unsub()

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:    st,
		EventBus: bus,
		Clock: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return currentNow
		},
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			pollCalls.Add(1)
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Idle queue: RefreshActiveDownloadsIfStale must make zero client calls.
	svc.RefreshActiveDownloadsIfStale(ctx, 3*time.Second)
	if pollCalls.Load() != 0 {
		t.Fatalf("expected 0 poll calls when idle, got %d", pollCalls.Load())
	}

	// GrabRelease sets initial SizeLeft == Size (0% progress).
	const totalBytes int64 = 14_000_000_000
	td, err := svc.GrabRelease(ctx, domain.Movie{ID: movieRow.ID, Title: movieRow.Title, Year: int(movieRow.Year)}, domain.ReleaseInfo{
		Title:       "Progress.Film.2024.1080p.WEB-DL",
		Size:        totalBytes,
		DownloadURL: "https://indexer.example/torrent/1",
		Protocol:    domain.ProtocolTorrent,
		Indexer:     "NZBGeek",
	})
	if err != nil {
		t.Fatalf("GrabRelease: %v", err)
	}
	if td.Size != totalBytes || td.SizeLeft != totalBytes {
		t.Fatalf("GrabRelease Size=%d SizeLeft=%d, want both %d", td.Size, td.SizeLeft, totalBytes)
	}

	// Drain initial grab queue event and reset factory call counter before live refresh checks.
	for len(evCh) > 0 {
		<-evCh
	}
	pollCalls.Store(0)

	// Client reports active downloading progress + ETA.
	eta1 := 12*time.Minute + 34*time.Second
	dlClient.setItems(download.DownloadItem{
		DownloadID:    td.ID,
		Title:         td.Title,
		Protocol:      domain.ProtocolTorrent,
		TotalSize:     totalBytes,
		RemainingSize: 8_200_000_000,
		RemainingTime: &eta1,
		Status:        download.ItemStatusDownloading,
	})

	// First live refresh runs immediately.
	svc.RefreshActiveDownloadsIfStale(ctx, 3*time.Second)
	if pollCalls.Load() != 1 {
		t.Fatalf("expected 1 poll call, got %d", pollCalls.Load())
	}
	snap := svc.TrackedDownloads()
	if len(snap) != 1 || snap[0].SizeLeft != 8_200_000_000 || snap[0].TimeLeft == nil || *snap[0].TimeLeft != eta1 {
		t.Fatalf("after 1st poll tracked = %+v", snap)
	}

	// Second call within minInterval is debounced (0 additional client RPCs).
	mu.Lock()
	currentNow = currentNow.Add(1 * time.Second)
	mu.Unlock()
	svc.RefreshActiveDownloadsIfStale(ctx, 3*time.Second)
	if pollCalls.Load() != 1 {
		t.Fatalf("expected debounced pollCalls=1, got %d", pollCalls.Load())
	}

	// Advance past minInterval and update RemainingSize -> polls again and emits EventQueue SSE!
	eta2 := 5 * time.Minute
	dlClient.setItems(download.DownloadItem{
		DownloadID:    td.ID,
		Title:         td.Title,
		Protocol:      domain.ProtocolTorrent,
		TotalSize:     totalBytes,
		RemainingSize: 4_100_000_000,
		RemainingTime: &eta2,
		Status:        download.ItemStatusDownloading,
	})
	mu.Lock()
	currentNow = currentNow.Add(4 * time.Second)
	mu.Unlock()
	svc.RefreshActiveDownloadsIfStale(ctx, 3*time.Second)
	if pollCalls.Load() != 2 {
		t.Fatalf("expected 2nd poll after minInterval, got %d", pollCalls.Load())
	}
	snap = svc.TrackedDownloads()
	if len(snap) != 1 || snap[0].SizeLeft != 4_100_000_000 || snap[0].TimeLeft == nil || *snap[0].TimeLeft != eta2 {
		t.Fatalf("after 2nd poll tracked = %+v", snap)
	}

	var sawQueueSync bool
	for len(evCh) > 0 {
		ev := <-evCh
		if ev.Type == scheduler.EventQueue && ev.Action == scheduler.EventActionSync {
			sawQueueSync = true
		}
	}
	if !sawQueueSync {
		t.Fatalf("expected EventQueue sync SSE on progress change while downloading")
	}
}

type stubSchedulerProber struct{}

func (*stubSchedulerProber) Probe(_ context.Context, path string) (*domain.MediaInfo, error) {
	runtimeSec := 6300
	base := strings.ToLower(filepath.Base(path))
	parent := strings.ToLower(filepath.Base(filepath.Dir(path)))
	if strings.Contains(base, "sample") || parent == "sample" {
		runtimeSec = 30
	}
	return &domain.MediaInfo{
		VideoFormat:    "x265",
		Resolution:     "3840x2160",
		RuntimeSeconds: runtimeSec,
	}, nil
}

var _ mediainfo.Prober = (*stubSchedulerProber)(nil)

func TestPollDownloadClientsAutoDiscoversClientOutputRoots(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "usenet", "complete")
	outsideDir := filepath.Join(tmp, "outside")
	for _, d := range []string{rootDir, dlDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	prof, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Heist Movie", 2026, 777001, "tt777001")

	escapeMovieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              777002,
		ImdbID:              "tt777002",
		Title:               "Escape Movie",
		OriginalTitle:       "Escape Movie",
		SortTitle:           "escape movie",
		CleanTitle:          "escapemovie",
		Year:                2026,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		Path:                filepath.Join(rootDir, "Escape Movie (2026)"),
		RootFolderPath:      rootDir,
		QualityProfileID:    prof.ID,
		OriginalLanguageID:  1,
		GenresJson:          `[]`,
		RatingsJson:         `{}`,
		ImagesJson:          `[]`,
		AddedAt:             time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("create escape movie: %v", err)
	}

	dcRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindSABnzbd),
		Name:                     "sabnzbd",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 0,
		RemoveFailedDownloads:    0,
		SettingsJson:             `{"host":"sabnzbd","port":8080,"apiKey":"k"}`,
		TagsJson:                 `[]`,
	})
	if err != nil {
		t.Fatalf("create download client: %v", err)
	}

	// Write a completed video file inside the client's OutputRoot and one outside it.
	goodReleaseDir := filepath.Join(dlDir, "movies", "Heist.Movie.2026.2160p.WEB-DL-GRP")
	if err := os.MkdirAll(goodReleaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goodVideo := filepath.Join(goodReleaseDir, "Heist.Movie.2026.2160p.WEB-DL-GRP.mkv")
	if err := os.WriteFile(goodVideo, []byte("fake-mkv-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	_ = os.Chtimes(goodVideo, oldTime, oldTime)

	badReleaseDir := filepath.Join(outsideDir, "Escape.Movie.2026.1080p.WEB-DL-GRP")
	if err := os.MkdirAll(badReleaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badVideo := filepath.Join(badReleaseDir, "Escape.Movie.2026.1080p.WEB-DL-GRP.mkv")
	if err := os.WriteFile(badVideo, []byte("fake-mkv-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(badVideo, oldTime, oldTime)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dcRow.ID,
			Name:     "sabnzbd",
			Kind:     domain.DownloadClientKindSABnzbd,
			Enabled:  true,
			Priority: 1,
		},
		outputRoots: []string{dlDir},
	}

	// Intentionally leave AllowedDownloadDirs empty AND configure zero RemotePathMappings.
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:        st,
		Prober:       &stubSchedulerProber{},
		ReadinessAge: time.Second,
		Clock:        func() time.Time { return now },
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			dlClient.cfg = cfg
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	dlClient.setItems(
		download.DownloadItem{
			DownloadID: "NZO_GOOD_1",
			Title:      "Heist.Movie.2026.2160p.WEB-DL-GRP",
			Protocol:   domain.ProtocolUsenet,
			OutputPath: goodReleaseDir,
			TotalSize:  16,
			Status:     download.ItemStatusCompleted,
		},
		download.DownloadItem{
			DownloadID: "NZO_BAD_2",
			Title:      "Escape.Movie.2026.1080p.WEB-DL-GRP",
			Protocol:   domain.ProtocolUsenet,
			OutputPath: badReleaseDir,
			TotalSize:  16,
			Status:     download.ItemStatusCompleted,
		},
	)

	res, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if res.Imported != 1 {
		t.Fatalf("Imported = %d, want 1 (result=%+v)", res.Imported, res)
	}
	if res.Blocked != 1 {
		t.Fatalf("Blocked = %d, want 1 for outside-OutputRoots item (result=%+v)", res.Blocked, res)
	}

	// Verify good movie imported and escape movie remained unimported/blocked.
	if _, err := st.ReadQueries().GetMovieFileByMovieID(ctx, movieRow.ID); err != nil {
		t.Fatalf("expected movie file imported for Heist Movie: %v", err)
	}
	if _, err := st.ReadQueries().GetMovieFileByMovieID(ctx, escapeMovieRow.ID); err == nil {
		t.Fatalf("expected Escape Movie outside OutputRoots NOT to be imported")
	}

	// Verify OutputRoots discovery was cached (only 1 Test() call across 2 polls).
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("2nd RefreshMonitoredDownloads: %v", err)
	}
	dlClient.mu.Lock()
	calls := dlClient.testCalls
	dlClient.mu.Unlock()
	if calls != 1 {
		t.Fatalf("client.Test() calls = %d, want 1 (cached across polls)", calls)
	}
}

// Service.Stop cancels (context.Canceled, not timeout) and waits for detached post-import callbacks.
func TestServiceStopCancelsAndWaitsForPostImportCallbacks(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srcFile := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-STOP.mkv")
	seedFakeVideoFile(t, srcFile, "movie-stop-bytes", now.Add(-2*time.Minute))

	started := make(chan struct{})
	cbErrCh := make(chan error, 1)
	var finished atomic.Bool

	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store:               st,
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{rootDir},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		},
		scheduler.WithOnMovieImported(func(cbCtx context.Context, _ int64) {
			close(started)
			<-cbCtx.Done()
			cbErrCh <- cbCtx.Err()
			time.Sleep(20 * time.Millisecond)
			finished.Store(true)
		}),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if _, err := svc.DownloadedMoviesScan(ctx, srcFile, 0); err != nil {
		t.Fatalf("DownloadedMoviesScan: %v", err)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for post-import callback to start")
	}

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		svc.Stop()
	}()
	select {
	case <-stopDone:
	case <-time.After(1 * time.Second):
		t.Fatalf("svc.Stop() did not cancel and finish callback within 1s")
	}

	select {
	case cbErr := <-cbErrCh:
		if !errors.Is(cbErr, context.Canceled) {
			t.Fatalf("callback ctx.Err() = %v, want context.Canceled (not timeout)", cbErr)
		}
	default:
		t.Fatalf("expected callback to observe cancellation error")
	}
	if !finished.Load() {
		t.Fatalf("expected Stop() to wait for callback completion")
	}
}
