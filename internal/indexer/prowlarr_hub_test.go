package indexer_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func intPtr(v int) *int { return &v }

func TestTVSearchCapsQueryBuildingAndAttrParsing(t *testing.T) {
	var recordedQueries []url.Values

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		recordedQueries = append(recordedQueries, q)
		w.Header().Set("Content-Type", "application/xml")

		switch q.Get("t") {
		case "caps":
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <server version="1.0" title="TVIndexer"/>
  <searching>
    <search available="yes" supportedParams="q"/>
    <tv-search available="yes" supportedParams="q,tvdbid,imdbid,rageid,tvmazeid,season,ep"/>
    <movie-search available="yes" supportedParams="q,imdbid,tmdbid"/>
  </searching>
  <categories>
    <category id="5000" name="TV">
      <subcat id="5030" name="TV/SD"/>
      <subcat id="5040" name="TV/HD"/>
    </category>
  </categories>
</caps>`)
		default:
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>Mock TV Torznab</title>
    <item>
      <title>Severance.S02E01.2160p.ATVP.WEB-DL.DDP5.1.H.265-NTb</title>
      <guid isPermaLink="false">tv-guid-1</guid>
      <link>https://tv.example/details/1</link>
      <enclosure url="https://tv.example/download/1.torrent" length="1234" type="application/x-bittorrent"/>
      <pubDate>Mon, 09 Dec 2026 15:04:05 +0000</pubDate>
      <torznab:attr name="tvdbid" value="371980"/>
      <torznab:attr name="rageid" value="51234"/>
      <torznab:attr name="tvmazeid" value="44933"/>
      <torznab:attr name="imdbid" value="tt11280740"/>
      <torznab:attr name="season" value="2"/>
      <torznab:attr name="episode" value="1"/>
      <torznab:attr name="seeders" value="120"/>
      <torznab:attr name="peers" value="135"/>
      <torznab:attr name="grabs" value="88"/>
      <torznab:attr name="size" value="4294967296"/>
      <torznab:attr name="downloadvolumefactor" value="0"/>
      <torznab:attr name="uploadvolumefactor" value="2"/>
      <torznab:attr name="category" value="5000"/>
      <torznab:attr name="category" value="5040"/>
    </item>
    <item>
      <title>Severance.S00E01.Special.1080p.WEB-DL</title>
      <guid isPermaLink="false">tv-guid-0</guid>
      <enclosure url="https://tv.example/download/0.torrent" length="2048" type="application/x-bittorrent"/>
      <torznab:attr name="tvdbid" value="371980"/>
      <torznab:attr name="season" value="S00"/>
      <torznab:attr name="ep" value="E01"/>
      <torznab:attr name="seeders" value="15"/>
      <torznab:attr name="peers" value="20"/>
    </item>
  </channel>
</rss>`)
		}
	}))
	defer srv.Close()

	client, err := indexer.NewClient(domain.IndexerConfig{
		ID:       10,
		Kind:     domain.IndexerKindTorznab,
		Name:     "TVIdx",
		Enabled:  true,
		Priority: 10,
		Settings: domain.TorznabSettings{
			BaseURL:    srv.URL,
			APIKey:     "tv-secret-key",
			Categories: []int{2000, 2040}, // movie-only configured cats should default to TV cats on tvsearch
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	caps, err := client.Test(context.Background())
	if err != nil {
		t.Fatalf("Test caps failed: %v", err)
	}
	if !caps.TVSearchAvailable || !caps.SupportsTVDBID || !caps.SupportsRageID || !caps.SupportsTVMazeID || !caps.SupportsIMDbID {
		t.Fatalf("expected TV search capabilities, got %+v", caps)
	}

	sc, ok := client.(indexer.SearchClient)
	if !ok {
		t.Fatal("expected *nabClient to implement SearchClient")
	}

	// 1. t=tvsearch with tvdbid, season, ep, and default TV categories [5000,5030,5040]
	rels, err := sc.SearchTV(context.Background(), indexer.TVSearchQuery{
		TVDBID:  371980,
		Season:  intPtr(2),
		Episode: intPtr(1),
	})
	if err != nil {
		t.Fatalf("SearchTV failed: %v", err)
	}
	if len(rels) != 2 {
		t.Fatalf("expected 2 releases, got %d", len(rels))
	}
	if rels[0].IMDbID != "tt11280740" || rels[0].Size != 4294967296 ||
		rels[0].Seeders == nil || *rels[0].Seeders != 120 ||
		rels[0].Peers == nil || *rels[0].Peers != 135 ||
		!rels[0].IndexerFlags.Has(domain.IndexerFlagGFreeleech) ||
		!rels[0].IndexerFlags.Has(domain.IndexerFlagGDoubleUpload) {
		t.Fatalf("unexpected release info parsed from TV feed: %+v", rels[0])
	}

	tvQ := recordedQueries[1]
	if tvQ.Get("t") != "tvsearch" || tvQ.Get("tvdbid") != "371980" || tvQ.Get("season") != "2" || tvQ.Get("ep") != "1" || tvQ.Get("cat") != "5000,5030,5040" {
		t.Fatalf("unexpected tvsearch query params: %v", tvQ)
	}

	// 2. t=tvsearch fallback with q + overridden categories
	parsed, err := sc.SearchParsed(context.Background(), indexer.SearchQuery{
		Type:       indexer.QueryTypeTVSearch,
		Query:      "Severance",
		Season:     intPtr(2),
		Episode:    intPtr(1),
		Categories: []int{5045},
	})
	if err != nil {
		t.Fatalf("SearchParsed tvsearch failed: %v", err)
	}
	tvFallbackQ := recordedQueries[2]
	if tvFallbackQ.Get("t") != "tvsearch" || tvFallbackQ.Get("q") != "Severance" || tvFallbackQ.Get("cat") != "5045" {
		t.Fatalf("unexpected tvsearch fallback query: %v", tvFallbackQ)
	}
	if len(parsed) != 2 {
		t.Fatalf("expected 2 parsed releases, got %d", len(parsed))
	}
	p0 := parsed[0]
	if p0.Attrs.TVDBID != 371980 || p0.Attrs.RageID != 51234 || p0.Attrs.TVMazeID != 44933 ||
		p0.Attrs.Season == nil || *p0.Attrs.Season != 2 ||
		p0.Attrs.Episode == nil || *p0.Attrs.Episode != 1 ||
		p0.Attrs.Grabs == nil || *p0.Attrs.Grabs != 88 ||
		len(p0.Attrs.Categories) != 2 || p0.Attrs.Categories[0] != 5000 || p0.Attrs.Categories[1] != 5040 {
		t.Fatalf("unexpected parsed TV attrs: %+v", p0.Attrs)
	}
	p1 := parsed[1]
	if p1.Attrs.Season == nil || *p1.Attrs.Season != 0 || p1.Attrs.Episode == nil || *p1.Attrs.Episode != 1 {
		t.Fatalf("expected S00E01 parsed as season 0 episode 1, got %+v", p1.Attrs)
	}

	// 3. t=search general query across custom categories + limit/offset
	if _, err := sc.SearchGeneral(context.Background(), indexer.SearchQuery{
		Type:       indexer.QueryTypeSearch,
		Query:      "Severance 2160p",
		Categories: []int{2045, 5045},
		Limit:      50,
		Offset:     10,
	}); err != nil {
		t.Fatalf("SearchGeneral failed: %v", err)
	}
	genQ := recordedQueries[3]
	if genQ.Get("t") != "search" || genQ.Get("q") != "Severance 2160p" || genQ.Get("cat") != "2045,5045" || genQ.Get("limit") != "50" || genQ.Get("offset") != "10" {
		t.Fatalf("unexpected general search query: %v", genQ)
	}

	// 4. FetchRSSTV sends t=tvsearch
	if _, err := sc.FetchRSSTV(context.Background()); err != nil {
		t.Fatalf("FetchRSSTV failed: %v", err)
	}
	rssTVQ := recordedQueries[4]
	if rssTVQ.Get("t") != "tvsearch" || rssTVQ.Get("cat") != "5000,5030,5040" {
		t.Fatalf("unexpected TV RSS query: %v", rssTVQ)
	}
}

func TestResolveProxyTagPrecedence(t *testing.T) {
	proxies := []domain.IndexerProxyConfig{
		{ID: 1, Kind: domain.IndexerProxyKindHTTP, Name: "GlobalProxy", Host: "127.0.0.1", Port: 8080, Tags: nil},
		{ID: 2, Kind: domain.IndexerProxyKindSOCKS5, Name: "Tag10Proxy", Host: "127.0.0.1", Port: 1080, Tags: []int64{10}},
		{ID: 3, Kind: domain.IndexerProxyKindFlareSolverr, Name: "Tag20Proxy", Host: "127.0.0.1", Port: 8191, Tags: []int64{20, 10}},
	}

	// Tag-specific proxy wins over earlier global proxy.
	got := indexer.ResolveProxy([]int64{99, 10}, proxies)
	if got == nil || got.ID != 2 {
		t.Fatalf("expected tag-10 proxy ID 2, got %+v", got)
	}

	// Tag 20 matches proxy ID 3.
	got = indexer.ResolveProxy([]int64{20}, proxies)
	if got == nil || got.ID != 3 {
		t.Fatalf("expected tag-20 proxy ID 3, got %+v", got)
	}

	// Non-matching tag falls back to global proxy ID 1.
	got = indexer.ResolveProxy([]int64{777}, proxies)
	if got == nil || got.ID != 1 {
		t.Fatalf("expected global fallback proxy ID 1, got %+v", got)
	}

	// No global proxy and no matching tag returns nil.
	got = indexer.ResolveProxy([]int64{777}, proxies[1:])
	if got != nil {
		t.Fatalf("expected nil when no tag or global proxy matches, got %+v", got)
	}
}

func TestProxyHTTPClients(t *testing.T) {
	t.Run("HTTP proxy with basic auth", func(t *testing.T) {
		var gotProxyAuth string
		var gotTargetURL string
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotProxyAuth = r.Header.Get("Proxy-Authorization")
			gotTargetURL = r.URL.String()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("via-http-proxy"))
		}))
		defer proxySrv.Close()

		u, err := url.Parse(proxySrv.URL)
		if err != nil {
			t.Fatalf("parse proxy URL: %v", err)
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil {
			t.Fatalf("parse proxy port: %v", err)
		}

		client, err := indexer.NewProxyHTTPClient(&domain.IndexerProxyConfig{
			Kind:     domain.IndexerProxyKindHTTP,
			Name:     "HTTPAuth",
			Host:     u.Hostname(),
			Port:     port,
			Username: "alice",
			Password: "proxy-secret-password",
		}, 5*time.Second)
		if err != nil {
			t.Fatalf("NewProxyHTTPClient failed: %v", err)
		}

		resp, err := client.Get("http://tracker.example/api?t=caps")
		if err != nil {
			t.Fatalf("HTTP proxy GET failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)

		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:proxy-secret-password"))
		if gotProxyAuth != wantAuth {
			t.Fatalf("Proxy-Authorization = %q, want %q", gotProxyAuth, wantAuth)
		}
		if gotTargetURL != "http://tracker.example/api?t=caps" || string(body) != "via-http-proxy" {
			t.Fatalf("unexpected proxy target %q or body %q", gotTargetURL, string(body))
		}
	})

	t.Run("Pure-Go SOCKS5 no-auth and username/password auth", func(t *testing.T) {
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok:" + r.URL.Path))
		}))
		defer targetSrv.Close()
		targetURL, _ := url.Parse(targetSrv.URL)
		targetPort := targetURL.Port()

		for _, tc := range []struct {
			name       string
			requirePW  bool
			user       string
			pass       string
			targetHost string
			wantATYP   byte
			wantErr    bool
		}{
			{
				name:       "no-auth IPv4",
				requirePW:  false,
				targetHost: "127.0.0.1",
				wantATYP:   0x01,
			},
			{
				name:       "user-pass auth domain name",
				requirePW:  true,
				user:       "socksuser",
				pass:       "super-secret-socks-pw",
				targetHost: "localhost",
				wantATYP:   0x03,
			},
			{
				name:       "bad password fails and redacts password",
				requirePW:  true,
				user:       "socksuser",
				pass:       "wrong-secret-pw",
				targetHost: "127.0.0.1",
				wantErr:    true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var seenATYP atomic.Uint32
				socksAddr, stopSocks := startTestSOCKS5Server(t, tc.requirePW, "socksuser", "super-secret-socks-pw", func(atyp byte) {
					seenATYP.Store(uint32(atyp))
				})
				defer stopSocks()

				host, portStr, _ := net.SplitHostPort(socksAddr)
				port, _ := strconv.Atoi(portStr)

				client, err := indexer.NewProxyHTTPClient(&domain.IndexerProxyConfig{
					Kind:     domain.IndexerProxyKindSOCKS5,
					Name:     tc.name,
					Host:     host,
					Port:     port,
					Username: tc.user,
					Password: tc.pass,
				}, 5*time.Second)
				if err != nil {
					t.Fatalf("NewProxyHTTPClient failed: %v", err)
				}
				defer client.CloseIdleConnections()

				reqURL := fmt.Sprintf("http://%s:%s/ping", tc.targetHost, targetPort)
				resp, err := client.Get(reqURL)
				if tc.wantErr {
					if err == nil {
						_ = resp.Body.Close()
						t.Fatal("expected SOCKS5 auth error, got nil")
					}
					if strings.Contains(err.Error(), tc.pass) {
						t.Fatalf("SOCKS5 error leaked password: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("SOCKS5 GET failed: %v", err)
				}
				defer func() { _ = resp.Body.Close() }()
				body, _ := io.ReadAll(resp.Body)
				if string(body) != "ok:/ping" {
					t.Fatalf("unexpected body %q", string(body))
				}
				if byte(seenATYP.Load()) != tc.wantATYP {
					t.Fatalf("SOCKS5 ATYP = 0x%02x, want 0x%02x", seenATYP.Load(), tc.wantATYP)
				}
			})
		}
	})

	t.Run("FlareSolverr POST /v1 solver and session reuse", func(t *testing.T) {
		var calls int
		var sawCachedCookie bool
		var sawUA string

		fsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.Method != http.MethodPost || r.URL.Path != "/v1" {
				t.Fatalf("unexpected FlareSolverr request: %s %s", r.Method, r.URL.Path)
			}
			var reqBody struct {
				Cmd        string `json:"cmd"`
				URL        string `json:"url"`
				MaxTimeout int    `json:"maxTimeout"`
				Cookies    []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"cookies"`
			}
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				t.Fatalf("decode FlareSolverr request: %v", err)
			}
			if reqBody.Cmd != "request.get" || reqBody.MaxTimeout != 15000 {
				t.Fatalf("unexpected FlareSolverr payload: %+v", reqBody)
			}
			if calls == 2 {
				for _, c := range reqBody.Cookies {
					if c.Name == "cf_clearance" && c.Value == "token-abc" {
						sawCachedCookie = true
					}
				}
				sawUA = r.Header.Get("User-Agent")
			}

			if strings.Contains(reqBody.URL, "fail") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":  "error",
					"message": "Challenge failed",
				})
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"solution": map[string]any{
					"url":       reqBody.URL,
					"status":    200,
					"headers":   map[string]string{"Content-Type": "application/xml"},
					"response":  `<rss version="2.0"><channel><item><title>Solved.Release</title><guid>fs-1</guid></item></channel></rss>`,
					"userAgent": "Mozilla/5.0 SolvedUA",
					"cookies": []map[string]any{
						{"name": "cf_clearance", "value": "token-abc", "domain": "protected.example", "path": "/"},
					},
				},
			})
		}))
		defer fsSrv.Close()

		u, _ := url.Parse(fsSrv.URL)
		port, _ := strconv.Atoi(u.Port())

		client, err := indexer.NewProxyHTTPClient(&domain.IndexerProxyConfig{
			Kind:           domain.IndexerProxyKindFlareSolverr,
			Name:           "FlareSolverr",
			Host:           u.Hostname(),
			Port:           port,
			RequestTimeout: 15,
		}, 5*time.Second)
		if err != nil {
			t.Fatalf("NewProxyHTTPClient failed: %v", err)
		}

		// First request solves and captures cookies + User-Agent.
		idxClient, err := indexer.NewClient(domain.IndexerConfig{
			ID:       99,
			Kind:     domain.IndexerKindTorznab,
			Name:     "CloudflareIdx",
			Enabled:  true,
			Settings: domain.TorznabSettings{BaseURL: "http://protected.example", APIKey: "fs-secret"},
		}, indexer.WithHTTPClient(client))
		if err != nil {
			t.Fatalf("NewClient failed: %v", err)
		}

		rels, err := idxClient.FetchRSS(context.Background())
		if err != nil {
			t.Fatalf("FetchRSS via FlareSolverr failed: %v", err)
		}
		if len(rels) != 1 || rels[0].Title != "Solved.Release" {
			t.Fatalf("unexpected solved releases: %+v", rels)
		}

		// Second request reuses cached cookie and User-Agent.
		if _, err := idxClient.SearchMovie(context.Background(), indexer.MovieQuery{Title: "Dune"}); err != nil {
			t.Fatalf("second FlareSolverr request failed: %v", err)
		}
		if !sawCachedCookie || sawUA != "Mozilla/5.0 SolvedUA" {
			t.Fatalf("expected FlareSolverr session reuse (cookie=%v, ua=%q)", sawCachedCookie, sawUA)
		}

		// Solver error surfaces cleanly.
		if _, err := idxClient.SearchMovie(context.Background(), indexer.MovieQuery{Title: "fail"}); err == nil {
			t.Fatal("expected FlareSolverr error for fail URL")
		}
	})
}

func startTestSOCKS5Server(t *testing.T, requireAuth bool, wantUser, wantPass string, onATYP func(byte)) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}

	var (
		wg        sync.WaitGroup
		connsMu   sync.Mutex
		openConns = make(map[net.Conn]struct{})
	)
	trackConn := func(c net.Conn) {
		connsMu.Lock()
		openConns[c] = struct{}{}
		connsMu.Unlock()
	}
	untrackConn := func(c net.Conn) {
		connsMu.Lock()
		delete(openConns, c)
		connsMu.Unlock()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			trackConn(c)
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer func() {
					untrackConn(conn)
					_ = conn.Close()
				}()

				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil || hdr[0] != 0x05 {
					return
				}
				methods := make([]byte, int(hdr[1]))
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}

				if requireAuth {
					hasUP := false
					for _, m := range methods {
						if m == 0x02 {
							hasUP = true
						}
					}
					if !hasUP {
						_, _ = conn.Write([]byte{0x05, 0xFF})
						return
					}
					_, _ = conn.Write([]byte{0x05, 0x02})

					var authHdr [2]byte
					if _, err := io.ReadFull(conn, authHdr[:]); err != nil || authHdr[0] != 0x01 {
						return
					}
					userBuf := make([]byte, int(authHdr[1]))
					if _, err := io.ReadFull(conn, userBuf); err != nil {
						return
					}
					var plen [1]byte
					if _, err := io.ReadFull(conn, plen[:]); err != nil {
						return
					}
					passBuf := make([]byte, int(plen[0]))
					if _, err := io.ReadFull(conn, passBuf); err != nil {
						return
					}
					if string(userBuf) != wantUser || string(passBuf) != wantPass {
						_, _ = conn.Write([]byte{0x01, 0x01})
						return
					}
					_, _ = conn.Write([]byte{0x01, 0x00})
				} else {
					_, _ = conn.Write([]byte{0x05, 0x00})
				}

				var reqHdr [4]byte
				if _, err := io.ReadFull(conn, reqHdr[:]); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
					return
				}
				if onATYP != nil {
					onATYP(reqHdr[3])
				}

				var dstHost string
				switch reqHdr[3] {
				case 0x01:
					var ip [4]byte
					if _, err := io.ReadFull(conn, ip[:]); err != nil {
						return
					}
					dstHost = net.IP(ip[:]).String()
				case 0x03:
					var alen [1]byte
					if _, err := io.ReadFull(conn, alen[:]); err != nil {
						return
					}
					dbuf := make([]byte, int(alen[0]))
					if _, err := io.ReadFull(conn, dbuf); err != nil {
						return
					}
					dstHost = string(dbuf)
				case 0x04:
					var ip [16]byte
					if _, err := io.ReadFull(conn, ip[:]); err != nil {
						return
					}
					dstHost = net.IP(ip[:]).String()
				default:
					_, _ = conn.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				var portBuf [2]byte
				if _, err := io.ReadFull(conn, portBuf[:]); err != nil {
					return
				}
				dstPort := binary.BigEndian.Uint16(portBuf[:])

				upstream, err := net.DialTimeout("tcp", net.JoinHostPort(dstHost, strconv.Itoa(int(dstPort))), 3*time.Second)
				if err != nil {
					_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer func() { _ = upstream.Close() }()

				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})

				var copyWG sync.WaitGroup
				copyWG.Add(1)
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(upstream, conn)
					_ = upstream.Close()
				}()
				_, _ = io.Copy(conn, upstream)
				_ = conn.Close()
				_ = upstream.Close()
				copyWG.Wait()
			}(c)
		}
	}()

	return ln.Addr().String(), func() {
		_ = ln.Close()
		connsMu.Lock()
		for c := range openConns {
			_ = c.Close()
		}
		connsMu.Unlock()
		wg.Wait()
	}
}

func TestHubFanOutDeduplicationBackoffAndStatsPersistence(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "hub_stats.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Seed indexers in SQLite (FK required by indexer_stats).
	for _, item := range []struct {
		id       int64
		name     string
		priority int64
	}{
		{1, "IdxOne", 20},
		{2, "IdxTwo", 10},
		{3, "IdxFail", 30},
	} {
		if _, err := s.WriteQueries().InsertIndexerWithID(ctx, sqlc.InsertIndexerWithIDParams{
			ID:                      item.id,
			Kind:                    string(domain.IndexerKindTorznab),
			Name:                    item.name,
			Enabled:                 1,
			EnableRss:               1,
			EnableAutomaticSearch:   1,
			EnableInteractiveSearch: 1,
			Priority:                item.priority,
			SettingsJson:            `{}`,
			TagsJson:                `[]`,
		}); err != nil {
			t.Fatalf("InsertIndexerWithID %d: %v", item.id, err)
		}
	}

	const sharedHash = "0123456789abcdef0123456789abcdef01234567"

	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <item>
      <title>Show.S01E01.1080p.WEB-DL</title>
      <guid>idx1-guid-1</guid>
      <enclosure url="https://idx1.example/1.torrent" length="100" type="application/x-bittorrent"/>
      <torznab:attr name="infohash" value="%s"/>
      <torznab:attr name="seeders" value="15"/>
      <torznab:attr name="peers" value="20"/>
    </item>
    <item>
      <title>Show.S01E01.720p.WEB-DL</title>
      <guid>shared-guid-tie</guid>
      <enclosure url="https://idx1.example/2.torrent" length="100" type="application/x-bittorrent"/>
      <torznab:attr name="seeders" value="30"/>
    </item>
  </channel>
</rss>`, sharedHash)
	}))
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <item>
      <title>Show.S01E01.1080p.WEB-DL</title>
      <guid>idx2-guid-1</guid>
      <enclosure url="https://idx2.example/1.torrent" length="100" type="application/x-bittorrent"/>
      <torznab:attr name="infohash" value="%s"/>
      <torznab:attr name="seeders" value="90"/>
      <torznab:attr name="peers" value="100"/>
    </item>
    <item>
      <title>Show.S01E01.720p.WEB-DL</title>
      <guid>shared-guid-tie</guid>
      <enclosure url="https://idx2.example/2.torrent" length="100" type="application/x-bittorrent"/>
      <torznab:attr name="seeders" value="30"/>
    </item>
    <item>
      <title>Show.S01E01.2160p.WEB-DL</title>
      <guid>idx2-unique</guid>
      <enclosure url="https://idx2.example/3.torrent" length="100" type="application/x-bittorrent"/>
      <torznab:attr name="seeders" value="5"/>
    </item>
  </channel>
</rss>`, sharedHash)
	}))
	defer srv2.Close()

	var failCalls atomic.Int32
	srvFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprint(w, "upstream failure secret-fail-key")
	}))
	defer srvFail.Close()

	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	backoff := indexer.NewBackoffTracker(indexer.WithBackoffClock(func() time.Time { return now }))
	stats := indexer.NewStoreStatsRecorder(s, indexer.WithStatsClock(func() time.Time { return now }))

	hub := indexer.NewHub(
		indexer.WithHubBackoff(backoff),
		indexer.WithHubStats(stats),
		indexer.WithHubConcurrency(2),
		indexer.WithHubTimeout(3*time.Second),
		indexer.WithHubClock(func() time.Time { return now }),
	)

	configs := []domain.IndexerConfig{
		{ID: 1, Kind: domain.IndexerKindTorznab, Name: "IdxOne", Enabled: true, Priority: 20, Settings: domain.TorznabSettings{BaseURL: srv1.URL, APIKey: "k1"}},
		{ID: 2, Kind: domain.IndexerKindTorznab, Name: "IdxTwo", Enabled: true, Priority: 10, Settings: domain.TorznabSettings{BaseURL: srv2.URL, APIKey: "k2"}},
		{ID: 3, Kind: domain.IndexerKindTorznab, Name: "IdxFail", Enabled: true, Priority: 30, Settings: domain.TorznabSettings{BaseURL: srvFail.URL, APIKey: "secret-fail-key"}},
		{ID: 4, Kind: domain.IndexerKindTorznab, Name: "DisabledIdx", Enabled: false, Priority: 5, Settings: domain.TorznabSettings{BaseURL: srvFail.URL, APIKey: "k4"}},
	}

	res := hub.SearchTV(ctx, configs, nil, indexer.TVSearchQuery{
		TVDBID:  81189,
		Season:  intPtr(1),
		Episode: intPtr(1),
	})

	// Partial success: 3 deduplicated releases from IdxOne & IdxTwo, 1 error from IdxFail.
	if len(res.Errors) != 1 || res.Errors[0].IndexerID != 3 || res.Errors[0].Blocked {
		t.Fatalf("expected 1 unblocked failure for indexer 3, got %+v", res.Errors)
	}
	if strings.Contains(res.Errors[0].Error, "secret-fail-key") {
		t.Fatalf("hub error leaked API key: %q", res.Errors[0].Error)
	}
	if len(res.Releases) != 3 {
		t.Fatalf("expected 3 deduplicated releases, got %d: %+v", len(res.Releases), res.Releases)
	}
	// First release: sharedHash won by IdxTwo (90 seeders > 15 seeders).
	if res.Releases[0].IndexerID != 2 || *res.Releases[0].Seeders != 90 {
		t.Fatalf("expected IdxTwo 90-seeder release first, got %+v", res.Releases[0])
	}
	// Second release: tied seeders (30 == 30) won by IdxTwo (priority 10 < priority 20).
	if res.Releases[1].GUID != "shared-guid-tie" || res.Releases[1].IndexerID != 2 {
		t.Fatalf("expected IdxTwo lower-priority tie-breaker second, got %+v", res.Releases[1])
	}
	// Third release: unique 5-seeder release.
	if res.Releases[2].GUID != "idx2-unique" {
		t.Fatalf("expected idx2-unique third, got %+v", res.Releases[2])
	}

	// Second call immediately after: IdxFail is blocked by BackoffTracker so failCalls stays 1.
	res2 := hub.SearchTV(ctx, configs, nil, indexer.TVSearchQuery{TVDBID: 81189})
	if failCalls.Load() != 1 {
		t.Fatalf("expected failing indexer to be skipped during backoff, failCalls=%d", failCalls.Load())
	}
	if len(res2.Errors) != 1 || !res2.Errors[0].Blocked {
		t.Fatalf("expected blocked error on second call, got %+v", res2.Errors)
	}

	// Record a grab event and verify SQLite stats summary aggregation.
	if err := hub.RecordGrab(ctx, 2, "Show S01E01", []int{5040}, true, 42*time.Millisecond, ""); err != nil {
		t.Fatalf("RecordGrab failed: %v", err)
	}

	summaries, err := stats.Summarize(ctx, now.Add(-1*time.Hour))
	if err != nil {
		t.Fatalf("Summarize failed: %v", err)
	}
	byID := make(map[int64]domain.IndexerStatsSummary, len(summaries))
	for _, sm := range summaries {
		byID[sm.IndexerID] = sm
	}
	if byID[1].NumberOfQueries != 2 || byID[1].NumberOfFailedQueries != 0 {
		t.Fatalf("unexpected stats for indexer 1: %+v", byID[1])
	}
	if byID[2].NumberOfQueries != 2 || byID[2].NumberOfGrabs != 1 {
		t.Fatalf("unexpected stats for indexer 2: %+v", byID[2])
	}
	if byID[3].NumberOfQueries != 0 || byID[3].NumberOfFailedQueries != 1 {
		t.Fatalf("unexpected stats for indexer 3: %+v", byID[3])
	}

	// Nil-safe StatsRecorder & Hub without StatsRecorder.
	var nilRecorder *indexer.StoreStatsRecorder
	if err := nilRecorder.Record(ctx, domain.IndexerStatEvent{IndexerID: 1, EventType: domain.IndexerStatEventGrab}); err != nil {
		t.Fatalf("nil StoreStatsRecorder.Record should be no-op, got %v", err)
	}
	noStatsHub := indexer.NewHub()
	if err := noStatsHub.RecordGrab(ctx, 1, "q", nil, true, time.Millisecond, ""); err != nil {
		t.Fatalf("Hub with nil stats should no-op RecordGrab, got %v", err)
	}
}

func TestHubBoundedConcurrency(t *testing.T) {
	var inFlight atomic.Int32
	var maxSeen atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		inFlight.Add(-1)
		_, _ = fmt.Fprint(w, `<rss version="2.0"><channel></channel></rss>`)
	}))
	defer srv.Close()

	var configs []domain.IndexerConfig
	for i := int64(1); i <= 6; i++ {
		configs = append(configs, domain.IndexerConfig{
			ID:       i,
			Kind:     domain.IndexerKindTorznab,
			Name:     fmt.Sprintf("Idx-%d", i),
			Enabled:  true,
			Settings: domain.TorznabSettings{BaseURL: srv.URL, APIKey: "k"},
		})
	}

	hub := indexer.NewHub(indexer.WithHubConcurrency(2))
	res := hub.SearchGeneral(context.Background(), configs, nil, indexer.SearchQuery{
		Type:  indexer.QueryTypeSearch,
		Query: "test",
	})
	if len(res.Errors) != 0 {
		t.Fatalf("unexpected errors: %+v", res.Errors)
	}
	if maxSeen.Load() > 2 || maxSeen.Load() < 1 {
		t.Fatalf("expected bounded max concurrency in [1,2], saw %d", maxSeen.Load())
	}
}

func TestRenderTorznabXMLRoundTrip(t *testing.T) {
	pub1 := time.Date(2026, 12, 9, 14, 30, 0, 0, time.UTC)
	pub2 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s1, p1 := 42, 55
	s2, p2 := 12, 18

	input := []domain.ReleaseInfo{
		{
			GUID:            "guid-roundtrip-1",
			Title:           "Severance.S02E01.2160p.WEB-DL.x265-GROUP",
			Size:            4294967296,
			DownloadURL:     "https://telecine.local/download/1.torrent",
			InfoURL:         "https://telecine.local/details/1",
			CommentURL:      "https://telecine.local/comments/1",
			IndexerID:       7,
			Indexer:         "TelecineProxy",
			IndexerPriority: 15,
			Protocol:        domain.ProtocolTorrent,
			TMDBID:          95396,
			IMDbID:          "tt11280740",
			PublishDate:     pub1,
			Languages:       []domain.Language{domain.LanguageEnglish},
			IndexerFlags:    domain.IndexerFlagGFreeleech | domain.IndexerFlagGDoubleUpload | domain.IndexerFlagGInternal | domain.IndexerFlagGScene,
			MagnetURL:       "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
			InfoHash:        "0123456789abcdef0123456789abcdef01234567",
			Seeders:         &s1,
			Peers:           &p1,
		},
		{
			GUID:            "guid-roundtrip-2",
			Title:           "Dune.Part.Two.2024.1080p.BluRay.x264-GROUP",
			Size:            8589934592,
			DownloadURL:     "https://telecine.local/download/2.torrent",
			IndexerID:       7,
			Indexer:         "TelecineProxy",
			IndexerPriority: 15,
			Protocol:        domain.ProtocolTorrent,
			PublishDate:     pub2,
			IndexerFlags:    domain.IndexerFlagGHalfleech,
			Seeders:         &s2,
			Peers:           &p2,
		},
	}

	xmlBytes, err := indexer.RenderTorznabXML(input, "Telecine Unified Feed")
	if err != nil {
		t.Fatalf("RenderTorznabXML failed: %v", err)
	}

	parsed, err := indexer.ParseTorznabXML(xmlBytes, domain.IndexerConfig{
		ID:       7,
		Kind:     domain.IndexerKindTorznab,
		Name:     "TelecineProxy",
		Priority: 15,
	})
	if err != nil {
		t.Fatalf("ParseTorznabXML failed: %v\nXML:\n%s", err, string(xmlBytes))
	}
	if len(parsed) != len(input) {
		t.Fatalf("expected %d parsed releases, got %d", len(input), len(parsed))
	}

	for i := range input {
		want := input[i]
		got := parsed[i]
		if got.GUID != want.GUID || got.Title != want.Title || got.Size != want.Size {
			t.Fatalf("item %d basic mismatch: got=%+v want=%+v", i, got, want)
		}
		if got.DownloadURL != want.DownloadURL || got.InfoURL != want.InfoURL || got.CommentURL != want.CommentURL {
			t.Fatalf("item %d URL mismatch: got=(%q,%q,%q) want=(%q,%q,%q)", i, got.DownloadURL, got.InfoURL, got.CommentURL, want.DownloadURL, want.InfoURL, want.CommentURL)
		}
		if !got.PublishDate.Equal(want.PublishDate) {
			t.Fatalf("item %d publishDate = %v, want %v", i, got.PublishDate, want.PublishDate)
		}
		if got.TMDBID != want.TMDBID || got.IMDbID != want.IMDbID || got.InfoHash != want.InfoHash || got.MagnetURL != want.MagnetURL {
			t.Fatalf("item %d ID/hash mismatch: got=%+v want=%+v", i, got, want)
		}
		if got.IndexerFlags != want.IndexerFlags {
			t.Fatalf("item %d flags = %v, want %v", i, got.IndexerFlags, want.IndexerFlags)
		}
		if (got.Seeders == nil) != (want.Seeders == nil) || (got.Seeders != nil && *got.Seeders != *want.Seeders) {
			t.Fatalf("item %d seeders = %v, want %v", i, got.Seeders, want.Seeders)
		}
		if (got.Peers == nil) != (want.Peers == nil) || (got.Peers != nil && *got.Peers != *want.Peers) {
			t.Fatalf("item %d peers = %v, want %v", i, got.Peers, want.Peers)
		}
		if len(got.Languages) != len(want.Languages) {
			t.Fatalf("item %d languages = %+v, want %+v", i, got.Languages, want.Languages)
		}
	}

	// Also verify caps XML round-trip.
	capsXML, err := indexer.RenderTorznabCapsXML(indexer.Capabilities{
		SearchAvailable:      true,
		MovieSearchAvailable: true,
		TVSearchAvailable:    true,
		SupportsTMDBID:       true,
		SupportsIMDbID:       true,
		SupportsTVDBID:       true,
		Categories: []indexer.Category{
			{ID: 5000, Name: "TV", Subcategories: []indexer.Category{{ID: 5040, Name: "TV/HD"}}},
		},
	}, "Telecine")
	if err != nil {
		t.Fatalf("RenderTorznabCapsXML failed: %v", err)
	}
	roundCaps, err := indexer.ParseCapsXML(capsXML)
	if err != nil {
		t.Fatalf("ParseCapsXML failed: %v", err)
	}
	if !roundCaps.SearchAvailable || !roundCaps.MovieSearchAvailable || !roundCaps.TVSearchAvailable || !roundCaps.SupportsTVDBID || len(roundCaps.Categories) != 1 {
		t.Fatalf("unexpected round-tripped caps: %+v", roundCaps)
	}
}

func TestRenderTorznabXML_IMDbFormattingAndSeparateTagAttrs(t *testing.T) {
	releases := []domain.ReleaseInfo{
		{
			GUID:         "imdb-7digit",
			Title:        "Fight.Club.1999.1080p.BluRay-GRP",
			DownloadURL:  "https://example.com/1.torrent",
			IMDbID:       "tt0137523",
			IndexerFlags: domain.IndexerFlagGInternal | domain.IndexerFlagGScene | domain.IndexerFlagPTPGolden,
		},
		{
			GUID:        "imdb-8digit",
			Title:       "Eight.Digit.2024.1080p.WEB-DL-GRP",
			DownloadURL: "https://example.com/2.torrent",
			IMDbID:      "tt12345678",
		},
		{
			GUID:        "imdb-short-numeric",
			Title:       "Short.IMDb.1999.1080p.BluRay-GRP",
			DownloadURL: "https://example.com/3.torrent",
			IMDbID:      "137523",
		},
	}

	xmlBytes, err := indexer.RenderTorznabXML(releases, "Test Feed")
	if err != nil {
		t.Fatalf("RenderTorznabXML failed: %v", err)
	}
	xmlStr := string(xmlBytes)

	if strings.Contains(xmlStr, `name="imdb" value="tt`) {
		t.Fatalf("imdb attr must not include tt prefix:\n%s", xmlStr)
	}
	if count := strings.Count(xmlStr, `<torznab:attr name="imdb" value="0137523"></torznab:attr>`); count != 2 {
		t.Fatalf("expected 2 zero-padded 0137523 imdb attrs, got %d:\n%s", count, xmlStr)
	}
	if !strings.Contains(xmlStr, `<torznab:attr name="imdb" value="12345678"></torznab:attr>`) {
		t.Fatalf("expected 8-digit imdb attr preserved without truncation:\n%s", xmlStr)
	}

	// Flags must be emitted as individual tag attributes, never comma-joined.
	if strings.Contains(xmlStr, `name="tag" value="internal,scene`) {
		t.Fatalf("tag attributes must not be comma-joined:\n%s", xmlStr)
	}
	for _, wantTag := range []string{"internal", "scene", "ptp_golden"} {
		wantAttr := `<torznab:attr name="tag" value="` + wantTag + `"></torznab:attr>`
		if !strings.Contains(xmlStr, wantAttr) {
			t.Fatalf("missing separate tag attribute %s:\n%s", wantAttr, xmlStr)
		}
	}
}

func TestProxyHTTPClient_ClonesDefaultTransportTimeouts(t *testing.T) {
	httpClient, err := indexer.NewProxyHTTPClient(&domain.IndexerProxyConfig{
		Name: "HTTPProxy",
		Kind: domain.IndexerProxyKindHTTP,
		Host: "127.0.0.1",
		Port: 8080,
	}, 15*time.Second)
	if err != nil {
		t.Fatalf("NewProxyHTTPClient(http): %v", err)
	}
	httpTr, ok := httpClient.Transport.(*http.Transport)
	if !ok || httpTr == nil {
		t.Fatalf("expected *http.Transport for HTTP proxy, got %T", httpClient.Transport)
	}
	if httpTr.IdleConnTimeout <= 0 || httpTr.TLSHandshakeTimeout <= 0 || httpTr.ExpectContinueTimeout <= 0 {
		t.Fatalf("HTTP proxy transport missing default timeouts: idle=%v tls=%v expect=%v",
			httpTr.IdleConnTimeout, httpTr.TLSHandshakeTimeout, httpTr.ExpectContinueTimeout)
	}
	if httpTr == http.DefaultTransport {
		t.Fatal("HTTP proxy transport must be a clone, not http.DefaultTransport itself")
	}

	socksClient, err := indexer.NewProxyHTTPClient(&domain.IndexerProxyConfig{
		Name: "SOCKS5Proxy",
		Kind: domain.IndexerProxyKindSOCKS5,
		Host: "127.0.0.1",
		Port: 1080,
	}, 15*time.Second)
	if err != nil {
		t.Fatalf("NewProxyHTTPClient(socks5): %v", err)
	}
	socksTr, ok := socksClient.Transport.(*http.Transport)
	if !ok || socksTr == nil {
		t.Fatalf("expected *http.Transport for SOCKS5 proxy, got %T", socksClient.Transport)
	}
	if socksTr.IdleConnTimeout <= 0 || socksTr.TLSHandshakeTimeout <= 0 || socksTr.ExpectContinueTimeout <= 0 {
		t.Fatalf("SOCKS5 proxy transport missing default timeouts: idle=%v tls=%v expect=%v",
			socksTr.IdleConnTimeout, socksTr.TLSHandshakeTimeout, socksTr.ExpectContinueTimeout)
	}
	if socksTr.Proxy != nil {
		t.Fatal("SOCKS5 proxy transport must clear inherited Proxy function")
	}
	if socksTr.DialContext == nil {
		t.Fatal("SOCKS5 proxy transport must set DialContext")
	}
}

func TestHubFanOutDeduplicatesBeforeSortingRawReleases(t *testing.T) {
	feedXML := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <item>
      <title>Dune.2021.1080p.BluRay.x264-LOW</title>
      <guid>guid-1</guid>
      <link>https://example.com/1.torrent</link>
      <pubDate>Mon, 01 Jan 2024 00:00:00 +0000</pubDate>
      <enclosure url="https://example.com/1.torrent" length="1000" type="application/x-bittorrent" />
      <torznab:attr name="infohash" value="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" />
      <torznab:attr name="seeders" value="5" />
    </item>
    <item>
      <title>Dune.2021.1080p.BluRay.x264-HIGH</title>
      <guid>guid-2</guid>
      <link>https://example.com/2.torrent</link>
      <pubDate>Mon, 01 Jan 2024 00:00:00 +0000</pubDate>
      <enclosure url="https://example.com/2.torrent" length="1000" type="application/x-bittorrent" />
      <torznab:attr name="infohash" value="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" />
      <torznab:attr name="seeders" value="50" />
    </item>
    <item>
      <title>Dune.2021.1080p.BluRay.x264-THIRD</title>
      <guid>guid-1</guid>
      <link>https://example.com/3.torrent</link>
      <pubDate>Mon, 01 Jan 2024 00:00:00 +0000</pubDate>
      <enclosure url="https://example.com/3.torrent" length="1000" type="application/x-bittorrent" />
      <torznab:attr name="seeders" value="10" />
    </item>
  </channel>
</rss>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(feedXML))
	}))
	defer srv.Close()

	hub := indexer.NewHub(
		indexer.WithHubConcurrency(1),
		indexer.WithHubTimeout(3*time.Second),
	)
	configs := []domain.IndexerConfig{
		{
			ID:       1,
			Name:     "OverlapIndexer",
			Kind:     domain.IndexerKindTorznab,
			Enabled:  true,
			Priority: 25,
			Settings: domain.TorznabSettings{
				BaseURL:    srv.URL,
				APIKey:     "test-key",
				Categories: []int{2000},
			},
		},
	}

	res := hub.SearchMovies(context.Background(), configs, nil, indexer.MovieQuery{Title: "Dune", Year: 2021})
	if len(res.Errors) != 0 {
		t.Fatalf("unexpected search errors: %+v", res.Errors)
	}
	if len(res.Parsed) != 1 {
		t.Fatalf("expected 1 deduplicated release (preserving input-order key bridging), got %d: %+v", len(res.Parsed), res.Parsed)
	}
	if res.Parsed[0].Release.GUID != "guid-2" {
		t.Fatalf("expected higher-seeder winner guid-2, got %q", res.Parsed[0].Release.GUID)
	}
	if len(res.AllParsed) != 3 {
		t.Fatalf("expected 3 raw sorted releases in AllParsed, got %d", len(res.AllParsed))
	}
	if res.AllParsed[0].Release.Seeders == nil || *res.AllParsed[0].Release.Seeders != 50 ||
		res.AllParsed[1].Release.Seeders == nil || *res.AllParsed[1].Release.Seeders != 10 ||
		res.AllParsed[2].Release.Seeders == nil || *res.AllParsed[2].Release.Seeders != 5 {
		t.Fatalf("expected AllParsed sorted by seeders [50, 10, 5], got %+v", res.AllParsed)
	}
}
