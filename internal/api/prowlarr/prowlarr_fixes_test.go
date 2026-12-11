package prowlarr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestGlobalProxyHonoredInTestAndCaps(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	if _, err := st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindHTTP),
		Name:         "GlobalProxy",
		TagsJson:     "[]",
		SettingsJson: `{"host":"proxy.local","port":8080}`,
	}); err != nil {
		t.Fatalf("CreateIndexerProxy: %v", err)
	}

	idxSettings, _ := json.Marshal(domain.TorznabSettings{
		BaseURL:    "https://indexer.example.com",
		APIPath:    "/api",
		APIKey:     "idx-secret",
		Categories: []int{2000},
	})
	idxRow, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "UntaggedIndexer",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                "[]",
		SettingsJson:            string(idxSettings),
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}

	var mu sync.Mutex
	var seenProxies []*domain.IndexerProxyConfig
	srv, err := NewServer(ServerConfig{
		Store:  st,
		APIKey: "test-api-key",
		IndexerClientFactory: func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (indexer.Client, error) {
			mu.Lock()
			seenProxies = append(seenProxies, proxy)
			mu.Unlock()
			return &stubProwlarrClient{cfg: cfg, proxy: proxy}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1) POST /api/v1/indexer/test should resolve the tagless global proxy.
	testPayload := IndexerResource{
		Name:           "TestIdx",
		Implementation: "Torznab",
		ConfigContract: "TorznabSettings",
		Protocol:       "torrent",
		Enable:         true,
		Fields: []ProviderField{
			{Name: "baseUrl", Value: "https://indexer.example.com"},
			{Name: "apiPath", Value: "/api"},
			{Name: "apiKey", Value: "secret"},
		},
	}
	body, _ := json.Marshal(testPayload)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/indexer/test", bytes.NewReader(body))
	req.Header.Set("X-Api-Key", "test-api-key")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/indexer/test status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2) GET /{id}/api?t=caps should also resolve the tagless global proxy.
	capsReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/%d/api?t=caps&apikey=test-api-key", idxRow.ID), nil)
	capsRec := httptest.NewRecorder()
	srv.ServeHTTP(capsRec, capsReq)
	if capsRec.Code != http.StatusOK {
		t.Fatalf("GET /%d/api?t=caps status=%d body=%s", idxRow.ID, capsRec.Code, capsRec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenProxies) != 2 {
		t.Fatalf("expected 2 factory calls (test + caps), got %d", len(seenProxies))
	}
	for i, p := range seenProxies {
		if p == nil || p.Name != "GlobalProxy" {
			t.Fatalf("call %d: expected GlobalProxy, got %+v", i, p)
		}
	}
}

func TestAuthMiddlewareFailsClosedOnEmptyAPIKey(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cases := []struct {
		name string
		cfg  ServerConfig
	}{
		{name: "empty static key", cfg: ServerConfig{Store: st, APIKey: ""}},
		{name: "empty dynamic key", cfg: ServerConfig{Store: st, APIKeyFunc: func() string { return "" }}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := NewServer(tc.cfg)
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}

			// Protected endpoint without key must return 401.
			req := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 for empty server API key, got %d (%s)", rec.Code, rec.Body.String())
			}

			// Protected endpoint with empty X-Api-Key header must also return 401.
			req2 := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
			req2.Header.Set("X-Api-Key", "")
			rec2 := httptest.NewRecorder()
			srv.ServeHTTP(rec2, req2)
			if rec2.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 when both keys empty, got %d", rec2.Code)
			}

			// /ping remains public.
			pingReq := httptest.NewRequest(http.MethodGet, "/ping", nil)
			pingRec := httptest.NewRecorder()
			srv.ServeHTTP(pingRec, pingReq)
			if pingRec.Code != http.StatusOK {
				t.Fatalf("expected 200 on /ping, got %d", pingRec.Code)
			}
		})
	}
}

func TestLoggingMiddlewareRedactsLeadingQuerySecret(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	redactor := config.NewRedactor()

	srv, err := NewServer(ServerConfig{
		Store:    st,
		APIKey:   "valid-key",
		Logger:   logger,
		Redactor: redactor,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Send a sensitive query parameter NOT registered in redactor.AddSecrets,
	// positioned first in RawQuery, plus percent-encoded sensitive param names.
	req := httptest.NewRequest(http.MethodGet, "/ping?apikey=unregistered-secret-value&%74oken=encoded-token-secret&%41pi%4bey=encoded-apikey-secret&safe=1", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ping status=%d", rec.Code)
	}

	logged := logBuf.String()
	for _, leaked := range []string{"unregistered-secret-value", "encoded-token-secret", "encoded-apikey-secret"} {
		if strings.Contains(logged, leaked) {
			t.Fatalf("sensitive query value %q leaked into logs: %s", leaked, logged)
		}
	}
	if !strings.Contains(logged, "safe=1") {
		t.Fatalf("expected non-sensitive query param to remain logged: %s", logged)
	}

	// Malformed query string must never fall back to logging raw input.
	logBuf.Reset()
	badReq := httptest.NewRequest(http.MethodGet, "/ping?apikey=raw-malformed-secret;extra=1", nil)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusOK {
		t.Fatalf("GET /ping malformed query status=%d", badRec.Code)
	}
	if strings.Contains(logBuf.String(), "raw-malformed-secret") {
		t.Fatalf("malformed query raw value leaked into logs: %s", logBuf.String())
	}
}

func TestUpdateIndexerPreservesUnexposedSettingsAndValidatesBaseURL(t *testing.T) {
	t.Parallel()

	h := newProwlarrHarness(t, "")
	ctx := context.Background()

	// Seed a Torznab indexer with unexposed settings populated.
	torzSettings := domain.TorznabSettings{
		BaseURL:                              "https://torz.example.com",
		APIPath:                              "/api",
		APIKey:                               "orig-torz-key",
		Categories:                           []int{2000, 5000},
		AdditionalParameters:                 "&extended=1",
		MultiLanguages:                       []int{1, 2},
		FailDownloads:                        []int{3},
		RemoveYear:                           true,
		MinimumSeeders:                       2,
		RejectBlocklistedTorrentHashesOnGrab: true,
		RequiredFlags:                        []domain.IndexerFlag{domain.IndexerFlagGFreeleech},
	}
	torzJSON, _ := json.Marshal(torzSettings)
	torzRow, err := h.st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "TorzOriginal",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                "[]",
		SettingsJson:            string(torzJSON),
	})
	if err != nil {
		t.Fatalf("CreateIndexer torznab: %v", err)
	}

	// PUT update via Prowlarr API changing name and baseUrl only.
	putBody := IndexerResource{
		ID:                      torzRow.ID,
		Name:                    "TorzUpdated",
		Implementation:          "Torznab",
		ConfigContract:          "TorznabSettings",
		Protocol:                "torrent",
		Enable:                  true,
		EnableRss:               true,
		EnableAutomaticSearch:   true,
		EnableInteractiveSearch: true,
		Priority:                10,
		Fields: []ProviderField{
			{Name: "baseUrl", Value: "https://torz2.example.com"},
			{Name: "apiPath", Value: "/api"},
			{Name: "apiKey", Value: maskedSecretValue},
			{Name: "categories", Value: []int{2000}},
			{Name: "minimumSeeders", Value: 5},
		},
	}
	rec := h.do(t, http.MethodPut, fmt.Sprintf("/api/v1/indexer/%d", torzRow.ID), putBody, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v1/indexer/%d status=%d body=%s", torzRow.ID, rec.Code, rec.Body.String())
	}

	gotTorz, err := h.srv.getIndexer(ctx, torzRow.ID)
	if err != nil {
		t.Fatalf("getIndexer torznab: %v", err)
	}
	stTorz, ok := gotTorz.Settings.(domain.TorznabSettings)
	if !ok {
		t.Fatalf("expected TorznabSettings, got %T", gotTorz.Settings)
	}
	wantTorz := torzSettings
	wantTorz.BaseURL = "https://torz2.example.com"
	wantTorz.Categories = []int{2000}
	wantTorz.MinimumSeeders = 5
	if !reflect.DeepEqual(stTorz, wantTorz) {
		t.Fatalf("TorznabSettings mismatch:\ngot:  %+v\nwant: %+v", stTorz, wantTorz)
	}

	// Seed a Newznab indexer with unexposed settings populated.
	nzbSettings := domain.NewznabSettings{
		BaseURL:              "https://nzb.example.com",
		APIPath:              "/api",
		APIKey:               "orig-nzb-key",
		Categories:           []int{2000},
		AdditionalParameters: "&cat=2000",
		MultiLanguages:       []int{4},
		FailDownloads:        []int{5},
		RemoveYear:           true,
	}
	nzbJSON, _ := json.Marshal(nzbSettings)
	nzbRow, err := h.st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindNewznab),
		Name:                    "NzbOriginal",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                "[]",
		SettingsJson:            string(nzbJSON),
	})
	if err != nil {
		t.Fatalf("CreateIndexer newznab: %v", err)
	}

	putNzb := IndexerResource{
		ID:                      nzbRow.ID,
		Name:                    "NzbUpdated",
		Implementation:          "Newznab",
		ConfigContract:          "NewznabSettings",
		Protocol:                "usenet",
		Enable:                  true,
		EnableRss:               true,
		EnableAutomaticSearch:   true,
		EnableInteractiveSearch: true,
		Priority:                15,
		Fields: []ProviderField{
			{Name: "baseUrl", Value: "https://nzb2.example.com"},
			{Name: "apiPath", Value: "/api"},
			{Name: "apiKey", Value: maskedSecretValue},
			{Name: "categories", Value: []int{5000}},
		},
	}
	recNzb := h.do(t, http.MethodPut, fmt.Sprintf("/api/v1/indexer/%d", nzbRow.ID), putNzb, true)
	if recNzb.Code != http.StatusAccepted {
		t.Fatalf("PUT newznab status=%d body=%s", recNzb.Code, recNzb.Body.String())
	}

	gotNzb, err := h.srv.getIndexer(ctx, nzbRow.ID)
	if err != nil {
		t.Fatalf("getIndexer newznab: %v", err)
	}
	stNzb, ok := gotNzb.Settings.(domain.NewznabSettings)
	if !ok {
		t.Fatalf("expected NewznabSettings, got %T", gotNzb.Settings)
	}
	wantNzb := nzbSettings
	wantNzb.BaseURL = "https://nzb2.example.com"
	wantNzb.Categories = []int{5000}
	if !reflect.DeepEqual(stNzb, wantNzb) {
		t.Fatalf("NewznabSettings mismatch:\ngot:  %+v\nwant: %+v", stNzb, wantNzb)
	}

	// Invalid baseUrl values must return 400 validation errors.
	for _, badURL := range []string{"ftp://indexer.example.com", "file:///etc/passwd", "https://", "https://:443", "http://:80", "not-a-url", "ftp://operator:synthetic-password@indexer.example.com"} {
		badReq := IndexerResource{
			Name:           "BadURLIdx",
			Implementation: "Torznab",
			ConfigContract: "TorznabSettings",
			Protocol:       "torrent",
			Enable:         true,
			Fields: []ProviderField{
				{Name: "baseUrl", Value: badURL},
			},
		}
		badRec := h.do(t, http.MethodPost, "/api/v1/indexer", badReq, true)
		if strings.Contains(badRec.Body.String(), "synthetic-password") {
			t.Fatal("invalid URL credential appeared in the response")
		}
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("baseUrl=%q: expected 400, got %d (%s)", badURL, badRec.Code, badRec.Body.String())
		}
	}
}

func TestDownloadClientProtocolBlackhole(t *testing.T) {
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

func TestSearchCacheCapEvictsOldest(t *testing.T) {
	t.Parallel()

	cur := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cache := newSearchCache(func() time.Time { return cur })
	cache.maxSize = 8

	for i := 1; i <= 8; i++ {
		cache.put([]indexer.ParsedRelease{
			{Release: domain.ReleaseInfo{IndexerID: 1, GUID: fmt.Sprintf("guid-%d", i), Title: fmt.Sprintf("Rel %d", i)}},
		})
		cur = cur.Add(time.Second)
	}
	if len(cache.entries) != 8 {
		t.Fatalf("expected 8 entries, got %d", len(cache.entries))
	}

	// Inserting a 9th distinct release must evict only the oldest (guid-1) and keep all 8 newest available.
	cache.put([]indexer.ParsedRelease{
		{Release: domain.ReleaseInfo{IndexerID: 1, GUID: "guid-9", Title: "Rel 9"}},
	})
	if len(cache.entries) != 8 {
		t.Fatalf("expected 8 entries after single overflow, got %d", len(cache.entries))
	}
	if _, ok := cache.get(1, "guid-1"); ok {
		t.Fatalf("expected oldest entry guid-1 to be evicted")
	}
	for i := 2; i <= 9; i++ {
		guid := fmt.Sprintf("guid-%d", i)
		if _, ok := cache.get(1, guid); !ok {
			t.Fatalf("expected newest entry %s to remain cached", guid)
		}
	}
}

func TestSearchCachePutRemovesExpiredPrefix(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cache := newSearchCache(func() time.Time { return now })
	cache.put([]indexer.ParsedRelease{{Release: domain.ReleaseInfo{IndexerID: 1, GUID: "expired"}}})
	now = now.Add(defaultSearchTTL)
	cache.put([]indexer.ParsedRelease{{Release: domain.ReleaseInfo{IndexerID: 1, GUID: "live"}}})
	now = now.Add(time.Second)
	cache.put(nil)
	if len(cache.entries) != 1 {
		t.Fatalf("cache size after expiry = %d, want 1", len(cache.entries))
	}
	if _, ok := cache.get(1, "live"); !ok {
		t.Fatal("expiry cleanup removed a live entry")
	}
}

func TestSearchCacheRefreshMovesEntryToTail(t *testing.T) {
	t.Parallel()

	cur := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cache := newSearchCache(func() time.Time { return cur })
	cache.maxSize = 8

	for i := 1; i <= 8; i++ {
		cache.put([]indexer.ParsedRelease{
			{Release: domain.ReleaseInfo{IndexerID: 1, GUID: fmt.Sprintf("guid-%d", i), Title: fmt.Sprintf("Rel %d", i)}},
		})
		cur = cur.Add(time.Second)
	}
	if len(cache.entries) != 8 {
		t.Fatalf("expected 8 entries at capacity, got %d", len(cache.entries))
	}

	// Refresh the oldest GUID at capacity with an updated title.
	cache.put([]indexer.ParsedRelease{
		{Release: domain.ReleaseInfo{IndexerID: 1, GUID: "guid-1", Title: "Rel 1 Refreshed"}},
	})
	cur = cur.Add(time.Second)
	if len(cache.entries) != 8 {
		t.Fatalf("expected size to stay 8 after refresh, got %d", len(cache.entries))
	}

	// Overflow by one distinct GUID: guid-2 (now oldest) must be evicted while refreshed guid-1 survives.
	cache.put([]indexer.ParsedRelease{
		{Release: domain.ReleaseInfo{IndexerID: 1, GUID: "guid-9", Title: "Rel 9"}},
	})
	if len(cache.entries) != 8 {
		t.Fatalf("expected size to stay 8 after overflow, got %d", len(cache.entries))
	}
	if _, ok := cache.get(1, "guid-2"); ok {
		t.Fatalf("expected next-oldest entry guid-2 to be evicted")
	}
	got1, ok := cache.get(1, "guid-1")
	if !ok {
		t.Fatalf("expected refreshed guid-1 to survive eviction")
	}
	if got1.release.Title != "Rel 1 Refreshed" {
		t.Fatalf("refreshed guid-1 title = %q, want %q", got1.release.Title, "Rel 1 Refreshed")
	}
	for i := 3; i <= 9; i++ {
		guid := fmt.Sprintf("guid-%d", i)
		if _, ok := cache.get(1, guid); !ok {
			t.Fatalf("expected entry %s to remain cached", guid)
		}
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

func TestSearchDoesNotReturnSelfEvictedResults(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	idxSettings, _ := json.Marshal(domain.TorznabSettings{
		BaseURL:    "https://indexer.example.com",
		APIPath:    "/api",
		APIKey:     "idx-secret",
		Categories: []int{2000},
	})
	idxRow, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "OverflowIndexer",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                "[]",
		SettingsJson:            string(idxSettings),
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}

	var fiveReleases []indexer.ParsedRelease
	for i := 1; i <= 5; i++ {
		fiveReleases = append(fiveReleases, indexer.ParsedRelease{
			Release: domain.ReleaseInfo{
				GUID:        fmt.Sprintf("overflow-guid-%d", i),
				Title:       fmt.Sprintf("Overflow.Movie.%d.1080p", i),
				DownloadURL: fmt.Sprintf("https://indexer.example.com/dl/%d", i),
				Protocol:    domain.ProtocolTorrent,
				PublishDate: time.Date(2026, 12, 9, 12, 0, i, 0, time.UTC),
			},
			Attrs: indexer.ReleaseAttrs{Categories: []int{2000}},
		})
	}

	srv, err := NewServer(ServerConfig{
		Store:  st,
		APIKey: "test-key",
		IndexerClientFactory: func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (indexer.Client, error) {
			return &stubProwlarrClient{
				cfg:      cfg,
				proxy:    proxy,
				releases: fiveReleases,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.cache.maxSize = 3

	// 1) JSON search API must return only the 3 kept releases, and all 3 must remain cached.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/search?query=Overflow", nil)
	req.Header.Set("X-Api-Key", "test-key")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/search status=%d body=%s", rec.Code, rec.Body.String())
	}
	var results []SearchResultResource
	if err := json.Unmarshal(rec.Body.Bytes(), &results); err != nil {
		t.Fatalf("decode search results: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 non-evicted search results, got %d", len(results))
	}
	for _, r := range results {
		if _, ok := srv.cache.get(idxRow.ID, r.GUID); !ok {
			t.Fatalf("returned search result %q is missing from cache", r.GUID)
		}
	}

	// 2) Torznab proxy search emits direct download URLs in enclosures and must not truncate to cache capacity.
	tzReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/%d/api?t=search&q=Overflow&apikey=test-key", idxRow.ID), nil)
	tzRec := httptest.NewRecorder()
	srv.ServeHTTP(tzRec, tzReq)
	if tzRec.Code != http.StatusOK {
		t.Fatalf("GET /%d/api?t=search status=%d body=%s", idxRow.ID, tzRec.Code, tzRec.Body.String())
	}
	if gotItems := strings.Count(tzRec.Body.String(), "<item>"); gotItems != 5 {
		t.Fatalf("expected all 5 torznab <item> entries regardless of cache cap, got %d", gotItems)
	}
}

func TestSanitizeQueryForLogPreservesCapsWithTrailingAPIKey(t *testing.T) {
	t.Parallel()

	got := sanitizeQueryForLog("t=caps&apikey=request-key", config.NewRedactor())
	if want := "apikey=[REDACTED]&t=caps"; got != want {
		t.Fatalf("sanitized query = %q, want %q", got, want)
	}
}

func TestSanitizeQueryForLogOmitsOversizedQuery(t *testing.T) {
	t.Parallel()
	query := "q=test&" + strings.Repeat("&", 4096)
	if got := sanitizeQueryForLog(query, nil); got != "[OMITTED: query too long]" {
		t.Fatalf("oversized query log = %q, want omission marker", got)
	}
}

func TestSanitizeQueryForLogRedactsBareSecretKey(t *testing.T) {
	t.Parallel()

	const slashSecret = "tok/en/secret/123"
	const plusSlashSecret = "tok/en+secret/456"
	const delimSecret = "sec=ret&part/789"
	redactor := config.NewRedactor(slashSecret, plusSlashSecret, delimSecret)

	// Bare and value query parameters containing registered secrets (raw and percent-encoded).
	for _, tc := range []struct {
		rawQuery     string
		secret       string
		wantFailFull bool
	}{
		{rawQuery: url.QueryEscape(slashSecret) + "&q=movies", secret: slashSecret},
		{rawQuery: slashSecret + "&q=movies", secret: slashSecret},
		{rawQuery: url.QueryEscape(plusSlashSecret) + "&q=movies", secret: plusSlashSecret},
		{rawQuery: plusSlashSecret + "&q=movies", secret: plusSlashSecret},
		{rawQuery: "x=" + plusSlashSecret + "&q=movies", secret: plusSlashSecret},
		{rawQuery: delimSecret + "&q=movies", secret: delimSecret, wantFailFull: true},
	} {
		got := sanitizeQueryForLog(tc.rawQuery, redactor)
		if strings.Contains(got, tc.secret) {
			t.Fatalf("sanitizeQueryForLog(%q) leaked raw secret: %q", tc.rawQuery, got)
		}
		if strings.Contains(got, url.QueryEscape(tc.secret)) {
			t.Fatalf("sanitizeQueryForLog(%q) leaked escaped secret: %q", tc.rawQuery, got)
		}
		if strings.Contains(got, "tok%2Fen+secret%2F456") {
			t.Fatalf("sanitizeQueryForLog(%q) leaked partially escaped secret: %q", tc.rawQuery, got)
		}
		if tc.wantFailFull {
			if got != "[REDACTED]" {
				t.Fatalf("sanitizeQueryForLog(%q) = %q, want fail-closed [REDACTED]", tc.rawQuery, got)
			}
		} else if !strings.Contains(got, "q=movies") {
			t.Fatalf("sanitizeQueryForLog(%q) dropped benign param: %q", tc.rawQuery, got)
		}
	}

	// Sensitivity classification must still be based on the original key name (including trimmed whitespace),
	// even if a registered secret overlaps a sensitive parameter name.
	gotSensitive := sanitizeQueryForLog("+api_key+=secret-val&q=test", redactor)
	if strings.Contains(gotSensitive, "secret-val") {
		t.Fatalf("expected whitespace-padded sensitive key value to be redacted, got %q", gotSensitive)
	}
	overlapRedactor := config.NewRedactor("token")
	gotOverlap := sanitizeQueryForLog("access_token=super-jwt-val&q=test", overlapRedactor)
	if strings.Contains(gotOverlap, "super-jwt-val") {
		t.Fatalf("expected sensitive key value to remain redacted when secret overlaps key name, got %q", gotOverlap)
	}

	// A synthetic registered string spanning '&' into the next sensitive parameter name must
	// fail closed rather than merging the sensitive value under a benign key.
	mergeRedactor := config.NewRedactor("foo&api")
	gotMerged := sanitizeQueryForLog("q=foo&apikey=super-secret-api-value&t=search", mergeRedactor)
	if gotMerged != "[REDACTED]" || strings.Contains(gotMerged, "super-secret-api-value") {
		t.Fatalf("expected fail-closed redaction when secret spans parameter delimiter, got %q", gotMerged)
	}

	// A synthetic registered string spanning '=' in a sensitive parameter must also fail closed.
	eqRedactor := config.NewRedactor("apikey=part1")
	gotEq := sanitizeQueryForLog("apikey=part1=part2-secret&q=test", eqRedactor)
	if gotEq != "[REDACTED]" || strings.Contains(gotEq, "part2-secret") {
		t.Fatalf("expected fail-closed redaction when secret spans '=', got %q", gotEq)
	}
}

func TestTorznabFeedDoesNotEvictJSONGrabCache(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	idxSettings, _ := json.Marshal(domain.TorznabSettings{
		BaseURL:    "https://indexer.example.com",
		APIPath:    "/api",
		APIKey:     "secret-idx-key",
		Categories: []int{2000},
	})
	idxRow, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "TorznabIsolationIdx",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		TagsJson:                "[]",
		SettingsJson:            string(idxSettings),
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}

	jsonReleases := []indexer.ParsedRelease{
		{
			Release: domain.ReleaseInfo{
				GUID:        "json-guid-1",
				Title:       "JSON.Movie.1.1080p",
				DownloadURL: "https://indexer.example.com/dl/json-1",
				Protocol:    domain.ProtocolTorrent,
				PublishDate: time.Date(2026, 12, 10, 12, 0, 1, 0, time.UTC),
			},
			Attrs: indexer.ReleaseAttrs{Categories: []int{2000}},
		},
		{
			Release: domain.ReleaseInfo{
				GUID:        "json-guid-2",
				Title:       "JSON.Movie.2.1080p",
				DownloadURL: "https://indexer.example.com/dl/json-2",
				Protocol:    domain.ProtocolTorrent,
				PublishDate: time.Date(2026, 12, 10, 12, 0, 2, 0, time.UTC),
			},
			Attrs: indexer.ReleaseAttrs{Categories: []int{2000}},
		},
		{
			Release: domain.ReleaseInfo{
				GUID:        "json-guid-3",
				Title:       "JSON.Movie.3.1080p",
				DownloadURL: "https://indexer.example.com/dl/json-3",
				Protocol:    domain.ProtocolTorrent,
				PublishDate: time.Date(2026, 12, 10, 12, 0, 3, 0, time.UTC),
			},
			Attrs: indexer.ReleaseAttrs{Categories: []int{2000}},
		},
	}

	var torznabReleases []indexer.ParsedRelease
	for i := 1; i <= 6; i++ {
		torznabReleases = append(torznabReleases, indexer.ParsedRelease{
			Release: domain.ReleaseInfo{
				GUID:        fmt.Sprintf("torznab-disjoint-%d", i),
				Title:       fmt.Sprintf("Torznab.Feed.%d.1080p", i),
				DownloadURL: fmt.Sprintf("https://indexer.example.com/dl/tz-%d", i),
				Protocol:    domain.ProtocolTorrent,
				PublishDate: time.Date(2026, 12, 10, 13, 0, i, 0, time.UTC),
			},
			Attrs: indexer.ReleaseAttrs{Categories: []int{2000}},
		})
	}

	currentReleases := jsonReleases
	srv, err := NewServer(ServerConfig{
		Store:  st,
		APIKey: "test-key",
		IndexerClientFactory: func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (indexer.Client, error) {
			return &stubProwlarrClient{
				cfg:      cfg,
				proxy:    proxy,
				releases: currentReleases,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.cache.maxSize = 3

	// Fill the JSON grab cache to capacity.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/search?query=JSON", nil)
	req.Header.Set("X-Api-Key", "test-key")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/search status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Poll Torznab feed with 6 disjoint releases (> cache capacity 3).
	currentReleases = torznabReleases
	tzReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/%d/api?t=search&q=Torznab&apikey=test-key", idxRow.ID), nil)
	tzRec := httptest.NewRecorder()
	srv.ServeHTTP(tzRec, tzReq)
	if tzRec.Code != http.StatusOK {
		t.Fatalf("GET /%d/api?t=search status=%d body=%s", idxRow.ID, tzRec.Code, tzRec.Body.String())
	}
	if gotItems := strings.Count(tzRec.Body.String(), "<item>"); gotItems != 6 {
		t.Fatalf("expected all 6 torznab items, got %d", gotItems)
	}

	// All original JSON grab entries must survive in the cache, and none of the Torznab items should be inserted.
	for _, r := range jsonReleases {
		if _, ok := srv.cache.get(idxRow.ID, r.Release.GUID); !ok {
			t.Fatalf("JSON grab cache entry %q was evicted by Torznab feed", r.Release.GUID)
		}
	}
	for _, r := range torznabReleases {
		if _, ok := srv.cache.get(idxRow.ID, r.Release.GUID); ok {
			t.Fatalf("Torznab feed entry %q should not be cached in JSON grab cache", r.Release.GUID)
		}
	}
}

func TestSearchCachePutExcludesBlankGUIDs(t *testing.T) {
	t.Parallel()

	cache := newSearchCache(func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) })
	input := []indexer.ParsedRelease{
		{Release: domain.ReleaseInfo{IndexerID: 7, GUID: "", Title: "Empty.GUID.1080p"}},
		{Release: domain.ReleaseInfo{IndexerID: 7, GUID: "   \t\n ", Title: "Whitespace.GUID.1080p"}},
		{Release: domain.ReleaseInfo{IndexerID: 7, GUID: "valid-guid-1", Title: "Valid.GUID.1080p"}},
	}

	kept := cache.put(input)
	if len(kept) != 1 || kept[0].Release.GUID != "valid-guid-1" {
		t.Fatalf("searchCache.put kept = %+v, want only valid-guid-1", kept)
	}
	if _, ok := cache.get(7, "valid-guid-1"); !ok {
		t.Fatalf("expected valid-guid-1 to be cached")
	}
	if _, ok := cache.get(7, ""); ok {
		t.Fatalf("empty GUID must not be cached")
	}
	if _, ok := cache.get(7, "   \t\n "); ok {
		t.Fatalf("whitespace GUID must not be cached")
	}
}

func TestSanitizeBlackholeStemCapsOutput(t *testing.T) {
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

func TestSearchCachePutKeepsFirstReleasePerIndexerGUID(t *testing.T) {
	t.Parallel()

	for _, limit := range []int{0, 2} {
		cache := newSearchCache(time.Now)
		cache.maxSize = limit
		const firstURL = "https://indexer.example/first"
		kept := cache.put([]indexer.ParsedRelease{
			{Release: domain.ReleaseInfo{IndexerID: 7, GUID: "shared", DownloadURL: firstURL}},
			{Release: domain.ReleaseInfo{IndexerID: 7, GUID: "shared", DownloadURL: "https://indexer.example/second"}},
			{Release: domain.ReleaseInfo{IndexerID: 8, GUID: "shared", DownloadURL: "https://other-indexer.example/first"}},
		})
		if len(kept) != 2 || kept[0].Release.DownloadURL != firstURL || kept[1].Release.IndexerID != 8 {
			t.Fatalf("limit %d: kept releases = %+v", limit, kept)
		}
		if got, ok := cache.get(7, "shared"); !ok || got.release.DownloadURL != firstURL {
			t.Fatalf("limit %d: cached URL = %q, found = %v, want %q", limit, got.release.DownloadURL, ok, firstURL)
		}
	}
}

func TestSearchCachePutBoundsResultAllocation(t *testing.T) {
	t.Parallel()

	cache := newSearchCache(func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) })
	cache.maxSize = 4

	input := make([]indexer.ParsedRelease, 0, 50)
	for i := range 50 {
		input = append(input, indexer.ParsedRelease{
			Release: domain.ReleaseInfo{
				IndexerID: 9,
				GUID:      fmt.Sprintf("guid-%03d", i),
				Title:     fmt.Sprintf("Release.%03d.1080p", i),
			},
			Attrs: indexer.ReleaseAttrs{Categories: []int{2000, 2040}},
		})
	}

	kept := cache.put(input)
	if len(kept) != cache.maxSize {
		t.Fatalf("len(kept) = %d, want %d", len(kept), cache.maxSize)
	}
	if cap(kept) != cache.maxSize {
		t.Fatalf("cap(kept) = %d, want %d (bounded by cache maxSize)", cap(kept), cache.maxSize)
	}
}
