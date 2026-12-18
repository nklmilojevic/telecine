package sonarr

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/openapicheck"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type stubTVMetadataProvider struct {
	series map[int]*metadata.TVSeriesDetails
}

func newStubTVMetadataProvider(now time.Time) *stubTVMetadataProvider {
	ep1Air := now.Add(-14 * 24 * time.Hour)
	ep2Air := now.Add(-7 * 24 * time.Hour)
	ep3Air := now.Add(3 * 24 * time.Hour)
	firstAired := time.Date(2008, 1, 20, 0, 0, 0, 0, time.UTC)

	bb := &metadata.TVSeriesDetails{
		Series: domain.Series{
			TVDBID:           81189,
			TMDBID:           1396,
			IMDbID:           "tt0903747",
			TVMazeID:         169,
			Title:            "Breaking Bad",
			OriginalTitle:    "Breaking Bad",
			SortTitle:        "breaking bad",
			CleanTitle:       "breakingbad",
			TitleSlug:        "breaking-bad",
			Year:             2008,
			Overview:         "A high school chemistry teacher diagnosed with inoperable lung cancer turns to manufacturing and selling methamphetamine.",
			Runtime:          45,
			Network:          "AMC",
			AirTime:          "21:00",
			Certification:    "TV-MA",
			Status:           domain.SeriesStatusEnded,
			SeriesType:       domain.SeriesTypeStandard,
			OriginalLanguage: domain.LanguageEnglish,
			Genres:           []string{"Crime", "Drama"},
			Ratings: domain.Ratings{
				IMDb: &domain.Rating{Votes: 2000000, Value: 9.5, Type: domain.RatingTypeUser},
			},
			Images: []domain.Image{
				{CoverType: domain.ImageTypePoster, URL: "/MediaCover/1/poster.jpg", RemoteURL: "https://artworks.thetvdb.com/banners/posters/81189-1.jpg"},
			},
			FirstAired: &firstAired,
			Seasons: []domain.Season{
				{SeasonNumber: 0, Monitored: false},
				{SeasonNumber: 1, Monitored: true},
				{SeasonNumber: 2, Monitored: true},
			},
			AlternateTitles: []domain.SeriesAltTitle{
				{Title: "Breaking Bad", CleanTitle: "breakingbad"},
			},
		},
		Episodes: []domain.Episode{
			{TVDBID: 349232, SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", AirDate: ep1Air.Format("2006-01-02"), AirDateUTC: &ep1Air, Runtime: 58, Monitored: true},
			{TVDBID: 349233, SeasonNumber: 1, EpisodeNumber: 2, Title: "Cat's in the Bag...", AirDate: ep2Air.Format("2006-01-02"), AirDateUTC: &ep2Air, Runtime: 48, Monitored: true},
			{TVDBID: 349234, SeasonNumber: 2, EpisodeNumber: 1, Title: "Seven Thirty-Seven", AirDate: ep3Air.Format("2006-01-02"), AirDateUTC: &ep3Air, Runtime: 47, Monitored: true},
		},
	}

	return &stubTVMetadataProvider{
		series: map[int]*metadata.TVSeriesDetails{
			81189: bb,
		},
	}
}

func (p *stubTVMetadataProvider) SearchSeries(_ context.Context, query string) ([]domain.Series, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []domain.Series
	for _, sd := range p.series {
		if q == "" || strings.Contains(strings.ToLower(sd.Series.Title), q) {
			out = append(out, sd.Series)
		}
	}
	return out, nil
}

func (p *stubTVMetadataProvider) LookupTVDB(_ context.Context, tvdbID int) (*metadata.TVSeriesDetails, error) {
	sd, ok := p.series[tvdbID]
	if !ok {
		return nil, metadata.ErrNotFound
	}
	cp := *sd
	return &cp, nil
}

func (p *stubTVMetadataProvider) LookupIMDBSeries(_ context.Context, imdbID string) (*metadata.TVSeriesDetails, error) {
	for _, sd := range p.series {
		if strings.EqualFold(sd.Series.IMDbID, strings.TrimSpace(imdbID)) {
			cp := *sd
			return &cp, nil
		}
	}
	return nil, metadata.ErrNotFound
}

type stubTVIndexerClient struct {
	cfg      domain.IndexerConfig
	releases []domain.ReleaseInfo
	failTest bool
}

func (c *stubTVIndexerClient) Config() domain.IndexerConfig { return c.cfg }

func (c *stubTVIndexerClient) Test(_ context.Context) (*indexer.Capabilities, error) {
	if c.failTest {
		return nil, errors.New("indexer test failed")
	}
	return &indexer.Capabilities{
		SearchAvailable:   true,
		TVSearchAvailable: true,
		SupportsTVDBID:    true,
		SupportsIMDbID:    true,
	}, nil
}

func (c *stubTVIndexerClient) FetchRSS(_ context.Context) ([]domain.ReleaseInfo, error) {
	return c.releases, nil
}

func (c *stubTVIndexerClient) FetchRSSTV(_ context.Context) ([]domain.ReleaseInfo, error) {
	return c.releases, nil
}

func (c *stubTVIndexerClient) SearchMovie(_ context.Context, _ indexer.MovieQuery) ([]domain.ReleaseInfo, error) {
	return nil, nil
}

func (c *stubTVIndexerClient) SearchTV(_ context.Context, _ indexer.TVSearchQuery) ([]domain.ReleaseInfo, error) {
	return c.releases, nil
}

func (c *stubTVIndexerClient) SearchGeneral(_ context.Context, _ indexer.SearchQuery) ([]domain.ReleaseInfo, error) {
	return c.releases, nil
}

func (c *stubTVIndexerClient) SearchParsed(_ context.Context, _ indexer.SearchQuery) ([]indexer.ParsedRelease, error) {
	out := make([]indexer.ParsedRelease, len(c.releases))
	for i, r := range c.releases {
		out[i] = indexer.ParsedRelease{Release: r}
	}
	return out, nil
}

func (c *stubTVIndexerClient) FetchRSSParsed(_ context.Context, _ domain.MediaType) ([]indexer.ParsedRelease, error) {
	return c.SearchParsed(context.Background(), indexer.SearchQuery{})
}

func (c *stubTVIndexerClient) FetchDownload(_ context.Context, _ string) (*indexer.DownloadedPayload, error) {
	return &indexer.DownloadedPayload{
		Protocol: domain.ProtocolTorrent,
		Filename: "release.torrent",
		Data:     []byte("d8:announce15:http://test/ann4:infod4:name4:testee"),
	}, nil
}

type stubTVDownloadClient struct {
	cfg     domain.DownloadClientConfig
	added   []download.AddRequest
	mu      sync.Mutex
	failAdd bool
}

func (c *stubTVDownloadClient) Config() domain.DownloadClientConfig { return c.cfg }
func (c *stubTVDownloadClient) Protocol() domain.Protocol {
	return downloadClientProtocol(c.cfg)
}
func (c *stubTVDownloadClient) Test(_ context.Context) (*download.ClientInfo, error) {
	return &download.ClientInfo{Name: c.cfg.Name, Version: "4.6.0"}, nil
}
func (c *stubTVDownloadClient) Add(_ context.Context, req download.AddRequest) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failAdd {
		return "", errors.New("add failed")
	}
	c.added = append(c.added, req)
	return fmt.Sprintf("dl-%d", len(c.added)), nil
}
func (c *stubTVDownloadClient) GetItems(_ context.Context) ([]download.DownloadItem, error) {
	return nil, nil
}
func (c *stubTVDownloadClient) RemoveItem(_ context.Context, _ string, _ bool) error { return nil }
func (c *stubTVDownloadClient) MarkItemAsImported(_ context.Context, _ string) error { return nil }

type stubTVNotifier struct {
	cfg domain.NotificationConfig
}

func (n *stubTVNotifier) Config() domain.NotificationConfig { return n.cfg }
func (n *stubTVNotifier) Test(_ context.Context) error      { return nil }
func (n *stubTVNotifier) Notify(_ context.Context, _ notify.Event) error {
	return nil
}

type sonarrTestHarness struct {
	srv      *Server
	st       *store.Store
	spec     *openapicheck.Spec
	rootDir  string
	now      time.Time
	apiKey   string
	dlClient *stubTVDownloadClient
	logBuf   bytes.Buffer

	mu              sync.Mutex
	validatedCount  int
	validatedRoutes map[string]struct{}
}

func newSonarrTestHarness(t *testing.T, urlBase string) *sonarrTestHarness {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "telecine.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rootDir := filepath.Join(tmpDir, "tv")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatalf("mkdir rootDir: %v", err)
	}

	var spec *openapicheck.Spec
	if specPath := strings.TrimSpace(os.Getenv("TELECINE_SONARR_OPENAPI_SPEC")); specPath != "" {
		var serr error
		spec, serr = openapicheck.LoadFile(specPath)
		if serr != nil {
			t.Fatalf("openapicheck.LoadFile(%q): %v", specPath, serr)
		}
	}

	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.APIKey = "sonarr-test-api-key-0123456789abcdef"

	h := &sonarrTestHarness{
		st:              st,
		spec:            spec,
		rootDir:         rootDir,
		now:             now,
		apiKey:          cfg.APIKey,
		validatedRoutes: make(map[string]struct{}),
	}

	seeders1 := 45
	peers1 := 52
	seeders2 := 10
	peers2 := 12

	redactor := config.NewRedactor(cfg.Secrets()...)
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&h.logBuf, nil), redactor))

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		URLBase:    urlBase,
		APIKeyFunc: func() string { return h.apiKey },
		Store:      st,
		TVMetadata: newStubTVMetadataProvider(now),
		Redactor:   redactor,
		Logger:     logger,
		Now:        nowFn,
		IndexerFactory: func(c domain.IndexerConfig) (indexer.Client, error) {
			return &stubTVIndexerClient{
				cfg: c,
				releases: []domain.ReleaseInfo{
					{
						GUID:        "rel-bb-s01e01-1080p",
						Title:       "Breaking.Bad.S01E01.1080p.BluRay.x264-GROUP",
						Size:        2_400_000_000,
						DownloadURL: "https://idx.example/dl/1.torrent",
						InfoURL:     "https://idx.example/details/1",
						IndexerID:   c.ID,
						Indexer:     c.Name,
						Protocol:    domain.ProtocolTorrent,
						PublishDate: now.Add(-12 * time.Hour),
						Seeders:     &seeders1,
						Peers:       &peers1,
					},
					{
						GUID:        "rel-bb-s01-pack-720p",
						Title:       "Breaking.Bad.S01.720p.WEB-DL.x264-PACK",
						Size:        8_000_000_000,
						DownloadURL: "https://idx.example/dl/2.torrent",
						IndexerID:   c.ID,
						Indexer:     c.Name,
						Protocol:    domain.ProtocolTorrent,
						PublishDate: now.Add(-24 * time.Hour),
						Seeders:     &seeders2,
						Peers:       &peers2,
					},
				},
			}, nil
		},
		DownloadClientFactory: func(c domain.DownloadClientConfig) (download.Client, error) {
			if h.dlClient == nil {
				h.dlClient = &stubTVDownloadClient{cfg: c}
			}
			return h.dlClient, nil
		},
		NotifierFactory: func(c domain.NotificationConfig) (notify.Notifier, error) {
			return &stubTVNotifier{cfg: c}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h.srv = srv
	return h
}

func (h *sonarrTestHarness) doRaw(t *testing.T, method, target string, body any, auth bool) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			bodyReader = strings.NewReader(v)
		case []byte:
			bodyReader = bytes.NewReader(v)
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal body %s %s: %v", method, target, err)
			}
			bodyReader = bytes.NewReader(raw)
		}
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

func (h *sonarrTestHarness) validateOpenAPI(t *testing.T, method, target string, rec *httptest.ResponseRecorder, routePattern string) {
	t.Helper()
	pathOnly := target
	if idx := strings.IndexByte(pathOnly, '?'); idx >= 0 {
		pathOnly = pathOnly[:idx]
	}
	// Swashbuckle in testdata/sonarr/openapi.json documents 2xx responses under "200",
	// whereas real Sonarr returns 201 Created / 202 Accepted / 204 No Content.
	statusForSpec := rec.Code
	if statusForSpec == http.StatusCreated || statusForSpec == http.StatusAccepted || statusForSpec == http.StatusNoContent {
		statusForSpec = http.StatusOK
	}
	if h.spec != nil {
		err := h.spec.ValidateResponse(openapicheck.HTTPResponse{
			Method:      method,
			Path:        pathOnly,
			StatusCode:  statusForSpec,
			ContentType: rec.Header().Get("Content-Type"),
			Body:        rec.Body.Bytes(),
		})
		if err != nil {
			t.Fatalf("OpenAPI validation failed for %s %s (status=%d): %v\nbody=%s",
				method, target, rec.Code, err, rec.Body.String())
		}
	}
	h.mu.Lock()
	h.validatedCount++
	if routePattern == "" {
		routePattern = method + " " + pathOnly
	}
	h.validatedRoutes[routePattern] = struct{}{}
	h.mu.Unlock()
}

func (h *sonarrTestHarness) doAndValidate(t *testing.T, method, target string, body any, wantStatus int, routePattern string) *httptest.ResponseRecorder {
	t.Helper()
	rec := h.doRaw(t, method, target, body, true)
	if rec.Code != wantStatus {
		t.Fatalf("%s %s status = %d, want %d; body=%s", method, target, rec.Code, wantStatus, rec.Body.String())
	}
	h.validateOpenAPI(t, method, target, rec, routePattern)
	return rec
}

func decodeJSONBody[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal response (%T): %v\nbody=%s", out, err, rec.Body.String())
	}
	return out
}

func setField(fields []FieldResource, name string, val any) []FieldResource {
	out := make([]FieldResource, len(fields))
	copy(out, fields)
	for i := range out {
		if strings.EqualFold(out[i].Name, name) {
			out[i].Value = val
		}
	}
	return out
}

func TestSonarrAuthURLBaseAndKeyRotation(t *testing.T) {
	h := newSonarrTestHarness(t, "/sonarr")

	// Unauthenticated /ping and /api succeed under URLBase, with X-Application-Version header.
	for _, path := range []string{"/sonarr/ping", "/sonarr/api"} {
		rec := h.doRaw(t, http.MethodGet, path, nil, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s without key = %d, want 200", path, rec.Code)
		}
		if got := rec.Header().Get("X-Application-Version"); got != defaultSonarrVersion {
			t.Fatalf("X-Application-Version = %q, want %q", got, defaultSonarrVersion)
		}
	}

	// Protected /api/v3 endpoint returns 401 without key or with wrong key.
	recNoAuth := h.doRaw(t, http.MethodGet, "/sonarr/api/v3/series", nil, false)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("GET /sonarr/api/v3/series without key = %d, want 401", recNoAuth.Code)
	}

	// Query param ?apikey= auth works and query secret is redacted from logs.
	reqQ := httptest.NewRequest(http.MethodGet, "/sonarr/api/v3/system/status?apikey="+h.apiKey, nil)
	recQ := httptest.NewRecorder()
	h.srv.ServeHTTP(recQ, reqQ)
	if recQ.Code != http.StatusOK {
		t.Fatalf("GET with ?apikey= status = %d, want 200", recQ.Code)
	}
	if strings.Contains(h.logBuf.String(), h.apiKey) {
		t.Fatalf("logs leaked API key: %s", h.logBuf.String())
	}

	// Hot key rotation via APIKeyFunc immediately rejects old key and accepts new key.
	oldKey := h.apiKey
	h.apiKey = "rotated-sonarr-key-9999"

	reqOld := httptest.NewRequest(http.MethodGet, "/sonarr/api/v3/system/status", nil)
	reqOld.Header.Set("X-Api-Key", oldKey)
	recOld := httptest.NewRecorder()
	h.srv.ServeHTTP(recOld, reqOld)
	if recOld.Code != http.StatusUnauthorized {
		t.Fatalf("old key after rotation = %d, want 401", recOld.Code)
	}

	reqNew := httptest.NewRequest(http.MethodGet, "/sonarr/api/v3/system/status", nil)
	reqNew.Header.Set("X-Api-Key", h.apiKey)
	recNew := httptest.NewRecorder()
	h.srv.ServeHTTP(recNew, reqNew)
	if recNew.Code != http.StatusOK {
		t.Fatalf("new key after rotation = %d, want 200", recNew.Code)
	}
}

func TestSonarrOpenAPIContract(t *testing.T) {
	h := newSonarrTestHarness(t, "")
	defer func() {
		h.mu.Lock()
		count := h.validatedCount
		routes := len(h.validatedRoutes)
		h.mu.Unlock()
		t.Logf("Validated %d Sonarr OpenAPI responses across %d routes", count, routes)
	}()

	// 1. Public discovery & system endpoints
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		rec := h.doRaw(t, m, "/ping", nil, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /ping = %d, want 200", m, rec.Code)
		}
		if m == http.MethodGet {
			h.validateOpenAPI(t, m, "/ping", rec, "GET /ping")
		}
	}
	apiRec := h.doRaw(t, http.MethodGet, "/api", nil, false)
	if apiRec.Code != http.StatusOK {
		t.Fatalf("GET /api = %d, want 200", apiRec.Code)
	}
	h.validateOpenAPI(t, http.MethodGet, "/api", apiRec, "GET /api")

	sysRec := h.doAndValidate(t, http.MethodGet, "/api/v3/system/status", nil, http.StatusOK, "GET /api/v3/system/status")
	sys := decodeJSONBody[SystemResource](t, sysRec)
	if sys.AppName != "Sonarr" || sys.Version != defaultSonarrVersion {
		t.Fatalf("unexpected system/status: %+v", sys)
	}

	h.doAndValidate(t, http.MethodGet, "/api/v3/health", nil, http.StatusOK, "GET /api/v3/health")
	h.doAndValidate(t, http.MethodGet, "/api/v3/diskspace", nil, http.StatusOK, "GET /api/v3/diskspace")
	h.doAndValidate(t, http.MethodGet, "/api/v3/system/task", nil, http.StatusOK, "GET /api/v3/system/task")
	h.doAndValidate(t, http.MethodGet, "/api/v3/language", nil, http.StatusOK, "GET /api/v3/language")

	// 2. RootFolder (series media_type) + unmapped folder detection
	if err := os.MkdirAll(filepath.Join(h.rootDir, "Unmapped Show"), 0o755); err != nil {
		t.Fatalf("mkdir unmapped: %v", err)
	}
	rfRec := h.doAndValidate(t, http.MethodPost, "/api/v3/rootfolder", RootFolderResource{Path: h.rootDir}, http.StatusCreated, "POST /api/v3/rootfolder")
	rf := decodeJSONBody[RootFolderResource](t, rfRec)
	if rf.ID <= 0 || !rf.Accessible || len(rf.UnmappedFolders) != 1 {
		t.Fatalf("unexpected rootfolder: %+v", rf)
	}
	// Verify DB media_type = 'series'
	rfListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/rootfolder", nil, http.StatusOK, "GET /api/v3/rootfolder")
	rfList := decodeJSONBody[[]RootFolderResource](t, rfListRec)
	if len(rfList) != 1 || rfList[0].ID != rf.ID {
		t.Fatalf("unexpected rootfolder list: %+v", rfList)
	}

	// 3. Tags + TagDetails
	tagRec := h.doAndValidate(t, http.MethodPost, "/api/v3/tag", TagResource{Label: "anime"}, http.StatusCreated, "POST /api/v3/tag")
	tag := decodeJSONBody[TagResource](t, tagRec)
	h.doAndValidate(t, http.MethodGet, "/api/v3/tag", nil, http.StatusOK, "GET /api/v3/tag")
	h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/tag/%d", tag.ID), TagResource{ID: tag.ID, Label: "tv-hd"}, http.StatusAccepted, "PUT /api/v3/tag/{id}")

	// 4. Custom Formats + Schema
	cfSchemaRec := h.doAndValidate(t, http.MethodGet, "/api/v3/customformat/schema", nil, http.StatusOK, "GET /api/v3/customformat/schema")
	cfSchemas := decodeJSONBody[[]CustomFormatSpecificationSchema](t, cfSchemaRec)
	if len(cfSchemas) == 0 {
		t.Fatal("expected non-empty custom format schemas")
	}
	inc := true
	cfReq := CustomFormatResource{
		Name:                            "x264-Group",
		IncludeCustomFormatWhenRenaming: &inc,
		Specifications: []CustomFormatSpecificationSchema{{
			Name:           "Group",
			Implementation: "ReleaseGroupSpecification",
			Fields:         []FieldResource{{Name: "value", Value: "^GROUP$"}},
		}},
	}
	cfRec := h.doAndValidate(t, http.MethodPost, "/api/v3/customformat", cfReq, http.StatusCreated, "POST /api/v3/customformat")
	cf := decodeJSONBody[CustomFormatResource](t, cfRec)
	h.doAndValidate(t, http.MethodGet, "/api/v3/customformat", nil, http.StatusOK, "GET /api/v3/customformat")
	cf.Name = "x264-GROUP"
	h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/customformat/%d", cf.ID), cf, http.StatusAccepted, "PUT /api/v3/customformat/{id}")

	// 5. Quality Profile (no language field) + Quality Definition
	qpSchemaRec := h.doAndValidate(t, http.MethodGet, "/api/v3/qualityprofile/schema", nil, http.StatusOK, "GET /api/v3/qualityprofile/schema")
	var rawQP map[string]any
	if err := json.Unmarshal(qpSchemaRec.Body.Bytes(), &rawQP); err != nil {
		t.Fatalf("unmarshal qp schema raw: %v", err)
	}
	if _, hasLang := rawQP["language"]; hasLang {
		t.Fatalf("Sonarr QualityProfileResource must not contain language field")
	}
	qpSchema := decodeJSONBody[QualityProfileResource](t, qpSchemaRec)
	for i := range qpSchema.Items {
		if qpSchema.Items[i].Quality != nil &&
			(qpSchema.Items[i].Quality.ID == domain.QualityBluray1080p.ID ||
				qpSchema.Items[i].Quality.ID == domain.QualityWEBDL720p.ID) {
			qpSchema.Items[i].Allowed = true
		}
		for j := range qpSchema.Items[i].Items {
			if qpSchema.Items[i].Items[j].Quality != nil &&
				qpSchema.Items[i].Items[j].Quality.ID == domain.QualityWEBDL720p.ID {
				qpSchema.Items[i].Allowed = true
			}
		}
	}
	qpSchema.Name = "HD-1080p"
	qpSchema.UpgradeAllowed = true
	qpSchema.Cutoff = domain.QualityBluray1080p.ID
	qpRec := h.doAndValidate(t, http.MethodPost, "/api/v3/qualityprofile", qpSchema, http.StatusCreated, "POST /api/v3/qualityprofile")
	qp := decodeJSONBody[QualityProfileResource](t, qpRec)
	h.doAndValidate(t, http.MethodGet, "/api/v3/qualityprofile", nil, http.StatusOK, "GET /api/v3/qualityprofile")
	qp.Name = "HD-1080p-Updated"
	h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/qualityprofile/%d", qp.ID), qp, http.StatusAccepted, "PUT /api/v3/qualityprofile/{id}")

	qdListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/qualitydefinition", nil, http.StatusOK, "GET /api/v3/qualitydefinition")
	qds := decodeJSONBody[[]QualityDefinitionResource](t, qdListRec)
	if len(qds) == 0 {
		t.Fatal("expected quality definitions")
	}
	maxSz := 120.0
	qds[0].MaxSize = &maxSz
	h.doAndValidate(t, http.MethodPut, "/api/v3/qualitydefinition/update", []QualityDefinitionResource{qds[0]}, http.StatusOK, "PUT /api/v3/qualitydefinition/update")

	// 6. Indexer (Prowlarr sync style) + secret masking + test
	idxSchemaRec := h.doAndValidate(t, http.MethodGet, "/api/v3/indexer/schema", nil, http.StatusOK, "GET /api/v3/indexer/schema")
	idxSchemas := decodeJSONBody[[]IndexerResource](t, idxSchemaRec)
	var torznabSchema IndexerResource
	for _, sc := range idxSchemas {
		if sc.Implementation == "Torznab" {
			torznabSchema = sc
			break
		}
	}
	torznabSchema.Name = "ProwlarrSyncIndexer"
	torznabSchema.Fields = setField(torznabSchema.Fields, "baseUrl", "https://prowlarr.local/1")
	torznabSchema.Fields = setField(torznabSchema.Fields, "apiKey", "real-prowlarr-key")
	torznabSchema.Tags = []int64{tag.ID}
	idxRec := h.doAndValidate(t, http.MethodPost, "/api/v3/indexer", torznabSchema, http.StatusCreated, "POST /api/v3/indexer")
	createdIdx := decodeJSONBody[IndexerResource](t, idxRec)
	if got := indexFields(createdIdx.Fields).str("", "apiKey"); got != maskedSecret {
		t.Fatalf("expected masked apiKey %q, got %q", maskedSecret, got)
	}
	// PUT with ******** preserves real-prowlarr-key in DB
	createdIdx.Priority = 10
	h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/indexer/%d", createdIdx.ID), createdIdx, http.StatusAccepted, "PUT /api/v3/indexer/{id}")
	storedIdx, err := h.st.ReadQueries().GetIndexer(context.Background(), createdIdx.ID)
	if err != nil || !strings.Contains(storedIdx.SettingsJson, "real-prowlarr-key") {
		t.Fatalf("expected preserved real apiKey in DB, got %q (err=%v)", storedIdx.SettingsJson, err)
	}
	h.doAndValidate(t, http.MethodGet, "/api/v3/indexer", nil, http.StatusOK, "GET /api/v3/indexer")
	h.doAndValidate(t, http.MethodPost, "/api/v3/indexer/test", createdIdx, http.StatusNoContent, "POST /api/v3/indexer/test")

	// 7. Download Client (tvCategory mapping + secret masking) + Notification (onSeriesAdd)
	dcSchemaRec := h.doAndValidate(t, http.MethodGet, "/api/v3/downloadclient/schema", nil, http.StatusOK, "GET /api/v3/downloadclient/schema")
	dcSchemas := decodeJSONBody[[]DownloadClientResource](t, dcSchemaRec)
	qbitSchema := dcSchemas[0]
	var qbitLayoutOpts []SelectOptionResource
	for _, f := range qbitSchema.Fields {
		if f.Name == "contentLayout" {
			qbitLayoutOpts = f.SelectOptions
			break
		}
	}
	wantLayoutOpts := []SelectOptionResource{
		{Value: float64(0), Name: "Default", Order: 0},
		{Value: float64(1), Name: "Original", Order: 1},
		{Value: float64(2), Name: "Subfolder", Order: 2},
		{Value: float64(3), Name: "NoSubfolder", Order: 3},
	}
	if len(qbitLayoutOpts) != len(wantLayoutOpts) {
		t.Fatalf("qBittorrent contentLayout options = %+v, want %+v", qbitLayoutOpts, wantLayoutOpts)
	}
	for i, want := range wantLayoutOpts {
		if qbitLayoutOpts[i] != want {
			t.Fatalf("qBittorrent contentLayout option[%d] = %+v, want %+v", i, qbitLayoutOpts[i], want)
		}
	}
	qbitSchema.Name = "qBittorrentTV"
	qbitSchema.Enable = true
	qbitSchema.Fields = setField(qbitSchema.Fields, "password", "qb-secret-pass")
	qbitSchema.Fields = setField(qbitSchema.Fields, "tvCategory", "tv-sonarr")
	dcRec := h.doAndValidate(t, http.MethodPost, "/api/v3/downloadclient", qbitSchema, http.StatusCreated, "POST /api/v3/downloadclient")
	createdDC := decodeJSONBody[DownloadClientResource](t, dcRec)
	if got := indexFields(createdDC.Fields).str("", "tvCategory"); got != "tv-sonarr" {
		t.Fatalf("expected tvCategory=tv-sonarr, got %q", got)
	}
	h.doAndValidate(t, http.MethodGet, "/api/v3/downloadclient", nil, http.StatusOK, "GET /api/v3/downloadclient")
	h.doAndValidate(t, http.MethodPost, "/api/v3/downloadclient/test", createdDC, http.StatusNoContent, "POST /api/v3/downloadclient/test")

	notifSchemaRec := h.doAndValidate(t, http.MethodGet, "/api/v3/notification/schema", nil, http.StatusOK, "GET /api/v3/notification/schema")
	notifSchemas := decodeJSONBody[[]NotificationResource](t, notifSchemaRec)
	wh := notifSchemas[0]
	wh.Name = "WebhookTV"
	wh.OnGrab = true
	wh.OnSeriesAdd = true
	wh.Fields = setField(wh.Fields, "url", "https://hooks.example/sonarr")
	notifRec := h.doAndValidate(t, http.MethodPost, "/api/v3/notification", wh, http.StatusCreated, "POST /api/v3/notification")
	createdNotif := decodeJSONBody[NotificationResource](t, notifRec)
	h.doAndValidate(t, http.MethodGet, "/api/v3/notification", nil, http.StatusOK, "GET /api/v3/notification")
	h.doAndValidate(t, http.MethodPost, "/api/v3/notification/test", createdNotif, http.StatusNoContent, "POST /api/v3/notification/test")

	// 8. Config endpoints (tv_naming, host, mediamanagement)
	namingRec := h.doAndValidate(t, http.MethodGet, "/api/v3/config/naming", nil, http.StatusOK, "GET /api/v3/config/naming")
	naming := decodeJSONBody[NamingConfigResource](t, namingRec)
	naming.RenameEpisodes = true
	naming.ColonReplacementFormat = 2
	naming.MultiEpisodeStyle = 4
	h.doAndValidate(t, http.MethodPut, "/api/v3/config/naming/1", naming, http.StatusAccepted, "PUT /api/v3/config/naming/{id}")
	if row, serr := h.st.ReadQueries().GetSetting(context.Background(), "tv_naming"); serr != nil || !strings.Contains(row.ValueJson, `"renameEpisodes":true`) {
		t.Fatalf("expected tv_naming setting saved, got %+v err=%v", row, serr)
	}
	h.doAndValidate(t, http.MethodGet, "/api/v3/config/host", nil, http.StatusOK, "GET /api/v3/config/host")
	mmRec := h.doAndValidate(t, http.MethodGet, "/api/v3/config/mediamanagement", nil, http.StatusOK, "GET /api/v3/config/mediamanagement")
	mm := decodeJSONBody[MediaManagementConfigResource](t, mmRec)
	mm.CreateEmptySeriesFolders = true
	h.doAndValidate(t, http.MethodPut, "/api/v3/config/mediamanagement/1", mm, http.StatusAccepted, "PUT /api/v3/config/mediamanagement/{id}")

	// 9. Series Lookup, Add, Get, List (?tvdbId=), Update, TagDetail
	lookupRec := h.doAndValidate(t, http.MethodGet, "/api/v3/series/lookup?term=breaking", nil, http.StatusOK, "GET /api/v3/series/lookup")
	lookups := decodeJSONBody[[]SeriesResource](t, lookupRec)
	if len(lookups) != 1 || lookups[0].TVDBID != 81189 {
		t.Fatalf("unexpected series lookup: %+v", lookups)
	}

	addSeriesReq := SeriesResource{
		Title:            "Breaking Bad",
		TVDBID:           81189,
		QualityProfileID: qp.ID,
		RootFolderPath:   rf.Path,
		SeriesType:       "standard",
		Monitored:        true,
		SeasonFolder:     true,
		Tags:             []int64{tag.ID},
		AddOptions: &AddSeriesOptions{
			Monitor:                  "all",
			SearchForMissingEpisodes: true,
		},
	}
	serRec := h.doAndValidate(t, http.MethodPost, "/api/v3/series", addSeriesReq, http.StatusCreated, "POST /api/v3/series")
	createdSer := decodeJSONBody[SeriesResource](t, serRec)
	if createdSer.ID <= 0 || createdSer.Statistics == nil || createdSer.Statistics.TotalEpisodeCount != 3 || createdSer.Statistics.SeasonCount != 2 {
		t.Fatalf("unexpected created series: %+v", createdSer)
	}

	h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/series?tvdbId=%d", 81189), nil, http.StatusOK, "GET /api/v3/series")
	h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/series/%d", createdSer.ID), nil, http.StatusOK, "GET /api/v3/series/{id}")
	createdSer.Monitored = true
	h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/series/%d", createdSer.ID), createdSer, http.StatusAccepted, "PUT /api/v3/series/{id}")

	tagDetRec := h.doAndValidate(t, http.MethodGet, "/api/v3/tag/detail", nil, http.StatusOK, "GET /api/v3/tag/detail")
	tagDets := decodeJSONBody[[]TagDetailsResource](t, tagDetRec)
	if len(tagDets) == 0 || len(tagDets[0].SeriesIDs) != 1 || tagDets[0].SeriesIDs[0] != createdSer.ID {
		t.Fatalf("expected tag detail seriesIds=[%d], got %+v", createdSer.ID, tagDets)
	}

	// 10. Episodes, Monitor Toggle, EpisodeFile CRUD
	epsRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/episode?seriesId=%d&includeSeries=true", createdSer.ID), nil, http.StatusOK, "GET /api/v3/episode")
	eps := decodeJSONBody[[]EpisodeResource](t, epsRec)
	if len(eps) != 3 {
		t.Fatalf("expected 3 episodes, got %d", len(eps))
	}
	ep1 := eps[0]
	h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/episode/%d", ep1.ID), nil, http.StatusOK, "GET /api/v3/episode/{id}")

	monRec := h.doAndValidate(t, http.MethodPut, "/api/v3/episode/monitor", EpisodesMonitoredResource{
		EpisodeIDs: []int64{ep1.ID},
		Monitored:  false,
	}, http.StatusAccepted, "PUT /api/v3/episode/monitor")
	monEps := decodeJSONBody[[]EpisodeResource](t, monRec)
	if len(monEps) != 1 || monEps[0].Monitored {
		t.Fatalf("expected episode unmonitored, got %+v", monEps)
	}
	h.doAndValidate(t, http.MethodPut, "/api/v3/episode/monitor", EpisodesMonitoredResource{
		EpisodeIDs: []int64{ep1.ID},
		Monitored:  true,
	}, http.StatusAccepted, "PUT /api/v3/episode/monitor")

	// Seed an episode file linked to ep2 to exercise EpisodeFile & Wanted/Cutoff!
	efPath := filepath.Join(createdSer.Path, "Season 1", "Breaking Bad - S01E02.mkv")
	if err := os.MkdirAll(filepath.Dir(efPath), 0o755); err != nil {
		t.Fatalf("mkdir season dir: %v", err)
	}
	if err := os.WriteFile(efPath, []byte("video"), 0o644); err != nil {
		t.Fatalf("write ep file: %v", err)
	}
	qBytes, _ := json.Marshal(domain.NewQualityModel(domain.QualityWEBDL720p, domain.Revision{Version: 1}))
	lBytes, _ := json.Marshal([]domain.Language{domain.LanguageEnglish})
	createdEF, err := h.st.WriteQueries().CreateEpisodeFile(context.Background(), sqlc.CreateEpisodeFileParams{
		SeriesID:      createdSer.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 1/Breaking Bad - S01E02.mkv",
		Path:          efPath,
		Size:          1_500_000_000,
		DateAdded:     h.now.Format(time.RFC3339),
		SceneName:     "Breaking.Bad.S01E02.720p.WEB-DL-GROUP",
		ReleaseGroup:  "GROUP",
		QualityJson:   string(qBytes),
		LanguagesJson: string(lBytes),
		IndexerFlags:  0,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}
	if err := h.st.WriteQueries().SetEpisodeFileID(context.Background(), sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: createdEF.ID, Valid: true},
		ID:            eps[1].ID,
	}); err != nil {
		t.Fatalf("SetEpisodeFileID: %v", err)
	}

	efListRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/episodefile?seriesId=%d", createdSer.ID), nil, http.StatusOK, "GET /api/v3/episodefile")
	efList := decodeJSONBody[[]EpisodeFileResource](t, efListRec)
	if len(efList) != 1 || !efList[0].QualityCutoffNotMet || efList[0].CustomFormatScore != 0 {
		t.Fatalf("unexpected episodefile list: %+v", efList)
	}
	h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/episodefile/%d", createdEF.ID), nil, http.StatusOK, "GET /api/v3/episodefile/{id}")

	// 11. Calendar, Wanted/Missing, Wanted/Cutoff
	calStart := h.now.Add(-20 * 24 * time.Hour).Format(time.RFC3339)
	calEnd := h.now.Add(10 * 24 * time.Hour).Format(time.RFC3339)
	calRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/calendar?start=%s&end=%s&unmonitored=false&includeSeries=true", calStart, calEnd), nil, http.StatusOK, "GET /api/v3/calendar")
	calEps := decodeJSONBody[[]EpisodeResource](t, calRec)
	if len(calEps) != 3 || calEps[0].Series == nil {
		t.Fatalf("expected 3 calendar episodes with embedded series, got %+v", calEps)
	}

	missingRec := h.doAndValidate(t, http.MethodGet, "/api/v3/wanted/missing?page=1&pageSize=20&sortKey=airDateUtc&sortDirection=descending", nil, http.StatusOK, "GET /api/v3/wanted/missing")
	missingPage := decodeJSONBody[PagingResource[EpisodeResource]](t, missingRec)
	if missingPage.TotalRecords != 1 || missingPage.Records[0].ID != ep1.ID {
		t.Fatalf("expected 1 missing aired episode (%d), got %+v", ep1.ID, missingPage)
	}

	cutoffRec := h.doAndValidate(t, http.MethodGet, "/api/v3/wanted/cutoff?page=1&pageSize=20", nil, http.StatusOK, "GET /api/v3/wanted/cutoff")
	cutoffPage := decodeJSONBody[PagingResource[EpisodeResource]](t, cutoffRec)
	if cutoffPage.TotalRecords != 1 || cutoffPage.Records[0].ID != eps[1].ID {
		t.Fatalf("expected 1 cutoff unmet episode (%d), got %+v", eps[1].ID, cutoffPage)
	}

	// 12. Interactive Release Search & Grab
	relRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/release?episodeId=%d", ep1.ID), nil, http.StatusOK, "GET /api/v3/release")
	rels := decodeJSONBody[[]ReleaseResource](t, relRec)
	if len(rels) == 0 || !rels[0].Approved {
		t.Fatalf("expected approved release for S01E01, got %+v", rels)
	}
	h.doAndValidate(t, http.MethodPost, "/api/v3/release", rels[0], http.StatusOK, "POST /api/v3/release")
	if h.dlClient == nil || len(h.dlClient.added) != 1 || h.dlClient.added[0].MediaType != domain.MediaTypeSeries {
		t.Fatalf("expected download client grab with MediaTypeSeries, got %+v", h.dlClient)
	}

	// 13. Queue, History, Blocklist, Command
	h.doAndValidate(t, http.MethodGet, "/api/v3/queue", nil, http.StatusOK, "GET /api/v3/queue")
	h.doAndValidate(t, http.MethodGet, "/api/v3/queue/status", nil, http.StatusOK, "GET /api/v3/queue/status")

	histRec := h.doAndValidate(t, http.MethodGet, "/api/v3/history", nil, http.StatusOK, "GET /api/v3/history")
	histPage := decodeJSONBody[PagingResource[HistoryResource]](t, histRec)
	if histPage.TotalRecords != 1 || histPage.Records[0].EventType != "grabbed" {
		t.Fatalf("expected 1 grabbed history record, got %+v", histPage)
	}
	h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/history/series?seriesId=%d", createdSer.ID), nil, http.StatusOK, "GET /api/v3/history/series")

	blRow, err := h.st.WriteQueries().CreateSeriesBlocklist(context.Background(), sqlc.CreateSeriesBlocklistParams{
		SeriesID:       createdSer.ID,
		EpisodeIdsJson: fmt.Sprintf("[%d]", ep1.ID),
		SourceTitle:    "Breaking.Bad.S01E01.BAD-GRP",
		QualityJson:    string(qBytes),
		LanguagesJson:  string(lBytes),
		Protocol:       "torrent",
		Indexer:        "ProwlarrSyncIndexer",
		Date:           h.now.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateSeriesBlocklist: %v", err)
	}
	h.doAndValidate(t, http.MethodGet, "/api/v3/blocklist", nil, http.StatusOK, "GET /api/v3/blocklist")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/blocklist/%d", blRow.ID), nil, http.StatusOK, "DELETE /api/v3/blocklist/{id}")

	cmdPostRec := h.doAndValidate(t, http.MethodPost, "/api/v3/command", map[string]any{"name": "SeriesSearch", "seriesId": createdSer.ID}, http.StatusCreated, "POST /api/v3/command")
	cmd := decodeJSONBody[CommandResource](t, cmdPostRec)
	h.doAndValidate(t, http.MethodGet, "/api/v3/command", nil, http.StatusOK, "GET /api/v3/command")
	h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/command/%d", cmd.ID), nil, http.StatusOK, "GET /api/v3/command/{id}")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/command/%d", cmd.ID), nil, http.StatusOK, "DELETE /api/v3/command/{id}")

	// 14. EpisodeFile Delete + Series Delete with addImportListExclusion=true + ImportListExclusion cleanup
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/episodefile/%d", createdEF.ID), nil, http.StatusOK, "DELETE /api/v3/episodefile/{id}")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/series/%d?deleteFiles=false&addImportListExclusion=true", createdSer.ID), nil, http.StatusOK, "DELETE /api/v3/series/{id}")

	exclRec := h.doAndValidate(t, http.MethodGet, "/api/v3/importlistexclusion", nil, http.StatusOK, "GET /api/v3/importlistexclusion")
	excls := decodeJSONBody[[]ImportListExclusionResource](t, exclRec)
	if len(excls) != 1 || excls[0].TVDBID != 81189 {
		t.Fatalf("expected 1 series import exclusion (81189), got %+v", excls)
	}
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/importlistexclusion/%d", excls[0].ID), nil, http.StatusOK, "DELETE /api/v3/importlistexclusion/{id}")

	// Cleanup remaining providers/profiles/tags/rootfolder
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/notification/%d", createdNotif.ID), nil, http.StatusOK, "DELETE /api/v3/notification/{id}")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/downloadclient/%d", createdDC.ID), nil, http.StatusOK, "DELETE /api/v3/downloadclient/{id}")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/indexer/%d", createdIdx.ID), nil, http.StatusOK, "DELETE /api/v3/indexer/{id}")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/qualityprofile/%d", qp.ID), nil, http.StatusOK, "DELETE /api/v3/qualityprofile/{id}")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/customformat/%d", cf.ID), nil, http.StatusOK, "DELETE /api/v3/customformat/{id}")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/tag/%d", tag.ID), nil, http.StatusOK, "DELETE /api/v3/tag/{id}")
	h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/rootfolder/%d", rf.ID), nil, http.StatusOK, "DELETE /api/v3/rootfolder/{id}")
}

func TestSonarrQueueProgressAndNotificationMediaScope(t *testing.T) {
	h := newSonarrTestHarness(t, "")
	exec, ok := h.srv.executor.(*defaultTVCommandExecutor)
	if !ok {
		t.Fatalf("unexpected executor type %T", h.srv.executor)
	}

	// Inject an active QueueEntry into the executor to verify SizeLeft/TimeLeft/EstimatedCompletionTime serialization.
	eta := 4*time.Minute + 5*time.Second
	est := h.now.Add(eta).UTC()
	exec.mu.Lock()
	exec.queue = append(exec.queue, QueueEntry{
		ID:                  101,
		DownloadClientID:    1,
		Title:               "Breaking.Bad.S01E01.1080p.WEB-DL",
		Protocol:            domain.ProtocolUsenet,
		Indexer:             "NZBGeek",
		Size:                4_000_000_000,
		SizeLeft:            1_500_000_000,
		TimeLeft:            &eta,
		EstimatedCompletion: &est,
		Added:               &h.now,
		State:               domain.TrackedDownloadStateDownloading,
		Status:              domain.TrackedDownloadStatusOk,
		DownloadID:          "nzo_tv_1",
	})
	exec.mu.Unlock()

	qRec := h.doAndValidate(t, http.MethodGet, "/api/v3/queue?includeUnknownSeriesItems=true", nil, http.StatusOK, "GET /api/v3/queue")
	qPage := decodeJSONBody[PagingResource[QueueResource]](t, qRec)
	if len(qPage.Records) != 1 {
		t.Fatalf("expected 1 queue item, got %d", len(qPage.Records))
	}
	item := qPage.Records[0]
	if item.Size != 4_000_000_000 || item.SizeLeft != 1_500_000_000 {
		t.Fatalf("queue size=%v sizeleft=%v, want 4000000000 / 1500000000", item.Size, item.SizeLeft)
	}
	if item.TimeLeft == nil || *item.TimeLeft != "00:04:05" {
		t.Fatalf("queue timeleft=%v, want 00:04:05", item.TimeLeft)
	}
	if item.EstimatedCompletionTime == nil || *item.EstimatedCompletionTime == "" {
		t.Fatalf("expected non-empty estimatedCompletionTime")
	}

	// Verify Sonarr notification schema exposes mediaScope and persists "series".
	schemas := decodeJSONBody[[]NotificationResource](t, h.doAndValidate(t, http.MethodGet, "/api/v3/notification/schema", nil, http.StatusOK, "GET /api/v3/notification/schema"))
	wh := schemas[0]
	wh.Name = "Chaski TV"
	wh.OnGrab = true
	wh.Fields = setField(wh.Fields, "url", "https://chaski.local/hooks/sonarr")
	wh.Fields = setField(wh.Fields, "mediaScope", "series")
	created := decodeJSONBody[NotificationResource](t, h.doAndValidate(t, http.MethodPost, "/api/v3/notification", wh, http.StatusCreated, "POST /api/v3/notification"))
	if got := indexFields(created.Fields).str("", "mediaScope"); got != "series" {
		t.Fatalf("created Sonarr notification mediaScope = %q, want series", got)
	}
}

func TestSonarrHistoryPaginationSlicesBeforeHydration(t *testing.T) {
	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := h.st.WithTx(ctx, func(q *sqlc.Queries) error {
		qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
			Name:              "TV Profile",
			UpgradeAllowed:    1,
			Cutoff:            3,
			ItemsJson:         `[]`,
			FormatItemsJson:   `[]`,
			MinFormatScore:    0,
			CutoffFormatScore: 0,
			LanguageID:        1,
		})
		if err != nil {
			return err
		}
		ser, err := q.CreateSeries(ctx, sqlc.CreateSeriesParams{
			TvdbID:             54321,
			Title:              "History Show",
			OriginalTitle:      "History Show",
			SortTitle:          "history show",
			CleanTitle:         "historyshow",
			TitleSlug:          "history-show",
			Year:               2026,
			Status:             "continuing",
			SeriesType:         "standard",
			Monitored:          1,
			SeasonFolder:       1,
			Path:               "/tv/History Show",
			RootFolderPath:     "/tv",
			QualityProfileID:   qp.ID,
			OriginalLanguageID: 1,
			GenresJson:         `[]`,
			RatingsJson:        `{}`,
			ImagesJson:         `[]`,
			AddedAt:            base.Format(time.RFC3339),
		})
		if err != nil {
			return err
		}
		for i := range 95 {
			_, err := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
				SeriesID:      sql.NullInt64{Int64: ser.ID, Valid: true},
				SourceTitle:   fmt.Sprintf("Show.S01E%03d.1080p.WEB-DL-GRP", i),
				QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p","source":"web","resolution":1080}}`,
				LanguagesJson: `[{"id":1,"name":"English"}]`,
				EventType:     string(domain.HistoryEventGrabbed),
				DownloadID:    fmt.Sprintf("dl-tv-%03d", i),
				DataJson:      `{}`,
				Date:          base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
			})
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed series history: %v", err)
	}

	rec := h.doAndValidate(t, http.MethodGet, "/api/v3/history?page=2&pageSize=20&sortKey=date&sortDirection=descending", nil, http.StatusOK, "GET /api/v3/history")
	page := decodeJSONBody[PagingResource[HistoryResource]](t, rec)
	if page.TotalRecords != 95 {
		t.Fatalf("TotalRecords = %d, want 95", page.TotalRecords)
	}
	if len(page.Records) != 20 {
		t.Fatalf("len(Records) = %d, want 20", len(page.Records))
	}
	if page.Records[0].SourceTitle != "Show.S01E074.1080p.WEB-DL-GRP" {
		t.Fatalf("page 2 first record = %q, want E074", page.Records[0].SourceTitle)
	}
	if page.Records[19].SourceTitle != "Show.S01E055.1080p.WEB-DL-GRP" {
		t.Fatalf("page 2 last record = %q, want E055", page.Records[19].SourceTitle)
	}
}

type conflictCommandExecutor struct {
	TVCommandExecutor
}

func (e conflictCommandExecutor) EnqueueCommand(_ context.Context, _ string, _ map[string]any) (CommandResource, error) {
	return CommandResource{}, fmt.Errorf("%w: conflicting importMode", ErrCommandConflict)
}

func TestSonarrPostCommandReturnsConflictOnErrCommandConflict(t *testing.T) {
	h := newSonarrTestHarness(t, "")
	h.srv.executor = conflictCommandExecutor{TVCommandExecutor: h.srv.executor}

	body := bytes.NewBufferString(`{"name":"DownloadedEpisodesScan","path":"/downloads/ep","importMode":"copy"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v3/command", body)
	req.Header.Set("X-Api-Key", h.apiKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("Sonarr POST /api/v3/command conflict status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
}

func insertTestSeries(t *testing.T, st *store.Store, p sqlc.CreateSeriesParams) sqlc.Series {
	t.Helper()
	if p.GenresJson == "" {
		p.GenresJson = `[]`
	}
	if p.RatingsJson == "" {
		p.RatingsJson = `{}`
	}
	if p.ImagesJson == "" {
		p.ImagesJson = `[]`
	}
	if p.OriginalLanguageID == 0 {
		p.OriginalLanguageID = int64(domain.LanguageEnglish.ID)
	}
	if p.AddedAt == "" {
		p.AddedAt = formatTimeUTC(time.Now().UTC())
	}
	row, err := st.WriteQueries().CreateSeries(context.Background(), p)
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}
	return row
}

type libraryOverlapExecutor struct {
	TVCommandExecutor
}

func (libraryOverlapExecutor) RemoveQueueItem(context.Context, int64, bool, bool) error {
	return fmt.Errorf("%w: %w", download.ErrInvalidConfig, download.ErrWatchFolderInLibrary)
}

// A removal the client's configuration refuses is a conflict the user
// resolves there, not a server error.
func TestSonarrDeleteQueueItemReturnsConflictWhenTheWatchFolderOverlapsTheLibrary(t *testing.T) {
	h := newSonarrTestHarness(t, "")
	h.srv.executor = libraryOverlapExecutor{TVCommandExecutor: h.srv.executor}

	req := httptest.NewRequest(http.MethodDelete, "/api/v3/queue/7?removeFromClient=true", nil)
	req.Header.Set("X-Api-Key", h.apiKey)
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "overlaps the library") {
		t.Fatalf("Sonarr DELETE /api/v3/queue/7 status = %d, want 409 naming the overlap (body=%s)", rec.Code, rec.Body.String())
	}
}
