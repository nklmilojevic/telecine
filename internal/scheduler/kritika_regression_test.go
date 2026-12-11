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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func fixedAmpleFreeSpaceProvider(_ string) (int64, error) {
	return 100 << 30, nil // 100 GiB
}

func isSymlinkCapabilityError(err error) bool {
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, os.ErrPermission) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && runtime.GOOS == "windows" {
		// ERROR_INVALID_FUNCTION (1), ERROR_NOT_SUPPORTED (50), ERROR_PRIVILEGE_NOT_HELD (1314)
		if errno == 1 || errno == 50 || errno == 1314 {
			return true
		}
	}
	return false
}

type slowCountingDownloadClient struct {
	mockDownloadClient
	calls       atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	delay       time.Duration
	enteredCh   chan struct{}
	releaseCh   chan struct{}
}

func (c *slowCountingDownloadClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	c.calls.Add(1)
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

	// Part A: Concurrent RefreshMonitoredDownloads calls must be serialized by the poll gate
	// and all three polls must actually execute without error.
	var wg sync.WaitGroup
	pollErrs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, pollErrs[idx] = svc.RefreshMonitoredDownloads(ctx)
		}(i)
	}
	wg.Wait()
	for i, perr := range pollErrs {
		if perr != nil {
			t.Fatalf("poll %d failed: %v", i, perr)
		}
	}
	if got := client.calls.Load(); got != 3 {
		t.Fatalf("GetItems call count = %d, want 3", got)
	}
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

	// Part C: While a full RefreshMonitoredDownloads holds the poll gate, RefreshActiveDownloadsIfStale
	// must skip immediately rather than blocking on the poll gate.
	client.delay = 0
	client.enteredCh = make(chan struct{}, 1)
	client.releaseCh = make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() {
		releaseOnce.Do(func() { close(client.releaseCh) })
	}
	pollDone := make(chan struct{})
	liveDone := make(chan struct{})
	var liveStarted atomic.Bool
	var pollErr error
	go func() {
		defer close(pollDone)
		_, pollErr = svc.RefreshMonitoredDownloads(ctx)
	}()
	t.Cleanup(func() {
		unblock()
		select {
		case <-pollDone:
		case <-time.After(2 * time.Second):
		}
		if liveStarted.Load() {
			select {
			case <-liveDone:
			case <-time.After(2 * time.Second):
			}
		}
	})

	select {
	case <-client.enteredCh:
	case <-pollDone:
		t.Fatalf("full poll exited before entering GetItems (err=%v)", pollErr)
	case <-time.After(2 * time.Second):
		unblock()
		t.Fatalf("timed out waiting for full poll to enter GetItems")
	}

	waitCtx, cancelWait := context.WithCancel(ctx)
	waiting := make(chan error, 1)
	go func() {
		_, err := svc.RefreshMonitoredDownloads(waitCtx)
		waiting <- err
	}()
	cancelWait()
	select {
	case err := <-waiting:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled poll waiting behind full poll = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled poll did not return while full poll held the gate")
	}

	liveStarted.Store(true)
	go func() {
		defer close(liveDone)
		svc.RefreshActiveDownloadsIfStale(ctx, 0)
	}()
	select {
	case <-liveDone:
	case <-time.After(200 * time.Millisecond):
		unblock()
		t.Fatalf("RefreshActiveDownloadsIfStale blocked for >200ms while the poll gate was held")
	}

	unblock()
	select {
	case <-pollDone:
		if pollErr != nil {
			t.Fatalf("full poll failed: %v", pollErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for full poll to complete")
	}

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
			q := r.URL.Query()
			tParam := q.Get("t")
			w.Header().Set("Content-Type", "application/rss+xml")
			if tParam == "tvsearch" {
				_, _ = io.WriteString(w, buildTorznabFeedXML())
				return
			}
			isTargetedMovieSearch := tParam == "movie" && (q.Get("tmdbid") != "" || q.Get("imdbid") != "" || q.Get("q") != "")
			if isTargetedMovieSearch {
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

	snapshotProxyPaths := func() []string {
		proxyPathsMu.Lock()
		defer proxyPathsMu.Unlock()
		return append([]string(nil), proxyPaths...)
	}

	// 1. Movie RSS sync must route untargeted movie feed AND its specific payload through proxy.
	beforeRSSLen := len(snapshotProxyPaths())
	rssRes, err := svc.RssSync(ctx)
	if err != nil {
		t.Fatalf("RssSync: %v", err)
	}
	if rssRes.Grabbed < 1 {
		t.Fatalf("expected RssSync to grab release, got %+v", rssRes)
	}
	rssPaths := snapshotProxyPaths()[beforeRSSLen:]
	var sawMovieRSSFeed, sawMovieRSSPayload bool
	for _, raw := range rssPaths {
		u, perr := url.Parse(raw)
		if perr != nil {
			continue
		}
		q := u.Query()
		if q.Get("t") == "movie" && q.Get("tmdbid") == "" && q.Get("imdbid") == "" && q.Get("q") == "" {
			sawMovieRSSFeed = true
		}
		if u.Path == "/download/movie-rss.torrent" {
			sawMovieRSSPayload = true
		}
	}
	if !sawMovieRSSFeed || !sawMovieRSSPayload {
		t.Fatalf("expected untargeted movie RSS feed and /download/movie-rss.torrent through proxy; got %v", rssPaths)
	}

	// 2. Movie SearchMovies must route the targeted movie query (with tmdbid) through proxy.
	beforeSearchLen := len(snapshotProxyPaths())
	_, err = svc.SearchMovies(ctx, []int64{movieRow.ID}, true)
	if err != nil {
		t.Fatalf("SearchMovies: %v", err)
	}
	searchPaths := snapshotProxyPaths()[beforeSearchLen:]
	sawTargetedMovieSearch := false
	for _, raw := range searchPaths {
		u, perr := url.Parse(raw)
		if perr != nil {
			continue
		}
		q := u.Query()
		if q.Get("t") == "movie" && q.Get("tmdbid") == "329865" {
			sawTargetedMovieSearch = true
			break
		}
	}
	if !sawTargetedMovieSearch {
		t.Fatalf("expected SearchMovies targeted t=movie&tmdbid=329865 query routed through proxy; got %v", searchPaths)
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
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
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
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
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
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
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
	if os.SameFile(srcStat, dstStat) {
		t.Fatalf("expected copy (distinct files) because tv_mediamanagement copyUsingHardlinks=false")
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
	if err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			count++
		}
		return nil
	}); err != nil {
		t.Fatalf("countFilesRecursive(%q): %v", dir, err)
	}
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
	// Findings 14 & 15 (TestAbortCommandImmediatelyAfterClaimRaceFree and
	// TestCommandRunnerExecutesQueuedCommandsConcurrently) live in commands_internal_test.go
	// with deterministic worker/claim synchronization barriers.
}

// Finding 17: Service.Stop cancels (context.Canceled, not timeout) and waits for detached post-import callbacks.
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
		if isSymlinkCapabilityError(err) {
			t.Skipf("symlinks unsupported or unprivileged on this environment: %v", err)
		}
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

// Round-2 P1 #10: Conflicting import modes for the same active DownloadedMoviesScan return ErrCommandConflict.
func TestDownloadedMoviesScanDeduplicationRejectsConflictingImportModes(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, t.TempDir())
	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(1))

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	runner.RegisterHandler(scheduler.CommandDownloadedMoviesScan, func(hCtx context.Context, _ domain.Command) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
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
	defer close(release)

	first, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandDownloadedMoviesScan,
		Body: scheduler.DownloadedMoviesScanBody{
			Path:             "/downloads/Arrival.2016.mkv",
			DownloadClientID: 1,
			ImportMode:       "move",
		},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("enqueue move scan: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for move scan to start")
	}

	// Same normalized mode deduplicates to the active command.
	sameMode, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandDownloadedMoviesScan,
		Body: scheduler.DownloadedMoviesScanBody{
			Path:             "/downloads/Arrival.2016.mkv",
			DownloadClientID: 1,
			ImportMode:       "MOVE",
		},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("same-mode dedup failed: %v", err)
	}
	if sameMode.ID != first.ID {
		t.Fatalf("same-mode enqueue returned ID %d, want deduped %d", sameMode.ID, first.ID)
	}

	// Conflicting mode ("copy" while "move" is active) must return ErrCommandConflict.
	if _, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandDownloadedMoviesScan,
		Body: scheduler.DownloadedMoviesScanBody{
			Path:             "/downloads/Arrival.2016.mkv",
			DownloadClientID: 1,
			ImportMode:       "copy",
		},
		Trigger: domain.CommandTriggerManual,
	}); !errors.Is(err, scheduler.ErrCommandConflict) {
		t.Fatalf("conflicting copy enqueue error = %v, want ErrCommandConflict", err)
	}
}

// Round-2 P1 #12: Retain alternate indexers with same infohash/GUID until movie grab succeeds.
func TestMovieRSSAndSearchFallbackToAlternateIndexerOnGrabFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	sharedHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var primaryURL, backupURL string
	var primaryDownloads, backupDownloads atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			primaryDownloads.Add(1)
			http.Error(w, "download broken", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, buildTorznabFeedXML(
			torznabItemXML(
				"Arrival.2016.1080p.WEB-DL.x264-SHARED",
				"guid-shared-1",
				primaryURL+"/download/fail.torrent",
				2<<30,
				sharedHash,
				329865,
				50,
			),
		))
	}))
	defer primarySrv.Close()
	primaryURL = primarySrv.URL

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			backupDownloads.Add(1)
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test.org4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, buildTorznabFeedXML(
			torznabItemXML(
				"Arrival.2016.1080p.WEB-DL.x264-SHARED",
				"guid-shared-1",
				backupURL+"/download/ok.torrent",
				2<<30,
				sharedHash,
				329865,
				20,
			),
		))
	}))
	defer backupSrv.Close()
	backupURL = backupSrv.URL

	// Primary has higher priority (lower number) and more seeders, so Hub prefers it first.
	seedTorznabIndexer(t, st, "primary-failing", primaryURL, 1)
	seedTorznabIndexer(t, st, "backup-working", backupURL, 50)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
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
		t.Fatalf("RssSync Grabbed = %d, want 1 via backup indexer (errors=%v)", rssRes.Grabbed, rssRes.GrabErrors)
	}
	if primaryDownloads.Load() < 1 || backupDownloads.Load() != 1 {
		t.Fatalf("RssSync downloads primary=%d backup=%d, want >=1 and 1", primaryDownloads.Load(), backupDownloads.Load())
	}

	// Clear tracked queue and verify SearchMovies also falls back to backup indexer.
	svc2, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService 2: %v", err)
	}
	primaryBeforeSearch := primaryDownloads.Load()
	grabbed, err := svc2.SearchMovies(ctx, []int64{movieRow.ID}, true)
	if err != nil {
		t.Fatalf("SearchMovies: %v", err)
	}
	if grabbed != 1 {
		t.Fatalf("SearchMovies grabbed = %d, want 1 via backup indexer", grabbed)
	}
	if primaryDownloads.Load() <= primaryBeforeSearch {
		t.Fatalf("expected SearchMovies to try primary indexer before backup fallback: primary before=%d after=%d", primaryBeforeSearch, primaryDownloads.Load())
	}
	if backupDownloads.Load() != 2 {
		t.Fatalf("expected backup download count = 2 after SearchMovies, got %d", backupDownloads.Load())
	}
}

// Round-2 P1 #13 & #16: Fail closed when indexer proxy lookup fails in SearchMovies, GrabRelease,
// and GrabEpisodeRelease (while synthetic grabs without known indexer ID stay independent).
func TestMalformedIndexerProxyFailsClosedForMovieAndTVOperations(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	tvRoot := filepath.Join(tmp, "tv")
	for _, d := range []string{movieRoot, tvRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	var directHits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	idxID := seedTorznabIndexer(t, st, "real-indexer", backend.URL, 25)
	// Insert malformed proxy settings JSON so loadIndexerProxies fails.
	if _, err := st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindHTTP),
		Name:         "corrupt-proxy",
		SettingsJson: `{not-valid-json`,
		TagsJson:     "[]",
	}); err != nil {
		t.Fatalf("CreateIndexerProxy: %v", err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if _, err := svc.SearchMovies(ctx, []int64{movieRow.ID}, true); err == nil {
		t.Fatalf("SearchMovies expected error on malformed proxy row")
	}
	if _, err := svc.GrabRelease(ctx, domain.Movie{ID: movieRow.ID, Title: movieRow.Title, Year: int(movieRow.Year)}, domain.ReleaseInfo{
		IndexerID:   idxID,
		Indexer:     "real-indexer",
		Title:       "Arrival.2016.1080p.WEB-DL-PROXYFAIL",
		DownloadURL: backend.URL + "/download/m.torrent",
		Protocol:    domain.ProtocolTorrent,
	}); err == nil {
		t.Fatalf("GrabRelease expected error on malformed proxy row for known indexer")
	}
	if _, err := svc.GrabEpisodeRelease(
		ctx,
		domain.Series{ID: seriesRow.ID, Title: seriesRow.Title, Year: int(seriesRow.Year)},
		[]domain.Episode{{ID: epRows[0].ID, SeriesID: seriesRow.ID, SeasonNumber: 1, EpisodeNumber: 1}},
		domain.ReleaseInfo{
			IndexerID:   idxID,
			Indexer:     "real-indexer",
			Title:       "Severance.S01E01.1080p.WEB-DL-PROXYFAIL",
			DownloadURL: backend.URL + "/download/tv.torrent",
			Protocol:    domain.ProtocolTorrent,
		},
	); err == nil {
		t.Fatalf("GrabEpisodeRelease expected error on malformed proxy row for known indexer")
	}
	if directHits.Load() != 0 {
		t.Fatalf("expected 0 direct backend requests when proxy lookup failed, got %d", directHits.Load())
	}

	// Synthetic grabs (unknown IndexerID=0 with magnetUrl) remain independent of proxy lookup.
	if _, err := svc.GrabRelease(ctx, domain.Movie{ID: movieRow.ID, Title: movieRow.Title, Year: int(movieRow.Year)}, domain.ReleaseInfo{
		Title:     "Arrival.2016.1080p.WEB-DL-SYNTH",
		MagnetURL: "magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Protocol:  domain.ProtocolTorrent,
	}); err != nil {
		t.Fatalf("synthetic GrabRelease failed: %v", err)
	}
	if _, err := svc.GrabEpisodeRelease(
		ctx,
		domain.Series{ID: seriesRow.ID, Title: seriesRow.Title, Year: int(seriesRow.Year)},
		[]domain.Episode{{ID: epRows[0].ID, SeriesID: seriesRow.ID, SeasonNumber: 1, EpisodeNumber: 1}},
		domain.ReleaseInfo{
			Title:     "Severance.S01E01.1080p.WEB-DL-SYNTH",
			MagnetURL: "magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc",
			Protocol:  domain.ProtocolTorrent,
		},
	); err != nil {
		t.Fatalf("synthetic GrabEpisodeRelease failed: %v", err)
	}
}

// The Sonarr recycle-bin default is empty, independent of the Radarr configuration.
// Before TV had its own recycle bin setting, TV imports used the shared one.
// An install that never saved the TV setting keeps recycling there after the
// upgrade; an explicitly saved empty TV setting disables recycling.
func TestTVRecycleBinInheritsSharedUntilExplicitlyCleared(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	globalRecycle := filepath.Join(tmp, "global-recycle")
	for _, d := range []string{tvRoot, dlDir, globalRecycle} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, _, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	globalMM, _ := json.Marshal(map[string]any{"recycleBin": globalRecycle})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "mediamanagement",
		ValueJson: string(globalMM),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Absent recycleBin in tv_mediamanagement uses the Sonarr default.
	tvAbsent, _ := json.Marshal(map[string]any{"copyUsingHardlinks": false})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvAbsent),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	ep1V1 := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-V1.mkv")
	ep1V2 := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-V2.mkv")
	seedFakeVideoFile(t, ep1V1, "v1", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep1V2, "v2", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, ep1V1, 0); err != nil {
		t.Fatalf("import ep1V1: %v", err)
	}
	ep1Before, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil || !ep1Before.EpisodeFileID.Valid {
		t.Fatalf("expected E01 imported before upgrade: row=%+v err=%v", ep1Before, err)
	}
	if _, err := svc.DownloadedEpisodesScan(ctx, ep1V2, 0); err != nil {
		t.Fatalf("upgrade ep1V2: %v", err)
	}
	ep1After, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil || !ep1After.EpisodeFileID.Valid || ep1After.EpisodeFileID == ep1Before.EpisodeFileID {
		t.Fatalf("expected E01 linked to a new file: before=%+v after=%+v err=%v", ep1Before.EpisodeFileID, ep1After.EpisodeFileID, err)
	}
	if got := countFilesRecursive(t, globalRecycle); got != 1 {
		t.Fatalf("absent tv recycleBin should keep the shared recycle bin: got %d recycled files, want 1", got)
	}

	// 2. Explicit empty recycleBin "" in tv_mediamanagement disables recycling.
	tvEmpty, _ := json.Marshal(map[string]any{"recycleBin": ""})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvEmpty),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	ep2V1 := filepath.Join(dlDir, "Severance.S01E02.720p.WEB-DL.x264-V1.mkv")
	ep2V2 := filepath.Join(dlDir, "Severance.S01E02.1080p.BluRay.x264-V2.mkv")
	seedFakeVideoFile(t, ep2V1, "e2v1", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep2V2, "e2v2", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, ep2V1, 0); err != nil {
		t.Fatalf("import ep2V1: %v", err)
	}
	ep2Before, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
	if err != nil || !ep2Before.EpisodeFileID.Valid {
		t.Fatalf("expected E02 imported before upgrade: row=%+v err=%v", ep2Before, err)
	}
	ef2Before, err := st.ReadQueries().GetEpisodeFile(ctx, ep2Before.EpisodeFileID.Int64)
	if err != nil {
		t.Fatalf("GetEpisodeFile E02 before: %v", err)
	}
	if !strings.Contains(ef2Before.QualityJson, "WEBDL-720p") {
		t.Fatalf("expected E02 initial quality WEBDL-720p, got %s", ef2Before.QualityJson)
	}
	if _, err := svc.DownloadedEpisodesScan(ctx, ep2V2, 0); err != nil {
		t.Fatalf("upgrade ep2V2: %v", err)
	}
	ep2After, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
	if err != nil || !ep2After.EpisodeFileID.Valid {
		t.Fatalf("expected E02 linked after upgrade: row=%+v err=%v", ep2After, err)
	}
	if ep2After.EpisodeFileID.Int64 == ep2Before.EpisodeFileID.Int64 {
		t.Fatalf("expected E02 episode file ID to change after upgrade (stayed %d)", ep2After.EpisodeFileID.Int64)
	}
	ef2After, err := st.ReadQueries().GetEpisodeFile(ctx, ep2After.EpisodeFileID.Int64)
	if err != nil {
		t.Fatalf("GetEpisodeFile E02 after: %v", err)
	}
	if !strings.Contains(ef2After.QualityJson, "Bluray-1080p") {
		t.Fatalf("expected E02 upgraded quality Bluray-1080p, got %s", ef2After.QualityJson)
	}
	if _, statErr := os.Stat(ef2Before.Path); !os.IsNotExist(statErr) {
		t.Fatalf("expected replaced E02 file %q deleted from disk, stat err=%v", ef2Before.Path, statErr)
	}
	if _, statErr := os.Stat(ef2After.Path); statErr != nil {
		t.Fatalf("expected upgraded E02 file %q present on disk: %v", ef2After.Path, statErr)
	}
	if got := countFilesRecursive(t, globalRecycle); got != 1 {
		t.Fatalf("explicit empty tv recycleBin should disable recycling: globalRecycle count = %d, want only the earlier 1", got)
	}
}

// Round-2 P1 #15: Repeated message-less warnings retain warning severity across polls.
func TestRepeatedMessagelessClientWarningRetainsWarningStatus(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "WARN-EMPTY-MSG",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-EMPTYWARN",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusWarning,
		Message:    "",
		TotalSize:  1000,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{rootDir},
		Clock:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	for poll := 1; poll <= 2; poll++ {
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatalf("poll %d: %v", poll, err)
		}
		tracked := svc.TrackedDownloads()
		if len(tracked) != 1 {
			t.Fatalf("poll %d tracked len = %d, want 1", poll, len(tracked))
		}
		if tracked[0].State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("poll %d state = %q, want import_blocked", poll, tracked[0].State)
		}
		if tracked[0].Status != domain.TrackedDownloadStatusWarning {
			t.Fatalf("poll %d status = %q, want warning", poll, tracked[0].Status)
		}
	}

	dlClient.setItems(download.DownloadItem{
		DownloadID: "WARN-EMPTY-MSG",
		Status:     download.ItemStatusDownloading,
		Protocol:   domain.ProtocolTorrent,
	})
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	tracked := svc.TrackedDownloads()
	if len(tracked) != 1 || tracked[0].State != domain.TrackedDownloadStateDownloading || tracked[0].Status != domain.TrackedDownloadStatusOk || len(tracked[0].StatusMessages) != 0 {
		t.Fatalf("queue after client resumed downloading = %+v", tracked)
	}
}

// Round-2 P1 #17 & #19:
//   - Misleading download client title (1080p BluRay) whose actual episode filename is 720p WEB-DL
//     must be rejected against existing 1080p BluRay before transfer.
//   - Ordinary multi-episode file (S01E01E02) under seasonPackUpgrade=any must NOT replace
//     higher-quality E01 even when E02 is missing.
func TestTVExternalUpgradeEvaluatesActualEpisodeFilesAndRejectsMultiEpisodePackException(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)
	tvMM, _ := json.Marshal(map[string]any{"seasonPackUpgrade": "any"})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvMM),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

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
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Seed E01 with 1080p WEB-DL (below the Bluray-1080p profile cutoff) so the advertised
	// 1080p BluRay client title would qualify as an upgrade while the actual 720p WEB-DL file
	// on disk is a downgrade. E02 remains missing.
	ep1Existing := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-EXISTING.mkv")
	seedFakeVideoFile(t, ep1Existing, "ep1-webdl-1080p", now.Add(-2*time.Minute))
	if _, err := svc.DownloadedEpisodesScan(ctx, ep1Existing, 0); err != nil {
		t.Fatalf("seed ep1Existing: %v", err)
	}

	// Case 1 (#17): Client title advertises 1080p BluRay (an upgrade over WEBDL-1080p),
	// while the actual filename inside is 720p WEB-DL (a downgrade).
	misleadingDir := filepath.Join(dlDir, "Severance.S01E01.1080p.BluRay.x264-FAKE")
	actualLowFile := filepath.Join(misleadingDir, "Severance.S01E01.720p.WEB-DL.x264-ACTUAL.mkv")
	seedFakeVideoFile(t, actualLowFile, "actual-720p", now.Add(-2*time.Minute))

	// Case 2 (#19): Double episode S01E01E02 (not FullSeason) in 720p WEB-DL while E02 is missing.
	doubleEpFile := filepath.Join(dlDir, "Severance.S01E01E02.720p.WEB-DL.x264-DBL.mkv")
	seedFakeVideoFile(t, doubleEpFile, "double-720p", now.Add(-2*time.Minute))

	dlClient.setItems(
		download.DownloadItem{
			DownloadID: "TV-MISLEADING-1",
			Title:      "Severance.S01E01.1080p.BluRay.x264-FAKE",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1500,
			OutputPath: misleadingDir,
		},
		download.DownloadItem{
			DownloadID: "TV-DOUBLE-EP-2",
			Title:      "Severance.S01E01E02.720p.WEB-DL.x264-DBL",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1500,
			OutputPath: doubleEpFile,
		},
	)

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 2 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=2", pollRes)
	}

	gotNotUpgrade := map[string]bool{}
	for _, q := range svc.ListTVQueue() {
		if q.ID != "TV-MISLEADING-1" && q.ID != "TV-DOUBLE-EP-2" {
			continue
		}
		for _, sm := range q.StatusMessages {
			if strings.Contains(sm.Title, "Not an upgrade") {
				gotNotUpgrade[q.ID] = true
			}
		}
	}
	for _, id := range []string{"TV-MISLEADING-1", "TV-DOUBLE-EP-2"} {
		if !gotNotUpgrade[id] {
			t.Fatalf("expected %s to be blocked with a 'Not an upgrade' status message, queue=%+v", id, svc.ListTVQueue())
		}
	}

	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "WEBDL-1080p") {
		t.Fatalf("expected original WEBDL-1080p untouched, got %+v", efRows)
	}
}

// Round-2 P1 #18: Partial failure in a multi-file pack refreshes tvState so a subsequent lower-quality
// completion in the same poll cycle cannot downgrade the already-committed episode.
func TestTVPartialPackImportErrorRefreshesStateBeforeLaterPollItem(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	packDir := filepath.Join(dlDir, "Severance.S01.1080p.BluRay-PARTIAL")
	ep1High := filepath.Join(packDir, "Severance.S01E01.1080p.BluRay.x264-HIGH.mkv")
	ep2High := filepath.Join(packDir, "Severance.S01E02.1080p.BluRay.x264-HIGH.mkv")
	seedFakeVideoFile(t, ep1High, "ep1-bluray", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep2High, "ep2-bluray", now.Add(-2*time.Minute))

	ep1Low := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-LOW.mkv")
	seedFakeVideoFile(t, ep1Low, "ep1-720p", now.Add(-2*time.Minute))

	// Fail DB history insert ONLY on ep2 so ep1 commits and then the pack returns an error.
	if _, err := st.WriterDB().ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_ep2_partial_poll BEFORE INSERT ON history
		WHEN NEW.episode_id = %d
		BEGIN
			SELECT RAISE(ABORT, 'simulated ep2 failure');
		END;
	`, epRows[1].ID)); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(
		download.DownloadItem{
			DownloadID: "TV-PARTIAL-PACK",
			Title:      "Severance.S01.1080p.BluRay-PARTIAL",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  4000,
			OutputPath: packDir,
		},
		download.DownloadItem{
			DownloadID: "TV-LOWER-AFTER-PARTIAL",
			Title:      "Severance.S01E01.720p.WEB-DL.x264-LOW",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1000,
			OutputPath: ep1Low,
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
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 2 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=2", pollRes)
	}

	// E01 must retain its committed Bluray-1080p file and NOT be downgraded by item 2.
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "Bluray-1080p") {
		t.Fatalf("expected committed Bluray-1080p preserved, got %+v", efRows)
	}
	foundNotUpgrade := false
	for _, q := range svc.ListTVQueue() {
		if q.ID == "TV-LOWER-AFTER-PARTIAL" && len(q.StatusMessages) > 0 && q.StatusMessages[0].Title == "Not an upgrade" {
			foundNotUpgrade = true
		}
	}
	if !foundNotUpgrade {
		t.Fatalf("expected TV-LOWER-AFTER-PARTIAL blocked with 'Not an upgrade', queue=%+v", svc.ListTVQueue())
	}
}

// Round-2 P1 #20: Wire per-series free space into TV scheduler evaluation and honor explicit zero reserve.
func TestTVFreeSpaceLimitRejectsInsufficientSpaceAndHonorsZeroReserve(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	const releaseSize = int64(50 * 1024 * 1024) // 50 MiB
	var backendURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test.org4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-SPACE</title>
  <guid>guid-space-1</guid>
  <enclosure url="%s/download/space.torrent" length="%d" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="1"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="dddddddddddddddddddddddddddddddddddddddd"/>
</item>
</channel></rss>`, backendURL, releaseSize))
	}))
	defer backend.Close()
	backendURL = backend.URL
	seedTorznabIndexer(t, st, "space-idx", backendURL, 25)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	// Start with 60 MiB available (< 50 MiB release + 100 MiB default reserve,
	// >= 50 MiB release + 0 MiB reserve) and verify the probe targets seriesRow.Path.
	var availBytes atomic.Int64
	availBytes.Store(60 * 1024 * 1024)
	var (
		probedMu    sync.Mutex
		probedPaths []string
	)
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			RootFolders: []string{tvRoot},
			Clock:       func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(path string) (int64, error) {
			probedMu.Lock()
			probedPaths = append(probedPaths, path)
			probedMu.Unlock()
			return availBytes.Load(), nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default 100 MiB reserve with 60 MiB available for a 50 MiB release: remaining (10 MiB) < 100 MiB -> rejected.
	grabbed, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries default reserve: %v", err)
	}
	if grabbed != 0 {
		t.Fatalf("expected 0 grabs with default 100 MiB reserve and 60 MiB free for 50 MiB release, got %d", grabbed)
	}
	probedMu.Lock()
	gotPaths := append([]string(nil), probedPaths...)
	probedMu.Unlock()
	wantSeriesPath := filepath.Clean(seriesRow.Path)
	if len(gotPaths) == 0 {
		t.Fatalf("expected free-space provider to be invoked for series %q", wantSeriesPath)
	}
	for _, p := range gotPaths {
		if p != wantSeriesPath {
			t.Fatalf("free-space probe path = %q, want selected series path %q", p, wantSeriesPath)
		}
	}

	// 2. Explicit zero reserve (minimumFreeSpaceWhenImporting=0) must STILL reject when available
	// space is below releaseSize (distinguishing zero reserve from skipping the space check),
	// then approve once 60 MiB is restored (remaining 10 MiB >= 0).
	tvZeroReserve, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenImporting": false,
		"minimumFreeSpaceWhenImporting":   0,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvZeroReserve),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	availBytes.Store(releaseSize - 1024*1024) // 49 MiB < 50 MiB release
	grabbedTooSmall, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries zero reserve insufficient space: %v", err)
	}
	if grabbedTooSmall != 0 {
		t.Fatalf("expected 0 grabs with explicit zero reserve when available (%d) < releaseSize (%d), got %d", availBytes.Load(), releaseSize, grabbedTooSmall)
	}

	availBytes.Store(60 * 1024 * 1024)
	grabbedZero, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries zero reserve: %v", err)
	}
	if grabbedZero != 1 {
		t.Fatalf("expected 1 grab with explicit zero reserve and 60 MiB free for 50 MiB release, got %d (reason=%s)", grabbedZero, decision.RejectionMinimumFreeSpace)
	}
}

func TestTVDownloadBlocksOverlappingCandidatesInSameDirectory(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	overlapDir := filepath.Join(dlDir, "Severance.S01E01.DualQuality")
	hiFile := filepath.Join(overlapDir, "A-Severance.S01E01.1080p.WEB-DL.x264-HI.mkv")
	loFile := filepath.Join(overlapDir, "Z-Severance.S01E01.720p.HDTV.x264-LO.mkv")
	seedFakeVideoFile(t, hiFile, "ep1-1080p-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, loFile, "ep1-720p-bytes", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-OVERLAP-1",
		Title:      "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  2000,
		OutputPath: overlapDir,
	})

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
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1", pollRes)
	}

	tvQueue := svc.ListTVQueue()
	foundOverlapMsg := false
	for _, q := range tvQueue {
		if q.ID != "TV-OVERLAP-1" {
			continue
		}
		if q.State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("TV-OVERLAP-1 state = %q, want import_blocked", q.State)
		}
		for _, sm := range q.StatusMessages {
			if sm.Title == "Import blocked" {
				for _, m := range sm.Messages {
					if strings.Contains(m, importer.ErrAmbiguousEpisodeCandidates.Error()) {
						foundOverlapMsg = true
					}
				}
			}
		}
	}
	if !foundOverlapMsg {
		t.Fatalf("expected TV-OVERLAP-1 Import blocked message containing %q, got queue=%+v", importer.ErrAmbiguousEpisodeCandidates.Error(), tvQueue)
	}

	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 0 {
		t.Fatalf("expected 0 episode_files imported for overlapping download, got %d", len(efRows))
	}
	ep1, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ep1.EpisodeFileID.Valid {
		t.Fatalf("expected episode 1 unlinked after blocked overlapping download, got %+v", ep1.EpisodeFileID)
	}
}

func TestTVSeasonPackAnyModeRejectsDisallowedQualityReplacement(t *testing.T) {
	cases := []struct {
		name         string
		sdtvAllowed  bool
		wantImported int
		wantBlocked  int
	}{
		{
			name:         "disallowed SDTV rejects mixed pack",
			sdtvAllowed:  false,
			wantImported: 0,
			wantBlocked:  1,
		},
		{
			name:         "allowed SDTV control imports mixed pack under any mode",
			sdtvAllowed:  true,
			wantImported: 1,
			wantBlocked:  0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			tvRoot := filepath.Join(tmp, "tv")
			dlDir := filepath.Join(tmp, "downloads")
			for _, d := range []string{tvRoot, dlDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			st := openTestStore(t, tmp)
			qpRow, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
			dlRow := seedMockDownloadClientRow(t, st, "qbit")

			// Preserve quality order (SDTV < WEBDL-720p < WEBDL-1080p) and vary only SDTV Allowed.
			itemsJSON, err := json.Marshal([]domain.QualityProfileItem{
				{Quality: &domain.QualitySDTV, Allowed: tc.sdtvAllowed},
				{Quality: &domain.QualityWEBDL720p, Allowed: true},
				{Quality: &domain.QualityWEBDL1080p, Allowed: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.WriteQueries().UpdateQualityProfile(ctx, sqlc.UpdateQualityProfileParams{
				ID:                    qpRow.ID,
				Name:                  qpRow.Name,
				UpgradeAllowed:        1,
				Cutoff:                int64(domain.QualityWEBDL1080p.ID),
				ItemsJson:             string(itemsJSON),
				FormatItemsJson:       "[]",
				MinFormatScore:        0,
				CutoffFormatScore:     0,
				MinUpgradeFormatScore: 1,
				LanguageID:            1,
			}); err != nil {
				t.Fatalf("UpdateQualityProfile: %v", err)
			}

			now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
			nowStr := now.Format(time.RFC3339)
			tvMM, _ := json.Marshal(map[string]any{"seasonPackUpgrade": "any"})
			if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
				Key:       "tv_mediamanagement",
				ValueJson: string(tvMM),
				UpdatedAt: nowStr,
			}); err != nil {
				t.Fatal(err)
			}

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
			}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
			if err != nil {
				t.Fatal(err)
			}

			// Seed E01 with allowed 720p WEB-DL; E02 remains missing.
			ep1Orig := filepath.Join(dlDir, "Severance.S01E01.720p.WEB-DL.x264-ORIG.mkv")
			seedFakeVideoFile(t, ep1Orig, "ep1-720p-orig", now.Add(-2*time.Minute))
			if _, err := svc.DownloadedEpisodesScan(ctx, ep1Orig, 0); err != nil {
				t.Fatalf("seed ep1Orig: %v", err)
			}

			// External season pack: E01 is SDTV (below WEBDL-720p), E02 fills the missing episode in 1080p WEB-DL.
			packDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL.x264-MIXED")
			seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E01.SDTV.x264-BAD.mkv"), "ep1-sdtv-bad", now.Add(-2*time.Minute))
			seedFakeVideoFile(t, filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-GOOD.mkv"), "ep2-1080p-good", now.Add(-2*time.Minute))

			dlClient.setItems(download.DownloadItem{
				DownloadID: "TV-MIXED-PACK-1",
				Title:      "Severance.S01.1080p.WEB-DL.x264-MIXED",
				Category:   "tv",
				Protocol:   domain.ProtocolTorrent,
				Status:     download.ItemStatusCompleted,
				TotalSize:  2000,
				OutputPath: packDir,
			})

			pollRes, err := svc.RefreshMonitoredDownloads(ctx)
			if err != nil {
				t.Fatalf("RefreshMonitoredDownloads: %v", err)
			}
			if pollRes.Imported != tc.wantImported || pollRes.Blocked != tc.wantBlocked {
				t.Fatalf("pollRes = %+v, want Imported=%d Blocked=%d (queue=%+v)", pollRes, tc.wantImported, tc.wantBlocked, svc.ListTVQueue())
			}

			efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
			if err != nil {
				t.Fatal(err)
			}
			ep2, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
			if err != nil {
				t.Fatal(err)
			}

			if !tc.sdtvAllowed {
				if len(efRows) != 1 || !strings.Contains(efRows[0].QualityJson, "WEBDL-720p") {
					t.Fatalf("expected only original WEBDL-720p intact, got %+v", efRows)
				}
				if ep2.EpisodeFileID.Valid {
					t.Fatalf("expected E02 not imported when pack rejected for disallowed E01 replacement")
				}
			} else {
				if len(efRows) != 2 {
					t.Fatalf("expected both E01 and E02 imported in allowed SDTV control, got %d files (%+v)", len(efRows), efRows)
				}
				if !ep2.EpisodeFileID.Valid {
					t.Fatalf("expected E02 linked after allowed mixed-pack import")
				}
				ep1, err := st.ReadQueries().GetEpisode(ctx, epRows[0].ID)
				if err != nil {
					t.Fatalf("GetEpisode E01: %v", err)
				}
				if !ep1.EpisodeFileID.Valid {
					t.Fatalf("expected E01 linked to an episode file after allowed mixed-pack import")
				}
				ep1File, err := st.ReadQueries().GetEpisodeFile(ctx, ep1.EpisodeFileID.Int64)
				if err != nil {
					t.Fatalf("GetEpisodeFile E01: %v", err)
				}
				if !strings.Contains(ep1File.QualityJson, "SDTV") {
					t.Fatalf("expected E01 replaced with SDTV quality, got %s", ep1File.QualityJson)
				}
			}
		})
	}
}

func TestTVSearchUsesGrabFreeSpaceSwitchSeparatelyFromImportSwitch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	const releaseSize = 50 * 1024 * 1024 // 50 MiB
	var backendURL string
	var guidSeq atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test/ann4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
			return
		}
		n := guidSeq.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-GRABSW%d</title>
  <guid>guid-grabsw-%d</guid>
  <enclosure url="%s/download/grabsw-%d.torrent" length="%d" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="1"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="%040d"/>
</item>
</channel></rss>`, n, n, backendURL, n, releaseSize, n)
	}))
	defer backend.Close()
	backendURL = backend.URL
	seedTorznabIndexer(t, st, "grabsw-idx", backendURL, 25)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	// Only 10 MiB free (< 50 MiB release size).
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			RootFolders: []string{tvRoot},
			Clock:       func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			return 10 * 1024 * 1024, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Combination 1: skipFreeSpaceCheckWhenGrabbing=false, skipFreeSpaceCheckWhenImporting=true
	// -> grab-time check is ENABLED, so low space must REJECT the grab.
	cfgRejectGrab, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenGrabbing":  false,
		"skipFreeSpaceCheckWhenImporting": true,
		"minimumFreeSpaceWhenImporting":   100,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(cfgRejectGrab),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	grabbed1, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries (grab=false, import=true): %v", err)
	}
	if grabbed1 != 0 {
		t.Fatalf("expected 0 grabs when skipFreeSpaceCheckWhenGrabbing=false and skipFreeSpaceCheckWhenImporting=true, got %d", grabbed1)
	}

	// Combination 2: skipFreeSpaceCheckWhenGrabbing=true, skipFreeSpaceCheckWhenImporting=false
	// -> grab-time check is SKIPPED, so low space must APPROVE the grab.
	cfgAllowGrab, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenGrabbing":  true,
		"skipFreeSpaceCheckWhenImporting": false,
		"minimumFreeSpaceWhenImporting":   100,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(cfgAllowGrab),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	grabbed2, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries (grab=true, import=false): %v", err)
	}
	if grabbed2 != 1 {
		t.Fatalf("expected 1 grab when skipFreeSpaceCheckWhenGrabbing=true and skipFreeSpaceCheckWhenImporting=false, got %d", grabbed2)
	}
}

func TestDownloadedScansPreserveExactLocalPaths(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("DownloadedMoviesScan_whitespace_in_relative_dir", func(t *testing.T) {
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

		relDirName := " Arrival.2016.1080p.WEB-DL.x264-LEADSPACE"
		if runtime.GOOS != "windows" {
			relDirName += " "
		}
		srcFile := filepath.Join(dlDir, relDirName, "Arrival.2016.1080p.WEB-DL.x264-LEADSPACE.mkv")
		seedFakeVideoFile(t, srcFile, "movie-leading-space-bytes", now.Add(-2*time.Minute))

		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:               st,
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{rootDir},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}

		t.Chdir(dlDir)
		imported, err := svc.DownloadedMoviesScan(ctx, relDirName, 0, "copy")
		if err != nil {
			t.Fatalf("DownloadedMoviesScan(%q): %v", relDirName, err)
		}
		if imported != 1 {
			t.Fatalf("DownloadedMoviesScan imported = %d, want 1", imported)
		}
		files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
		if err != nil || len(files) != 1 {
			t.Fatalf("expected 1 movie_file imported, got %d (err=%v)", len(files), err)
		}
		if got, err := os.ReadFile(files[0].Path); err != nil || string(got) != "movie-leading-space-bytes" {
			t.Fatalf("imported file contents = %q, %v", got, err)
		}
	})

	t.Run("DownloadedEpisodesScan_whitespace_in_relative_dir", func(t *testing.T) {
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
		_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)

		relDirName := " Severance.S01E01.1080p.WEB-DL.x264-LEADSPACE"
		if runtime.GOOS != "windows" {
			relDirName += " "
		}
		srcFile := filepath.Join(dlDir, relDirName, "Severance.S01E01.1080p.WEB-DL.x264-LEADSPACE.mkv")
		seedFakeVideoFile(t, srcFile, "episode-leading-space-bytes", now.Add(-2*time.Minute))

		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:               st,
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}

		t.Chdir(dlDir)
		imported, err := svc.DownloadedEpisodesScan(ctx, relDirName, 0, "copy")
		if err != nil {
			t.Fatalf("DownloadedEpisodesScan(%q): %v", relDirName, err)
		}
		if imported != 1 {
			t.Fatalf("DownloadedEpisodesScan imported = %d, want 1", imported)
		}
		efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
		if err != nil || len(efRows) != 1 {
			t.Fatalf("expected 1 episode_file imported, got %d (err=%v)", len(efRows), err)
		}
		if got, err := os.ReadFile(efRows[0].Path); err != nil || string(got) != "episode-leading-space-bytes" {
			t.Fatalf("imported file contents = %q, %v", got, err)
		}
	})
}

func TestSceneNumberCollisionGrabAndImportOnlyApprovedEpisode(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	tvRoot := filepath.Join(base, "tv")
	dlDir := filepath.Join(base, "downloads")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, base)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)

	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       tvRoot,
		Accessible: 1,
		FreeSpace:  sql.NullInt64{Int64: 100 << 30, Valid: true},
		CreatedAt:  nowStr,
		MediaType:  string(domain.MediaTypeSeries),
	}); err != nil {
		t.Fatalf("CreateRootFolderWithMediaType: %v", err)
	}
	itemsJSON, err := json.Marshal([]domain.QualityProfileItem{
		{Quality: &domain.QualityWEBDL1080p, Allowed: true},
		{Quality: &domain.QualityBluray1080p, Allowed: true},
	})
	if err != nil {
		t.Fatalf("marshal profile items: %v", err)
	}
	qpRow, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV-1080p",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             string(itemsJSON),
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType: %v", err)
	}

	seriesDir := filepath.Join(tvRoot, "Scene Show")
	if err := os.MkdirAll(filepath.Join(seriesDir, "Season 01"), 0o755); err != nil {
		t.Fatal(err)
	}
	seriesRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             987654,
		Title:              "Scene Show",
		OriginalTitle:      "Scene Show",
		SortTitle:          "scene show",
		CleanTitle:         "sceneshow",
		TitleSlug:          "scene-show",
		Year:               2025,
		Runtime:            45,
		Status:             string(domain.SeriesStatusContinuing),
		SeriesType:         string(domain.SeriesTypeStandard),
		Monitored:          1,
		SeasonFolder:       1,
		UseSceneNumbering:  1,
		Path:               seriesDir,
		RootFolderPath:     tvRoot,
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
	for _, sNum := range []int64{1, 2} {
		if _, err := st.WriteQueries().UpsertSeason(ctx, sqlc.UpsertSeasonParams{
			SeriesID:     seriesRow.ID,
			SeasonNumber: sNum,
			Monitored:    1,
		}); err != nil {
			t.Fatalf("UpsertSeason %d: %v", sNum, err)
		}
	}

	// Episode A: canonical S01E05 already has a Bluray-1080p file at cutoff (must NOT be replaced).
	existingCanonicalPath := filepath.Join(seriesDir, "Season 01", "Scene Show - S01E05 - Canonical.mkv")
	seedFakeVideoFile(t, existingCanonicalPath, "existing-bluray-bytes", now.Add(-24*time.Hour))
	blurayJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	existingEF, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      seriesRow.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/Scene Show - S01E05 - Canonical.mkv",
		Path:          existingCanonicalPath,
		Size:          int64(len("existing-bluray-bytes")),
		DateAdded:     nowStr,
		QualityJson:   string(blurayJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}
	epCanonical, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      seriesRow.ID,
		TvdbID:        98765401,
		SeasonNumber:  1,
		EpisodeNumber: 5,
		Title:         "Canonical E05",
		Monitored:     1,
		AirDate:       "2025-01-05",
		AirDateUtc:    sql.NullString{String: "2025-01-05T00:00:00Z", Valid: true},
		EpisodeFileID: sql.NullInt64{Int64: existingEF.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode canonical: %v", err)
	}

	// Episode B: canonical S02E01, scene-mapped to S01E05 (missing file; approved by scheduler).
	epScene, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:           seriesRow.ID,
		TvdbID:             98765402,
		SeasonNumber:       2,
		EpisodeNumber:      1,
		SceneSeasonNumber:  sql.NullInt64{Int64: 1, Valid: true},
		SceneEpisodeNumber: sql.NullInt64{Int64: 5, Valid: true},
		Title:              "Scene Mapped E05",
		Monitored:          1,
		AirDate:            "2025-02-01",
		AirDateUtc:         sql.NullString{String: "2025-02-01T00:00:00Z", Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateEpisode scene: %v", err)
	}

	releaseTitle := "Scene.Show.S01E05.1080p.WEB-DL.x264-GRP"
	torrentBytes, err := indexer.BuildTorrent(releaseTitle+".mkv", []byte("scene-webdl-torrent"), "http://127.0.0.1:9999/announce")
	if err != nil {
		t.Fatalf("BuildTorrent: %v", err)
	}
	torrentMeta, err := indexer.ParseTorrent(torrentBytes)
	if err != nil {
		t.Fatalf("ParseTorrent: %v", err)
	}

	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			item := tvTorznabItemXML(releaseTitle, "guid-scene-s01e05", torznabSrv.URL+"/dl/s01e05.torrent", 600*1024*1024, torrentMeta.InfoHash, 987654, 1, 5, 10)
			_, _ = io.WriteString(w, buildTorznabFeedXML(item))
		case "/dl/s01e05.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(torrentBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer torznabSrv.Close()

	seedTorznabIndexer(t, st, "SceneIdx", torznabSrv.URL, 10)
	dlRow := seedMockDownloadClientRow(t, st, "SceneQBit")
	dlClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     dlRow.Name,
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "movies"},
		},
		movieCategory: "movies",
		tvCategory:    "tv",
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
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Grab via scheduler (approves ONLY epScene via scene-first S01E05 matching).
	grabbed, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil || grabbed != 1 {
		t.Fatalf("SearchSeries grabbed=%d err=%v, want 1", grabbed, err)
	}

	// 2. Complete download with a file named S01E05 and poll to import.
	completedFile := filepath.Join(dlDir, releaseTitle+".mkv")
	seedFakeVideoFile(t, completedFile, "downloaded-scene-s01e05-bytes", now.Add(-2*time.Minute))
	dlClient.setItems(download.DownloadItem{
		DownloadID:   strings.ToUpper(torrentMeta.InfoHash),
		Title:        releaseTitle,
		Category:     "tv",
		Protocol:     domain.ProtocolTorrent,
		Status:       download.ItemStatusCompleted,
		TotalSize:    int64(len("downloaded-scene-s01e05-bytes")),
		OutputPath:   completedFile,
		CanMoveFiles: true,
	})

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 1 {
		t.Fatalf("expected Imported=1, got %+v", pollRes)
	}

	// 3. Verify ONLY epScene was linked to the imported file and epCanonical kept its original Bluray file.
	gotScene, err := st.ReadQueries().GetEpisode(ctx, epScene.ID)
	if err != nil {
		t.Fatalf("GetEpisode scene: %v", err)
	}
	if !gotScene.EpisodeFileID.Valid || gotScene.EpisodeFileID.Int64 == existingEF.ID {
		t.Fatalf("expected scene episode %d linked to newly imported file, got %+v", epScene.ID, gotScene.EpisodeFileID)
	}
	gotCanonical, err := st.ReadQueries().GetEpisode(ctx, epCanonical.ID)
	if err != nil {
		t.Fatalf("GetEpisode canonical: %v", err)
	}
	if !gotCanonical.EpisodeFileID.Valid || gotCanonical.EpisodeFileID.Int64 != existingEF.ID {
		t.Fatalf("canonical episode %d file was clobbered: got %+v, want %d", epCanonical.ID, gotCanonical.EpisodeFileID, existingEF.ID)
	}
	gotDiskBytes, err := os.ReadFile(existingCanonicalPath)
	if err != nil || string(gotDiskBytes) != "existing-bluray-bytes" {
		t.Fatalf("canonical episode file on disk was modified/removed: bytes=%q err=%v", string(gotDiskBytes), err)
	}
}

func TestAmbiguousTVDownloadStaysInTVQueue(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	tvRoot := filepath.Join(base, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, base)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)

	qpRow, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "TV-Shared",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":3,"name":"WEBDL-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType: %v", err)
	}

	for i, name := range []string{"Beta Show", "Gamma Show"} {
		serRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
			TvdbID:           int64(80100 + i),
			Title:            name,
			SortTitle:        strings.ToLower(name),
			CleanTitle:       strings.ReplaceAll(strings.ToLower(name), " ", ""),
			TitleSlug:        strings.ReplaceAll(strings.ToLower(name), " ", "-"),
			Year:             2024,
			Status:           string(domain.SeriesStatusContinuing),
			SeriesType:       string(domain.SeriesTypeStandard),
			Monitored:        1,
			SeasonFolder:     1,
			Path:             filepath.Join(tvRoot, name),
			RootFolderPath:   tvRoot,
			QualityProfileID: qpRow.ID,
			AddedAt:          nowStr,
		})
		if err != nil {
			t.Fatalf("CreateSeries %s: %v", name, err)
		}
		if _, err := st.WriteQueries().AddSeriesAltTitle(ctx, sqlc.AddSeriesAltTitleParams{
			SeriesID:   serRow.ID,
			Title:      "Shared Alias",
			CleanTitle: "sharedalias",
		}); err != nil {
			t.Fatalf("AddSeriesAltTitle %s: %v", name, err)
		}
	}

	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "SharedCatQBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"localhost","port":8080,"category":"shared","tvCategory":"shared"}`,
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	dlClient := &mockCategoryDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     dlRow.Name,
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "shared"},
		},
		movieCategory: "shared",
		tvCategory:    "shared",
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "DL-AMBIG-TV-1",
		Title:         "Shared.Alias.S01E01.1080p.WEB-DL.x264-GRP",
		Category:      "shared",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		ClientStatus:  "downloading",
		TotalSize:     1000,
		RemainingSize: 500,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}

	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 || tvQueue[0].ID != "DL-AMBIG-TV-1" {
		t.Fatalf("expected ambiguous untracked TV download in TV queue, got %+v", tvQueue)
	}
	if tvQueue[0].SeriesID != 0 {
		t.Fatalf("expected ambiguous TV download to have unassigned SeriesID=0, got %d", tvQueue[0].SeriesID)
	}
	if movieQueue := svc.TrackedDownloads(); len(movieQueue) != 0 {
		t.Fatalf("expected ambiguous TV download NOT in movie queue, got %+v", movieQueue)
	}
}
