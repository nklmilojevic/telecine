package prowlarr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestIndexerTestAndCapsPassGlobalProxyToClientFactory(t *testing.T) {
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
