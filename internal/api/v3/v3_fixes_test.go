package v3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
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

func moveDirOnDisk(ctx context.Context, oldPath, newPath string) (moveDirResult, error) {
	return moveDirOnDiskWithJournal(ctx, oldPath, newPath, movieMoveJournalHooks{})
}

func TestCopyDirPreservingModesKeepsSource(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	copySrc := filepath.Join(tmp, "exdev-src")
	copyDst := filepath.Join(tmp, "exdev-dst")
	if err := os.MkdirAll(filepath.Join(copySrc, "sub"), 0o750); err != nil {
		t.Fatalf("mkdir copySrc: %v", err)
	}
	requireMovieMoveCopy(t, copySrc)
	if err := os.WriteFile(filepath.Join(copySrc, "sub", "a.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatalf("write copySrc file: %v", err)
	}
	if err := copyDirPreservingModes(context.Background(), copySrc, copyDst); err != nil {
		t.Fatalf("copyDirPreservingModes: %v", err)
	}
	for _, dir := range []string{copySrc, copyDst} {
		got, err := os.ReadFile(filepath.Join(dir, "sub", "a.mkv"))
		if err != nil || string(got) != "video" {
			t.Fatalf("movie file under %s: bytes=%q err=%v", dir, got, err)
		}
	}
}

func requireMovieMoveMountChecker(t *testing.T, root string) {
	t.Helper()
	if !wantMovieMoveMountChecker {
		t.Skip("platform does not support mount boundary verification")
	}
	info, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newMountBoundaryChecker(root, info, false); err != nil {
		t.Fatalf("initialize mount boundary checker: %v", err)
	}
}

func requireMovieMoveCopy(t *testing.T, root string) {
	t.Helper()
	requireMovieMoveMountChecker(t, root)
	switch runtime.GOOS {
	case "linux", "android", "darwin", "ios":
	default:
		t.Skip("platform does not support checking copied movie access controls")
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

func TestCopyDirAndRemoveExclusiveDestinationAndNoSymlinks(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	requireMovieMoveCopy(t, tmp)

	// 1) Existing destination must NOT be merged into or removed when reservation fails.
	src1 := filepath.Join(tmp, "src1")
	dst1 := filepath.Join(tmp, "dst1")
	if err := os.MkdirAll(src1, 0o750); err != nil {
		t.Fatalf("mkdir src1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src1, "movie.mkv"), []byte("src-bytes"), 0o640); err != nil {
		t.Fatalf("write src1 file: %v", err)
	}
	if err := os.MkdirAll(dst1, 0o750); err != nil {
		t.Fatalf("mkdir dst1: %v", err)
	}
	sentinelPath := filepath.Join(dst1, "existing-owner.mkv")
	if err := os.WriteFile(sentinelPath, []byte("owner-bytes"), 0o640); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	if err := copyDirPreservingModes(context.Background(), src1, dst1); err == nil {
		t.Fatalf("expected copyDirPreservingModes to fail when destination already exists")
	}
	gotSentinel, err := os.ReadFile(sentinelPath)
	if err != nil || string(gotSentinel) != "owner-bytes" {
		t.Fatalf("existing destination tree was damaged or removed: err=%v data=%q", err, string(gotSentinel))
	}
	if _, err := os.Lstat(filepath.Join(dst1, "movie.mkv")); !os.IsNotExist(err) {
		t.Fatalf("rejected copy merged movie.mkv into existing dst1: lstat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(src1, "movie.mkv")); err != nil {
		t.Fatalf("source directory should remain intact after failed reservation: %v", err)
	}

	// 2) External symlink in source tree must be rejected without dereferencing or deleting source.
	outside := filepath.Join(tmp, "outside-secret.txt")
	if err := os.WriteFile(outside, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	src2 := filepath.Join(tmp, "src2")
	dst2 := filepath.Join(tmp, "dst2")
	if err := os.MkdirAll(src2, 0o750); err != nil {
		t.Fatalf("mkdir src2: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(src2, "leak.mkv")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := copyDirPreservingModes(context.Background(), src2, dst2); err == nil {
		t.Fatalf("expected copyDirPreservingModes to reject symlink entry")
	}
	if _, err := os.Stat(dst2); !os.IsNotExist(err) {
		t.Fatalf("reserved dst2 should be cleaned up after symlink rejection, stat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(src2, "leak.mkv")); err != nil {
		t.Fatalf("src2 should remain intact after symlink rejection: %v", err)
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

func TestCrossDeviceMoveStagesAtomicallyAndSurvivesCleanupFailure(t *testing.T) {
	// Not parallel: overrides package-level renameMovieDirFn and removeStagedSourceFn hooks.
	origRename := renameMovieDirFn
	origRemove := removeStagedSourceFn
	t.Cleanup(func() {
		renameMovieDirFn = origRename
		removeStagedSourceFn = origRemove
	})

	h := newAPITestHarness(t)
	requireMovieMoveCopy(t, h.rootDir)
	ctx := context.Background()

	newRoot := filepath.Join(h.tempDir, "movies-exdev")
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
		Name:           "HD-EXDEV",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "EXDEV Movie (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "EXDEV.Movie.2024.mkv")
	if err := os.WriteFile(oldFile, []byte("exdev-video"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              993001,
		Title:               "EXDEV Movie",
		SortTitle:           "exdev movie",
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
		RelativePath:  "EXDEV.Movie.2024.mkv",
		Path:          oldFile,
		Size:          11,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	newDir := filepath.Join(newRoot, "EXDEV Movie (2024)")
	// Simulate EXDEV only for cross-root renames; allow same-parent staging/restoring renames.
	renameMovieDirFn = func(src, dst string) error {
		if filepath.Dir(src) != filepath.Dir(dst) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		}
		return os.Rename(src, dst)
	}

	if _, err := h.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER require_durable_move_journal_insert
		BEFORE INSERT ON settings
		WHEN NEW.key GLOB 'pending_movie_move:*' AND (SELECT synchronous FROM pragma_synchronous) <> 2
		BEGIN
			SELECT RAISE(ABORT, 'movie move journal requires synchronous=FULL');
		END;
		CREATE TRIGGER require_durable_move_journal_update
		BEFORE UPDATE ON settings
		WHEN NEW.key GLOB 'pending_movie_move:*' AND (SELECT synchronous FROM pragma_synchronous) <> 2
		BEGIN
			SELECT RAISE(ABORT, 'movie move journal requires synchronous=FULL');
		END;
		CREATE TRIGGER require_durable_movie_path_update
		BEFORE UPDATE OF path ON movies
		WHEN NEW.path <> OLD.path AND (SELECT synchronous FROM pragma_synchronous) <> 2
		BEGIN
			SELECT RAISE(ABORT, 'movie path update requires synchronous=FULL');
		END;
	`); err != nil {
		t.Fatalf("install movie move durability checks: %v", err)
	}

	// 1) When DB transaction fails during EXDEV move, staged source is atomically restored and copy is removed.
	if _, err := h.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_exdev_mf_update
		BEFORE UPDATE ON movie_files
		BEGIN
			SELECT RAISE(ABORT, 'simulated exdev db tx failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	failRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           993001,
		Title:            "EXDEV Movie",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   newRoot,
		Path:             newDir,
	}, true)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on EXDEV DB tx failure, got %d (%s)", failRec.Code, failRec.Body.String())
	}
	if !strings.Contains(failRec.Body.String(), "simulated exdev db tx failure") {
		t.Fatalf("expected injected EXDEV DB trigger failure in response body, got %s", failRec.Body.String())
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected original file restored atomically from staging: %v", err)
	}
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Fatalf("expected copied newDir removed after EXDEV rollback, stat err=%v", err)
	}
	if _, err := h.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_exdev_mf_update`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// 2) When DB commits and post-commit staged source cleanup fails, DB still points to the complete copy at newDir.
	var cleanupAttemptedPath string
	removeStagedSourceFn = func(path string, _ movieMoveMountCheck) error {
		cleanupAttemptedPath = path
		return errors.New("simulated staged source removal EIO")
	}
	okRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           993001,
		Title:            "EXDEV Movie",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   newRoot,
		Path:             newDir,
	}, true)
	if okRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 even if post-commit staged cleanup fails, got %d (%s)", okRec.Code, okRec.Body.String())
	}
	if cleanupAttemptedPath == "" {
		t.Fatalf("expected removeStagedSourceFn to be called after commit")
	}
	if filepath.Clean(cleanupAttemptedPath) == filepath.Clean(newDir) || filepath.Clean(cleanupAttemptedPath) == filepath.Clean(oldDir) {
		t.Fatalf("cleanup targeted %q instead of staged source directory (old=%q, live=%q)", cleanupAttemptedPath, oldDir, newDir)
	}
	resolvedRootDir, err := filepath.EvalSymlinks(h.rootDir)
	if err != nil {
		resolvedRootDir = filepath.Clean(h.rootDir)
	}
	if filepath.Dir(cleanupAttemptedPath) != resolvedRootDir {
		t.Fatalf("cleanup target parent = %q, want source root %q", filepath.Dir(cleanupAttemptedPath), resolvedRootDir)
	}
	if !strings.HasPrefix(filepath.Base(cleanupAttemptedPath), ".telecine-moving-") {
		t.Fatalf("cleanup target basename %q does not match staging prefix", filepath.Base(cleanupAttemptedPath))
	}
	if _, err := os.Stat(filepath.Join(cleanupAttemptedPath, "EXDEV.Movie.2024.mkv")); err != nil {
		t.Fatalf("expected staged source file to remain at %q when cleanup fails: %v", cleanupAttemptedPath, err)
	}
	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != newDir {
		t.Fatalf("DB movie.path = %q, want %q", gotMovie.Path, newDir)
	}
	gotMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	wantNewFile := filepath.Join(newDir, "EXDEV.Movie.2024.mkv")
	if gotMF.Path != wantNewFile {
		t.Fatalf("DB movie_file.path = %q, want %q", gotMF.Path, wantNewFile)
	}
	gotData, err := os.ReadFile(wantNewFile)
	if err != nil || string(gotData) != "exdev-video" {
		t.Fatalf("moved copy at %q mismatch: data=%q err=%v", wantNewFile, string(gotData), err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected original oldDir staged away from %q, stat err=%v", oldDir, err)
	}
	journalKey := pendingMovieMoveSettingKey(movieRow.ID)
	journal, err := h.store.ReadQueries().GetSetting(ctx, journalKey)
	if err != nil {
		t.Fatalf("load move journal after cleanup failure: %v", err)
	}

	// Both delete routes must leave the movie and its files intact if staged cleanup still fails.
	deleteFiles := true
	for _, req := range []struct {
		path string
		body any
	}{
		{fmt.Sprintf("/api/v3/movie/%d?deleteFiles=true", movieRow.ID), nil},
		{"/api/v3/movie/editor", MovieEditorResource{MovieIDs: []int64{movieRow.ID}, DeleteFiles: &deleteFiles}},
	} {
		rec := h.doRaw(t, http.MethodDelete, req.path, req.body, true)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "simulated staged source removal EIO") {
			t.Fatalf("DELETE %s with pending cleanup: status %d, body %s", req.path, rec.Code, rec.Body.String())
		}
		if _, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID); err != nil {
			t.Fatalf("DELETE removed movie with pending cleanup: %v", err)
		}
		if _, err := os.Stat(wantNewFile); err != nil {
			t.Fatalf("DELETE removed the active movie file with pending cleanup: %v", err)
		}
	}
	journal, err = h.store.ReadQueries().GetSetting(ctx, journalKey)
	if err != nil {
		t.Fatalf("delete cleared the pending journal despite cleanup failure: %v", err)
	}

	// 3) Each startup cleanup attempt must commit a different journal value under FULL,
	// including when the previous recovery also reached cleanup but could not finish it.
	restartedCfg := config.Default()
	restartedCfg.APIKey = h.srv.CurrentAPIKey()
	restartedCfg.DataDir = h.tempDir
	for _, retryFails := range []bool{true, false} {
		attempted := false
		removeStagedSourceFn = func(path string, checkMount movieMoveMountCheck) error {
			attempted = true
			current, err := h.store.ReadQueries().GetSetting(ctx, journalKey)
			if err != nil || current.ValueJson == journal.ValueJson {
				t.Fatalf("staged source cleanup started without a fresh journal value: %v", err)
			}
			journal = current
			if retryFails {
				return errors.New("simulated staged source removal EIO")
			}
			return origRemove(path, checkMount)
		}
		if _, err := NewServer(ServerConfig{
			Config:  &restartedCfg,
			Store:   h.store,
			Library: h.srv.library,
		}); err != nil {
			t.Fatalf("NewServer startup recovery after committed cleanup failure: %v", err)
		}
		if !attempted {
			t.Fatal("startup recovery did not attempt staged source cleanup")
		}
	}
	if _, err := os.Lstat(cleanupAttemptedPath); !os.IsNotExist(err) {
		t.Fatalf("expected restart recovery to remove staged source %q, stat err=%v", cleanupAttemptedPath, err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected restart recovery to delete pending move journal, err=%v", err)
	}
	gotAfterRestart, err := os.ReadFile(wantNewFile)
	if err != nil || string(gotAfterRestart) != "exdev-video" {
		t.Fatalf("destination payload after restart recovery = %q (err=%v), want exdev-video", string(gotAfterRestart), err)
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
		_, _, merr := h.srv.updateMovieWithOptionalMove(ctx, oldDir, updated, true)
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

func TestStageSourceDirBoundsLongBasename(t *testing.T) {
	// Not parallel: overrides renameMovieDirFn to exercise EXDEV move path too.
	origRename := renameMovieDirFn
	t.Cleanup(func() { renameMovieDirFn = origRename })

	tmp := t.TempDir()
	requireMovieMoveCopy(t, tmp)
	srcRoot := filepath.Join(tmp, "src-root")
	dstRoot := filepath.Join(tmp, "dst-root")
	for _, d := range []string{srcRoot, dstRoot} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// 240-byte valid directory basename: appending ".<base>.telecine-moving-<16hex>" would exceed 255 bytes.
	longName := strings.Repeat("a", 233) + " (2024)"
	if len(longName) != 240 {
		t.Fatalf("test setup error: len(longName) = %d, want 240", len(longName))
	}
	srcDir := filepath.Join(srcRoot, longName)
	dstDir := filepath.Join(dstRoot, longName)
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatalf("mkdir long srcDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "movie.mkv"), []byte("long-name-video"), 0o640); err != nil {
		t.Fatalf("write movie file: %v", err)
	}

	renameMovieDirFn = func(src, dst string) error {
		if filepath.Dir(src) != filepath.Dir(dst) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		}
		return os.Rename(src, dst)
	}

	res, err := moveDirOnDisk(context.Background(), srcDir, dstDir)
	if err != nil {
		t.Fatalf("moveDirOnDisk with 240-byte basename failed: %v", err)
	}
	if !res.moved || res.stagedOldPath == "" {
		t.Fatalf("expected moved=true and non-empty stagedOldPath, got %+v", res)
	}
	stagedBase := filepath.Base(res.stagedOldPath)
	if !strings.HasPrefix(stagedBase, ".telecine-moving-") {
		t.Fatalf("staged basename %q missing .telecine-moving- prefix", stagedBase)
	}
	if len(stagedBase) > 40 {
		t.Fatalf("staged basename %q length %d is not bounded independently of movie title", stagedBase, len(stagedBase))
	}
	if filepath.Dir(res.stagedOldPath) != srcRoot {
		t.Fatalf("staged dir parent = %q, want %q", filepath.Dir(res.stagedOldPath), srcRoot)
	}
	if data, err := os.ReadFile(filepath.Join(dstDir, "movie.mkv")); err != nil || string(data) != "long-name-video" {
		t.Fatalf("copied file mismatch: data=%q err=%v", string(data), err)
	}
	if err := cleanupTestMovieMoveDir(t, res.stagedOldPath); err != nil {
		t.Fatalf("cleanup staged dir: %v", err)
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

func TestNonMovingEditRejectsStalePreMoveSnapshot(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	destRoot := filepath.Join(h.tempDir, "movies-stale-edit-dest")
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
		Name:           "HD-StaleEdit",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Stale Edit (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "Stale.Edit.2024.mkv")
	if err := os.WriteFile(oldFile, []byte("video"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              996001,
		Title:               "Stale Edit",
		SortTitle:           "stale edit",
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

	// Capture a pre-move snapshot (as handleUpdateMovie does before waiting on the movie lock).
	staleSnapshot, err := h.srv.library.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}

	pending := pendingMovieMoveRecord{
		MovieID: movieRow.ID, Mode: pendingMoveModeCrossDevice, OriginalPath: oldDir,
		StagingPath: filepath.Join(h.rootDir, ".telecine-moving-unverified-edit"),
		DestPath:    filepath.Join(destRoot, "Pending"),
	}
	if err := os.Mkdir(pending.StagingPath, 0o750); err != nil {
		t.Fatalf("mkdir pending stage fixture: %v", err)
	}
	if err := h.srv.savePendingMovieMove(ctx, pending); err != nil {
		t.Fatalf("save pending move: %v", err)
	}
	nonMovingEdit := *staleSnapshot
	nonMovingEdit.Path = filepath.Join(h.rootDir, "Non-moving edit")
	if _, _, err := h.srv.updateMovieWithOptionalMove(ctx, oldDir, nonMovingEdit, false); !errors.Is(err, errMovieDirMoveFailed) {
		t.Fatalf("non-moving edit with unresolved journal got %v, want move error", err)
	}
	if got, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID); err != nil || got.Path != oldDir {
		t.Fatalf("non-moving edit changed pending movie path: path=%q err=%v", got.Path, err)
	}
	if err := os.Remove(pending.StagingPath); err != nil {
		t.Fatalf("remove pending stage fixture: %v", err)
	}

	// Commit a move to destRoot.
	destDir := filepath.Join(destRoot, "Stale Edit (2024)")
	moveUpdated := *staleSnapshot
	moveUpdated.RootFolderPath = destRoot
	moveUpdated.Path = destDir
	if _, moved, err := h.srv.updateMovieWithOptionalMove(ctx, oldDir, moveUpdated, true); err != nil || !moved {
		t.Fatalf("move failed: moved=%v err=%v", moved, err)
	}

	// Now run an ordinary non-moving edit (toggle Monitored) using the stale pre-move snapshot.
	staleEdit := *staleSnapshot
	staleEdit.Monitored = false
	_, _, editErr := h.srv.updateMovieWithOptionalMove(ctx, staleSnapshot.Path, staleEdit, false)
	if editErr == nil {
		t.Fatalf("expected conflict error for stale non-moving edit after move, got nil")
	}
	rec := httptest.NewRecorder()
	h.srv.writeMovieMutationError(rec, editErr, MovieResource{ID: movieRow.ID, Path: staleEdit.Path})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for stale non-moving edit, got %d (err=%v body=%s)", rec.Code, editErr, rec.Body.String())
	}

	// Verify the movie row was NOT reverted back to oldDir or unmonitored.
	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie after rejected edit: %v", err)
	}
	if gotMovie.Path != destDir || gotMovie.RootFolderPath != destRoot {
		t.Fatalf("movie path/root reverted by stale edit: path=%q root=%q, want %q / %q", gotMovie.Path, gotMovie.RootFolderPath, destDir, destRoot)
	}
	if gotMovie.Monitored != 1 {
		t.Fatalf("movie monitored mutated by rejected stale edit: got %d, want 1", gotMovie.Monitored)
	}

	// A stale snapshot can also contain an empty path if another edit assigned the first path.
	staleEdit.Path = filepath.Join(h.rootDir, "Stale first path edit")
	if _, _, err := h.srv.updateMovieWithOptionalMove(ctx, "", staleEdit, false); !errors.Is(err, library.ErrMoviePathConflict) {
		t.Fatalf("edit with stale empty path = %v, want ErrMoviePathConflict", err)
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

func TestCrossDeviceCopyCancelsWithContext(t *testing.T) {
	// Not parallel: overrides renameMovieDirFn and sameMountBoundaryFn hooks.
	origRename := renameMovieDirFn
	origSameMount := sameMountBoundaryFn
	t.Cleanup(func() {
		renameMovieDirFn = origRename
		sameMountBoundaryFn = origSameMount
	})

	t.Run("already canceled before copy starts", func(t *testing.T) {
		tmp := t.TempDir()
		src := filepath.Join(tmp, "src-cancel")
		dst := filepath.Join(tmp, "dst-cancel")
		if err := os.MkdirAll(src, 0o750); err != nil {
			t.Fatalf("mkdir src: %v", err)
		}
		if err := os.WriteFile(filepath.Join(src, "movie.mkv"), bytes.Repeat([]byte("A"), 256*1024), 0o640); err != nil {
			t.Fatalf("write movie.mkv: %v", err)
		}

		renameMovieDirFn = func(oldPath, newPath string) error {
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EXDEV}
		}
		sameMountBoundaryFn = origSameMount

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, err := moveDirOnDisk(ctx, src, dst); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from moveDirOnDisk, got %v", err)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("expected no dst directory left after canceled copy, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(src, "movie.mkv")); err != nil {
			t.Fatalf("expected source intact after canceled copy: %v", err)
		}
	})

	t.Run("mid-walk cancellation after destination created and first file copied", func(t *testing.T) {
		tmp := t.TempDir()
		requireMovieMoveCopy(t, tmp)
		srcRoot := filepath.Join(tmp, "src-root")
		dstRoot := filepath.Join(tmp, "dst-root")
		src := filepath.Join(srcRoot, "mid-cancel")
		dst := filepath.Join(dstRoot, "mid-cancel")
		if err := os.MkdirAll(src, 0o750); err != nil {
			t.Fatalf("mkdir src: %v", err)
		}
		if err := os.MkdirAll(dstRoot, 0o750); err != nil {
			t.Fatalf("mkdir dstRoot: %v", err)
		}
		if err := os.WriteFile(filepath.Join(src, "01-first.mkv"), []byte("first-payload"), 0o640); err != nil {
			t.Fatalf("write 01-first.mkv: %v", err)
		}
		if err := os.WriteFile(filepath.Join(src, "02-second.mkv"), []byte("second-payload"), 0o640); err != nil {
			t.Fatalf("write 02-second.mkv: %v", err)
		}

		renameMovieDirFn = func(oldPath, newPath string) error {
			if filepath.Dir(oldPath) != filepath.Dir(newPath) {
				return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EXDEV}
			}
			return origRename(oldPath, newPath)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var sawFirstCopied atomic.Bool
		sameMountBoundaryFn = func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
			// During the actual copy (walking the staged source directory), cancel right before 02-second.mkv
			// after verifying 01-first.mkv was already created in the exclusive destination staging dir.
			if strings.Contains(filepath.Base(rootPath), ".telecine-moving-") && entryInfo != nil && entryInfo.Name() == "02-second.mkv" {
				if matches, err := filepath.Glob(filepath.Join(dstRoot, ".telecine-dest-*", "01-first.mkv")); err == nil && len(matches) == 1 {
					sawFirstCopied.Store(true)
				}
				cancel()
			}
			return sameMountBoundary(rootPath, rootInfo, entryPath, entryInfo)
		}

		_, err := moveDirOnDisk(ctx, src, dst)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from mid-walk cancel, got %v", err)
		}
		if !sawFirstCopied.Load() {
			t.Fatalf("expected 01-first.mkv to be copied into exclusive destination staging dir before mid-walk cancellation")
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("expected dst not created after mid-walk cancellation, stat err=%v", err)
		}
		destLeftovers, err := filepath.Glob(filepath.Join(dstRoot, ".telecine-dest-*"))
		if err != nil {
			t.Fatalf("glob dest staging leftovers: %v", err)
		}
		if len(destLeftovers) != 0 {
			t.Fatalf("expected no dest staging leftovers after cancellation, found %v", destLeftovers)
		}
		for _, name := range []string{"01-first.mkv", "02-second.mkv"} {
			if _, err := os.Stat(filepath.Join(src, name)); err != nil {
				t.Fatalf("expected source file %s restored intact after cancellation: %v", name, err)
			}
		}
		leftovers, err := filepath.Glob(filepath.Join(srcRoot, ".telecine-moving-*"))
		if err != nil {
			t.Fatalf("glob staging leftovers: %v", err)
		}
		if len(leftovers) != 0 {
			t.Fatalf("expected no staging leftovers after cancellation, found %v", leftovers)
		}
	})
}

func TestCrossDeviceMoveReportsCopiedDestCleanupFailure(t *testing.T) {
	// Not parallel: overrides package-level renameMovieDirFn, sameMountBoundaryFn, and removeCopiedDestFn hooks.
	origRename := renameMovieDirFn
	origSameMount := sameMountBoundaryFn
	origRemoveCopied := removeCopiedDestFn
	t.Cleanup(func() {
		renameMovieDirFn = origRename
		sameMountBoundaryFn = origSameMount
		removeCopiedDestFn = origRemoveCopied
	})

	t.Run("copy failure cleans up dstDir (never srcDir), wraps cleanup error, and restores staged source", func(t *testing.T) {
		tmp := t.TempDir()
		requireMovieMoveCopy(t, tmp)
		srcRoot := filepath.Join(tmp, "src-root")
		dstRoot := filepath.Join(tmp, "dst-root")
		srcDir := filepath.Join(srcRoot, "Cleanup Err (2024)")
		dstDir := filepath.Join(dstRoot, "Cleanup Err (2024)")
		if err := os.MkdirAll(srcDir, 0o750); err != nil {
			t.Fatalf("mkdir srcDir: %v", err)
		}
		if err := os.MkdirAll(dstRoot, 0o750); err != nil {
			t.Fatalf("mkdir dstRoot: %v", err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "movie.mkv"), []byte("payload"), 0o640); err != nil {
			t.Fatalf("write movie.mkv: %v", err)
		}

		copyErr := errors.New("simulated mid-copy mount check failure")
		cleanupErr := errors.New("simulated copied destination cleanup EIO")
		renameMovieDirFn = func(oldPath, newPath string) error {
			if filepath.Dir(oldPath) != filepath.Dir(newPath) {
				return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EXDEV}
			}
			return origRename(oldPath, newPath)
		}
		sameMountBoundaryFn = func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
			if strings.Contains(filepath.Base(rootPath), ".telecine-moving-") && entryInfo != nil && entryInfo.Name() == "movie.mkv" {
				return false, copyErr
			}
			return sameMountBoundary(rootPath, rootInfo, entryPath, entryInfo)
		}
		var cleanupCalled atomic.Bool
		removeCopiedDestFn = func(path string, _ movieMoveMountCheck) error {
			cleanupCalled.Store(true)
			if filepath.Dir(path) != filepath.Dir(dstDir) || !strings.HasPrefix(filepath.Base(path), ".telecine-dest-") {
				t.Fatalf("cleanup target = %q, want exclusive destination staging dir under %q", path, filepath.Dir(dstDir))
			}
			return cleanupErr
		}

		_, err := moveDirOnDisk(context.Background(), srcDir, dstDir)
		if err == nil {
			t.Fatalf("expected moveDirOnDisk error when copy and copied-dest cleanup fail")
		}
		if !cleanupCalled.Load() {
			t.Fatalf("expected removeCopiedDestFn to be called for exclusive destination staging dir")
		}
		if _, serr := os.Lstat(dstDir); !os.IsNotExist(serr) {
			t.Fatalf("expected requested dstDir %q to remain untouched on copy failure, stat err=%v", dstDir, serr)
		}
		if !errors.Is(err, copyErr) {
			t.Fatalf("expected error to wrap copyErr, got %v", err)
		}
		if !errors.Is(err, cleanupErr) {
			t.Fatalf("expected error to report cleanupErr alongside copyErr, got %v", err)
		}
		// Staged source must have been restored back to srcDir intact.
		if data, rerr := os.ReadFile(filepath.Join(srcDir, "movie.mkv")); rerr != nil || string(data) != "payload" {
			t.Fatalf("expected srcDir/movie.mkv restored intact, got data=%q err=%v", string(data), rerr)
		}
	})

	t.Run("staging failure happens before dst creation and never invokes copied-dest cleanup", func(t *testing.T) {
		tmp := t.TempDir()
		requireMovieMoveMountChecker(t, tmp)
		srcRoot := filepath.Join(tmp, "src-root")
		dstRoot := filepath.Join(tmp, "dst-root")
		srcDir := filepath.Join(srcRoot, "Stage Err (2024)")
		dstDir := filepath.Join(dstRoot, "Stage Err (2024)")
		if err := os.MkdirAll(srcDir, 0o750); err != nil {
			t.Fatalf("mkdir srcDir: %v", err)
		}
		if err := os.MkdirAll(dstRoot, 0o750); err != nil {
			t.Fatalf("mkdir dstRoot: %v", err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "movie.mkv"), []byte("payload"), 0o640); err != nil {
			t.Fatalf("write movie.mkv: %v", err)
		}

		stageErr := errors.New("simulated stage rename failure")
		renameMovieDirFn = func(oldPath, newPath string) error {
			if filepath.Dir(oldPath) != filepath.Dir(newPath) {
				return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EXDEV}
			}
			return stageErr
		}
		sameMountBoundaryFn = origSameMount
		removeCopiedDestFn = func(path string, _ movieMoveMountCheck) error {
			t.Fatalf("removeCopiedDestFn unexpectedly called on staging failure with %q", path)
			return nil
		}

		_, err := moveDirOnDisk(context.Background(), srcDir, dstDir)
		if !errors.Is(err, stageErr) {
			t.Fatalf("expected stageErr, got %v", err)
		}
		if _, statErr := os.Stat(dstDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected dstDir never created on staging failure, stat err=%v", statErr)
		}
		if data, rerr := os.ReadFile(filepath.Join(srcDir, "movie.mkv")); rerr != nil || string(data) != "payload" {
			t.Fatalf("expected srcDir intact after staging failure, got data=%q err=%v", string(data), rerr)
		}
	})
}

func TestCrossDeviceMoveStagesBeforeCopyAndCoordinatesSubtitleSidecarWrite(t *testing.T) {
	// Not parallel: overrides package-level renameMovieDirFn and sameMountBoundaryFn hooks.
	origRename := renameMovieDirFn
	origSameMount := sameMountBoundaryFn
	t.Cleanup(func() {
		renameMovieDirFn = origRename
		sameMountBoundaryFn = origSameMount
	})

	ctx := context.Background()
	h := newAPITestHarness(t)
	requireMovieMoveCopy(t, h.rootDir)

	destRoot := filepath.Join(h.tempDir, "movies-dest-exdev")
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
		Name:           "HD-EXDEV-Sub",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Subtitled Film (2024)")
	newDir := filepath.Join(destRoot, "Subtitled Film (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	relFile := "Subtitled.Film.2024.mkv"
	if err := os.WriteFile(filepath.Join(oldDir, relFile), []byte("movie-bytes"), 0o640); err != nil {
		t.Fatalf("write movie file: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              997777,
		Title:               "Subtitled Film",
		SortTitle:           "subtitled film",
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
	if _, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  relFile,
		Path:          filepath.Join(oldDir, relFile),
		Size:          11,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	}); err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Mock OpenSubtitles API so POST /api/v3/subtitles/movie/{id}/download runs offline.
	const wantSRT = "1\n00:00:01,000 --> 00:00:02,000\nRelocated sidecar subtitle\n"
	var mockOS *httptest.Server
	mockOS = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/login"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"mock-os-token"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/download"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"link":%q,"remaining":99}`, mockOS.URL+"/sub.srt")
		case r.Method == http.MethodGet && r.URL.Path == "/sub.srt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(wantSRT))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockOS.Close)

	osSettings, _ := json.Marshal(subtitle.OpenSubtitlesSettings{
		APIKey:   "test-os-key",
		Username: "tester",
		Password: "secret",
		BaseURL:  mockOS.URL,
	})
	if _, err := h.srv.subtitles.UpdateProvider(ctx, subtitle.ProviderKindOpenSubtitles, true, 1, osSettings); err != nil {
		t.Fatalf("UpdateProvider opensubtitles: %v", err)
	}

	// Instrument the subtitle movie locker installed by NewServer so the test deterministically
	// waits until the subtitle download reaches the configured locker (after provider HTTP download)
	// while still failing if NewServer omits SetMovieLocker wiring.
	configuredLocker := h.srv.subtitles.MovieLocker()
	if configuredLocker == nil {
		t.Fatalf("expected NewServer to install shared MovieLocker on subtitle service")
	}
	lockAttempted := make(chan struct{})
	var lockAttemptedOnce sync.Once
	h.srv.subtitles.SetMovieLocker(func(lockCtx context.Context, movieID int64) (func(), error) {
		lockAttemptedOnce.Do(func() { close(lockAttempted) })
		return configuredLocker(lockCtx, movieID)
	})

	// Simulate EXDEV for cross-directory moves while allowing same-parent staging/restoring.
	renameMovieDirFn = func(oldPath, newPath string) error {
		if filepath.Dir(oldPath) != filepath.Dir(newPath) {
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EXDEV}
		}
		return origRename(oldPath, newPath)
	}

	copyPaused := make(chan struct{})
	copyRelease := make(chan struct{})
	var pauseOnce sync.Once
	var releaseOnce sync.Once
	releaseCopy := func() {
		releaseOnce.Do(func() { close(copyRelease) })
	}
	var oldDirAbsentDuringCopy atomic.Bool
	sameMountBoundaryFn = func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
		if strings.Contains(filepath.Base(rootPath), ".telecine-moving-") && entryInfo != nil && entryInfo.Name() == relFile {
			// Verify staging happened BEFORE walking/copying the source tree.
			if _, statErr := os.Stat(oldDir); os.IsNotExist(statErr) {
				oldDirAbsentDuringCopy.Store(true)
			}
			pauseOnce.Do(func() { close(copyPaused) })
			<-copyRelease
		}
		return sameMountBoundary(rootPath, rootInfo, entryPath, entryInfo)
	}

	reqCtx, cancelReqs := context.WithCancel(ctx)
	var reqWG sync.WaitGroup
	// Register goroutine teardown AFTER harness/mockOS/hook cleanups so it runs FIRST (LIFO).
	t.Cleanup(func() {
		releaseCopy()
		cancelReqs()
		reqWG.Wait()
	})

	moveBody, err := json.Marshal(MovieResource{
		ID:               movieRow.ID,
		TMDBID:           997777,
		Title:            "Subtitled Film",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   destRoot,
		Path:             newDir,
	})
	if err != nil {
		t.Fatalf("marshal move body: %v", err)
	}
	subBody, err := json.Marshal(subtitle.Candidate{
		ID:       "4242",
		FileID:   4242,
		Provider: string(subtitle.ProviderKindOpenSubtitles),
		Language: "en",
	})
	if err != nil {
		t.Fatalf("marshal subtitle body: %v", err)
	}

	moveDone := make(chan *httptest.ResponseRecorder, 1)
	reqWG.Add(1)
	go func() {
		defer reqWG.Done()
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), bytes.NewReader(moveBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", h.srv.CurrentAPIKey())
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		moveDone <- rec
	}()

	select {
	case <-copyPaused:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for EXDEV copy to pause")
	}

	if !oldDirAbsentDuringCopy.Load() {
		t.Fatalf("expected oldDir to be staged before copyDirPreservingModes walked it")
	}

	// Trigger a concurrent subtitle sidecar download while the EXDEV copy is in flight.
	subDone := make(chan *httptest.ResponseRecorder, 1)
	reqWG.Add(1)
	go func() {
		defer reqWG.Done()
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, fmt.Sprintf("/api/v3/subtitles/movie/%d/download", movieRow.ID), bytes.NewReader(subBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", h.srv.CurrentAPIKey())
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		subDone <- rec
	}()

	select {
	case <-lockAttempted:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for subtitle download to reach movie lock")
	}

	probeCtx, cancelProbe := context.WithTimeout(reqCtx, 50*time.Millisecond)
	unlock, lockErr := configuredLocker(probeCtx, movieRow.ID)
	cancelProbe()
	if unlock != nil {
		unlock()
	}
	if !errors.Is(lockErr, context.DeadlineExceeded) {
		t.Fatalf("configured subtitle locker did not block behind the move: %v", lockErr)
	}

	// While the move holds the movie lock, subtitle download must remain blocked and never recreate oldDir.
	select {
	case rec := <-subDone:
		t.Fatalf("subtitle download finished before movie relocation released lock: status=%d body=%s", rec.Code, rec.Body.String())
	default:
	}
	if _, statErr := os.Stat(oldDir); !os.IsNotExist(statErr) {
		t.Fatalf("subtitle writer recreated oldDir during EXDEV copy, stat err=%v", statErr)
	}

	// Release the copy and wait for both operations to complete.
	releaseCopy()

	var moveRec *httptest.ResponseRecorder
	select {
	case moveRec = <-moveDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for movie EXDEV move")
	}
	if moveRec.Code != http.StatusAccepted {
		t.Fatalf("EXDEV movie move status=%d, want 202 (%s)", moveRec.Code, moveRec.Body.String())
	}

	var subRec *httptest.ResponseRecorder
	select {
	case subRec = <-subDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for subtitle download after move completion")
	}
	if subRec.Code != http.StatusOK {
		t.Fatalf("subtitle download status=%d, want 200 (%s)", subRec.Code, subRec.Body.String())
	}

	var downloaded subtitle.DiskSubtitle
	if err := json.Unmarshal(subRec.Body.Bytes(), &downloaded); err != nil {
		t.Fatalf("decode DiskSubtitle: %v (%s)", err, subRec.Body.String())
	}
	wantSubPath := filepath.Join(newDir, "Subtitled.Film.2024.en.srt")
	if downloaded.Path != wantSubPath {
		t.Fatalf("downloaded subtitle path = %q, want %q", downloaded.Path, wantSubPath)
	}
	gotSRT, err := os.ReadFile(wantSubPath)
	if err != nil {
		t.Fatalf("read relocated sidecar %q: %v", wantSubPath, err)
	}
	if strings.TrimSpace(string(gotSRT)) != strings.TrimSpace(wantSRT) {
		t.Fatalf("relocated sidecar contents = %q, want %q", string(gotSRT), wantSRT)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected oldDir absent after move+subtitle download, stat err=%v", err)
	}
}

func TestMovieFileDeletionWaitsForCrossDeviceMove(t *testing.T) {
	h := newAPITestHarness(t)
	requireMovieMoveCopy(t, h.rootDir)
	ctx := t.Context()
	if _, err := h.stRootFolder(t); err != nil {
		t.Fatal(err)
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD-Move", Cutoff: 3, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	addRec := h.doRaw(t, http.MethodPost, "/api/v3/movie", MovieResource{
		TMDBID: 27205, QualityProfileID: qp.ID, RootFolderPath: h.rootDir, Monitored: true,
	}, true)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("add movie: status=%d body=%s", addRec.Code, addRec.Body.String())
	}
	movie := decodeBody[MovieResource](t, addRec)
	source := movie.Path
	if err := os.MkdirAll(source, 0o750); err != nil {
		t.Fatal(err)
	}
	files := []string{"single.mkv", "bulk.mkv"}
	ids := make([]int64, len(files))
	for i, name := range files {
		path := filepath.Join(source, name)
		if err := os.WriteFile(path, []byte("movie"), 0o640); err != nil {
			t.Fatal(err)
		}
		row, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID: movie.ID, RelativePath: name, Path: path, Size: 5,
			DateAdded: formatTimeUTC(h.now), QualityJson: `{}`, LanguagesJson: `[]`,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = row.ID
	}
	movie.Path = filepath.Join(h.rootDir, "other-parent", filepath.Base(source))
	origRename, origSyncFile := renameMovieDirFn, syncFileFn
	t.Cleanup(func() { renameMovieDirFn, syncFileFn = origRename, origSyncFile })
	renameMovieDirFn = func(src, dst string) error {
		if filepath.Dir(src) != filepath.Dir(dst) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		}
		return origRename(src, dst)
	}
	copyPaused, releaseCopy := make(chan struct{}), make(chan struct{})
	var pauseOnce, releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(releaseCopy) }) }
	syncFileFn = func(f *os.File) error {
		pauseOnce.Do(func() { close(copyPaused) })
		<-releaseCopy
		return origSyncFile(f)
	}
	var requests sync.WaitGroup
	t.Cleanup(func() {
		resume()
		requests.Wait()
	})
	startRequest := func(method, path string, body any) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		requests.Go(func() { done <- h.doRaw(t, method, path, body, true) })
		return done
	}
	moveDone := startRequest(http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movie.ID), movie)
	select {
	case <-copyPaused:
	case rec := <-moveDone:
		t.Fatalf("move completed before copy paused: status=%d body=%s", rec.Code, rec.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for staged copy")
	}
	if _, err := os.Lstat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source was not staged before copy: %v", err)
	}
	singleDone := startRequest(http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", ids[0]), nil)
	bulkDone := startRequest(http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: ids[1:]})
	select {
	case rec := <-singleDone:
		t.Fatalf("single delete finished before the move: status=%d body=%s", rec.Code, rec.Body.String())
	case rec := <-bulkDone:
		t.Fatalf("bulk delete finished before the move: status=%d body=%s", rec.Code, rec.Body.String())
	case <-time.After(100 * time.Millisecond):
	}
	resume()

	checkResponse := func(done <-chan *httptest.ResponseRecorder, want int) {
		t.Helper()
		select {
		case rec := <-done:
			if rec.Code != want {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, want, rec.Body.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for status %d", want)
		}
	}
	checkResponse(moveDone, http.StatusAccepted)
	checkResponse(singleDone, http.StatusOK)
	checkResponse(bulkDone, http.StatusOK)
	if _, err := os.Stat(movie.Path); err != nil {
		t.Fatalf("move did not publish the destination: %v", err)
	}
	for i, name := range files {
		if _, err := os.Lstat(filepath.Join(movie.Path, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination file %q still exists: %v", name, err)
		}
		if _, err := h.store.ReadQueries().GetMovieFile(ctx, ids[i]); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("movie file row %d still exists: %v", ids[i], err)
		}
	}
}

func TestCrossDeviceMovePreservesFileModTimeAndCleansUpOnChtimesError(t *testing.T) {
	// Not parallel: overrides package-level renameMovieDirFn and chtimesFileFn hooks.
	requireMovieMoveCopy(t, t.TempDir())
	origRename := renameMovieDirFn
	origChtimes := chtimesFileFn
	t.Cleanup(func() {
		renameMovieDirFn = origRename
		chtimesFileFn = origChtimes
	})

	renameMovieDirFn = func(oldPath, newPath string) error {
		if filepath.Dir(oldPath) != filepath.Dir(newPath) {
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EXDEV}
		}
		return origRename(oldPath, newPath)
	}

	t.Run("preserves regular file modification time", func(t *testing.T) {
		chtimesFileFn = origChtimes

		tmp := t.TempDir()
		srcRoot := filepath.Join(tmp, "src-root")
		dstRoot := filepath.Join(tmp, "dst-root")
		srcDir := filepath.Join(srcRoot, "Old Movie (2020)")
		dstDir := filepath.Join(dstRoot, "Old Movie (2020)")
		if err := os.MkdirAll(srcDir, 0o750); err != nil {
			t.Fatalf("mkdir srcDir: %v", err)
		}
		if err := os.MkdirAll(dstRoot, 0o750); err != nil {
			t.Fatalf("mkdir dstRoot: %v", err)
		}
		srcFile := filepath.Join(srcDir, "movie.mkv")
		if err := os.WriteFile(srcFile, []byte("archived-movie-data"), 0o640); err != nil {
			t.Fatalf("write srcFile: %v", err)
		}
		fixtureTime := time.Date(2020, 5, 10, 14, 30, 0, 123456789, time.UTC)
		if err := os.Chtimes(srcFile, fixtureTime, fixtureTime); err != nil {
			t.Fatalf("Chtimes srcFile: %v", err)
		}
		srcInfo, err := os.Stat(srcFile)
		if err != nil {
			t.Fatalf("stat src movie.mkv: %v", err)
		}

		res, err := moveDirOnDisk(context.Background(), srcDir, dstDir)
		if err != nil {
			t.Fatalf("moveDirOnDisk: %v", err)
		}
		if !res.moved {
			t.Fatalf("expected moved == true")
		}
		if res.stagedOldPath != "" {
			if err := cleanupTestMovieMoveDir(t, res.stagedOldPath); err != nil {
				t.Fatalf("cleanup staged source: %v", err)
			}
		}

		dstInfo, err := os.Stat(filepath.Join(dstDir, "movie.mkv"))
		if err != nil {
			t.Fatalf("stat dst movie.mkv: %v", err)
		}
		if !dstInfo.ModTime().Equal(srcInfo.ModTime()) {
			t.Fatalf("copied file ModTime = %v, want %v", dstInfo.ModTime(), srcInfo.ModTime())
		}
	})

	t.Run("chtimes error cleans up destination and restores staged source", func(t *testing.T) {
		tmp := t.TempDir()
		srcRoot := filepath.Join(tmp, "src-root")
		dstRoot := filepath.Join(tmp, "dst-root")
		srcDir := filepath.Join(srcRoot, "Chtimes Fail (2020)")
		dstDir := filepath.Join(dstRoot, "Chtimes Fail (2020)")
		if err := os.MkdirAll(srcDir, 0o750); err != nil {
			t.Fatalf("mkdir srcDir: %v", err)
		}
		if err := os.MkdirAll(dstRoot, 0o750); err != nil {
			t.Fatalf("mkdir dstRoot: %v", err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "movie.mkv"), []byte("intact-payload"), 0o640); err != nil {
			t.Fatalf("write movie.mkv: %v", err)
		}

		chtimesErr := errors.New("simulated chtimes failure")
		chtimesFileFn = func(name string, atime time.Time, mtime time.Time) error {
			return chtimesErr
		}

		if _, err := moveDirOnDisk(context.Background(), srcDir, dstDir); !errors.Is(err, chtimesErr) {
			t.Fatalf("expected chtimesErr from moveDirOnDisk, got %v", err)
		}
		if _, err := os.Stat(dstDir); !os.IsNotExist(err) {
			t.Fatalf("expected partial dstDir cleaned up on chtimes error, stat err=%v", err)
		}
		if entries, err := os.ReadDir(dstRoot); err != nil || len(entries) != 0 {
			t.Fatalf("expected empty destination root after chtimes error: entries=%v err=%v", entries, err)
		}
		if data, err := os.ReadFile(filepath.Join(srcDir, "movie.mkv")); err != nil || string(data) != "intact-payload" {
			t.Fatalf("expected staged source restored intact, data=%q err=%v", string(data), err)
		}
	})
}

func requireMovieDirIdentity(t *testing.T, path string) (uint64, uint64) {
	t.Helper()
	dev, ino, ok, err := dirIdentity(path)
	if err != nil || !ok {
		t.Fatalf("directory identity for %q: ok=%v err=%v", path, ok, err)
	}
	return dev, ino
}

func cleanupTestMovieMoveDir(t *testing.T, path string) error {
	t.Helper()
	dev, ino := requireMovieDirIdentity(t, path)
	return cleanupMovieMoveDirs(removeMovieMoveTree, movieMoveCleanupTarget{path: path, dev: dev, ino: ino, known: true})
}

func TestCrossDeviceMoveInterruptedStagingRecovery(t *testing.T) {
	// Not parallel: overrides package-level renameMovieDirFn hook.
	origRename := renameMovieDirFn
	t.Cleanup(func() {
		renameMovieDirFn = origRename
	})

	ctx := context.Background()
	h := newAPITestHarness(t)
	requireMovieMoveCopy(t, h.rootDir)

	destRoot := filepath.Join(h.tempDir, "movies-dest-recovery")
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
		Name:           "HD-Recovery",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Crash Recovery (2024)")
	newDir := filepath.Join(destRoot, "Crash Recovery (2024)")
	stagedDir := filepath.Join(h.rootDir, ".telecine-moving-Crash Recovery (2024)-crashed")
	if err := os.MkdirAll(stagedDir, 0o750); err != nil {
		t.Fatalf("mkdir stagedDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stagedDir, "movie.mkv"), []byte("full-movie-payload"), 0o640); err != nil {
		t.Fatalf("write staged movie.mkv: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stagedDir, "movie.en.srt"), []byte("full-subtitle-payload"), 0o640); err != nil {
		t.Fatalf("write staged movie.en.srt: %v", err)
	}
	// Simulate crash mid-copy: only 1 truncated file reached newDir while DB still points at oldDir.
	if err := os.MkdirAll(newDir, 0o750); err != nil {
		t.Fatalf("mkdir partial newDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "movie.mkv"), []byte("truncated"), 0o640); err != nil {
		t.Fatalf("write partial newDir movie.mkv: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              998888,
		Title:               "Crash Recovery",
		SortTitle:           "crash recovery",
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

	// Write the pending move journal with an owned destination staging dir (simulating crash mid-copy).
	partialDestStage := filepath.Join(destRoot, ".telecine-dest-partial1")
	if err := os.Rename(newDir, partialDestStage); err != nil {
		t.Fatalf("move partial newDir to owned dest staging: %v", err)
	}
	stagedDirDev, stagedDirIno := requireMovieDirIdentity(t, stagedDir)
	partialDestStageDev, partialDestStageIno := requireMovieDirIdentity(t, partialDestStage)
	if err := h.srv.savePendingMovieMove(ctx, pendingMovieMoveRecord{
		MovieID:      movieRow.ID,
		OriginalPath: oldDir,
		StagingPath:  stagedDir,
		Mode:         pendingMoveModeCrossDevice,
		SourceDev:    stagedDirDev, SourceIno: stagedDirIno, HasSourceIdentity: true,
		DestStagingPath:   partialDestStage,
		DestPath:          newDir,
		RequestedDestPath: newDir,
		CreatedAt:         formatTimeUTC(h.now),
		DestStageDev:      partialDestStageDev, DestStageIno: partialDestStageIno, HasDestStageIdentity: true,
	}); err != nil {
		t.Fatalf("savePendingMovieMove: %v", err)
	}

	// 1) Retry PUT ?moveFiles=true must reconcile the interrupted move (discard partial dest staging,
	// restore stagedDir -> oldDir) and then execute a complete EXDEV copy with ALL files intact.
	renameMovieDirFn = func(oldPath, newPath string) error {
		if filepath.Dir(oldPath) != filepath.Dir(newPath) {
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EXDEV}
		}
		return origRename(oldPath, newPath)
	}
	retryRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           998888,
		Title:            "Crash Recovery",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   destRoot,
		Path:             newDir,
	}, true)
	if retryRec.Code != http.StatusAccepted {
		t.Fatalf("retry PUT ?moveFiles=true status=%d, want 202 (%s)", retryRec.Code, retryRec.Body.String())
	}
	if _, err := os.Lstat(partialDestStage); !os.IsNotExist(err) {
		t.Fatalf("expected owned partial dest staging %q removed on retry, stat err=%v", partialDestStage, err)
	}
	if data, err := os.ReadFile(filepath.Join(newDir, "movie.mkv")); err != nil || string(data) != "full-movie-payload" {
		t.Fatalf("reconciled retry movie.mkv = %q (err=%v), want full-movie-payload", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(newDir, "movie.en.srt")); err != nil || string(data) != "full-subtitle-payload" {
		t.Fatalf("reconciled retry movie.en.srt = %q (err=%v), want full-subtitle-payload", string(data), err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected pending move journal deleted after retry, err=%v", err)
	}

	// 2) Startup reconciliation (NewServer on same store) restores an interrupted staged move back
	// to its original path, discards ONLY an owned/verified destination, and NEVER deletes an
	// unrelated directory created at the requested destination path before publication.
	backDir := filepath.Join(h.rootDir, "Startup Reconcile (2024)")
	stagedBack := filepath.Join(destRoot, ".telecine-moving-restart")
	destStageBack := filepath.Join(h.rootDir, ".telecine-dest-restart")
	if err := os.Rename(newDir, stagedBack); err != nil {
		t.Fatalf("stage newDir for startup test: %v", err)
	}
	if err := os.MkdirAll(destStageBack, 0o750); err != nil {
		t.Fatalf("mkdir partial destStageBack: %v", err)
	}
	if err := os.WriteFile(filepath.Join(destStageBack, "movie.mkv"), []byte("half"), 0o640); err != nil {
		t.Fatalf("write partial destStageBack: %v", err)
	}
	// Simulate another movie move or user populating backDir after staging before publication.
	if err := os.MkdirAll(backDir, 0o750); err != nil {
		t.Fatalf("mkdir unrelated backDir: %v", err)
	}
	unrelatedFile := filepath.Join(backDir, "unrelated.mkv")
	if err := os.WriteFile(unrelatedFile, []byte("precious-unrelated-data"), 0o640); err != nil {
		t.Fatalf("write unrelatedFile: %v", err)
	}
	stagedBackDev, stagedBackIno := requireMovieDirIdentity(t, stagedBack)
	destStageBackDev, destStageBackIno := requireMovieDirIdentity(t, destStageBack)
	if err := h.srv.savePendingMovieMove(ctx, pendingMovieMoveRecord{
		MovieID:      movieRow.ID,
		OriginalPath: newDir,
		StagingPath:  stagedBack,
		Mode:         pendingMoveModeCrossDevice,
		SourceDev:    stagedBackDev, SourceIno: stagedBackIno, HasSourceIdentity: true,
		DestStagingPath:   destStageBack,
		DestPath:          backDir,
		RequestedDestPath: backDir,
		CreatedAt:         formatTimeUTC(h.now),
		DestStageDev:      destStageBackDev, DestStageIno: destStageBackIno, HasDestStageIdentity: true,
	}); err != nil {
		t.Fatalf("savePendingMovieMove startup: %v", err)
	}

	restartedCfg := config.Default()
	restartedCfg.APIKey = h.srv.CurrentAPIKey()
	restartedCfg.DataDir = h.tempDir
	if _, err := NewServer(ServerConfig{
		Config:  &restartedCfg,
		Store:   h.store,
		Library: h.srv.library,
	}); err != nil {
		t.Fatalf("NewServer startup reconciliation: %v", err)
	}
	if _, err := os.Lstat(destStageBack); !os.IsNotExist(err) {
		t.Fatalf("expected startup reconciliation to remove owned destStageBack, stat err=%v", err)
	}
	if data, err := os.ReadFile(unrelatedFile); err != nil || string(data) != "precious-unrelated-data" {
		t.Fatalf("startup reconciliation deleted or altered unrelated destination %q: data=%q err=%v", unrelatedFile, string(data), err)
	}
	if _, err := os.Stat(stagedBack); !os.IsNotExist(err) {
		t.Fatalf("expected startup reconciliation to restore stagedBack, stat err=%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(newDir, "movie.mkv")); err != nil || string(data) != "full-movie-payload" {
		t.Fatalf("startup reconciliation restored movie.mkv = %q (err=%v), want full-movie-payload", string(data), err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected startup reconciliation to delete journal, err=%v", err)
	}

	// 2b) Startup reconciliation DOES remove a published destination whose identity matches the journal.
	ownedDest := filepath.Join(h.rootDir, "Owned Published Dest (2024)")
	stagedOwned := filepath.Join(destRoot, ".telecine-moving-owned")
	if err := os.Rename(newDir, stagedOwned); err != nil {
		t.Fatalf("stage newDir for owned dest test: %v", err)
	}
	if err := os.MkdirAll(ownedDest, 0o750); err != nil {
		t.Fatalf("mkdir ownedDest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownedDest, "movie.mkv"), []byte("published-copy"), 0o640); err != nil {
		t.Fatalf("write ownedDest: %v", err)
	}
	ownedDev, ownedIno, hasOwnedID, idErr := dirIdentity(ownedDest)
	if idErr != nil || !hasOwnedID {
		t.Fatalf("dirIdentity(ownedDest): ok=%v err=%v", hasOwnedID, idErr)
	}
	stagedOwnedDev, stagedOwnedIno := requireMovieDirIdentity(t, stagedOwned)
	if err := h.srv.savePendingMovieMove(ctx, pendingMovieMoveRecord{
		MovieID:      movieRow.ID,
		OriginalPath: newDir,
		StagingPath:  stagedOwned,
		Mode:         pendingMoveModeCrossDevice,
		SourceDev:    stagedOwnedDev, SourceIno: stagedOwnedIno, HasSourceIdentity: true,
		DestPath:          ownedDest,
		RequestedDestPath: ownedDest,
		DestDev:           ownedDev,
		DestIno:           ownedIno,
		HasDestIdentity:   true,
		CreatedAt:         formatTimeUTC(h.now),
	}); err != nil {
		t.Fatalf("savePendingMovieMove ownedDest: %v", err)
	}
	if _, err := NewServer(ServerConfig{
		Config:  &restartedCfg,
		Store:   h.store,
		Library: h.srv.library,
	}); err != nil {
		t.Fatalf("NewServer ownedDest reconciliation: %v", err)
	}
	if _, err := os.Lstat(ownedDest); !os.IsNotExist(err) {
		t.Fatalf("expected startup reconciliation to remove identity-verified ownedDest, stat err=%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(newDir, "movie.mkv")); err != nil || string(data) != "full-movie-payload" {
		t.Fatalf("startup reconciliation restored movie.mkv = %q (err=%v), want full-movie-payload", string(data), err)
	}

	// A pre-copy journal does not establish ownership of a destination staging entry.
	ambiguousStage := filepath.Join(h.rootDir, ".telecine-dest-unidentified")
	if err := os.Mkdir(ambiguousStage, 0o750); err != nil {
		t.Fatalf("mkdir unidentified destination: %v", err)
	}
	ambiguousFile := filepath.Join(ambiguousStage, "unrelated.mkv")
	if err := os.WriteFile(ambiguousFile, []byte("unidentified-data"), 0o640); err != nil {
		t.Fatalf("write unidentified data: %v", err)
	}
	if err := os.Rename(newDir, stagedBack); err != nil {
		t.Fatalf("stage source for pre-copy recovery: %v", err)
	}
	preCopy := pendingMovieMoveRecord{
		MovieID: movieRow.ID, Mode: pendingMoveModeCrossDevice, OriginalPath: newDir,
		StagingPath: stagedBack, DestStagingPath: ambiguousStage, DestPath: backDir,
		SourceDev: stagedBackDev, SourceIno: stagedBackIno, HasSourceIdentity: true,
	}
	if err := h.srv.savePendingMovieMove(ctx, preCopy); err != nil {
		t.Fatalf("save pre-copy journal: %v", err)
	}
	if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err != nil {
		t.Fatalf("reconcile pre-copy journal: %v", err)
	}
	if data, err := os.ReadFile(ambiguousFile); err != nil || string(data) != "unidentified-data" {
		t.Fatalf("unidentified entry not preserved: data=%q err=%v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(newDir, "movie.mkv")); err != nil || string(data) != "full-movie-payload" {
		t.Fatalf("pre-copy reconciliation failed to restore source: data=%q err=%v", data, err)
	}
	journalKey := pendingMovieMoveSettingKey(movieRow.ID)
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unowned staging name blocked completed recovery: %v", err)
	}

	for _, tc := range []struct {
		name      string
		published bool
	}{
		{name: "recorded staging cleanup"},
		{name: "recorded publication with occupied destination", published: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := preCopy
			rec.DestStagingPath = filepath.Join(h.rootDir, ".telecine-dest-retry")
			rec.DestPath = filepath.Join(h.rootDir, "Retry Destination")
			cleanupPath := rec.DestStagingPath
			if tc.published {
				cleanupPath = rec.DestPath
			}
			parked := filepath.Join(h.rootDir, "Parked Copy")
			if tc.published {
				parked = rec.DestStagingPath
			}
			if err := os.Mkdir(parked, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(parked, "movie.mkv"), []byte("owned-copy"), 0o640); err != nil {
				t.Fatal(err)
			}
			dev, ino := requireMovieDirIdentity(t, parked)
			rec.DestStageDev, rec.DestStageIno, rec.HasDestStageIdentity = dev, ino, true
			if tc.published {
				rec.DestDev, rec.DestIno, rec.HasDestIdentity = dev, ino, true
			}
			if err := os.Rename(ambiguousStage, cleanupPath); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.savePendingMovieMove(ctx, rec); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err == nil {
				t.Fatal("recovery accepted a different directory at a recorded cleanup path")
			}
			for path, want := range map[string]string{
				filepath.Join(newDir, "movie.mkv"):          "full-movie-payload",
				filepath.Join(parked, "movie.mkv"):          "owned-copy",
				filepath.Join(cleanupPath, "unrelated.mkv"): "unidentified-data",
			} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Fatalf("file %q = %q, %v; want %q", path, got, err, want)
				}
			}
			if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
				t.Fatalf("blocked recovery discarded the journal: %v", err)
			}
			if err := os.Rename(cleanupPath, ambiguousStage); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(parked, cleanupPath); err != nil {
				t.Fatal(err)
			}
			if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err != nil {
				t.Fatalf("retry with owned cleanup path: %v", err)
			}
			if _, err := os.Lstat(cleanupPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected verified cleanup on retry: %v", err)
			}
			if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("journal remained after verified cleanup: %v", err)
			}
		})
	}

	// 3) If both original and staged directories are missing while an uncommitted partial destination
	// exists, retry MUST fail (500) and refuse to adopt the partial destination in DB.
	orphanDest := filepath.Join(h.rootDir, "Orphan Partial (2024)")
	if err := os.RemoveAll(newDir); err != nil {
		t.Fatalf("remove newDir: %v", err)
	}
	if err := os.MkdirAll(orphanDest, 0o750); err != nil {
		t.Fatalf("mkdir orphanDest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orphanDest, "movie.mkv"), []byte("partial-only"), 0o640); err != nil {
		t.Fatalf("write orphanDest: %v", err)
	}
	if err := h.srv.savePendingMovieMove(ctx, pendingMovieMoveRecord{
		MovieID:           movieRow.ID,
		OriginalPath:      newDir,
		StagingPath:       filepath.Join(destRoot, ".telecine-moving-missing"),
		DestPath:          orphanDest,
		RequestedDestPath: orphanDest,
		CreatedAt:         formatTimeUTC(h.now),
	}); err != nil {
		t.Fatalf("savePendingMovieMove orphan: %v", err)
	}
	orphanRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           998888,
		Title:            "Crash Recovery",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   h.rootDir,
		Path:             orphanDest,
	}, true)
	if orphanRec.Code != http.StatusInternalServerError {
		t.Fatalf("orphan partial dest retry status=%d, want 500 (%s)", orphanRec.Code, orphanRec.Body.String())
	}
	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie after orphan failure: %v", err)
	}
	if gotMovie.Path != newDir {
		t.Fatalf("movie DB path adopted uncommitted partial destination: got %q, want %q", gotMovie.Path, newDir)
	}
}

func TestReconcileCommittedMoveVerifiesIdentityAndLeavesVacatedDestStaging(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	requireMovieMoveMountChecker(t, h.rootDir)
	ctx := context.Background()

	destRoot := filepath.Join(h.tempDir, "movies-dest-p0")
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
		Name:           "HD-P0",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	origDir := filepath.Join(h.rootDir, "Committed Film (2024)")
	destDir := filepath.Join(destRoot, "Committed Film (2024)")
	stagedDir := filepath.Join(h.rootDir, ".telecine-moving-committed")
	vacatedDestStage := filepath.Join(destRoot, ".telecine-dest-vacated")

	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}
	// A committed copy holds the same bytes as the staged source it came from.
	if err := os.WriteFile(filepath.Join(destDir, "movie.mkv"), []byte("staged-source-backup"), 0o640); err != nil {
		t.Fatalf("write dest movie: %v", err)
	}
	origDestDev, origDestIno, hasID, err := dirIdentity(destDir)
	if err != nil || !hasID {
		t.Fatalf("dirIdentity(destDir): ok=%v err=%v", hasID, err)
	}
	if err := os.MkdirAll(stagedDir, 0o750); err != nil {
		t.Fatalf("mkdir stagedDir: %v", err)
	}
	stagedFile := filepath.Join(stagedDir, "movie.mkv")
	if err := os.WriteFile(stagedFile, []byte("staged-source-backup"), 0o640); err != nil {
		t.Fatalf("write stagedFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              999101,
		Title:               "Committed Film",
		SortTitle:           "committed film",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                destDir,
		RootFolderPath:      destRoot,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	stagedDev, stagedIno := requireMovieDirIdentity(t, stagedDir)
	journalKey := pendingMovieMoveSettingKey(movieRow.ID)

	// Finding #1 (a): Missing journaled destination identity must fail closed without deleting stagedDir.
	noIDRec := pendingMovieMoveRecord{
		MovieID:      movieRow.ID,
		Mode:         pendingMoveModeCrossDevice,
		OriginalPath: origDir,
		StagingPath:  stagedDir,
		SourceDev:    stagedDev, SourceIno: stagedIno, HasSourceIdentity: true,
		DestStagingPath:   vacatedDestStage,
		DestPath:          destDir,
		RequestedDestPath: destDir,
		CreatedAt:         formatTimeUTC(h.now),
	}
	if err := h.srv.savePendingMovieMove(ctx, noIDRec); err != nil {
		t.Fatalf("savePendingMovieMove noID: %v", err)
	}
	if err := h.srv.reconcilePendingMovieMoveRecord(ctx, journalKey, noIDRec); err == nil {
		t.Fatalf("expected error when committed move journal lacks destination identity")
	}
	if _, err := os.Stat(stagedFile); err != nil {
		t.Fatalf("staged source deleted despite missing destination identity: %v", err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
		t.Fatalf("journal deleted despite missing destination identity: %v", err)
	}

	// Finding #1 (b): Replacing destDir with a different empty directory (different inode) must
	// refuse to delete stagedDir and retain the journal.
	backupDest := filepath.Join(h.tempDir, "dest-backup")
	if err := os.Rename(destDir, backupDest); err != nil {
		t.Fatalf("rename destDir -> backupDest: %v", err)
	}
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir replacement empty destDir: %v", err)
	}
	withIDRec := noIDRec
	withIDRec.DestDev = origDestDev
	withIDRec.DestIno = origDestIno
	withIDRec.HasDestIdentity = true
	withIDRec.DestStageDev = origDestDev
	withIDRec.DestStageIno = origDestIno
	withIDRec.HasDestStageIdentity = true
	if err := h.srv.savePendingMovieMove(ctx, withIDRec); err != nil {
		t.Fatalf("savePendingMovieMove withID: %v", err)
	}
	if err := h.srv.reconcilePendingMovieMoveRecord(ctx, journalKey, withIDRec); err == nil {
		t.Fatalf("expected error when committed destination was replaced by different directory")
	}
	if _, err := os.Stat(stagedFile); err != nil {
		t.Fatalf("staged source deleted despite replaced destination directory: %v", err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
		t.Fatalf("journal deleted despite destination identity mismatch: %v", err)
	}

	// Finding #1 (c): Replacing destDir with a dangling symlink must also refuse to delete stagedDir.
	if err := os.RemoveAll(destDir); err != nil {
		t.Fatalf("remove replacement destDir: %v", err)
	}
	if err := os.Symlink(filepath.Join(h.tempDir, "does-not-exist"), destDir); err != nil {
		t.Fatalf("create dangling symlink at destDir: %v", err)
	}
	if err := h.srv.reconcilePendingMovieMoveRecord(ctx, journalKey, withIDRec); err == nil {
		t.Fatalf("expected error when committed destination was replaced by dangling symlink")
	}
	if _, err := os.Stat(stagedFile); err != nil {
		t.Fatalf("staged source deleted despite dangling symlink at destination: %v", err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
		t.Fatalf("journal deleted despite dangling symlink at destination: %v", err)
	}

	// Finding #2: Restore the authentic published destDir and place a sentinel directory at the
	// vacated DestStagingPath. Startup reconciliation must remove stagedDir (now that destDir
	// matches DestDev/DestIno), clear the journal, and leave the sentinel directory untouched.
	if err := os.Remove(destDir); err != nil {
		t.Fatalf("remove dangling symlink: %v", err)
	}
	if err := os.Rename(backupDest, destDir); err != nil {
		t.Fatalf("restore authentic destDir: %v", err)
	}
	if err := os.MkdirAll(vacatedDestStage, 0o750); err != nil {
		t.Fatalf("mkdir sentinel at vacatedDestStage: %v", err)
	}
	sentinelFile := filepath.Join(vacatedDestStage, "sentinel.txt")
	if err := os.WriteFile(sentinelFile, []byte("do-not-delete-reused-name"), 0o640); err != nil {
		t.Fatalf("write sentinelFile: %v", err)
	}

	// A committed journal may only retire the exact staged directory it recorded.
	unknownStage := filepath.Join(h.rootDir, ".telecine-moving-unknown")
	if err := os.Mkdir(unknownStage, 0o750); err != nil {
		t.Fatalf("mkdir unknown source stage: %v", err)
	}
	unknownFile := filepath.Join(unknownStage, "unrelated.mkv")
	if err := os.WriteFile(unknownFile, []byte("keep this file"), 0o640); err != nil {
		t.Fatalf("write unknown source file: %v", err)
	}
	for _, known := range []bool{true, false} {
		rec := withIDRec
		rec.StagingPath = unknownStage
		rec.HasSourceIdentity = known
		if err := h.srv.savePendingMovieMove(ctx, rec); err != nil {
			t.Fatalf("save unverifiable source journal: %v", err)
		}
		if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err == nil {
			t.Fatalf("expected unverifiable staged source to block cleanup (recorded identity: %v)", known)
		}
		if data, err := os.ReadFile(unknownFile); err != nil || string(data) != "keep this file" {
			t.Fatalf("unverified source was altered: data=%q err=%v", data, err)
		}
		if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
			t.Fatalf("journal not retained after unverifiable source: %v", err)
		}
	}
	// Seed the record through the normal writer, as older releases did.
	if err := h.srv.saveSettingJSON(ctx, journalKey, withIDRec); err != nil {
		t.Fatalf("save verified source journal: %v", err)
	}
	if _, err := h.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_recovery_durability_write BEFORE UPDATE ON settings
		WHEN NEW.key GLOB 'pending_movie_move:*'
		BEGIN
			SELECT RAISE(ABORT, 'simulated recovery durability write failure');
		END;
	`); err != nil {
		t.Fatalf("install recovery write failure: %v", err)
	}
	if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err == nil || !strings.Contains(err.Error(), "simulated recovery durability write failure") {
		t.Fatalf("reconcile with failed durability write: %v", err)
	}
	if data, err := os.ReadFile(stagedFile); err != nil || string(data) != "staged-source-backup" {
		t.Fatalf("staged source after failed durability write = %q, %v", data, err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
		t.Fatalf("journal not retained after failed durability write: %v", err)
	}
	if _, err := h.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_recovery_durability_write`); err != nil {
		t.Fatalf("drop recovery write failure: %v", err)
	}

	restartedCfg := config.Default()
	restartedCfg.APIKey = h.srv.CurrentAPIKey()
	restartedCfg.DataDir = h.tempDir
	if _, err := NewServer(ServerConfig{
		Config:  &restartedCfg,
		Store:   h.store,
		Library: h.srv.library,
	}); err != nil {
		t.Fatalf("NewServer committed move reconciliation: %v", err)
	}
	if _, err := os.Lstat(stagedDir); !os.IsNotExist(err) {
		t.Fatalf("expected verified committed move to remove stagedDir %q, stat err=%v", stagedDir, err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected journal cleared after verified committed reconciliation, err=%v", err)
	}
	gotSentinel, err := os.ReadFile(sentinelFile)
	if err != nil || string(gotSentinel) != "do-not-delete-reused-name" {
		t.Fatalf("reused DestStagingPath sentinel altered/deleted: data=%q err=%v", string(gotSentinel), err)
	}
}

func TestReconcileRetainsJournalWhenAllPathsMissing(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Missing",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	origDir := filepath.Join(h.rootDir, "Unmounted Movie (2024)")
	destDir := filepath.Join(h.tempDir, "unmounted-dest", "Unmounted Movie (2024)")
	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              999102,
		Title:               "Unmounted Movie",
		SortTitle:           "unmounted movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                origDir,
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
	journalKey := pendingMovieMoveSettingKey(movieRow.ID)

	// Cross-device journal where original, staged, and destination paths are all missing.
	crossRec := pendingMovieMoveRecord{
		MovieID:           movieRow.ID,
		Mode:              pendingMoveModeCrossDevice,
		OriginalPath:      origDir,
		StagingPath:       filepath.Join(h.rootDir, ".telecine-moving-unmounted"),
		DestStagingPath:   filepath.Join(filepath.Dir(destDir), ".telecine-dest-unmounted"),
		DestPath:          destDir,
		RequestedDestPath: destDir,
		CreatedAt:         formatTimeUTC(h.now),
	}
	if err := h.srv.savePendingMovieMove(ctx, crossRec); err != nil {
		t.Fatalf("savePendingMovieMove cross: %v", err)
	}
	if err := h.srv.reconcilePendingMovieMoveRecord(ctx, journalKey, crossRec); err == nil {
		t.Fatalf("expected error when original, staged, and destination paths are all missing")
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
		t.Fatalf("expected cross-device journal retained when all paths missing: %v", err)
	}

	// Direct-rename journal where original and destination paths are both missing.
	directRec := pendingMovieMoveRecord{
		MovieID:           movieRow.ID,
		Mode:              pendingMoveModeDirect,
		OriginalPath:      origDir,
		DestPath:          destDir,
		RequestedDestPath: destDir,
		CreatedAt:         formatTimeUTC(h.now),
	}
	if err := h.srv.savePendingMovieMove(ctx, directRec); err != nil {
		t.Fatalf("savePendingMovieMove direct: %v", err)
	}
	if err := h.srv.reconcilePendingMovieMoveRecord(ctx, journalKey, directRec); err == nil {
		t.Fatalf("expected error when direct-rename original and destination paths are both missing")
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
		t.Fatalf("expected direct-rename journal retained when both paths missing: %v", err)
	}
}

func TestDirectRenameJournalAndStartupReconciliation(t *testing.T) {
	// Not parallel: overrides package-level renameMovieDirFn hook.
	origRename := renameMovieDirFn
	t.Cleanup(func() { renameMovieDirFn = origRename })

	h := newAPITestHarness(t)
	ctx := context.Background()

	destRoot := filepath.Join(h.tempDir, "movies-direct-dest")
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
		Name:           "HD-Direct",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Direct Film (2024)")
	newDir := filepath.Join(destRoot, "Direct Film (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "Direct.Film.2024.mkv")
	if err := os.WriteFile(oldFile, []byte("direct-payload"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}
	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              999103,
		Title:               "Direct Film",
		SortTitle:           "direct film",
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
	if _, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  "Direct.Film.2024.mkv",
		Path:          oldFile,
		Size:          14,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	}); err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	reqPath := fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID)
	moveReq := MovieResource{
		ID: movieRow.ID, TMDBID: 999103, Title: "Direct Film", Year: 2024,
		QualityProfileID: qp.ID, Monitored: true, RootFolderPath: destRoot, Path: newDir,
	}
	journalKey := pendingMovieMoveSettingKey(movieRow.ID)
	assertPathUnchanged := func(t *testing.T) {
		t.Helper()
		if got, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID); err != nil || got.Path != oldDir {
			t.Fatalf("movie path changed on failure: path=%q err=%v", got.Path, err)
		}
		if _, err := os.Lstat(newDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination exists after failure: %v", err)
		}
	}
	t.Run("reject regular file as source directory", func(t *testing.T) {
		backup := oldDir + ".backup"
		if err := os.Rename(oldDir, backup); err != nil {
			t.Fatalf("park source directory: %v", err)
		}
		t.Cleanup(func() {
			if err := os.Remove(oldDir); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("remove regular-file fixture: %v", err)
			}
			if err := os.Rename(backup, oldDir); err != nil {
				t.Errorf("restore source directory fixture: %v", err)
			}
		})
		if err := os.WriteFile(oldDir, []byte("not a movie directory"), 0o640); err != nil {
			t.Fatalf("create regular-file source fixture: %v", err)
		}
		if rec := h.doRaw(t, http.MethodPut, reqPath, moveReq, true); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "is not a directory") {
			t.Fatalf("move from regular file: status=%d body=%s", rec.Code, rec.Body.String())
		}
		assertPathUnchanged(t)
		if data, err := os.ReadFile(oldDir); err != nil || string(data) != "not a movie directory" {
			t.Fatalf("regular-file source changed: data=%q err=%v", data, err)
		}
		if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("invalid source was journaled: %v", err)
		}
	})

	// Fail either parent's sync after the rename. If rollback's sync also fails,
	// leave the journal for recovery rather than pretending the rename is durable.
	for _, tc := range []struct {
		name         string
		root         string
		failRollback bool
	}{
		{name: "destination parent sync failure", root: destRoot},
		{name: "source parent sync failure and recovery", root: h.rootDir, failRollback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, err := filepath.EvalSymlinks(tc.root)
			if err != nil {
				t.Fatalf("resolve parent: %v", err)
			}
			originalSyncDir := syncDirFn
			t.Cleanup(func() { syncDirFn = originalSyncDir })
			var sawForwardSync bool
			syncDirFn = func(dir string) error {
				if dir == parent {
					if _, err := os.Lstat(newDir); err == nil {
						sawForwardSync = true
						return errors.New("injected direct parent sync failure")
					}
					if tc.failRollback {
						return errors.New("injected rollback sync failure")
					}
				}
				return originalSyncDir(dir)
			}
			if rec := h.doRaw(t, http.MethodPut, reqPath, moveReq, true); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "injected direct parent sync failure") {
				t.Fatalf("move with sync failure: status=%d body=%s", rec.Code, rec.Body.String())
			}
			if !sawForwardSync {
				t.Fatal("parent was not synced after the rename")
			}
			assertPathUnchanged(t)
			if data, err := os.ReadFile(oldFile); err != nil || string(data) != "direct-payload" {
				t.Fatalf("source not restored after sync failure: data=%q err=%v", data, err)
			}
			_, err = h.store.ReadQueries().GetSetting(ctx, journalKey)
			if tc.failRollback {
				if err != nil {
					t.Fatalf("journal not retained after rollback sync failure: %v", err)
				}
				syncDirFn = originalSyncDir
				if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err != nil {
					t.Fatalf("finish recovery after rollback sync failure: %v", err)
				}
				_, err = h.store.ReadQueries().GetSetting(ctx, journalKey)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("journal retained after durable rollback: %v", err)
			}
		})
	}

	// 1) Observe that a direct rename writes a durable direct_rename journal BEFORE os.Rename.
	var sawJournalBeforeRename bool
	var capturedJournal pendingMovieMoveRecord
	// Inject a DB failure AND fail RollbackDir's rename so we simulate a crash right after direct
	// rename succeeded before UpdateMovieWithMove committed.
	if _, err := h.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_direct_movie_update
		BEFORE UPDATE ON movies
		BEGIN
			SELECT RAISE(ABORT, 'simulated crash before commit');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	renameCount := 0
	renameMovieDirFn = func(src, dst string) error {
		renameCount++
		if renameCount == 1 {
			row, jerr := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID))
			if jerr == nil {
				if uerr := json.Unmarshal([]byte(row.ValueJson), &capturedJournal); uerr == nil &&
					capturedJournal.Mode == pendingMoveModeDirect && capturedJournal.HasDestIdentity {
					sawJournalBeforeRename = true
				}
			}
			return origRename(src, dst)
		}
		return errors.New("simulated process crash before rollback")
	}
	crashRec := h.doRaw(t, http.MethodPut, reqPath, moveReq, true)
	if crashRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on simulated direct move crash, got %d (%s)", crashRec.Code, crashRec.Body.String())
	}
	if !sawJournalBeforeRename {
		t.Fatalf("expected direct_rename journal with directory identity to exist before os.Rename")
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected oldDir missing after simulated crash, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(newDir, "Direct.Film.2024.mkv")); err != nil {
		t.Fatalf("expected renamed destination present after simulated crash: %v", err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID)); err != nil {
		t.Fatalf("expected direct_rename journal retained after crash: %v", err)
	}
	if _, err := h.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_direct_movie_update`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// 2) Startup reconciliation (NewServer) with real rename restored must move newDir back to
	// oldDir (matching DB paths) and clear the journal.
	renameMovieDirFn = origRename
	restartedCfg := config.Default()
	restartedCfg.APIKey = h.srv.CurrentAPIKey()
	restartedCfg.DataDir = h.tempDir
	if _, err := NewServer(ServerConfig{
		Config:  &restartedCfg,
		Store:   h.store,
		Library: h.srv.library,
	}); err != nil {
		t.Fatalf("NewServer direct move startup reconciliation: %v", err)
	}
	if _, err := os.Lstat(newDir); !os.IsNotExist(err) {
		t.Fatalf("expected startup reconciliation to restore newDir -> oldDir, stat err=%v", err)
	}
	gotData, err := os.ReadFile(oldFile)
	if err != nil || string(gotData) != "direct-payload" {
		t.Fatalf("restored oldFile = %q (err=%v), want direct-payload", string(gotData), err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected direct_rename journal deleted after startup restoration, err=%v", err)
	}

	unrelatedDir := filepath.Join(destRoot, "Unrelated Direct (2024)")
	if err := os.MkdirAll(unrelatedDir, 0o750); err != nil {
		t.Fatalf("mkdir unrelatedDir: %v", err)
	}
	mismatchRec := pendingMovieMoveRecord{
		MovieID:           movieRow.ID,
		Mode:              pendingMoveModeDirect,
		OriginalPath:      oldDir,
		DestPath:          unrelatedDir,
		RequestedDestPath: unrelatedDir,
		DestDev:           capturedJournal.DestDev,
		DestIno:           capturedJournal.DestIno,
		HasDestIdentity:   true,
		CreatedAt:         formatTimeUTC(h.now),
	}
	t.Run("clear unstarted move with intact source and occupied destination", func(t *testing.T) {
		unrelatedFile := filepath.Join(unrelatedDir, "other.mkv")
		if err := os.WriteFile(unrelatedFile, []byte("other movie"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := h.srv.savePendingMovieMove(ctx, mismatchRec); err != nil {
			t.Fatal(err)
		}
		if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err != nil {
			t.Fatalf("reconcile unstarted direct move: %v", err)
		}
		if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("unstarted move journal not cleared: %v", err)
		}
		for path, want := range map[string]string{oldFile: "direct-payload", unrelatedFile: "other movie"} {
			if data, err := os.ReadFile(path); err != nil || string(data) != want {
				t.Fatalf("%q after reconciliation: data=%q err=%v", path, data, err)
			}
		}
	})

	if err := os.RemoveAll(oldDir); err != nil {
		t.Fatalf("remove oldDir: %v", err)
	}
	if err := h.srv.savePendingMovieMove(ctx, mismatchRec); err != nil {
		t.Fatalf("savePendingMovieMove mismatch: %v", err)
	}
	if err := h.srv.reconcilePendingMovieMoveRecord(ctx, journalKey, mismatchRec); err == nil {
		t.Fatalf("expected identity mismatch error for unrelated direct-rename destination")
	}
	if _, err := os.Stat(unrelatedDir); err != nil {
		t.Fatalf("unrelated directory was moved despite identity mismatch: %v", err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
		t.Fatalf("journal not retained after identity mismatch: %v", err)
	}
}

func TestCrossDeviceMoveRetainsCleanupStateWhenPartialDestRemovalFails(t *testing.T) {
	// Not parallel: overrides package-level renameMovieDirFn, syncFileFn, removeCopiedDestFn hooks.
	origRename := renameMovieDirFn
	origSyncFile := syncFileFn
	origRemoveDest := removeCopiedDestFn
	t.Cleanup(func() {
		renameMovieDirFn = origRename
		syncFileFn = origSyncFile
		removeCopiedDestFn = origRemoveDest
	})

	h := newAPITestHarness(t)
	requireMovieMoveCopy(t, h.rootDir)
	ctx := context.Background()

	destRoot := filepath.Join(h.tempDir, "movies-cleanup-state")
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
		Name:           "HD-CleanupState",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Cleanup State (2024)")
	newDir := filepath.Join(destRoot, "Cleanup State (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "movie.mkv")
	if err := os.WriteFile(oldFile, []byte("source-payload"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}
	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              999104,
		Title:               "Cleanup State",
		SortTitle:           "cleanup state",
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

	renameMovieDirFn = func(src, dst string) error {
		if filepath.Dir(src) != filepath.Dir(dst) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		}
		return origRename(src, dst)
	}

	// Subcase A: Copy error + failed partial destination cleanup retains journal with
	// DestCleanupPending=true and owned DestStage identity even after restoring oldDir.
	syncFileFn = func(*os.File) error {
		return errors.New("simulated file sync EIO")
	}
	var failedDestStage string
	removeCopiedDestFn = func(path string, _ movieMoveMountCheck) error {
		failedDestStage = path
		return errors.New("simulated EBUSY removing partial dest")
	}

	failRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           999104,
		Title:            "Cleanup State",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   destRoot,
		Path:             newDir,
	}, true)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when copy and partial dest cleanup fail, got %d (%s)", failRec.Code, failRec.Body.String())
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected source restored to oldDir: %v", err)
	}
	if failedDestStage == "" {
		t.Fatalf("expected removeCopiedDestFn to be invoked for partial dest stage")
	}
	if _, err := os.Lstat(failedDestStage); err != nil {
		t.Fatalf("expected partial dest stage %q to still exist after failed cleanup: %v", failedDestStage, err)
	}

	journalKey := pendingMovieMoveSettingKey(movieRow.ID)
	jRow, err := h.store.ReadQueries().GetSetting(ctx, journalKey)
	if err != nil {
		t.Fatalf("expected journal retained when partial destination removal fails: %v", err)
	}
	var savedRec pendingMovieMoveRecord
	if err := json.Unmarshal([]byte(jRow.ValueJson), &savedRec); err != nil {
		t.Fatalf("unmarshal retained journal: %v", err)
	}
	if !savedRec.DestCleanupPending || !savedRec.HasDestStageIdentity {
		t.Fatalf("expected DestCleanupPending=true and HasDestStageIdentity=true, got %+v", savedRec)
	}

	// Startup reconciliation retries removal of the owned partial destination even though oldDir exists.
	removeCopiedDestFn = origRemoveDest
	syncFileFn = origSyncFile
	restartedCfg := config.Default()
	restartedCfg.APIKey = h.srv.CurrentAPIKey()
	restartedCfg.DataDir = h.tempDir
	if _, err := NewServer(ServerConfig{
		Config:  &restartedCfg,
		Store:   h.store,
		Library: h.srv.library,
	}); err != nil {
		t.Fatalf("NewServer retry partial dest cleanup: %v", err)
	}
	if _, err := os.Lstat(failedDestStage); !os.IsNotExist(err) {
		t.Fatalf("expected startup reconciliation to remove owned partial dest %q, stat err=%v", failedDestStage, err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected journal deleted after owned partial dest removal, err=%v", err)
	}

	// Subcase B: Context cancellation after copy + failed partial dest cleanup also retains cleanup state.
	reqCtx, cancelReq := context.WithCancel(ctx)
	syncFileFn = func(f *os.File) error {
		if err := origSyncFile(f); err != nil {
			return err
		}
		cancelReq()
		return nil
	}
	var canceledDestStage string
	removeCopiedDestFn = func(path string, _ movieMoveMountCheck) error {
		canceledDestStage = path
		return errors.New("simulated EBUSY on cancel cleanup")
	}
	reqBody, _ := json.Marshal(MovieResource{
		ID:               movieRow.ID,
		TMDBID:           999104,
		Title:            "Cleanup State",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   destRoot,
		Path:             newDir,
	})
	cancelHTTPReq := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), bytes.NewReader(reqBody)).WithContext(reqCtx)
	cancelHTTPReq.Header.Set("Content-Type", "application/json")
	cancelHTTPReq.Header.Set("X-Api-Key", h.srv.CurrentAPIKey())
	cancelRec := httptest.NewRecorder()
	h.srv.ServeHTTP(cancelRec, cancelHTTPReq)
	if cancelRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on canceled move with failed cleanup, got %d (%s)", cancelRec.Code, cancelRec.Body.String())
	}
	if canceledDestStage == "" {
		t.Fatalf("expected removeCopiedDestFn called on cancellation")
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected source restored to oldDir after cancellation: %v", err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); err != nil {
		t.Fatalf("expected journal retained after canceled cleanup failure: %v", err)
	}

	removeCopiedDestFn = origRemoveDest
	syncFileFn = origSyncFile
	if _, err := NewServer(ServerConfig{
		Config:  &restartedCfg,
		Store:   h.store,
		Library: h.srv.library,
	}); err != nil {
		t.Fatalf("NewServer retry canceled dest cleanup: %v", err)
	}
	if _, err := os.Lstat(canceledDestStage); !os.IsNotExist(err) {
		t.Fatalf("expected startup reconciliation to remove canceled partial dest %q, stat err=%v", canceledDestStage, err)
	}
	if _, err := h.store.ReadQueries().GetSetting(ctx, journalKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected journal cleared after canceled partial dest removal, err=%v", err)
	}
}

func TestCrossDeviceMoveDurabilitySyncBarriersRollbackOnError(t *testing.T) {
	// Not parallel: overrides filesystem hooks.
	origRename := renameMovieDirFn
	origSyncFile := syncFileFn
	origSyncDirFile := syncDirFileFn
	origSyncDir := syncDirFn
	origSameMount := sameMountBoundaryFn
	t.Cleanup(func() {
		renameMovieDirFn = origRename
		syncFileFn = origSyncFile
		syncDirFileFn = origSyncDirFile
		syncDirFn = origSyncDir
		sameMountBoundaryFn = origSameMount
	})

	h := newAPITestHarness(t)
	requireMovieMoveCopy(t, h.rootDir)
	ctx := context.Background()

	destRoot := filepath.Join(h.tempDir, "movies-durability")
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
		Name:           "HD-Durability",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Durable Film (2024)")
	newDir := filepath.Join(destRoot, "Durable Film (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "movie.mkv")
	if err := os.WriteFile(oldFile, []byte("durable-payload"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}
	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              999105,
		Title:               "Durable Film",
		SortTitle:           "durable film",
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

	renameMovieDirFn = func(src, dst string) error {
		if filepath.Dir(src) != filepath.Dir(dst) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		}
		return origRename(src, dst)
	}

	doMove := func(t *testing.T) *httptest.ResponseRecorder {
		t.Helper()
		return h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
			ID:               movieRow.ID,
			TMDBID:           999105,
			Title:            "Durable Film",
			Year:             2024,
			QualityProfileID: qp.ID,
			Monitored:        true,
			RootFolderPath:   destRoot,
			Path:             newDir,
		}, true)
	}

	// 1) File sync error fails the move and retains source.
	syncFileFn = func(*os.File) error { return errors.New("injected file fsync failure") }
	if rec := doMove(t); rec.Code != http.StatusInternalServerError {
		t.Fatalf("file sync error status=%d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	if data, err := os.ReadFile(oldFile); err != nil || string(data) != "durable-payload" {
		t.Fatalf("source lost after file sync failure: data=%q err=%v", string(data), err)
	}
	if _, err := os.Lstat(newDir); !os.IsNotExist(err) {
		t.Fatalf("destination exists after file sync failure: err=%v", err)
	}
	syncFileFn = origSyncFile

	// 2) Directory sync error during copy fails the move and retains source.
	syncDirFileFn = func(f *os.File) error {
		if strings.HasPrefix(filepath.Base(f.Name()), ".telecine-dest-") {
			return errors.New("injected dir fsync failure")
		}
		return origSyncDirFile(f)
	}
	if rec := doMove(t); rec.Code != http.StatusInternalServerError {
		t.Fatalf("dir sync error status=%d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	if data, err := os.ReadFile(oldFile); err != nil || string(data) != "durable-payload" {
		t.Fatalf("source lost after dir sync failure: data=%q err=%v", string(data), err)
	}
	if _, err := os.Lstat(newDir); !os.IsNotExist(err) {
		t.Fatalf("destination exists after dir sync failure: err=%v", err)
	}
	syncDirFileFn = origSyncDirFile

	// 3) Parent directory sync error after publication removes published copy and restores source.
	resolvedDestRoot, err := filepath.EvalSymlinks(destRoot)
	if err != nil {
		t.Fatalf("resolve destination root: %v", err)
	}
	syncDirFn = func(dir string) error {
		if dir == resolvedDestRoot {
			return errors.New("injected parent dir fsync failure")
		}
		return origSyncDir(dir)
	}
	if rec := doMove(t); rec.Code != http.StatusInternalServerError {
		t.Fatalf("parent dir sync error status=%d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	if data, err := os.ReadFile(oldFile); err != nil || string(data) != "durable-payload" {
		t.Fatalf("source lost after parent dir sync failure: data=%q err=%v", string(data), err)
	}
	if _, err := os.Lstat(newDir); !os.IsNotExist(err) {
		t.Fatalf("published destination not cleaned up after parent dir sync failure: err=%v", err)
	}

	syncDirFn = origSyncDir
	if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err != nil {
		t.Fatalf("reconcile after published parent sync failure: %v", err)
	}

	t.Run("published cleanup waits for mount verification and parent sync", func(t *testing.T) {
		t.Cleanup(func() {
			sameMountBoundaryFn = origSameMount
			syncDirFn = origSyncDir
		})
		syncDirFn = func(dir string) error {
			if dir == resolvedDestRoot {
				return errors.New("injected destination parent sync failure")
			}
			return origSyncDir(dir)
		}
		published := filepath.Join(resolvedDestRoot, filepath.Base(newDir))
		sameMountBoundaryFn = func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
			if entryPath == published {
				return false, errors.New("injected mount identity lookup failure")
			}
			return sameMountBoundary(rootPath, rootInfo, entryPath, entryInfo)
		}
		if rec := doMove(t); rec.Code != http.StatusInternalServerError {
			t.Fatalf("parent sync failure: status=%d, want 500 (%s)", rec.Code, rec.Body.String())
		}
		assertCopies := func() {
			t.Helper()
			for _, path := range []string{oldFile, filepath.Join(newDir, "movie.mkv")} {
				if got, err := os.ReadFile(path); err != nil || string(got) != "durable-payload" {
					t.Fatalf("copy %q after blocked cleanup = %q, %v", path, got, err)
				}
			}
		}
		assertJournalRetained := func() {
			t.Helper()
			if _, err := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID)); err != nil {
				t.Fatalf("blocked cleanup discarded the journal: %v", err)
			}
		}
		assertCopies()
		assertJournalRetained()
		if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err == nil {
			t.Fatal("recovery succeeded with an unresolved mount check")
		}
		assertCopies()
		assertJournalRetained()

		sameMountBoundaryFn = origSameMount
		if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err == nil {
			t.Fatal("recovery succeeded before destination removal was synced")
		}
		assertJournalRetained()
		if _, err := os.Lstat(newDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned destination was not removed after mount verification: %v", err)
		}
		syncDirFn = origSyncDir
		if err := h.srv.reconcilePendingMovieMoveLocked(ctx, movieRow.ID); err != nil {
			t.Fatalf("retry destination removal sync: %v", err)
		}
		if _, err := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID)); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("journal remained after verified removal and sync: %v", err)
		}
	})

	syncDirFn = func(dir string) error {
		if dir == resolvedDestRoot {
			return errors.New("injected ancestor fsync failure")
		}
		return origSyncDir(dir)
	}
	// 4) Newly created ancestors must be synced before an EXDEV move can commit.
	newDir = filepath.Join(destRoot, "new-ancestor", "new-parent", filepath.Base(newDir))
	if rec := doMove(t); rec.Code != http.StatusInternalServerError {
		t.Fatalf("ancestor sync error status=%d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	if data, err := os.ReadFile(oldFile); err != nil || string(data) != "durable-payload" {
		t.Fatalf("source lost after ancestor sync failure: data=%q err=%v", data, err)
	}
	if _, err := os.Lstat(newDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination exists after ancestor sync failure: %v", err)
	}

	// 5) Retrying must flush the same ancestor even though its child directories now exist.
	var fileSyncs, dirSyncs, parentSyncs atomic.Int32
	var ancestorSynced bool
	var copiedStage pendingMovieMoveRecord
	readJournal := func() pendingMovieMoveRecord {
		t.Helper()
		row, err := h.store.ReadQueries().GetSetting(ctx, pendingMovieMoveSettingKey(movieRow.ID))
		if err != nil {
			t.Fatalf("load copy journal: %v", err)
		}
		var rec pendingMovieMoveRecord
		if err := json.Unmarshal([]byte(row.ValueJson), &rec); err != nil {
			t.Fatalf("decode copy journal: %v", err)
		}
		return rec
	}
	syncFileFn = func(f *os.File) error {
		fileSyncs.Add(1)
		copiedStage = readJournal()
		return origSyncFile(f)
	}
	syncDirFileFn = func(f *os.File) error {
		if strings.HasPrefix(filepath.Base(f.Name()), ".telecine-dest-") {
			dirSyncs.Add(1)
		}
		return origSyncDirFile(f)
	}
	syncDirFn = func(dir string) error {
		parentSyncs.Add(1)
		if dir == resolvedDestRoot {
			ancestorSynced = true
		}
		return origSyncDir(dir)
	}
	crossRename := renameMovieDirFn
	renameMovieDirFn = func(src, dst string) error {
		if strings.HasPrefix(filepath.Base(src), ".telecine-dest-") {
			if !ancestorSynced {
				t.Fatal("publishing before destination ancestor was synced")
			}
			published := readJournal()
			if !copiedStage.HasDestStageIdentity || !published.HasDestIdentity ||
				published.DestDev != copiedStage.DestStageDev || published.DestIno != copiedStage.DestStageIno {
				t.Fatalf("published identity differs from copy stage: copied=%+v published=%+v", copiedStage, published)
			}
			if !copiedStage.HasSourceIdentity || !published.HasSourceIdentity ||
				published.SourceDev != copiedStage.SourceDev || published.SourceIno != copiedStage.SourceIno {
				t.Fatalf("source identity changed during copying: copied=%+v published=%+v", copiedStage, published)
			}
		}
		return crossRename(src, dst)
	}
	if rec := doMove(t); rec.Code != http.StatusAccepted {
		t.Fatalf("happy path move status=%d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	if fileSyncs.Load() == 0 || dirSyncs.Load() == 0 || parentSyncs.Load() == 0 || !ancestorSynced {
		t.Fatalf("expected all sync barriers, got file=%d dir=%d parent=%d ancestor=%v", fileSyncs.Load(), dirSyncs.Load(), parentSyncs.Load(), ancestorSynced)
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
