package v3

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/bazarrimport"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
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
