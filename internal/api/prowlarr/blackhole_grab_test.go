package prowlarr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestDownloadClientProtocolReadsBlackholeSettingAndDefaultsToTorrent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cfg  domain.DownloadClientConfig
		want domain.Protocol
	}{
		{
			name: "blackhole usenet value",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindBlackhole,
				Settings: domain.BlackholeSettings{Protocol: domain.ProtocolUsenet},
			},
			want: domain.ProtocolUsenet,
		},
		{
			name: "blackhole usenet pointer",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindBlackhole,
				Settings: &domain.BlackholeSettings{Protocol: domain.ProtocolUsenet},
			},
			want: domain.ProtocolUsenet,
		},
		{
			name: "blackhole torrent value",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindBlackhole,
				Settings: domain.BlackholeSettings{Protocol: domain.ProtocolTorrent},
			},
			want: domain.ProtocolTorrent,
		},
		{
			name: "blackhole invalid protocol falls back to torrent",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindBlackhole,
				Settings: domain.BlackholeSettings{Protocol: domain.Protocol("invalid")},
			},
			want: domain.ProtocolTorrent,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := downloadClientProtocol(tc.cfg); got != tc.want {
				t.Fatalf("downloadClientProtocol() = %q, want %q", got, tc.want)
			}
		})
	}
}

type nzbFetchStubClient struct {
	stubProwlarrClient
	fetchFn func(ctx context.Context, downloadURL string) (*indexer.DownloadedPayload, error)
}

func (c *nzbFetchStubClient) FetchDownload(ctx context.Context, downloadURL string) (*indexer.DownloadedPayload, error) {
	return c.fetchFn(ctx, downloadURL)
}

func TestUsenetBlackholeGrabFetchesAndWritesNZB(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	blackholeDir := filepath.Join(tmpDir, "nzb-blackhole")
	if err := os.MkdirAll(blackholeDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	bhSettings, _ := json.Marshal(domain.BlackholeSettings{
		Protocol: domain.ProtocolUsenet,
		Folder:   blackholeDir,
	})
	if _, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindBlackhole),
		Name:         "UsenetBlackhole",
		Enabled:      1,
		Priority:     1,
		TagsJson:     "[]",
		SettingsJson: string(bhSettings),
	}); err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	nzbIdxSettings, _ := json.Marshal(domain.NewznabSettings{
		BaseURL:    "https://nzb.example.com",
		APIPath:    "/api",
		APIKey:     "secret-key",
		Categories: []int{2000},
	})
	idxRow, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindNewznab),
		Name:                    "TestNewznab",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                "[]",
		SettingsJson:            string(nzbIdxSettings),
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}

	const nzbBody1 = "<?xml version=\"1.0\"?><nzb><file subject=\"Test.Release.1\"/></nzb>"
	const nzbBody2 = "<?xml version=\"1.0\"?><nzb><file subject=\"Test.Release.2\"/></nzb>"
	const trustedURL1 = "https://nzb.example.com/api?t=get&id=1"
	const trustedURL2 = "https://nzb.example.com/api?t=get&id=2"

	var fetchedURL string
	var fetchErr error
	var overridePayload *indexer.DownloadedPayload
	srv, err := NewServer(ServerConfig{
		Store:  st,
		APIKey: "test-key",
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			return download.NewClient(cfg)
		},
		IndexerClientFactory: func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (indexer.Client, error) {
			return &nzbFetchStubClient{
				stubProwlarrClient: stubProwlarrClient{cfg: cfg, proxy: proxy},
				fetchFn: func(_ context.Context, downloadURL string) (*indexer.DownloadedPayload, error) {
					fetchedURL = downloadURL
					if fetchErr != nil {
						return nil, fetchErr
					}
					if overridePayload != nil {
						return overridePayload, nil
					}
					body := nzbBody1
					if downloadURL == trustedURL2 {
						body = nzbBody2
					}
					return &indexer.DownloadedPayload{
						Protocol: domain.ProtocolUsenet,
						Filename: "api",
						Data:     []byte(body),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srv.cache.put([]indexer.ParsedRelease{
		{
			Release: domain.ReleaseInfo{
				IndexerID:   idxRow.ID,
				Indexer:     "TestNewznab",
				GUID:        "nzb-guid-1",
				Title:       "Test.Release.2026.1080p",
				DownloadURL: trustedURL1,
				Protocol:    domain.ProtocolUsenet,
			},
			Attrs: indexer.ReleaseAttrs{Categories: []int{2000}},
		},
		{
			Release: domain.ReleaseInfo{
				IndexerID:   idxRow.ID,
				Indexer:     "TestNewznab",
				GUID:        "nzb-guid-2",
				Title:       "Test.Release.2026.1080p",
				DownloadURL: trustedURL2,
				Protocol:    domain.ProtocolUsenet,
			},
			Attrs: indexer.ReleaseAttrs{Categories: []int{2000}},
		},
	})

	// 1) Protocol mismatch (torrent bytes or magnet redirect for Usenet blackhole) must fail and leave directory empty.
	for _, tc := range []struct {
		name    string
		payload *indexer.DownloadedPayload
	}{
		{
			name: "torrent_bytes_for_usenet_blackhole",
			payload: &indexer.DownloadedPayload{
				Protocol: domain.ProtocolTorrent,
				Filename: "wrong.torrent",
				Data:     []byte("d8:announce10:http://a.be"),
			},
		},
		{
			name: "magnet_redirect_for_usenet_blackhole",
			payload: &indexer.DownloadedPayload{
				Protocol:  domain.ProtocolTorrent,
				MagnetURL: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
			},
		},
	} {
		overridePayload = tc.payload
		mismatchBody, _ := json.Marshal(SearchGrabRequest{
			IndexerID:   idxRow.ID,
			GUID:        "nzb-guid-1",
			DownloadURL: "https://other.example/download",
			Protocol:    string(domain.ProtocolUsenet),
		})
		mReq := httptest.NewRequest(http.MethodPost, "/api/v1/search", bytes.NewReader(mismatchBody))
		mReq.Header.Set("X-Api-Key", "test-key")
		mReq.Header.Set("Content-Type", "application/json")
		mRec := httptest.NewRecorder()
		srv.ServeHTTP(mRec, mReq)
		if mRec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400 on protocol mismatch, got %d (%s)", tc.name, mRec.Code, mRec.Body.String())
		}
		entries, rerr := os.ReadDir(blackholeDir)
		if rerr != nil {
			t.Fatalf("ReadDir blackholeDir: %v", rerr)
		}
		if len(entries) != 0 {
			t.Fatalf("%s: expected blackhole directory to remain empty, found %d entries", tc.name, len(entries))
		}
	}
	overridePayload = nil

	// 2) Submit distinct untrusted DownloadURL in request; verify FetchDownload receives trustedURL1.
	grabBody1, _ := json.Marshal(SearchGrabRequest{
		IndexerID:   idxRow.ID,
		GUID:        "nzb-guid-1",
		DownloadURL: "https://other.example/download",
	})
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/search", bytes.NewReader(grabBody1))
	req1.Header.Set("X-Api-Key", "test-key")
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/search grab 1 failed: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if fetchedURL != trustedURL1 {
		t.Fatalf("expected FetchDownload(%q), got %q", trustedURL1, fetchedURL)
	}

	// 3) Grab a second distinct GUID sharing the same endpoint basename ("api") and title; both queued .nzb files must survive.
	grabBody2, _ := json.Marshal(SearchGrabRequest{
		IndexerID:   idxRow.ID,
		GUID:        "nzb-guid-2",
		DownloadURL: "https://other.example/download2",
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/search", bytes.NewReader(grabBody2))
	req2.Header.Set("X-Api-Key", "test-key")
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/search grab 2 failed: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if fetchedURL != trustedURL2 {
		t.Fatalf("expected FetchDownload(%q), got %q", trustedURL2, fetchedURL)
	}

	entries, err := os.ReadDir(blackholeDir)
	if err != nil {
		t.Fatalf("ReadDir blackholeDir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 distinct queued NZB files, got %d", len(entries))
	}
	seenBodies := make(map[string]bool)
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".nzb" {
			t.Fatalf("expected .nzb extension on queued file, got %q", e.Name())
		}
		if e.Name() == "api.nzb" {
			t.Fatalf("blackhole file should not be named after shared endpoint basename %q", e.Name())
		}
		raw, rerr := os.ReadFile(filepath.Join(blackholeDir, e.Name()))
		if rerr != nil {
			t.Fatalf("ReadFile %q: %v", e.Name(), rerr)
		}
		seenBodies[string(raw)] = true
	}
	if !seenBodies[nzbBody1] || !seenBodies[nzbBody2] {
		t.Fatalf("expected both NZB payloads preserved on disk, got %+v", seenBodies)
	}

	// 4) Fetch errors must propagate as failed grabs.
	fetchErr = errors.New("upstream 502")
	reqErr := httptest.NewRequest(http.MethodPost, "/api/v1/search", bytes.NewReader(grabBody1))
	reqErr.Header.Set("X-Api-Key", "test-key")
	reqErr.Header.Set("Content-Type", "application/json")
	recErr := httptest.NewRecorder()
	srv.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when FetchDownload fails, got %d (%s)", recErr.Code, recErr.Body.String())
	}
}

func TestBlackholeGrabUsesSingleCacheSnapshot(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	blackholeDir := filepath.Join(tmpDir, "nzb-snapshot")
	if err := os.MkdirAll(blackholeDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	bhSettings, _ := json.Marshal(domain.BlackholeSettings{
		Protocol: domain.ProtocolUsenet,
		Folder:   blackholeDir,
	})
	if _, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindBlackhole),
		Name:         "UsenetBlackhole",
		Enabled:      1,
		Priority:     1,
		TagsJson:     "[]",
		SettingsJson: string(bhSettings),
	}); err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	nzbIdxSettings, _ := json.Marshal(domain.NewznabSettings{
		BaseURL:    "https://nzb.example.com",
		APIPath:    "/api",
		APIKey:     "secret-key",
		Categories: []int{2000},
	})
	idxRow, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindNewznab),
		Name:                    "SnapshotNewznab",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                "[]",
		SettingsJson:            string(nzbIdxSettings),
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}

	const trustedURL = "https://nzb.example.com/api?t=get&id=snap-1"
	var fetchedURL string
	var srv *Server
	srv, err = NewServer(ServerConfig{
		Store:  st,
		APIKey: "test-key",
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			// Simulate concurrent TTL expiry or cache eviction AFTER handleGrabSearchResult took its snapshot.
			srv.cache.mu.Lock()
			for srv.cache.head != nil {
				srv.cache.removeLocked(srv.cache.head)
			}
			srv.cache.mu.Unlock()
			return download.NewClient(cfg)
		},
		IndexerClientFactory: func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (indexer.Client, error) {
			return &nzbFetchStubClient{
				stubProwlarrClient: stubProwlarrClient{cfg: cfg, proxy: proxy},
				fetchFn: func(_ context.Context, downloadURL string) (*indexer.DownloadedPayload, error) {
					fetchedURL = downloadURL
					return &indexer.DownloadedPayload{
						Protocol: domain.ProtocolUsenet,
						Filename: "api",
						Data:     []byte("<?xml version=\"1.0\"?><nzb/>"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srv.cache.put([]indexer.ParsedRelease{{
		Release: domain.ReleaseInfo{
			IndexerID:   idxRow.ID,
			Indexer:     "SnapshotNewznab",
			GUID:        "snap-guid-1",
			Title:       "Snapshot.Release.2026.1080p",
			DownloadURL: trustedURL,
			Protocol:    domain.ProtocolUsenet,
		},
	}})

	body, _ := json.Marshal(SearchGrabRequest{
		IndexerID: idxRow.ID,
		GUID:      "snap-guid-1",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/search", bytes.NewReader(body))
	req.Header.Set("X-Api-Key", "test-key")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 even after mid-grab cache eviction, got %d (%s)", rec.Code, rec.Body.String())
	}
	if fetchedURL != trustedURL {
		t.Fatalf("expected FetchDownload(%q), got %q", trustedURL, fetchedURL)
	}
}

func TestBlackholeRedirectedMagnetUsesReleaseSpecificFilename(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	blackholeDir := filepath.Join(tmpDir, "torrent-blackhole")
	if err := os.MkdirAll(blackholeDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	bhSettings, _ := json.Marshal(domain.BlackholeSettings{
		Protocol:            domain.ProtocolTorrent,
		Folder:              blackholeDir,
		SaveMagnetFiles:     true,
		MagnetFileExtension: ".mag",
	})
	if _, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindBlackhole),
		Name:         "TorrentBlackhole",
		Enabled:      1,
		Priority:     1,
		TagsJson:     "[]",
		SettingsJson: string(bhSettings),
	}); err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	torzIdxSettings, _ := json.Marshal(domain.TorznabSettings{
		BaseURL:    "https://torz.example.com",
		APIPath:    "/api",
		APIKey:     "secret-key",
		Categories: []int{2000},
	})
	idxRow, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "TestTorznab",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                "[]",
		SettingsJson:            string(torzIdxSettings),
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}

	const magnet1 = "magnet:?xt=urn:btih:1111111111111111111111111111111111111111&dn=Shared.Release"
	const magnet2 = "magnet:?xt=urn:btih:2222222222222222222222222222222222222222&dn=Shared.Release"
	const dlURL1 = "https://torz.example.com/api?t=get&id=m1"
	const dlURL2 = "https://torz.example.com/api?t=get&id=m2"

	srv, err := NewServer(ServerConfig{
		Store:  st,
		APIKey: "test-key",
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			return download.NewClient(cfg)
		},
		IndexerClientFactory: func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (indexer.Client, error) {
			return &nzbFetchStubClient{
				stubProwlarrClient: stubProwlarrClient{cfg: cfg, proxy: proxy},
				fetchFn: func(_ context.Context, downloadURL string) (*indexer.DownloadedPayload, error) {
					m := magnet1
					if downloadURL == dlURL2 {
						m = magnet2
					}
					return &indexer.DownloadedPayload{
						Protocol:  domain.ProtocolTorrent,
						MagnetURL: m,
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srv.cache.put([]indexer.ParsedRelease{
		{
			Release: domain.ReleaseInfo{
				IndexerID:   idxRow.ID,
				Indexer:     "TestTorznab",
				GUID:        "mag-guid-1",
				Title:       "Shared.Release.2026.1080p",
				DownloadURL: dlURL1,
				Protocol:    domain.ProtocolTorrent,
			},
		},
		{
			Release: domain.ReleaseInfo{
				IndexerID:   idxRow.ID,
				Indexer:     "TestTorznab",
				GUID:        "mag-guid-2",
				Title:       "Shared.Release.2026.1080p",
				DownloadURL: dlURL2,
				Protocol:    domain.ProtocolTorrent,
			},
		},
	})

	for _, guid := range []string{"mag-guid-1", "mag-guid-2"} {
		body, _ := json.Marshal(SearchGrabRequest{
			IndexerID: idxRow.ID,
			GUID:      guid,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/search", bytes.NewReader(body))
		req.Header.Set("X-Api-Key", "test-key")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("grab %s failed: status=%d body=%s", guid, rec.Code, rec.Body.String())
		}
	}

	entries, err := os.ReadDir(blackholeDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 distinct magnet files on disk, got %d", len(entries))
	}
	seenMagnets := make(map[string]bool)
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".mag" {
			t.Fatalf("expected .mag extension, got %q", e.Name())
		}
		raw, rerr := os.ReadFile(filepath.Join(blackholeDir, e.Name()))
		if rerr != nil {
			t.Fatalf("ReadFile %q: %v", e.Name(), rerr)
		}
		seenMagnets[strings.TrimSpace(string(raw))] = true
	}
	if !seenMagnets[magnet1] || !seenMagnets[magnet2] {
		t.Fatalf("expected both redirected magnets preserved, got %+v", seenMagnets)
	}
}

func TestSanitizeBlackholeStemCapsLengthAtMax(t *testing.T) {
	t.Parallel()

	longTitle := strings.Repeat("MovieTitle2026", 1000)
	got := sanitizeBlackholeStem(longTitle)
	if len(got) != maxBlackholeStemLen {
		t.Fatalf("sanitizeBlackholeStem length = %d, want %d", len(got), maxBlackholeStemLen)
	}

	dottedTitle := strings.Repeat("MovieTitle2026.", 1000)
	gotDotted := sanitizeBlackholeStem(dottedTitle)
	if len(gotDotted) == 0 || len(gotDotted) > maxBlackholeStemLen {
		t.Fatalf("sanitizeBlackholeStem dotted length = %d, want in (0, %d]", len(gotDotted), maxBlackholeStemLen)
	}
}
