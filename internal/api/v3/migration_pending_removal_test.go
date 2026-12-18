package v3

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// seedPendingRemoval records a committed delete of path that has not run.
func seedPendingRemoval(t *testing.T, srv *Server, path string) {
	t.Helper()
	ctx := context.Background()
	q := srv.store.WriteQueries()
	if _, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
		GroupID: "pending-delete", Seq: 1, MediaType: "movie", MediaID: 99, Kind: "remove",
		Src: path, Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-18T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CommitFileOpGroup(ctx, "pending-delete"); err != nil {
		t.Fatal(err)
	}
}

// A migration naming a file an unfinished journal op still owns is a
// conflict the caller can retry once Telecine has finished the op, not a
// server error.
func TestMigrationOfAFileAPendingRemovalOwnsIsAConflict(t *testing.T) {
	t.Run("radarr", func(t *testing.T) {
		srv, key := newMigrationTestServer(t)
		root := filepath.Join(t.TempDir(), "movies")
		movie := filepath.Join(root, "Inception (2010)")
		video := filepath.Join(movie, "Inception.mkv")
		writeTestFile(t, video)
		seedPendingRemoval(t, srv, video)
		zipBytes := buildTestRadarrBackupZipWith(t, "feedface00112233445566778899aabb", append([]string{
			"UPDATE RootFolders SET Path = '" + root + "'",
			"UPDATE Movies SET Path = '" + movie + "'",
		}, missingMovieFileSQL...)...)

		for _, dryRun := range []string{"true", "false"} {
			rec := doMultipartMigration(t, srv, key, "radarr_backup.zip", zipBytes, map[string]string{"dryRun": dryRun})
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "migrate again") {
				t.Fatalf("dryRun=%s: status = %d, body=%s; want 409 asking to migrate again", dryRun, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("sonarr", func(t *testing.T) {
		srv, key := newMigrationTestServer(t)
		root := filepath.Join(t.TempDir(), "tv")
		series := filepath.Join(root, "Breaking Bad")
		video := filepath.Join(series, "Season 01", "Breaking Bad - S01E01.mkv")
		writeTestFile(t, video)
		seedPendingRemoval(t, srv, video)
		zipBytes := buildTestSonarrBackupZipWith(t, "sonarrkey00112233445566778899aabb", append([]string{
			"UPDATE RootFolders SET Path = '" + root + "'",
			"UPDATE Series SET Path = '" + series + "', RootFolderPath = '" + root + "'",
		}, missingEpisodeFileSQL...)...)

		for _, dryRun := range []string{"true", "false"} {
			rec := doAppMultipartMigration(t, srv, "/api/v3/migration/sonarr", key, "file", "sonarr_backup.zip", zipBytes, map[string]string{"dryRun": dryRun})
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "migrate again") {
				t.Fatalf("dryRun=%s: status = %d, body=%s; want 409 asking to migrate again", dryRun, rec.Code, rec.Body.String())
			}
		}
	})
}
