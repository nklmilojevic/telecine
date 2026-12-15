package prowlarr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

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
