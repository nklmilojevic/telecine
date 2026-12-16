package scheduler_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type mockCategoryDownloadClient struct {
	cfg           domain.DownloadClientConfig
	movieCategory string
	tvCategory    string

	mu             sync.Mutex
	items          []download.DownloadItem
	added          []download.AddRequest
	removed        []string
	markedImported []string
	listCatCalls   [][]string
}

func (m *mockCategoryDownloadClient) Config() domain.DownloadClientConfig { return m.cfg }
func (m *mockCategoryDownloadClient) Protocol() domain.Protocol           { return domain.ProtocolTorrent }
func (m *mockCategoryDownloadClient) Test(context.Context) (*download.ClientInfo, error) {
	return &download.ClientInfo{Name: m.cfg.Name, Version: "mock"}, nil
}

func (m *mockCategoryDownloadClient) CategoryForMedia(mt domain.MediaType) string {
	if mt == domain.MediaTypeSeries && m.tvCategory != "" {
		return m.tvCategory
	}
	if mt == domain.MediaTypeMovie && m.movieCategory != "" {
		return m.movieCategory
	}
	return m.movieCategory
}

func (m *mockCategoryDownloadClient) Add(_ context.Context, req download.AddRequest) (string, error) {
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

func (m *mockCategoryDownloadClient) GetItems(context.Context) ([]download.DownloadItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]download.DownloadItem, len(m.items))
	copy(out, m.items)
	return out, nil
}

func (m *mockCategoryDownloadClient) GetItemsForCategories(_ context.Context, categories []string) ([]download.DownloadItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listCatCalls = append(m.listCatCalls, append([]string(nil), categories...))
	out := make([]download.DownloadItem, 0, len(m.items))
	for _, it := range m.items {
		if len(categories) == 0 || it.Category == "" {
			out = append(out, it)
			continue
		}
		for _, c := range categories {
			if strings.EqualFold(c, it.Category) {
				out = append(out, it)
				break
			}
		}
	}
	return out, nil
}

func (m *mockCategoryDownloadClient) RemoveItem(_ context.Context, downloadID string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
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

func (m *mockCategoryDownloadClient) MarkItemAsImported(_ context.Context, downloadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.markedImported = append(m.markedImported, downloadID)
	return nil
}

func (m *mockCategoryDownloadClient) setItems(items ...download.DownloadItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = append([]download.DownloadItem(nil), items...)
}

func (m *mockCategoryDownloadClient) snapshotAdded() []download.AddRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]download.AddRequest(nil), m.added...)
}

func (m *mockCategoryDownloadClient) snapshotRemoved() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.removed...)
}

func (m *mockCategoryDownloadClient) snapshotListCatCalls() [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]string, len(m.listCatCalls))
	for i, c := range m.listCatCalls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

type mockTVMetadataProvider struct {
	mu      sync.Mutex
	details map[int]*metadata.TVSeriesDetails
}

func (m *mockTVMetadataProvider) SearchSeries(context.Context, string) ([]domain.Series, error) {
	return nil, nil
}

func (m *mockTVMetadataProvider) LookupTVDB(_ context.Context, tvdbID int) (*metadata.TVSeriesDetails, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.details[tvdbID]; ok {
		return d, nil
	}
	return nil, metadata.ErrNotFound
}

func (m *mockTVMetadataProvider) LookupIMDBSeries(context.Context, string) (*metadata.TVSeriesDetails, error) {
	return nil, metadata.ErrNotFound
}

func seedTestSeriesAndEpisodes(
	t *testing.T,
	st *store.Store,
	seriesRootDir string,
	title string,
	tvdbID int,
	seasonNum int,
	epCount int,
) (domain.QualityProfile, sqlc.Series, []sqlc.Episode) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)

	if err := os.MkdirAll(seriesRootDir, 0o750); err != nil {
		t.Fatalf("mkdir seriesRootDir: %v", err)
	}
	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       seriesRootDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeSeries),
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolderWithMediaType: %v", err)
	}

	items := []domain.QualityProfileItem{
		{Quality: &domain.QualityWEBDL720p, Allowed: true},
		{Quality: &domain.QualityWEBDL1080p, Allowed: true},
		{Quality: &domain.QualityBluray1080p, Allowed: true},
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal profile items: %v", err)
	}
	qpRow, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           fmt.Sprintf("TV-HD-%d", tvdbID),
		UpgradeAllowed: 1,
		Cutoff:         int64(domain.QualityBluray1080p.ID),
		ItemsJson:      string(itemsJSON),
		LanguageID:     int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	for _, q := range []domain.Quality{domain.QualityWEBDL720p, domain.QualityWEBDL1080p, domain.QualityBluray1080p} {
		if _, uerr := st.WriteQueries().UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
			QualityID: int64(q.ID),
			Title:     q.Name,
			Weight:    1,
			MinSize:   0,
		}); uerr != nil {
			t.Fatalf("UpsertQualityDefinition(%s): %v", q.Name, uerr)
		}
	}

	seriesDir := filepath.Join(seriesRootDir, title)
	if err := os.MkdirAll(seriesDir, 0o750); err != nil {
		t.Fatalf("mkdir seriesDir: %v", err)
	}
	cleanTitle := strings.ToLower(strings.ReplaceAll(title, " ", ""))
	seriesRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             int64(tvdbID),
		Title:              title,
		OriginalTitle:      title,
		SortTitle:          strings.ToLower(title),
		CleanTitle:         cleanTitle,
		TitleSlug:          strings.ToLower(strings.ReplaceAll(title, " ", "-")),
		Year:               2022,
		Runtime:            45,
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		Path:               seriesDir,
		RootFolderPath:     seriesRootDir,
		QualityProfileID:   qpRow.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}

	if _, err := st.WriteQueries().UpsertSeason(ctx, sqlc.UpsertSeasonParams{
		SeriesID:     seriesRow.ID,
		SeasonNumber: int64(seasonNum),
		Monitored:    1,
	}); err != nil {
		t.Fatalf("UpsertSeason: %v", err)
	}

	eps := make([]sqlc.Episode, 0, epCount)
	for i := 1; i <= epCount; i++ {
		air := now.AddDate(0, 0, -(30 - i))
		epRow, eerr := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      seriesRow.ID,
			TvdbID:        int64(tvdbID*1000 + i),
			SeasonNumber:  int64(seasonNum),
			EpisodeNumber: int64(i),
			Title:         fmt.Sprintf("Episode %d", i),
			AirDate:       air.Format("2006-01-02"),
			AirDateUtc:    sql.NullString{String: air.Format(time.RFC3339Nano), Valid: true},
			Runtime:       45,
			Monitored:     1,
		})
		if eerr != nil {
			t.Fatalf("CreateEpisode %d: %v", i, eerr)
		}
		eps = append(eps, epRow)
	}

	return domain.QualityProfile{
		ID:             qpRow.ID,
		Name:           qpRow.Name,
		UpgradeAllowed: true,
		Cutoff:         domain.QualityBluray1080p.ID,
		Items:          items,
		Language:       domain.LanguageEnglish,
	}, seriesRow, eps
}

func tvTorznabItemXML(title, guid, downloadURL string, size int64, infoHash string, tvdbID, season, episode, seeders int) string {
	var extra strings.Builder
	if tvdbID > 0 {
		fmt.Fprintf(&extra, `<torznab:attr name="tvdbid" value="%d" />`, tvdbID)
	}
	if season > 0 {
		fmt.Fprintf(&extra, `<torznab:attr name="season" value="%d" />`, season)
	}
	if episode > 0 {
		fmt.Fprintf(&extra, `<torznab:attr name="episode" value="%d" />`, episode)
	}
	return fmt.Sprintf(`
    <item>
      <title>%s</title>
      <guid>%s</guid>
      <pubDate>%s</pubDate>
      <enclosure url="%s" length="%d" type="application/x-bittorrent" />
      <torznab:attr name="category" value="5040" />
      <torznab:attr name="size" value="%d" />
      <torznab:attr name="seeders" value="%d" />
      <torznab:attr name="peers" value="%d" />
      <torznab:attr name="infohash" value="%s" />
      %s
    </item>`,
		title,
		guid,
		time.Now().UTC().Add(-2*time.Hour).Format(time.RFC1123Z),
		downloadURL,
		size,
		size,
		seeders,
		seeders+5,
		infoHash,
		extra.String(),
	)
}

func TestTVEndToEndSearchGrabPollHardlinkImportNotificationAndSSE(t *testing.T) {
	base := t.TempDir()
	seriesRootDir := filepath.Join(base, "tv")
	dlRemoteDir := "/remote-tv-downloads"
	dlLocalDir := filepath.Join(base, "downloads")

	releaseName := "Severance.S01E01.1080p.WEB-DL.x264-GROUP"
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
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, seriesRootDir, "Severance", 371980, 1, 1)
	ctx := context.Background()

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			item := tvTorznabItemXML(
				releaseName,
				"guid-sev-s01e01",
				torznabSrv.URL+"/dl/sev.torrent",
				900*1024*1024,
				torrentMeta.InfoHash,
				371980,
				1,
				1,
				35,
			)
			_, _ = io.WriteString(w, buildTorznabFeedXML(item))
		case "/dl/sev.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.Header().Set("Content-Disposition", `attachment; filename="sev.torrent"`)
			_, _ = w.Write(torrentBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	idxID := seedTorznabIndexer(t, st, "TVTorznab", torznabSrv.URL, 10)
	webhookRec := newWebhookRecorder(t)
	seedWebhookNotification(t, st, webhookRec.server.URL)

	if _, err := st.WriteQueries().CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
		Host:       "qbit-tv",
		RemotePath: dlRemoteDir,
		LocalPath:  dlLocalDir,
	}); err != nil {
		t.Fatalf("CreateRemotePathMapping: %v", err)
	}

	rawDLSettings, _ := json.Marshal(map[string]any{
		"host":          "qbit-tv",
		"port":          8080,
		"movieCategory": "movies",
		"tvCategory":    "tv-sonarr",
	})
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindQBittorrent),
		Name:                     "MockDualQBit",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 1,
		RemoveFailedDownloads:    1,
		SettingsJson:             string(rawDLSettings),
		TagsJson:                 "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	mockClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                       dlRow.ID,
			Kind:                     domain.DownloadClientKindQBittorrent,
			Name:                     dlRow.Name,
			Enabled:                  true,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
			Settings:                 domain.QBittorrentSettings{Host: "qbit-tv", Port: 8080, Category: "movies"},
		},
		movieCategory: "movies",
		tvCategory:    "tv-sonarr",
	}

	bus := scheduler.NewEventBus()
	defer bus.Close()
	eventsCh, unsub := bus.Subscribe(64)
	defer unsub()

	statsRec := indexer.NewStoreStatsRecorder(st)
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store:             st,
			EventBus:          bus,
			SampleMinDuration: 2 * time.Second,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return mockClient, nil
			},
		},
		scheduler.WithStatsRecorder(statsRec),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	runner := scheduler.NewCommandRunner(st, bus, scheduler.WithWorkerCount(1))
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	// 1. Enqueue SeriesSearch command.
	cmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    scheduler.CommandSeriesSearch,
		Body:    scheduler.SeriesSearchBody{SeriesID: seriesRow.ID},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue SeriesSearch: %v", err)
	}
	finalCmd := waitCommandTerminal(t, runner, cmd.ID)
	if finalCmd.Status != domain.CommandStatusCompleted {
		t.Fatalf("SeriesSearch status=%s exception=%s", finalCmd.Status, finalCmd.Exception)
	}

	// Verify download sent with resolved TV category and MediaTypeSeries.
	added := mockClient.snapshotAdded()
	if len(added) != 1 {
		t.Fatalf("expected 1 torrent added, got %d", len(added))
	}
	if added[0].Category != "tv-sonarr" || added[0].MediaType != domain.MediaTypeSeries {
		t.Fatalf("expected Category=tv-sonarr MediaType=series, got Category=%q MediaType=%q", added[0].Category, added[0].MediaType)
	}

	// Verify TV queue tracks SeriesID, EpisodeIDs, MediaTypeSeries.
	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 {
		t.Fatalf("expected 1 TV queue item, got %d", len(tvQueue))
	}
	if tvQueue[0].SeriesID != seriesRow.ID || tvQueue[0].MediaType != domain.MediaTypeSeries || !slices.Equal(tvQueue[0].EpisodeIDs, []int64{epRows[0].ID}) {
		t.Fatalf("unexpected TV queue item: %+v", tvQueue[0])
	}
	if len(svc.TrackedDownloads()) != 0 {
		t.Fatalf("expected movie TrackedDownloads to exclude TV items, got %+v", svc.TrackedDownloads())
	}

	// Verify indexer_stats recorded both query and grab.
	statsSummary, err := statsRec.SummarizeByIndexer(ctx, idxID, time.Time{})
	if err != nil {
		t.Fatalf("SummarizeByIndexer: %v", err)
	}
	if statsSummary.NumberOfQueries < 1 || statsSummary.NumberOfGrabs < 1 {
		t.Fatalf("expected query and grab stats recorded, got %+v", statsSummary)
	}

	// 2. Simulate completion in download client and poll via RefreshMonitoredDownloads.
	mockClient.setItems(download.DownloadItem{
		DownloadID:   strings.ToUpper(torrentMeta.InfoHash),
		Title:        releaseName,
		Category:     "tv-sonarr",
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
		t.Fatalf("RefreshMonitoredDownloads = %+v, want Imported=1", pollRes)
	}

	// Verify ListForCategories polled both movie and TV categories.
	catCalls := mockClient.snapshotListCatCalls()
	if len(catCalls) == 0 || !slices.Contains(catCalls[0], "movies") || !slices.Contains(catCalls[0], "tv-sonarr") {
		t.Fatalf("expected GetItemsForCategories called with [movies tv-sonarr], got %v", catCalls)
	}

	// Verify hardlink & episode_file_id linked in SQLite.
	epFiles, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(epFiles) != 1 {
		t.Fatalf("expected 1 episode_file row, got %d err=%v", len(epFiles), err)
	}
	srcInfo, err := os.Stat(srcVideoPath)
	if err != nil {
		t.Fatalf("stat source video: %v", err)
	}
	dstInfo, err := os.Stat(epFiles[0].Path)
	if err != nil {
		t.Fatalf("stat imported episode file %q: %v", epFiles[0].Path, err)
	}
	if !os.SameFile(srcInfo, dstInfo) {
		t.Fatalf("expected hardlink inode match between %q and %q", srcVideoPath, epFiles[0].Path)
	}

	updatedEp, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil {
		t.Fatalf("GetEpisode: %v", err)
	}
	if !updatedEp.EpisodeFileID.Valid || updatedEp.EpisodeFileID.Int64 != epFiles[0].ID {
		t.Fatalf("expected episode.episode_file_id=%d, got %+v", epFiles[0].ID, updatedEp.EpisodeFileID)
	}

	// Verify TV history rows (`grabbed` and `imported`).
	histRows, err := st.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: seriesRow.ID, Valid: true})
	if err != nil {
		t.Fatalf("ListHistoryBySeries: %v", err)
	}
	var histTypes []string
	for _, h := range histRows {
		histTypes = append(histTypes, h.EventType)
	}
	if !slices.Contains(histTypes, string(domain.HistoryEventGrabbed)) || !slices.Contains(histTypes, string(domain.HistoryEventImported)) {
		t.Fatalf("expected grabbed & imported TV history rows, got %v", histTypes)
	}

	// Verify TV webhook notifications (`Grab` & `Download` with series/episodes/episodeFile).
	webhooks := webhookRec.snapshot()
	var sawGrab, sawDownload bool
	for _, wh := range webhooks {
		et, _ := wh["eventType"].(string)
		if et == "Grab" && wh["series"] != nil && wh["episodes"] != nil {
			sawGrab = true
		}
		if et == "Download" && wh["series"] != nil && wh["episodes"] != nil && wh["episodeFile"] != nil {
			sawDownload = true
		}
	}
	if !sawGrab || !sawDownload {
		t.Fatalf("expected Grab and Download TV webhooks, got %+v", webhooks)
	}

	// Verify SSE events emitted (`episodeGrabbed`, `episodeImported`, `seriesUpdated`, `queueUpdated`).
	var busTypes []scheduler.EventType
	for drain := true; drain; {
		select {
		case ev := <-eventsCh:
			busTypes = append(busTypes, ev.Type)
		default:
			drain = false
		}
	}
	for _, wantType := range []scheduler.EventType{
		scheduler.EventEpisodeGrabbed,
		scheduler.EventEpisodeImported,
		scheduler.EventSeriesUpdated,
		scheduler.EventQueueUpdated,
	} {
		if !slices.Contains(busTypes, wantType) {
			t.Fatalf("expected SSE event %q on EventBus, got %v", wantType, busTypes)
		}
	}
}

func TestTVSeasonPackGrabAndMultiEpisodeImport(t *testing.T) {
	base := t.TempDir()
	seriesRootDir := filepath.Join(base, "tv")
	dlDir := filepath.Join(base, "downloads")

	packDir := filepath.Join(dlDir, "Andor.S01.1080p.WEB-DL.x264-PACK")
	for ep := 1; ep <= 3; ep++ {
		epPath := filepath.Join(packDir, fmt.Sprintf("Andor.S01E%02d.1080p.WEB-DL.x264-PACK.mkv", ep))
		generateSampleMKV(t, epPath, 130)
	}

	packTorrent, err := indexer.BuildTorrent("Andor.S01.1080p.WEB-DL.x264-PACK.mkv", []byte("season-pack-meta"), "http://127.0.0.1:9999/announce")
	if err != nil {
		t.Fatalf("BuildTorrent pack: %v", err)
	}
	packMeta, err := indexer.ParseTorrent(packTorrent)
	if err != nil {
		t.Fatalf("ParseTorrent pack: %v", err)
	}

	ep1Torrent, err := indexer.BuildTorrent("Andor.S01E01.720p.WEB-DL.x264-SINGLE.mkv", []byte("single-ep"), "http://127.0.0.1:9999/announce")
	if err != nil {
		t.Fatalf("BuildTorrent single: %v", err)
	}
	ep1Meta, err := indexer.ParseTorrent(ep1Torrent)
	if err != nil {
		t.Fatalf("ParseTorrent single: %v", err)
	}

	st := openTestStore(t, base)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, seriesRootDir, "Andor", 389676, 1, 3)
	ctx := context.Background()

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			packItem := tvTorznabItemXML("Andor.S01.1080p.WEB-DL.x264-PACK", "guid-andor-s01", torznabSrv.URL+"/dl/pack.torrent", 3*900*1024*1024, packMeta.InfoHash, 389676, 1, 0, 50)
			singleItem := tvTorznabItemXML("Andor.S01E01.720p.WEB-DL.x264-SINGLE", "guid-andor-e01", torznabSrv.URL+"/dl/single.torrent", 500*1024*1024, ep1Meta.InfoHash, 389676, 1, 1, 20)
			_, _ = io.WriteString(w, buildTorznabFeedXML(singleItem, packItem))
		case "/dl/pack.torrent":
			_, _ = w.Write(packTorrent)
		case "/dl/single.torrent":
			_, _ = w.Write(ep1Torrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	seedTorznabIndexer(t, st, "PackTorznab", torznabSrv.URL, 10)
	dlSettings, _ := json.Marshal(map[string]any{"host": "localhost", "port": 8080, "tvCategory": "tv-sonarr"})
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "MockPackQBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: string(dlSettings),
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	mockClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     dlRow.Name,
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "tv-sonarr"},
		},
		tvCategory: "tv-sonarr",
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
		AllowedDownloadDirs: []string{dlDir},
		SampleMinDuration:   2 * time.Second,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return mockClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	runner := scheduler.NewCommandRunner(st, svc.EventBus(), scheduler.WithWorkerCount(1))
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	cmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    scheduler.CommandSeasonSearch,
		Body:    scheduler.SeasonSearchBody{SeriesID: seriesRow.ID, SeasonNumber: 1},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue SeasonSearch: %v", err)
	}
	final := waitCommandTerminal(t, runner, cmd.ID)
	if final.Status != domain.CommandStatusCompleted {
		t.Fatalf("SeasonSearch status=%s exception=%s", final.Status, final.Exception)
	}

	// Only the season pack should be grabbed (no duplicate grab for S01E01!).
	added := mockClient.snapshotAdded()
	if len(added) != 1 || !strings.EqualFold(added[0].InfoHash, packMeta.InfoHash) {
		t.Fatalf("expected only season pack grabbed, got %+v", added)
	}

	mockClient.setItems(download.DownloadItem{
		DownloadID: strings.ToUpper(packMeta.InfoHash),
		Title:      "Andor.S01.1080p.WEB-DL.x264-PACK",
		Category:   "tv-sonarr",
		Protocol:   domain.ProtocolTorrent,
		OutputPath: packDir,
		Status:     download.ItemStatusCompleted,
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 1 {
		t.Fatalf("expected Imported=1 pack download, got %+v", pollRes)
	}

	epFiles, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(epFiles) != 3 {
		t.Fatalf("expected 3 imported episode_files, got %d err=%v", len(epFiles), err)
	}
	for _, epRow := range epRows {
		gotEp, gerr := st.ReadQueries().GetEpisode(ctx, epRow.ID)
		if gerr != nil || !gotEp.EpisodeFileID.Valid {
			t.Fatalf("expected episode S%02dE%02d linked to file, got %+v err=%v", epRow.SeasonNumber, epRow.EpisodeNumber, gotEp.EpisodeFileID, gerr)
		}
	}
}

func TestTVRefreshRescanRenameAndUnifiedRSSSync(t *testing.T) {
	base := t.TempDir()
	seriesRootDir := filepath.Join(base, "tv")
	movieRootDir := filepath.Join(base, "movies")
	st := openTestStore(t, base)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, seriesRootDir, "The Bear", 403294, 1, 1)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRootDir, "Arrival", 2016, 329865, "tt2543164")
	ctx := context.Background()

	// Seed an initial episode file in Season 1 with a non-standard filename for RescanSeries + RenameSeries.
	seasonDir := filepath.Join(seriesRow.Path, "Season 1")
	oldEpPath := filepath.Join(seasonDir, "the.bear.s01e01.1080p.webdl.mkv")
	generateSampleMKV(t, oldEpPath, 130)

	pastAir := time.Now().UTC().Add(-48 * time.Hour)
	tvMeta := &mockTVMetadataProvider{
		details: map[int]*metadata.TVSeriesDetails{
			371980: nil,
			403294: {
				Series: domain.Series{
					TVDBID:   403294,
					Title:    "The Bear",
					Year:     2022,
					Runtime:  35,
					Overview: "Refreshed overview",
					Status:   domain.SeriesStatusContinuing,
					Seasons:  []domain.Season{{SeasonNumber: 1, Monitored: true}},
				},
				Episodes: []domain.Episode{
					{
						TVDBID:        403294001,
						SeasonNumber:  1,
						EpisodeNumber: 1,
						Title:         "System",
						AirDate:       pastAir.Format("2006-01-02"),
						AirDateUTC:    &pastAir,
						Runtime:       35,
						Monitored:     true,
					},
					{
						TVDBID:        403294002,
						SeasonNumber:  1,
						EpisodeNumber: 2,
						Title:         "Hands",
						AirDate:       pastAir.Add(24 * time.Hour).Format("2006-01-02"),
						AirDateUTC:    func() *time.Time { tt := pastAir.Add(24 * time.Hour); return &tt }(),
						Runtime:       35,
						Monitored:     true,
					},
				},
			},
		},
	}

	tvNamingBytes, _ := json.Marshal(domain.TVNamingConfig{
		RenameEpisodes:           true,
		ReplaceIllegalCharacters: true,
		ColonReplacementFormat:   domain.ColonReplacementStyleSmart,
		MultiEpisodeStyle:        domain.MultiEpisodeStyleExtend,
		StandardEpisodeFormat:    "{Series Title} - S{season:00}E{episode:00} - {Episode Title}",
		SeriesFolderFormat:       "{Series Title}",
		SeasonFolderFormat:       "Season {season}",
		SpecialsFolderFormat:     "Specials",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(tvNamingBytes),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("UpsertSetting tv_naming: %v", err)
	}

	// Set up unified RSS server serving both movie and TV feeds.
	movieTorrent, _ := indexer.BuildTorrent("Arrival.2016.1080p.BluRay.x264-M.mkv", []byte("m"), "http://127.0.0.1:9999/announce")
	movieMeta, _ := indexer.ParseTorrent(movieTorrent)
	tvTorrent, _ := indexer.BuildTorrent("The.Bear.S01E02.1080p.WEB-DL.x264-T.mkv", []byte("t"), "http://127.0.0.1:9999/announce")
	tvTorrentMeta, _ := indexer.ParseTorrent(tvTorrent)

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			if r.URL.Query().Get("t") == "tvsearch" {
				item := tvTorznabItemXML("The.Bear.S01E02.1080p.WEB-DL.x264-T", "guid-bear-e02", torznabSrv.URL+"/dl/bear.torrent", 700*1024*1024, tvTorrentMeta.InfoHash, 403294, 1, 2, 25)
				_, _ = io.WriteString(w, buildTorznabFeedXML(item))
				return
			}
			item := torznabItemXML("Arrival.2016.1080p.BluRay.x264-M", "guid-arr-m", torznabSrv.URL+"/dl/arr.torrent", 1500*1024*1024, movieMeta.InfoHash, 329865, 25)
			_, _ = io.WriteString(w, buildTorznabFeedXML(item))
		case "/dl/arr.torrent":
			_, _ = w.Write(movieTorrent)
		case "/dl/bear.torrent":
			_, _ = w.Write(tvTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	seedTorznabIndexer(t, st, "UnifiedTorznab", torznabSrv.URL, 10)
	dlSettings, _ := json.Marshal(map[string]any{"host": "localhost", "port": 8080, "movieCategory": "movies", "tvCategory": "tv-sonarr"})
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "UnifiedQBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: string(dlSettings),
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	mockClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     dlRow.Name,
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "movies"},
		},
		movieCategory: "movies",
		tvCategory:    "tv-sonarr",
	}

	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return mockClient, nil
			},
		},
		scheduler.WithTVMetadata(tvMeta),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	runner := scheduler.NewCommandRunner(st, svc.EventBus(), scheduler.WithWorkerCount(1))
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	// 1. RefreshSeries adds Episode 2 and updates title/overview while preserving Episode 1.
	refCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandRefreshSeries,
		Body: scheduler.RefreshSeriesBody{SeriesID: seriesRow.ID},
	})
	if err != nil {
		t.Fatalf("Enqueue RefreshSeries: %v", err)
	}
	if res := waitCommandTerminal(t, runner, refCmd.ID); res.Status != domain.CommandStatusCompleted {
		t.Fatalf("RefreshSeries failed: %s", res.Exception)
	}
	epsAfterRefresh, err := st.ReadQueries().ListEpisodesBySeries(ctx, seriesRow.ID)
	if err != nil || len(epsAfterRefresh) != 2 {
		t.Fatalf("expected 2 episodes after RefreshSeries, got %d err=%v", len(epsAfterRefresh), err)
	}

	// 2. RescanSeries indexes oldEpPath and links episode 1.
	rescanCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandRescanSeries,
		Body: scheduler.RescanSeriesBody{SeriesID: seriesRow.ID},
	})
	if err != nil {
		t.Fatalf("Enqueue RescanSeries: %v", err)
	}
	if res := waitCommandTerminal(t, runner, rescanCmd.ID); res.Status != domain.CommandStatusCompleted {
		t.Fatalf("RescanSeries failed: %s", res.Exception)
	}
	ep1AfterRescan, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil || !ep1AfterRescan.EpisodeFileID.Valid {
		t.Fatalf("expected episode 1 linked after RescanSeries, got %+v err=%v", ep1AfterRescan.EpisodeFileID, err)
	}

	// 3. RenameSeries renames episode 1 file using tv_naming.
	renameCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandRenameSeries,
		Body: scheduler.RenameSeriesBody{SeriesID: seriesRow.ID, Files: []int64{ep1AfterRescan.EpisodeFileID.Int64}},
	})
	if err != nil {
		t.Fatalf("Enqueue RenameSeries: %v", err)
	}
	if res := waitCommandTerminal(t, runner, renameCmd.ID); res.Status != domain.CommandStatusCompleted {
		t.Fatalf("RenameSeries failed: %s", res.Exception)
	}
	expectedRenamed := filepath.Join(seasonDir, "The Bear - S01E01 - System.mkv")
	if _, err := os.Stat(expectedRenamed); err != nil {
		t.Fatalf("expected renamed file at %q: %v", expectedRenamed, err)
	}
	if _, err := os.Stat(oldEpPath); !os.IsNotExist(err) {
		t.Fatalf("expected old episode file %q moved away, err=%v", oldEpPath, err)
	}

	// 4. Unified RssSync grabs BOTH the missing movie (Arrival) and missing Episode 2 (The Bear S01E02).
	rssCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{Name: scheduler.CommandRssSync})
	if err != nil {
		t.Fatalf("Enqueue RssSync: %v", err)
	}
	if res := waitCommandTerminal(t, runner, rssCmd.ID); res.Status != domain.CommandStatusCompleted {
		t.Fatalf("RssSync failed: %s", res.Exception)
	}

	added := mockClient.snapshotAdded()
	if len(added) != 2 {
		t.Fatalf("expected 2 grabs from unified RssSync (1 movie + 1 TV), got %+v", added)
	}
	var gotMovieCat, gotTVCat bool
	for _, a := range added {
		if a.MediaType == domain.MediaTypeMovie && a.Category == "movies" {
			gotMovieCat = true
		}
		if a.MediaType == domain.MediaTypeSeries && a.Category == "tv-sonarr" {
			gotTVCat = true
		}
	}
	if !gotMovieCat || !gotTVCat {
		t.Fatalf("expected both movie and TV categories in unified RssSync grabs, got %+v", added)
	}
	_ = movieRow
}

func TestFailedTVDownloadCreatesSeriesBlocklistAndRetries(t *testing.T) {
	base := t.TempDir()
	seriesRootDir := filepath.Join(base, "tv")
	st := openTestStore(t, base)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, seriesRootDir, "Fallout", 424823, 1, 1)
	ctx := context.Background()

	badTorrent, _ := indexer.BuildTorrent("Fallout.S01E01.1080p.BluRay.x264-BAD.mkv", []byte("bad-tv"), "http://tracker/ann")
	badMeta, _ := indexer.ParseTorrent(badTorrent)
	goodTorrent, _ := indexer.BuildTorrent("Fallout.S01E01.1080p.WEB-DL.x264-GOOD.mkv", []byte("good-tv"), "http://tracker/ann")
	goodMeta, _ := indexer.ParseTorrent(goodTorrent)

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			item1 := tvTorznabItemXML("Fallout.S01E01.1080p.BluRay.x264-BAD", "guid-bad-tv", torznabSrv.URL+"/dl/bad.torrent", 1200*1024*1024, badMeta.InfoHash, 424823, 1, 1, 40)
			item2 := tvTorznabItemXML("Fallout.S01E01.1080p.WEB-DL.x264-GOOD", "guid-good-tv", torznabSrv.URL+"/dl/good.torrent", 900*1024*1024, goodMeta.InfoHash, 424823, 1, 1, 30)
			_, _ = io.WriteString(w, buildTorznabFeedXML(item1, item2))
		case "/dl/bad.torrent":
			_, _ = w.Write(badTorrent)
		case "/dl/good.torrent":
			_, _ = w.Write(goodTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	seedTorznabIndexer(t, st, "TVFailTorznab", torznabSrv.URL, 10)
	webhookRec := newWebhookRecorder(t)
	trigJSON, _ := json.Marshal(domain.NotificationTriggers{
		OnGrab:                      true,
		OnDownload:                  true,
		OnManualInteractionRequired: true,
	})
	whSettings, _ := json.Marshal(domain.WebhookSettings{URL: webhookRec.server.URL, Method: http.MethodPost})
	if _, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindWebhook),
		Name:         "FailWebhook",
		Enabled:      1,
		TriggersJson: string(trigJSON),
		SettingsJson: string(whSettings),
		TagsJson:     "[]",
	}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}

	dlSettings, _ := json.Marshal(map[string]any{"host": "localhost", "port": 8080, "tvCategory": "tv-sonarr"})
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                  string(domain.DownloadClientKindQBittorrent),
		Name:                  "FailQBit",
		Enabled:               1,
		Priority:              1,
		RemoveFailedDownloads: 1,
		SettingsJson:          string(dlSettings),
		TagsJson:              "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	mockClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                    dlRow.ID,
			Kind:                  domain.DownloadClientKindQBittorrent,
			Name:                  dlRow.Name,
			Enabled:               true,
			Priority:              1,
			RemoveFailedDownloads: true,
			Settings:              domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "tv-sonarr"},
		},
		tvCategory: "tv-sonarr",
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return mockClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	grabbed, err := svc.SearchEpisodes(ctx, []int64{epRows[0].ID}, true)
	if err != nil || grabbed != 1 {
		t.Fatalf("initial SearchEpisodes grabbed=%d err=%v, want 1", grabbed, err)
	}

	addedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	mockClient.setItems(download.DownloadItem{
		DownloadID: strings.ToUpper(badMeta.InfoHash),
		Title:      "Fallout.S01E01.1080p.BluRay.x264-BAD",
		Category:   "tv-sonarr",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusFailed,
		Message:    "CRC error in archive",
		AddedAt:    &addedAt,
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Failed != 1 || pollRes.Retried != 1 {
		t.Fatalf("expected Failed=1 Retried=1, got %+v", pollRes)
	}

	// Assert series_blocklist entry created.
	bl, err := st.ReadQueries().ListBlocklistBySeries(ctx, seriesRow.ID)
	if err != nil || len(bl) != 1 {
		t.Fatalf("expected 1 series_blocklist row, got %d err=%v", len(bl), err)
	}
	if !strings.EqualFold(bl[0].TorrentInfohash, badMeta.InfoHash) {
		t.Fatalf("series_blocklist hash = %q, want %q", bl[0].TorrentInfohash, badMeta.InfoHash)
	}

	// Assert failed download removed from client and GOOD release grabbed on retry.
	removed := mockClient.snapshotRemoved()
	if len(removed) != 1 || !strings.EqualFold(removed[0], badMeta.InfoHash) {
		t.Fatalf("expected bad release removed, got %v", removed)
	}
	added := mockClient.snapshotAdded()
	if len(added) != 2 || !strings.EqualFold(added[1].InfoHash, goodMeta.InfoHash) {
		t.Fatalf("expected GOOD release grabbed on retry, got %+v", added)
	}

	// Assert ManualInteractionRequired webhook dispatched for failed TV download.
	var sawManual bool
	for _, wh := range webhookRec.snapshot() {
		if et, _ := wh["eventType"].(string); et == "ManualInteractionRequired" && wh["series"] != nil {
			sawManual = true
		}
	}
	if !sawManual {
		t.Fatalf("expected ManualInteractionRequired TV webhook, got %+v", webhookRec.snapshot())
	}

	// Also verify RemoveTVQueueItem works with blocklist=true, skipRedownload=true.
	tvQueue := svc.ListTVQueue()
	var goodQueueID int64
	for _, q := range tvQueue {
		if strings.EqualFold(q.ID, goodMeta.InfoHash) {
			goodQueueID = q.QueueID
			break
		}
	}
	if goodQueueID == 0 {
		t.Fatalf("expected GOOD item in TV queue, got %+v", tvQueue)
	}
	if err := svc.RemoveTVQueueItem(ctx, goodQueueID, true, true, true); err != nil {
		t.Fatalf("RemoveTVQueueItem: %v", err)
	}
	blAfter, err := st.ReadQueries().ListBlocklistBySeries(ctx, seriesRow.ID)
	if err != nil || len(blAfter) != 2 {
		t.Fatalf("expected 2 series_blocklist rows after queue removal, got %d err=%v", len(blAfter), err)
	}
}

func TestConcurrentMovieAndTVCommandsRaceFree(t *testing.T) {
	base := t.TempDir()
	movieRootDir := filepath.Join(base, "movies")
	seriesRootDir := filepath.Join(base, "tv")
	st := openTestStore(t, base)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRootDir, "Interstellar", 2014, 157336, "tt0816692")
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, seriesRootDir, "Silo", 418763, 1, 2)
	ctx := context.Background()

	movieTorrent, _ := indexer.BuildTorrent("Interstellar.2014.1080p.BluRay.x264-M.mkv", []byte("m-race"), "http://127.0.0.1:9999/announce")
	movieMeta, _ := indexer.ParseTorrent(movieTorrent)
	tvTorrent, _ := indexer.BuildTorrent("Silo.S01E01.1080p.WEB-DL.x264-T.mkv", []byte("t-race"), "http://127.0.0.1:9999/announce")
	tvMeta, _ := indexer.ParseTorrent(tvTorrent)

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			if r.URL.Query().Get("t") == "tvsearch" {
				item := tvTorznabItemXML("Silo.S01E01.1080p.WEB-DL.x264-T", "guid-silo-e01", torznabSrv.URL+"/dl/t.torrent", 800*1024*1024, tvMeta.InfoHash, 418763, 1, 1, 20)
				_, _ = io.WriteString(w, buildTorznabFeedXML(item))
				return
			}
			item := torznabItemXML("Interstellar.2014.1080p.BluRay.x264-M", "guid-inter-m", torznabSrv.URL+"/dl/m.torrent", 1500*1024*1024, movieMeta.InfoHash, 157336, 20)
			_, _ = io.WriteString(w, buildTorznabFeedXML(item))
		case "/dl/m.torrent":
			_, _ = w.Write(movieTorrent)
		case "/dl/t.torrent":
			_, _ = w.Write(tvTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	seedTorznabIndexer(t, st, "RaceTorznab", torznabSrv.URL, 10)
	dlSettings, _ := json.Marshal(map[string]any{"host": "localhost", "port": 8080, "movieCategory": "movies", "tvCategory": "tv-sonarr"})
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "RaceQBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: string(dlSettings),
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	mockClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     dlRow.Name,
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "movies"},
		},
		movieCategory: "movies",
		tvCategory:    "tv-sonarr",
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return mockClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	runner := scheduler.NewCommandRunner(st, svc.EventBus(), scheduler.WithWorkerCount(4))
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	reqs := []scheduler.EnqueueCommandRequest{
		{Name: scheduler.CommandMoviesSearch, Body: scheduler.MoviesSearchBody{MovieIDs: []int64{movieRow.ID}}},
		{Name: scheduler.CommandSeriesSearch, Body: scheduler.SeriesSearchBody{SeriesID: seriesRow.ID}},
		{Name: scheduler.CommandSeasonSearch, Body: scheduler.SeasonSearchBody{SeriesID: seriesRow.ID, SeasonNumber: 1}},
		{Name: scheduler.CommandEpisodeSearch, Body: scheduler.EpisodeSearchBody{EpisodeIDs: []int64{epRows[0].ID}}},
		{Name: scheduler.CommandMissingEpisodeSearch, Body: scheduler.MissingEpisodeSearchBody{SeriesID: seriesRow.ID}},
		{Name: scheduler.CommandRescanMovie, Body: scheduler.RescanMovieBody{MovieID: movieRow.ID}},
		{Name: scheduler.CommandRescanSeries, Body: scheduler.RescanSeriesBody{SeriesID: seriesRow.ID}},
		{Name: scheduler.CommandRefreshMonitoredDownloads},
		{Name: scheduler.CommandRssSync},
	}

	var wg sync.WaitGroup
	cmdIDs := make([]int64, len(reqs))
	errs := make([]error, len(reqs))
	for i, req := range reqs {
		wg.Add(1)
		go func(idx int, r scheduler.EnqueueCommandRequest) {
			defer wg.Done()
			c, e := runner.Enqueue(ctx, r)
			cmdIDs[idx] = c.ID
			errs[idx] = e
			_ = svc.TrackedDownloads()
			_ = svc.ListTVQueue()
		}(i, req)
	}
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent Enqueue[%d] failed: %v", i, e)
		}
		final := waitCommandTerminal(t, runner, cmdIDs[i])
		if final.Status != domain.CommandStatusCompleted {
			t.Fatalf("concurrent command %s (%d) status=%s exception=%s", final.Name, final.ID, final.Status, final.Exception)
		}
	}
}

func TestCrossSeasonScenePackGrabAndUnapprovedUpgradeProtection(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	seriesRootDir := filepath.Join(base, "tv")
	dlDir := filepath.Join(base, "downloads")
	for _, d := range []string{seriesRootDir, dlDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}
	st := openTestStore(t, base)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)
	oldTime := now.Add(-2 * time.Minute)

	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       seriesRootDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeSeries),
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolderWithMediaType: %v", err)
	}

	profileItems, _ := json.Marshal([]domain.QualityProfileItem{
		{Quality: &domain.QualityWEBDL720p, Allowed: true},
		{Quality: &domain.QualityBluray1080p, Allowed: true},
	})
	qp, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV-HD",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             string(profileItems),
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       "[]",
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	seriesDir := filepath.Join(seriesRootDir, "CrossScene")
	if err := os.MkdirAll(seriesDir, 0o750); err != nil {
		t.Fatalf("mkdir seriesDir: %v", err)
	}
	serRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             555001,
		Title:              "CrossScene",
		OriginalTitle:      "CrossScene",
		SortTitle:          "crossscene",
		CleanTitle:         "crossscene",
		TitleSlug:          "crossscene",
		Year:               2022,
		Runtime:            45,
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		UseSceneNumbering:  1,
		Path:               seriesDir,
		RootFolderPath:     seriesRootDir,
		QualityProfileID:   qp.ID,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson:         "[]",
		RatingsJson:        "{}",
		ImagesJson:         "[]",
		AddedAt:            nowStr,
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}

	// Canonical S02 is Scene S03; Canonical S03 is Scene S04.
	createEp := func(tvdbID int64, s, e, sceneS, sceneE int) sqlc.Episode {
		t.Helper()
		row, cerr := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:           serRow.ID,
			TvdbID:             tvdbID,
			SeasonNumber:       int64(s),
			EpisodeNumber:      int64(e),
			Title:              fmt.Sprintf("S%02dE%02d", s, e),
			Monitored:          1,
			AirDate:            "2024-01-01",
			AirDateUtc:         sql.NullString{String: "2024-01-01T00:00:00Z", Valid: true},
			SceneSeasonNumber:  sql.NullInt64{Int64: int64(sceneS), Valid: true},
			SceneEpisodeNumber: sql.NullInt64{Int64: int64(sceneE), Valid: true},
		})
		if cerr != nil {
			t.Fatalf("CreateEpisode S%02dE%02d: %v", s, e, cerr)
		}
		return row
	}
	epS02E01 := createEp(555101, 2, 1, 3, 1)
	epS02E02 := createEp(555102, 2, 2, 3, 2)
	epS03E01 := createEp(555201, 3, 1, 4, 1)
	epS03E02 := createEp(555202, 3, 2, 4, 2)

	packTitle := "CrossScene.S03.1080p.BluRay.x264-GOOD"
	packTorrent, err := indexer.BuildTorrent(packTitle+".mkv", []byte("cross-scene-good"), "http://127.0.0.1:9999/announce")
	if err != nil {
		t.Fatalf("BuildTorrent: %v", err)
	}
	packMeta, err := indexer.ParseTorrent(packTorrent)
	if err != nil {
		t.Fatalf("ParseTorrent: %v", err)
	}
	multiPackTitle := "CrossScene.S03-S04.1080p.BluRay.x264-MULTI"
	multiPackTorrent, err := indexer.BuildTorrent(multiPackTitle+".mkv", []byte("multi-season pack"), "http://127.0.0.1:9999/announce")
	if err != nil {
		t.Fatal(err)
	}
	multiPackMeta, err := indexer.ParseTorrent(multiPackTorrent)
	if err != nil {
		t.Fatal(err)
	}
	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl/good.torrent":
			_, _ = w.Write(packTorrent)
		case "/dl/multi.torrent":
			_, _ = w.Write(multiPackTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer dlSrv.Close()

	idxID := seedTorznabIndexer(t, st, "ScenePackTorznab", dlSrv.URL, 10)
	rawDLSettings, _ := json.Marshal(map[string]any{
		"host":          "qbit-scene",
		"port":          8080,
		"movieCategory": "movies",
		"tvCategory":    "tv-sonarr",
	})
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "SceneQBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: string(rawDLSettings),
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	mockClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     dlRow.Name,
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "qbit-scene", Port: 8080, Category: "movies"},
		},
		movieCategory: "movies",
		tvCategory:    "tv-sonarr",
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		ReadinessAge:        10 * time.Second,
		SampleMinDuration:   2 * time.Second,
		Clock:               func() time.Time { return now },
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return mockClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Part 1: Grabbing Scene S03 pack with nil episodes must resolve via scene-first FullSeason matching
	// to canonical S02 (epS02E01, epS02E02), NOT canonical S03.
	ser := domain.Series{
		ID:                serRow.ID,
		TVDBID:            555001,
		Title:             "CrossScene",
		CleanTitle:        "crossscene",
		SeriesType:        domain.SeriesTypeStandard,
		UseSceneNumbering: true,
		Monitored:         true,
		SeasonFolder:      true,
		Path:              seriesDir,
		RootFolderPath:    seriesRootDir,
		QualityProfileID:  qp.ID,
	}
	_, err = svc.GrabEpisodeRelease(ctx, ser, nil, domain.ReleaseInfo{
		IndexerID:   idxID,
		Indexer:     "ScenePackTorznab",
		GUID:        "guid-cross-scene-s03",
		Title:       packTitle,
		DownloadURL: dlSrv.URL + "/dl/good.torrent",
		InfoHash:    packMeta.InfoHash,
		Protocol:    domain.ProtocolTorrent,
		Size:        2_000_000_000,
	})
	if err != nil {
		t.Fatalf("GrabEpisodeRelease: %v", err)
	}

	goodDLID := strings.ToUpper(packMeta.InfoHash)
	grabRows, err := st.ReadQueries().ListHistoryByDownloadID(ctx, goodDLID)
	if err != nil {
		t.Fatalf("ListHistoryByDownloadID: %v", err)
	}
	var grabbedIDs []int64
	for _, hr := range grabRows {
		if hr.EventType == string(domain.HistoryEventGrabbed) && hr.EpisodeID.Valid {
			grabbedIDs = append(grabbedIDs, hr.EpisodeID.Int64)
		}
	}
	slices.Sort(grabbedIDs)
	wantGrabbed := []int64{epS02E01.ID, epS02E02.ID}
	slices.Sort(wantGrabbed)
	if !slices.Equal(grabbedIDs, wantGrabbed) {
		t.Fatalf("Scene S03 pack grab recorded episode IDs %v, want canonical S02 IDs %v (not S03 %v)",
			grabbedIDs, wantGrabbed, []int64{epS03E01.ID, epS03E02.ID})
	}

	// Stage completed Bluray-1080p pack files and import them.
	goodPackDir := filepath.Join(dlDir, packTitle)
	if err := os.MkdirAll(goodPackDir, 0o750); err != nil {
		t.Fatalf("mkdir goodPackDir: %v", err)
	}
	goodPayloads := [][]byte{bytes.Repeat([]byte("b"), 4096), bytes.Repeat([]byte("c"), 4096)}
	for i, fn := range []string{
		"CrossScene.S03E01.1080p.BluRay.x264-GOOD.mkv",
		"CrossScene.S03E02.1080p.BluRay.x264-GOOD.mkv",
	} {
		p := filepath.Join(goodPackDir, fn)
		if err := os.WriteFile(p, goodPayloads[i], 0o644); err != nil {
			t.Fatalf("write %s: %v", fn, err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %s: %v", fn, err)
		}
	}
	mockClient.setItems(download.DownloadItem{
		DownloadID: goodDLID,
		Title:      packTitle,
		Category:   "tv-sonarr",
		Protocol:   domain.ProtocolTorrent,
		TotalSize:  8192,
		OutputPath: goodPackDir,
		Status:     download.ItemStatusCompleted,
	})
	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads (good pack): %v", err)
	}
	if pollRes.Imported != 1 {
		t.Fatalf("good pack pollRes = %+v, want Imported=1", pollRes)
	}

	ep21AfterGood, err := st.ReadQueries().GetEpisode(ctx, epS02E01.ID)
	if err != nil || !ep21AfterGood.EpisodeFileID.Valid {
		t.Fatalf("expected S02E01 imported after good pack, err=%v row=%+v", err, ep21AfterGood)
	}
	ep22AfterGood, err := st.ReadQueries().GetEpisode(ctx, epS02E02.ID)
	if err != nil || !ep22AfterGood.EpisodeFileID.Valid {
		t.Fatalf("expected S02E02 imported after good pack, err=%v row=%+v", err, ep22AfterGood)
	}
	for _, id := range []int64{epS03E01.ID, epS03E02.ID} {
		ep, err := st.ReadQueries().GetEpisode(ctx, id)
		if err != nil || ep.EpisodeFileID.Valid {
			t.Fatalf("canonical season 3 episode %d unexpectedly linked: file=%+v err=%v", id, ep.EpisodeFileID, err)
		}
	}
	origFileID21 := ep21AfterGood.EpisodeFileID.Int64
	origFileID22 := ep22AfterGood.EpisodeFileID.Int64
	assertGoodPayloads := func() {
		t.Helper()
		for i, fileID := range []int64{origFileID21, origFileID22} {
			file, err := st.ReadQueries().GetEpisodeFile(ctx, fileID)
			if err != nil {
				t.Fatalf("load S02E%02d good-pack file: %v", i+1, err)
			}
			got, err := os.ReadFile(file.Path)
			if err != nil || !bytes.Equal(got, goodPayloads[i]) {
				t.Fatalf("S02E%02d good-pack payload mismatch at %q: %v", i+1, file.Path, err)
			}
		}
	}
	assertGoodPayloads()

	// Part 2: A completed download whose grab history approved ONLY canonical S03 episodes
	// must NOT bypass upgrade validation when its files resolve via scene numbering to canonical S02
	// episodes that already have higher-quality Bluray-1080p files.
	const badDLID = "MISMATCHED-SCENE-PACK-DL"
	badPackTitle := "CrossScene.S03.720p.WEB-DL.x264-LOW"
	qLowJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityWEBDL720p})
	for _, approvedS03ID := range []int64{epS03E01.ID, epS03E02.ID} {
		if _, err := st.WriteQueries().CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
			SeriesID:      sql.NullInt64{Int64: serRow.ID, Valid: true},
			EpisodeID:     sql.NullInt64{Int64: approvedS03ID, Valid: true},
			SourceTitle:   badPackTitle,
			QualityJson:   string(qLowJSON),
			LanguagesJson: `[{"id":1,"name":"English"}]`,
			EventType:     string(domain.HistoryEventGrabbed),
			DownloadID:    badDLID,
			DataJson:      `{}`,
			Date:          nowStr,
		}); err != nil {
			t.Fatalf("CreateSeriesHistory mismatched grab: %v", err)
		}
	}

	badPackDir := filepath.Join(dlDir, badPackTitle)
	if err := os.MkdirAll(badPackDir, 0o750); err != nil {
		t.Fatalf("mkdir badPackDir: %v", err)
	}
	for _, fn := range []string{
		"CrossScene.S03E01.720p.WEB-DL.x264-LOW.mkv",
		"CrossScene.S03E02.720p.WEB-DL.x264-LOW.mkv",
	} {
		p := filepath.Join(badPackDir, fn)
		if err := os.WriteFile(p, bytes.Repeat([]byte("l"), 4096), 0o644); err != nil {
			t.Fatalf("write %s: %v", fn, err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %s: %v", fn, err)
		}
	}
	mockClient.setItems(download.DownloadItem{
		DownloadID: badDLID,
		Title:      badPackTitle,
		Category:   "tv-sonarr",
		Protocol:   domain.ProtocolTorrent,
		TotalSize:  8192,
		OutputPath: badPackDir,
		Status:     download.ItemStatusCompleted,
	})

	badPollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads (mismatched pack): %v", err)
	}
	if badPollRes.Imported != 0 || badPollRes.Blocked != 1 {
		t.Fatalf("mismatched grab pack pollRes = %+v, want Imported=0 Blocked=1", badPollRes)
	}

	// Original Bluray-1080p files on canonical S02 must remain intact and untouched in both DB and disk.
	ep21AfterBad, err := st.ReadQueries().GetEpisode(ctx, epS02E01.ID)
	if err != nil || !ep21AfterBad.EpisodeFileID.Valid || ep21AfterBad.EpisodeFileID.Int64 != origFileID21 {
		t.Fatalf("S02E01 file was unexpectedly replaced: got %+v, want fileID=%d", ep21AfterBad.EpisodeFileID, origFileID21)
	}
	ep22AfterBad, err := st.ReadQueries().GetEpisode(ctx, epS02E02.ID)
	if err != nil || !ep22AfterBad.EpisodeFileID.Valid || ep22AfterBad.EpisodeFileID.Int64 != origFileID22 {
		t.Fatalf("S02E02 file was unexpectedly replaced: got %+v, want fileID=%d", ep22AfterBad.EpisodeFileID, origFileID22)
	}
	assertGoodPayloads()

	_, err = svc.GrabEpisodeRelease(ctx, ser, nil, domain.ReleaseInfo{
		IndexerID: idxID, Indexer: "ScenePackTorznab", GUID: "guid-cross-scene-multi", Title: multiPackTitle,
		DownloadURL: dlSrv.URL + "/dl/multi.torrent", InfoHash: multiPackMeta.InfoHash,
		Protocol: domain.ProtocolTorrent, Size: 4_000_000_000,
	})
	if err != nil {
		t.Fatalf("multi-season GrabEpisodeRelease: %v", err)
	}
	multiGrabRows, err := st.ReadQueries().ListHistoryByDownloadID(ctx, strings.ToUpper(multiPackMeta.InfoHash))
	if err != nil {
		t.Fatal(err)
	}
	var multiGrabIDs []int64
	for _, row := range multiGrabRows {
		if row.EventType == string(domain.HistoryEventGrabbed) && row.EpisodeID.Valid {
			multiGrabIDs = append(multiGrabIDs, row.EpisodeID.Int64)
		}
	}
	slices.Sort(multiGrabIDs)
	wantMultiGrabIDs := []int64{epS02E01.ID, epS02E02.ID, epS03E01.ID, epS03E02.ID}
	slices.Sort(wantMultiGrabIDs)
	if !slices.Equal(multiGrabIDs, wantMultiGrabIDs) {
		t.Fatalf("multi-season grab recorded episode IDs %v, want %v", multiGrabIDs, wantMultiGrabIDs)
	}
}
