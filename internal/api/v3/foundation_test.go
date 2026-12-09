package v3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/openapicheck"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

func loadTestOpenAPISpec(t *testing.T) *openapicheck.Spec {
	t.Helper()
	specPath := strings.TrimSpace(os.Getenv("TELECINE_RADARR_OPENAPI_SPEC"))
	if specPath == "" {
		return nil
	}
	spec, err := openapicheck.LoadFile(specPath)
	if err != nil {
		t.Fatalf("LoadFile(%q): %v", specPath, err)
	}
	return spec
}

func newTestServer(t *testing.T, opts ...func(*ServerConfig, *bytes.Buffer)) (*Server, *bytes.Buffer) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var logBuf bytes.Buffer
	cfg := config.Default()
	cfg.APIKey = "0123456789abcdef0123456789abcdef"
	cfg.TMDBAPIKey = "tmdb-secret-value"
	redactor := config.NewRedactor(cfg.Secrets()...)
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&logBuf, nil), redactor))

	bus := scheduler.NewEventBus()
	t.Cleanup(bus.Close)

	sc := ServerConfig{
		Config:               &cfg,
		Store:                st,
		EventBus:             bus,
		Redactor:             redactor,
		Logger:               logger,
		SSEKeepaliveInterval: 40 * time.Millisecond,
	}
	for _, fn := range opts {
		fn(&sc, &logBuf)
	}

	srv, err := NewServer(sc)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, &logBuf
}

func TestPingAndAPIInfoAuthAndOpenAPI(t *testing.T) {
	spec := loadTestOpenAPISpec(t)
	srv, logBuf := newTestServer(t)

	// Unauthenticated GET /ping and HEAD /ping succeed.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/ping", nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /ping status = %d, want 200", method, rec.Code)
		}
		if method == http.MethodGet && spec != nil {
			if err := spec.ValidateResponse(openapicheck.HTTPResponse{
				Method:      method,
				Path:        "/ping",
				StatusCode:  rec.Code,
				ContentType: rec.Header().Get("Content-Type"),
				Body:        rec.Body.Bytes(),
			}); err != nil {
				t.Fatalf("OpenAPI validation failed for GET /ping: %v", err)
			}
		}
	}

	// GET /api requires API key; invalid key is rejected without echoing secret.
	badKey := "wrong-secret-key-do-not-echo"
	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	req.Header.Set("X-Api-Key", badKey)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api invalid key status = %d, want 401", rec.Code)
	}
	if strings.Contains(rec.Body.String(), badKey) {
		t.Fatalf("401 response echoed supplied API key: %s", rec.Body.String())
	}

	// Valid auth via X-Api-Key, apikey query param, and Authorization: Bearer.
	authCases := []struct {
		name  string
		setup func(*http.Request)
		path  string
	}{
		{
			name: "header",
			path: "/api",
			setup: func(r *http.Request) {
				r.Header.Set("X-Api-Key", srv.cfg.APIKey)
			},
		},
		{
			name:  "query",
			path:  "/api/?apikey=" + srv.cfg.APIKey,
			setup: func(_ *http.Request) {},
		},
		{
			name: "bearer",
			path: "/api",
			setup: func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+srv.cfg.APIKey)
			},
		},
	}

	for _, tc := range authCases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.path, nil)
			tc.setup(r)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
			}
			if spec != nil {
				if err := spec.ValidateResponse(openapicheck.HTTPResponse{
					Method:      http.MethodGet,
					Path:        "/api",
					StatusCode:  w.Code,
					ContentType: w.Header().Get("Content-Type"),
					Body:        w.Body.Bytes(),
				}); err != nil {
					t.Fatalf("OpenAPI validation failed for GET /api: %v", err)
				}
			}
		})
	}

	if strings.Contains(logBuf.String(), srv.cfg.APIKey) {
		t.Fatalf("logs leaked API key: %s", logBuf.String())
	}
}

func TestURLBaseUIAndPanicRecovery(t *testing.T) {
	uiServed := false
	srv, _ := newTestServer(t, func(sc *ServerConfig, _ *bytes.Buffer) {
		sc.Config.URLBase = "/telecine"
		sc.UIHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			uiServed = true
			if r.URL.Path == "/panic" {
				panic("boom with " + sc.Config.APIKey)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ui"))
		})
	})

	// Non-/api UI route bypasses API key auth and strips URLBase.
	req := httptest.NewRequest(http.MethodGet, "/telecine/index.html", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !uiServed {
		t.Fatalf("expected UI handler 200, got %d (uiServed=%v)", rec.Code, uiServed)
	}

	// Unknown /api/v3 route returns JSON 404 (not UI handler).
	req404 := httptest.NewRequest(http.MethodGet, "/telecine/api/v3/doesnotexist", nil)
	req404.Header.Set("X-Api-Key", srv.cfg.APIKey)
	rec404 := httptest.NewRecorder()
	srv.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown /api/v3 route, got %d", rec404.Code)
	}

	// Panic recovery returns 500 JSON without leaking secrets.
	reqPanic := httptest.NewRequest(http.MethodGet, "/telecine/panic", nil)
	recPanic := httptest.NewRecorder()
	srv.ServeHTTP(recPanic, reqPanic)
	if recPanic.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on panic, got %d", recPanic.Code)
	}
	if strings.Contains(recPanic.Body.String(), srv.cfg.APIKey) {
		t.Fatalf("panic response leaked secret: %s", recPanic.Body.String())
	}
}

func TestEventsSSEStream(t *testing.T) {
	srv, _ := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v3/events", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	req.Header.Set("X-Api-Key", srv.cfg.APIKey)

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/v3/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	cmd := domain.NewCommand("RssSync", "{}", "RssSync", domain.CommandTriggerManual, 0, time.Now().UTC())
	cmd.ID = 7
	srv.eventBus.Publish(scheduler.Event{
		Type:     scheduler.EventCommand,
		Action:   scheduler.EventActionCreated,
		Resource: cmd,
	})

	reader := bufio.NewReader(resp.Body)
	var sawKeepalive, sawEvent, sawData bool
	for !sawKeepalive || !sawEvent || !sawData {
		line, rerr := reader.ReadString('\n')
		if rerr != nil {
			t.Fatalf("ReadString: %v (keepalive=%v event=%v data=%v)", rerr, sawKeepalive, sawEvent, sawData)
		}
		if strings.HasPrefix(line, ": keepalive") {
			sawKeepalive = true
		}
		if line == "event: command\n" {
			sawEvent = true
		}
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"commandName":"RssSync"`) {
			sawData = true
		}
	}
}

func TestResponseHelpersAndServerHelpers(t *testing.T) {
	srv, _ := newTestServer(t)
	ctx := context.Background()

	// ensureQualityDefinitions seeds defaults idempotently.
	defs1, err := srv.ensureQualityDefinitions(ctx)
	if err != nil {
		t.Fatalf("ensureQualityDefinitions: %v", err)
	}
	defs2, err := srv.ensureQualityDefinitions(ctx)
	if err != nil {
		t.Fatalf("ensureQualityDefinitions second call: %v", err)
	}
	if len(defs1) == 0 || len(defs1) != len(defs2) {
		t.Fatalf("unexpected seeded quality definitions counts: %d vs %d", len(defs1), len(defs2))
	}
	qMap, err := srv.loadQualityDefinitionsMap(ctx)
	if err != nil || len(qMap) != len(defs1) {
		t.Fatalf("loadQualityDefinitionsMap failed: err=%v len=%d", err, len(qMap))
	}

	builder, err := srv.currentNamingBuilder(ctx)
	if err != nil || builder == nil {
		t.Fatalf("currentNamingBuilder failed: err=%v", err)
	}

	// releaseCache put/get/evict.
	var releases []domain.ReleaseInfo
	for i := 1; i <= 5; i++ {
		releases = append(releases, domain.ReleaseInfo{
			GUID:      "guid-" + string(rune('a'+i)),
			Title:     "Example",
			IndexerID: int64(i),
		})
	}
	srv.cacheReleases(releases)
	if rel, ok := srv.lookupCachedRelease(1, "guid-b"); !ok || rel.IndexerID != 1 {
		t.Fatalf("lookupCachedRelease by indexer failed: %+v, %v", rel, ok)
	}
	if rel, ok := srv.lookupCachedRelease(0, "guid-c"); !ok || rel.IndexerID != 2 {
		t.Fatalf("lookupCachedRelease by guid only failed: %+v, %v", rel, ok)
	}

	// decodeJSON, parseIDParam, parsePagingParams, paginateSlice, writeValidationErrors, formatTimeSpan.
	var payload struct {
		Name  string `json:"name"`
		Extra string `json:"-"`
	}
	r := httptest.NewRequest(http.MethodPost, "/?page=2&pageSize=2&sortKey=date&sortDirection=asc", strings.NewReader(`{"name":"ok","unknownExtra":123}`))
	if err := decodeJSON(r, &payload); err != nil || payload.Name != "ok" {
		t.Fatalf("decodeJSON failed: %v %+v", err, payload)
	}
	r.SetPathValue("id", "42")
	if id, err := parseIDParam(r, "id"); err != nil || id != 42 {
		t.Fatalf("parseIDParam failed: %d, %v", id, err)
	}
	if _, err := parseIDParam(r, "missing"); err == nil {
		t.Fatal("expected error for missing path param")
	}

	pp := parsePagingParams(r)
	if pp.Page != 2 || pp.PageSize != 2 || pp.SortDirection != "ascending" {
		t.Fatalf("unexpected PagingParams: %+v", pp)
	}
	if normalizeSortDirection("desc") != "descending" || normalizeSortDirection("bad") != "default" {
		t.Fatal("unexpected normalizeSortDirection result")
	}
	paged := paginateSlice([]int{10, 20, 30, 40, 50}, pp)
	if paged.TotalRecords != 5 || len(paged.Records) != 2 || paged.Records[0] != 30 {
		t.Fatalf("unexpected paged result: %+v", paged)
	}
	emptyPage := paginateSlice([]int{10}, PagingParams{Page: 5, PageSize: 2, SortDirection: "default"})
	if emptyPage.Records == nil || len(emptyPage.Records) != 0 {
		t.Fatalf("expected non-nil empty Records slice: %+v", emptyPage.Records)
	}

	rec := httptest.NewRecorder()
	writeValidationErrors(rec, http.StatusBadRequest, []ValidationFailure{{
		PropertyName:   "apiKey",
		ErrorMessage:   "bad " + srv.cfg.APIKey,
		AttemptedValue: srv.cfg.APIKey,
	}}, srv.redactor)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), srv.cfg.APIKey) {
		t.Fatalf("writeValidationErrors failed or leaked secret: code=%d body=%s", rec.Code, rec.Body.String())
	}

	if got := formatTimeSpan(0); got != "00:00:00" {
		t.Fatalf("formatTimeSpan(0) = %q", got)
	}
	if got := formatTimeSpan(83*time.Second + 456*time.Millisecond); got != "00:01:23.4560000" {
		t.Fatalf("formatTimeSpan = %q", got)
	}
}

func TestDTOConversionsMatchOpenAPISchemas(t *testing.T) {
	spec := loadTestOpenAPISpec(t)
	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)

	mf := domain.MovieFile{
		ID:           11,
		MovieID:      1,
		RelativePath: "Inception (2010) Bluray-1080p.mkv",
		Path:         "/movies/Inception (2010)/Inception (2010) Bluray-1080p.mkv",
		Size:         5_000_000_000,
		DateAdded:    now,
		SceneName:    "Inception.2010.1080p.BluRay.x264-GROUP",
		ReleaseGroup: "GROUP",
		Quality:      domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()),
		Languages:    []domain.Language{domain.LanguageEnglish},
		MediaInfo: &domain.MediaInfo{
			SchemaRevision: 16,
			VideoFormat:    "h264",
			VideoCodecID:   "x264",
			VideoBitDepth:  8,
			VideoBitrate:   8000000,
			VideoHDRFormat: domain.HDRFormatHDR10,
			Resolution:     "1920x1080",
			RuntimeSeconds: 8880,
			VideoFPS:       23.976,
			AudioLanguages: []string{"eng"},
			Subtitles:      []string{"eng"},
			AudioStreams: []domain.AudioStream{
				{Language: "eng", Format: "dts", Profile: "DTS-HD MA", Channels: 6, ChannelPositions: "5.1"},
			},
			SubtitleStreams: []domain.SubtitleStream{
				{Language: "eng", Format: "subrip"},
			},
		},
	}

	cf := domain.CustomFormat{
		ID:                              1,
		Name:                            "x264",
		IncludeCustomFormatWhenRenaming: false,
		Specifications: []domain.CustomFormatSpecification{
			{Spec: domain.ReleaseTitleSpecification{Name: "x264", Pattern: "x264"}},
		},
	}

	movie := domain.Movie{
		ID:                  1,
		TMDBID:              27205,
		IMDbID:              "tt1375666",
		Title:               "Inception",
		OriginalTitle:       "Inception",
		SortTitle:           "inception",
		CleanTitle:          "inception",
		Year:                2010,
		Runtime:             148,
		Status:              domain.MovieStatusReleased,
		MinimumAvailability: domain.MovieStatusReleased,
		Monitored:           true,
		Path:                "/movies/Inception (2010)",
		RootFolderPath:      "/movies",
		QualityProfileID:    1,
		OriginalLanguage:    domain.LanguageEnglish,
		AddedAt:             now,
		Ratings: domain.Ratings{
			TMDB: &domain.Rating{Votes: 1000, Value: 8.8, Type: domain.RatingTypeUser},
		},
	}

	movieRes := movieToResource(movie, &mf, []domain.CustomFormat{cf}, 100, false, now)
	qpRes := qualityProfileToResource(domain.QualityProfile{
		ID:             1,
		Name:           "HD-1080p",
		UpgradeAllowed: true,
		Cutoff:         domain.QualityBluray1080p.ID,
		Items: []domain.QualityProfileItem{
			{Quality: &domain.QualityBluray1080p, Allowed: true},
			{
				ID:      1000,
				Name:    "WEB 1080p",
				Allowed: true,
				Items: []domain.QualityProfileItem{
					{Quality: &domain.QualityWEBDL1080p, Allowed: true},
				},
			},
		},
		FormatItems: []domain.ProfileFormatItem{{FormatID: 1, Score: 100}},
		Language:    domain.LanguageEnglish,
	}, map[int64]string{1: "x264"})

	histRes := historyToResource(domain.HistoryEvent{
		ID:          5,
		MovieID:     &movie.ID,
		SourceTitle: mf.SceneName,
		Quality:     mf.Quality,
		Languages:   mf.Languages,
		EventType:   domain.HistoryEventImported,
		DownloadID:  "dl-1",
		Data:        map[string]string{"droppedPath": "/dl/x"},
		Date:        now,
	}, &movieRes, []domain.CustomFormat{cf}, 100, false)

	blkRes := blocklistToResource(domain.BlocklistItem{
		ID:          6,
		MovieID:     movie.ID,
		SourceTitle: mf.SceneName,
		Quality:     mf.Quality,
		Languages:   mf.Languages,
		Protocol:    domain.ProtocolTorrent,
		Indexer:     "Prowlarr",
		Message:     "bad",
		Date:        now,
	}, &movieRes, []domain.CustomFormat{cf})

	td := domain.NewTrackedDownload("dl-1", 1, mf.SceneName, domain.ProtocolTorrent, now)
	td.MovieID = &movie.ID
	td.Quality = &mf.Quality
	td.Indexer = "Prowlarr"
	td.Size = mf.Size
	queueRes := trackedDownloadToQueueResource(td, &movieRes, "qBittorrent", true, []domain.CustomFormat{cf}, 100, mf.Languages, now)

	cmd := domain.NewCommand("RssSync", "{}", "RssSync", domain.CommandTriggerManual, 0, now)
	cmd.ID = 9
	_ = cmd.Start(now)
	_ = cmd.Complete(now.Add(2*time.Second), "done")
	cmdRes := commandToResource(cmd)

	checks := []struct {
		path string
		body any
	}{
		{"/api/v3/movie/1", movieRes},
		{"/api/v3/moviefile/11", movieRes.MovieFile},
		{"/api/v3/customformat/1", customFormatToResource(cf)},
		{"/api/v3/qualityprofile/1", qpRes},
		{"/api/v3/history", PagingResource[HistoryResource]{Page: 1, PageSize: 20, SortKey: "date", SortDirection: "descending", TotalRecords: 1, Records: []HistoryResource{histRes}}},
		{"/api/v3/blocklist", PagingResource[BlocklistResource]{Page: 1, PageSize: 20, SortKey: "date", SortDirection: "descending", TotalRecords: 1, Records: []BlocklistResource{blkRes}}},
		{"/api/v3/queue", PagingResource[QueueResource]{Page: 1, PageSize: 20, SortKey: "timeleft", SortDirection: "ascending", TotalRecords: 1, Records: []QueueResource{queueRes}}},
		{"/api/v3/command/9", cmdRes},
		{"/api/v3/indexer/schema", indexerSchemaResources()},
		{"/api/v3/downloadclient/schema", downloadClientSchemaResources()},
		{"/api/v3/notification/schema", notificationSchemaResources()},
		{"/api/v3/customformat/schema", customFormatSchemaResources()},
	}

	for _, chk := range checks {
		data, err := json.Marshal(chk.body)
		if err != nil {
			t.Fatalf("marshal %s: %v", chk.path, err)
		}
		if spec != nil {
			if err := spec.ValidateResponse(openapicheck.HTTPResponse{
				Method:      http.MethodGet,
				Path:        chk.path,
				StatusCode:  http.StatusOK,
				ContentType: "application/json",
				Body:        data,
			}); err != nil {
				t.Fatalf("OpenAPI validation failed for %s: %v\nbody=%s", chk.path, err, string(data))
			}
		}
	}
}

func TestThingiProviderRoundTripsAndSecretMasking(t *testing.T) {
	// Indexers: Torznab & Newznab
	torznabRes := indexerToResource(domain.IndexerConfig{
		ID:                      1,
		Kind:                    domain.IndexerKindTorznab,
		Name:                    "Prowlarr",
		Enabled:                 true,
		EnableRSS:               true,
		EnableAutomaticSearch:   true,
		EnableInteractiveSearch: true,
		Priority:                25,
		Settings: domain.TorznabSettings{
			BaseURL:        "https://indexer.example.com",
			APIPath:        "/api",
			APIKey:         "super-secret-indexer-key",
			Categories:     []int{2000, 2040},
			MinimumSeeders: 2,
		},
	})
	if got := findFieldValue(t, torznabRes.Fields, "apiKey"); got != maskedSecret {
		t.Fatalf("expected masked apiKey, got %v", got)
	}
	existingIdx := domain.IndexerConfig{
		ID:   1,
		Kind: domain.IndexerKindTorznab,
		Settings: domain.TorznabSettings{
			APIKey: "super-secret-indexer-key",
		},
	}
	parsedIdx, err := indexerFromResource(torznabRes, &existingIdx)
	if err != nil {
		t.Fatalf("indexerFromResource: %v", err)
	}
	if ts, ok := parsedIdx.Settings.(domain.TorznabSettings); !ok || ts.APIKey != "super-secret-indexer-key" {
		t.Fatalf("expected existing indexer APIKey to be preserved, got %+v", parsedIdx.Settings)
	}

	newznabRes := indexerToResource(domain.IndexerConfig{
		ID:                      2,
		Kind:                    domain.IndexerKindNewznab,
		Name:                    "NZBGeek",
		Enabled:                 true,
		EnableRSS:               true,
		EnableAutomaticSearch:   true,
		EnableInteractiveSearch: true,
		Settings: domain.NewznabSettings{
			BaseURL:    "https://api.nzbgeek.info",
			APIPath:    "/api",
			APIKey:     "geek-key",
			Categories: []int{2000},
		},
	})
	if _, err := indexerFromResource(newznabRes, nil); err != nil {
		t.Fatalf("newznab indexerFromResource: %v", err)
	}

	// Download clients: all 6 implementations
	dlConfigs := []domain.DownloadClientConfig{
		{ID: 1, Kind: domain.DownloadClientKindQBittorrent, Name: "qBit", Enabled: true, Priority: 1, Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Password: "pw1", Category: "radarr"}},
		{ID: 2, Kind: domain.DownloadClientKindTransmission, Name: "Trans", Enabled: true, Priority: 1, Settings: domain.TransmissionSettings{Host: "localhost", Port: 9091, URLBase: "/transmission/", Password: "pw2", Category: "radarr"}},
		{ID: 3, Kind: domain.DownloadClientKindSABnzbd, Name: "SAB", Enabled: true, Priority: 1, Settings: domain.SABnzbdSettings{Host: "localhost", Port: 8080, APIKey: "sabkey", Category: "movies"}},
		{ID: 4, Kind: domain.DownloadClientKindNZBGet, Name: "NZBGet", Enabled: true, Priority: 1, Settings: domain.NZBGetSettings{Host: "localhost", Port: 6789, Username: "u", Password: "pw4", Category: "Movies"}},
		{ID: 5, Kind: domain.DownloadClientKindBlackhole, Name: "TBlackhole", Enabled: true, Priority: 1, Settings: domain.BlackholeSettings{Protocol: domain.ProtocolTorrent, Folder: "/tmp/torrents", MagnetFileExtension: ".magnet"}},
		{ID: 6, Kind: domain.DownloadClientKindBlackhole, Name: "UBlackhole", Enabled: true, Priority: 1, Settings: domain.BlackholeSettings{Protocol: domain.ProtocolUsenet, Folder: "/tmp/nzbs", WatchFolder: "/tmp/watch"}},
	}
	for _, dc := range dlConfigs {
		res := downloadClientToResource(dc)
		dcCopy := dc
		got, err := downloadClientFromResource(res, &dcCopy)
		if err != nil {
			t.Fatalf("downloadClientFromResource(%s): %v", dc.Name, err)
		}
		if got.Kind != dc.Kind {
			t.Fatalf("kind mismatch for %s: %s != %s", dc.Name, got.Kind, dc.Kind)
		}
	}

	// Notifications: all 6 implementations
	notifConfigs := []domain.NotificationConfig{
		{ID: 1, Kind: domain.NotificationKindWebhook, Name: "WH", Triggers: domain.NotificationTriggers{OnGrab: true}, Settings: domain.WebhookSettings{URL: "https://example.com/hook", Method: "POST", Password: "sec"}},
		{ID: 2, Kind: domain.NotificationKindDiscord, Name: "DC", Triggers: domain.NotificationTriggers{OnDownload: true}, Settings: domain.DiscordSettings{WebhookURL: "https://discord.com/api/webhooks/1/2"}},
		{ID: 3, Kind: domain.NotificationKindApprise, Name: "AP", Triggers: domain.NotificationTriggers{OnGrab: true}, Settings: domain.AppriseSettings{ServerURL: "https://apprise.example.com", ConfigurationKey: "radarr", NotificationType: "info", AuthPassword: "apw"}},
		{ID: 4, Kind: domain.NotificationKindPlex, Name: "PX", Triggers: domain.NotificationTriggers{OnDownload: true}, Settings: domain.PlexSettings{Host: "localhost", Port: 32400, AuthToken: "plextok", UpdateLibrary: true}},
		{ID: 5, Kind: domain.NotificationKindJellyfin, Name: "JF", Triggers: domain.NotificationTriggers{OnDownload: true}, Settings: domain.JellyfinSettings{Host: "localhost", Port: 8096, APIKey: "jfkey", UpdateLibrary: true}},
		{ID: 6, Kind: domain.NotificationKindCustomScript, Name: "CS", Triggers: domain.NotificationTriggers{OnGrab: true}, Settings: domain.CustomScriptSettings{Path: "/usr/local/bin/notify.sh"}},
	}
	for _, nc := range notifConfigs {
		res := notificationToResource(nc)
		ncCopy := nc
		got, err := notificationFromResource(res, &ncCopy)
		if err != nil {
			t.Fatalf("notificationFromResource(%s): %v", nc.Name, err)
		}
		if got.Kind != nc.Kind || !got.Enabled {
			t.Fatalf("notification roundtrip mismatch for %s: %+v", nc.Name, got)
		}
	}

	// Custom Format Specifications: all 10 implementations
	specs := []domain.CustomFormatSpec{
		domain.ReleaseTitleSpecification{Name: "title", Pattern: "x264"},
		domain.EditionSpecification{Name: "ed", Pattern: "Extended"},
		domain.LanguageSpecification{Name: "lang", LanguageID: domain.LanguageEnglish.ID, ExceptLanguage: true},
		domain.IndexerFlagSpecification{Name: "flag", Flag: domain.IndexerFlagGFreeleech},
		domain.SourceSpecification{Name: "src", Source: domain.QualitySourceBluray},
		domain.ResolutionSpecification{Name: "res", Resolution: 1080},
		domain.QualityModifierSpecification{Name: "mod", Modifier: domain.QualityModifierRemux},
		domain.SizeSpecification{Name: "sz", Min: 1.5, Max: 10.5},
		domain.ReleaseGroupSpecification{Name: "grp", Pattern: "^GROUP$"},
		domain.YearSpecification{Name: "yr", Min: 2000, Max: 2026},
	}
	for _, sp := range specs {
		schema := customFormatSpecToSchema(sp)
		got, err := customFormatSpecFromSchema(schema)
		if err != nil {
			t.Fatalf("customFormatSpecFromSchema(%s): %v", sp.SpecType(), err)
		}
		if got.SpecType() != sp.SpecType() {
			t.Fatalf("spec type mismatch: %s != %s", got.SpecType(), sp.SpecType())
		}
	}

	// Invalid provider returns ProviderValidationError.
	_, err = indexerFromResource(IndexerResource{Name: "bad", Implementation: "Torznab", Fields: []FieldResource{{Name: "baseUrl", Value: "not-a-url"}}}, nil)
	var pve *ProviderValidationError
	if !errors.As(err, &pve) {
		t.Fatalf("expected ProviderValidationError, got %v", err)
	}
}

func findFieldValue(t *testing.T, fields []FieldResource, name string) any {
	t.Helper()
	for _, f := range fields {
		if f.Name == name {
			return f.Value
		}
	}
	t.Fatalf("field %q not found", name)
	return nil
}

var _ = io.EOF
