package v3

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	_ "modernc.org/sqlite"
)

func buildTestRadarrBackupZip(t *testing.T, radarrAPIKey string) []byte {
	t.Helper()
	return buildTestRadarrBackupZipWith(t, radarrAPIKey)
}

// buildTestRadarrBackupZipWith is buildTestRadarrBackupZip with extra SQL statements run after the fixture's own.
func buildTestRadarrBackupZipWith(t *testing.T, radarrAPIKey string, extra ...string) []byte {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "radarr.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE CustomFormats (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Specifications TEXT NOT NULL, IncludeCustomFormatWhenRenaming INTEGER NOT NULL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, FormatItems TEXT NOT NULL, UpgradeAllowed INTEGER, MinFormatScore INTEGER NOT NULL, CutoffFormatScore INTEGER NOT NULL, MinUpgradeFormatScore INTEGER NOT NULL DEFAULT 1);
CREATE TABLE MovieMetadata (Id INTEGER PRIMARY KEY AUTOINCREMENT, TmdbId INTEGER NOT NULL, ImdbId TEXT, Images TEXT NOT NULL, Genres TEXT, Title TEXT NOT NULL, SortTitle TEXT, CleanTitle TEXT, OriginalTitle TEXT, CleanOriginalTitle TEXT, OriginalLanguage INTEGER NOT NULL, Status INTEGER NOT NULL, LastInfoSync DATETIME, Runtime INTEGER NOT NULL, InCinemas DATETIME, PhysicalRelease DATETIME, DigitalRelease DATETIME, Year INTEGER, SecondaryYear INTEGER, Ratings TEXT, Recommendations TEXT NOT NULL, Certification TEXT, YouTubeTrailerId TEXT, Studio TEXT, Overview TEXT, Website TEXT, Popularity NUMERIC, CollectionTmdbId INTEGER, CollectionTitle TEXT, Keywords TEXT);
CREATE TABLE Movies (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL, Monitored INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL, Added DATETIME, Tags TEXT, AddOptions TEXT, MovieFileId INTEGER NOT NULL, MinimumAvailability INTEGER NOT NULL, MovieMetadataId INTEGER NOT NULL, LastSearchTime DATETIME);
CREATE TABLE DownloadClients (Id INTEGER PRIMARY KEY AUTOINCREMENT, Enable INTEGER NOT NULL, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT NOT NULL, Priority INTEGER NOT NULL DEFAULT 1, RemoveCompletedDownloads INTEGER NOT NULL DEFAULT 1, RemoveFailedDownloads INTEGER NOT NULL DEFAULT 1, Tags TEXT);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("ddl: %v", err)
	}
	stmts := []string{
		`INSERT INTO RootFolders (Id, Path) VALUES (1, '/movies')`,
		`INSERT INTO Tags (Id, Label) VALUES (1, 'uhd')`,
		`INSERT INTO CustomFormats (Id, Name, Specifications, IncludeCustomFormatWhenRenaming) VALUES (1, 'HDR10', '[{"type":"ReleaseTitleSpecification","body":{"name":"HDR10","value":"HDR10","negate":false,"required":true}}]', 0)`,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore) VALUES (1, 'UHD', 19, '[{"quality":19,"items":[],"allowed":true}]', 1, '[{"format":1,"score":100}]', 1, 0, 100, 1)`,
		`INSERT INTO MovieMetadata (Id, TmdbId, ImdbId, Images, Genres, Title, OriginalLanguage, Status, Runtime, Year, Recommendations) VALUES (1, 27205, 'tt1375666', '[]', '["Sci-Fi"]', 'Inception', 1, 3, 148, 2010, '[]')`,
		`INSERT INTO Movies (Id, Path, Monitored, QualityProfileId, Added, Tags, MovieFileId, MinimumAvailability, MovieMetadataId) VALUES (1, '/movies/Inception (2010)', 1, 1, '2024-01-01 00:00:00Z', '[1]', 0, 3, 1)`,
		`INSERT INTO DownloadClients (Id, Enable, Name, Implementation, Settings, ConfigContract, Priority, RemoveCompletedDownloads, RemoveFailedDownloads, Tags) VALUES (1, 1, 'Deluge', 'Deluge', '{}', 'DelugeSettings', 1, 1, 1, '[]')`,
	}
	for _, stmt := range append(stmts, extra...) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("stmt %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read radarr.db: %v", err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	addEntry := func(name string, data []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	addEntry("radarr.db", rawDB)
	addEntry("config.xml", []byte("<Config><ApiKey>"+radarrAPIKey+"</ApiKey></Config>"))
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func doMultipartMigration(t *testing.T, srv *Server, apiKey string, filename string, fileBytes []byte, fields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("WriteField %s: %v", k, err)
		}
	}
	if filename != "" {
		fw, err := mw.CreateFormFile("backup", filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := io.Copy(fw, bytes.NewReader(fileBytes)); err != nil {
			t.Fatalf("copy backup bytes: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v3/migration/radarr", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func requireMigrationKeyPersistenceBoundary(t *testing.T, srv *Server) {
	t.Helper()
	ctx := context.Background()
	if _, err := srv.store.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       settingKeyHost,
		ValueJson: `{"instanceName":"Configured Host"}`,
		UpdatedAt: "2026-12-10T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER require_keyless_host_settings
		BEFORE UPDATE ON settings
		WHEN NEW.key = 'host' AND COALESCE(json_extract(NEW.value_json, '$.apiKey'), '') <> ''
		BEGIN
			SELECT RAISE(ABORT, 'server migration must not persist the API key in host settings');
		END;
		CREATE TRIGGER require_durable_api_key_rotation
		BEFORE INSERT ON settings
		WHEN NEW.key IN ('pending_api_key_rotation', 'browser_session_generation')
		  AND (SELECT synchronous FROM pragma_synchronous) <> 2
		BEGIN
			SELECT RAISE(ABORT, 'API key rotation requires synchronous=FULL');
		END;
	`); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationPreserveAPIKeyPreflightAndPostImportConflict(t *testing.T) {
	const sourceKey = "migration-source-test-key"
	for _, app := range []struct {
		name, field, table string
		backup             func(*testing.T, string) []byte
	}{
		{"radarr", "backup", "movies", buildTestRadarrBackupZip},
		{"sonarr", "file", "series", buildTestSonarrBackupZip},
		{"prowlarr", "file", "indexers", buildTestProwlarrBackupZip},
	} {
		t.Run(app.name, func(t *testing.T) {
			zip := app.backup(t, sourceKey)
			for _, tc := range []struct {
				name, message string
				status, rows  int
			}{
				{"directory sync unavailable", "without durable config directory sync", http.StatusInternalServerError, 0},
				{"pending rotation", "data import committed, but API key activation failed: an API key rotation is already pending", http.StatusConflict, 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					srv, _, _, _ := newAuthTestServer(t, config.AuthMethodForms)
					key := srv.CurrentAPIKey()
					if tc.status == http.StatusConflict {
						srv.syncConfigDir = func(string) error { return nil }
						if err := srv.saveSettingJSON(context.Background(), store.PendingAPIKeyRotationSetting, struct{}{}); err != nil {
							t.Fatal(err)
						}
					} else {
						srv.syncConfigDir = func(string) error { return errors.ErrUnsupported }
					}
					rec := doAppMultipartMigration(t, srv, "/api/v3/migration/"+app.name, key, app.field, app.name+".zip", zip, map[string]string{"preserveApiKey": "true"})
					if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.message) {
						t.Fatalf("migration: status %d, body %s; want %d and %q", rec.Code, rec.Body.String(), tc.status, tc.message)
					}
					var rows int
					if err := srv.store.ReaderDB().QueryRow("SELECT COUNT(*) FROM " + app.table).Scan(&rows); err != nil || rows != tc.rows {
						t.Fatalf("imported rows = %d, err = %v, want %d rows", rows, err, tc.rows)
					}
					if srv.CurrentAPIKey() != key {
						t.Fatal("failed key activation changed the live key")
					}
				})
			}
		})
	}
}

func TestRadarrMigrationMultipartAndPreserveAPIKey(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	initialKey := "0123456789abcdef0123456789abcdef"
	radarrKey := "feedface00112233445566778899aabb"

	srv, logBuf := newTestServer(t, func(sc *ServerConfig, _ *bytes.Buffer) {
		sc.ConfigPath = cfgPath
		sc.Config.DataDir = cfgDir
		sc.Config.DBPath = filepath.Join(cfgDir, "telecine.db")
		sc.Config.APIKey = initialKey
	})
	if err := config.Save(cfgPath, *srv.cfg); err != nil {
		t.Fatalf("seed config.yaml: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)
	requireMigrationKeyPersistenceBoundary(t, srv)
	zipBytes := buildTestRadarrBackupZip(t, radarrKey)

	// Unauthenticated request is rejected.
	unauthRec := doMultipartMigration(t, srv, "", "radarr_backup.zip", zipBytes, map[string]string{"dryRun": "true"})
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauthRec.Code)
	}

	// 1. Dry-run preview leaves DB untouched and does not rotate API key.
	dryRec := doMultipartMigration(t, srv, initialKey, "radarr_backup.zip", zipBytes, map[string]string{
		"dryRun":         "true",
		"includeHistory": "true",
		"preserveApiKey": "true",
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dry-run status = %d, body=%s", dryRec.Code, dryRec.Body.String())
	}
	var dryResp RadarrMigrationResponse
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode dry-run response: %v", err)
	}
	if !dryResp.DryRun || dryResp.Source != "backup_zip" || dryResp.Movies.Created != 1 || dryResp.QualityProfiles.Created != 1 || dryResp.Tags.Created != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dryResp)
	}
	if len(dryResp.SkippedProviders) != 1 || dryResp.SkippedProviders[0].Implementation != "Deluge" {
		t.Fatalf("expected skipped Deluge provider, got %+v", dryResp.SkippedProviders)
	}
	if dryResp.NewAPIKey != "" {
		t.Fatalf("dry-run must not return newApiKey, got %q", dryResp.NewAPIKey)
	}
	moviesAfterDry, err := srv.store.ReadQueries().ListMovies(context.Background())
	if err != nil || len(moviesAfterDry) != 0 {
		t.Fatalf("expected 0 movies after dry-run, got %d (err=%v)", len(moviesAfterDry), err)
	}

	// 2. Real import + preserveApiKey activates and persists new API key.
	impRec := doMultipartMigration(t, srv, initialKey, "radarr_backup.zip", zipBytes, map[string]string{
		"dryRun":         "false",
		"includeHistory": "true",
		"preserveApiKey": "true",
	})
	if impRec.Code != http.StatusOK {
		t.Fatalf("real import status = %d, body=%s", impRec.Code, impRec.Body.String())
	}
	var impResp RadarrMigrationResponse
	if err := json.Unmarshal(impRec.Body.Bytes(), &impResp); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if impResp.DryRun || !impResp.PreservedAPIKey || impResp.NewAPIKey != radarrKey {
		t.Fatalf("expected preserved newApiKey %q, got %+v", radarrKey, impResp)
	}
	if impResp.Movies.Created != 1 || impResp.QualityProfiles.Created != 1 || impResp.Tags.Created != 1 {
		t.Fatalf("unexpected import counts: %+v", impResp)
	}

	// Verify config file on disk now holds the preserved API key.
	persistedCfg, err := config.LoadWithEnv(cfgPath, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("reload persisted config.yaml: %v", err)
	}
	if persistedCfg.APIKey != radarrKey {
		t.Fatalf("persisted config APIKey = %q, want %q", persistedCfg.APIKey, radarrKey)
	}

	// Verify old API key now fails and new API key authenticates subsequent requests.
	oldReq := httptest.NewRequest(http.MethodGet, "/api/v3/qualityprofile", nil)
	oldReq.Header.Set("X-Api-Key", initialKey)
	oldRec := httptest.NewRecorder()
	srv.ServeHTTP(oldRec, oldReq)
	if oldRec.Code != http.StatusUnauthorized {
		t.Fatalf("old key status = %d, want 401", oldRec.Code)
	}

	newReq := httptest.NewRequest(http.MethodGet, "/api/v3/qualityprofile", nil)
	newReq.Header.Set("X-Api-Key", radarrKey)
	newRec := httptest.NewRecorder()
	srv.ServeHTTP(newRec, newReq)
	if newRec.Code != http.StatusOK || !strings.Contains(newRec.Body.String(), `"UHD"`) {
		t.Fatalf("new key status = %d, body=%s", newRec.Code, newRec.Body.String())
	}

	hostReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	hostReq.Header.Set("X-Api-Key", radarrKey)
	hostRec := httptest.NewRecorder()
	srv.ServeHTTP(hostRec, hostReq)
	if hostRec.Code != http.StatusOK || !strings.Contains(hostRec.Body.String(), radarrKey) {
		t.Fatalf("host config status = %d, body=%s", hostRec.Code, hostRec.Body.String())
	}

	// 3. Idempotent 2nd multipart upload with the new key yields 0 created, 0 updated.
	idempRec := doMultipartMigration(t, srv, radarrKey, "radarr_backup.zip", zipBytes, map[string]string{
		"dryRun":         "false",
		"includeHistory": "true",
		"preserveApiKey": "true",
	})
	if idempRec.Code != http.StatusOK {
		t.Fatalf("2nd import status = %d, body=%s", idempRec.Code, idempRec.Body.String())
	}
	var idempResp RadarrMigrationResponse
	if err := json.Unmarshal(idempRec.Body.Bytes(), &idempResp); err != nil {
		t.Fatalf("decode 2nd import response: %v", err)
	}
	if idempResp.Movies.Created != 0 || idempResp.Movies.Updated != 0 || idempResp.Movies.Unchanged != 1 {
		t.Fatalf("2nd import movies not idempotent: %+v", idempResp.Movies)
	}
	if idempResp.QualityProfiles.Created != 0 || idempResp.QualityProfiles.Updated != 0 || idempResp.QualityProfiles.Unchanged != 1 {
		t.Fatalf("2nd import profiles not idempotent: %+v", idempResp.QualityProfiles)
	}
	if idempResp.Tags.Created != 0 || idempResp.Tags.Updated != 0 || idempResp.Tags.Unchanged != 1 {
		t.Fatalf("2nd import tags not idempotent: %+v", idempResp.Tags)
	}

	if strings.Contains(logBuf.String(), radarrKey) || strings.Contains(logBuf.String(), initialKey) {
		t.Fatalf("server logs leaked API key")
	}
}

func TestRadarrMigrationLiveJSONAndMaskedSecrets(t *testing.T) {
	liveRadarrKey := "live-radarr-secret-key-xyz"
	mockRadarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != liveRadarrKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			_, _ = io.WriteString(w, `[{"id":1,"path":"/movies"}]`)
		case "/api/v3/tag":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/config/naming":
			_, _ = io.WriteString(w, `{"id":1,"renameMovies":true,"replaceIllegalCharacters":true,"colonReplacementFormat":"dash","standardMovieFormat":"{Movie Title} ({Release Year})","movieFolderFormat":"{Movie Title} ({Release Year})"}`)
		case "/api/v3/config/mediamanagement":
			_, _ = io.WriteString(w, `{}`)
		case "/api/v3/config/host":
			_, _ = io.WriteString(w, `{"apiKey":"`+liveRadarrKey+`"}`)
		case "/api/v3/remotepathmapping":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/qualitydefinition":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/customformat":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/qualityprofile":
			_, _ = io.WriteString(w, `[{"id":1,"name":"HD-1080p","upgradeAllowed":true,"cutoff":7,"items":[{"quality":{"id":7,"name":"Bluray-1080p"},"items":[],"allowed":true}],"minFormatScore":0,"cutoffFormatScore":0,"minUpgradeFormatScore":1,"formatItems":[],"language":{"id":1,"name":"English"}}]`)
		case "/api/v3/exclusions":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/movie":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/indexer":
			_, _ = io.WriteString(w, `[{"id":1,"name":"NZBgeek","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"protocol":"usenet","priority":25,"implementation":"Newznab","configContract":"NewznabSettings","tags":[],"fields":[{"name":"baseUrl","value":"https://api.nzbgeek.info"},{"name":"apiKey","value":"********","privacy":"apiKey"}]}]`)
		case "/api/v3/downloadclient":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/notification":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/blocklist":
			_, _ = io.WriteString(w, `{"page":1,"pageSize":100,"totalRecords":0,"records":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockRadarr.Close()

	srv, _ := newTestServer(t)
	payload, _ := json.Marshal(map[string]any{
		"url":            mockRadarr.URL,
		"apiKey":         liveRadarrKey,
		"dryRun":         false,
		"includeHistory": false,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v3/migration/radarr", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", srv.currentAPIKey())
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("live migration status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp RadarrMigrationResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode live migration response: %v", err)
	}
	if resp.Source != "live_api" || resp.Indexers.Created != 1 {
		t.Fatalf("unexpected live report: %+v", resp)
	}
	if len(resp.MaskedSecretProviders) != 1 || resp.MaskedSecretProviders[0].Name != "NZBgeek" {
		t.Fatalf("expected maskedSecretProviders for NZBgeek, got %+v", resp.MaskedSecretProviders)
	}
}

func TestRadarrMigrationValidationErrors(t *testing.T) {
	srv, _ := newTestServer(t)
	apiKey := srv.currentAPIKey()

	// Missing backup file part -> 400
	recMissing := doMultipartMigration(t, srv, apiKey, "", nil, map[string]string{"dryRun": "true"})
	if recMissing.Code != http.StatusBadRequest {
		t.Fatalf("missing backup status = %d, want 400 (body=%s)", recMissing.Code, recMissing.Body.String())
	}

	// Empty backup file -> 400
	recEmpty := doMultipartMigration(t, srv, apiKey, "empty.zip", nil, nil)
	if recEmpty.Code != http.StatusBadRequest {
		t.Fatalf("empty backup status = %d, want 400 (body=%s)", recEmpty.Code, recEmpty.Body.String())
	}

	// Corrupt zip bytes -> 400
	recCorrupt := doMultipartMigration(t, srv, apiKey, "bad.zip", []byte("not-a-zip-archive"), nil)
	if recCorrupt.Code != http.StatusBadRequest {
		t.Fatalf("corrupt zip status = %d, want 400 (body=%s)", recCorrupt.Code, recCorrupt.Body.String())
	}

	// Invalid JSON payload -> 400
	badJSONReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/radarr", strings.NewReader(`{"url":"not-a-url","apiKey":"k"}`))
	badJSONReq.Header.Set("Content-Type", "application/json")
	badJSONReq.Header.Set("X-Api-Key", apiKey)
	badJSONRec := httptest.NewRecorder()
	srv.ServeHTTP(badJSONRec, badJSONReq)
	if badJSONRec.Code != http.StatusBadRequest {
		t.Fatalf("bad URL JSON status = %d, want 400 (body=%s)", badJSONRec.Code, badJSONRec.Body.String())
	}
}

func buildTestSonarrBackupZip(t *testing.T, sonarrAPIKey string) []byte {
	t.Helper()
	return buildTestSonarrBackupZipWith(t, sonarrAPIKey)
}

// buildTestSonarrBackupZipWith is buildTestSonarrBackupZip with extra SQL statements run after the fixture's own.
func buildTestSonarrBackupZipWith(t *testing.T, sonarrAPIKey string, extra ...string) []byte {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sonarr.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE CustomFormats (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Specifications TEXT NOT NULL, IncludeCustomFormatWhenRenaming INTEGER NOT NULL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, FormatItems TEXT NOT NULL, UpgradeAllowed INTEGER, MinFormatScore INTEGER NOT NULL, CutoffFormatScore INTEGER NOT NULL, MinUpgradeFormatScore INTEGER NOT NULL DEFAULT 1);
CREATE TABLE Series (Id INTEGER PRIMARY KEY AUTOINCREMENT, TvdbId INTEGER NOT NULL, ImdbId TEXT, Title TEXT NOT NULL, TitleSlug TEXT, CleanTitle TEXT, SortTitle TEXT, Status INTEGER NOT NULL, Overview TEXT, Monitored INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL, SeasonFolder INTEGER NOT NULL, SeriesType INTEGER NOT NULL, Network TEXT, Path TEXT NOT NULL, RootFolderPath TEXT, Year INTEGER NOT NULL, Runtime INTEGER NOT NULL, Images TEXT NOT NULL, Genres TEXT, Tags TEXT, Added DATETIME, Ratings TEXT, Certification TEXT, UseSceneNumbering INTEGER NOT NULL, OriginalLanguage INTEGER NOT NULL DEFAULT 1, Seasons TEXT NOT NULL, AlternateTitles TEXT);
CREATE TABLE Episodes (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, EpisodeNumber INTEGER NOT NULL, Title TEXT, Overview TEXT, AirDate TEXT, AirDateUtc DATETIME, Monitored INTEGER NOT NULL, EpisodeFileId INTEGER NOT NULL DEFAULT 0);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("ddl: %v", err)
	}
	stmts := []string{
		`INSERT INTO RootFolders (Id, Path) VALUES (1, '/tv')`,
		`INSERT INTO Tags (Id, Label) VALUES (1, 'anime')`,
		`INSERT INTO CustomFormats (Id, Name, Specifications, IncludeCustomFormatWhenRenaming) VALUES (1, 'WEB-Tier-01', '[{"name":"WEB","implementation":"SourceSpecification","negate":false,"required":true,"fields":{"value":7}}]', 0)`,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore) VALUES (1, 'WEB-1080p', 3, '[{"quality":3,"items":[],"allowed":true}]', 1, '[{"format":1,"score":50}]', 1, 0, 50, 1)`,
		`INSERT INTO Series (Id, TvdbId, ImdbId, Title, TitleSlug, CleanTitle, SortTitle, Status, Overview, Monitored, QualityProfileId, SeasonFolder, SeriesType, Network, Path, RootFolderPath, Year, Runtime, Images, Genres, Tags, Added, Ratings, Certification, UseSceneNumbering, OriginalLanguage, Seasons, AlternateTitles) VALUES (1, 81189, 'tt0903747', 'Breaking Bad', 'breaking-bad', 'breakingbad', 'breaking bad', 1, 'Chemistry teacher', 1, 1, 1, 0, 'AMC', '/tv/Breaking Bad', '/tv', 2008, 45, '[]', '["Drama"]', '[1]', '2024-01-01 00:00:00Z', '{"votes":100,"value":9.5}', 'TV-MA', 0, 1, '[{"seasonNumber":1,"monitored":true}]', '[]')`,
		`INSERT INTO Episodes (Id, SeriesId, SeasonNumber, EpisodeNumber, Title, Monitored, EpisodeFileId) VALUES (10, 1, 1, 1, 'Pilot', 1, 0)`,
	}
	for _, stmt := range append(stmts, extra...) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("stmt %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read sonarr.db: %v", err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{
		"sonarr.db":  rawDB,
		"config.xml": []byte("<Config><ApiKey>" + sonarrAPIKey + "</ApiKey></Config>"),
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func buildTestProwlarrBackupZip(t *testing.T, prowlarrAPIKey string) []byte {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "prowlarr.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE Indexers (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, Enable INTEGER NOT NULL, Priority INTEGER NOT NULL DEFAULT 25, Tags TEXT);
CREATE TABLE IndexerProxies (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, Tags TEXT);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("ddl: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO Tags (Id, Label) VALUES (1, 'prowlarr-tag')`,
		`INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, Enable, Priority, Tags) VALUES (1, 'ProwlarrTorznab', 'Torznab', '{"baseUrl":"https://tracker.example","apiPath":"/api","apiKey":"secret-idx-key"}', 'TorznabSettings', 1, 20, '[1]')`,
		`INSERT INTO IndexerProxies (Id, Name, Implementation, Settings, ConfigContract, Tags) VALUES (1, 'FlareProxy', 'FlareSolverr', '{"host":"http://flaresolverr:8191","requestTimeout":60}', 'FlareSolverrSettings', '[1]')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("stmt %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read prowlarr.db: %v", err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{
		"prowlarr.db": rawDB,
		"config.xml":  []byte("<Config><ApiKey>" + prowlarrAPIKey + "</ApiKey></Config>"),
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func doAppMultipartMigration(t *testing.T, srv *Server, path, apiKey, fileField, filename string, fileBytes []byte, fields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("WriteField %s: %v", k, err)
		}
	}
	if filename != "" {
		fw, err := mw.CreateFormFile(fileField, filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := io.Copy(fw, bytes.NewReader(fileBytes)); err != nil {
			t.Fatalf("copy file bytes: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestSonarrMigrationMultipartLiveAndPreserveAPIKey(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	initialKey := "0123456789abcdef0123456789abcdef"
	sonarrKey := "sonarrkey00112233445566778899aabb"

	srv, logBuf := newTestServer(t, func(sc *ServerConfig, _ *bytes.Buffer) {
		sc.ConfigPath = cfgPath
		sc.Config.DataDir = cfgDir
		sc.Config.DBPath = filepath.Join(cfgDir, "telecine.db")
		sc.Config.APIKey = initialKey
	})
	if err := config.Save(cfgPath, *srv.cfg); err != nil {
		t.Fatalf("seed config.yaml: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)
	requireMigrationKeyPersistenceBoundary(t, srv)
	zipBytes := buildTestSonarrBackupZip(t, sonarrKey)

	// Dry-run multipart upload via "file" field leaves DB and API key unchanged.
	dryRec := doAppMultipartMigration(t, srv, "/api/v3/migration/sonarr", initialKey, "file", "sonarr_backup.zip", zipBytes, map[string]string{
		"dryRun":         "true",
		"preserveApiKey": "true",
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("sonarr dry-run status = %d, body=%s", dryRec.Code, dryRec.Body.String())
	}
	var dryResp SonarrMigrationResponse
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode sonarr dry-run: %v", err)
	}
	if !dryResp.DryRun || dryResp.Counts.Series.Created != 1 || dryResp.NewAPIKey != "" {
		t.Fatalf("unexpected sonarr dry-run report: %+v", dryResp)
	}
	seriesAfterDry, err := srv.store.ReadQueries().ListSeries(context.Background())
	if err != nil || len(seriesAfterDry) != 0 {
		t.Fatalf("expected 0 series after dry-run, got %d (err=%v)", len(seriesAfterDry), err)
	}

	// Real import rotates API key cleanly.
	impRec := doAppMultipartMigration(t, srv, "/api/v3/migration/sonarr", initialKey, "file", "sonarr_backup.zip", zipBytes, map[string]string{
		"dryRun":         "false",
		"preserveApiKey": "true",
	})
	if impRec.Code != http.StatusOK {
		t.Fatalf("sonarr import status = %d, body=%s", impRec.Code, impRec.Body.String())
	}
	var impResp SonarrMigrationResponse
	if err := json.Unmarshal(impRec.Body.Bytes(), &impResp); err != nil {
		t.Fatalf("decode sonarr import: %v", err)
	}
	if !impResp.APIKeyPreserved || impResp.NewAPIKey != sonarrKey || impResp.Counts.Series.Created != 1 || impResp.Counts.Episodes.Created != 1 {
		t.Fatalf("unexpected sonarr import report: %+v", impResp)
	}
	if srv.CurrentAPIKey() != sonarrKey {
		t.Fatalf("CurrentAPIKey() = %q, want %q", srv.CurrentAPIKey(), sonarrKey)
	}

	// Old key fails, new key works.
	oldReq := httptest.NewRequest(http.MethodGet, "/api/v3/qualityprofile", nil)
	oldReq.Header.Set("X-Api-Key", initialKey)
	oldRec := httptest.NewRecorder()
	srv.ServeHTTP(oldRec, oldReq)
	if oldRec.Code != http.StatusUnauthorized {
		t.Fatalf("old key status = %d, want 401", oldRec.Code)
	}

	newReq := httptest.NewRequest(http.MethodGet, "/api/v3/qualityprofile", nil)
	newReq.Header.Set("X-Api-Key", sonarrKey)
	newRec := httptest.NewRecorder()
	srv.ServeHTTP(newRec, newReq)
	if newRec.Code != http.StatusOK {
		t.Fatalf("new key status = %d, body=%s", newRec.Code, newRec.Body.String())
	}
	tvProfiles, err := srv.store.ReadQueries().ListQualityProfilesByMediaType(context.Background(), "series")
	if err != nil || len(tvProfiles) == 0 || tvProfiles[0].Name != "WEB-1080p" {
		t.Fatalf("expected series-scoped WEB-1080p profile after Sonarr import, got %+v (err=%v)", tvProfiles, err)
	}

	// Live API multipart form (fromUrl + fromApiKey) like web UI sends.
	liveSonarrKey := "live-sonarr-secret-xyz"
	mockSonarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != liveSonarrKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			_, _ = io.WriteString(w, `[{"id":1,"path":"/tv-live"}]`)
		case "/api/v3/tag":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/config/naming":
			_, _ = io.WriteString(w, `{"renameEpisodes":true}`)
		case "/api/v3/config/host":
			_, _ = io.WriteString(w, `{"apiKey":"`+liveSonarrKey+`"}`)
		case "/api/v3/qualitydefinition", "/api/v3/customformat", "/api/v3/qualityprofile", "/api/v3/importlistexclusion", "/api/v3/series", "/api/v3/indexer", "/api/v3/downloadclient", "/api/v3/notification":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v3/blocklist":
			_, _ = io.WriteString(w, `{"page":1,"pageSize":100,"totalRecords":0,"records":[]}`)
		case "/api/v3/history":
			_, _ = io.WriteString(w, `{"page":1,"pageSize":100,"totalRecords":0,"records":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSonarr.Close()

	liveRec := doAppMultipartMigration(t, srv, "/api/v3/migration/sonarr", sonarrKey, "", "", nil, map[string]string{
		"fromUrl":    mockSonarr.URL,
		"fromApiKey": liveSonarrKey,
		"dryRun":     "false",
	})
	if liveRec.Code != http.StatusOK {
		t.Fatalf("sonarr live multipart status = %d, body=%s", liveRec.Code, liveRec.Body.String())
	}
	var liveResp SonarrMigrationResponse
	if err := json.Unmarshal(liveRec.Body.Bytes(), &liveResp); err != nil {
		t.Fatalf("decode sonarr live response: %v", err)
	}
	if liveResp.Source != "live_api" || liveResp.Counts.RootFolders.Created != 1 {
		t.Fatalf("unexpected sonarr live response: %+v", liveResp)
	}

	if strings.Contains(logBuf.String(), sonarrKey) || strings.Contains(logBuf.String(), initialKey) || strings.Contains(logBuf.String(), liveSonarrKey) {
		t.Fatalf("server logs leaked API key")
	}
}

func TestProwlarrMigrationMultipartLiveAndPreserveAPIKey(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	initialKey := "fedcba9876543210fedcba9876543210"
	prowlarrKey := "prowlarrkey00112233445566778899aa"

	srv, logBuf := newTestServer(t, func(sc *ServerConfig, _ *bytes.Buffer) {
		sc.ConfigPath = cfgPath
		sc.Config.DataDir = cfgDir
		sc.Config.DBPath = filepath.Join(cfgDir, "telecine.db")
		sc.Config.APIKey = initialKey
	})
	if err := config.Save(cfgPath, *srv.cfg); err != nil {
		t.Fatalf("seed config.yaml: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)
	requireMigrationKeyPersistenceBoundary(t, srv)
	zipBytes := buildTestProwlarrBackupZip(t, prowlarrKey)

	// Dry-run
	dryRec := doAppMultipartMigration(t, srv, "/api/v3/migration/prowlarr", initialKey, "file", "prowlarr_backup.zip", zipBytes, map[string]string{
		"dryRun":         "true",
		"preserveApiKey": "true",
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("prowlarr dry-run status = %d, body=%s", dryRec.Code, dryRec.Body.String())
	}
	var dryResp ProwlarrMigrationResponse
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode prowlarr dry-run: %v", err)
	}
	if !dryResp.DryRun || dryResp.Counts.Indexers.Created != 1 || dryResp.Counts.IndexerProxies.Created != 1 || dryResp.NewAPIKey != "" {
		t.Fatalf("unexpected prowlarr dry-run report: %+v", dryResp)
	}

	// Real import + preserveApiKey
	impRec := doAppMultipartMigration(t, srv, "/api/v3/migration/prowlarr", initialKey, "file", "prowlarr_backup.zip", zipBytes, map[string]string{
		"dryRun":         "false",
		"preserveApiKey": "true",
	})
	if impRec.Code != http.StatusOK {
		t.Fatalf("prowlarr import status = %d, body=%s", impRec.Code, impRec.Body.String())
	}
	var impResp ProwlarrMigrationResponse
	if err := json.Unmarshal(impRec.Body.Bytes(), &impResp); err != nil {
		t.Fatalf("decode prowlarr import: %v", err)
	}
	if !impResp.APIKeyPreserved || impResp.NewAPIKey != prowlarrKey || impResp.Counts.Indexers.Created != 1 || impResp.Counts.IndexerProxies.Created != 1 {
		t.Fatalf("unexpected prowlarr import report: %+v", impResp)
	}
	if srv.CurrentAPIKey() != prowlarrKey {
		t.Fatalf("CurrentAPIKey() = %q, want %q", srv.CurrentAPIKey(), prowlarrKey)
	}

	// Live JSON import with new API key
	liveProwlarrKey := "live-prowlarr-secret-key"
	mockProwlarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != liveProwlarrKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/tag":
			_, _ = io.WriteString(w, `[{"id":1,"label":"live-tag"}]`)
		case "/api/v1/indexer":
			_, _ = io.WriteString(w, `[{"id":1,"name":"LiveGeek","enable":true,"protocol":"usenet","priority":25,"implementation":"Newznab","configContract":"NewznabSettings","tags":[],"fields":[{"name":"baseUrl","value":"https://api.nzbgeek.info"},{"name":"apiKey","value":"********","privacy":"apiKey"}]}]`)
		case "/api/v1/indexerproxy", "/api/v1/downloadclient", "/api/v1/notification":
			_, _ = io.WriteString(w, `[]`)
		case "/api/v1/config/host":
			_, _ = io.WriteString(w, `{"apiKey":"`+liveProwlarrKey+`"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockProwlarr.Close()

	payload, _ := json.Marshal(map[string]any{
		"fromUrl":    mockProwlarr.URL,
		"fromApiKey": liveProwlarrKey,
		"dryRun":     false,
	})
	liveReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/prowlarr", bytes.NewReader(payload))
	liveReq.Header.Set("Content-Type", "application/json")
	liveReq.Header.Set("X-Api-Key", prowlarrKey)
	liveRec := httptest.NewRecorder()
	srv.ServeHTTP(liveRec, liveReq)
	if liveRec.Code != http.StatusOK {
		t.Fatalf("prowlarr live JSON status = %d, body=%s", liveRec.Code, liveRec.Body.String())
	}
	var liveResp ProwlarrMigrationResponse
	if err := json.Unmarshal(liveRec.Body.Bytes(), &liveResp); err != nil {
		t.Fatalf("decode prowlarr live response: %v", err)
	}
	if liveResp.Source != "live_api" || liveResp.Counts.Indexers.Created != 1 || len(liveResp.MaskedSecretFields) != 1 {
		t.Fatalf("unexpected prowlarr live response: %+v", liveResp)
	}

	if strings.Contains(logBuf.String(), prowlarrKey) || strings.Contains(logBuf.String(), initialKey) || strings.Contains(logBuf.String(), liveProwlarrKey) {
		t.Fatalf("server logs leaked API key")
	}
}

func TestSonarrAndProwlarrMigrationActivatesPreservedAPIKeyWithoutPersistingEnvSecret(t *testing.T) {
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

func TestMigrationPreserveAPIKeyRejectedWhenAPIKeyIsEnvManaged(t *testing.T) {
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
