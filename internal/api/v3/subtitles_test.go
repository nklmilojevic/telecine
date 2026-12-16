package v3

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/bazarrimport"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

func TestSubtitleAPIRoutes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	subSvc := subtitle.NewService(st, nil, nil, nil)
	if err := subSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}

	cfg := config.Default()
	cfg.APIKey = "test-subtitle-api-key"
	srv, err := NewServer(ServerConfig{
		Config:    &cfg,
		Store:     st,
		Subtitles: subSvc,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	reqJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// GET /api/v3/subtitles/languages
	rec := reqJSON(http.MethodGet, "/api/v3/subtitles/languages", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("languages status=%d body=%s", rec.Code, rec.Body.String())
	}
	var langs []subtitle.LanguageInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &langs); err != nil || len(langs) < 20 {
		t.Fatalf("unexpected languages response: len=%d err=%v", len(langs), err)
	}

	// GET/PUT /api/v3/subtitles/config
	rec = reqJSON(http.MethodGet, "/api/v3/subtitles/config", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("config get status=%d", rec.Code)
	}
	var subCfg subtitle.Settings
	if err := json.Unmarshal(rec.Body.Bytes(), &subCfg); err != nil {
		t.Fatal(err)
	}
	subCfg.MinScoreMovie = 65
	rec = reqJSON(http.MethodPut, "/api/v3/subtitles/config", subCfg)
	if rec.Code != http.StatusOK {
		t.Fatalf("config put status=%d body=%s", rec.Code, rec.Body.String())
	}

	// POST /api/v3/subtitles/profile
	rec = reqJSON(http.MethodPost, "/api/v3/subtitles/profile", subtitle.Profile{
		Name: "English + Serbian",
		Items: []subtitle.LanguageItem{
			{Code2: "en"},
			{Code2: "sr"},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("profile create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created subtitle.Profile
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID <= 0 {
		t.Fatalf("unexpected created profile: %+v err=%v", created, err)
	}

	// GET/PUT /api/v3/subtitles/provider
	rec = reqJSON(http.MethodGet, "/api/v3/subtitles/provider", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("providers list status=%d", rec.Code)
	}
	var providers []subtitle.ProviderConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &providers); err != nil || len(providers) != 3 {
		t.Fatalf("expected 3 seeded providers, got %d err=%v", len(providers), err)
	}

	// Update OpenSubtitles provider and verify secret masking in response.
	rec = reqJSON(http.MethodPut, "/api/v3/subtitles/provider/opensubtitlescom", map[string]any{
		"enabled":  true,
		"priority": 1,
		"settings": map[string]any{
			"apiKey":   "raw-api-key-value",
			"username": "alice",
			"password": "raw-password-value",
			"useHash":  true,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("provider update status=%d body=%s", rec.Code, rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("raw-api-key-value")) || bytes.Contains(rec.Body.Bytes(), []byte("raw-password-value")) {
		t.Fatalf("secrets leaked in provider response: %s", rec.Body.String())
	}

	// GET /api/v3/subtitles/wanted, history, blocklist
	for _, ep := range []string{"/api/v3/subtitles/wanted", "/api/v3/subtitles/history", "/api/v3/subtitles/blocklist"} {
		rec = reqJSON(http.MethodGet, ep, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", ep, rec.Code, rec.Body.String())
		}
	}

	// GET /api/v3/subtitles/history clamps pageSize to 200 (matching ListHistory).
	rec = reqJSON(http.MethodGet, "/api/v3/subtitles/history?page=1&pageSize=500", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("history clamp status=%d body=%s", rec.Code, rec.Body.String())
	}
	var histResp struct {
		Page     int `json:"page"`
		PageSize int `json:"pageSize"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &histResp); err != nil {
		t.Fatalf("decode history response: %v", err)
	}
	if histResp.Page != 1 || histResp.PageSize != 200 {
		t.Fatalf("expected clamped page=1 pageSize=200, got page=%d pageSize=%d", histResp.Page, histResp.PageSize)
	}

	// DELETE created profile
	rec = reqJSON(http.MethodDelete, "/api/v3/subtitles/profile/"+strconv.FormatInt(created.ID, 10), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("profile delete status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestBazarrMigrationEndpoint(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	subSvc := subtitle.NewService(st, nil, nil, nil)
	if err := subSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}

	cfg := config.Default()
	cfg.APIKey = "test-bazarr-mig-key"
	srv, err := NewServer(ServerConfig{
		Config:    &cfg,
		Store:     st,
		Subtitles: subSvc,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Build a minimal valid Bazarr backup zip containing config.yaml.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	zf, err := zw.Create("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zf.Write([]byte("general:\n  enabled_providers:\n    - gestdown\n    - tvsubtitles\n  minimum_score: 78\n  minimum_score_movie: 72\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "bazarr_backup_v1.6.2.zip")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(zipBuf.Bytes())
	_ = mw.WriteField("dryRun", "false")
	_ = mw.WriteField("includeHistory", "true")
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v3/migration/bazarr", &body)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v3/migration/bazarr status=%d body=%s", rec.Code, rec.Body.String())
	}

	var rep bazarrimport.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if rep.Counts.Settings.Updated != 1 || rep.Counts.Providers.Total != 3 {
		t.Fatalf("unexpected bazarr migration report: %+v", rep)
	}
	gotCfg, err := subSvc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gotCfg.MinScoreEpisode != 78 || gotCfg.MinScoreMovie != 72 {
		t.Fatalf("expected imported scores 72/78, got %+v", gotCfg)
	}

	// Unrelated ZIP (no bazarr.db or config.yaml) must return HTTP 400 (not 500).
	var badZip bytes.Buffer
	bzw := zip.NewWriter(&badZip)
	bf, _ := bzw.Create("readme.txt")
	_, _ = bf.Write([]byte("not a bazarr backup"))
	_ = bzw.Close()

	var badBody bytes.Buffer
	bmw := multipart.NewWriter(&badBody)
	bfw, _ := bmw.CreateFormFile("file", "unrelated.zip")
	_, _ = bfw.Write(badZip.Bytes())
	_ = bmw.Close()

	badReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/bazarr", &badBody)
	badReq.Header.Set("X-Api-Key", cfg.APIKey)
	badReq.Header.Set("Content-Type", bmw.FormDataContentType())
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for unrelated zip, got %d body=%s", badRec.Code, badRec.Body.String())
	}

	// Compressed oversized config.yaml (>4 MiB uncompressed) must return HTTP 400 (not 500).
	var bigZip bytes.Buffer
	bigZW := zip.NewWriter(&bigZip)
	bigF, _ := bigZW.Create("config.yaml")
	_, _ = bigF.Write([]byte("general:\n  minimum_score: 70\n# " + strings.Repeat("A", (4<<20)+64) + "\n"))
	_ = bigZW.Close()

	var bigBody bytes.Buffer
	bigMW := multipart.NewWriter(&bigBody)
	bigFW, _ := bigMW.CreateFormFile("file", "oversized.zip")
	_, _ = bigFW.Write(bigZip.Bytes())
	_ = bigMW.Close()

	bigReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/bazarr", &bigBody)
	bigReq.Header.Set("X-Api-Key", cfg.APIKey)
	bigReq.Header.Set("Content-Type", bigMW.FormDataContentType())
	bigRec := httptest.NewRecorder()
	srv.ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for oversized zip entry, got %d body=%s", bigRec.Code, bigRec.Body.String())
	}

	// Rejected live Bazarr API key (upstream 401) must return HTTP 400 (not 500).
	rejectBazarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer rejectBazarr.Close()

	livePayload := fmt.Sprintf(`{"url":%q,"apiKey":"wrong-key","dryRun":true}`, rejectBazarr.URL)
	liveReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/bazarr", strings.NewReader(livePayload))
	liveReq.Header.Set("X-Api-Key", cfg.APIKey)
	liveReq.Header.Set("Content-Type", "application/json")
	liveRec := httptest.NewRecorder()
	srv.ServeHTTP(liveRec, liveReq)
	if liveRec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for rejected live Bazarr API key, got %d body=%s", liveRec.Code, liveRec.Body.String())
	}

	// Valid ZIP containing non-SQLite bytes as bazarr.db must return HTTP 400 (not 500).
	var corruptZip bytes.Buffer
	czw := zip.NewWriter(&corruptZip)
	cf, _ := czw.Create("bazarr.db")
	_, _ = cf.Write([]byte("this is definitely not a sqlite database file"))
	_ = czw.Close()

	var corruptBody bytes.Buffer
	cmw := multipart.NewWriter(&corruptBody)
	cfw, _ := cmw.CreateFormFile("file", "corrupt.zip")
	_, _ = cfw.Write(corruptZip.Bytes())
	_ = cmw.Close()

	corruptReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/bazarr", &corruptBody)
	corruptReq.Header.Set("X-Api-Key", cfg.APIKey)
	corruptReq.Header.Set("Content-Type", cmw.FormDataContentType())
	corruptRec := httptest.NewRecorder()
	srv.ServeHTTP(corruptRec, corruptReq)
	if corruptRec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for non-SQLite bazarr.db entry, got %d body=%s", corruptRec.Code, corruptRec.Body.String())
	}

	// Non-UTC sourceTimezone must be forwarded through multipart upload and rejected if invalid.
	var tzBody bytes.Buffer
	tzMW := multipart.NewWriter(&tzBody)
	tzFW, _ := tzMW.CreateFormFile("file", "bazarr_tz.zip")
	_, _ = tzFW.Write(zipBuf.Bytes())
	_ = tzMW.WriteField("dryRun", "true")
	_ = tzMW.WriteField("sourceTimezone", "America/New_York")
	_ = tzMW.Close()

	tzReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/bazarr", &tzBody)
	tzReq.Header.Set("X-Api-Key", cfg.APIKey)
	tzReq.Header.Set("Content-Type", tzMW.FormDataContentType())
	tzRec := httptest.NewRecorder()
	srv.ServeHTTP(tzRec, tzReq)
	if tzRec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for valid sourceTimezone, got %d body=%s", tzRec.Code, tzRec.Body.String())
	}

	var badTZBody bytes.Buffer
	badTZMW := multipart.NewWriter(&badTZBody)
	badTZFW, _ := badTZMW.CreateFormFile("file", "bazarr_bad_tz.zip")
	_, _ = badTZFW.Write(zipBuf.Bytes())
	_ = badTZMW.WriteField("dryRun", "true")
	_ = badTZMW.WriteField("sourceTimezone", "Invalid/Zone")
	_ = badTZMW.Close()

	badTZReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/bazarr", &badTZBody)
	badTZReq.Header.Set("X-Api-Key", cfg.APIKey)
	badTZReq.Header.Set("Content-Type", badTZMW.FormDataContentType())
	badTZRec := httptest.NewRecorder()
	srv.ServeHTTP(badTZRec, badTZReq)
	if badTZRec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for invalid sourceTimezone, got %d body=%s", badTZRec.Code, badTZRec.Body.String())
	}
}

func TestSubtitlePaginationEndpoints(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	subSvc := subtitle.NewService(st, nil, nil, nil)
	if err := subSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}

	// Seed 3 movies with media files and no sidecar subtitles so all 3 appear in Wanted.
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD-1080p", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	mediaRoot := filepath.Join(tmpDir, "movies")
	for i := 1; i <= 3; i++ {
		movieDir := filepath.Join(mediaRoot, fmt.Sprintf("Movie %d", i))
		if err := os.MkdirAll(movieDir, 0o755); err != nil {
			t.Fatal(err)
		}
		videoPath := filepath.Join(movieDir, fmt.Sprintf("movie-%d.mkv", i))
		if err := os.WriteFile(videoPath, []byte("fake"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: int64(9000 + i), ImdbID: fmt.Sprintf("tt000900%d", i),
			Title: fmt.Sprintf("Movie %d", i), OriginalTitle: fmt.Sprintf("Movie %d", i),
			SortTitle: fmt.Sprintf("movie %d", i), CleanTitle: fmt.Sprintf("movie%d", i),
			Year: 2020 + int64(i), Status: "released", MinimumAvailability: "released",
			Monitored: 1, Path: movieDir, RootFolderPath: mediaRoot,
			QualityProfileID: qp.ID, OriginalLanguageID: 1,
			GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`,
			AddedAt: time.Now().UTC().Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID: m.ID, RelativePath: fmt.Sprintf("movie-%d.mkv", i), Path: videoPath,
			Size: 4, DateAdded: time.Now().UTC().Format(time.RFC3339),
			QualityJson: `{}`, LanguagesJson: `[]`, MediaInfoJson: sql.NullString{String: `{}`, Valid: true},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed 5 subtitle history entries and 5 subtitle blocklist entries.
	baseTS := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= 5; i++ {
		ts := baseTS.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		if _, err := st.WriteQueries().CreateSubtitleHistory(ctx, sqlc.CreateSubtitleHistoryParams{
			MediaType: "movie", Action: "downloaded", Provider: "opensubtitlescom",
			Language: "en", Score: float64(80 + i),
			SubtitlePath: fmt.Sprintf("/subs/m-%d.en.srt", i),
			Description:  fmt.Sprintf("History item %d", i),
			CreatedAt:    ts,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriteQueries().CreateSubtitleBlocklist(ctx, sqlc.CreateSubtitleBlocklistParams{
			MediaType: "movie", Provider: "opensubtitlescom",
			ProviderSubID: fmt.Sprintf("sub-%d", i), Language: "en", CreatedAt: ts,
		}); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	cfg.APIKey = "test-sub-page-key"
	srv, err := NewServer(ServerConfig{
		Config:    &cfg,
		Store:     st,
		Subtitles: subSvc,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	doGET := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Wanted: unpaginated backward-compatible array + paginated object + invalid param 400
	if rec := doGET("/api/v3/subtitles/wanted"); rec.Code != http.StatusOK {
		t.Fatalf("unpaginated wanted status=%d body=%s", rec.Code, rec.Body.String())
	} else {
		var list []subtitle.WantedItem
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 3 {
			t.Fatalf("expected 3 wanted items array, err=%v len=%d", err, len(list))
		}
	}
	for _, tc := range []struct {
		url        string
		wantPage   int
		wantSize   int
		wantTitles []string
		wantTot    int
	}{
		{"/api/v3/subtitles/wanted?page=1&pageSize=2", 1, 2, []string{"Movie 1", "Movie 2"}, 3},
		{"/api/v3/subtitles/wanted?page=2&pageSize=2", 2, 2, []string{"Movie 3"}, 3},
		{"/api/v3/subtitles/wanted?page=99&pageSize=2", 99, 2, []string{}, 3},
		{"/api/v3/subtitles/wanted?page=9223372036854775807&pageSize=2", 9223372036854775807, 2, []string{}, 3},
		{"/api/v3/subtitles/wanted?page=1&pageSize=500", 1, subtitle.MaxPageSize, []string{"Movie 1", "Movie 2", "Movie 3"}, 3},
	} {
		rec := doGET(tc.url)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", tc.url, rec.Code, rec.Body.String())
		}
		var page struct {
			Page         int                   `json:"page"`
			PageSize     int                   `json:"pageSize"`
			TotalRecords int                   `json:"totalRecords"`
			Records      []subtitle.WantedItem `json:"records"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode %s: %v", tc.url, err)
		}
		if page.Page != tc.wantPage || page.PageSize != tc.wantSize || page.TotalRecords != tc.wantTot || len(page.Records) != len(tc.wantTitles) {
			t.Fatalf("GET %s got %+v, want page=%d size=%d titles=%v total=%d", tc.url, page, tc.wantPage, tc.wantSize, tc.wantTitles, tc.wantTot)
		}
		for i, wantTitle := range tc.wantTitles {
			if page.Records[i].Title != wantTitle {
				t.Fatalf("GET %s record[%d].Title = %q, want %q", tc.url, i, page.Records[i].Title, wantTitle)
			}
		}
	}

	// Verify Wanted snapshot reuse across consecutive pages and forced refresh after external sidecar edit.
	if err := os.WriteFile(filepath.Join(mediaRoot, "Movie 1", "movie-1.en.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Cached page 1 still reflects cached 3-item snapshot until refresh=true.
	cachedRec := doGET("/api/v3/subtitles/wanted?page=1&pageSize=2")
	var cachedPage struct {
		TotalRecords int `json:"totalRecords"`
	}
	_ = json.Unmarshal(cachedRec.Body.Bytes(), &cachedPage)
	if cachedPage.TotalRecords != 3 {
		t.Fatalf("expected cached Wanted page to reuse snapshot (total=3), got %d", cachedPage.TotalRecords)
	}
	// Explicit refresh=true rescans disk and sees only 2 remaining wanted movies.
	freshRec := doGET("/api/v3/subtitles/wanted?page=1&pageSize=2&refresh=true")
	var freshPage struct {
		TotalRecords int                   `json:"totalRecords"`
		Records      []subtitle.WantedItem `json:"records"`
	}
	_ = json.Unmarshal(freshRec.Body.Bytes(), &freshPage)
	if freshPage.TotalRecords != 2 || len(freshPage.Records) != 2 || freshPage.Records[0].Title != "Movie 2" {
		t.Fatalf("expected refresh=true to rescan disk (total=2 starting with Movie 2), got %+v", freshPage)
	}

	// 2. History: paginated pages with exact descending order, clamped pageSize, overflow guard
	for _, tc := range []struct {
		url       string
		wantPage  int
		wantSize  int
		wantDescs []string
		wantTot   int64
	}{
		{"/api/v3/subtitles/history?page=1&pageSize=2", 1, 2, []string{"History item 5", "History item 4"}, 5},
		{"/api/v3/subtitles/history?page=2&pageSize=2", 2, 2, []string{"History item 3", "History item 2"}, 5},
		{"/api/v3/subtitles/history?page=3&pageSize=2", 3, 2, []string{"History item 1"}, 5},
		{"/api/v3/subtitles/history?page=10&pageSize=2", 10, 2, []string{}, 5},
		{"/api/v3/subtitles/history?page=9223372036854775807&pageSize=2", 9223372036854775807, 2, []string{}, 5},
		{"/api/v3/subtitles/history?page=1&pageSize=999", 1, subtitle.MaxPageSize, []string{"History item 5", "History item 4", "History item 3", "History item 2", "History item 1"}, 5},
	} {
		rec := doGET(tc.url)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", tc.url, rec.Code, rec.Body.String())
		}
		var page struct {
			Page         int                    `json:"page"`
			PageSize     int                    `json:"pageSize"`
			TotalRecords int64                  `json:"totalRecords"`
			Records      []subtitle.HistoryItem `json:"records"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode %s: %v", tc.url, err)
		}
		if page.Records == nil || page.Page != tc.wantPage || page.PageSize != tc.wantSize || page.TotalRecords != tc.wantTot || len(page.Records) != len(tc.wantDescs) {
			t.Fatalf("GET %s got %+v, want page=%d size=%d descs=%v total=%d", tc.url, page, tc.wantPage, tc.wantSize, tc.wantDescs, tc.wantTot)
		}
		for i, wantDesc := range tc.wantDescs {
			if page.Records[i].Description != wantDesc {
				t.Fatalf("GET %s record[%d].Description = %q, want %q", tc.url, i, page.Records[i].Description, wantDesc)
			}
		}
	}

	// 3. Blocklist: unpaginated backward-compatible array + paginated object with exact descending order + overflow guard
	if rec := doGET("/api/v3/subtitles/blocklist"); rec.Code != http.StatusOK {
		t.Fatalf("unpaginated blocklist status=%d body=%s", rec.Code, rec.Body.String())
	} else {
		var list []subtitle.BlocklistItem
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 5 {
			t.Fatalf("expected 5 blocklist items array, err=%v len=%d", err, len(list))
		}
	}
	for _, tc := range []struct {
		url        string
		wantPage   int
		wantSize   int
		wantSubIDs []string
		wantTot    int64
	}{
		{"/api/v3/subtitles/blocklist?page=1&pageSize=2", 1, 2, []string{"sub-5", "sub-4"}, 5},
		{"/api/v3/subtitles/blocklist?page=2&pageSize=2", 2, 2, []string{"sub-3", "sub-2"}, 5},
		{"/api/v3/subtitles/blocklist?page=3&pageSize=2", 3, 2, []string{"sub-1"}, 5},
		{"/api/v3/subtitles/blocklist?page=8&pageSize=2", 8, 2, []string{}, 5},
		{"/api/v3/subtitles/blocklist?page=9223372036854775807&pageSize=2", 9223372036854775807, 2, []string{}, 5},
	} {
		rec := doGET(tc.url)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", tc.url, rec.Code, rec.Body.String())
		}
		var page struct {
			Page         int                      `json:"page"`
			PageSize     int                      `json:"pageSize"`
			TotalRecords int64                    `json:"totalRecords"`
			Records      []subtitle.BlocklistItem `json:"records"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode %s: %v", tc.url, err)
		}
		if page.Records == nil || page.Page != tc.wantPage || page.PageSize != tc.wantSize || page.TotalRecords != tc.wantTot || len(page.Records) != len(tc.wantSubIDs) {
			t.Fatalf("GET %s got %+v, want page=%d size=%d subIDs=%v total=%d", tc.url, page, tc.wantPage, tc.wantSize, tc.wantSubIDs, tc.wantTot)
		}
		for i, wantID := range tc.wantSubIDs {
			if page.Records[i].ProviderSubID != wantID {
				t.Fatalf("GET %s record[%d].ProviderSubID = %q, want %q", tc.url, i, page.Records[i].ProviderSubID, wantID)
			}
		}
	}

	// 4. Invalid, blank, whitespace-only, and malformed-escape paging parameters return HTTP 400 across all 3 endpoints
	for _, bad := range []string{
		"/api/v3/subtitles/wanted?page=0",
		"/api/v3/subtitles/wanted?page=",
		"/api/v3/subtitles/wanted?page=%zz",
		"/api/v3/subtitles/wanted?pageSize=%20",
		"/api/v3/subtitles/wanted?pageSize=abc",
		"/api/v3/subtitles/history?page=-1",
		"/api/v3/subtitles/history?page=",
		"/api/v3/subtitles/history?pageSize=0",
		"/api/v3/subtitles/history?pageSize=%20",
		"/api/v3/subtitles/blocklist?page=notanint",
		"/api/v3/subtitles/blocklist?page=%zz",
		"/api/v3/subtitles/blocklist?pageSize=-5",
		"/api/v3/subtitles/blocklist?pageSize=",
	} {
		if rec := doGET(bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s expected HTTP 400, got %d body=%s", bad, rec.Code, rec.Body.String())
		}
	}
}

func TestWriteSubtitleErrMapsWrappedStaleMediaFileToConflict(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	(&Server{}).writeSubtitleErr(rec, fmt.Errorf("download did not finish: %w", subtitle.ErrStaleMediaFile))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale subtitle download status = %d, want %d", rec.Code, http.StatusConflict)
	}
}
