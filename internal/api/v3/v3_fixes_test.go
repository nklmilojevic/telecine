package v3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

func TestHostConfigLiveAPIKeyAuthMethodAndSecretRedaction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.APIKey = "initial-live-key-1234567890"
	cfg.AuthMethod = config.AuthMethodForms
	if err := config.SaveAPIKey(cfgPath, cfg, cfg.APIKey); err != nil {
		t.Fatalf("SaveAPIKey seed: %v", err)
	}

	redactor := config.NewRedactor(cfg.Secrets()...)
	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
		Redactor:   redactor,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1) defaultHostConfig reflects live auth method (forms).
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq.Header.Set("X-Api-Key", cfg.APIKey)
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/config/host status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var hostCfg HostConfigResource
	if err := json.Unmarshal(getRec.Body.Bytes(), &hostCfg); err != nil {
		t.Fatalf("decode hostCfg: %v", err)
	}
	if hostCfg.AuthenticationMethod != config.AuthMethodForms {
		t.Fatalf("default authenticationMethod=%q, want %q", hostCfg.AuthenticationMethod, config.AuthMethodForms)
	}
	if hostCfg.APIKey != cfg.APIKey {
		t.Fatalf("apiKey=%q, want %q", hostCfg.APIKey, cfg.APIKey)
	}

	// 2) Even if stored DB setting contains a stale apiKey and stale authenticationMethod,
	// GET returns live s.currentAPIKey() and live CurrentAuthState().Method.
	stale := hostCfg
	stale.APIKey = "stale-db-key-should-not-win"
	stale.AuthenticationMethod = config.AuthMethodNone
	if err := srv.saveSettingJSON(ctx, settingKeyHost, stale); err != nil {
		t.Fatalf("saveSettingJSON: %v", err)
	}
	getRec2 := httptest.NewRecorder()
	getReq2 := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq2.Header.Set("X-Api-Key", cfg.APIKey)
	srv.ServeHTTP(getRec2, getReq2)
	var hostCfg2 HostConfigResource
	if err := json.Unmarshal(getRec2.Body.Bytes(), &hostCfg2); err != nil {
		t.Fatalf("decode hostCfg2: %v", err)
	}
	if hostCfg2.APIKey != cfg.APIKey {
		t.Fatalf("expected live key %q, got stale %q", cfg.APIKey, hostCfg2.APIKey)
	}
	if hostCfg2.AuthenticationMethod != config.AuthMethodForms {
		t.Fatalf("expected live authenticationMethod %q, got stale %q", config.AuthMethodForms, hostCfg2.AuthenticationMethod)
	}

	// 3) Secret edits and key rotation must be separate requests. Both report the live auth method.
	rotatedKey := "rotated-live-key-abcdefghij"
	hostCfg2.APIKey = rotatedKey
	hostCfg2.AuthenticationMethod = config.AuthMethodNone
	hostCfg2.ProxyPassword = "super-proxy-secret"
	hostCfg2.SSLCertPassword = "super-ssl-secret"
	hostCfg2.OIDCClientSecret = "super-oidc-secret"
	body, _ := json.Marshal(hostCfg2)

	unintendedRec := httptest.NewRecorder()
	unintendedReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", bytes.NewReader(body))
	unintendedReq.Header.Set("X-Api-Key", cfg.APIKey)
	unintendedReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(unintendedRec, unintendedReq)
	if unintendedRec.Code != http.StatusConflict {
		t.Fatalf("PUT /api/v3/config/host without rotateApiKey=true status=%d, want 409 (%s)", unintendedRec.Code, unintendedRec.Body.String())
	}

	mixed := putRotationTestHost(srv, cfg.APIKey, "/api/v3/config/host?rotateApiKey=true", string(body))
	if mixed.Code != http.StatusBadRequest || !strings.Contains(mixed.Body.String(), "save host credential changes separately") {
		t.Fatalf("combined credential edit and rotation: status %d, body %s", mixed.Code, mixed.Body.String())
	}
	hostCfg2.APIKey = ""
	secretsBody, _ := json.Marshal(hostCfg2)
	if rec := putRotationTestHost(srv, cfg.APIKey, "/api/v3/config/host", string(secretsBody)); rec.Code != http.StatusAccepted {
		t.Fatalf("save host secrets separately: status %d, body %s", rec.Code, rec.Body.String())
	}

	putRec := httptest.NewRecorder()
	putReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(body))
	putReq.Header.Set("X-Api-Key", cfg.APIKey)
	putReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/config/host status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var putResp HostConfigResource
	if err := json.Unmarshal(putRec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("decode putResp: %v", err)
	}
	if putResp.AuthenticationMethod != config.AuthMethodForms {
		t.Fatalf("PUT response presented unapplied authenticationMethod=%q, want %q", putResp.AuthenticationMethod, config.AuthMethodForms)
	}

	if srv.CurrentAPIKey() != rotatedKey {
		t.Fatalf("live apiKey=%q, want %q", srv.CurrentAPIKey(), rotatedKey)
	}
	reloaded, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.APIKey != rotatedKey {
		t.Fatalf("persisted config apiKey=%q, want %q", reloaded.APIKey, rotatedKey)
	}

	// Verify host secrets were registered with redactor.
	for _, sec := range []string{"super-proxy-secret", "super-ssl-secret", "super-oidc-secret", rotatedKey} {
		if got := redactor.RedactString("leak=" + sec); strings.Contains(got, sec) {
			t.Fatalf("secret %q was not redacted after host config update: %q", sec, got)
		}
	}
}

func TestActivatePreservedAPIKeyConcurrentRaceSafe(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := config.Default()
	cfg.AuthMethod = config.AuthMethodNone
	cfg.DataDir = tmpDir
	cfg.APIKey = "initial-key-000000000000"
	if err := config.SaveAPIKey(cfgPath, cfg, cfg.APIKey); err != nil {
		t.Fatalf("SaveAPIKey: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := range 8 {
		wg.Add(2)
		key := fmt.Sprintf("preserved-api-key-worker-%02d", i)
		go func(k string) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v3/system/migration", nil)
			rec := httptest.NewRecorder()
			if _, err := srv.activatePreservedAPIKey(rec, req, k); err != nil {
				errCh <- err
			}
		}(key)
		go func() {
			defer wg.Done()
			_ = srv.CurrentAuthState()
			_ = srv.CurrentAPIKey()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("activatePreservedAPIKey error: %v", err)
	}
	gotLive := srv.CurrentAPIKey()
	if !strings.HasPrefix(gotLive, "preserved-api-key-worker-") {
		t.Fatalf("unexpected final API key: %q", gotLive)
	}
	reloaded, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config after concurrent rotations: %v", err)
	}
	if reloaded.APIKey != gotLive {
		t.Fatalf("persisted API key %q != live winner %q", reloaded.APIKey, gotLive)
	}
	if cfg.APIKey != gotLive {
		t.Fatalf("in-memory cfg API key %q != live winner %q", cfg.APIKey, gotLive)
	}
}

func TestMoveMovieDirErrorsRollbackAndEditorReloadsFiles(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	// Create root folders (old + new) and quality profile.
	newRoot := filepath.Join(h.tempDir, "movies2")
	if err := os.MkdirAll(newRoot, 0o750); err != nil {
		t.Fatalf("mkdir newRoot: %v", err)
	}
	for _, rf := range []string{h.rootDir, newRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "HD-1080p",
		MediaType:             string(domain.MediaTypeMovie),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	// Add movie via POST /api/v3/movie.
	addRec := h.doRaw(t, http.MethodPost, "/api/v3/movie", map[string]any{
		"tmdbId":           27205,
		"qualityProfileId": qp.ID,
		"rootFolderPath":   h.rootDir,
		"monitored":        true,
	}, true)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v3/movie status=%d body=%s", addRec.Code, addRec.Body.String())
	}
	var movie MovieResource
	if err := json.Unmarshal(addRec.Body.Bytes(), &movie); err != nil {
		t.Fatalf("decode movie: %v", err)
	}

	// Create source movie dir and video file on disk + movie_file row in DB.
	if err := os.MkdirAll(movie.Path, 0o750); err != nil {
		t.Fatalf("mkdir movie.Path: %v", err)
	}
	relFile := "Inception.2010.1080p.mkv"
	srcFile := filepath.Join(movie.Path, relFile)
	if err := os.WriteFile(srcFile, []byte("movie-bytes"), 0o640); err != nil {
		t.Fatalf("write srcFile: %v", err)
	}
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	mfRow, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movie.ID,
		RelativePath:  relFile,
		Path:          srcFile,
		Size:          11,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// 1) If destination directory already exists, PUT /api/v3/movie/{id}?moveFiles=true fails cleanly AND rolls back DB path.
	conflictPath := filepath.Join(newRoot, filepath.Base(movie.Path))
	if err := os.MkdirAll(conflictPath, 0o750); err != nil {
		t.Fatalf("mkdir conflictPath: %v", err)
	}
	conflictReq := movie
	conflictReq.Path = conflictPath
	conflictReq.RootFolderPath = newRoot
	failRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movie.ID), conflictReq, true)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on destination conflict, got %d (%s)", failRec.Code, failRec.Body.String())
	}
	afterFail, err := h.srv.library.GetMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("GetMovie after rollback: %v", err)
	}
	if filepath.Clean(afterFail.Path) != filepath.Clean(movie.Path) {
		t.Fatalf("DB movie path was not rolled back: got %q, want %q", afterFail.Path, movie.Path)
	}
	_ = os.RemoveAll(conflictPath)

	// 2) PUT /api/v3/movie/editor with moveFiles=true moves dir, updates movie_file in DB, AND returns updated MovieFile.Path in response.
	moveTrue := true
	edRec := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{movie.ID},
		RootFolderPath: &newRoot,
		MoveFiles:      &moveTrue,
	}, true)
	if edRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v3/movie/editor status=%d body=%s", edRec.Code, edRec.Body.String())
	}
	var edited []MovieResource
	if err := json.Unmarshal(edRec.Body.Bytes(), &edited); err != nil {
		t.Fatalf("decode edited: %v", err)
	}
	wantNewFilePath := filepath.Join(conflictPath, relFile)
	if len(edited) != 1 || edited[0].MovieFile == nil || filepath.Clean(edited[0].MovieFile.Path) != filepath.Clean(wantNewFilePath) {
		t.Fatalf("editor response did not reflect moved movie file path: got %+v, want %q", edited, wantNewFilePath)
	}
	dbMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	if filepath.Clean(dbMF.Path) != filepath.Clean(wantNewFilePath) {
		t.Fatalf("DB movie_file.path=%q, want %q", dbMF.Path, wantNewFilePath)
	}
	movedBytes, err := os.ReadFile(wantNewFilePath)
	if err != nil || string(movedBytes) != "movie-bytes" {
		t.Fatalf("moved movie file content mismatch at %q: bytes=%q err=%v", wantNewFilePath, string(movedBytes), err)
	}
	if _, err := os.Stat(srcFile); !os.IsNotExist(err) {
		t.Fatalf("expected original file %q removed after move, stat err=%v", srcFile, err)
	}

}

func TestRadarrRejectsSeriesProfilesAndCustomFormats(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	seriesSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{{
		Spec: domain.ReleaseTitleSpecification{Name: "Title", Pattern: "WEB"},
	}})
	seriesCF, err := h.store.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "SeriesOnlyCF",
		MediaType:          string(domain.MediaTypeSeries),
		SpecificationsJson: string(seriesSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormatWithMediaType series: %v", err)
	}
	movieSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{{
		Spec: domain.ReleaseTitleSpecification{Name: "Title", Pattern: "REMUX"},
	}})
	movieCF, err := h.store.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "MovieCF",
		MediaType:          string(domain.MediaTypeMovie),
		SpecificationsJson: string(movieSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormatWithMediaType movie: %v", err)
	}
	seriesQP, err := h.store.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "SeriesOnlyQP",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType series: %v", err)
	}

	// Single-item CF GET/PUT/DELETE must return 404 for series CF.
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/customformat/%d", seriesCF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET series CF status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/customformat/%d", seriesCF.ID), map[string]any{
		"id":   seriesCF.ID,
		"name": "Hacked",
		"specifications": []map[string]any{{
			"name":           "S1",
			"implementation": "ReleaseTitleSpecification",
			"fields":         []map[string]any{{"name": "value", "value": "x265"}},
		}},
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT series CF status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/customformat/%d", seriesCF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE series CF status=%d, want 404", rec.Code)
	}

	// Bulk PUT with series CF returns 404 without mutating movie CF; bulk DELETE leaves series CF intact and deletes movie CF.
	tr := true
	if rec := h.doRaw(t, http.MethodPut, "/api/v3/customformat/bulk", customFormatBulkRequest{
		IDs:                             []int64{movieCF.ID, seriesCF.ID},
		IncludeCustomFormatWhenRenaming: &tr,
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT /customformat/bulk with series CF status=%d, want 404", rec.Code)
	}
	reloadedMovieCF, err := h.store.ReadQueries().GetCustomFormat(ctx, movieCF.ID)
	if err != nil {
		t.Fatalf("GetCustomFormat movieCF after rejected bulk PUT: %v", err)
	}
	if reloadedMovieCF.IncludeCustomFormatWhenRenaming != movieCF.IncludeCustomFormatWhenRenaming {
		t.Fatalf("movie CF was mutated by rejected mixed bulk PUT: got IncludeCustomFormatWhenRenaming=%d, want %d",
			reloadedMovieCF.IncludeCustomFormatWhenRenaming, movieCF.IncludeCustomFormatWhenRenaming)
	}
	if rec := h.doRaw(t, http.MethodDelete, "/api/v3/customformat/bulk", customFormatBulkRequest{
		IDs: []int64{movieCF.ID, seriesCF.ID},
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("DELETE /customformat/bulk status=%d, want 200", rec.Code)
	}
	if _, err := h.store.ReadQueries().GetCustomFormat(ctx, seriesCF.ID); err != nil {
		t.Fatalf("series CF was deleted via Radarr bulk delete: %v", err)
	}
	if _, err := h.store.ReadQueries().GetCustomFormat(ctx, movieCF.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("movie CF GetCustomFormat err = %v, want sql.ErrNoRows", err)
	}

	// Quality Profile GET/PUT/DELETE must return 404 for series QP.
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/qualityprofile/%d", seriesQP.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET series QP status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualityprofile/%d", seriesQP.ID), map[string]any{
		"id":   seriesQP.ID,
		"name": "Hacked",
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT series QP status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/qualityprofile/%d", seriesQP.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE series QP status=%d, want 404", rec.Code)
	}
	if _, err := h.store.ReadQueries().GetQualityProfile(ctx, seriesQP.ID); err != nil {
		t.Fatalf("series QP was deleted via Radarr API: %v", err)
	}
}

func TestManualImportAppliesRemotePathMappingsForDownloadID(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	// Create local download dir with a movie file.
	localMovieDir := filepath.Join(h.downloadsDir, "Inception.2010.1080p")
	if err := os.MkdirAll(localMovieDir, 0o750); err != nil {
		t.Fatalf("mkdir localMovieDir: %v", err)
	}
	localFile := filepath.Join(localMovieDir, "Inception.2010.1080p.BluRay.mkv")
	if err := os.WriteFile(localFile, []byte("fake-mkv-content"), 0o640); err != nil {
		t.Fatalf("write localFile: %v", err)
	}

	// Register a qBittorrent download client with host "qbit.internal" and a remote path mapping.
	qbitSettings, _ := json.Marshal(domain.QBittorrentSettings{Host: "qbit.internal", Port: 8080})
	dlRow, err := h.store.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qBittorrent",
		Enabled:      1,
		Priority:     1,
		SettingsJson: string(qbitSettings),
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	if _, err := h.store.WriteQueries().CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
		Host:       "qbit.internal",
		RemotePath: "/remote/downloads",
		LocalPath:  h.downloadsDir,
	}); err != nil {
		t.Fatalf("CreateRemotePathMapping: %v", err)
	}

	// Seed a tracked download in scheduler via stub download client pointing at the REMOTE path.
	h.dlClients[dlRow.ID] = &stubDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     "qBittorrent",
			Enabled:  true,
			Settings: domain.QBittorrentSettings{Host: "qbit.internal", Port: 8080},
		},
		items: []download.DownloadItem{{
			DownloadID: "dl-remote-1",
			Title:      "Inception.2010.1080p.BluRay",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			OutputPath: "/remote/downloads/Inception.2010.1080p",
			TotalSize:  16,
		}},
	}
	if _, err := h.service.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}

	rec := h.doRaw(t, http.MethodGet, "/api/v3/manualimport?downloadId=dl-remote-1", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/manualimport status=%d body=%s", rec.Code, rec.Body.String())
	}
	var items []ManualImportResource
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("decode manualimport: %v", err)
	}
	wantLocal, err := filepath.EvalSymlinks(localFile)
	if err != nil {
		wantLocal = localFile
	}
	if len(items) != 1 || filepath.Clean(items[0].Path) != filepath.Clean(wantLocal) {
		t.Fatalf("expected mapped manual import item %q, got %+v", wantLocal, items)
	}
}

func TestAuthSetupRejectsNonFormsAuthMethod(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for _, method := range []string{config.AuthMethodNone, config.AuthMethodExternal} {
		t.Run(method, func(t *testing.T) {
			cfg := config.Default()
			cfg.DataDir = tmpDir
			cfg.APIKey = "auth-setup-test-key"
			cfg.AuthMethod = method
			srv, err := NewServer(ServerConfig{
				Config: &cfg,
				Store:  st,
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}

			body := `{"username":"admin","password":"strong-password-123","rememberMe":false}`
			req := httptest.NewRequest(http.MethodPost, "/api/v3/auth/setup", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict {
				t.Fatalf("method=%q: POST /api/v3/auth/setup status=%d, want 409 (%s)", method, rec.Code, rec.Body.String())
			}
			state := srv.CurrentAuthState()
			if state.Username != "" || state.PasswordHash != "" {
				t.Fatalf("credentials should not have been set for method=%q: %+v", method, state)
			}
		})
	}
}

func TestGrabReleaseCacheMissValidatesSchemes(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)

	cases := []struct {
		name      string
		dlURL     string
		magnetURL string
	}{
		{name: "file downloadUrl", dlURL: "file:///etc/passwd"},
		{name: "ftp downloadUrl", dlURL: "ftp://evil.example/file.torrent"},
		{name: "javascript downloadUrl", dlURL: "javascript:alert(1)"},
		{name: "http magnetUrl", magnetURL: "https://evil.example/not-a-magnet"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.doRaw(t, http.MethodPost, "/api/v3/release", ReleaseResource{
				GUID:        "uncached-" + tc.name,
				IndexerID:   999,
				Title:       "Inception.2010.1080p.BluRay",
				DownloadURL: tc.dlURL,
				MagnetURL:   tc.magnetURL,
			}, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d (%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestQualityDefinitionValidatesEffectiveMergedMinMax(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	defs, err := h.srv.ensureQualityDefinitions(ctx)
	if err != nil || len(defs) == 0 {
		t.Fatalf("ensureQualityDefinitions: %v", err)
	}
	target := defs[0]

	// First set a valid minSize=50, preferredSize=100, maxSize=200.
	min50 := 50.0
	pref100 := 100.0
	max200 := 200.0
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualitydefinition/%d", target.ID), QualityDefinitionResource{
		ID:            target.ID,
		Quality:       qualityToResource(target.Quality),
		Title:         target.Title,
		Weight:        target.Weight,
		MinSize:       &min50,
		PreferredSize: &pref100,
		MaxSize:       &max200,
	}, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("seed quality definition status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Case 1: maxSize < minSize when preferredSize == nil (both provided) -> must return 400.
	max10 := 10.0
	rec1 := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualitydefinition/%d", target.ID), QualityDefinitionResource{
		ID:            target.ID,
		Quality:       qualityToResource(target.Quality),
		Title:         target.Title,
		Weight:        target.Weight,
		MinSize:       &min50,
		PreferredSize: nil,
		MaxSize:       &max10,
	}, true)
	if rec1.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when maxSize(10) < minSize(50) with nil preferredSize, got %d (%s)", rec1.Code, rec1.Body.String())
	}

	// Case 2: minSize omitted (inherited effectiveMin=50) and maxSize=10 -> must return 400.
	rec2 := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualitydefinition/%d", target.ID), QualityDefinitionResource{
		ID:            target.ID,
		Quality:       qualityToResource(target.Quality),
		Title:         target.Title,
		Weight:        target.Weight,
		MinSize:       nil,
		PreferredSize: nil,
		MaxSize:       &max10,
	}, true)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when maxSize(10) < inherited effectiveMin(50), got %d (%s)", rec2.Code, rec2.Body.String())
	}

	// Case 3: Bulk update with inherited effectiveMin=50 and maxSize=10 -> must return 400.
	rec3 := h.doRaw(t, http.MethodPut, "/api/v3/qualitydefinition/update", []QualityDefinitionResource{{
		ID:            target.ID,
		Quality:       qualityToResource(target.Quality),
		Title:         target.Title,
		Weight:        target.Weight,
		MinSize:       nil,
		PreferredSize: nil,
		MaxSize:       &max10,
	}}, true)
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bulk update when maxSize(10) < inherited effectiveMin(50), got %d (%s)", rec3.Code, rec3.Body.String())
	}
}

func TestScanManualImportNotReadyAndSymlinkContainment(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	// 1) Partial download file (.part) triggers importer.ErrDownloadNotReady and must NOT fall through to WalkDir.
	notReadyDir := filepath.Join(h.downloadsDir, "partial-release")
	if err := os.MkdirAll(notReadyDir, 0o750); err != nil {
		t.Fatalf("mkdir notReadyDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(notReadyDir, "movie.mkv.part"), []byte("partial"), 0o640); err != nil {
		t.Fatalf("write partial: %v", err)
	}
	if err := os.WriteFile(filepath.Join(notReadyDir, "movie.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatalf("write video: %v", err)
	}
	_, err := h.srv.scanManualImportFiles(ctx, notReadyDir, notReadyDir, 120)
	if !errors.Is(err, importer.ErrDownloadNotReady) {
		t.Fatalf("expected ErrDownloadNotReady, got %v", err)
	}

	// 2) Symlink escaping baseDir installed after primary walk starts must be caught by fallback WalkDir containment.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.mkv")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o640); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}
	escapeDir := filepath.Join(h.downloadsDir, "symlink-escape")
	if err := os.MkdirAll(escapeDir, 0o750); err != nil {
		t.Fatalf("mkdir escapeDir: %v", err)
	}
	// Seed a benign video file so primary scanDownloadMedia reaches prober.Probe before failing.
	if err := os.WriteFile(filepath.Join(escapeDir, "legit.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatalf("write legit.mkv: %v", err)
	}
	linkPath := filepath.Join(escapeDir, "escaped.mkv")
	prober := &symlinkInstallingProber{
		target:   outsideFile,
		linkPath: linkPath,
	}
	h.srv.prober = prober
	_, err = h.srv.scanManualImportFiles(ctx, escapeDir, escapeDir, 120)
	if !prober.called {
		t.Fatalf("expected primary scan to reach prober.Probe before entering fallback")
	}
	if prober.linkErr != nil {
		t.Fatalf("symlink fixture creation failed in Probe: %v", prober.linkErr)
	}
	if err == nil || (!errors.Is(err, importer.ErrPathTraversal) && !errors.Is(err, importer.ErrPathOutsideAllowedRoot)) {
		t.Fatalf("expected fallback containment error for symlink escape, got %v", err)
	}
}

type symlinkInstallingProber struct {
	target   string
	linkPath string
	called   bool
	linkErr  error
}

func (p *symlinkInstallingProber) Probe(_ context.Context, _ string) (*domain.MediaInfo, error) {
	p.called = true
	p.linkErr = os.Symlink(p.target, p.linkPath)
	return nil, errors.New("ffprobe unavailable")
}

func (p *symlinkInstallingProber) Available(_ context.Context) error {
	return nil
}

var _ mediainfo.Prober = (*symlinkInstallingProber)(nil)

func TestPaginateSliceOverflowWebhookNilFieldsMaskedSecretAndAudioBitrate(t *testing.T) {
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

func TestMoveMovieRollsBackDirectoryAndFilePathsOnFileUpdateError(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	newRoot := filepath.Join(h.tempDir, "movies-rollback")
	if err := os.MkdirAll(newRoot, 0o750); err != nil {
		t.Fatalf("mkdir newRoot: %v", err)
	}
	for _, rf := range []string{h.rootDir, newRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Rollback",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Rollback Movie (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "Rollback.Movie.2024.mkv")
	if err := os.WriteFile(oldFile, []byte("video"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991001,
		Title:               "Rollback Movie",
		SortTitle:           "rollback movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                oldDir,
		RootFolderPath:      h.rootDir,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	mfRow, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  "Rollback.Movie.2024.mkv",
		Path:          oldFile,
		Size:          5,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Legacy imports can contain invalid relative paths on older file rows.
	newDir := filepath.Join(newRoot, "Rollback Movie (2024)")
	reqPath := fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID)
	moveReq := MovieResource{
		ID: movieRow.ID, TMDBID: 991001, Title: "Rollback Movie", Year: 2024,
		QualityProfileID: qp.ID, Monitored: true, RootFolderPath: newRoot, Path: newDir,
	}
	legacyFile, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movieRow.ID, RelativePath: "legacy.mkv", Path: filepath.Join(oldDir, "legacy.mkv"),
		DateAdded: formatTimeUTC(h.now.Add(-time.Hour)), QualityJson: string(qJSON), LanguagesJson: `[]`,
	})
	if err != nil {
		t.Fatalf("create legacy movie file: %v", err)
	}
	for _, relative := range []string{"", ".", "../legacy.mkv", legacyFile.Path} {
		if _, err := h.store.WriterDB().ExecContext(ctx, `UPDATE movie_files SET relative_path = ? WHERE id = ?`, relative, legacyFile.ID); err != nil {
			t.Fatalf("set legacy relative path: %v", err)
		}
		if rec := h.doRaw(t, http.MethodPut, reqPath, moveReq, true); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "invalid relative path") {
			t.Fatalf("move with relative path %q: status=%d body=%s", relative, rec.Code, rec.Body.String())
		}
		if got, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID); err != nil || got.Path != oldDir {
			t.Fatalf("movie path changed after invalid relative path %q: path=%q err=%v", relative, got.Path, err)
		}
		for _, mf := range []sqlc.MovieFile{legacyFile, mfRow} {
			if got, err := h.store.ReadQueries().GetMovieFile(ctx, mf.ID); err != nil || got.Path != mf.Path {
				t.Fatalf("file %d path changed after invalid relative path %q: path=%q err=%v", mf.ID, relative, got.Path, err)
			}
		}
		if data, err := os.ReadFile(oldFile); err != nil || string(data) != "video" {
			t.Fatalf("source not restored after invalid relative path %q: data=%q err=%v", relative, data, err)
		}
		if _, err := os.Lstat(newDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination was left after invalid relative path %q: %v", relative, err)
		}
	}
	if err := h.store.WriteQueries().DeleteMovieFile(ctx, legacyFile.ID); err != nil {
		t.Fatalf("delete legacy file fixture: %v", err)
	}

	// Inject a DB trigger that aborts UPDATE on movie_files after the filesystem rename runs.
	if _, err := h.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_movie_file_update
		BEFORE UPDATE ON movie_files
		BEGIN
			SELECT RAISE(ABORT, 'simulated movie_files update failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	rec := h.doRaw(t, http.MethodPut, reqPath, moveReq, true)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on movie_files update failure, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "simulated movie_files update failure") {
		t.Fatalf("expected injected trigger failure in response body, got %s", rec.Body.String())
	}

	// Filesystem move must be compensated back to oldDir.
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected old movie file restored on disk: %v", err)
	}
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Fatalf("expected newDir removed by compensation, stat err=%v", err)
	}

	// Movie row and movie_file row must both still point to oldDir.
	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != oldDir {
		t.Fatalf("movie path = %q, want %q", gotMovie.Path, oldDir)
	}
	gotMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	if gotMF.Path != oldFile {
		t.Fatalf("movie file path = %q, want %q", gotMF.Path, oldFile)
	}

	// Drop failure trigger and inject a trigger that corrupts quality_json ONLY after movie_files.path
	// is updated during the move, so initial hydration succeeds and the post-move reload/decode path fails loudly.
	if _, err := h.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_movie_file_update`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, err := h.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER corrupt_movie_file_after_path_move
		AFTER UPDATE OF path ON movie_files
		WHEN NEW.path != OLD.path
		BEGIN
			UPDATE movie_files SET quality_json = '{bad-json' WHERE id = NEW.id;
		END;
	`); err != nil {
		t.Fatalf("create post-move corruption trigger: %v", err)
	}
	moveTrue := true
	edRec := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{movieRow.ID},
		RootFolderPath: &newRoot,
		MoveFiles:      &moveTrue,
	}, true)
	if edRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when post-move file decode fails in editor, got %d (%s)", edRec.Code, edRec.Body.String())
	}
	if !strings.Contains(edRec.Body.String(), "decode movie file") {
		t.Fatalf("expected post-move decode movie file error, got %s", edRec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(newDir, "Rollback.Movie.2024.mkv")); err != nil {
		t.Fatalf("expected movie file moved to newDir before post-move reload decode error: %v", err)
	}
}

func TestHostConfigPartialPUTConcurrencyFailedSaveRollbackAndEnvManagedKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.DBPath = filepath.Join(tmpDir, "telecine.db")
	cfg.APIKey = "initial-key-11111111111111111111"
	cfg.AuthMethod = config.AuthMethodForms
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1) Failed DB host-setting upsert during key rotation must leave live AND persisted keys unchanged.
	if _, err := st.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_host_setting_write
		BEFORE INSERT ON settings
		WHEN NEW.key = 'host'
		BEGIN
			SELECT RAISE(ABORT, 'simulated host setting write failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	failBody := []byte(`{"apiKey":"should-not-activate-key-22222222","logLevel":"debug"}`)
	failReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(failBody))
	failReq.Header.Set("X-Api-Key", cfg.APIKey)
	failReq.Header.Set("Content-Type", "application/json")
	failRec := httptest.NewRecorder()
	srv.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on failing host setting upsert, got %d (%s)", failRec.Code, failRec.Body.String())
	}
	if !strings.Contains(failRec.Body.String(), "simulated host setting write failure") {
		t.Fatalf("expected simulated host setting write failure error, got %q", failRec.Body.String())
	}
	if srv.CurrentAPIKey() != "initial-key-11111111111111111111" {
		t.Fatalf("live key mutated despite failed DB save: %q", srv.CurrentAPIKey())
	}
	reloaded, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.APIKey != "initial-key-11111111111111111111" {
		t.Fatalf("persisted config key mutated despite failed DB save: %q", reloaded.APIKey)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_host_setting_write`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// 2) In no-auth mode, concurrent partial PUTs remain authorized throughout rotation
	// and must not revert the rotated key.
	srv.setAuthState(config.AuthMethodNone, "", "")
	rotatedKey := "rotated-concurrent-key-333333333"
	var wg sync.WaitGroup
	errCh := make(chan string, 10)
	wg.Add(1)
	go func() {
		defer wg.Done()
		body := []byte(fmt.Sprintf(`{"apiKey":%q}`, rotatedKey))
		req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.handleUpdateHostConfig(rec, req)
		if rec.Code != http.StatusAccepted {
			errCh <- fmt.Sprintf("rotation PUT status=%d body=%s", rec.Code, rec.Body.String())
		}
	}()
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(`{"logLevel":"debug"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.handleUpdateHostConfig(rec, req)
			if rec.Code != http.StatusAccepted {
				errCh <- fmt.Sprintf("partial PUT %d status=%d body=%s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatalf("concurrent host config PUT failed: %s", msg)
	}
	if got := srv.CurrentAPIKey(); got != rotatedKey {
		t.Fatalf("partial PUT reverted or clobbered rotated key: got %q, want %q", got, rotatedKey)
	}
	reloadedAfterRotate, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config after concurrent PUTs: %v", err)
	}
	if reloadedAfterRotate.APIKey != rotatedKey {
		t.Fatalf("persisted config key after concurrent PUTs = %q, want %q", reloadedAfterRotate.APIKey, rotatedKey)
	}

	storedAfterRotate, err := st.ReadQueries().GetSetting(ctx, settingKeyHost)
	if err != nil {
		t.Fatal(err)
	}
	var hostAfterRotate HostConfigResource
	if err := json.Unmarshal([]byte(storedAfterRotate.ValueJson), &hostAfterRotate); err != nil {
		t.Fatal(err)
	}
	if hostAfterRotate.LogLevel != "debug" {
		t.Fatalf("persisted logLevel after concurrent PUTs = %q, want debug", hostAfterRotate.LogLevel)
	}

	// 3) Malformed stored host setting must NOT cause activatePreservedAPIKey to fail after activation.
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       settingKeyHost,
		ValueJson: "{malformed-json",
		UpdatedAt: "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("corrupt host setting: %v", err)
	}
	migReq := httptest.NewRequest(http.MethodPost, "/api/v3/system/migration", nil)
	migRec := httptest.NewRecorder()
	activated, err := srv.activatePreservedAPIKey(migRec, migReq, "migrated-key-444444444444444444")
	if err != nil {
		t.Fatalf("activatePreservedAPIKey failed on malformed host setting: %v", err)
	}
	if activated != "migrated-key-444444444444444444" || srv.CurrentAPIKey() != activated {
		t.Fatalf("unexpected activated key: %q / live %q", activated, srv.CurrentAPIKey())
	}

	// Restore valid host setting before testing env-managed key rotation.
	if _, err := st.WriterDB().ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingKeyHost); err != nil {
		t.Fatalf("clean host setting: %v", err)
	}

	// 4) Environment-managed TELECINE_API_KEY must reject live rotation with 409 Conflict,
	// leave config.yaml untouched, and never persist the env API key into SQLite on unrelated host PUTs.
	const envKey = "env-managed-key-5555555555555555"
	envCfg, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		if k == "TELECINE_API_KEY" {
			return envKey, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}
	if !envCfg.APIKeyManagedByEnv() {
		t.Fatalf("expected APIKeyManagedByEnv() == true")
	}
	envSrv, err := NewServer(ServerConfig{
		Config:     &envCfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer env: %v", err)
	}
	beforeYAML, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml before rejected rotation: %v", err)
	}
	rotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(`{"apiKey":"attempt-override-6666666666666"}`))
	rotReq.Header.Set("X-Api-Key", envKey)
	rotReq.Header.Set("Content-Type", "application/json")
	rotRec := httptest.NewRecorder()
	envSrv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for env-managed API key rotation, got %d (%s)", rotRec.Code, rotRec.Body.String())
	}
	if envSrv.CurrentAPIKey() != envKey {
		t.Fatalf("env-managed live key was mutated: %q", envSrv.CurrentAPIKey())
	}
	afterYAML, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml after rejected rotation: %v", err)
	}
	if !bytes.Equal(beforeYAML, afterYAML) {
		t.Fatalf("config.yaml changed after rejected env-managed rotation:\nbefore:\n%s\nafter:\n%s", string(beforeYAML), string(afterYAML))
	}

	// Unrelated host settings PUT must still return the live env key in the HTTP response
	// while NEVER writing the env-managed API key into SQLite settings[key='host'].
	hostPutReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(`{"instanceName":"EnvManagedCinema"}`))
	hostPutReq.Header.Set("X-Api-Key", envKey)
	hostPutReq.Header.Set("Content-Type", "application/json")
	hostPutRec := httptest.NewRecorder()
	envSrv.ServeHTTP(hostPutRec, hostPutReq)
	if hostPutRec.Code != http.StatusAccepted {
		t.Fatalf("unrelated host config PUT status=%d, want 202 (%s)", hostPutRec.Code, hostPutRec.Body.String())
	}
	var hostResp HostConfigResource
	if err := json.Unmarshal(hostPutRec.Body.Bytes(), &hostResp); err != nil {
		t.Fatalf("decode host config response: %v", err)
	}
	if hostResp.APIKey != envKey || hostResp.InstanceName != "EnvManagedCinema" {
		t.Fatalf("unexpected host config response: apiKey=%q instanceName=%q", hostResp.APIKey, hostResp.InstanceName)
	}
	storedRow, err := st.ReadQueries().GetSetting(ctx, settingKeyHost)
	if err != nil {
		t.Fatalf("GetSetting(host): %v", err)
	}
	if strings.Contains(storedRow.ValueJson, envKey) {
		t.Fatalf("SQLite host setting leaked env-managed API key: %s", storedRow.ValueJson)
	}
	var storedHost HostConfigResource
	if err := json.Unmarshal([]byte(storedRow.ValueJson), &storedHost); err != nil {
		t.Fatalf("unmarshal stored host setting: %v", err)
	}
	if storedHost.APIKey != "" {
		t.Fatalf("stored SQLite host apiKey = %q, want empty", storedHost.APIKey)
	}

	// 5) Rotating API key via PUT /api/v3/config/host?rotateApiKey=true with a valid forms session
	// cookie must refresh the session cookie so the browser is not logged out while invalidating the old cookie.
	formsHash, err := config.HashPassword("super-secret-pass-123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	srv.setAuthState(config.AuthMethodForms, "admin", formsHash)
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", strings.NewReader(`{"username":"admin","password":"super-secret-pass-123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("forms login status=%d, want 200 (%s)", loginRec.Code, loginRec.Body.String())
	}
	var oldSessionCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == config.SessionCookieName {
			oldSessionCookie = c
			break
		}
	}
	if oldSessionCookie == nil || oldSessionCookie.Value == "" {
		t.Fatalf("expected forms login to set %s cookie", config.SessionCookieName)
	}

	const formsRotatedKey = "forms-rotated-key-77777777777777"
	formsRotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, formsRotatedKey)))
	formsRotReq.Header.Set("Content-Type", "application/json")
	formsRotReq.AddCookie(oldSessionCookie)
	formsRotRec := httptest.NewRecorder()
	srv.ServeHTTP(formsRotRec, formsRotReq)
	if formsRotRec.Code != http.StatusAccepted {
		t.Fatalf("forms-authenticated API key rotation status=%d, want 202 (%s)", formsRotRec.Code, formsRotRec.Body.String())
	}
	var newSessionCookie *http.Cookie
	for _, c := range formsRotRec.Result().Cookies() {
		if c.Name == config.SessionCookieName {
			newSessionCookie = c
			break
		}
	}
	if newSessionCookie == nil || newSessionCookie.Value == "" || newSessionCookie.Value == oldSessionCookie.Value {
		t.Fatalf("expected refreshed %s cookie after API key rotation, got %+v", config.SessionCookieName, newSessionCookie)
	}
	checkNewReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	checkNewReq.AddCookie(newSessionCookie)
	checkNewRec := httptest.NewRecorder()
	srv.ServeHTTP(checkNewRec, checkNewReq)
	if checkNewRec.Code != http.StatusOK {
		t.Fatalf("refreshed session cookie rejected after rotation: status=%d (%s)", checkNewRec.Code, checkNewRec.Body.String())
	}
	checkOldReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	checkOldReq.AddCookie(oldSessionCookie)
	checkOldRec := httptest.NewRecorder()
	srv.ServeHTTP(checkOldRec, checkOldReq)
	if checkOldRec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-rotation session cookie still accepted after rotation: status=%d, want 401", checkOldRec.Code)
	}
}

func TestQualityDefinitionsBulkSequentialDuplicateUpdates(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)

	// Load existing quality definitions to pick one by ID and Quality.ID.
	getRec := h.doRaw(t, http.MethodGet, "/api/v3/qualitydefinition", nil, true)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/qualitydefinition status=%d", getRec.Code)
	}
	var defs []QualityDefinitionResource
	if err := json.Unmarshal(getRec.Body.Bytes(), &defs); err != nil {
		t.Fatalf("decode defs: %v", err)
	}
	if len(defs) == 0 {
		t.Fatalf("expected seeded quality definitions")
	}
	target := defs[0]
	newTitle := "Custom Title First"
	newWeight := target.Weight + 5

	// Item 1 updates Title by ID; Item 2 updates Weight-only resolved by Quality.ID.
	payload := []QualityDefinitionResource{
		{ID: target.ID, Title: newTitle},
		{Quality: target.Quality, Weight: newWeight},
	}
	putRec := h.doRaw(t, http.MethodPut, "/api/v3/qualitydefinition/update", payload, true)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v3/qualitydefinition/update status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var updated []QualityDefinitionResource
	if err := json.Unmarshal(putRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated defs: %v", err)
	}
	var found *QualityDefinitionResource
	for i := range updated {
		if updated[i].ID == target.ID {
			found = &updated[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("updated definition %d not returned", target.ID)
	}
	if found.Title != newTitle || found.Weight != newWeight {
		t.Fatalf("duplicate bulk update lost preceding change: got title=%q weight=%d, want title=%q weight=%d",
			found.Title, found.Weight, newTitle, newWeight)
	}
}

func TestManualImportRejectsPreMappingTraversalAndPropagatesMappingErrors(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	dlClient, err := h.store.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qbit-trav",
		Enabled:      1,
		Priority:     1,
		TagsJson:     "[]",
		SettingsJson: `{"host":"qbit.local","port":8080}`,
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	if _, err := h.store.WriteQueries().CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
		Host:       "qbit.local",
		RemotePath: "/remote/downloads",
		LocalPath:  h.downloadsDir,
	}); err != nil {
		t.Fatalf("CreateRemotePathMapping: %v", err)
	}

	// 1) Tracked download with ".." traversal segment must be rejected BEFORE ApplyRemotePathMappings cleans it.
	// Use a self-contained directory inside h.downloadsDir so the regression never touches the host filesystem.
	mappedTarget := filepath.Join(h.downloadsDir, "escaped")
	if err := os.MkdirAll(mappedTarget, 0o750); err != nil {
		t.Fatalf("mkdir mappedTarget: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mappedTarget, "Escape.2026.1080p.BluRay.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatalf("write mappedTarget video: %v", err)
	}
	h.dlClients[dlClient.ID] = &stubDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlClient.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     "qbit-trav",
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "qbit.local", Port: 8080},
		},
		items: []download.DownloadItem{{
			DownloadID: "dl-trav-1",
			Title:      "Escape.2026.1080p.BluRay",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			OutputPath: "/remote/downloads/nested/../escaped",
			TotalSize:  16,
		}},
	}
	if _, err := h.service.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}

	rec := h.doRaw(t, http.MethodGet, "/api/v3/manualimport?downloadId=dl-trav-1", nil, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for pre-mapping traversal in tracked OutputPath, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2) Malformed download client settings JSON must propagate with client ID context instead of falling back.
	badClient, err := h.store.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qbit-bad-settings",
		Enabled:      1,
		Priority:     2,
		TagsJson:     "[]",
		SettingsJson: `{not-valid-json`,
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient bad settings: %v", err)
	}
	if _, err := h.srv.applyDownloadRemotePathMappings(ctx, badClient.ID, "/remote/downloads/movie"); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("decode download client %d settings", badClient.ID)) {
		t.Fatalf("expected contextual settings decode error for client %d, got %v", badClient.ID, err)
	}

	// 3) Mapping list DB error (after GetDownloadClient succeeds with a live ctx) must propagate.
	if _, err := h.store.WriterDB().ExecContext(ctx, `ALTER TABLE remote_path_mappings RENAME TO remote_path_mappings_broken`); err != nil {
		t.Fatalf("rename remote_path_mappings: %v", err)
	}
	if _, err := h.srv.applyDownloadRemotePathMappings(ctx, dlClient.ID, "/remote/downloads/movie"); err == nil || !strings.Contains(err.Error(), "list remote path mappings") {
		t.Fatalf("expected list remote path mappings error, got %v", err)
	}
}

func TestHostConfigKeyRotationDoesNotLeakEnvOnlySecrets(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	const (
		initialKey = "file-only-initial-key-1111111111"
		rotatedKey = "file-only-rotated-key-2222222222"
		envSecret  = "env-only-tmdb-secret-do-not-persist"
	)
	initialYAML := "host: 127.0.0.1\nport: 8080\ndata_dir: " + tmpDir + "\ndb_path: " + filepath.Join(tmpDir, "telecine.db") + "\napi_key: " + initialKey + "\nauth_method: forms\n"
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	cfg, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		if k == "TELECINE_TMDB_API_KEY" {
			return envSecret, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}
	if cfg.TMDBAPIKey != envSecret {
		t.Fatalf("expected env-injected TMDBAPIKey, got %q", cfg.TMDBAPIKey)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// JSON null payload must still be rejected with 400.
	nullReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader("null"))
	nullReq.Header.Set("X-Api-Key", initialKey)
	nullReq.Header.Set("Content-Type", "application/json")
	nullRec := httptest.NewRecorder()
	srv.ServeHTTP(nullRec, nullReq)
	if nullRec.Code != http.StatusBadRequest {
		t.Fatalf("PUT null host config status=%d, want 400 (%s)", nullRec.Code, nullRec.Body.String())
	}

	// Rotate API key via PUT /api/v3/config/host; env-only TMDB secret must NOT be written to disk.
	rotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, rotatedKey)))
	rotReq.Header.Set("X-Api-Key", initialKey)
	rotReq.Header.Set("Content-Type", "application/json")
	rotRec := httptest.NewRecorder()
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusAccepted {
		t.Fatalf("PUT rotated apiKey status=%d body=%s", rotRec.Code, rotRec.Body.String())
	}

	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(rawCfg), rotatedKey) {
		t.Fatalf("config.yaml missing rotated key:\n%s", string(rawCfg))
	}
	if strings.Contains(string(rawCfg), envSecret) {
		t.Fatalf("config.yaml leaked env-only TELECINE_TMDB_API_KEY secret:\n%s", string(rawCfg))
	}
}

func TestSonarrAndProwlarrMigrationPreserveAPIKeySerializesExistingConfig(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	const (
		initialKey  = "mig-initial-key-1111111111111111"
		sonarrKey   = "mig-sonarr-key-22222222222222222"
		prowlarrKey = "mig-prowlarr-key-333333333333333"
		envSecret   = "env-only-mig-tmdb-secret-xyz"
	)
	initialYAML := "host: 127.0.0.1\nport: 8080\ndata_dir: " + tmpDir + "\ndb_path: " + filepath.Join(tmpDir, "telecine.db") + "\napi_key: " + initialKey + "\nauth_method: forms\n"
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}
	cfg, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		if k == "TELECINE_TMDB_API_KEY" {
			return envSecret, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Sonarr backup migration with preexisting config.yaml must persist and activate via activatePreservedAPIKey
	// without leaking env-only secrets.
	sonarrZip := buildTestSonarrBackupZip(t, sonarrKey)
	sRec := doAppMultipartMigration(t, srv, "/api/v3/migration/sonarr", initialKey, "file", "sonarr.zip", sonarrZip, map[string]string{
		"dryRun":         "false",
		"preserveApiKey": "true",
	})
	if sRec.Code != http.StatusOK {
		t.Fatalf("sonarr migration status=%d body=%s", sRec.Code, sRec.Body.String())
	}
	if srv.CurrentAPIKey() != sonarrKey {
		t.Fatalf("after sonarr migration live key = %q, want %q", srv.CurrentAPIKey(), sonarrKey)
	}
	rawAfterSonarr, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config after sonarr: %v", err)
	}
	if !strings.Contains(string(rawAfterSonarr), sonarrKey) || strings.Contains(string(rawAfterSonarr), envSecret) {
		t.Fatalf("unexpected config.yaml after sonarr migration:\n%s", string(rawAfterSonarr))
	}

	// Prowlarr backup migration with preexisting config.yaml does the same.
	prowlarrZip := buildTestProwlarrBackupZip(t, prowlarrKey)
	pRec := doAppMultipartMigration(t, srv, "/api/v3/migration/prowlarr", sonarrKey, "file", "prowlarr.zip", prowlarrZip, map[string]string{
		"dryRun":         "false",
		"preserveApiKey": "true",
	})
	if pRec.Code != http.StatusOK {
		t.Fatalf("prowlarr migration status=%d body=%s", pRec.Code, pRec.Body.String())
	}
	if srv.CurrentAPIKey() != prowlarrKey {
		t.Fatalf("after prowlarr migration live key = %q, want %q", srv.CurrentAPIKey(), prowlarrKey)
	}
	rawAfterProwlarr, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config after prowlarr: %v", err)
	}
	if !strings.Contains(string(rawAfterProwlarr), prowlarrKey) || strings.Contains(string(rawAfterProwlarr), envSecret) {
		t.Fatalf("unexpected config.yaml after prowlarr migration:\n%s", string(rawAfterProwlarr))
	}
}

func TestMoveMovieRejectsNestedDestinationBeforeCreatingParents(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       h.rootDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeMovie),
		CreatedAt:  formatTimeUTC(h.now),
		UpdatedAt:  formatTimeUTC(h.now),
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Nested",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Nested Movie (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "Nested.Movie.2024.mkv")
	if err := os.WriteFile(oldFile, []byte("nested-bytes"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              992001,
		Title:               "Nested Movie",
		SortTitle:           "nested movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                oldDir,
		RootFolderPath:      h.rootDir,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	nestedParent := filepath.Join(oldDir, "sub")
	nestedDest := filepath.Join(nestedParent, "Moved")
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           992001,
		Title:            "Nested Movie",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   h.rootDir,
		Path:             nestedDest,
	}, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for nested move destination, got %d (%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(nestedParent); !os.IsNotExist(err) {
		t.Fatalf("expected nested parent %q NOT to be created, stat err=%v", nestedParent, err)
	}
	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != oldDir {
		t.Fatalf("movie path mutated on rejected nested move: got %q, want %q", gotMovie.Path, oldDir)
	}
}

func TestConcurrentMovieMovesSerializeAndRejectStaleSourcePath(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	rootA := filepath.Join(h.tempDir, "movies-dest-a")
	rootB := filepath.Join(h.tempDir, "movies-dest-b")
	for _, rf := range []string{h.rootDir, rootA, rootB} {
		if err := os.MkdirAll(rf, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rf, err)
		}
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Concurrent",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Race Movie (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	relFile := "Race.Movie.2024.mkv"
	oldFile := filepath.Join(oldDir, relFile)
	if err := os.WriteFile(oldFile, []byte("race-video"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              994001,
		Title:               "Race Movie",
		SortTitle:           "race movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                oldDir,
		RootFolderPath:      h.rootDir,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	mfRow, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  relFile,
		Path:          oldFile,
		Size:          10,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	destA := filepath.Join(rootA, "Race Movie (2024)")
	destB := filepath.Join(rootB, "Race Movie (2024)")
	type moveOutcome struct {
		dest string
		err  error
	}
	baseMovie, err := h.srv.library.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie initial: %v", err)
	}
	start := make(chan struct{})
	outcomes := make(chan moveOutcome, 2)
	launch := func(root, dest string) {
		<-start
		updated := *baseMovie
		updated.RootFolderPath = root
		updated.Path = dest
		_, merr := h.srv.updateMovieWithOptionalMove(ctx, oldDir, updated, true)
		outcomes <- moveOutcome{dest: dest, err: merr}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); launch(rootA, destA) }()
	go func() { defer wg.Done(); launch(rootB, destB) }()
	close(start)
	wg.Wait()
	close(outcomes)

	var winnerDest, loserDest string
	var okCount, conflictCount int
	for out := range outcomes {
		if out.err == nil {
			okCount++
			winnerDest = out.dest
		} else {
			rec := httptest.NewRecorder()
			h.srv.writeMovieMutationError(rec, out.err, MovieResource{ID: movieRow.ID, Path: out.dest})
			if rec.Code != http.StatusConflict {
				t.Fatalf("expected 409 Conflict for losing move to %q, got %d (err=%v body=%s)", out.dest, rec.Code, out.err, rec.Body.String())
			}
			conflictCount++
			loserDest = out.dest
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected 1 success and 1 conflict, got ok=%d conflict=%d", okCount, conflictCount)
	}

	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != winnerDest {
		t.Fatalf("DB movie.path = %q, want winning dest %q", gotMovie.Path, winnerDest)
	}
	gotMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	wantWinFile := filepath.Join(winnerDest, relFile)
	if gotMF.Path != wantWinFile {
		t.Fatalf("DB movie_file.path = %q, want %q", gotMF.Path, wantWinFile)
	}
	if data, err := os.ReadFile(wantWinFile); err != nil || string(data) != "race-video" {
		t.Fatalf("winning file at %q mismatch: data=%q err=%v", wantWinFile, string(data), err)
	}
	if _, err := os.Stat(loserDest); !os.IsNotExist(err) {
		t.Fatalf("losing destination %q should not exist, stat err=%v", loserDest, err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("original source %q should no longer exist, stat err=%v", oldDir, err)
	}
}

func TestRotateAPIKeyKeepsImplicitDBPathWithEnvDataDir(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	envDataDir := filepath.Join(tmpDir, "env-library")
	if err := os.MkdirAll(envDataDir, 0o750); err != nil {
		t.Fatalf("mkdir envDataDir: %v", err)
	}
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	lookup := func(k string) (string, bool) {
		if k == "TELECINE_DATA_DIR" {
			return envDataDir, true
		}
		return "", false
	}

	cfg, err := config.LoadWithEnv(cfgPath, lookup)
	if err != nil {
		t.Fatalf("initial LoadWithEnv: %v", err)
	}
	wantDB := filepath.Join(envDataDir, "telecine.db")
	if cfg.DBPath != wantDB {
		t.Fatalf("initial DBPath = %q, want %q", cfg.DBPath, wantDB)
	}

	requireConfigDirectorySync(t, cfgPath)

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	rotatedKey := "rotated-env-data-dir-key-0123456"
	body, _ := json.Marshal(HostConfigResource{
		ID:                     1,
		BindAddress:            "*",
		Port:                   8080,
		InstanceName:           "Telecine",
		AuthenticationMethod:   config.AuthMethodForms,
		AuthenticationRequired: "enabled",
		APIKey:                 rotatedKey,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(body))
	req.Header.Set("X-Api-Key", cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/config/host status=%d body=%s", rec.Code, rec.Body.String())
	}

	envDataDir = t.TempDir()
	wantDB = filepath.Join(envDataDir, "telecine.db")
	reloaded, err := config.LoadWithEnv(cfgPath, lookup)
	if err != nil {
		t.Fatalf("reload config with TELECINE_DATA_DIR: %v", err)
	}
	if reloaded.APIKey != rotatedKey {
		t.Fatalf("reloaded APIKey = %q, want %q", reloaded.APIKey, rotatedKey)
	}
	if reloaded.DBPath != wantDB {
		t.Fatalf("reloaded DBPath = %q, want %q", reloaded.DBPath, wantDB)
	}
}

func TestMovieEditorMoveDeduplicatesRepeatedMovieIDs(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	destRoot := filepath.Join(h.tempDir, "movies-dedup-dest")
	if err := os.MkdirAll(destRoot, 0o750); err != nil {
		t.Fatalf("mkdir destRoot: %v", err)
	}
	for _, rf := range []string{h.rootDir, destRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Dedup",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	makeMovie := func(tmdbID int64, title string) (int64, string) {
		dir := filepath.Join(h.rootDir, fmt.Sprintf("%s (2024)", title))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		fileName := title + ".mkv"
		filePath := filepath.Join(dir, fileName)
		if err := os.WriteFile(filePath, []byte(title), 0o640); err != nil {
			t.Fatalf("write %s: %v", filePath, err)
		}
		row, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID:              tmdbID,
			Title:               title,
			SortTitle:           strings.ToLower(title),
			Year:                2024,
			Status:              "released",
			MinimumAvailability: "released",
			Monitored:           1,
			QualityProfileID:    qp.ID,
			Path:                dir,
			RootFolderPath:      h.rootDir,
			OriginalLanguageID:  1,
			GenresJson:          "[]",
			RatingsJson:         "{}",
			ImagesJson:          "[]",
			AddedAt:             formatTimeUTC(h.now),
		})
		if err != nil {
			t.Fatalf("CreateMovie %s: %v", title, err)
		}
		qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
		if _, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID:       row.ID,
			RelativePath:  fileName,
			Path:          filePath,
			Size:          int64(len(title)),
			DateAdded:     formatTimeUTC(h.now),
			QualityJson:   string(qJSON),
			LanguagesJson: `[{"id":1,"name":"English"}]`,
		}); err != nil {
			t.Fatalf("CreateMovieFile %s: %v", title, err)
		}
		return row.ID, filepath.Join(destRoot, fmt.Sprintf("%s (2024)", title))
	}

	id1, wantDir1 := makeMovie(995001, "Alpha")
	id2, wantDir2 := makeMovie(995002, "Beta")
	if id2 <= id1 {
		t.Fatalf("expected id2 (%d) > id1 (%d) to distinguish first-seen order from sorted ID order", id2, id1)
	}

	moveTrue := true
	rec := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{id2, id1, id2, id1},
		RootFolderPath: &destRoot,
		MoveFiles:      &moveTrue,
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v3/movie/editor with duplicate IDs status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	var resp []MovieResource
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode editor response: %v", err)
	}
	if len(resp) != 2 {
		t.Fatalf("expected 2 deduplicated results, got %d", len(resp))
	}
	if resp[0].ID != id2 || resp[1].ID != id1 {
		t.Fatalf("expected first-seen deduplicated IDs [%d %d], got [%d %d]", id2, id1, resp[0].ID, resp[1].ID)
	}
	if resp[0].Path != wantDir2 || resp[1].Path != wantDir1 {
		t.Fatalf("unexpected moved paths: got [%q %q], want [%q %q]", resp[0].Path, resp[1].Path, wantDir2, wantDir1)
	}
	for _, f := range []string{filepath.Join(wantDir1, "Alpha.mkv"), filepath.Join(wantDir2, "Beta.mkv")} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("expected moved file %q: %v", f, err)
		}
	}
}

func TestHostConfigRejectsSupersededAPIKeyWithoutExplicitIntent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := config.Default()
	cfg.DataDir = tmpDir
	const (
		key1 = "superseded-initial-key-111111111"
		key2 = "superseded-rotated-key-222222222"
		key3 = "superseded-migrated-key-33333333"
	)
	cfg.APIKey = key1
	if err := config.SaveAPIKey(cfgPath, cfg, key1); err != nil {
		t.Fatalf("SaveAPIKey: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Tab A loads host config while key1 is active.
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq.Header.Set("X-Api-Key", key1)
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/config/host status=%d", getRec.Code)
	}
	var staleHostCfg HostConfigResource
	if err := json.Unmarshal(getRec.Body.Bytes(), &staleHostCfg); err != nil {
		t.Fatalf("decode hostCfg: %v", err)
	}

	// Ordinary PUT without rotateApiKey/allowApiKeyChange must NOT rotate key1 -> key2.
	noIntentRec := httptest.NewRecorder()
	noIntentReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, key2)))
	noIntentReq.Header.Set("X-Api-Key", key1)
	noIntentReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(noIntentRec, noIntentReq)
	if noIntentRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when rotating key without explicit intent, got %d (%s)", noIntentRec.Code, noIntentRec.Body.String())
	}
	if srv.CurrentAPIKey() != key1 {
		t.Fatalf("live API key mutated without explicit intent: got %q, want %q", srv.CurrentAPIKey(), key1)
	}

	// Tab B explicitly rotates key1 -> key2.
	rotRec := httptest.NewRecorder()
	rotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, key2)))
	rotReq.Header.Set("X-Api-Key", key1)
	rotReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusAccepted {
		t.Fatalf("rotate key1->key2 status=%d body=%s", rotRec.Code, rotRec.Body.String())
	}

	// Verify persisted superseded fingerprints contain SHA-256 of key1 and NEVER plaintext keys.
	fpRow, err := st.ReadQueries().GetSetting(ctx, settingKeySupersededAPIKeys)
	if err != nil {
		t.Fatalf("GetSetting(%s): %v", settingKeySupersededAPIKeys, err)
	}
	if strings.Contains(fpRow.ValueJson, key1) || strings.Contains(fpRow.ValueJson, key2) {
		t.Fatalf("superseded_api_key_fingerprints leaked plaintext API key: %s", fpRow.ValueJson)
	}
	var gotFingerprints []string
	if err := json.Unmarshal([]byte(fpRow.ValueJson), &gotFingerprints); err != nil {
		t.Fatalf("unmarshal superseded_api_key_fingerprints: %v (%s)", err, fpRow.ValueJson)
	}
	wantKey1Digest := fmt.Sprintf("%x", sha256.Sum256([]byte(key1)))
	if len(gotFingerprints) != 1 || gotFingerprints[0] != wantKey1Digest {
		t.Fatalf("superseded_api_key_fingerprints = %v, want [%s]", gotFingerprints, wantKey1Digest)
	}

	// Tab A submits stale host config (still carrying superseded key1) without explicit restore intent.
	staleHostCfg.LogLevel = "debug"
	staleBody, _ := json.Marshal(staleHostCfg)
	staleRec := httptest.NewRecorder()
	staleReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", bytes.NewReader(staleBody))
	staleReq.Header.Set("X-Api-Key", key2)
	staleReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for stale superseded API key, got %d (%s)", staleRec.Code, staleRec.Body.String())
	}
	if srv.CurrentAPIKey() != key2 {
		t.Fatalf("live API key reverted to %q, want %q", srv.CurrentAPIKey(), key2)
	}

	// Even with ?rotateApiKey=true, a superseded key requires ?allowSupersededApiKey=true.
	staleRotRec := httptest.NewRecorder()
	staleRotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(staleBody))
	staleRotReq.Header.Set("X-Api-Key", key2)
	staleRotReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(staleRotRec, staleRotReq)
	if staleRotRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for superseded key even with rotateApiKey=true, got %d (%s)", staleRotRec.Code, staleRotRec.Body.String())
	}

	// Restart server against the same persisted DB and config.yaml (now holding key2).
	restartedCfg, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config for restart: %v", err)
	}
	srv2, err := NewServer(ServerConfig{
		Config:     &restartedCfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer after restart: %v", err)
	}
	if srv2.CurrentAPIKey() != key2 {
		t.Fatalf("restarted server active key = %q, want %q", srv2.CurrentAPIKey(), key2)
	}

	// Replaying the stale pre-rotation snapshot against the restarted server must still return 409.
	for _, targetURL := range []string{"/api/v3/config/host", "/api/v3/config/host?rotateApiKey=true"} {
		replayRec := httptest.NewRecorder()
		replayReq := httptest.NewRequest(http.MethodPut, targetURL, bytes.NewReader(staleBody))
		replayReq.Header.Set("X-Api-Key", key2)
		replayReq.Header.Set("Content-Type", "application/json")
		srv2.ServeHTTP(replayRec, replayReq)
		if replayRec.Code != http.StatusConflict {
			t.Fatalf("restarted server PUT %s with stale key1 status=%d, want 409 (%s)", targetURL, replayRec.Code, replayRec.Body.String())
		}
		if srv2.CurrentAPIKey() != key2 {
			t.Fatalf("restarted server active key changed to %q, want %q", srv2.CurrentAPIKey(), key2)
		}
	}

	// Migration preserveApiKey rotation (key2 -> key3) must also persist key2's fingerprint across restart.
	migrationReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/radarr", nil)
	migrationReq.Header.Set("X-Api-Key", key2)
	if _, err := srv2.activatePreservedAPIKey(httptest.NewRecorder(), migrationReq, key3); err != nil {
		t.Fatalf("activatePreservedAPIKey key2->key3: %v", err)
	}
	restartedCfg3, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config after migration rotation: %v", err)
	}
	srv3, err := NewServer(ServerConfig{
		Config:     &restartedCfg3,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer after migration rotation: %v", err)
	}
	staleKey2Rec := httptest.NewRecorder()
	staleKey2Req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, key2)))
	staleKey2Req.Header.Set("X-Api-Key", key3)
	staleKey2Req.Header.Set("Content-Type", "application/json")
	srv3.ServeHTTP(staleKey2Rec, staleKey2Req)
	if staleKey2Rec.Code != http.StatusConflict {
		t.Fatalf("restarted server accepted superseded key2 after migration rotation: status=%d (%s)", staleKey2Rec.Code, staleKey2Rec.Body.String())
	}

	// ?allowSupersededApiKey=true alone must NOT authorize a never-used key (#6).
	const neverUsedKey = "never-used-key-9999999999999999"
	neverUsedRec := httptest.NewRecorder()
	neverUsedReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?allowSupersededApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, neverUsedKey)))
	neverUsedReq.Header.Set("X-Api-Key", key3)
	neverUsedReq.Header.Set("Content-Type", "application/json")
	srv3.ServeHTTP(neverUsedRec, neverUsedReq)
	if neverUsedRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when allowSupersededApiKey=true is paired with never-used key, got %d (%s)", neverUsedRec.Code, neverUsedRec.Body.String())
	}
	if srv3.CurrentAPIKey() != key3 {
		t.Fatalf("live API key changed to %q with never-used key under allowSupersededApiKey=true, want %q", srv3.CurrentAPIKey(), key3)
	}

	// Explicit intent (?allowSupersededApiKey=true) restores key1 and supersedes key3.
	restoreRec := httptest.NewRecorder()
	restoreReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?allowSupersededApiKey=true", bytes.NewReader(staleBody))
	restoreReq.Header.Set("X-Api-Key", key3)
	restoreReq.Header.Set("Content-Type", "application/json")
	srv3.ServeHTTP(restoreRec, restoreReq)
	if restoreRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 with allowSupersededApiKey=true, got %d (%s)", restoreRec.Code, restoreRec.Body.String())
	}
	if srv3.CurrentAPIKey() != key1 {
		t.Fatalf("live API key = %q, want restored %q", srv3.CurrentAPIKey(), key1)
	}
	reloaded, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.APIKey != key1 {
		t.Fatalf("persisted API key = %q, want restored %q", reloaded.APIKey, key1)
	}
}

func TestHostConfigKeyRotationPreservesFormsSessionExpiry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	pwHash, err := config.HashPassword("s3cret-pass")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	const (
		key1 = "session-rotate-key-111111111111"
		key2 = "session-rotate-key-222222222222"
	)
	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.APIKey = key1
	cfg.AuthMethod = config.AuthMethodForms
	cfg.AuthUsername = "admin"
	cfg.AuthPasswordHash = pwHash
	if err := config.SaveAPIKey(cfgPath, cfg, key1); err != nil {
		t.Fatalf("SaveAPIKey: %v", err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Log in with rememberMe=false -> 7-day session.
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", strings.NewReader(`{"username":"admin","password":"s3cret-pass","rememberMe":false}`))
	loginReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v3/auth/login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var origCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == config.SessionCookieName {
			origCookie = c
			break
		}
	}
	if origCookie == nil || origCookie.Value == "" {
		t.Fatalf("expected session cookie from login")
	}
	origSecret := config.SessionSecret(key1, pwHash)
	origExp, ok := config.VerifySessionTokenExpiry(origCookie.Value, "admin", origSecret, now)
	if !ok {
		t.Fatalf("original session token failed verification")
	}
	wantExp := now.Add(sessionDurationDefault)
	if !origExp.Equal(wantExp) {
		t.Fatalf("original session expiry = %v, want %v", origExp, wantExp)
	}

	// Advance clock by 5 days so only 2 days remain, then rotate API key using only the forms session cookie.
	now = now.Add(5 * 24 * time.Hour)
	rotRec := httptest.NewRecorder()
	rotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, key2)))
	rotReq.Header.Set("Content-Type", "application/json")
	rotReq.AddCookie(origCookie)
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/config/host?rotateApiKey=true status=%d body=%s", rotRec.Code, rotRec.Body.String())
	}

	var rotatedCookie *http.Cookie
	for _, c := range rotRec.Result().Cookies() {
		if c.Name == config.SessionCookieName {
			rotatedCookie = c
			break
		}
	}
	if rotatedCookie == nil || rotatedCookie.Value == "" {
		t.Fatalf("expected replacement session cookie after API key rotation")
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	checkReq.AddCookie(rotatedCookie)
	if !srv.ValidateBrowserSession(checkReq) {
		t.Fatal("replacement session token failed verification under rotated key")
	}
	if !rotatedCookie.Expires.Equal(origExp) {
		t.Fatalf("rotated session expiry = %v, want preserved %v (must not extend session)", rotatedCookie.Expires, origExp)
	}
	wantMaxAge := int(origExp.Sub(now) / time.Second)
	if rotatedCookie.MaxAge != wantMaxAge {
		t.Fatalf("rotated session cookie MaxAge = %d, want remaining %d", rotatedCookie.MaxAge, wantMaxAge)
	}

	// Once the original 7-day expiry elapses, the rotated cookie must be rejected.
	now = origExp.Add(time.Second)
	expiredRec := httptest.NewRecorder()
	expiredReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	expiredReq.AddCookie(rotatedCookie)
	srv.ServeHTTP(expiredRec, expiredReq)
	if expiredRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after original session expiry, got %d (%s)", expiredRec.Code, expiredRec.Body.String())
	}
}

func TestPushReleaseValidatesMagnetURLScheme(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)

	for _, tc := range []struct {
		name string
		body ReleaseResource
	}{
		{
			name: "invalid magnetUrl alone",
			body: ReleaseResource{
				Title:     "Test.Movie.2024.1080p.BluRay.x264-GRP",
				MagnetURL: "file:///etc/passwd",
				Protocol:  "torrent",
			},
		},
		{
			name: "invalid magnetUrl paired with valid downloadUrl",
			body: ReleaseResource{
				Title:       "Test.Movie.2024.1080p.BluRay.x264-GRP",
				DownloadURL: "https://tracker.example/download/123.torrent",
				MagnetURL:   "http://tracker.example/not-a-magnet",
				Protocol:    "torrent",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.doRaw(t, http.MethodPost, "/api/v3/release/push", tc.body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST /api/v3/release/push status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
			}
			var failures []ValidationFailure
			if err := json.Unmarshal(rec.Body.Bytes(), &failures); err != nil {
				t.Fatalf("decode validation failures: %v (%s)", err, rec.Body.String())
			}
			found := false
			for _, f := range failures {
				if f.PropertyName == "magnetUrl" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected magnetUrl validation failure, got %+v", failures)
			}
		})
	}

	// Valid magnetUrl passes validation.
	okRec := h.doRaw(t, http.MethodPost, "/api/v3/release/push", ReleaseResource{
		Title:     "Test.Movie.2024.1080p.BluRay.x264-GRP",
		MagnetURL: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		Protocol:  "torrent",
	}, true)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid magnetUrl push, got %d (%s)", okRec.Code, okRec.Body.String())
	}
}

func TestMigrationHonorsEnvManagedAPIKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	const (
		fileKey = "file-key-00000000000000000000000"
		envKey  = "env-key-999999999999999999999999"
	)
	initialYAML := "host: 127.0.0.1\nport: 8080\ndata_dir: " + tmpDir + "\ndb_path: " + filepath.Join(tmpDir, "telecine.db") + "\napi_key: " + fileKey + "\nauth_method: forms\n"
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}
	cfg, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		if k == "TELECINE_API_KEY" {
			return envKey, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	radarrZip := buildTestRadarrBackupZip(t, "radarr-backup-key-11111111111111")
	rRec := doMultipartMigration(t, srv, envKey, "radarr.zip", radarrZip, map[string]string{
		"dryRun":         "false",
		"preserveApiKey": "true",
	})
	if rRec.Code != http.StatusConflict {
		t.Fatalf("radarr migration with env-managed key status=%d, want 409 (%s)", rRec.Code, rRec.Body.String())
	}
	if movies, err := st.ReadQueries().ListMovies(ctx); err != nil {
		t.Fatalf("ListMovies after rejected radarr migration: %v", err)
	} else if len(movies) != 0 {
		t.Fatalf("expected 0 movies imported after rejected radarr migration, got %d", len(movies))
	}

	sonarrZip := buildTestSonarrBackupZip(t, "sonarr-backup-key-22222222222222")
	sRec := doAppMultipartMigration(t, srv, "/api/v3/migration/sonarr", envKey, "file", "sonarr.zip", sonarrZip, map[string]string{
		"dryRun":         "false",
		"preserveApiKey": "true",
	})
	if sRec.Code != http.StatusConflict {
		t.Fatalf("sonarr migration with env-managed key status=%d, want 409 (%s)", sRec.Code, sRec.Body.String())
	}
	if series, err := st.ReadQueries().ListSeries(ctx); err != nil {
		t.Fatalf("ListSeries after rejected sonarr migration: %v", err)
	} else if len(series) != 0 {
		t.Fatalf("expected 0 series imported after rejected sonarr migration, got %d", len(series))
	}

	prowlarrZip := buildTestProwlarrBackupZip(t, "prowlarr-backup-key-333333333333")
	pRec := doAppMultipartMigration(t, srv, "/api/v3/migration/prowlarr", envKey, "file", "prowlarr.zip", prowlarrZip, map[string]string{
		"dryRun":         "false",
		"preserveApiKey": "true",
	})
	if pRec.Code != http.StatusConflict {
		t.Fatalf("prowlarr migration with env-managed key status=%d, want 409 (%s)", pRec.Code, pRec.Body.String())
	}
	if indexers, err := st.ReadQueries().ListIndexers(ctx); err != nil {
		t.Fatalf("ListIndexers after rejected prowlarr migration: %v", err)
	} else if len(indexers) != 0 {
		t.Fatalf("expected 0 indexers imported after rejected prowlarr migration, got %d", len(indexers))
	}

	// Direct activatePreservedAPIKey call must also honor TELECINE_API_KEY.
	activationReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/radarr", nil)
	activationReq.Header.Set("X-Api-Key", cfg.APIKey)
	if _, err := srv.activatePreservedAPIKey(httptest.NewRecorder(), activationReq, "override-key"); !errors.Is(err, errAPIKeyManagedByEnv) {
		t.Fatalf("activatePreservedAPIKey err=%v, want errAPIKeyManagedByEnv", err)
	}

	if srv.CurrentAPIKey() != envKey {
		t.Fatalf("live API key mutated: got %q, want %q", srv.CurrentAPIKey(), envKey)
	}
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if string(rawCfg) != initialYAML {
		t.Fatalf("config.yaml was unexpectedly modified:\ngot:\n%s\nwant:\n%s", string(rawCfg), initialYAML)
	}
}

func TestMoveMovieAllowsAliasPathEditOfSameDirectory(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	aliasRoot := filepath.Join(h.tempDir, "movies-alias")
	if err := os.Symlink(h.rootDir, aliasRoot); err != nil {
		t.Fatalf("symlink aliasRoot: %v", err)
	}
	for _, rf := range []string{h.rootDir, aliasRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Alias",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	realDir := filepath.Join(h.rootDir, "Alias Movie (2024)")
	aliasDir := filepath.Join(aliasRoot, "Alias Movie (2024)")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatalf("mkdir realDir: %v", err)
	}
	relFile := "Alias.Movie.2024.mkv"
	if err := os.WriteFile(filepath.Join(realDir, relFile), []byte("alias-video"), 0o640); err != nil {
		t.Fatalf("write movie file: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              997001,
		Title:               "Alias Movie",
		SortTitle:           "alias movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                aliasDir,
		RootFolderPath:      aliasRoot,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	mfRow, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  relFile,
		Path:          filepath.Join(aliasDir, relFile),
		Size:          11,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Edit movie path from symlinked aliasRoot to canonical h.rootDir with moveFiles=true.
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           997001,
		Title:            "Alias Movie",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   h.rootDir,
		Path:             realDir,
	}, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT alias->canonical with moveFiles=true status=%d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}

	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != realDir || gotMovie.RootFolderPath != h.rootDir {
		t.Fatalf("movie path/root = %q / %q, want %q / %q", gotMovie.Path, gotMovie.RootFolderPath, realDir, h.rootDir)
	}
	gotMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	wantFilePath := filepath.Join(realDir, relFile)
	if gotMF.Path != wantFilePath {
		t.Fatalf("movie_file path = %q, want %q", gotMF.Path, wantFilePath)
	}
	if data, err := os.ReadFile(wantFilePath); err != nil || string(data) != "alias-video" {
		t.Fatalf("movie file damaged after alias edit: data=%q err=%v", string(data), err)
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
