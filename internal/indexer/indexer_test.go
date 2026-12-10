package indexer_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
)

func TestNewClientValidation(t *testing.T) {
	_, err := indexer.NewClient(domain.IndexerConfig{
		Kind: domain.IndexerKindTorznab,
		Name: "MissingSettings",
	})
	if err == nil {
		t.Fatal("expected error for missing settings")
	}

	_, err = indexer.NewClient(domain.IndexerConfig{
		Kind: domain.IndexerKindTorznab,
		Name: "InvalidURL",
		Settings: domain.TorznabSettings{
			BaseURL: "ftp://example.com",
			APIKey:  "secret-key",
		},
	})
	if err == nil {
		t.Fatal("expected error for non-http scheme")
	}
}

func TestCapabilitiesTestTorznabAndNewznab(t *testing.T) {
	const apiKey = "super-secret-caps-key"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		if q.Get("t") != "caps" || q.Get("apikey") != apiKey {
			t.Fatalf("unexpected caps query: %v", q)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <server version="1.0" title="Prowlarr"/>
  <searching>
    <search available="yes" supportedParams="q"/>
    <movie-search available="yes" supportedParams="q,imdbid,tmdbid"/>
  </searching>
  <categories>
    <category id="2000" name="Movies">
      <subcat id="2040" name="Movies/HD"/>
      <subcat id="2045" name="Movies/UHD"/>
    </category>
    <category id="5000" name="TV"/>
  </categories>
</caps>`)
	}))
	defer srv.Close()

	for _, kind := range []domain.IndexerKind{domain.IndexerKindTorznab, domain.IndexerKindNewznab} {
		t.Run(string(kind), func(t *testing.T) {
			var settings domain.IndexerSettings
			if kind == domain.IndexerKindTorznab {
				settings = domain.TorznabSettings{BaseURL: srv.URL, APIKey: apiKey}
			} else {
				settings = domain.NewznabSettings{BaseURL: srv.URL, APIKey: apiKey}
			}
			client, err := indexer.NewClient(domain.IndexerConfig{
				ID:       1,
				Kind:     kind,
				Name:     "TestIndexer",
				Enabled:  true,
				Settings: settings,
			})
			if err != nil {
				t.Fatalf("NewClient failed: %v", err)
			}

			caps, err := client.Test(context.Background())
			if err != nil {
				t.Fatalf("Test failed: %v", err)
			}
			if !caps.SearchAvailable || !caps.MovieSearchAvailable {
				t.Fatalf("expected search and movie-search available, got %+v", caps)
			}
			if !caps.SupportsTMDBID || !caps.SupportsIMDbID {
				t.Fatalf("expected TMDB and IMDb support, got %+v", caps)
			}
			if len(caps.Categories) != 2 || len(caps.Categories[0].Subcategories) != 2 {
				t.Fatalf("unexpected categories: %#v", caps.Categories)
			}
			if caps.Categories[0].Subcategories[0].ID != 2040 || caps.Categories[0].Subcategories[1].Name != "Movies/UHD" {
				t.Fatalf("unexpected subcategories: %#v", caps.Categories[0].Subcategories)
			}
		})
	}
}

func TestFetchRSSAndAttrsTorznabAndNewznab(t *testing.T) {
	const apiKey = "rss-secret-key"

	t.Run("torznab RSS with attrs and flags", func(t *testing.T) {
		var gotQuery string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:atom="http://www.w3.org/2005/Atom" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>Mock Torznab</title>
    <atom:link href="http://example.com/self" rel="self" type="application/rss+xml"/>
    <item>
      <title>Fight.Club.1999.1080p.BluRay.x264-SPARKS</title>
      <guid isPermaLink="false">guid-1</guid>
      <link>https://indexer.example/details/1</link>
      <atom:link href="https://indexer.example/atom-should-be-ignored" rel="alternate"/>
      <comments>https://indexer.example/comments/1</comments>
      <pubDate>Mon, 02 Jan 2026 15:04:05 +0000</pubDate>
      <enclosure url="https://indexer.example/download/1.torrent" length="1000" type="application/x-bittorrent"/>
      <torznab:attr name="size" value="8589934592"/>
      <torznab:attr name="seeders" value="45"/>
      <torznab:attr name="leechers" value="5"/>
      <torznab:attr name="infohash" value="AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"/>
      <torznab:attr name="magneturl" value="magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"/>
      <torznab:attr name="imdb" value="0137523"/>
      <torznab:attr name="tmdbid" value="550"/>
      <torznab:attr name="downloadvolumefactor" value="0"/>
      <torznab:attr name="uploadvolumefactor" value="2"/>
      <torznab:attr name="tag" value="internal,scene"/>
    </item>
    <item>
      <title>Dune.2021.2160p.WEB-DL-FLUX</title>
      <guid>guid-2</guid>
      <link>https://indexer.example/download/2.torrent</link>
      <pubDate>2026-02-01T12:00:00Z</pubDate>
      <torznab:attr name="downloadvolumefactor" value="0.5"/>
      <torznab:attr name="seeders" value="10"/>
      <torznab:attr name="peers" value="14"/>
    </item>
  </channel>
</rss>`)
		}))
		defer srv.Close()

		client, err := indexer.NewClient(domain.IndexerConfig{
			ID:       7,
			Kind:     domain.IndexerKindTorznab,
			Name:     "TorrentIdx",
			Priority: 15,
			Settings: domain.TorznabSettings{
				BaseURL:              srv.URL,
				APIPath:              "/api",
				APIKey:               apiKey,
				Categories:           []int{2000, 2040},
				AdditionalParameters: "&extended=1",
			},
		})
		if err != nil {
			t.Fatalf("NewClient failed: %v", err)
		}

		releases, err := client.FetchRSS(context.Background())
		if err != nil {
			t.Fatalf("FetchRSS failed: %v", err)
		}
		if !strings.Contains(gotQuery, "t=movie") || !strings.Contains(gotQuery, "cat=2000%2C2040") || !strings.Contains(gotQuery, "extended=1") {
			t.Fatalf("unexpected query params: %q", gotQuery)
		}
		if len(releases) != 2 {
			t.Fatalf("expected 2 releases, got %d", len(releases))
		}

		r1 := releases[0]
		if r1.Protocol != domain.ProtocolTorrent || r1.IndexerID != 7 || r1.Indexer != "TorrentIdx" || r1.IndexerPriority != 15 {
			t.Fatalf("unexpected indexer metadata: %+v", r1)
		}
		if r1.DownloadURL != "https://indexer.example/download/1.torrent" || r1.InfoURL != "https://indexer.example/details/1" || r1.CommentURL != "https://indexer.example/comments/1" {
			t.Fatalf("unexpected URLs: download=%q info=%q comment=%q", r1.DownloadURL, r1.InfoURL, r1.CommentURL)
		}
		if r1.Size != 8589934592 {
			t.Fatalf("expected attr size 8589934592, got %d", r1.Size)
		}
		if r1.Seeders == nil || *r1.Seeders != 45 || r1.Peers == nil || *r1.Peers != 50 {
			t.Fatalf("unexpected seeders/peers: seeders=%v peers=%v", r1.Seeders, r1.Peers)
		}
		if r1.InfoHash != strings.Repeat("a", 40) || r1.IMDbID != "tt0137523" || r1.TMDBID != 550 {
			t.Fatalf("unexpected IDs: hash=%q imdb=%q tmdb=%d", r1.InfoHash, r1.IMDbID, r1.TMDBID)
		}
		if !r1.IndexerFlags.Has(domain.IndexerFlagGFreeleech) ||
			!r1.IndexerFlags.Has(domain.IndexerFlagGDoubleUpload) ||
			!r1.IndexerFlags.Has(domain.IndexerFlagGInternal) ||
			!r1.IndexerFlags.Has(domain.IndexerFlagGScene) {
			t.Fatalf("missing expected indexer flags: %v", r1.IndexerFlags)
		}
		if r1.PublishDate.IsZero() {
			t.Fatal("expected parsed publish date")
		}

		r2 := releases[1]
		if r2.DownloadURL != "https://indexer.example/download/2.torrent" {
			t.Fatalf("expected link fallback for DownloadURL, got %q", r2.DownloadURL)
		}
		if !r2.IndexerFlags.Has(domain.IndexerFlagGHalfleech) {
			t.Fatalf("expected GHalfleech flag, got %v", r2.IndexerFlags)
		}
		if r2.Peers == nil || *r2.Peers != 14 {
			t.Fatalf("expected peers=14, got %v", r2.Peers)
		}
	})

	t.Run("newznab RSS with undeclared namespace attr", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>Arrival.2016.1080p.BluRay.x264-GROUP</title>
      <guid>nzb-1</guid>
      <pubDate>Tue, 03 Feb 26 10:20:30 UTC</pubDate>
      <enclosure url="https://nzb.example/get/1.nzb" length="5000000000" type="application/x-nzb"/>
      <newznab:attr name="imdbid" value="tt2543164"/>
      <newznab:attr name="language" value="English"/>
    </item>
  </channel>
</rss>`)
		}))
		defer srv.Close()

		client, err := indexer.NewClient(domain.IndexerConfig{
			ID:      8,
			Kind:    domain.IndexerKindNewznab,
			Name:    "UsenetIdx",
			Enabled: true,
			Settings: domain.NewznabSettings{
				BaseURL: srv.URL,
				APIKey:  apiKey,
			},
		})
		if err != nil {
			t.Fatalf("NewClient failed: %v", err)
		}
		releases, err := client.FetchRSS(context.Background())
		if err != nil {
			t.Fatalf("FetchRSS failed: %v", err)
		}
		if len(releases) != 1 {
			t.Fatalf("expected 1 release, got %d", len(releases))
		}
		if releases[0].Protocol != domain.ProtocolUsenet || releases[0].Size != 5000000000 || releases[0].IMDbID != "tt2543164" {
			t.Fatalf("unexpected usenet release: %+v", releases[0])
		}
		if len(releases[0].Languages) != 1 || releases[0].Languages[0].ID != domain.LanguageEnglish.ID {
			t.Fatalf("unexpected languages: %#v", releases[0].Languages)
		}
	})
}

func TestSearchMovieQueries(t *testing.T) {
	var queries []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		queries = append(queries, map[string]string{
			"t":      q.Get("t"),
			"tmdbid": q.Get("tmdbid"),
			"imdbid": q.Get("imdbid"),
			"q":      q.Get("q"),
		})
		_, _ = fmt.Fprint(w, `<rss version="2.0"><channel></channel></rss>`)
	}))
	defer srv.Close()

	client, err := indexer.NewClient(domain.IndexerConfig{
		ID:   1,
		Kind: domain.IndexerKindTorznab,
		Name: "SearchTest",
		Settings: domain.TorznabSettings{
			BaseURL: srv.URL,
			APIKey:  "k",
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	if _, err := client.SearchMovie(context.Background(), indexer.MovieQuery{TMDBID: 550}); err != nil {
		t.Fatalf("TMDB search failed: %v", err)
	}
	if _, err := client.SearchMovie(context.Background(), indexer.MovieQuery{IMDbID: "tt0137523"}); err != nil {
		t.Fatalf("IMDb search failed: %v", err)
	}
	if _, err := client.SearchMovie(context.Background(), indexer.MovieQuery{Title: "Fight Club", Year: 1999}); err != nil {
		t.Fatalf("Title+Year search failed: %v", err)
	}

	if len(queries) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(queries))
	}
	if queries[0]["t"] != "movie" || queries[0]["tmdbid"] != "550" || queries[0]["q"] != "" {
		t.Fatalf("unexpected TMDB query: %#v", queries[0])
	}
	if queries[1]["t"] != "movie" || queries[1]["imdbid"] != "0137523" || queries[1]["q"] != "" {
		t.Fatalf("unexpected IMDb query (must strip tt prefix): %#v", queries[1])
	}
	if queries[2]["t"] != "movie" || queries[2]["q"] != "Fight Club 1999" {
		t.Fatalf("unexpected title+year fallback query: %#v", queries[2])
	}

	// RemoveYear option
	noYearClient, err := indexer.NewClient(domain.IndexerConfig{
		ID:   2,
		Kind: domain.IndexerKindNewznab,
		Name: "NoYear",
		Settings: domain.NewznabSettings{
			BaseURL:    srv.URL,
			APIKey:     "k",
			RemoveYear: true,
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	if _, err := noYearClient.SearchMovie(context.Background(), indexer.MovieQuery{Title: "Fight Club", Year: 1999}); err != nil {
		t.Fatalf("Title search with RemoveYear failed: %v", err)
	}
	if queries[3]["q"] != "Fight Club" {
		t.Fatalf("expected year stripped when RemoveYear=true, got %#v", queries[3])
	}
}

func TestFetchDownloadTorrentMagnetRedirectAndNZB(t *testing.T) {
	torrentBytes, err := indexer.BuildTorrent("Blade.Runner.2049.mkv", []byte("movie-bytes"), "https://tracker.test/ann")
	if err != nil {
		t.Fatalf("BuildTorrent failed: %v", err)
	}
	wantMeta, err := indexer.ParseTorrent(torrentBytes)
	if err != nil {
		t.Fatalf("ParseTorrent failed: %v", err)
	}

	magnetTarget := "magnet:?xt=urn:btih:" + wantMeta.InfoHashV1 + "&dn=Blade+Runner+2049"
	nzbBytes := []byte(`<?xml version="1.0" encoding="utf-8"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file subject="test"><segments><segment bytes="10" number="1">msg@id</segment></segments></file></nzb>`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.Header().Set("Content-Disposition", `attachment; filename="Blade.Runner.2049.torrent"`)
			_, _ = w.Write(torrentBytes)
		case "/redirect-magnet":
			http.Redirect(w, r, magnetTarget, http.StatusFound)
		case "/download.nzb":
			w.Header().Set("Content-Type", "application/x-nzb")
			w.Header().Set("Content-Disposition", `attachment; filename="Blade.Runner.2049.nzb"`)
			_, _ = w.Write(nzbBytes)
		case "/oversized":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			chunk := bytes.Repeat([]byte("A"), 1<<20)
			for i := 0; i < 17; i++ {
				_, _ = w.Write(chunk)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	torzClient, err := indexer.NewClient(domain.IndexerConfig{
		ID:       1,
		Kind:     domain.IndexerKindTorznab,
		Name:     "Torz",
		Settings: domain.TorznabSettings{BaseURL: srv.URL, APIKey: "secret"},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	t.Run("torrent payload", func(t *testing.T) {
		payload, err := torzClient.FetchDownload(context.Background(), srv.URL+"/download.torrent")
		if err != nil {
			t.Fatalf("FetchDownload torrent failed: %v", err)
		}
		if payload.Protocol != domain.ProtocolTorrent || payload.Filename != "Blade.Runner.2049.torrent" {
			t.Fatalf("unexpected payload metadata: %+v", payload)
		}
		if payload.Torrent == nil || payload.Torrent.InfoHash != wantMeta.InfoHashV1 {
			t.Fatalf("expected parsed torrent infohash %q, got %+v", wantMeta.InfoHashV1, payload.Torrent)
		}
		if !bytes.Equal(payload.Data, torrentBytes) {
			t.Fatal("torrent bytes mismatch")
		}
	})

	t.Run("HTTP 302 redirect to magnet URI", func(t *testing.T) {
		payload, err := torzClient.FetchDownload(context.Background(), srv.URL+"/redirect-magnet")
		if err != nil {
			t.Fatalf("FetchDownload magnet redirect failed: %v", err)
		}
		if payload.Protocol != domain.ProtocolTorrent || payload.Data != nil || payload.MagnetURL != magnetTarget {
			t.Fatalf("unexpected magnet redirect payload: %+v", payload)
		}
		if payload.Magnet == nil || payload.Magnet.InfoHashV1 != wantMeta.InfoHashV1 || payload.Magnet.DisplayName != "Blade Runner 2049" {
			t.Fatalf("unexpected parsed magnet: %+v", payload.Magnet)
		}
	})

	t.Run("nzb payload", func(t *testing.T) {
		nzbClient, err := indexer.NewClient(domain.IndexerConfig{
			ID:       2,
			Kind:     domain.IndexerKindNewznab,
			Name:     "Newz",
			Settings: domain.NewznabSettings{BaseURL: srv.URL, APIKey: "secret"},
		})
		if err != nil {
			t.Fatalf("NewClient failed: %v", err)
		}
		payload, err := nzbClient.FetchDownload(context.Background(), srv.URL+"/download.nzb")
		if err != nil {
			t.Fatalf("FetchDownload nzb failed: %v", err)
		}
		if payload.Protocol != domain.ProtocolUsenet || payload.Filename != "Blade.Runner.2049.nzb" {
			t.Fatalf("unexpected nzb metadata: %+v", payload)
		}
		if !bytes.Equal(payload.Data, nzbBytes) {
			t.Fatal("nzb bytes mismatch")
		}
	})

	t.Run("enforces bounded download size", func(t *testing.T) {
		_, err := torzClient.FetchDownload(context.Background(), srv.URL+"/oversized")
		if !errors.Is(err, indexer.ErrInvalidResponse) {
			t.Fatalf("expected ErrInvalidResponse for oversized payload, got %v", err)
		}
	})
}

func TestIndexerErrorsAndSecretRedaction(t *testing.T) {
	const apiKey = "top-secret-apikey-98765"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("t") {
		case "caps":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<error code="100" description="Incorrect user credentials for apikey=%s"/>`, apiKey)
		case "movie":
			if r.URL.Query().Get("q") == "xmlratelimit" {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = fmt.Fprint(w, `<error code="500" description="Request limit reached"/>`)
				return
			}
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprintf(w, `<error code="429" description="Too many requests for %s"/>`, apiKey)
		}
	}))
	defer srv.Close()

	client, err := indexer.NewClient(domain.IndexerConfig{
		ID:       1,
		Kind:     domain.IndexerKindTorznab,
		Name:     "ErrIdx",
		Settings: domain.TorznabSettings{BaseURL: srv.URL, APIKey: apiKey},
	}, indexer.WithRedactor(config.NewRedactor("extra-secret")))
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// XML code 100 -> ErrUnauthorized + redaction
	_, err = client.Test(context.Background())
	if !errors.Is(err, indexer.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("error leaked API key: %s", err.Error())
	}

	// XML code 500 -> ErrRateLimited
	_, err = client.SearchMovie(context.Background(), indexer.MovieQuery{Title: "xmlratelimit"})
	if !errors.Is(err, indexer.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for Newznab code 500, got %v", err)
	}

	// HTTP 429 with Retry-After -> ErrRateLimited + RetryAfter + redaction
	_, err = client.SearchMovie(context.Background(), indexer.MovieQuery{Title: "httpratelimit"})
	if !errors.Is(err, indexer.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for HTTP 429, got %v", err)
	}
	var idxErr *indexer.IndexerError
	if !errors.As(err, &idxErr) || idxErr.RetryAfter != 120*time.Second {
		t.Fatalf("expected IndexerError with RetryAfter=120s, got %#v", err)
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("429 error leaked API key: %s", err.Error())
	}

	// Transport error -> ErrTransient + redaction of URL query apikey
	closedSrv := httptest.NewServer(http.NewServeMux())
	closedSrv.Close()
	downClient, err := indexer.NewClient(domain.IndexerConfig{
		ID:       2,
		Kind:     domain.IndexerKindTorznab,
		Name:     "DownIdx",
		Settings: domain.TorznabSettings{BaseURL: closedSrv.URL, APIKey: apiKey},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	_, err = downClient.FetchRSS(context.Background())
	if !errors.Is(err, indexer.ErrTransient) {
		t.Fatalf("expected ErrTransient for transport failure, got %v", err)
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("transport error leaked API key: %s", err.Error())
	}
}

func TestBackoffTrackerProgressionResetAndConcurrency(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tracker := indexer.NewBackoffTracker(indexer.WithBackoffClock(func() time.Time {
		return now
	}))

	// Progression: 5m -> 10m -> 20m -> 40m -> ... capped at 24h.
	wantBackoffs := []time.Duration{
		5 * time.Minute,
		10 * time.Minute,
		20 * time.Minute,
		40 * time.Minute,
		80 * time.Minute,
		160 * time.Minute,
		320 * time.Minute,
		640 * time.Minute,
		1280 * time.Minute,
		24 * time.Hour,
		24 * time.Hour,
	}
	for i, want := range wantBackoffs {
		until := tracker.RecordFailure(1, 0)
		got := until.Sub(now)
		if got != want {
			t.Fatalf("failure %d: got backoff %v, want %v", i+1, got, want)
		}
		blocked, blkUntil := tracker.IsBlocked(1)
		if !blocked || !blkUntil.Equal(until) {
			t.Fatalf("expected blocked until %v, got blocked=%v until=%v", until, blocked, blkUntil)
		}
	}

	// Explicit Retry-After larger than backoff is honored.
	until := tracker.RecordFailure(2, 48*time.Hour)
	if got := until.Sub(now); got != 48*time.Hour {
		t.Fatalf("expected explicit Retry-After 48h, got %v", got)
	}

	// Unblocks once clock reaches BlockedUntil.
	now = now.Add(48 * time.Hour)
	if blocked, _ := tracker.IsBlocked(2); blocked {
		t.Fatal("expected block to expire when clock reaches BlockedUntil")
	}

	// RecordSuccess resets failure count and backoff.
	tracker.RecordSuccess(1)
	st := tracker.Status(1)
	if st.FailureCount != 0 || st.Blocked || !st.BlockedUntil.IsZero() {
		t.Fatalf("expected reset state after RecordSuccess, got %+v", st)
	}
	if next := tracker.RecordFailure(1, 0); next.Sub(now) != 5*time.Minute {
		t.Fatalf("expected reset backoff to 5m, got %v", next.Sub(now))
	}

	// Concurrency safety check under -race.
	concurrent := indexer.NewBackoffTracker()
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for step := range 50 {
				concurrent.RecordFailure(id%4, time.Duration(step)*time.Millisecond)
				_, _ = concurrent.IsBlocked(id % 4)
				_ = concurrent.Status(id % 4)
				if step%10 == 0 {
					concurrent.RecordSuccess(id % 4)
				}
			}
		}(int64(g))
	}
	wg.Wait()
}

func TestParseTorznabXML_AppendsAndDeduplicatesRepeatedLanguageAttrs(t *testing.T) {
	feed := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>MultiLang Feed</title>
    <item>
      <title>Inception.2010.1080p.BluRay.MULTi-GRP</title>
      <guid isPermaLink="false">multilang-1</guid>
      <link>https://indexer.example/download/multilang.torrent</link>
      <torznab:attr name="language" value="English"/>
      <torznab:attr name="language" value="French"/>
      <torznab:attr name="language" value="English"/>
      <torznab:attr name="language" value="German"/>
    </item>
  </channel>
</rss>`)

	releases, err := indexer.ParseTorznabXML(feed, domain.IndexerConfig{
		ID:   1,
		Kind: domain.IndexerKindTorznab,
		Name: "MultiLang",
	})
	if err != nil {
		t.Fatalf("ParseTorznabXML failed: %v", err)
	}
	if len(releases) != 1 {
		t.Fatalf("expected 1 release, got %d", len(releases))
	}
	want := []domain.Language{domain.LanguageEnglish, domain.LanguageFrench, domain.LanguageGerman}
	got := releases[0].Languages
	if len(got) != len(want) {
		t.Fatalf("languages = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].ID != want[i].ID {
			t.Fatalf("languages[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
