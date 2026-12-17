package scheduler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Route movie RSS, movie search, and release payload grabs through configured indexer proxies.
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
			// Each path is its own torrent: a movie and a TV grab of one
			// torrent would be one client item.
			name := path.Base(r.URL.Path)
			_, _ = fmt.Fprintf(w, "d8:announce15:http://test.org4:infod6:lengthi1024e4:name%d:%s12:piece lengthi16384e6:pieces20:01234567890123456789ee", len(name), name)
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

// Fail closed when indexer proxy lookup fails in SearchMovies, GrabRelease,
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
