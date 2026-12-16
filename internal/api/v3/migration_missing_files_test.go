package v3

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
)

// missingMovieFileSQL adds a file row for the fixture's movie. Its path is
// under the movie's folder, which a test points at a root of its own.
var missingMovieFileSQL = []string{
	`CREATE TABLE MovieFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, MovieId INTEGER NOT NULL, Quality TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, SceneName TEXT, MediaInfo TEXT, ReleaseGroup TEXT, RelativePath TEXT, Edition TEXT, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL, OriginalFilePath TEXT)`,
	`INSERT INTO MovieFiles (Id, MovieId, Quality, Size, DateAdded, RelativePath, Languages, IndexerFlags) VALUES (1, 1, '{"quality":7,"revision":{"version":1,"real":0,"isRepack":false}}', 1000, '2024-01-01 00:00:00Z', 'Inception.mkv', '[1]', 0)`,
	`UPDATE Movies SET MovieFileId = 1 WHERE Id = 1`,
}

// missingEpisodeFileSQL adds a file row for the fixture's series. Its path is
// under the series folder, which a test points at a root of its own.
var missingEpisodeFileSQL = []string{
	`CREATE TABLE EpisodeFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, RelativePath TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, OriginalFilePath TEXT, SceneName TEXT, ReleaseGroup TEXT, Quality TEXT NOT NULL, Language INTEGER NOT NULL, MediaInfo TEXT)`,
	`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, Quality, Language) VALUES (7, 1, 1, 'Season 01/Breaking Bad - S01E01.mkv', 1000, '2024-01-01 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', 1)`,
	`UPDATE Episodes SET EpisodeFileId = 7 WHERE SeriesId = 1 AND SeasonNumber = 1 AND EpisodeNumber = 1`,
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
		root := filepath.Join(t.TempDir(), "movies") // never created: an unmounted library
		movie := filepath.Join(root, "Inception (2010)")
		zipBytes := buildTestRadarrBackupZipWith(t, "feedface00112233445566778899aabb", append([]string{
			"UPDATE RootFolders SET Path = '" + root + "'",
			"UPDATE Movies SET Path = '" + movie + "'",
		}, missingMovieFileSQL...)...)
		wantPath := filepath.Join(movie, "Inception.mkv")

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
		root := filepath.Join(t.TempDir(), "tv") // never created: an unmounted library
		series := filepath.Join(root, "Breaking Bad")
		zipBytes := buildTestSonarrBackupZipWith(t, "sonarrkey00112233445566778899aabb", append([]string{
			"UPDATE RootFolders SET Path = '" + root + "'",
			"UPDATE Series SET Path = '" + series + "', RootFolderPath = '" + root + "'",
		}, missingEpisodeFileSQL...)...)
		wantPath := filepath.Join(series, "Season 01", "Breaking Bad - S01E01.mkv")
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
		var episodes, linked int
		if err := srv.store.WriterDB().QueryRowContext(ctx, `SELECT COUNT(*), COUNT(episode_file_id) FROM episodes WHERE season_number = 1 AND episode_number = 1`).Scan(&episodes, &linked); err != nil || episodes != 1 || linked != 0 {
			t.Fatalf("S01E01 rows = %d, linked = %d, err = %v; want the episode imported without its skipped file", episodes, linked, err)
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

// previewFingerprint runs a dry run and returns the missing files it lists
// and their fingerprint.
func previewFingerprint(t *testing.T, rec *httptest.ResponseRecorder) ([]migrationfiles.MissingFile, string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		MissingFiles []migrationfiles.MissingFile `json:"missingFiles"`
		Fingerprint  string                       `json:"missingFilesFingerprint"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Fingerprint == "" {
		t.Fatalf("preview response has no missingFilesFingerprint (err=%v): %s", err, rec.Body.String())
	}
	return resp.MissingFiles, resp.Fingerprint
}

// A confirmation covers the missing files the user reviewed. When the files
// missing at apply time differ from the preview, the migration is a 409 that
// writes nothing, and a fresh preview's confirmation applies.
func TestMigrationRejectsMissingFilesThatChangedSincePreview(t *testing.T) {
	ctx := context.Background()

	t.Run("sonarr: another file is missing at apply time", func(t *testing.T) {
		srv, key := newMigrationTestServer(t)
		root := filepath.Join(t.TempDir(), "tv")
		series := filepath.Join(root, "Breaking Bad")
		e01 := filepath.Join(series, "Season 01", "E01.mkv")
		e02 := filepath.Join(series, "Season 01", "E02.mkv")
		zipBytes := buildTestSonarrBackupZipWith(t, "sonarrkey00112233445566778899aabb",
			"UPDATE RootFolders SET Path = '"+root+"'",
			"UPDATE Series SET Path = '"+series+"', RootFolderPath = '"+root+"'",
			missingEpisodeFileSQL[0],
			`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, Quality, Language) VALUES (1, 1, 1, 'Season 01/E01.mkv', 1000, '2024-01-01 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', 1)`,
			`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, Quality, Language) VALUES (2, 1, 1, 'Season 01/E02.mkv', 1000, '2024-01-01 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', 1)`,
		)
		post := func(fields map[string]string) *httptest.ResponseRecorder {
			return doAppMultipartMigration(t, srv, "/api/v3/migration/sonarr", key, "file", "sonarr_backup.zip", zipBytes, fields)
		}
		writeTestFile(t, e01)

		missing, reviewed := previewFingerprint(t, post(map[string]string{"dryRun": "true"}))
		if len(missing) != 1 || missing[0].Path != e02 {
			t.Fatalf("preview lists %+v, want only %s", missing, e02)
		}
		writeTestFile(t, e02)
		if err := os.Remove(e01); err != nil {
			t.Fatal(err)
		}

		changed := post(map[string]string{"dryRun": "false", "skipMissingFiles": "true", "reviewedMissingFiles": reviewed})
		if changed.Code != http.StatusConflict || !strings.Contains(changed.Body.String(), "changed since the preview") {
			t.Fatalf("apply after the missing set changed: status %d, body=%s, want 409", changed.Code, changed.Body.String())
		}
		if s, err := srv.store.ReadQueries().ListSeries(ctx); err != nil || len(s) != 0 {
			t.Fatalf("rejected apply wrote %d series (err=%v), want none", len(s), err)
		}

		missing, reviewed = previewFingerprint(t, post(map[string]string{"dryRun": "true"}))
		if len(missing) != 1 || missing[0].Path != e01 {
			t.Fatalf("fresh preview lists %+v, want only %s", missing, e01)
		}
		if rec := post(map[string]string{"dryRun": "false", "skipMissingFiles": "true", "reviewedMissingFiles": reviewed}); rec.Code != http.StatusOK {
			t.Fatalf("apply of the fresh preview: status %d, body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("radarr: a file went missing after a preview that listed none", func(t *testing.T) {
		srv, key := newMigrationTestServer(t)
		root := filepath.Join(t.TempDir(), "movies")
		movie := filepath.Join(root, "Inception (2010)")
		file := filepath.Join(movie, "Inception.mkv")
		zipBytes := buildTestRadarrBackupZipWith(t, "feedface00112233445566778899aabb", append([]string{
			"UPDATE RootFolders SET Path = '" + root + "'",
			"UPDATE Movies SET Path = '" + movie + "'",
		}, missingMovieFileSQL...)...)
		writeTestFile(t, file)

		missing, reviewed := previewFingerprint(t, doMultipartMigration(t, srv, key, "radarr_backup.zip", zipBytes, map[string]string{"dryRun": "true"}))
		if len(missing) != 0 {
			t.Fatalf("preview lists %+v, want none", missing)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		changed := doMultipartMigration(t, srv, key, "radarr_backup.zip", zipBytes,
			map[string]string{"dryRun": "false", "skipMissingFiles": "true", "reviewedMissingFiles": reviewed})
		if changed.Code != http.StatusConflict {
			t.Fatalf("apply after a file went missing: status %d, body=%s, want 409", changed.Code, changed.Body.String())
		}
		if m, err := srv.store.ReadQueries().ListMovies(ctx); err != nil || len(m) != 0 {
			t.Fatalf("rejected apply wrote %d movies (err=%v), want none", len(m), err)
		}
	})
}

func writeTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A confirmation names the files the preview listed. If they all reappear
// before the apply, the import would add the rows the user agreed to skip,
// so the stale confirmation is a 409 too.
func TestMigrationRejectsPreviewWhoseMissingFilesAllReappeared(t *testing.T) {
	ctx := context.Background()
	srv, key := newMigrationTestServer(t)
	root := filepath.Join(t.TempDir(), "movies")
	movie := filepath.Join(root, "Inception (2010)")
	file := filepath.Join(movie, "Inception.mkv")
	zipBytes := buildTestRadarrBackupZipWith(t, "feedface00112233445566778899aabb", append([]string{
		"UPDATE RootFolders SET Path = '" + root + "'",
		"UPDATE Movies SET Path = '" + movie + "'",
	}, missingMovieFileSQL...)...)

	missing, reviewed := previewFingerprint(t, doMultipartMigration(t, srv, key, "radarr_backup.zip", zipBytes, map[string]string{"dryRun": "true"}))
	if len(missing) != 1 || missing[0].Path != file {
		t.Fatalf("preview lists %+v, want only %s", missing, file)
	}
	writeTestFile(t, file)

	stale := doMultipartMigration(t, srv, key, "radarr_backup.zip", zipBytes,
		map[string]string{"dryRun": "false", "skipMissingFiles": "true", "reviewedMissingFiles": reviewed})
	if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), "changed since the preview") {
		t.Fatalf("apply after every listed file reappeared: status %d, body=%s, want 409", stale.Code, stale.Body.String())
	}
	if m, err := srv.store.ReadQueries().ListMovies(ctx); err != nil || len(m) != 0 {
		t.Fatalf("rejected apply wrote %d movies (err=%v), want none", len(m), err)
	}
	if f, err := srv.store.ReadQueries().ListMovieFiles(ctx); err != nil || len(f) != 0 {
		t.Fatalf("rejected apply wrote movie files %+v (err=%v), want none", f, err)
	}
}

// The JSON parser of a route that does not read the missing-file fields
// ignores them like any unknown field, whatever their type.
func TestOtherMigrationRoutesIgnoreMissingFileFieldsInJSON(t *testing.T) {
	srv, key := newMigrationTestServer(t)
	body := `{"fromUrl":"http://127.0.0.1:1","fromApiKey":"key","dryRun":true,"skipMissingFiles":"yes","reviewedMissingFiles":123}`
	req := httptest.NewRequest(http.MethodPost, "/api/v3/migration/prowlarr", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", key)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "MissingFiles") || strings.Contains(rec.Body.String(), "invalid JSON") {
		t.Fatalf("prowlarr JSON request rejected the fields: status %d, body=%s", rec.Code, rec.Body.String())
	}
}
