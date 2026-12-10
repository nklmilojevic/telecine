package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type slowCountingDownloadClient struct {
	mockDownloadClient
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	delay       time.Duration
	enteredCh   chan struct{}
	releaseCh   chan struct{}
}

func (c *slowCountingDownloadClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	cur := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		prev := c.maxInFlight.Load()
		if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if c.enteredCh != nil {
		select {
		case c.enteredCh <- struct{}{}:
		default:
		}
	}
	if c.releaseCh != nil {
		select {
		case <-c.releaseCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else if c.delay > 0 {
		time.Sleep(c.delay)
	}
	return c.mockDownloadClient.GetItems(ctx)
}

func seedFakeVideoFile(t *testing.T, p string, content string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("MkdirAll %q: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %q: %v", p, err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatalf("Chtimes %q: %v", p, err)
	}
}

func seedMockDownloadClientRow(t *testing.T, st interface{ WriteQueries() *sqlc.Queries }, name string) sqlc.DownloadClient {
	t.Helper()
	row, err := st.WriteQueries().CreateDownloadClient(context.Background(), sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindQBittorrent),
		Name:                     name,
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 0,
		RemoveFailedDownloads:    0,
		SettingsJson:             `{"host":"localhost","port":8080,"category":"movies","tvCategory":"tv"}`,
		TagsJson:                 "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	return row
}

// Finding 7: Serialize pollDownloadClients and avoid running full imports inside 4s HTTP queue refresh.
func TestPollDownloadClientsSerializedAndLiveRefreshSkipsDiskImport(t *testing.T) {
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
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Dune", 2021, 438631, "tt1160419")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srcVideo := filepath.Join(dlDir, "Dune.2021.1080p.WEB-DL.x264-GRP.mkv")
	seedFakeVideoFile(t, srcVideo, "fake-video-payload", now.Add(-2*time.Minute))

	client := &slowCountingDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		},
		delay: 40 * time.Millisecond,
	}
	client.setItems(download.DownloadItem{
		DownloadID:    "DL-SER-1",
		Title:         "Dune.2021.1080p.WEB-DL.x264-GRP",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		ClientStatus:  "downloading",
		TotalSize:     1000,
		RemainingSize: 400,
		OutputPath:    srcVideo,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return client, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{rootDir},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Part A: Concurrent RefreshMonitoredDownloads calls must be serialized by pollMu.
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.RefreshMonitoredDownloads(ctx)
		}()
	}
	wg.Wait()
	if got := client.maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent GetItems in pollDownloadClients = %d, want 1", got)
	}

	// Part B: Transition download to Completed and call RefreshActiveDownloadsIfStale:
	// it must update tracked status/progress WITHOUT performing disk import!
	client.setItems(download.DownloadItem{
		DownloadID:    "DL-SER-1",
		Title:         "Dune.2021.1080p.WEB-DL.x264-GRP",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusCompleted,
		ClientStatus:  "completed",
		TotalSize:     1000,
		RemainingSize: 0,
		OutputPath:    srcVideo,
	})
	svc.RefreshActiveDownloadsIfStale(ctx, 0)

	files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("RefreshActiveDownloadsIfStale must NOT import files to disk, got %d movie_files", len(files))
	}
	tracked := svc.TrackedDownloads()
	if len(tracked) != 1 || tracked[0].SizeLeft != 0 {
		t.Fatalf("expected updated live progress (SizeLeft=0), got %+v", tracked)
	}

	// Part C: While a full RefreshMonitoredDownloads holds pollMu, RefreshActiveDownloadsIfStale
	// must skip immediately rather than blocking on pollMu.
	client.delay = 0
	client.enteredCh = make(chan struct{}, 1)
	client.releaseCh = make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		_, _ = svc.RefreshMonitoredDownloads(ctx)
	}()
	<-client.enteredCh

	start := time.Now()
	svc.RefreshActiveDownloadsIfStale(ctx, 0)
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("RefreshActiveDownloadsIfStale blocked for %v while pollMu was held", elapsed)
	}
	close(client.releaseCh)
	<-pollDone

	// Full poll should now have completed the import.
	filesAfter, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie after full poll: %v", err)
	}
	if len(filesAfter) != 1 {
		t.Fatalf("expected 1 movie file after full RefreshMonitoredDownloads, got %d", len(filesAfter))
	}
}

// Finding 8: Route movie RSS, movie search, and release payload grabs through configured indexer proxies.
func TestIndexerProxyRoutingForMovieRSSSearchAndGrabs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	var backendURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/download/"):
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test.org4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
		default:
			tParam := r.URL.Query().Get("t")
			w.Header().Set("Content-Type", "application/rss+xml")
			if tParam == "movie" {
				_, _ = io.WriteString(w, buildTorznabFeedXML(
					torznabItemXML(
						"Arrival.2016.1080p.WEB-DL.x264-PROXY",
						"guid-movie-search",
						backendURL+"/download/movie-search.torrent",
						2<<30,
						"1111111111111111111111111111111111111111",
						329865,
						25,
					),
				))
				return
			}
			_, _ = io.WriteString(w, buildTorznabFeedXML(
				torznabItemXML(
					"Arrival.2016.1080p.BluRay.x264-PROXYRSS",
					"guid-movie-rss",
					backendURL+"/download/movie-rss.torrent",
					3<<30,
					"2222222222222222222222222222222222222222",
					329865,
					30,
				),
			))
		}
	}))
	defer backend.Close()
	backendURL = backend.URL

	var proxyHits atomic.Int32
	var proxyPathsMu sync.Mutex
	var proxyPaths []string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		proxyPathsMu.Lock()
		proxyPaths = append(proxyPaths, r.URL.String())
		proxyPathsMu.Unlock()

		req, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxySrv.Close()

	pu, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	pHost, pPortStr, err := net.SplitHostPort(pu.Host)
	if err != nil {
		t.Fatalf("split proxy host:port: %v", err)
	}
	pPort, err := strconv.Atoi(pPortStr)
	if err != nil {
		t.Fatalf("atoi proxy port: %v", err)
	}
	proxySettings, _ := json.Marshal(map[string]any{"host": pHost, "port": pPort})
	if _, err := st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindHTTP),
		Name:         "test-http-proxy",
		SettingsJson: string(proxySettings),
		TagsJson:     "[]",
	}); err != nil {
		t.Fatalf("CreateIndexerProxy: %v", err)
	}

	idxID := seedTorznabIndexer(t, st, "proxied-torznab", backendURL, 25)
	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	// Do NOT inject IndexerFactory so real proxy routing via Hub and buildIndexerClient runs.
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Movie RSS sync must route feed fetch + grab payload through proxy.
	beforeRSS := proxyHits.Load()
	rssRes, err := svc.RssSync(ctx)
	if err != nil {
		t.Fatalf("RssSync: %v", err)
	}
	if rssRes.Grabbed < 1 {
		t.Fatalf("expected RssSync to grab release, got %+v", rssRes)
	}
	if proxyHits.Load() <= beforeRSS+1 {
		t.Fatalf("expected RSS feed + download payload routed through proxy, hits delta = %d", proxyHits.Load()-beforeRSS)
	}

	// 2. Movie SearchMovies must route search query through proxy.
	beforeSearch := proxyHits.Load()
	_, err = svc.SearchMovies(ctx, []int64{movieRow.ID}, true)
	if err != nil {
		t.Fatalf("SearchMovies: %v", err)
	}
	if proxyHits.Load() <= beforeSearch {
		t.Fatalf("expected SearchMovies routed through proxy, hits before=%d after=%d", beforeSearch, proxyHits.Load())
	}

	// 3. Direct GrabRelease must route payload fetch through proxy.
	beforeGrab := proxyHits.Load()
	_, err = svc.GrabRelease(ctx, domain.Movie{ID: movieRow.ID, Title: movieRow.Title, Year: int(movieRow.Year)}, domain.ReleaseInfo{
		IndexerID:   idxID,
		Indexer:     "proxied-torznab",
		Title:       "Arrival.2016.1080p.WEB-DL.x264-DIRECT",
		DownloadURL: backendURL + "/download/direct-movie.torrent",
		Protocol:    domain.ProtocolTorrent,
		InfoHash:    "3333333333333333333333333333333333333333",
	})
	if err != nil {
		t.Fatalf("GrabRelease: %v", err)
	}
	if proxyHits.Load() != beforeGrab+1 {
		t.Fatalf("expected GrabRelease payload routed through proxy (+1 hit), got +%d", proxyHits.Load()-beforeGrab)
	}

	// 4. Direct GrabEpisodeRelease must route payload fetch through proxy.
	beforeTVGrab := proxyHits.Load()
	_, err = svc.GrabEpisodeRelease(
		ctx,
		domain.Series{ID: seriesRow.ID, Title: seriesRow.Title, Year: int(seriesRow.Year)},
		[]domain.Episode{{ID: epRows[0].ID, SeriesID: seriesRow.ID, SeasonNumber: 1, EpisodeNumber: 1}},
		domain.ReleaseInfo{
			IndexerID:   idxID,
			Indexer:     "proxied-torznab",
			Title:       "Severance.S01E01.1080p.WEB-DL.x264-DIRECTTV",
			DownloadURL: backendURL + "/download/direct-tv.torrent",
			Protocol:    domain.ProtocolTorrent,
			InfoHash:    "4444444444444444444444444444444444444444",
		},
	)
	if err != nil {
		t.Fatalf("GrabEpisodeRelease: %v", err)
	}
	if proxyHits.Load() != beforeTVGrab+1 {
		t.Fatalf("expected GrabEpisodeRelease payload routed through proxy (+1 hit), got +%d", proxyHits.Load()-beforeTVGrab)
	}
}

// Finding 9: Include auto-discovered client output roots in DownloadedEpisodesScan.
func TestDownloadedEpisodesScanIncludesDiscoveredClientRoots(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	discoveredRoot := filepath.Join(tmp, "auto-discovered-client-root")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(discoveredRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	epFile := filepath.Join(discoveredRoot, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	seedFakeVideoFile(t, epFile, "episode-video-bytes", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg:         domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		outputRoots: []string{discoveredRoot},
	}

	// Deliberately omit AllowedDownloadDirs so discoveredRoot is ONLY authorized via client Test() discovery.
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:            &stubSchedulerProber{},
		RootFolders:       []string{tvRoot},
		ReadinessAge:      5 * time.Second,
		SampleMinDuration: 1 * time.Second,
		Clock:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	imported, err := svc.DownloadedEpisodesScan(ctx, epFile, 0)
	if err != nil {
		t.Fatalf("DownloadedEpisodesScan failed: %v", err)
	}
	if imported != 1 {
		t.Fatalf("DownloadedEpisodesScan imported = %d, want 1", imported)
	}
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 1 {
		t.Fatalf("expected 1 imported episode file, got %d", len(efRows))
	}
}

// Finding 10 & Finding 11:
//   - Downgrade protection blocks untracked completed TV downloads that do not upgrade existing files.
//   - Updating tvState.episodesBySeries / episodeFilesByID within a poll cycle ensures a second
//     completed download for the same episode in the SAME poll sees the newly imported file.
func TestTVDowngradeProtectionAndIntraPollStateRefresh(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// Two untracked completed downloads for S01E01 in the SAME poll cycle:
	// First is higher-quality Bluray-1080p, second is lower-quality WEBDL-720p.
	bluraySrc := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-HIGH.mkv")
	web720Src := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-LOW.mkv")
	seedFakeVideoFile(t, bluraySrc, "bluray-1080p-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, web720Src, "webdl-720p-bytes", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(
		download.DownloadItem{
			DownloadID:   "TV-SAME-POLL-1",
			Title:        "Severance.S01E01.1080p.BluRay.x264-HIGH",
			Category:     "tv",
			Protocol:     domain.ProtocolTorrent,
			Status:       download.ItemStatusCompleted,
			TotalSize:    2000,
			OutputPath:   bluraySrc,
			CanMoveFiles: true,
		},
		download.DownloadItem{
			DownloadID:   "TV-SAME-POLL-2",
			Title:        "Severance.S01E01.720p.WEB-DL.x264-LOW",
			Category:     "tv",
			Protocol:     domain.ProtocolTorrent,
			Status:       download.ItemStatusCompleted,
			TotalSize:    1000,
			OutputPath:   web720Src,
			CanMoveFiles: true,
		},
	)

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 1 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=1 Blocked=1", pollRes)
	}

	// Verify episode 1 points to the Bluray-1080p file and was NOT downgraded by the 720p item.
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "Bluray-1080p") {
		t.Fatalf("expected single Bluray-1080p episode file, got %+v", efRows)
	}
	ep1, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil {
		t.Fatalf("GetEpisode ep1: %v", err)
	}
	if !ep1.EpisodeFileID.Valid || ep1.EpisodeFileID.Int64 != efRows[0].ID {
		t.Fatalf("ep1.EpisodeFileID = %+v, want %d", ep1.EpisodeFileID, efRows[0].ID)
	}

	// Verify TV queue item 2 is ImportBlocked with "Not an upgrade".
	foundBlocked := false
	for _, q := range svc.ListTVQueue() {
		if q.ID == "TV-SAME-POLL-2" {
			if q.State != domain.TrackedDownloadStateImportBlocked {
				t.Fatalf("second item state = %q, want import_blocked", q.State)
			}
			if len(q.StatusMessages) == 0 || q.StatusMessages[0].Title != "Not an upgrade" {
				t.Fatalf("second item status messages = %+v, want Not an upgrade", q.StatusMessages)
			}
			foundBlocked = true
		}
	}
	if !foundBlocked {
		t.Fatalf("expected TV-SAME-POLL-2 in TV queue")
	}
}

// Finding 12: Persisted "tv_mediamanagement" overrides "mediamanagement" for TV imports and decisions.
func TestTVMediaManagementSettingOverridesGlobalForTVImportsAndDecisions(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	movieRecycle := filepath.Join(tmp, "movie-recycle")
	tvRecycle := filepath.Join(tmp, "tv-recycle")
	for _, d := range []string{tvRoot, dlDir, movieRecycle, tvRecycle} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Global mediamanagement enables hardlinks, movieRecycle, and preferAndUpgrade for propers.
	globalMM, _ := json.Marshal(map[string]any{
		"copyUsingHardlinks":              true,
		"recycleBin":                      movieRecycle,
		"downloadPropersAndRepacks":       "preferAndUpgrade",
		"enableCompletedDownloadHandling": true,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "mediamanagement",
		ValueJson: string(globalMM),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting mediamanagement: %v", err)
	}

	// tv_mediamanagement overrides: copy (hardlinks=false), tvRecycle, importExtraFiles(.nfo), doNotPrefer propers.
	tvMM, _ := json.Marshal(map[string]any{
		"copyUsingHardlinks":        false,
		"recycleBin":                tvRecycle,
		"importExtraFiles":          true,
		"extraFileExtensions":       "nfo",
		"downloadPropersAndRepacks": "doNotPrefer",
		"seasonPackUpgrade":         "any",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvMM),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting tv_mediamanagement: %v", err)
	}

	pack1 := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-OLD")
	ep1V1 := filepath.Join(pack1, "Severance.S01E01.720p.WEB-DL.x264-OLD.mkv")
	ep1NFO := filepath.Join(pack1, "Severance.S01E01.720p.WEB-DL.x264-OLD.nfo")
	seedFakeVideoFile(t, ep1V1, "ep1-720p-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep1NFO, "<episodedetails/>", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Import v1 via DownloadedEpisodesScan: must copy (not hardlink!) and import .nfo sidecar.
	if _, err := svc.DownloadedEpisodesScan(ctx, pack1, 0); err != nil {
		t.Fatalf("DownloadedEpisodesScan v1: %v", err)
	}
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efRows) != 1 {
		t.Fatalf("expected 1 episode file, got %d (err=%v)", len(efRows), err)
	}
	srcStat, err := os.Stat(ep1V1)
	if err != nil {
		t.Fatalf("stat src %q: %v", ep1V1, err)
	}
	dstStat, err := os.Stat(efRows[0].Path)
	if err != nil {
		t.Fatalf("stat dst %q: %v", efRows[0].Path, err)
	}
	srcSys, ok := srcStat.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected srcStat.Sys() type %T", srcStat.Sys())
	}
	dstSys, ok := dstStat.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected dstStat.Sys() type %T", dstStat.Sys())
	}
	if srcSys.Ino == dstSys.Ino {
		t.Fatalf("expected copy (distinct inodes) because tv_mediamanagement copyUsingHardlinks=false")
	}
	expectedNFO := strings.TrimSuffix(efRows[0].Path, filepath.Ext(efRows[0].Path)) + ".nfo"
	if _, err := os.Stat(expectedNFO); err != nil {
		t.Fatalf("expected .nfo sidecar imported via tv_mediamanagement extraFileExtensions: %v", err)
	}

	// Untracked PROPER of same 720p quality must be BLOCKED because tv_mediamanagement sets doNotPrefer
	// (even though global mediamanagement has preferAndUpgrade).
	properSrc := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.PROPER.x264-GRP.mkv")
	seedFakeVideoFile(t, properSrc, "ep1-720p-proper", now.Add(-2*time.Minute))
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-PROPER-BLOCKED",
		Title:      "Severance.S01E01.720p.WEB-DL.PROPER.x264-GRP",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  1200,
		OutputPath: properSrc,
	})
	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads proper: %v", err)
	}
	if pollRes.Blocked != 1 || pollRes.Imported != 0 {
		t.Fatalf("expected PROPER blocked by tv_mediamanagement doNotPrefer, got %+v", pollRes)
	}

	// Upgrade to 1080p BluRay must recycle old 720p file into tvRecycle (NOT movieRecycle).
	upgradeSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-UPG.mkv")
	seedFakeVideoFile(t, upgradeSrc, "ep1-1080p-bluray", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, upgradeSrc, 0); err != nil {
		t.Fatalf("DownloadedEpisodesScan upgrade: %v", err)
	}
	tvRecycleCount := countFilesRecursive(t, tvRecycle)
	movieRecycleCount := countFilesRecursive(t, movieRecycle)
	if tvRecycleCount != 1 || movieRecycleCount != 0 {
		t.Fatalf("recycle counts: tvRecycle=%d movieRecycle=%d, want 1 and 0", tvRecycleCount, movieRecycleCount)
	}
}

func countFilesRecursive(t *testing.T, dir string) int {
	t.Helper()
	count := 0
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			count++
		}
		return nil
	})
	return count
}

// Finding 13: Forward DownloadedMoviesScanBody.ImportMode to DownloadedMoviesScan.
func TestDownloadedMoviesScanForwardsImportMode(t *testing.T) {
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
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srcFile := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-MOVE.mkv")
	seedFakeVideoFile(t, srcFile, "movie-move-bytes", now.Add(-2*time.Minute))

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{rootDir},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	runner := scheduler.NewCommandRunner(st, svc.EventBus())
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	cmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandDownloadedMoviesScan,
		Body: scheduler.DownloadedMoviesScanBody{
			Path:       srcFile,
			ImportMode: "move",
		},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("EnqueueCommand: %v", err)
	}
	done := waitCommandTerminal(t, runner, cmd.ID)
	if done.Status != domain.CommandStatusCompleted {
		t.Fatalf("command status = %q (%s), want completed", done.Status, done.Message)
	}

	if _, err := os.Stat(srcFile); !os.IsNotExist(err) {
		t.Fatalf("expected source file %q moved away when ImportMode=move, stat err=%v", srcFile, err)
	}
	files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected 1 movie_file imported, got %d (err=%v)", len(files), err)
	}
}

// Finding 14: Close race between claimNextCommand and r.active registration in AbortCommand.
func TestAbortCommandImmediatelyAfterClaimRaceFree(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, t.TempDir())
	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(2))

	runner.RegisterHandler("SlowAbortable", func(hCtx context.Context, _ domain.Command) (string, error) {
		select {
		case <-hCtx.Done():
			return "", hCtx.Err()
		case <-time.After(3 * time.Second):
			return "finished", nil
		}
	})

	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	for i := range 15 {
		cmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
			Name:             "SlowAbortable",
			DeduplicationKey: fmt.Sprintf("abort-race-%d", i),
			Trigger:          domain.CommandTriggerManual,
		})
		if err != nil {
			t.Fatalf("iter %d EnqueueCommand: %v", i, err)
		}
		aborted, err := runner.AbortCommand(ctx, cmd.ID)
		if err != nil {
			t.Fatalf("iter %d AbortCommand: %v", i, err)
		}
		if aborted.Status != domain.CommandStatusAborted {
			t.Fatalf("iter %d AbortCommand returned status %q, want aborted", i, aborted.Status)
		}
	}
}

// Finding 15: Cascade worker wakeups after claiming a command so workers run concurrently.
func TestCommandRunnerExecutesQueuedCommandsConcurrently(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, t.TempDir())
	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(2))

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var bothEntered atomic.Bool

	runner.RegisterHandler("BarrierCmd", func(hCtx context.Context, _ domain.Command) (string, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return "ok", nil
		case <-hCtx.Done():
			return "", hCtx.Err()
		}
	})

	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	// Allow workers to settle onto wakeCh before enqueueing two commands back-to-back.
	time.Sleep(25 * time.Millisecond)

	cmd1, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:             "BarrierCmd",
		DeduplicationKey: "conc-1",
		Trigger:          domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("enqueue cmd1: %v", err)
	}
	cmd2, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:             "BarrierCmd",
		DeduplicationKey: "conc-2",
		Trigger:          domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("enqueue cmd2: %v", err)
	}

	deadline := time.After(2 * time.Second)
	for range 2 {
		select {
		case <-entered:
		case <-deadline:
			close(release)
			t.Fatalf("expected 2 workers to run concurrently, but timed out waiting for second worker")
		}
	}
	bothEntered.Store(true)
	close(release)

	d1 := waitCommandTerminal(t, runner, cmd1.ID)
	d2 := waitCommandTerminal(t, runner, cmd2.ID)
	if !bothEntered.Load() || d1.Status != domain.CommandStatusCompleted || d2.Status != domain.CommandStatusCompleted {
		t.Fatalf("unexpected statuses: d1=%q d2=%q", d1.Status, d2.Status)
	}
}

// Finding 17: Service.Stop cancels and waits for detached post-import subtitle goroutines.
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
	var canceled atomic.Bool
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
			canceled.Store(true)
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

	svc.Stop()
	if !canceled.Load() || !finished.Load() {
		t.Fatalf("expected Stop() to cancel and wait for callback: canceled=%v finished=%v", canceled.Load(), finished.Load())
	}
}

// Finding 18: Verify path containment BEFORE os.MkdirAll in RenameFiles and renameSeriesFiles.
func TestRenameFilesAndSeriesRejectsEscapeBeforeMkdirAll(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	tvRoot := filepath.Join(tmp, "tv")
	outsideDir := filepath.Join(tmp, "outside-escape")
	for _, d := range []string{movieRoot, tvRoot, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Movie: configure naming with a symlinked subdir escaping outside movieRoot.
	movieFile := filepath.Join(movieRow.Path, "Arrival.mkv")
	seedFakeVideoFile(t, movieFile, "movie-bytes", now)
	escapeLink := filepath.Join(movieRow.Path, "EscapeSub")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("Symlink movie: %v", err)
	}
	mfRow, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  "Arrival.mkv",
		Path:          movieFile,
		Size:          11,
		DateAdded:     nowStr,
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}
	namingBytes, _ := json.Marshal(organizer.NamingConfig{
		RenameMovies:        true,
		StandardMovieFormat: "EscapeSub/should-not-create/{Movie Title}",
		MovieFolderFormat:   "{Movie Title} ({Release Year})",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "naming",
		ValueJson: string(namingBytes),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting naming: %v", err)
	}

	// Series: symlinked Season 01 pointing to outsideDir so rename tries to mkdir inside outsideDir.
	epFile := filepath.Join(seriesRow.Path, "Severance.S01E01.mkv")
	seedFakeVideoFile(t, epFile, "ep-bytes", now)
	tvEscapeLink := filepath.Join(seriesRow.Path, "EscapeTV")
	if err := os.Symlink(outsideDir, tvEscapeLink); err != nil {
		t.Fatalf("Symlink tv: %v", err)
	}
	efRow, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      seriesRow.ID,
		SeasonNumber:  1,
		RelativePath:  "Severance.S01E01.mkv",
		Path:          epFile,
		Size:          8,
		DateAdded:     nowStr,
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}
	if err := st.WriteQueries().SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: efRow.ID, Valid: true},
		ID:            epRows[0].ID,
	}); err != nil {
		t.Fatalf("SetEpisodeFileID: %v", err)
	}
	tvNamingBytes, _ := json.Marshal(domain.TVNamingConfig{
		RenameEpisodes:        true,
		StandardEpisodeFormat: "should-not-create-tv/{Series Title} - S{season:00}E{episode:00}",
		SeasonFolderFormat:    "EscapeTV",
		SeriesFolderFormat:    "{Series Title}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(tvNamingBytes),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting tv_naming: %v", err)
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:       st,
		RootFolders: []string{movieRoot, tvRoot},
		Clock:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if _, err := svc.RenameFiles(ctx, movieRow.ID, []int64{mfRow.ID}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("RenameFiles expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "should-not-create")); !os.IsNotExist(err) {
		t.Fatalf("RenameFiles created escaped directory outside root before containment check!")
	}

	if _, err := svc.RenameSeries(ctx, []int64{seriesRow.ID}, []int64{efRow.ID}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("RenameSeries expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "should-not-create-tv")); !os.IsNotExist(err) {
		t.Fatalf("RenameSeries created escaped directory outside root before containment check!")
	}
}

// Finding 19: Persistent warned/blocked downloads must not accumulate duplicate StatusMessages across polls.
func TestTrackedDownloadStatusMessagesDoNotAccumulateAcrossPolls(t *testing.T) {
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
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(
		download.DownloadItem{
			DownloadID: "WARN-PERSIST-1",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-WARN",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusWarning,
			Message:    "Disk space low on download client",
			TotalSize:  1000,
		},
		download.DownloadItem{
			DownloadID: "BLOCKED-PERSIST-2",
			Title:      "Completely.Unknown.Movie.2099.1080p.WEB-DL-UNK",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1000,
			OutputPath: filepath.Join(dlDir, "unknown.mkv"),
		},
	)

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{rootDir},
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	for range 5 {
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatalf("RefreshMonitoredDownloads: %v", err)
		}
	}

	tracked := svc.TrackedDownloads()
	if len(tracked) != 2 {
		t.Fatalf("expected 2 tracked downloads, got %d", len(tracked))
	}
	for _, td := range tracked {
		if len(td.StatusMessages) != 1 {
			t.Fatalf("download %q accumulated %d status messages across 5 polls, want 1: %+v", td.ID, len(td.StatusMessages), td.StatusMessages)
		}
	}
}
