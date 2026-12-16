package v3

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
)

// missingMovieFileSQL adds a file row for the fixture's movie at a path that
// is not on disk: /movies does not exist here.
var missingMovieFileSQL = []string{
	`CREATE TABLE MovieFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, MovieId INTEGER NOT NULL, Quality TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, SceneName TEXT, MediaInfo TEXT, ReleaseGroup TEXT, RelativePath TEXT, Edition TEXT, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL, OriginalFilePath TEXT)`,
	`INSERT INTO MovieFiles (Id, MovieId, Quality, Size, DateAdded, RelativePath, Languages, IndexerFlags) VALUES (1, 1, '{"quality":7,"revision":{"version":1,"real":0,"isRepack":false}}', 1000, '2024-01-01 00:00:00Z', 'Inception.mkv', '[1]', 0)`,
	`UPDATE Movies SET MovieFileId = 1 WHERE Id = 1`,
}

// missingEpisodeFileSQL adds a file row for the fixture's series at a path
// that is not on disk: /tv does not exist here.
var missingEpisodeFileSQL = []string{
	`CREATE TABLE EpisodeFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, RelativePath TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, OriginalFilePath TEXT, SceneName TEXT, ReleaseGroup TEXT, Quality TEXT NOT NULL, Language INTEGER NOT NULL, MediaInfo TEXT)`,
	`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, Quality, Language) VALUES (7, 1, 1, 'Season 01/Breaking Bad - S01E01.mkv', 1000, '2024-01-01 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', 1)`,
}

func newMigrationTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	cfgDir := t.TempDir()
	key := "0123456789abcdef0123456789abcdef"
	srv, _ := newTestServer(t, func(sc *ServerConfig, _ *bytes.Buffer) {
		sc.ConfigPath = filepath.Join(cfgDir, "config.yaml")
		sc.Config.DataDir = cfgDir
		sc.Config.DBPath = filepath.Join(cfgDir, "telecine.db")
		sc.Config.APIKey = key
	})
	return srv, key
}

func decodeMissingFiles(t *testing.T, body []byte) []migrationfiles.MissingFile {
	t.Helper()
	var resp struct {
		MissingFiles []migrationfiles.MissingFile `json:"missingFiles"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, body)
	}
	return resp.MissingFiles
}

// A migration whose backup lists files that are not on disk: the preview
// lists them with a likely cause, applying without confirmation is a 409 that
// writes nothing, and applying with confirmation skips exactly those rows.
func TestMigrationOfMissingFilesNeedsConfirmationAndSkipsThem(t *testing.T) {
	ctx := context.Background()

	t.Run("radarr", func(t *testing.T) {
		srv, key := newMigrationTestServer(t)
		zipBytes := buildTestRadarrBackupZipWith(t, "feedface00112233445566778899aabb", missingMovieFileSQL...)
		wantPath := "/movies/Inception (2010)/Inception.mkv"

		dry := doMultipartMigration(t, srv, key, "radarr_backup.zip", zipBytes, map[string]string{"dryRun": "true"})
		if dry.Code != http.StatusOK {
			t.Fatalf("preview status = %d, body=%s", dry.Code, dry.Body.String())
		}
		missing := decodeMissingFiles(t, dry.Body.Bytes())
		if len(missing) != 1 || missing[0].Path != wantPath || !strings.Contains(missing[0].Cause, "not reachable") {
			t.Fatalf("preview missingFiles = %+v, want %s with an unreachable root folder", missing, wantPath)
		}

		unconfirmed := doMultipartMigration(t, srv, key, "radarr_backup.zip", zipBytes, map[string]string{"dryRun": "false"})
		if unconfirmed.Code != http.StatusConflict || !strings.Contains(unconfirmed.Body.String(), "missing on disk") {
			t.Fatalf("unconfirmed import status = %d, body=%s, want 409", unconfirmed.Code, unconfirmed.Body.String())
		}
		if movies, err := srv.store.ReadQueries().ListMovies(ctx); err != nil || len(movies) != 0 {
			t.Fatalf("unconfirmed import wrote %d movies (err=%v), want none", len(movies), err)
		}

		confirmed := doMultipartMigration(t, srv, key, "radarr_backup.zip", zipBytes, map[string]string{"dryRun": "false", "skipMissingFiles": "true"})
		if confirmed.Code != http.StatusOK {
			t.Fatalf("confirmed import status = %d, body=%s", confirmed.Code, confirmed.Body.String())
		}
		if missing := decodeMissingFiles(t, confirmed.Body.Bytes()); len(missing) != 1 || missing[0].Path != wantPath {
			t.Fatalf("report missingFiles = %+v, want %s", missing, wantPath)
		}
		movies, err := srv.store.ReadQueries().ListMovies(ctx)
		if err != nil || len(movies) != 1 {
			t.Fatalf("movies after confirmed import = %d (err=%v), want 1", len(movies), err)
		}
		if files, err := srv.store.ReadQueries().ListMovieFiles(ctx); err != nil || len(files) != 0 {
			t.Fatalf("movie_files after confirmed import = %+v (err=%v), want none", files, err)
		}
	})

	t.Run("sonarr", func(t *testing.T) {
		srv, key := newMigrationTestServer(t)
		zipBytes := buildTestSonarrBackupZipWith(t, "sonarrkey00112233445566778899aabb", missingEpisodeFileSQL...)
		wantPath := "/tv/Breaking Bad/Season 01/Breaking Bad - S01E01.mkv"
		post := func(fields map[string]string) (int, string) {
			rec := doAppMultipartMigration(t, srv, "/api/v3/migration/sonarr", key, "file", "sonarr_backup.zip", zipBytes, fields)
			return rec.Code, rec.Body.String()
		}

		code, body := post(map[string]string{"dryRun": "true"})
		if code != http.StatusOK {
			t.Fatalf("preview status = %d, body=%s", code, body)
		}
		if missing := decodeMissingFiles(t, []byte(body)); len(missing) != 1 || missing[0].Path != wantPath {
			t.Fatalf("preview missingFiles = %+v, want %s", missing, wantPath)
		}

		if code, body := post(map[string]string{"dryRun": "false"}); code != http.StatusConflict {
			t.Fatalf("unconfirmed import status = %d, body=%s, want 409", code, body)
		}
		if series, err := srv.store.ReadQueries().ListSeries(ctx); err != nil || len(series) != 0 {
			t.Fatalf("unconfirmed import wrote %d series (err=%v), want none", len(series), err)
		}

		code, body = post(map[string]string{"dryRun": "false", "skipMissingFiles": "true"})
		if code != http.StatusOK {
			t.Fatalf("confirmed import status = %d, body=%s", code, body)
		}
		if missing := decodeMissingFiles(t, []byte(body)); len(missing) != 1 || missing[0].Path != wantPath {
			t.Fatalf("report missingFiles = %+v, want %s", missing, wantPath)
		}
		if files, err := srv.store.ReadQueries().ListEpisodeFiles(ctx); err != nil || len(files) != 0 {
			t.Fatalf("episode_files after confirmed import = %+v (err=%v), want none", files, err)
		}
	})
}

// skipMissingFiles belongs to the Radarr and Sonarr migrations. The other
// migration routes ignore the field, whatever its value, as they did before
// it existed.
func TestOtherMigrationRoutesIgnoreSkipMissingFiles(t *testing.T) {
	srv, key := newMigrationTestServer(t)
	zipBytes := buildTestProwlarrBackupZip(t, "prowlarrkey0011223344556677889900")

	multipart := doAppMultipartMigration(t, srv, "/api/v3/migration/prowlarr", key, "file", "prowlarr_backup.zip", zipBytes,
		map[string]string{"dryRun": "true", "skipMissingFiles": "not-a-bool"})
	if multipart.Code != http.StatusOK {
		t.Fatalf("prowlarr multipart status = %d, body=%s, want 200", multipart.Code, multipart.Body.String())
	}

	form := url.Values{"fromUrl": {"http://127.0.0.1:1"}, "fromApiKey": {"key"}, "dryRun": {"true"}, "skipMissingFiles": {"not-a-bool"}}
	req := httptest.NewRequest(http.MethodPost, "/api/v3/migration/prowlarr", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Api-Key", key)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "skipMissingFiles") {
		t.Fatalf("prowlarr form request rejected the field: status %d, body=%s", rec.Code, rec.Body.String())
	}
}
