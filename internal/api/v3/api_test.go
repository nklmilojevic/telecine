package v3

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/openapicheck"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type stubMetadataProvider struct {
	moviesByTMDB map[int]domain.Movie
	moviesByIMDb map[string]domain.Movie
}

func newStubMetadataProvider(now time.Time) *stubMetadataProvider {
	inCinemas := now.Add(-120 * 24 * time.Hour)
	digital := now.Add(-60 * 24 * time.Hour)
	physical := now.Add(-30 * 24 * time.Hour)

	m1 := domain.Movie{
		TMDBID:        27205,
		IMDbID:        "tt1375666",
		Title:         "Inception",
		OriginalTitle: "Inception",
		SortTitle:     "inception",
		CleanTitle:    "inception",
		Year:          2010,
		Runtime:       148,
		Overview:      "A thief who steals corporate secrets through dream-sharing technology.",
		Status:        domain.MovieStatusReleased,
		Certification: "PG-13",
		Studio:        "Warner Bros. Pictures",
		Website:       "https://www.warnerbros.com/movies/inception",
		Popularity:    92.5,
		Genres:        []string{"Action", "Science Fiction", "Adventure"},
		Collection: &domain.Collection{
			TMDBID: 1001,
			Title:  "Inception Collection",
		},
		OriginalLanguage: domain.LanguageEnglish,
		Ratings: domain.Ratings{
			TMDB:           &domain.Rating{Votes: 35000, Value: 8.4, Type: domain.RatingTypeUser},
			IMDb:           &domain.Rating{Votes: 2500000, Value: 8.8, Type: domain.RatingTypeUser},
			RottenTomatoes: &domain.Rating{Votes: 360, Value: 87, Type: domain.RatingTypeCritic},
			Metacritic:     &domain.Rating{Votes: 42, Value: 74, Type: domain.RatingTypeCritic},
			Trakt:          &domain.Rating{Votes: 15000, Value: 8.5, Type: domain.RatingTypeUser},
		},
		Images: []domain.Image{
			{CoverType: domain.ImageTypePoster, URL: "/MediaCover/1/poster.jpg", RemoteURL: "https://image.tmdb.org/t/p/original/poster.jpg"},
			{CoverType: domain.ImageTypeFanart, URL: "/MediaCover/1/fanart.jpg", RemoteURL: "https://image.tmdb.org/t/p/original/fanart.jpg"},
		},
		AlternateTitles: []domain.MovieAltTitle{
			{SourceType: domain.AltTitleSourceTMDB, Title: "Origine", CleanTitle: "origine"},
		},
		InCinemas:       &inCinemas,
		DigitalRelease:  &digital,
		PhysicalRelease: &physical,
	}

	m2 := domain.Movie{
		TMDBID:           157336,
		IMDbID:           "tt0816692",
		Title:            "Interstellar",
		OriginalTitle:    "Interstellar",
		SortTitle:        "interstellar",
		CleanTitle:       "interstellar",
		Year:             2014,
		Runtime:          169,
		Overview:         "The adventures of a group of explorers who make use of a newly discovered wormhole.",
		Status:           domain.MovieStatusReleased,
		Certification:    "PG-13",
		Studio:           "Paramount Pictures",
		OriginalLanguage: domain.LanguageEnglish,
		Genres:           []string{"Adventure", "Drama", "Science Fiction"},
		Ratings: domain.Ratings{
			TMDB: &domain.Rating{Votes: 33000, Value: 8.4, Type: domain.RatingTypeUser},
			IMDb: &domain.Rating{Votes: 2000000, Value: 8.7, Type: domain.RatingTypeUser},
		},
		Images: []domain.Image{
			{CoverType: domain.ImageTypePoster, URL: "/MediaCover/2/poster.jpg", RemoteURL: "https://image.tmdb.org/t/p/original/interstellar.jpg"},
		},
		InCinemas:       &inCinemas,
		DigitalRelease:  &digital,
		PhysicalRelease: &physical,
	}

	m3 := domain.Movie{
		TMDBID:           155,
		IMDbID:           "tt0468569",
		Title:            "The Dark Knight",
		OriginalTitle:    "The Dark Knight",
		SortTitle:        "dark knight",
		CleanTitle:       "thedarkknight",
		Year:             2008,
		Runtime:          152,
		Overview:         "Batman raises the stakes in his war on crime.",
		Status:           domain.MovieStatusReleased,
		OriginalLanguage: domain.LanguageEnglish,
		Genres:           []string{"Action", "Crime", "Drama"},
		Ratings: domain.Ratings{
			TMDB: &domain.Rating{Votes: 31000, Value: 8.5, Type: domain.RatingTypeUser},
		},
		InCinemas:       &inCinemas,
		DigitalRelease:  &digital,
		PhysicalRelease: &physical,
	}

	return &stubMetadataProvider{
		moviesByTMDB: map[int]domain.Movie{
			m1.TMDBID: m1,
			m2.TMDBID: m2,
			m3.TMDBID: m3,
		},
		moviesByIMDb: map[string]domain.Movie{
			m1.IMDbID: m1,
			m2.IMDbID: m2,
			m3.IMDbID: m3,
		},
	}
}

func (p *stubMetadataProvider) Search(_ context.Context, query string) ([]domain.Movie, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []domain.Movie
	for _, m := range p.moviesByTMDB {
		if q == "" || strings.Contains(strings.ToLower(m.Title), q) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (p *stubMetadataProvider) LookupTMDB(_ context.Context, tmdbID int) (*domain.Movie, error) {
	m, ok := p.moviesByTMDB[tmdbID]
	if !ok {
		return nil, metadata.ErrNotFound
	}
	cp := m
	return &cp, nil
}

func (p *stubMetadataProvider) LookupIMDB(_ context.Context, imdbID string) (*domain.Movie, error) {
	m, ok := p.moviesByIMDb[strings.ToLower(strings.TrimSpace(imdbID))]
	if !ok {
		return nil, metadata.ErrNotFound
	}
	cp := m
	return &cp, nil
}

func (p *stubMetadataProvider) Collection(_ context.Context, collectionID int) (*domain.Collection, error) {
	if collectionID == 1001 {
		return &domain.Collection{TMDBID: 1001, Title: "Inception Collection"}, nil
	}
	return nil, metadata.ErrNotFound
}

type stubMediaProber struct{}

func (stubMediaProber) Probe(_ context.Context, _ string) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{
		SchemaRevision:               16,
		ContainerFormat:              "matroska",
		VideoFormat:                  "HEVC",
		VideoCodecID:                 "V_MPEGH/ISO/HEVC",
		VideoProfile:                 "Main 10",
		VideoBitrate:                 18_000_000,
		VideoBitDepth:                10,
		VideoColourPrimaries:         "bt2020",
		VideoTransferCharacteristics: "smpte2084",
		VideoHDRFormat:               domain.HDRFormatHDR10,
		Width:                        1920,
		Height:                       1080,
		Resolution:                   "1920x1080",
		RuntimeSeconds:               8880,
		VideoFPS:                     23.976,
		ScanType:                     "Progressive",
		AudioCodec:                   "dts",
		AudioChannels:                6,
		AudioLanguages:               []string{"eng"},
		Subtitles:                    []string{"eng", "spa"},
		AudioStreams: []domain.AudioStream{
			{
				Language:         "eng",
				Format:           "dts",
				CodecID:          "A_DTS",
				Profile:          "DTS-HD MA",
				Bitrate:          3_200_000,
				Channels:         6,
				ChannelPositions: "5.1",
			},
		},
		SubtitleStreams: []domain.SubtitleStream{
			{Language: "eng", Format: "subrip"},
			{Language: "spa", Format: "subrip"},
		},
	}, nil
}

type stubIndexerClient struct {
	cfg      domain.IndexerConfig
	releases []domain.ReleaseInfo
	failTest bool
}

func (c *stubIndexerClient) Config() domain.IndexerConfig { return c.cfg }

func (c *stubIndexerClient) Test(_ context.Context) (*indexer.Capabilities, error) {
	if c.failTest {
		return nil, errors.New("indexer test failed")
	}
	return &indexer.Capabilities{
		SearchAvailable:      true,
		MovieSearchAvailable: true,
		SupportsTMDBID:       true,
		SupportsIMDbID:       true,
	}, nil
}

func (c *stubIndexerClient) FetchRSS(_ context.Context) ([]domain.ReleaseInfo, error) {
	return c.releases, nil
}

func (c *stubIndexerClient) SearchMovie(_ context.Context, _ indexer.MovieQuery) ([]domain.ReleaseInfo, error) {
	return c.releases, nil
}

func (c *stubIndexerClient) FetchDownload(_ context.Context, _ string) (*indexer.DownloadedPayload, error) {
	proto := domain.ProtocolTorrent
	if c.cfg.Kind == domain.IndexerKindNewznab {
		proto = domain.ProtocolUsenet
	}
	return &indexer.DownloadedPayload{
		Protocol: proto,
		Filename: "Inception.2010.1080p.BluRay.x264-GROUP.torrent",
		Data:     []byte("d8:announce26:https://tracker.local/annce"),
	}, nil
}

type stubDownloadClient struct {
	cfg      domain.DownloadClientConfig
	failTest bool
	// failList makes every listing fail, as a client that is down does.
	failList bool
	mu       sync.Mutex
	seq      int
	items    []download.DownloadItem
	removed  []string
	listings int
}

func (c *stubDownloadClient) Config() domain.DownloadClientConfig { return c.cfg }

func (c *stubDownloadClient) Protocol() domain.Protocol {
	switch c.cfg.Kind {
	case domain.DownloadClientKindSABnzbd, domain.DownloadClientKindNZBGet:
		return domain.ProtocolUsenet
	case domain.DownloadClientKindBlackhole:
		if bs, ok := c.cfg.Settings.(domain.BlackholeSettings); ok && bs.Protocol == domain.ProtocolUsenet {
			return domain.ProtocolUsenet
		}
		return domain.ProtocolTorrent
	default:
		return domain.ProtocolTorrent
	}
}

func (c *stubDownloadClient) Test(_ context.Context) (*download.ClientInfo, error) {
	if c.failTest {
		return nil, errors.New("download client test failed")
	}
	return &download.ClientInfo{
		Name:        c.cfg.Name,
		Version:     "4.6.0",
		OutputRoots: []string{"/downloads"},
	}, nil
}

func (c *stubDownloadClient) Add(_ context.Context, req download.AddRequest) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	id := fmt.Sprintf("dl-%d-%d", c.cfg.ID, c.seq)
	c.items = append(c.items, download.DownloadItem{
		DownloadID: id,
		Title:      req.Title,
		Category:   req.Category,
		Protocol:   c.Protocol(),
		Status:     download.ItemStatusQueued,
	})
	return id, nil
}

func (c *stubDownloadClient) GetItems(_ context.Context) ([]download.DownloadItem, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listings++
	if c.failList {
		return nil, errors.New("download client is down")
	}
	out := make([]download.DownloadItem, len(c.items))
	copy(out, c.items)
	return out, nil
}

func (c *stubDownloadClient) RemoveItem(_ context.Context, downloadID string, _ bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removed = append(c.removed, downloadID)
	filtered := c.items[:0]
	for _, it := range c.items {
		if it.DownloadID != downloadID {
			filtered = append(filtered, it)
		}
	}
	c.items = filtered
	return nil
}

func (c *stubDownloadClient) MarkItemAsImported(_ context.Context, _ string) error {
	return nil
}

type stubNotifier struct {
	cfg      domain.NotificationConfig
	failTest bool
}

func (n *stubNotifier) Config() domain.NotificationConfig { return n.cfg }

func (n *stubNotifier) Test(_ context.Context) error {
	if n.failTest {
		return errors.New("notifier test failed")
	}
	return nil
}

func (n *stubNotifier) Notify(_ context.Context, _ notify.Event) error {
	return nil
}

type apiTestHarness struct {
	t            *testing.T
	spec         *openapicheck.Spec
	srv          *Server
	store        *store.Store
	service      *scheduler.Service
	runner       *scheduler.CommandRunner
	bus          *scheduler.EventBus
	logBuf       *bytes.Buffer
	tempDir      string
	rootDir      string
	downloadsDir string
	now          time.Time

	mu              sync.Mutex
	validatedCount  int
	validatedRoutes map[string]struct{}

	dlClients map[int64]*stubDownloadClient
}

func newAPITestHarness(t *testing.T) *apiTestHarness {
	t.Helper()

	ctx := context.Background()
	tmpDir := t.TempDir()
	rootDir := filepath.Join(tmpDir, "movies")
	downloadsDir := filepath.Join(tmpDir, "downloads")
	if err := os.MkdirAll(rootDir, 0o750); err != nil {
		t.Fatalf("mkdir rootDir: %v", err)
	}
	if err := os.MkdirAll(downloadsDir, 0o750); err != nil {
		t.Fatalf("mkdir downloadsDir: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	var logBuf bytes.Buffer
	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.APIKey = "test-super-secret-api-key-123456"
	cfg.TMDBAPIKey = "test-tmdb-secret-999"
	redactor := config.NewRedactor(cfg.Secrets()...)
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&logBuf, nil), redactor))

	meta := newStubMetadataProvider(now)
	var prober mediainfo.Prober = stubMediaProber{}
	naming := organizer.DefaultNamingConfig()
	builder := organizer.NewBuilder(naming)

	libSvc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Provider:  meta,
		Organizer: builder,
		Now:       nowFn,
	})
	if err != nil {
		t.Fatalf("library.NewService: %v", err)
	}

	impCfg := importer.DefaultConfig()
	impCfg.ReadinessAge = time.Nanosecond
	impCfg.SampleMinDuration = 0
	impCfg.RootFolders = []string{rootDir}
	impCfg.AllowedDownloadDirs = []string{downloadsDir}
	impCfg.Clock = nowFn
	imp := importer.New(st, prober, builder, impCfg)

	bus := scheduler.NewEventBus(scheduler.WithEventBusClock(nowFn))
	t.Cleanup(bus.Close)

	seeders := 42
	peers := 50
	h := &apiTestHarness{
		t:               t,
		spec:            loadTestOpenAPISpec(t),
		store:           st,
		bus:             bus,
		logBuf:          &logBuf,
		tempDir:         tmpDir,
		rootDir:         rootDir,
		downloadsDir:    downloadsDir,
		now:             now,
		validatedRoutes: make(map[string]struct{}),
		dlClients:       make(map[int64]*stubDownloadClient),
	}

	idxFactory := func(c domain.IndexerConfig) (indexer.Client, error) {
		rel := domain.ReleaseInfo{
			GUID:        fmt.Sprintf("guid-%d-inception", c.ID),
			Title:       "Inception.2010.1080p.BluRay.x264-GROUP",
			Size:        4_500_000_000,
			DownloadURL: "https://indexer.example.com/download/123",
			InfoURL:     "https://indexer.example.com/details/123",
			CommentURL:  "https://indexer.example.com/comments/123",
			IndexerID:   c.ID,
			Indexer:     c.Name,
			Protocol:    domain.ProtocolTorrent,
			TMDBID:      27205,
			IMDbID:      "tt1375666",
			PublishDate: now.Add(-48 * time.Hour),
			Languages:   []domain.Language{domain.LanguageEnglish},
			Seeders:     &seeders,
			Peers:       &peers,
			InfoHash:    "ABCDEF1234567890ABCDEF1234567890ABCDEF12",
		}
		if c.Kind == domain.IndexerKindNewznab {
			rel.Protocol = domain.ProtocolUsenet
			rel.GUID = fmt.Sprintf("guid-%d-nzb", c.ID)
			rel.InfoHash = ""
			rel.Seeders = nil
			rel.Peers = nil
		}
		return &stubIndexerClient{
			cfg:      c,
			releases: []domain.ReleaseInfo{rel},
		}, nil
	}

	dlFactory := func(c domain.DownloadClientConfig) (download.Client, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if existing, ok := h.dlClients[c.ID]; ok && c.ID > 0 {
			existing.cfg = c
			return existing, nil
		}
		dc := &stubDownloadClient{cfg: c}
		if c.ID > 0 {
			h.dlClients[c.ID] = dc
		}
		return dc, nil
	}

	notifyFactory := func(c domain.NotificationConfig) (notify.Notifier, error) {
		return &stubNotifier{cfg: c}, nil
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:                 st,
		Library:               libSvc,
		Metadata:              meta,
		Prober:                prober,
		Importer:              imp,
		EventBus:              bus,
		IndexerFactory:        idxFactory,
		DownloadClientFactory: dlFactory,
		NotifierFactory:       notifyFactory,
		AllowedDownloadDirs:   []string{downloadsDir},
		RootFolders:           []string{rootDir},
		ReadinessAge:          time.Nanosecond,
		SampleMinDuration:     0,
		Clock:                 nowFn,
	})
	if err != nil {
		t.Fatalf("scheduler.NewService: %v", err)
	}
	h.service = svc

	runner := scheduler.NewCommandRunner(st, bus, scheduler.WithCommandClock(nowFn))
	runner.RegisterServiceHandlers(svc)
	h.runner = runner

	sched := scheduler.NewScheduler(runner, scheduler.DefaultScheduleConfig(), scheduler.WithSchedulerClock(nowFn))

	srv, err := NewServer(ServerConfig{
		Config:                &cfg,
		Store:                 st,
		Library:               libSvc,
		Metadata:              meta,
		Importer:              imp,
		Service:               svc,
		CommandRunner:         runner,
		Scheduler:             sched,
		EventBus:              bus,
		Organizer:             builder,
		Prober:                prober,
		Redactor:              redactor,
		Logger:                logger,
		SSEKeepaliveInterval:  25 * time.Millisecond,
		Now:                   nowFn,
		IndexerFactory:        idxFactory,
		DownloadClientFactory: dlFactory,
		NotifierFactory:       notifyFactory,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h.srv = srv
	return h
}

func (h *apiTestHarness) doRaw(t *testing.T, method, target string, body any, auth bool) *httptest.ResponseRecorder {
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
				t.Fatalf("marshal request body for %s %s: %v", method, target, err)
			}
			bodyReader = bytes.NewReader(raw)
		}
	}
	req := httptest.NewRequest(method, target, bodyReader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("X-Api-Key", h.srv.cfg.APIKey)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

func (h *apiTestHarness) validateResponse(t *testing.T, method, target string, rec *httptest.ResponseRecorder, routePattern string) {
	t.Helper()
	pathOnly := target
	if idx := strings.IndexByte(pathOnly, '?'); idx >= 0 {
		pathOnly = pathOnly[:idx]
	}
	if h.spec != nil {
		err := h.spec.ValidateResponse(openapicheck.HTTPResponse{
			Method:      method,
			Path:        pathOnly,
			StatusCode:  rec.Code,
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

func (h *apiTestHarness) doAndValidate(t *testing.T, method, target string, body any, wantStatus int, routePattern string) *httptest.ResponseRecorder {
	t.Helper()
	rec := h.doRaw(t, method, target, body, true)
	if rec.Code != wantStatus {
		t.Fatalf("%s %s status = %d, want %d; body=%s", method, target, rec.Code, wantStatus, rec.Body.String())
	}
	h.validateResponse(t, method, target, rec, routePattern)
	return rec
}

func decodeBody[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal response body (%s): %v\nbody=%s", fmt.Sprintf("%T", out), err, rec.Body.String())
	}
	return out
}

func setFieldVal(fields []FieldResource, name string, val any) []FieldResource {
	out := make([]FieldResource, len(fields))
	copy(out, fields)
	for i := range out {
		if strings.EqualFold(out[i].Name, name) {
			out[i].Value = val
		}
	}
	return out
}

func TestAPIv3ContractAndBehavior(t *testing.T) {
	h := newAPITestHarness(t)
	defer func() {
		h.mu.Lock()
		count := h.validatedCount
		routes := len(h.validatedRoutes)
		h.mu.Unlock()
		t.Logf("Validated %d OpenAPI HTTP responses across %d routes", count, routes)
	}()

	// 1. Auth, Redaction, Discovery, Health, System, Tasks, Languages
	t.Run("AuthAndDiscovery", func(t *testing.T) {
		// Unauthenticated GET /ping & HEAD /ping
		for _, m := range []string{http.MethodGet, http.MethodHead} {
			rec := h.doRaw(t, m, "/ping", nil, false)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s /ping = %d, want 200", m, rec.Code)
			}
			h.validateResponse(t, m, "/ping", rec, m+" /ping")
		}

		// Missing and wrong API keys return 401
		recMissing := h.doRaw(t, http.MethodGet, "/api", nil, false)
		if recMissing.Code != http.StatusUnauthorized {
			t.Fatalf("GET /api without key = %d, want 401", recMissing.Code)
		}
		badReq := httptest.NewRequest(http.MethodGet, "/api", nil)
		badReq.Header.Set("X-Api-Key", "wrong-key")
		badRec := httptest.NewRecorder()
		h.srv.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusUnauthorized {
			t.Fatalf("GET /api wrong key = %d, want 401", badRec.Code)
		}

		// Header, query (?apikey=), and Bearer auth all succeed and redact query key in logs.
		recHeader := h.doAndValidate(t, http.MethodGet, "/api", nil, http.StatusOK, "GET /api")
		info := decodeBody[ApiInfoResource](t, recHeader)
		if info.Current != "v3" {
			t.Fatalf("api current = %q, want v3", info.Current)
		}

		qReq := httptest.NewRequest(http.MethodGet, "/api?apikey="+h.srv.cfg.APIKey, nil)
		qRec := httptest.NewRecorder()
		h.srv.ServeHTTP(qRec, qReq)
		if qRec.Code != http.StatusOK {
			t.Fatalf("GET /api?apikey=... = %d, want 200", qRec.Code)
		}
		h.validateResponse(t, http.MethodGet, "/api", qRec, "GET /api")

		bReq := httptest.NewRequest(http.MethodGet, "/api", nil)
		bReq.Header.Set("Authorization", "Bearer "+h.srv.cfg.APIKey)
		bRec := httptest.NewRecorder()
		h.srv.ServeHTTP(bRec, bReq)
		if bRec.Code != http.StatusOK {
			t.Fatalf("GET /api Bearer = %d, want 200", bRec.Code)
		}
		h.validateResponse(t, http.MethodGet, "/api", bRec, "GET /api")

		logs := h.logBuf.String()
		if strings.Contains(logs, h.srv.cfg.APIKey) {
			t.Fatalf("logs leaked API key: %s", logs)
		}
		if !strings.Contains(logs, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in logs for ?apikey= query, got: %s", logs)
		}

		// System status
		sysRec := h.doAndValidate(t, http.MethodGet, "/api/v3/system/status", nil, http.StatusOK, "GET /api/v3/system/status")
		sys := decodeBody[SystemResource](t, sysRec)
		if sys.AppName != "Radarr" || sys.InstanceName != "Telecine" {
			t.Fatalf("unexpected system status identity: %+v", sys)
		}
		majorStr := strings.Split(sys.Version, ".")[0]
		major, err := strconv.Atoi(majorStr)
		if err != nil || major < 5 {
			t.Fatalf("expected Radarr-compatible version >= 5.x, got %q", sys.Version)
		}

		// Health before root folder (warning)
		healthRec := h.doAndValidate(t, http.MethodGet, "/api/v3/health", nil, http.StatusOK, "GET /api/v3/health")
		checks := decodeBody[[]HealthResource](t, healthRec)
		if len(checks) == 0 || checks[0].Type != "warning" {
			t.Fatalf("expected root folder warning before configuring root folders, got %+v", checks)
		}

		// DiskSpace
		h.doAndValidate(t, http.MethodGet, "/api/v3/diskspace", nil, http.StatusOK, "GET /api/v3/diskspace")

		// System tasks
		tasksRec := h.doAndValidate(t, http.MethodGet, "/api/v3/system/task", nil, http.StatusOK, "GET /api/v3/system/task")
		tasks := decodeBody[[]TaskResource](t, tasksRec)
		if len(tasks) < 4 {
			t.Fatalf("expected scheduled tasks, got %d", len(tasks))
		}
		h.doAndValidate(t, http.MethodGet, "/api/v3/system/task/1", nil, http.StatusOK, "GET /api/v3/system/task/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/system/task/999", nil, http.StatusNotFound, "GET /api/v3/system/task/{id}")

		// Languages
		langsRec := h.doAndValidate(t, http.MethodGet, "/api/v3/language", nil, http.StatusOK, "GET /api/v3/language")
		langs := decodeBody[[]LanguageResource](t, langsRec)
		if len(langs) == 0 {
			t.Fatal("expected non-empty languages list")
		}
		h.doAndValidate(t, http.MethodGet, "/api/v3/language/1", nil, http.StatusOK, "GET /api/v3/language/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/language/999", nil, http.StatusNotFound, "GET /api/v3/language/{id}")

		// Parse (unmatched)
		parseRec := h.doAndValidate(t, http.MethodGet, "/api/v3/parse?title=Inception.2010.1080p.BluRay.x264-GROUP", nil, http.StatusOK, "GET /api/v3/parse")
		parsed := decodeBody[ParseResource](t, parseRec)
		if parsed.ParsedMovieInfo == nil || parsed.ParsedMovieInfo.Year != 2010 {
			t.Fatalf("unexpected parse result: %+v", parsed)
		}
	})

	// 2. SSE live events stream over httptest.Server
	t.Run("SSEEventsStream", func(t *testing.T) {
		ts := httptest.NewServer(h.srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v3/events", nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		req.Header.Set("X-Api-Key", h.srv.cfg.APIKey)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /api/v3/events: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
		}

		cmd := domain.NewCommand("MoviesSearch", `{"movieIds":[1]}`, "MoviesSearch:1", domain.CommandTriggerManual, 0, h.now)
		cmd.ID = 101
		h.bus.Publish(scheduler.Event{
			Type:     scheduler.EventCommand,
			Action:   scheduler.EventActionCreated,
			Resource: cmd,
		})

		reader := bufio.NewReader(resp.Body)
		var sawEvent, sawJSON bool
		for !sawEvent || !sawJSON {
			line, rerr := reader.ReadString('\n')
			if rerr != nil {
				t.Fatalf("SSE read failed: %v", rerr)
			}
			if line == "event: command\n" {
				sawEvent = true
			}
			if strings.HasPrefix(line, "data: ") {
				raw := strings.TrimPrefix(line, "data: ")
				var payload sseEventPayload
				if jerr := json.Unmarshal([]byte(raw), &payload); jerr == nil && payload.Type == scheduler.EventCommand {
					sawJSON = true
				}
			}
		}
	})

	// 3. Profiles, CustomFormats (all 10 spec types + OriginalLanguage -2), QualityDefinitions, Config
	var cfIDs []int64
	var qpID int64
	t.Run("ProfilesCustomFormatsQualityDefsConfig", func(t *testing.T) {
		// Custom format schema
		h.doAndValidate(t, http.MethodGet, "/api/v3/customformat/schema", nil, http.StatusOK, "GET /api/v3/customformat/schema")

		// Create CustomFormat #1 with all 10 spec types (including Language = OriginalLanguage -2)
		cfReq := CustomFormatResource{
			Name:                            "All-Ten-Specs",
			IncludeCustomFormatWhenRenaming: true,
			Specifications: []CustomFormatSpecificationSchema{
				{
					Name:           "ReleaseTitle",
					Implementation: string(domain.CustomFormatSpecReleaseTitle),
					Fields:         []FieldResource{{Name: "value", Value: "x264|x265"}},
				},
				{
					Name:           "Edition",
					Implementation: string(domain.CustomFormatSpecEdition),
					Fields:         []FieldResource{{Name: "value", Value: "Extended"}},
				},
				{
					Name:           "OriginalLang",
					Implementation: string(domain.CustomFormatSpecLanguage),
					Fields:         []FieldResource{{Name: "value", Value: domain.LanguageOriginal.ID}, {Name: "exceptLanguage", Value: false}},
				},
				{
					Name:           "Flag",
					Implementation: string(domain.CustomFormatSpecIndexerFlag),
					Fields:         []FieldResource{{Name: "value", Value: int(domain.IndexerFlagGFreeleech)}},
				},
				{
					Name:           "Source",
					Implementation: string(domain.CustomFormatSpecSource),
					Fields:         []FieldResource{{Name: "value", Value: 5}},
				},
				{
					Name:           "Resolution",
					Implementation: string(domain.CustomFormatSpecResolution),
					Fields:         []FieldResource{{Name: "value", Value: 1080}},
				},
				{
					Name:           "Modifier",
					Implementation: string(domain.CustomFormatSpecQualityModifier),
					Fields:         []FieldResource{{Name: "value", Value: 5}},
				},
				{
					Name:           "Size",
					Implementation: string(domain.CustomFormatSpecSize),
					Fields:         []FieldResource{{Name: "min", Value: 1.0}, {Name: "max", Value: 50.0}},
				},
				{
					Name:           "ReleaseGroup",
					Implementation: string(domain.CustomFormatSpecReleaseGroup),
					Fields:         []FieldResource{{Name: "value", Value: "^GROUP$"}},
				},
				{
					Name:           "Year",
					Implementation: string(domain.CustomFormatSpecYear),
					Fields:         []FieldResource{{Name: "min", Value: 2000}, {Name: "max", Value: 2030}},
				},
			},
		}
		cf1Rec := h.doAndValidate(t, http.MethodPost, "/api/v3/customformat", cfReq, http.StatusCreated, "POST /api/v3/customformat")
		cf1 := decodeBody[CustomFormatResource](t, cf1Rec)
		if len(cf1.Specifications) != 10 {
			t.Fatalf("expected 10 specs saved, got %d", len(cf1.Specifications))
		}

		// Create CustomFormat #2 (simple x264 match for parse/scoring)
		cf2Req := CustomFormatResource{
			Name:                            "x264-Match",
			IncludeCustomFormatWhenRenaming: true,
			Specifications: []CustomFormatSpecificationSchema{
				{
					Name:           "x264",
					Implementation: string(domain.CustomFormatSpecReleaseTitle),
					Fields:         []FieldResource{{Name: "value", Value: "x264"}},
				},
			},
		}
		cf2Rec := h.doAndValidate(t, http.MethodPost, "/api/v3/customformat", cf2Req, http.StatusCreated, "POST /api/v3/customformat")
		cf2 := decodeBody[CustomFormatResource](t, cf2Rec)

		// Create CustomFormat #3 for bulk delete
		cf3Req := CustomFormatResource{
			Name: "Temp-CF",
			Specifications: []CustomFormatSpecificationSchema{
				{Name: "HEVC", Implementation: string(domain.CustomFormatSpecReleaseTitle), Fields: []FieldResource{{Name: "value", Value: "HEVC"}}},
			},
		}
		cf3Rec := h.doAndValidate(t, http.MethodPost, "/api/v3/customformat", cf3Req, http.StatusCreated, "POST /api/v3/customformat")
		cf3 := decodeBody[CustomFormatResource](t, cf3Rec)

		h.doAndValidate(t, http.MethodGet, "/api/v3/customformat", nil, http.StatusOK, "GET /api/v3/customformat")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/customformat/%d", cf1.ID), nil, http.StatusOK, "GET /api/v3/customformat/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/customformat/999", nil, http.StatusNotFound, "GET /api/v3/customformat/{id}")

		cf1.Name = "All-Ten-Specs-Updated"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/customformat/%d", cf1.ID), cf1, http.StatusAccepted, "PUT /api/v3/customformat/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/customformat/999", CustomFormatResource{ID: 999, Name: "missing", Specifications: cf2Req.Specifications}, http.StatusNotFound, "PUT /api/v3/customformat/{id}")

		incRename := false
		h.doAndValidate(t, http.MethodPut, "/api/v3/customformat/bulk", customFormatBulkRequest{
			IDs:                             []int64{cf1.ID, cf3.ID},
			IncludeCustomFormatWhenRenaming: &incRename,
		}, http.StatusOK, "PUT /api/v3/customformat/bulk")
		h.doAndValidate(t, http.MethodPut, "/api/v3/customformat/bulk", customFormatBulkRequest{}, http.StatusBadRequest, "PUT /api/v3/customformat/bulk")

		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/customformat/%d", cf1.ID), nil, http.StatusOK, "DELETE /api/v3/customformat/{id}")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/customformat/bulk", customFormatBulkRequest{IDs: []int64{cf3.ID}}, http.StatusOK, "DELETE /api/v3/customformat/bulk")
		cfIDs = []int64{cf2.ID}

		// Quality Profile schema -> Create -> Get -> Put -> Delete
		qpSchemaRec := h.doAndValidate(t, http.MethodGet, "/api/v3/qualityprofile/schema", nil, http.StatusOK, "GET /api/v3/qualityprofile/schema")
		qpSchema := decodeBody[QualityProfileResource](t, qpSchemaRec)
		for i := range qpSchema.Items {
			if qpSchema.Items[i].Quality != nil && qpSchema.Items[i].Quality.ID == domain.QualityBluray1080p.ID {
				qpSchema.Items[i].Allowed = true
			}
			if qpSchema.Items[i].Quality != nil && qpSchema.Items[i].Quality.ID == domain.QualityBluray2160p.ID {
				qpSchema.Items[i].Allowed = true
			}
		}
		qpSchema.Name = "HD-UHD"
		qpSchema.UpgradeAllowed = true
		qpSchema.Cutoff = domain.QualityBluray2160p.ID
		qpSchema.Language = languageToDTO(domain.LanguageEnglish)
		for i := range qpSchema.FormatItems {
			if qpSchema.FormatItems[i].Format == cf2.ID {
				qpSchema.FormatItems[i].Score = 100
			}
		}

		qpRec := h.doAndValidate(t, http.MethodPost, "/api/v3/qualityprofile", qpSchema, http.StatusCreated, "POST /api/v3/qualityprofile")
		qp := decodeBody[QualityProfileResource](t, qpRec)
		qpID = qp.ID

		// Temporary second profile to test DELETE
		qpSchema.Name = "Temp-Profile"
		qpTempRec := h.doAndValidate(t, http.MethodPost, "/api/v3/qualityprofile", qpSchema, http.StatusCreated, "POST /api/v3/qualityprofile")
		qpTemp := decodeBody[QualityProfileResource](t, qpTempRec)

		h.doAndValidate(t, http.MethodGet, "/api/v3/qualityprofile", nil, http.StatusOK, "GET /api/v3/qualityprofile")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/qualityprofile/%d", qpID), nil, http.StatusOK, "GET /api/v3/qualityprofile/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/qualityprofile/999", nil, http.StatusNotFound, "GET /api/v3/qualityprofile/{id}")

		qp.Name = "HD-UHD-Updated"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/qualityprofile/%d", qpID), qp, http.StatusAccepted, "PUT /api/v3/qualityprofile/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/qualityprofile/999", qpSchema, http.StatusNotFound, "PUT /api/v3/qualityprofile/{id}")
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/qualityprofile/%d", qpTemp.ID), nil, http.StatusOK, "DELETE /api/v3/qualityprofile/{id}")

		// Quality Definitions
		qdListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/qualitydefinition", nil, http.StatusOK, "GET /api/v3/qualitydefinition")
		qds := decodeBody[[]QualityDefinitionResource](t, qdListRec)
		if len(qds) == 0 {
			t.Fatal("expected seeded quality definitions")
		}
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/qualitydefinition/%d", qds[0].ID), nil, http.StatusOK, "GET /api/v3/qualitydefinition/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/qualitydefinition/99999", nil, http.StatusNotFound, "GET /api/v3/qualitydefinition/{id}")

		qdUpdate := qds[0]
		minSz := 1.0
		prefSz := 50.0
		maxSz := 100.0
		qdUpdate.MinSize = &minSz
		qdUpdate.PreferredSize = &prefSz
		qdUpdate.MaxSize = &maxSz
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/qualitydefinition/%d", qdUpdate.ID), qdUpdate, http.StatusAccepted, "PUT /api/v3/qualitydefinition/{id}")
		qdMissing := qdUpdate
		qdMissing.ID = 99999
		h.doAndValidate(t, http.MethodPut, "/api/v3/qualitydefinition/99999", qdMissing, http.StatusNotFound, "PUT /api/v3/qualitydefinition/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/qualitydefinition/update", []QualityDefinitionResource{qdUpdate}, http.StatusOK, "PUT /api/v3/qualitydefinition/update")
		h.doAndValidate(t, http.MethodGet, "/api/v3/qualitydefinition/limits", nil, http.StatusOK, "GET /api/v3/qualitydefinition/limits")

		// Config: Naming, MediaManagement, Host
		namingRec := h.doAndValidate(t, http.MethodGet, "/api/v3/config/naming", nil, http.StatusOK, "GET /api/v3/config/naming")
		namingCfg := decodeBody[NamingConfigResource](t, namingRec)
		h.doAndValidate(t, http.MethodGet, "/api/v3/config/naming/1", nil, http.StatusOK, "GET /api/v3/config/naming/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/config/naming/999", nil, http.StatusNotFound, "GET /api/v3/config/naming/{id}")
		namingCfg.RenameMovies = true
		h.doAndValidate(t, http.MethodPut, "/api/v3/config/naming/1", namingCfg, http.StatusAccepted, "PUT /api/v3/config/naming/{id}")
		// Un-ID'd PUT /api/v3/config/naming is not in Radarr OpenAPI spec, verify status and body directly.
		namingNoIDRec := h.doRaw(t, http.MethodPut, "/api/v3/config/naming", namingCfg, true)
		if namingNoIDRec.Code != http.StatusAccepted {
			t.Fatalf("PUT /api/v3/config/naming = %d, want 202", namingNoIDRec.Code)
		}
		h.doAndValidate(t, http.MethodGet, "/api/v3/config/naming/examples?renameMovies=true", nil, http.StatusOK, "GET /api/v3/config/naming/examples")

		mmRec := h.doAndValidate(t, http.MethodGet, "/api/v3/config/mediamanagement", nil, http.StatusOK, "GET /api/v3/config/mediamanagement")
		mmCfg := decodeBody[MediaManagementConfigResource](t, mmRec)
		h.doAndValidate(t, http.MethodGet, "/api/v3/config/mediamanagement/1", nil, http.StatusOK, "GET /api/v3/config/mediamanagement/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/config/mediamanagement/999", nil, http.StatusNotFound, "GET /api/v3/config/mediamanagement/{id}")
		mmCfg.RecycleBin = filepath.Join(h.tempDir, "recycle")
		h.doAndValidate(t, http.MethodPut, "/api/v3/config/mediamanagement/1", mmCfg, http.StatusAccepted, "PUT /api/v3/config/mediamanagement/{id}")
		mmNoIDRec := h.doRaw(t, http.MethodPut, "/api/v3/config/mediamanagement", mmCfg, true)
		if mmNoIDRec.Code != http.StatusAccepted {
			t.Fatalf("PUT /api/v3/config/mediamanagement = %d, want 202", mmNoIDRec.Code)
		}

		hostRec := h.doAndValidate(t, http.MethodGet, "/api/v3/config/host", nil, http.StatusOK, "GET /api/v3/config/host")
		hostCfg := decodeBody[HostConfigResource](t, hostRec)
		h.doAndValidate(t, http.MethodGet, "/api/v3/config/host/1", nil, http.StatusOK, "GET /api/v3/config/host/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/config/host/999", nil, http.StatusNotFound, "GET /api/v3/config/host/{id}")
		hostCfg.LogLevel = "debug"
		h.doAndValidate(t, http.MethodPut, "/api/v3/config/host/1", hostCfg, http.StatusAccepted, "PUT /api/v3/config/host/{id}")
		hostNoIDRec := h.doRaw(t, http.MethodPut, "/api/v3/config/host", hostCfg, true)
		if hostNoIDRec.Code != http.StatusAccepted {
			t.Fatalf("PUT /api/v3/config/host = %d, want 202", hostNoIDRec.Code)
		}
	})
	_ = cfIDs

	// 4. RootFolders, Tags, Movie Lookup, Movies, ManualImport, MovieFiles, Exclusions, Parse (matched), Wanted
	var mainMovie MovieResource
	var tempTagID int64
	t.Run("MoviesFilesRootFoldersTagsExclusions", func(t *testing.T) {
		// Create unmapped folder inside rootDir to verify UnmappedFolders detection.
		unmappedDir := filepath.Join(h.rootDir, "Unmapped Movie (2022)")
		if err := os.MkdirAll(unmappedDir, 0o750); err != nil {
			t.Fatalf("mkdir unmappedDir: %v", err)
		}
		rfRec := h.doAndValidate(t, http.MethodPost, "/api/v3/rootfolder", RootFolderResource{Path: h.rootDir}, http.StatusCreated, "POST /api/v3/rootfolder")
		rf := decodeBody[RootFolderResource](t, rfRec)
		if len(rf.UnmappedFolders) != 1 || rf.UnmappedFolders[0].Name != "Unmapped Movie (2022)" {
			t.Fatalf("expected unmapped folder detection, got %+v", rf.UnmappedFolders)
		}

		// Secondary root folder to test DELETE /api/v3/rootfolder/{id}
		tempRoot := filepath.Join(h.tempDir, "temp-root")
		if err := os.MkdirAll(tempRoot, 0o750); err != nil {
			t.Fatalf("mkdir tempRoot: %v", err)
		}
		rfTempRec := h.doAndValidate(t, http.MethodPost, "/api/v3/rootfolder", RootFolderResource{Path: tempRoot}, http.StatusCreated, "POST /api/v3/rootfolder")
		rfTemp := decodeBody[RootFolderResource](t, rfTempRec)

		// Health after valid root folders are configured should report zero issues.
		healthyRec := h.doAndValidate(t, http.MethodGet, "/api/v3/health", nil, http.StatusOK, "GET /api/v3/health")
		healthyChecks := decodeBody[[]HealthResource](t, healthyRec)
		if len(healthyChecks) != 0 {
			t.Fatalf("expected 0 health issues with valid root folders, got %+v", healthyChecks)
		}

		h.doAndValidate(t, http.MethodGet, "/api/v3/rootfolder", nil, http.StatusOK, "GET /api/v3/rootfolder")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/rootfolder/%d", rf.ID), nil, http.StatusOK, "GET /api/v3/rootfolder/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/rootfolder/999", nil, http.StatusNotFound, "GET /api/v3/rootfolder/{id}")
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/rootfolder/%d", rfTemp.ID), nil, http.StatusOK, "DELETE /api/v3/rootfolder/{id}")

		// Tags
		tagRec := h.doAndValidate(t, http.MethodPost, "/api/v3/tag", TagResource{Label: "4k"}, http.StatusCreated, "POST /api/v3/tag")
		tag := decodeBody[TagResource](t, tagRec)
		tag2Rec := h.doAndValidate(t, http.MethodPost, "/api/v3/tag", TagResource{Label: "delete-me"}, http.StatusCreated, "POST /api/v3/tag")
		tag2 := decodeBody[TagResource](t, tag2Rec)
		tempTagID = tag2.ID

		h.doAndValidate(t, http.MethodGet, "/api/v3/tag", nil, http.StatusOK, "GET /api/v3/tag")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/tag/%d", tag.ID), nil, http.StatusOK, "GET /api/v3/tag/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/tag/999", nil, http.StatusNotFound, "GET /api/v3/tag/{id}")
		tag.Label = "uhd"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/tag/%d", tag.ID), tag, http.StatusAccepted, "PUT /api/v3/tag/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/tag/999", TagResource{ID: 999, Label: "nope"}, http.StatusNotFound, "PUT /api/v3/tag/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/tag/detail", nil, http.StatusOK, "GET /api/v3/tag/detail")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/tag/detail/%d", tag.ID), nil, http.StatusOK, "GET /api/v3/tag/detail/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/tag/detail/999", nil, http.StatusNotFound, "GET /api/v3/tag/detail/{id}")
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/tag/%d", tempTagID), nil, http.StatusOK, "DELETE /api/v3/tag/{id}")

		// Movie lookup
		lookupRec := h.doAndValidate(t, http.MethodGet, "/api/v3/movie/lookup?term=Inception", nil, http.StatusOK, "GET /api/v3/movie/lookup")
		lookups := decodeBody[[]MovieResource](t, lookupRec)
		if len(lookups) == 0 || lookups[0].TMDBID != 27205 {
			t.Fatalf("unexpected lookup results: %+v", lookups)
		}
		h.doAndValidate(t, http.MethodGet, "/api/v3/movie/lookup/tmdb?tmdbId=27205", nil, http.StatusOK, "GET /api/v3/movie/lookup/tmdb")
		h.doAndValidate(t, http.MethodGet, "/api/v3/movie/lookup/imdb?imdbId=tt1375666", nil, http.StatusOK, "GET /api/v3/movie/lookup/imdb")

		// Add main movie (Inception)
		m1Rec := h.doAndValidate(t, http.MethodPost, "/api/v3/movie", MovieResource{
			TMDBID:              27205,
			QualityProfileID:    qpID,
			RootFolderPath:      h.rootDir,
			MinimumAvailability: "released",
			Monitored:           true,
			Tags:                []int64{tag.ID},
		}, http.StatusCreated, "POST /api/v3/movie")
		mainMovie = decodeBody[MovieResource](t, m1Rec)

		// Add second movie (Interstellar) for wanted/missing & editor tests
		m2Rec := h.doAndValidate(t, http.MethodPost, "/api/v3/movie", MovieResource{
			TMDBID:              157336,
			QualityProfileID:    qpID,
			RootFolderPath:      h.rootDir,
			MinimumAvailability: "released",
			Monitored:           true,
		}, http.StatusCreated, "POST /api/v3/movie")
		m2 := decodeBody[MovieResource](t, m2Rec)

		// Add third movie (The Dark Knight) for editor DELETE + addImportExclusion
		m3Rec := h.doAndValidate(t, http.MethodPost, "/api/v3/movie", MovieResource{
			TMDBID:              155,
			QualityProfileID:    qpID,
			RootFolderPath:      h.rootDir,
			MinimumAvailability: "released",
			Monitored:           true,
		}, http.StatusCreated, "POST /api/v3/movie")
		m3 := decodeBody[MovieResource](t, m3Rec)

		h.doAndValidate(t, http.MethodGet, "/api/v3/movie", nil, http.StatusOK, "GET /api/v3/movie")
		byTMDBRec := h.doAndValidate(t, http.MethodGet, "/api/v3/movie?tmdbId=27205", nil, http.StatusOK, "GET /api/v3/movie")
		byTMDB := decodeBody[[]MovieResource](t, byTMDBRec)
		if len(byTMDB) != 1 || byTMDB[0].ID != mainMovie.ID {
			t.Fatalf("unexpected GET /api/v3/movie?tmdbId=27205: %+v", byTMDB)
		}
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/movie/%d", mainMovie.ID), nil, http.StatusOK, "GET /api/v3/movie/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/movie/999", nil, http.StatusNotFound, "GET /api/v3/movie/{id}")

		// PUT /api/v3/movie/{id} (202)
		mainMovie.Monitored = true
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d", mainMovie.ID), mainMovie, http.StatusAccepted, "PUT /api/v3/movie/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/movie/999", MovieResource{ID: 999, TMDBID: 27205, QualityProfileID: qpID}, http.StatusNotFound, "PUT /api/v3/movie/{id}")

		// PUT /api/v3/movie/editor & DELETE /api/v3/movie/editor
		mon := true
		h.doAndValidate(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
			MovieIDs:  []int64{mainMovie.ID, m2.ID},
			Monitored: &mon,
		}, http.StatusOK, "PUT /api/v3/movie/editor")
		h.doAndValidate(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{}, http.StatusBadRequest, "PUT /api/v3/movie/editor")

		delFalse := false
		h.doAndValidate(t, http.MethodDelete, "/api/v3/movie/editor", MovieEditorResource{
			MovieIDs:           []int64{m3.ID},
			DeleteFiles:        &delFalse,
			AddImportExclusion: &delFalse,
		}, http.StatusOK, "DELETE /api/v3/movie/editor")

		// ManualImport GET & POST: import a real temp video file into mainMovie (Inception Bluray-1080p -> cutoff not met since profile cutoff is Bluray-2160p!)
		srcDir := filepath.Join(h.downloadsDir, "Inception.2010.1080p.BluRay.x264-GROUP")
		if err := os.MkdirAll(srcDir, 0o750); err != nil {
			t.Fatalf("mkdir srcDir: %v", err)
		}
		srcFile := filepath.Join(srcDir, "Inception.2010.1080p.BluRay.x264-GROUP.mkv")
		if err := os.WriteFile(srcFile, make([]byte, 4096), 0o640); err != nil {
			t.Fatalf("write srcFile: %v", err)
		}
		past := h.now.Add(-5 * time.Minute)
		_ = os.Chtimes(srcFile, past, past)

		miGetRec := h.doAndValidate(t, http.MethodGet, "/api/v3/manualimport?folder="+srcDir, nil, http.StatusOK, "GET /api/v3/manualimport")
		miItems := decodeBody[[]ManualImportResource](t, miGetRec)
		if len(miItems) != 1 {
			t.Fatalf("expected 1 manualimport candidate, got %d", len(miItems))
		}
		miPostRec := h.doAndValidate(t, http.MethodPost, "/api/v3/manualimport", []ManualImportReprocessResource{{
			ID:      miItems[0].ID,
			Path:    srcFile,
			MovieID: mainMovie.ID,
			Quality: miItems[0].Quality,
		}}, http.StatusOK, "POST /api/v3/manualimport")
		miRes := decodeBody[[]ManualImportReprocessResource](t, miPostRec)
		if len(miRes) != 1 || len(miRes[0].Rejections) != 0 {
			t.Fatalf("expected clean manual import, got %+v", miRes)
		}
		h.doAndValidate(t, http.MethodPost, "/api/v3/manualimport", []ManualImportReprocessResource{}, http.StatusBadRequest, "POST /api/v3/manualimport")

		// Parse matched against library movie + custom format score
		parseMatchedRec := h.doAndValidate(t, http.MethodGet, "/api/v3/parse?title=Inception.2010.1080p.BluRay.x264-GROUP", nil, http.StatusOK, "GET /api/v3/parse")
		parseMatched := decodeBody[ParseResource](t, parseMatchedRec)
		if parseMatched.Movie == nil || parseMatched.Movie.ID != mainMovie.ID || len(parseMatched.CustomFormats) == 0 || parseMatched.CustomFormatScore != 100 {
			t.Fatalf("expected matched movie, custom format, and score=100 in /parse, got %+v", parseMatched)
		}

		// Wanted missing (m2) and cutoff unmet (mainMovie has 1080p, cutoff is 2160p)
		missingRec := h.doAndValidate(t, http.MethodGet, "/api/v3/wanted/missing?monitored=true", nil, http.StatusOK, "GET /api/v3/wanted/missing")
		missingPage := decodeBody[PagingResource[MovieResource]](t, missingRec)
		if missingPage.TotalRecords == 0 {
			t.Fatal("expected Interstellar in wanted/missing")
		}
		cutoffRec := h.doAndValidate(t, http.MethodGet, "/api/v3/wanted/cutoff?monitored=true", nil, http.StatusOK, "GET /api/v3/wanted/cutoff")
		cutoffPage := decodeBody[PagingResource[MovieResource]](t, cutoffRec)
		if cutoffPage.TotalRecords == 0 {
			t.Fatal("expected Inception in wanted/cutoff")
		}

		// MovieFile routes
		mfByMovieRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/moviefile?movieId=%d", mainMovie.ID), nil, http.StatusOK, "GET /api/v3/moviefile")
		mfs := decodeBody[[]MovieFileResource](t, mfByMovieRec)
		if len(mfs) != 1 {
			t.Fatalf("expected 1 moviefile for mainMovie, got %d", len(mfs))
		}
		mf := mfs[0]
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/moviefile?movieFileIds=%d", mf.ID), nil, http.StatusOK, "GET /api/v3/moviefile")
		h.doAndValidate(t, http.MethodGet, "/api/v3/moviefile", nil, http.StatusBadRequest, "GET /api/v3/moviefile")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/moviefile/%d", mf.ID), nil, http.StatusOK, "GET /api/v3/moviefile/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/moviefile/999", nil, http.StatusNotFound, "GET /api/v3/moviefile/{id}")

		mf.Edition = "IMAX"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/moviefile/%d", mf.ID), mf, http.StatusAccepted, "PUT /api/v3/moviefile/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/moviefile/999", MovieFileResource{ID: 999}, http.StatusNotFound, "PUT /api/v3/moviefile/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/moviefile/bulk", []MovieFileResource{mf}, http.StatusOK, "PUT /api/v3/moviefile/bulk")
		ed := "Director's Cut"
		h.doAndValidate(t, http.MethodPut, "/api/v3/moviefile/editor", movieFileListRequest{
			MovieFileIDs: []int64{mf.ID},
			Edition:      &ed,
		}, http.StatusOK, "PUT /api/v3/moviefile/editor")

		// Import a second movie file on m2 so we can test DELETE /moviefile/{id}, DELETE /moviefile/bulk, and DELETE /movie/{id}?deleteFiles=true&addImportExclusion=true
		src2Dir := filepath.Join(h.downloadsDir, "Interstellar.2014.1080p.BluRay.x264-GROUP")
		if err := os.MkdirAll(src2Dir, 0o750); err != nil {
			t.Fatalf("mkdir src2Dir: %v", err)
		}
		src2File := filepath.Join(src2Dir, "Interstellar.2014.1080p.BluRay.x264-GROUP.mkv")
		// Distinct bytes, so a recycled copy can be told from any other file.
		payload2 := bytes.Repeat([]byte{'2'}, 4096)
		if err := os.WriteFile(src2File, payload2, 0o640); err != nil {
			t.Fatalf("write src2File: %v", err)
		}
		_ = os.Chtimes(src2File, past, past)
		h.doAndValidate(t, http.MethodPost, "/api/v3/manualimport", []ManualImportReprocessResource{{
			ID:      1,
			Path:    src2File,
			MovieID: m2.ID,
		}}, http.StatusOK, "POST /api/v3/manualimport")
		m2FilesRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/moviefile?movieId=%d", m2.ID), nil, http.StatusOK, "GET /api/v3/moviefile")
		m2Files := decodeBody[[]MovieFileResource](t, m2FilesRec)
		if len(m2Files) != 1 {
			t.Fatalf("expected 1 moviefile on m2, got %d", len(m2Files))
		}

		// Delete m2's file via DELETE /api/v3/moviefile/{id}, then 404 on same id, plus bulk delete validation and delete of m2 via DELETE /movie/{id}?deleteFiles=true&addImportExclusion=true
		recycledCopies := func(name string, payload []byte) []string {
			t.Helper()
			var found []string
			_ = filepath.WalkDir(filepath.Join(h.tempDir, "recycle"), func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && d.Name() == name {
					if got, rerr := os.ReadFile(p); rerr == nil && bytes.Equal(got, payload) {
						found = append(found, p)
					}
				}
				return nil
			})
			return found
		}
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", m2Files[0].ID), nil, http.StatusOK, "DELETE /api/v3/moviefile/{id}")
		if _, statErr := os.Stat(m2Files[0].Path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("single-file DELETE left %q in the library: %v", m2Files[0].Path, statErr)
		}
		if got := recycledCopies(filepath.Base(m2Files[0].Path), payload2); len(got) != 1 {
			t.Fatalf("single-file DELETE recycled %v; want the file in the recycle bin", got)
		}
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", m2Files[0].ID), nil, http.StatusNotFound, "DELETE /api/v3/moviefile/{id}")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: []int64{99999}}, http.StatusOK, "DELETE /api/v3/moviefile/bulk")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{}, http.StatusBadRequest, "DELETE /api/v3/moviefile/bulk")

		// A bulk DELETE with an existing and a missing id deletes the existing one.
		src3File := filepath.Join(src2Dir, "Interstellar.2014.2160p.BluRay.x265-GROUP.mkv")
		payload3 := bytes.Repeat([]byte{'3'}, 4096)
		if err := os.WriteFile(src3File, payload3, 0o640); err != nil {
			t.Fatalf("write src3File: %v", err)
		}
		_ = os.Chtimes(src3File, past, past)
		h.doAndValidate(t, http.MethodPost, "/api/v3/manualimport", []ManualImportReprocessResource{{
			ID:      1,
			Path:    src3File,
			MovieID: m2.ID,
		}}, http.StatusOK, "POST /api/v3/manualimport")
		m2Files = decodeBody[[]MovieFileResource](t, h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/moviefile?movieId=%d", m2.ID), nil, http.StatusOK, "GET /api/v3/moviefile"))
		if len(m2Files) != 1 {
			t.Fatalf("expected 1 moviefile on m2 after the second import, got %d", len(m2Files))
		}
		h.doAndValidate(t, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: []int64{m2Files[0].ID, 99999}}, http.StatusOK, "DELETE /api/v3/moviefile/bulk")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/moviefile/%d", m2Files[0].ID), nil, http.StatusNotFound, "GET /api/v3/moviefile/{id}")
		if _, statErr := os.Stat(m2Files[0].Path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("bulk DELETE left %q in the library: %v", m2Files[0].Path, statErr)
		}
		if got := recycledCopies(filepath.Base(m2Files[0].Path), payload3); len(got) != 1 {
			t.Fatalf("bulk DELETE recycled %v; want the file in the recycle bin", got)
		}
		// m2 has no file left; give the movie delete below one again.
		_ = os.WriteFile(src3File, make([]byte, 4096), 0o640)
		_ = os.Chtimes(src3File, past, past)
		h.doAndValidate(t, http.MethodPost, "/api/v3/manualimport", []ManualImportReprocessResource{{
			ID:      1,
			Path:    src3File,
			MovieID: m2.ID,
		}}, http.StatusOK, "POST /api/v3/manualimport")
		m2Files = decodeBody[[]MovieFileResource](t, h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/moviefile?movieId=%d", m2.ID), nil, http.StatusOK, "GET /api/v3/moviefile"))
		if len(m2Files) != 1 {
			t.Fatalf("expected 1 moviefile on m2 before deleting it, got %d", len(m2Files))
		}

		// Delete m2 with deleteFiles=true&addImportExclusion=true and verify both file deletion and exclusion creation.
		m2FilePath := m2Files[0].Path
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/movie/%d?deleteFiles=true&addImportExclusion=true", m2.ID), nil, http.StatusOK, "DELETE /api/v3/movie/{id}")
		if _, statErr := os.Stat(m2FilePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected deleted movie file %q to be removed from disk, statErr=%v", m2FilePath, statErr)
		}
		exclAfterDeleteRec := h.doAndValidate(t, http.MethodGet, "/api/v3/exclusions", nil, http.StatusOK, "GET /api/v3/exclusions")
		exclAfterDelete := decodeBody[[]ImportListExclusionResource](t, exclAfterDeleteRec)
		foundM2Excl := false
		for _, ex := range exclAfterDelete {
			if ex.TMDBID == m2.TMDBID {
				foundM2Excl = true
				h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/exclusions/%d", ex.ID), nil, http.StatusOK, "DELETE /api/v3/exclusions/{id}")
			}
		}
		if !foundM2Excl {
			t.Fatalf("expected addImportExclusion=true to add exclusion for TMDBID %d", m2.TMDBID)
		}

		// Exclusions CRUD + paged + bulk
		exclRec := h.doAndValidate(t, http.MethodPost, "/api/v3/exclusions", ImportListExclusionResource{
			TMDBID:     603,
			MovieTitle: "The Matrix",
			MovieYear:  1999,
		}, http.StatusCreated, "POST /api/v3/exclusions")
		excl := decodeBody[ImportListExclusionResource](t, exclRec)

		h.doAndValidate(t, http.MethodGet, "/api/v3/exclusions", nil, http.StatusOK, "GET /api/v3/exclusions")
		h.doAndValidate(t, http.MethodGet, "/api/v3/exclusions/paged?page=1&pageSize=10", nil, http.StatusOK, "GET /api/v3/exclusions/paged")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/exclusions/%d", excl.ID), nil, http.StatusOK, "GET /api/v3/exclusions/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/exclusions/999", nil, http.StatusNotFound, "GET /api/v3/exclusions/{id}")

		excl.MovieTitle = "The Matrix Updated"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/exclusions/%d", excl.ID), excl, http.StatusAccepted, "PUT /api/v3/exclusions/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/exclusions/999", ImportListExclusionResource{ID: 999, TMDBID: 604, MovieTitle: "X", MovieYear: 2000}, http.StatusNotFound, "PUT /api/v3/exclusions/{id}")

		bulkExclRec := h.doAndValidate(t, http.MethodPost, "/api/v3/exclusions/bulk", []ImportListExclusionResource{
			{TMDBID: 604, MovieTitle: "The Matrix Reloaded", MovieYear: 2003},
			{TMDBID: 605, MovieTitle: "The Matrix Revolutions", MovieYear: 2003},
		}, http.StatusOK, "POST /api/v3/exclusions/bulk")
		bulkExcls := decodeBody[[]ImportListExclusionResource](t, bulkExclRec)

		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/exclusions/%d", excl.ID), nil, http.StatusOK, "DELETE /api/v3/exclusions/{id}")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/exclusions/bulk", BulkDeleteRequest{IDs: []int64{bulkExcls[0].ID, bulkExcls[1].ID}}, http.StatusOK, "DELETE /api/v3/exclusions/bulk")
	})

	// 5. Indexers, DownloadClients, RemotePathMappings, Releases, Queue, History, Blocklist, Notifications
	t.Run("IndexersDownloadsQueueHistoryBlocklistNotifications", func(t *testing.T) {
		ctx := context.Background()

		// Download Clients: all 6 implementations + secret masking & DB preservation
		dlSchemasRec := h.doAndValidate(t, http.MethodGet, "/api/v3/downloadclient/schema", nil, http.StatusOK, "GET /api/v3/downloadclient/schema")
		dlSchemas := decodeBody[[]DownloadClientResource](t, dlSchemasRec)
		if len(dlSchemas) != 6 {
			t.Fatalf("expected 6 download client schemas, got %d", len(dlSchemas))
		}

		dlPayloads := []struct {
			name        string
			impl        string
			secretField string
			secretVal   string
			mutate      func([]FieldResource) []FieldResource
		}{
			{"qBit-Test", "QBittorrent", "password", "qbit-secret-pass", func(f []FieldResource) []FieldResource {
				return setFieldVal(f, "password", "qbit-secret-pass")
			}},
			{"Trans-Test", "Transmission", "password", "trans-secret-pass", func(f []FieldResource) []FieldResource {
				return setFieldVal(f, "password", "trans-secret-pass")
			}},
			{"SAB-Test", "Sabnzbd", "apiKey", "sab-secret-key", func(f []FieldResource) []FieldResource {
				return setFieldVal(f, "apiKey", "sab-secret-key")
			}},
			{"NZBGet-Test", "Nzbget", "password", "nzb-secret-pass", func(f []FieldResource) []FieldResource {
				return setFieldVal(f, "password", "nzb-secret-pass")
			}},
			{"TorrentBH-Test", "TorrentBlackhole", "", "", func(f []FieldResource) []FieldResource {
				f = setFieldVal(f, "torrentFolder", filepath.Join(h.tempDir, "bh-torrent"))
				return setFieldVal(f, "watchFolder", filepath.Join(h.tempDir, "bh-torrent-watch"))
			}},
			{"UsenetBH-Test", "UsenetBlackhole", "", "", func(f []FieldResource) []FieldResource {
				f = setFieldVal(f, "nzbFolder", filepath.Join(h.tempDir, "bh-nzb"))
				return setFieldVal(f, "watchFolder", filepath.Join(h.tempDir, "bh-nzb-watch"))
			}},
		}

		schemaByImpl := make(map[string]DownloadClientResource, len(dlSchemas))
		for _, sc := range dlSchemas {
			schemaByImpl[sc.Implementation] = sc
		}
		var qbitLayoutOpts []SelectOptionResource
		for _, f := range schemaByImpl["QBittorrent"].Fields {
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

		var createdDLIDs []int64
		var qbitRes DownloadClientResource
		for _, p := range dlPayloads {
			sc := schemaByImpl[p.impl]
			sc.Name = p.name
			sc.Enable = true
			sc.Fields = p.mutate(sc.Fields)
			rec := h.doAndValidate(t, http.MethodPost, "/api/v3/downloadclient", sc, http.StatusCreated, "POST /api/v3/downloadclient")
			created := decodeBody[DownloadClientResource](t, rec)
			createdDLIDs = append(createdDLIDs, created.ID)
			if p.secretField != "" {
				if got := findFieldValue(t, created.Fields, p.secretField); got != maskedSecret {
					t.Fatalf("%s secret field %s = %v, want %q", p.impl, p.secretField, got, maskedSecret)
				}
			}
			if p.impl == "QBittorrent" {
				qbitRes = created
			}
		}

		h.doAndValidate(t, http.MethodGet, "/api/v3/downloadclient", nil, http.StatusOK, "GET /api/v3/downloadclient")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/downloadclient/%d", qbitRes.ID), nil, http.StatusOK, "GET /api/v3/downloadclient/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/downloadclient/999", nil, http.StatusNotFound, "GET /api/v3/downloadclient/{id}")

		// PUT /api/v3/downloadclient/{id} with masked secret -> verify stored secret preserved in DB!
		qbitRes.Name = "qBit-Updated"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/downloadclient/%d", qbitRes.ID), qbitRes, http.StatusAccepted, "PUT /api/v3/downloadclient/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/downloadclient/999", qbitRes, http.StatusNotFound, "PUT /api/v3/downloadclient/{id}")
		storedQbit, err := h.store.ReadQueries().GetDownloadClient(ctx, qbitRes.ID)
		if err != nil {
			t.Fatalf("GetDownloadClient: %v", err)
		}
		if !strings.Contains(storedQbit.SettingsJson, "qbit-secret-pass") {
			t.Fatalf("expected stored qBittorrent secret preserved after PUT with masked secret, got %s", storedQbit.SettingsJson)
		}
		sabResRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/downloadclient/%d", createdDLIDs[2]), nil, http.StatusOK, "GET /api/v3/downloadclient/{id}")
		sabRes := decodeBody[DownloadClientResource](t, sabResRec)
		sabRes.Name = "SAB-Updated"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/downloadclient/%d", sabRes.ID), sabRes, http.StatusAccepted, "PUT /api/v3/downloadclient/{id}")
		storedSab, err := h.store.ReadQueries().GetDownloadClient(ctx, sabRes.ID)
		if err != nil || !strings.Contains(storedSab.SettingsJson, "sab-secret-key") {
			t.Fatalf("expected stored SABnzbd apiKey preserved after PUT with masked secret, err=%v json=%s", err, storedSab.SettingsJson)
		}

		h.doAndValidate(t, http.MethodPost, "/api/v3/downloadclient/test", qbitRes, http.StatusNoContent, "POST /api/v3/downloadclient/test")
		h.doAndValidate(t, http.MethodPost, "/api/v3/downloadclient/testall", nil, http.StatusOK, "POST /api/v3/downloadclient/testall")
		newPrio := 5
		h.doAndValidate(t, http.MethodPut, "/api/v3/downloadclient/bulk", DownloadClientBulkResource{
			IDs:      createdDLIDs[1:3],
			Priority: &newPrio,
		}, http.StatusOK, "PUT /api/v3/downloadclient/bulk")

		// Delete the extra download clients (keep qbitRes and one usenet client for release grabbing/tests, then clean up later)
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/downloadclient/%d", createdDLIDs[1]), nil, http.StatusOK, "DELETE /api/v3/downloadclient/{id}")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/downloadclient/bulk", BulkDeleteRequest{IDs: createdDLIDs[3:]}, http.StatusOK, "DELETE /api/v3/downloadclient/bulk")

		// RemotePathMappings
		rpmRec := h.doAndValidate(t, http.MethodPost, "/api/v3/remotepathmapping", RemotePathMappingResource{
			Host:       "localhost",
			RemotePath: "/remote/downloads",
			LocalPath:  h.downloadsDir,
		}, http.StatusCreated, "POST /api/v3/remotepathmapping")
		rpm := decodeBody[RemotePathMappingResource](t, rpmRec)
		h.doAndValidate(t, http.MethodGet, "/api/v3/remotepathmapping", nil, http.StatusOK, "GET /api/v3/remotepathmapping")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/remotepathmapping/%d", rpm.ID), nil, http.StatusOK, "GET /api/v3/remotepathmapping/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/remotepathmapping/999", nil, http.StatusNotFound, "GET /api/v3/remotepathmapping/{id}")
		rpm.RemotePath = "/remote/downloads/v2"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/remotepathmapping/%d", rpm.ID), rpm, http.StatusOK, "PUT /api/v3/remotepathmapping/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/remotepathmapping/999", rpm, http.StatusNotFound, "PUT /api/v3/remotepathmapping/{id}")
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/remotepathmapping/%d", rpm.ID), nil, http.StatusOK, "DELETE /api/v3/remotepathmapping/{id}")

		// Indexers: Torznab & Newznab + secret masking & DB preservation
		idxSchemasRec := h.doAndValidate(t, http.MethodGet, "/api/v3/indexer/schema", nil, http.StatusOK, "GET /api/v3/indexer/schema")
		idxSchemas := decodeBody[[]IndexerResource](t, idxSchemasRec)
		if len(idxSchemas) != 2 {
			t.Fatalf("expected 2 indexer schemas, got %d", len(idxSchemas))
		}
		var torznabRes, newznabRes IndexerResource
		for _, sc := range idxSchemas {
			sc.Fields = setFieldVal(sc.Fields, "baseUrl", "https://indexer.example.com")
			if sc.Implementation == "Torznab" {
				sc.Name = "Torznab-Test"
				sc.Fields = setFieldVal(sc.Fields, "apiKey", "torznab-secret-key")
				rec := h.doAndValidate(t, http.MethodPost, "/api/v3/indexer", sc, http.StatusCreated, "POST /api/v3/indexer")
				torznabRes = decodeBody[IndexerResource](t, rec)
			} else {
				sc.Name = "Newznab-Test"
				sc.Fields = setFieldVal(sc.Fields, "apiKey", "newznab-secret-key")
				rec := h.doAndValidate(t, http.MethodPost, "/api/v3/indexer", sc, http.StatusCreated, "POST /api/v3/indexer")
				newznabRes = decodeBody[IndexerResource](t, rec)
			}
		}

		listIdxRec := h.doAndValidate(t, http.MethodGet, "/api/v3/indexer", nil, http.StatusOK, "GET /api/v3/indexer")
		listedIdx := decodeBody[[]IndexerResource](t, listIdxRec)
		for _, ix := range listedIdx {
			if got := findFieldValue(t, ix.Fields, "apiKey"); got != maskedSecret {
				t.Fatalf("expected masked apiKey on indexer %s, got %v", ix.Name, got)
			}
		}
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/indexer/%d", torznabRes.ID), nil, http.StatusOK, "GET /api/v3/indexer/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/indexer/999", nil, http.StatusNotFound, "GET /api/v3/indexer/{id}")

		// PUT with masked secret preserves secret in DB
		torznabRes.Name = "Torznab-Updated"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/indexer/%d", torznabRes.ID), torznabRes, http.StatusAccepted, "PUT /api/v3/indexer/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/indexer/999", torznabRes, http.StatusNotFound, "PUT /api/v3/indexer/{id}")
		storedIdx, err := h.store.ReadQueries().GetIndexer(ctx, torznabRes.ID)
		if err != nil {
			t.Fatalf("GetIndexer: %v", err)
		}
		if !strings.Contains(storedIdx.SettingsJson, "torznab-secret-key") {
			t.Fatalf("expected stored Torznab apiKey preserved after PUT with masked secret, got %s", storedIdx.SettingsJson)
		}

		idxPrio := 15
		h.doAndValidate(t, http.MethodPut, "/api/v3/indexer/bulk", IndexerBulkResource{
			IDs:      []int64{torznabRes.ID, newznabRes.ID},
			Priority: &idxPrio,
		}, http.StatusOK, "PUT /api/v3/indexer/bulk")
		h.doAndValidate(t, http.MethodPost, "/api/v3/indexer/test", torznabRes, http.StatusNoContent, "POST /api/v3/indexer/test")
		h.doAndValidate(t, http.MethodPost, "/api/v3/indexer/testall", nil, http.StatusOK, "POST /api/v3/indexer/testall")

		// IndexerFlags
		h.doAndValidate(t, http.MethodGet, "/api/v3/indexerflag", nil, http.StatusOK, "GET /api/v3/indexerflag")

		// Releases: GET /api/v3/release, POST /api/v3/release (grab cached), POST /api/v3/release/push
		relGetRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/release?movieId=%d", mainMovie.ID), nil, http.StatusOK, "GET /api/v3/release")
		releases := decodeBody[[]ReleaseResource](t, relGetRec)
		if len(releases) == 0 {
			t.Fatal("expected releases from GET /api/v3/release")
		}
		h.doAndValidate(t, http.MethodGet, "/api/v3/release?movieId=bad", nil, http.StatusBadRequest, "GET /api/v3/release")

		// Grab cached release!
		grabTarget := releases[0]
		grabTarget.MovieID = &mainMovie.ID
		h.doAndValidate(t, http.MethodPost, "/api/v3/release", grabTarget, http.StatusOK, "POST /api/v3/release")
		h.doAndValidate(t, http.MethodPost, "/api/v3/release", ReleaseResource{GUID: "uncached-missing"}, http.StatusNotFound, "POST /api/v3/release")

		// Push release (valid & invalid 400)
		override := true
		h.doAndValidate(t, http.MethodPost, "/api/v3/release/push", ReleaseResource{
			GUID:           "push-guid-1",
			Title:          "Inception.2010.2160p.BluRay.REMUX.HEVC-GROUP",
			Protocol:       "torrent",
			DownloadURL:    "https://indexer.example.com/push/1",
			Size:           30_000_000_000,
			PublishDate:    formatTimeUTC(h.now.Add(-1 * time.Hour)),
			ShouldOverride: &override,
		}, http.StatusOK, "POST /api/v3/release/push")
		h.doAndValidate(t, http.MethodPost, "/api/v3/release/push", ReleaseResource{}, http.StatusBadRequest, "POST /api/v3/release/push")

		// Queue: list, details, status, delete single, bulk delete
		qListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/queue?includeMovie=true", nil, http.StatusOK, "GET /api/v3/queue")
		qPage := decodeBody[PagingResource[QueueResource]](t, qListRec)
		if qPage.TotalRecords < 2 {
			t.Fatalf("expected >= 2 items in queue after grab + push, got %d", qPage.TotalRecords)
		}
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/queue/details?movieId=%d&includeMovie=true", mainMovie.ID), nil, http.StatusOK, "GET /api/v3/queue/details")
		h.doAndValidate(t, http.MethodGet, "/api/v3/queue/status", nil, http.StatusOK, "GET /api/v3/queue/status")

		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/queue/%d?removeFromClient=true&blocklist=false", qPage.Records[0].ID), nil, http.StatusOK, "DELETE /api/v3/queue/{id}")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/queue/99999", nil, http.StatusNotFound, "DELETE /api/v3/queue/{id}")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/queue/bulk", BulkDeleteRequest{IDs: []int64{qPage.Records[1].ID}}, http.StatusOK, "DELETE /api/v3/queue/bulk")

		// History: list, movie, failed/{id} (which also creates a blocklist entry!)
		histRec := h.doAndValidate(t, http.MethodGet, "/api/v3/history?includeMovie=true", nil, http.StatusOK, "GET /api/v3/history")
		histPage := decodeBody[PagingResource[HistoryResource]](t, histRec)
		if histPage.TotalRecords == 0 {
			t.Fatal("expected history events after import and grabs")
		}
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/history/movie?movieId=%d&includeMovie=true", mainMovie.ID), nil, http.StatusOK, "GET /api/v3/history/movie")
		h.doAndValidate(t, http.MethodPost, fmt.Sprintf("/api/v3/history/failed/%d", histPage.Records[0].ID), nil, http.StatusOK, "POST /api/v3/history/failed/{id}")

		// Add a second blocklist item via failed/{id} on another history event if available, or mark twice so we can test both single and bulk blocklist delete
		if len(histPage.Records) > 1 {
			h.doAndValidate(t, http.MethodPost, fmt.Sprintf("/api/v3/history/failed/%d", histPage.Records[1].ID), nil, http.StatusOK, "POST /api/v3/history/failed/{id}")
		} else {
			h.doAndValidate(t, http.MethodPost, fmt.Sprintf("/api/v3/history/failed/%d", histPage.Records[0].ID), nil, http.StatusOK, "POST /api/v3/history/failed/{id}")
		}

		// Blocklist: list, movie, delete single, delete bulk
		blkRec := h.doAndValidate(t, http.MethodGet, "/api/v3/blocklist", nil, http.StatusOK, "GET /api/v3/blocklist")
		blkPage := decodeBody[PagingResource[BlocklistResource]](t, blkRec)
		if blkPage.TotalRecords < 2 {
			t.Fatalf("expected >= 2 blocklist items, got %d", blkPage.TotalRecords)
		}
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/blocklist/movie?movieId=%d", mainMovie.ID), nil, http.StatusOK, "GET /api/v3/blocklist/movie")
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/blocklist/%d", blkPage.Records[0].ID), nil, http.StatusOK, "DELETE /api/v3/blocklist/{id}")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/blocklist/bulk", BulkDeleteRequest{IDs: []int64{blkPage.Records[1].ID}}, http.StatusOK, "DELETE /api/v3/blocklist/bulk")

		// Cleanup indexers (single & bulk)
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/indexer/%d", newznabRes.ID), nil, http.StatusOK, "DELETE /api/v3/indexer/{id}")
		h.doAndValidate(t, http.MethodDelete, "/api/v3/indexer/bulk", BulkDeleteRequest{IDs: []int64{torznabRes.ID}}, http.StatusOK, "DELETE /api/v3/indexer/bulk")

		// Notifications: all 6 implementations + secret masking & DB preservation
		notifSchemasRec := h.doAndValidate(t, http.MethodGet, "/api/v3/notification/schema", nil, http.StatusOK, "GET /api/v3/notification/schema")
		notifSchemas := decodeBody[[]NotificationResource](t, notifSchemasRec)
		if len(notifSchemas) != 6 {
			t.Fatalf("expected 6 notification schemas, got %d", len(notifSchemas))
		}
		notifByImpl := make(map[string]NotificationResource, len(notifSchemas))
		for _, sc := range notifSchemas {
			notifByImpl[sc.Implementation] = sc
		}

		notifCases := []struct {
			name        string
			impl        string
			secretField string
			secretVal   string
			mutate      func([]FieldResource) []FieldResource
		}{
			{"WH-Test", "Webhook", "password", "wh-secret-pass", func(f []FieldResource) []FieldResource {
				f = setFieldVal(f, "url", "https://hooks.example.com/radarr")
				return setFieldVal(f, "password", "wh-secret-pass")
			}},
			{"DC-Test", "Discord", "", "", func(f []FieldResource) []FieldResource {
				return setFieldVal(f, "webHookUrl", "https://discord.com/api/webhooks/123/abc")
			}},
			{"AP-Test", "Apprise", "authPassword", "apprise-secret-pass", func(f []FieldResource) []FieldResource {
				f = setFieldVal(f, "serverUrl", "https://apprise.example.com")
				f = setFieldVal(f, "configurationKey", "radarr")
				return setFieldVal(f, "authPassword", "apprise-secret-pass")
			}},
			{"PX-Test", "PlexServer", "authToken", "plex-secret-token", func(f []FieldResource) []FieldResource {
				f = setFieldVal(f, "host", "localhost")
				return setFieldVal(f, "authToken", "plex-secret-token")
			}},
			{"MB-Test", "MediaBrowser", "apiKey", "jellyfin-secret-key", func(f []FieldResource) []FieldResource {
				f = setFieldVal(f, "host", "localhost")
				return setFieldVal(f, "apiKey", "jellyfin-secret-key")
			}},
			{"CS-Test", "CustomScript", "", "", func(f []FieldResource) []FieldResource {
				return setFieldVal(f, "path", "/usr/local/bin/notify.sh")
			}},
		}

		var createdNotifs []NotificationResource
		for _, nc := range notifCases {
			sc := notifByImpl[nc.impl]
			sc.Name = nc.name
			sc.OnGrab = true
			sc.Fields = nc.mutate(sc.Fields)
			rec := h.doAndValidate(t, http.MethodPost, "/api/v3/notification", sc, http.StatusCreated, "POST /api/v3/notification")
			created := decodeBody[NotificationResource](t, rec)
			createdNotifs = append(createdNotifs, created)
			if nc.secretField != "" {
				if got := findFieldValue(t, created.Fields, nc.secretField); got != maskedSecret {
					t.Fatalf("%s secret field %s = %v, want %q", nc.impl, nc.secretField, got, maskedSecret)
				}
			}
		}

		h.doAndValidate(t, http.MethodGet, "/api/v3/notification", nil, http.StatusOK, "GET /api/v3/notification")
		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/notification/%d", createdNotifs[0].ID), nil, http.StatusOK, "GET /api/v3/notification/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/notification/999", nil, http.StatusNotFound, "GET /api/v3/notification/{id}")

		// PUT Webhook, Apprise, PlexServer, MediaBrowser with masked secrets -> verify stored secrets preserved in DB
		wh := createdNotifs[0]
		wh.Name = "WH-Updated"
		h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/notification/%d", wh.ID), wh, http.StatusAccepted, "PUT /api/v3/notification/{id}")
		h.doAndValidate(t, http.MethodPut, "/api/v3/notification/999", wh, http.StatusNotFound, "PUT /api/v3/notification/{id}")
		storedWH, err := h.store.ReadQueries().GetNotification(ctx, wh.ID)
		if err != nil {
			t.Fatalf("GetNotification: %v", err)
		}
		if !strings.Contains(storedWH.SettingsJson, "wh-secret-pass") {
			t.Fatalf("expected stored Webhook password preserved after PUT with masked secret, got %s", storedWH.SettingsJson)
		}
		for _, idxSecret := range []struct {
			idx    int
			secret string
		}{
			{2, "apprise-secret-pass"},
			{3, "plex-secret-token"},
			{4, "jellyfin-secret-key"},
		} {
			n := createdNotifs[idxSecret.idx]
			n.Name += "-Updated"
			h.doAndValidate(t, http.MethodPut, fmt.Sprintf("/api/v3/notification/%d", n.ID), n, http.StatusAccepted, "PUT /api/v3/notification/{id}")
			storedN, serr := h.store.ReadQueries().GetNotification(ctx, n.ID)
			if serr != nil || !strings.Contains(storedN.SettingsJson, idxSecret.secret) {
				t.Fatalf("expected stored %s secret preserved after PUT, err=%v json=%s", n.Implementation, serr, storedN.SettingsJson)
			}
		}

		h.doAndValidate(t, http.MethodPost, "/api/v3/notification/test", wh, http.StatusNoContent, "POST /api/v3/notification/test")
		h.doAndValidate(t, http.MethodPost, "/api/v3/notification/testall", nil, http.StatusOK, "POST /api/v3/notification/testall")
		for _, n := range createdNotifs {
			h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/notification/%d", n.ID), nil, http.StatusOK, "DELETE /api/v3/notification/{id}")
		}
	})

	// 6. Commands: all 8 required PascalCase commands + GET list/id + DELETE (200 and 404)
	t.Run("Commands", func(t *testing.T) {
		commands := []CommandPostRequest{
			{Name: "MoviesSearch", MovieIDs: []int64{mainMovie.ID}},
			{Name: "RefreshMovie", MovieIDs: []int64{mainMovie.ID}},
			{Name: "RescanMovie", MovieIDs: []int64{mainMovie.ID}},
			{Name: "RssSync"},
			{Name: "RenameFiles", MovieID: mainMovie.ID, Files: []int64{1}},
			{Name: "RenameMovie", MovieIDs: []int64{mainMovie.ID}},
			{Name: "DownloadedMoviesScan", Path: h.downloadsDir},
			{Name: "RefreshMonitoredDownloads"},
		}

		var createdIDs []int64
		for _, req := range commands {
			rec := h.doAndValidate(t, http.MethodPost, "/api/v3/command", req, http.StatusCreated, "POST /api/v3/command")
			cmd := decodeBody[CommandResource](t, rec)
			if cmd.Name != req.Name || cmd.CommandName != req.Name {
				t.Fatalf("command name mismatch: got name=%q commandName=%q, want %q", cmd.Name, cmd.CommandName, req.Name)
			}
			createdIDs = append(createdIDs, cmd.ID)
		}

		// Unknown command returns 404 (documented in OpenAPI)
		h.doAndValidate(t, http.MethodPost, "/api/v3/command", CommandPostRequest{Name: "UnknownCommand"}, http.StatusNotFound, "POST /api/v3/command")

		listRec := h.doAndValidate(t, http.MethodGet, "/api/v3/command", nil, http.StatusOK, "GET /api/v3/command")
		listed := decodeBody[[]CommandResource](t, listRec)
		if len(listed) < len(commands) {
			t.Fatalf("expected >= %d commands, got %d", len(commands), len(listed))
		}

		h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/command/%d", createdIDs[0]), nil, http.StatusOK, "GET /api/v3/command/{id}")
		h.doAndValidate(t, http.MethodGet, "/api/v3/command/99999", nil, http.StatusNotFound, "GET /api/v3/command/{id}")

		// DELETE /api/v3/command/{id}: 200 validated against OpenAPI; 404 asserted directly (OpenAPI only documents 200 on DELETE)
		h.doAndValidate(t, http.MethodDelete, fmt.Sprintf("/api/v3/command/%d", createdIDs[0]), nil, http.StatusOK, "DELETE /api/v3/command/{id}")
		del404 := h.doRaw(t, http.MethodDelete, "/api/v3/command/99999", nil, true)
		if del404.Code != http.StatusNotFound {
			t.Fatalf("DELETE /api/v3/command/99999 = %d, want 404", del404.Code)
		}
	})
}

func TestQueueProgressAndNotificationMediaScope(t *testing.T) {
	h := newAPITestHarness(t)
	ctx := context.Background()

	// Seed a download client and movie, grab a release, then update download progress.
	dcSchemas := decodeBody[[]DownloadClientResource](t, h.doRaw(t, http.MethodGet, "/api/v3/downloadclient/schema", nil, true))
	var sabSchema DownloadClientResource
	for _, sc := range dcSchemas {
		if sc.Implementation == "Sabnzbd" {
			sabSchema = sc
			break
		}
	}
	sabSchema.Name = "SAB"
	sabSchema.Enable = true
	sabSchema.Fields = setFieldVal(sabSchema.Fields, "host", "localhost")
	sabSchema.Fields = setFieldVal(sabSchema.Fields, "port", 8080)
	sabSchema.Fields = setFieldVal(sabSchema.Fields, "apiKey", "sab-key")
	sabSchema.Fields = setFieldVal(sabSchema.Fields, "movieCategory", "movies")
	dcRes := decodeBody[DownloadClientResource](t, h.doRaw(t, http.MethodPost, "/api/v3/downloadclient", sabSchema, true))

	movieDir := filepath.Join(h.rootDir, "Progress Movie (2024)")
	if err := os.MkdirAll(movieDir, 0o750); err != nil {
		t.Fatalf("mkdir movieDir: %v", err)
	}
	if _, err := h.stRootFolder(t); err != nil {
		t.Fatalf("seed root folder: %v", err)
	}
	qpSchema := decodeBody[QualityProfileResource](t, h.doRaw(t, http.MethodGet, "/api/v3/qualityprofile/schema", nil, true))
	qpSchema.Name = "HD-1080p"
	for i := range qpSchema.Items {
		qpSchema.Items[i].Allowed = true
	}
	qpRec := h.doRaw(t, http.MethodPost, "/api/v3/qualityprofile", qpSchema, true)
	if qpRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v3/qualityprofile = %d: %s", qpRec.Code, qpRec.Body.String())
	}
	qp := decodeBody[QualityProfileResource](t, qpRec)
	addMovieRec := h.doRaw(t, http.MethodPost, "/api/v3/movie", MovieResource{
		Title:            "Inception",
		TMDBID:           27205,
		QualityProfileID: qp.ID,
		RootFolderPath:   h.rootDir,
		Monitored:        true,
	}, true)
	if addMovieRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v3/movie = %d: %s", addMovieRec.Code, addMovieRec.Body.String())
	}
	movie := decodeBody[MovieResource](t, addMovieRec)

	const totalBytes int64 = 14_000_000_000
	td, err := h.service.GrabRelease(ctx, domain.Movie{ID: movie.ID, Title: movie.Title, Year: movie.Year}, domain.ReleaseInfo{
		Title:       "Inception.2010.1080p.BluRay.x264-GROUP",
		Size:        totalBytes,
		DownloadURL: "https://indexer.example.com/nzb/1",
		Protocol:    domain.ProtocolUsenet,
		Indexer:     "NZBGeek",
	})
	if err != nil {
		t.Fatalf("GrabRelease: %v", err)
	}

	// Simulate active download progress in the stub download client.
	h.mu.Lock()
	dlStub := h.dlClients[dcRes.ID]
	h.mu.Unlock()
	if dlStub == nil {
		t.Fatalf("missing stub download client for %d", dcRes.ID)
	}
	eta := 15*time.Minute + 23*time.Second
	dlStub.mu.Lock()
	dlStub.items = []download.DownloadItem{{
		DownloadID:    td.ID,
		Title:         td.Title,
		Category:      "movies",
		Protocol:      domain.ProtocolUsenet,
		TotalSize:     totalBytes,
		RemainingSize: 8_200_000_000,
		RemainingTime: &eta,
		Status:        download.ItemStatusDownloading,
	}}
	dlStub.mu.Unlock()

	qRec := h.doRaw(t, http.MethodGet, "/api/v3/queue?includeMovie=true", nil, true)
	if qRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/queue = %d: %s", qRec.Code, qRec.Body.String())
	}
	qPage := decodeBody[PagingResource[QueueResource]](t, qRec)
	if len(qPage.Records) != 1 {
		t.Fatalf("expected 1 queue item, got %d", len(qPage.Records))
	}
	item := qPage.Records[0]
	if item.Size != float64(totalBytes) || item.SizeLeft != 8_200_000_000 {
		t.Fatalf("queue item size=%v sizeleft=%v, want size=%d sizeleft=8200000000", item.Size, item.SizeLeft, totalBytes)
	}
	if item.TimeLeft == nil || *item.TimeLeft != "00:15:23" {
		t.Fatalf("queue item timeleft=%v, want 00:15:23", item.TimeLeft)
	}
	if item.EstimatedCompletionTime == nil || *item.EstimatedCompletionTime == "" {
		t.Fatalf("expected non-empty estimatedCompletionTime")
	}

	// Verify notification schema exposes mediaScope select field and persists updates.
	notifSchemas := decodeBody[[]NotificationResource](t, h.doRaw(t, http.MethodGet, "/api/v3/notification/schema", nil, true))
	var whSchema NotificationResource
	for _, sc := range notifSchemas {
		if sc.Implementation == "Webhook" {
			whSchema = sc
			break
		}
	}
	var scopeField *FieldResource
	for i := range whSchema.Fields {
		if whSchema.Fields[i].Name == "mediaScope" {
			scopeField = &whSchema.Fields[i]
			break
		}
	}
	if scopeField == nil || scopeField.Type != "select" || len(scopeField.SelectOptions) != 3 {
		t.Fatalf("unexpected mediaScope field in schema: %+v", scopeField)
	}

	whSchema.Name = "Chaski Movies"
	whSchema.OnGrab = true
	whSchema.Fields = setFieldVal(whSchema.Fields, "url", "https://chaski.local/hooks/radarr")
	whSchema.Fields = setFieldVal(whSchema.Fields, "mediaScope", "movie")
	createdNotif := decodeBody[NotificationResource](t, h.doRaw(t, http.MethodPost, "/api/v3/notification", whSchema, true))
	if got := findFieldValue(t, createdNotif.Fields, "mediaScope"); got != "movie" {
		t.Fatalf("created mediaScope = %v, want movie", got)
	}

	createdNotif.Fields = setFieldVal(createdNotif.Fields, "mediaScope", "")
	updatedNotif := decodeBody[NotificationResource](t, h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/notification/%d", createdNotif.ID), createdNotif, true))
	if got := findFieldValue(t, updatedNotif.Fields, "mediaScope"); got != "" {
		t.Fatalf("updated mediaScope = %v, want empty string", got)
	}
}

func (h *apiTestHarness) stRootFolder(t *testing.T) (RootFolderResource, error) {
	t.Helper()
	rec := h.doRaw(t, http.MethodPost, "/api/v3/rootfolder", RootFolderResource{Path: h.rootDir}, true)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		return RootFolderResource{}, fmt.Errorf("create rootfolder %d: %s", rec.Code, rec.Body.String())
	}
	return decodeBody[RootFolderResource](t, rec), nil
}

func TestHistoryPaginationSlicesBeforeHydration(t *testing.T) {
	h := newAPITestHarness(t)
	ctx := context.Background()

	// Seed 120 movie history rows and 30 TV-only history rows (no movie_id).
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := h.store.WithTx(ctx, func(q *sqlc.Queries) error {
		qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
			Name:              "Test Profile",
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
			TvdbID:             12345,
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
		for i := range 120 {
			_, err := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
				SourceTitle:   fmt.Sprintf("Movie.History.%03d.1080p.WEB-DL-GRP", i),
				QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p","source":"web","resolution":1080}}`,
				LanguagesJson: `[{"id":1,"name":"English"}]`,
				EventType:     string(domain.HistoryEventGrabbed),
				DownloadID:    fmt.Sprintf("dl-m-%03d", i),
				DataJson:      `{}`,
				Date:          base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
			})
			if err != nil {
				return err
			}
		}
		for i := range 30 {
			_, err := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
				SeriesID:      sql.NullInt64{Int64: ser.ID, Valid: true},
				SourceTitle:   fmt.Sprintf("TV.History.%03d.1080p.WEB-DL-GRP", i),
				QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p","source":"web","resolution":1080}}`,
				LanguagesJson: `[{"id":1,"name":"English"}]`,
				EventType:     string(domain.HistoryEventGrabbed),
				DownloadID:    fmt.Sprintf("dl-tv-%03d", i),
				DataJson:      `{}`,
				Date:          base.Add(time.Duration(200+i) * time.Minute).Format(time.RFC3339),
			})
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed history rows: %v", err)
	}

	rec := h.doRaw(t, http.MethodGet, "/api/v3/history?page=2&pageSize=20&sortKey=date&sortDirection=descending", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/history = %d: %s", rec.Code, rec.Body.String())
	}
	page := decodeBody[PagingResource[HistoryResource]](t, rec)
	if page.TotalRecords != 120 {
		t.Fatalf("TotalRecords = %d, want 120 (TV-only rows excluded)", page.TotalRecords)
	}
	if len(page.Records) != 20 {
		t.Fatalf("len(Records) = %d, want 20", len(page.Records))
	}
	// Page 1 descending has indices 119..100, so page 2 starts at 99 and ends at 80.
	if page.Records[0].SourceTitle != "Movie.History.099.1080p.WEB-DL-GRP" {
		t.Fatalf("page 2 first record = %q, want 099", page.Records[0].SourceTitle)
	}
	if page.Records[19].SourceTitle != "Movie.History.080.1080p.WEB-DL-GRP" {
		t.Fatalf("page 2 last record = %q, want 080", page.Records[19].SourceTitle)
	}
}

func requireTestSymlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err == nil {
		return
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("symlink unavailable: %v", err)
	}
	t.Fatalf("create symlink %q: %v", link, err)
}

func TestMoveFilesContainment(t *testing.T) {
	h := newAPITestHarness(t)
	ctx := context.Background()

	if _, err := h.stRootFolder(t); err != nil {
		t.Fatalf("stRootFolder: %v", err)
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:              "HD-1080p",
		UpgradeAllowed:    1,
		Cutoff:            3,
		ItemsJson:         `[]`,
		FormatItemsJson:   `[]`,
		MinFormatScore:    0,
		CutoffFormatScore: 0,
		LanguageID:        1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	addRec := h.doRaw(t, http.MethodPost, "/api/v3/movie", MovieResource{
		TMDBID:           27205,
		QualityProfileID: qp.ID,
		RootFolderPath:   h.rootDir,
		Monitored:        true,
	}, true)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v3/movie = %d: %s", addRec.Code, addRec.Body.String())
	}
	movie := decodeBody[MovieResource](t, addRec)

	if err := os.MkdirAll(movie.Path, 0o750); err != nil {
		t.Fatalf("mkdir movie.Path: %v", err)
	}
	movieSentinel := filepath.Join(movie.Path, "Inception.mkv")
	if err := os.WriteFile(movieSentinel, []byte("movie-bytes"), 0o640); err != nil {
		t.Fatalf("write movieSentinel: %v", err)
	}

	outsideDir := filepath.Join(t.TempDir(), "outside-target")
	if err := os.MkdirAll(outsideDir, 0o750); err != nil {
		t.Fatalf("mkdir outsideDir: %v", err)
	}
	t.Run("symlinked destination parent", func(t *testing.T) {
		symlinkParent := filepath.Join(h.rootDir, "symlink-parent")
		requireTestSymlink(t, outsideDir, symlinkParent)

		escaped := movie
		escaped.Path = filepath.Join(symlinkParent, "Inception (2010)")
		putRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movie.ID), escaped, true)
		if putRec.Code != http.StatusBadRequest {
			t.Fatalf("PUT /api/v3/movie/%d?moveFiles=true with symlinked parent = %d, want 400: %s", movie.ID, putRec.Code, putRec.Body.String())
		}
		if _, err := os.Stat(movieSentinel); err != nil {
			t.Fatalf("expected original movie file intact at %q: %v", movieSentinel, err)
		}
		if _, err := os.Stat(filepath.Join(outsideDir, "Inception (2010)")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no directory created/moved inside %q, stat err=%v", outsideDir, err)
		}
	})

	t.Run("out-of-root source", func(t *testing.T) {
		validDest := filepath.Join(h.rootDir, "Inception Safe (2010)")
		outsideOld := filepath.Join(outsideDir, "Preexisting")
		if err := os.MkdirAll(outsideOld, 0o750); err != nil {
			t.Fatal(err)
		}
		// Seed the persisted source so the stale-path guard does not preempt containment validation.
		if _, err := h.store.WriterDB().ExecContext(ctx, `UPDATE movies SET path = ? WHERE id = ?`, outsideOld, movie.ID); err != nil {
			t.Fatalf("set movie path to outsideOld: %v", err)
		}
		_, moveErr := h.srv.updateMovieWithOptionalMove(ctx, outsideOld, domain.Movie{
			ID:               movie.ID,
			TMDBID:           movie.TMDBID,
			Title:            movie.Title,
			RootFolderPath:   h.rootDir,
			Path:             validDest,
			QualityProfileID: movie.QualityProfileID,
		}, true)
		if !errors.Is(moveErr, importer.ErrPathOutsideAllowedRoot) {
			t.Fatalf("expected ErrPathOutsideAllowedRoot for out-of-root oldPath %q, got: %v", outsideOld, moveErr)
		}
		if _, err := os.Stat(outsideOld); err != nil {
			t.Fatalf("expected outsideOld untouched: %v", err)
		}
		if _, err := os.Stat(validDest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected validDest not created from out-of-root oldPath, err=%v", err)
		}
	})
}

func TestMovieMoveCanRetryAfterOccupiedDestination(t *testing.T) {
	h := newAPITestHarness(t)
	ctx := t.Context()
	if _, err := h.stRootFolder(t); err != nil {
		t.Fatal(err)
	}
	profile, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD-1080p", Cutoff: 7, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := h.srv.library.AddMovie(ctx, library.AddMovieRequest{
		TMDBID: 27205, QualityProfileID: profile.ID, RootFolderPath: h.rootDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(h.rootDir, "Moved Inception")
	for _, dir := range []string{movie.Path, destination} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	const filename = "video.mkv"
	source := filepath.Join(movie.Path, filename)
	if err := os.WriteFile(source, []byte("movie"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: filename, Path: source, Size: 5,
		DateAdded: h.now.Format(time.RFC3339Nano), QualityJson: `{}`, LanguagesJson: `[]`,
	}); err != nil {
		t.Fatal(err)
	}
	endpoint := fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movie.ID)
	body := MovieResource{ID: movie.ID, Path: destination}
	assertPaths := func(dir string) {
		t.Helper()
		got, err := h.srv.library.GetMovie(ctx, movie.ID)
		if err != nil || got.Path != dir {
			t.Fatalf("movie = %+v, %v; want path %q", got, err, dir)
		}
		file := filepath.Join(dir, filename)
		wantInfo, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		row, err := h.store.ReadQueries().GetMovieFileByMovieID(ctx, movie.ID)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(row.Path); err != nil || !os.SameFile(wantInfo, info) {
			t.Fatalf("movie file path %q does not refer to %q: %v", row.Path, file, err)
		}
	}
	if rec := h.doRaw(t, http.MethodPut, endpoint, body, true); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "already exists") {
		t.Fatalf("occupied move = %d %s", rec.Code, rec.Body.String())
	}
	assertPaths(movie.Path)
	if err := os.Remove(destination); err != nil {
		t.Fatal(err)
	}
	if rec := h.doRaw(t, http.MethodPut, endpoint, body, true); rec.Code != http.StatusAccepted {
		t.Fatalf("retry move = %d %s", rec.Code, rec.Body.String())
	}
	assertPaths(destination)
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old movie file still present: %v", err)
	}
}

func TestPagingSecretFieldWebhookHeaderAndAudioBitrateEdgeCases(t *testing.T) {
	t.Parallel()

	// Finding #28: paginateSlice with page = math.MaxInt.
	res := paginateSlice([]string{"a", "b"}, PagingParams{Page: math.MaxInt, PageSize: 20})
	if res.TotalRecords != 2 || len(res.Records) != 0 {
		t.Fatalf("paginateSlice(MaxInt) unexpected: %+v", res)
	}

	// Finding #29a: fieldIndex.secret returns "" when s == maskedSecret && existingVal == "".
	fi := indexFields([]FieldResource{{Name: "password", Value: maskedSecret}})
	if got := fi.secret("", "password"); got != "" {
		t.Fatalf("fieldIndex.secret('', maskedSecret) = %q, want empty string", got)
	}
	if got := fi.secret("real-secret", "password"); got != "real-secret" {
		t.Fatalf("fieldIndex.secret('real-secret', maskedSecret) = %q, want 'real-secret'", got)
	}

	// Finding #29b: parseWebhookFields skips nil/missing key and defaults nil value to "".
	whFields := indexFields([]FieldResource{
		{Name: "url", Value: "https://hooks.example.com/radarr"},
		{Name: "headers", Value: []any{
			map[string]any{"key": nil, "value": "should-skip"},
			map[string]any{"value": "missing-key-should-skip"},
			map[string]any{"key": "X-Empty", "value": nil},
			map[string]any{"key": "X-Real", "value": "val"},
		}},
	})
	wh, err := parseWebhookFields(whFields, nil)
	if err != nil {
		t.Fatalf("parseWebhookFields: %v", err)
	}
	if len(wh.Headers) != 2 {
		t.Fatalf("expected 2 valid headers, got %+v", wh.Headers)
	}
	if wh.Headers[0].Key != "X-Empty" || wh.Headers[0].Value != "" {
		t.Fatalf("expected X-Empty with empty value (not <nil>), got %+v", wh.Headers[0])
	}
	if wh.Headers[1].Key != "X-Real" || wh.Headers[1].Value != "val" {
		t.Fatalf("expected X-Real=val, got %+v", wh.Headers[1])
	}

	// Finding #30: MediaInfoResource.AudioBitrate populated from primaryAudio.Bitrate.
	mi := &domain.MediaInfo{
		AudioStreams: []domain.AudioStream{
			{Format: "DTS", Channels: 6, Bitrate: 1509000, Language: "eng"},
		},
		VideoBitrate: 25000000,
	}
	miRes := mediaInfoToResource(mi, "Inception.2010.1080p.BluRay.DTS-GRP")
	if miRes == nil || miRes.AudioBitrate != 1509000 {
		t.Fatalf("expected MediaInfoResource.AudioBitrate=1509000, got %+v", miRes)
	}
}
