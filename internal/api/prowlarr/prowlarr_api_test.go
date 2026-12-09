package prowlarr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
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

type stubIndexerRecord struct {
	cfg    domain.IndexerConfig
	proxy  *domain.IndexerProxyConfig
	query  indexer.SearchQuery
	failed bool
}

type stubProwlarrClient struct {
	cfg        domain.IndexerConfig
	proxy      *domain.IndexerProxyConfig
	failSearch bool
	failTest   bool
	releases   []indexer.ParsedRelease
	onCall     func(stubIndexerRecord)
}

func (c *stubProwlarrClient) Config() domain.IndexerConfig { return c.cfg }

func (c *stubProwlarrClient) Test(_ context.Context) (*indexer.Capabilities, error) {
	if c.failTest {
		return nil, errors.New("test failed")
	}
	return &indexer.Capabilities{
		SearchAvailable:      true,
		MovieSearchAvailable: true,
		TVSearchAvailable:    true,
		SupportsTMDBID:       true,
		SupportsIMDbID:       true,
		SupportsTVDBID:       true,
		Categories: []indexer.Category{
			{ID: 2000, Name: "Movies"},
			{ID: 5000, Name: "TV"},
		},
	}, nil
}

func (c *stubProwlarrClient) FetchRSS(_ context.Context) ([]domain.ReleaseInfo, error) {
	return unwrapParsed(c.releases), nil
}

func (c *stubProwlarrClient) FetchRSSTV(_ context.Context) ([]domain.ReleaseInfo, error) {
	return unwrapParsed(c.releases), nil
}

func (c *stubProwlarrClient) FetchRSSParsed(_ context.Context, _ domain.MediaType) ([]indexer.ParsedRelease, error) {
	return c.releases, nil
}

func (c *stubProwlarrClient) SearchMovie(_ context.Context, q indexer.MovieQuery) ([]domain.ReleaseInfo, error) {
	pr, err := c.SearchParsed(context.Background(), indexer.SearchQuery{
		Type:   indexer.QueryTypeMovie,
		Query:  q.Title,
		Year:   q.Year,
		TMDBID: q.TMDBID,
		IMDbID: q.IMDbID,
	})
	if err != nil {
		return nil, err
	}
	return unwrapParsed(pr), nil
}

func (c *stubProwlarrClient) SearchTV(_ context.Context, q indexer.TVSearchQuery) ([]domain.ReleaseInfo, error) {
	pr, err := c.SearchParsed(context.Background(), indexer.SearchQuery{
		Type:       indexer.QueryTypeTVSearch,
		Query:      q.Title,
		TVDBID:     q.TVDBID,
		IMDbID:     q.IMDbID,
		Season:     q.Season,
		Episode:    q.Episode,
		Categories: q.Categories,
	})
	if err != nil {
		return nil, err
	}
	return unwrapParsed(pr), nil
}

func (c *stubProwlarrClient) SearchGeneral(_ context.Context, q indexer.SearchQuery) ([]domain.ReleaseInfo, error) {
	pr, err := c.SearchParsed(context.Background(), q)
	if err != nil {
		return nil, err
	}
	return unwrapParsed(pr), nil
}

func (c *stubProwlarrClient) SearchParsed(_ context.Context, q indexer.SearchQuery) ([]indexer.ParsedRelease, error) {
	if c.onCall != nil {
		c.onCall(stubIndexerRecord{
			cfg:    c.cfg,
			proxy:  c.proxy,
			query:  q,
			failed: c.failSearch,
		})
	}
	if c.failSearch {
		return nil, errors.New("upstream indexer timeout")
	}
	var out []indexer.ParsedRelease
	for _, entry := range c.releases {
		rel := entry.Release
		rel.IndexerID = c.cfg.ID
		rel.Indexer = c.cfg.Name
		if !matchesSearchQuery(entry, q) {
			continue
		}
		copied := entry
		copied.Release = rel
		out = append(out, copied)
	}
	return out, nil
}

func (c *stubProwlarrClient) FetchDownload(_ context.Context, _ string) (*indexer.DownloadedPayload, error) {
	return &indexer.DownloadedPayload{
		Protocol: domain.ProtocolTorrent,
		Filename: "grab.torrent",
		Data:     []byte("torrent-bytes"),
	}, nil
}

func unwrapParsed(in []indexer.ParsedRelease) []domain.ReleaseInfo {
	out := make([]domain.ReleaseInfo, len(in))
	for i := range in {
		out[i] = in[i].Release
	}
	return out
}

func matchesSearchQuery(entry indexer.ParsedRelease, q indexer.SearchQuery) bool {
	if q.TVDBID > 0 && entry.Attrs.TVDBID != 0 && entry.Attrs.TVDBID != q.TVDBID {
		return false
	}
	if q.TMDBID > 0 && entry.Release.TMDBID != 0 && entry.Release.TMDBID != q.TMDBID {
		return false
	}
	if q.Query != "" && !strings.Contains(strings.ToLower(entry.Release.Title), strings.ToLower(q.Query)) {
		return false
	}
	if len(q.Categories) > 0 && len(entry.Attrs.Categories) > 0 {
		matched := false
		for _, want := range q.Categories {
			if slices.Contains(entry.Attrs.Categories, want) {
				matched = true
				break
			}
			base := (want / 1000) * 1000
			for _, have := range entry.Attrs.Categories {
				if (have/1000)*1000 == base && want == base {
					matched = true
					break
				}
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

type stubDownloadClient struct {
	cfg   domain.DownloadClientConfig
	mu    sync.Mutex
	added []download.AddRequest
}

func (c *stubDownloadClient) Config() domain.DownloadClientConfig { return c.cfg }
func (c *stubDownloadClient) Protocol() domain.Protocol {
	return downloadClientProtocol(c.cfg)
}
func (c *stubDownloadClient) Test(_ context.Context) (*download.ClientInfo, error) {
	return &download.ClientInfo{Name: c.cfg.Name, Version: "4.6.0"}, nil
}
func (c *stubDownloadClient) Add(_ context.Context, req download.AddRequest) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.added = append(c.added, req)
	return fmt.Sprintf("dl-%d", len(c.added)), nil
}
func (c *stubDownloadClient) GetItems(_ context.Context) ([]download.DownloadItem, error) {
	return nil, nil
}
func (c *stubDownloadClient) RemoveItem(_ context.Context, _ string, _ bool) error { return nil }
func (c *stubDownloadClient) MarkItemAsImported(_ context.Context, _ string) error { return nil }

type prowlarrTestHarness struct {
	srv      *Server
	st       *store.Store
	apiKey   string
	urlBase  string
	now      time.Time
	mu       sync.Mutex
	calls    []stubIndexerRecord
	failIDs  map[int64]bool
	dlClient *stubDownloadClient
	logBuf   bytes.Buffer
}

func newProwlarrHarness(t *testing.T, urlBase string) *prowlarrTestHarness {
	t.Helper()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	seed1 := 80
	peer1 := 95
	grabs1 := 142
	s1, e1 := 1, 1

	seed2 := 42
	peer2 := 50
	grabs2 := 65

	h := &prowlarrTestHarness{
		st:      st,
		apiKey:  "prowlarr-test-api-key-0123456789",
		urlBase: urlBase,
		now:     now,
		failIDs: make(map[int64]bool),
	}

	sampleReleases := []indexer.ParsedRelease{
		{
			Release: domain.ReleaseInfo{
				GUID:        "tv-bb-s01e01",
				Title:       "Breaking.Bad.S01E01.1080p.BluRay.x264-GROUP",
				Size:        2_200_000_000,
				DownloadURL: "https://tracker.example/dl/bb-s01e01.torrent",
				InfoURL:     "https://tracker.example/details/bb",
				Protocol:    domain.ProtocolTorrent,
				IMDbID:      "tt0903747",
				PublishDate: now.Add(-6 * time.Hour),
				InfoHash:    "0123456789abcdef0123456789abcdef01234567",
				Seeders:     &seed1,
				Peers:       &peer1,
			},
			Attrs: indexer.ReleaseAttrs{
				TVDBID:     81189,
				Season:     &s1,
				Episode:    &e1,
				Grabs:      &grabs1,
				Categories: []int{5000, 5040},
			},
		},
		{
			Release: domain.ReleaseInfo{
				GUID:        "movie-matrix-1999",
				Title:       "The.Matrix.1999.1080p.BluRay.x264-GROUP",
				Size:        9_500_000_000,
				DownloadURL: "https://tracker.example/dl/matrix.torrent",
				MagnetURL:   "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01",
				InfoURL:     "https://tracker.example/details/matrix",
				Protocol:    domain.ProtocolTorrent,
				TMDBID:      603,
				IMDbID:      "tt0133093",
				PublishDate: now.Add(-48 * time.Hour),
				InfoHash:    "abcdef0123456789abcdef0123456789abcdef01",
				Seeders:     &seed2,
				Peers:       &peer2,
			},
			Attrs: indexer.ReleaseAttrs{
				Grabs:      &grabs2,
				Categories: []int{2000, 2040},
			},
		},
	}

	redactor := config.NewRedactor(h.apiKey)
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&h.logBuf, nil), redactor))

	srv, err := NewServer(ServerConfig{
		Store:        st,
		URLBase:      urlBase,
		APIKeyFunc:   func() string { return h.apiKey },
		InstanceName: "Telecine",
		Redactor:     redactor,
		Logger:       logger,
		Now:          func() time.Time { return h.now },
		IndexerClientFactory: func(cfg domain.IndexerConfig, proxy *domain.IndexerProxyConfig) (indexer.Client, error) {
			h.mu.Lock()
			fail := h.failIDs[cfg.ID]
			h.mu.Unlock()
			return &stubProwlarrClient{
				cfg:        cfg,
				proxy:      proxy,
				failSearch: fail,
				releases:   sampleReleases,
				onCall: func(rec stubIndexerRecord) {
					h.mu.Lock()
					defer h.mu.Unlock()
					h.calls = append(h.calls, rec)
				},
			}, nil
		},
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.dlClient == nil {
				h.dlClient = &stubDownloadClient{cfg: cfg}
			}
			return h.dlClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h.srv = srv
	return h
}

func (h *prowlarrTestHarness) do(t *testing.T, method, target string, body any, auth bool) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, target, err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, bodyReader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("X-Api-Key", h.apiKey)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

func decodeProwlarrJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON (%s): %v", rec.Body.String(), err)
	}
	return out
}

func TestProwlarrAuthURLBaseSystemAndIndexers(t *testing.T) {
	h := newProwlarrHarness(t, "/prowlarr")

	// Unauthenticated GET/HEAD /ping succeed under URLBase
	pingRec := h.do(t, http.MethodGet, "/prowlarr/ping", nil, false)
	if pingRec.Code != http.StatusOK || !strings.Contains(pingRec.Body.String(), `"OK"`) {
		t.Fatalf("GET /prowlarr/ping = %d (%s)", pingRec.Code, pingRec.Body.String())
	}
	headRec := h.do(t, http.MethodHead, "/prowlarr/ping", nil, false)
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD /prowlarr/ping = %d", headRec.Code)
	}

	// Unauthenticated API returns 401
	unauthRec := h.do(t, http.MethodGet, "/prowlarr/api/v1/system/status", nil, false)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", unauthRec.Code)
	}

	// Authenticated status
	statusRec := h.do(t, http.MethodGet, "/prowlarr/api/v1/system/status", nil, true)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", statusRec.Code, statusRec.Body.String())
	}
	status := decodeProwlarrJSON[SystemStatusResource](t, statusRec)
	if status.AppName != "Prowlarr" || status.InstanceName != "Telecine" || status.Version != "1.32.2.4987" || status.URLBase != "/prowlarr" {
		t.Fatalf("unexpected system status: %+v", status)
	}

	// Key rotation via APIKeyFunc
	oldKey := h.apiKey
	h.apiKey = "prowlarr-rotated-secret-987654"
	reqOld := httptest.NewRequest(http.MethodGet, "/prowlarr/api/v1/indexer/schema", nil)
	reqOld.Header.Set("X-Api-Key", oldKey)
	recOld := httptest.NewRecorder()
	h.srv.ServeHTTP(recOld, reqOld)
	if recOld.Code != http.StatusUnauthorized {
		t.Fatalf("expected old key rejected after rotation, got %d", recOld.Code)
	}
	schemaRec := h.do(t, http.MethodGet, "/prowlarr/api/v1/indexer/schema", nil, true)
	if schemaRec.Code != http.StatusOK {
		t.Fatalf("schema with new key = %d", schemaRec.Code)
	}

	// Create indexer via POST /api/v1/indexer + test + secret masking/preservation
	idxReq := IndexerResource{
		Name:                    "Prowlarr-Torznab-Alpha",
		Implementation:          "Torznab",
		ConfigContract:          "TorznabSettings",
		Protocol:                "torrent",
		Enable:                  true,
		EnableRss:               true,
		EnableAutomaticSearch:   true,
		EnableInteractiveSearch: true,
		Priority:                20,
		Fields: []ProviderField{
			{Name: "baseUrl", Value: "https://alpha.example"},
			{Name: "apiPath", Value: "/api"},
			{Name: "apiKey", Value: "alpha-secret-token-xyz"},
			{Name: "categories", Value: []int{2000, 5000}},
		},
	}
	createRec := h.do(t, http.MethodPost, "/prowlarr/api/v1/indexer", idxReq, true)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create indexer = %d (%s)", createRec.Code, createRec.Body.String())
	}
	created := decodeProwlarrJSON[IndexerResource](t, createRec)
	if !strings.Contains(createRec.Body.String(), maskedSecretValue) || strings.Contains(createRec.Body.String(), "alpha-secret-token-xyz") {
		t.Fatalf("expected masked apiKey in response, got %s", createRec.Body.String())
	}

	testRec := h.do(t, http.MethodPost, "/prowlarr/api/v1/indexer/test", created, true)
	if testRec.Code != http.StatusOK {
		t.Fatalf("test indexer = %d (%s)", testRec.Code, testRec.Body.String())
	}

	// PUT with masked apiKey preserves stored DB secret
	created.Priority = 10
	putRec := h.do(t, http.MethodPut, fmt.Sprintf("/prowlarr/api/v1/indexer/%d", created.ID), created, true)
	if putRec.Code != http.StatusAccepted {
		t.Fatalf("update indexer = %d (%s)", putRec.Code, putRec.Body.String())
	}
	stored, err := h.st.ReadQueries().GetIndexer(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetIndexer: %v", err)
	}
	if !strings.Contains(stored.SettingsJson, "alpha-secret-token-xyz") {
		t.Fatalf("expected stored apiKey preserved across masked PUT, got %s", stored.SettingsJson)
	}

	// DELETE indexer
	delRec := h.do(t, http.MethodDelete, fmt.Sprintf("/prowlarr/api/v1/indexer/%d", created.ID), nil, true)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete indexer = %d", delRec.Code)
	}
}

func TestProwlarrIndexerProxyCRUDAndMasking(t *testing.T) {
	h := newProwlarrHarness(t, "")

	proxies := []IndexerProxyResource{
		{
			Name:           "Corp-HTTP",
			Kind:           "http",
			Host:           "proxy-http.internal",
			Port:           8080,
			Username:       "alice",
			Password:       "http-secret-pass-1",
			RequestTimeout: 15,
			Tags:           []int64{10},
		},
		{
			Name:     "Priv-SOCKS5",
			Kind:     "socks5",
			Host:     "socks.internal",
			Port:     1080,
			Username: "bob",
			Password: "socks-secret-pass-2",
			Tags:     []int64{20},
		},
		{
			Name:           "Solver",
			Kind:           "flaresolverr",
			Host:           "http://flaresolverr.internal",
			Port:           8191,
			RequestTimeout: 60,
			Tags:           []int64{30},
		},
	}

	var createdIDs []int64
	for _, p := range proxies {
		rec := h.do(t, http.MethodPost, "/api/v1/indexerproxy", p, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST /api/v1/indexerproxy (%s) = %d (%s)", p.Name, rec.Code, rec.Body.String())
		}
		if p.Password != "" {
			if strings.Contains(rec.Body.String(), p.Password) || !strings.Contains(rec.Body.String(), maskedSecretValue) {
				t.Fatalf("password leak or missing mask in POST response: %s", rec.Body.String())
			}
		}
		got := decodeProwlarrJSON[IndexerProxyResource](t, rec)
		if got.Kind != p.Kind || got.Host != p.Host || got.Port != p.Port {
			t.Fatalf("unexpected created proxy: %+v", got)
		}
		createdIDs = append(createdIDs, got.ID)
	}

	// List all proxies and verify masking
	listRec := h.do(t, http.MethodGet, "/api/v1/indexerproxy", nil, true)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/indexerproxy = %d", listRec.Code)
	}
	listed := decodeProwlarrJSON[[]IndexerProxyResource](t, listRec)
	if len(listed) != 3 {
		t.Fatalf("expected 3 proxies, got %d", len(listed))
	}
	for _, p := range listed {
		if p.Password == "http-secret-pass-1" || p.Password == "socks-secret-pass-2" {
			t.Fatalf("plaintext password exposed in GET /api/v1/indexerproxy: %+v", p)
		}
	}

	// PUT HTTP proxy with masked password -> preserves stored password
	getRec := h.do(t, http.MethodGet, fmt.Sprintf("/api/v1/indexerproxy/%d", createdIDs[0]), nil, true)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET proxy = %d", getRec.Code)
	}
	toUpdate := decodeProwlarrJSON[IndexerProxyResource](t, getRec)
	if toUpdate.Password != maskedSecretValue {
		t.Fatalf("expected masked password on GET, got %q", toUpdate.Password)
	}
	toUpdate.Port = 8081
	putRec := h.do(t, http.MethodPut, fmt.Sprintf("/api/v1/indexerproxy/%d", toUpdate.ID), toUpdate, true)
	if putRec.Code != http.StatusAccepted {
		t.Fatalf("PUT proxy = %d (%s)", putRec.Code, putRec.Body.String())
	}
	row, err := h.st.ReadQueries().GetIndexerProxy(context.Background(), toUpdate.ID)
	if err != nil {
		t.Fatalf("GetIndexerProxy: %v", err)
	}
	if !strings.Contains(row.SettingsJson, "http-secret-pass-1") || !strings.Contains(row.SettingsJson, "8081") {
		t.Fatalf("expected preserved password & updated port in DB, got %s", row.SettingsJson)
	}

	// Invalid kind rejected with 400 validation error
	badRec := h.do(t, http.MethodPost, "/api/v1/indexerproxy", IndexerProxyResource{
		Name: "Invalid",
		Kind: "wireguard",
		Host: "proxy.example",
		Port: 9999,
	}, true)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid proxy kind, got %d (%s)", badRec.Code, badRec.Body.String())
	}

	// Duplicate name rejected with 400
	dupRec := h.do(t, http.MethodPost, "/api/v1/indexerproxy", IndexerProxyResource{
		Name: "Corp-HTTP",
		Kind: "http",
		Host: "other.internal",
		Port: 3128,
	}, true)
	if dupRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for duplicate proxy name, got %d (%s)", dupRec.Code, dupRec.Body.String())
	}

	// DELETE SOCKS5 proxy + 404 after deletion
	delRec := h.do(t, http.MethodDelete, fmt.Sprintf("/api/v1/indexerproxy/%d", createdIDs[1]), nil, true)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE proxy = %d", delRec.Code)
	}
	missRec := h.do(t, http.MethodGet, fmt.Sprintf("/api/v1/indexerproxy/%d", createdIDs[1]), nil, true)
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", missRec.Code)
	}
}

func TestProwlarrSearchGrabStatsAndTorznabProxy(t *testing.T) {
	h := newProwlarrHarness(t, "/prowlarr")
	ctx := context.Background()

	// Seed tag ID via tagless proxy? Proxy selection matches tag IDs cleanly.
	proxyRow, err := h.st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         "socks5",
		Name:         "ProxyTag1",
		SettingsJson: `{"host":"127.0.0.1","port":1080}`,
		TagsJson:     `[9]`,
	})
	if err != nil {
		t.Fatalf("seed proxy: %v", err)
	}

	idx1Row, err := h.st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    "torznab",
		Name:                    "IndexerOne",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                15,
		SettingsJson:            `{"baseUrl":"https://one.example","apiPath":"/api","apiKey":"k1","categories":[2000,5000]}`,
		TagsJson:                `[9]`,
	})
	if err != nil {
		t.Fatalf("seed indexer1: %v", err)
	}
	idx2Row, err := h.st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    "torznab",
		Name:                    "IndexerTwo",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		SettingsJson:            `{"baseUrl":"https://two.example","apiPath":"/api","apiKey":"k2","categories":[2000,5000]}`,
		TagsJson:                `[]`,
	})
	if err != nil {
		t.Fatalf("seed indexer2: %v", err)
	}

	// Seed enabled qBittorrent download client for POST /api/v1/search grab test
	_, err = h.st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         "qbittorrent",
		Name:         "qBit",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"127.0.0.1","port":8080}`,
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("seed download client: %v", err)
	}

	// Inject failure on IndexerTwo for query #1 so stats record 1 failure + 1 success
	h.mu.Lock()
	h.failIDs[idx2Row.ID] = true
	h.mu.Unlock()

	searchRec := h.do(t, http.MethodGet, fmt.Sprintf("/prowlarr/api/v1/search?query=Breaking&type=tvsearch&categories=5000&indexerIds=%d,%d", idx1Row.ID, idx2Row.ID), nil, true)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/search = %d (%s)", searchRec.Code, searchRec.Body.String())
	}
	results := decodeProwlarrJSON[[]SearchResultResource](t, searchRec)
	if len(results) != 1 {
		t.Fatalf("expected 1 search result (TV category 5000, idx1 ok, idx2 fail), got %d (%+v)", len(results), results)
	}
	r0 := results[0]
	if r0.IndexerID != idx1Row.ID || r0.Indexer != "IndexerOne" || r0.TVDBID != 81189 || r0.Leechers == nil || *r0.Leechers != 15 || r0.Grabs == nil || *r0.Grabs != 142 {
		t.Fatalf("unexpected search result fields: %+v", r0)
	}

	// Verify proxy tagged [9] was routed to IndexerOne and nil proxy to IndexerTwo
	h.mu.Lock()
	var sawProxyForIdx1 bool
	for _, c := range h.calls {
		if c.cfg.ID == idx1Row.ID && c.proxy != nil && c.proxy.ID == proxyRow.ID {
			sawProxyForIdx1 = true
		}
	}
	h.mu.Unlock()
	if !sawProxyForIdx1 {
		t.Fatalf("expected IndexerOne search routed through tagged proxy %d", proxyRow.ID)
	}

	// POST /api/v1/search grabs release through download client and logs grab in indexer_stats
	grabRec := h.do(t, http.MethodPost, "/prowlarr/api/v1/search", SearchGrabRequest{
		GUID:        r0.GUID,
		IndexerID:   r0.IndexerID,
		Title:       r0.Title,
		DownloadURL: r0.DownloadURL,
		Protocol:    "torrent",
		MediaType:   "series",
	}, true)
	if grabRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/search grab = %d (%s)", grabRec.Code, grabRec.Body.String())
	}
	if h.dlClient == nil || len(h.dlClient.added) != 1 || h.dlClient.added[0].MediaType != domain.MediaTypeSeries {
		t.Fatalf("expected 1 series grab dispatched to download client, got %+v", h.dlClient)
	}

	// Clear fail flag on IndexerTwo for Torznab proxy tests
	h.mu.Lock()
	h.failIDs[idx2Row.ID] = false
	h.mu.Unlock()

	// Live Torznab XML proxy tests:
	// 1) GET /prowlarr/all/api?t=caps -> parsed back by indexer.ParseCapsXML
	capsRec := h.do(t, http.MethodGet, "/prowlarr/all/api?t=caps&apikey="+h.apiKey, nil, false)
	if capsRec.Code != http.StatusOK || !strings.Contains(capsRec.Header().Get("Content-Type"), "application/xml") {
		t.Fatalf("caps status=%d ct=%q body=%s", capsRec.Code, capsRec.Header().Get("Content-Type"), capsRec.Body.String())
	}
	caps, err := indexer.ParseCapsXML(capsRec.Body.Bytes())
	if err != nil {
		t.Fatalf("ParseCapsXML failed: %v\nbody=%s", err, capsRec.Body.String())
	}
	if !caps.TVSearchAvailable || !caps.MovieSearchAvailable || !caps.SupportsTVDBID {
		t.Fatalf("unexpected parsed caps: %+v", caps)
	}

	// 2) GET /prowlarr/all/api?t=tvsearch&tvdbid=81189&apikey=... -> parsed back by indexer.ParseTorznabXMLWithAttrs
	tvRec := h.do(t, http.MethodGet, "/prowlarr/all/api?t=tvsearch&tvdbid=81189&apikey="+h.apiKey, nil, false)
	if tvRec.Code != http.StatusOK {
		t.Fatalf("tvsearch XML = %d (%s)", tvRec.Code, tvRec.Body.String())
	}
	tvParsed, err := indexer.ParseTorznabXMLWithAttrs(tvRec.Body.Bytes(), domain.IndexerConfig{ID: 99, Name: "ProwlarrAll", Kind: domain.IndexerKindTorznab})
	if err != nil {
		t.Fatalf("ParseTorznabXMLWithAttrs(tvsearch): %v\nxml=%s", err, tvRec.Body.String())
	}
	if len(tvParsed) == 0 || tvParsed[0].Attrs.TVDBID != 81189 || tvParsed[0].Release.Seeders == nil || *tvParsed[0].Release.Seeders != 80 {
		t.Fatalf("unexpected parsed TV XML releases: %+v", tvParsed)
	}

	// 3) GET /prowlarr/{id}/api?t=movie&q=matrix&apikey=... -> also verify via real indexer.NewClient against httptest.Server!
	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	realClient, err := indexer.NewClient(domain.IndexerConfig{
		ID:      500,
		Kind:    domain.IndexerKindTorznab,
		Name:    "ProwlarrProxyClient",
		Enabled: true,
		Settings: domain.TorznabSettings{
			BaseURL: ts.URL,
			APIPath: fmt.Sprintf("/prowlarr/%d/api", idx1Row.ID),
			APIKey:  h.apiKey,
		},
	})
	if err != nil {
		t.Fatalf("indexer.NewClient: %v", err)
	}
	movieRels, err := realClient.SearchMovie(ctx, indexer.MovieQuery{Title: "matrix"})
	if err != nil {
		t.Fatalf("realClient.SearchMovie via Torznab proxy: %v", err)
	}
	if len(movieRels) != 1 || !strings.Contains(movieRels[0].Title, "Matrix") || movieRels[0].TMDBID != 603 {
		t.Fatalf("unexpected movie releases from Torznab proxy: %+v", movieRels)
	}

	// Verify GET /api/v1/indexerstats reflects real SQLite telemetry & date filtering
	statsRec := h.do(t, http.MethodGet, "/prowlarr/api/v1/indexerstats?startDate=2026-12-09&endDate=2026-12-09", nil, true)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/indexerstats = %d (%s)", statsRec.Code, statsRec.Body.String())
	}
	stats := decodeProwlarrJSON[IndexerStatsResponse](t, statsRec)
	if len(stats.Indexers) != 2 {
		t.Fatalf("expected stats for 2 indexers, got %d", len(stats.Indexers))
	}
	byID := map[int64]IndexerStatsItemResource{}
	for _, it := range stats.Indexers {
		byID[it.IndexerID] = it
	}
	sIdx1 := byID[idx1Row.ID]
	sIdx2 := byID[idx2Row.ID]
	// IndexerOne: 1 /api/v1/search + 1 tvsearch XML + 1 movie XML = 3 queries (0 failed), + 1 grab
	if sIdx1.NumberOfQueries != 3 || sIdx1.NumberOfFailedQueries != 0 || sIdx1.NumberOfGrabs != 1 {
		t.Fatalf("unexpected stats for IndexerOne: %+v", sIdx1)
	}
	// IndexerTwo: 1 failed /api/v1/search (then Hub backoff skips it during immediate tvsearch retry)
	if sIdx2.NumberOfQueries != 1 || sIdx2.NumberOfFailedQueries != 1 {
		t.Fatalf("unexpected stats for IndexerTwo: %+v", sIdx2)
	}

	// Out-of-range date window returns zeroes
	emptyStatsRec := h.do(t, http.MethodGet, "/prowlarr/api/v1/indexerstats?startDate=2020-01-01&endDate=2020-01-02", nil, true)
	if emptyStatsRec.Code != http.StatusOK {
		t.Fatalf("empty stats status = %d", emptyStatsRec.Code)
	}
	emptyStats := decodeProwlarrJSON[IndexerStatsResponse](t, emptyStatsRec)
	for _, it := range emptyStats.Indexers {
		if it.NumberOfQueries != 0 || it.NumberOfGrabs != 0 {
			t.Fatalf("expected 0 stats outside date range, got %+v", it)
		}
	}

	// Verify API key does not leak into logs
	if strings.Contains(h.logBuf.String(), h.apiKey) {
		t.Fatalf("API key leaked into server logs: %s", h.logBuf.String())
	}
}
