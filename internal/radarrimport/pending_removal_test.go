package radarrimport_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A movie file a committed delete has not finished removing is not
// catalogued again by a migration: the journal would delete the file under
// the new row.
func TestMigrationRefusesAMovieFileAPendingDeleteWillRemove(t *testing.T) {
	ctx := context.Background()
	moviesRoot := filepath.Join(t.TempDir(), "movies")
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
	video := filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix (1999) Bluray-1080p.mkv")
	writeMediaFile(t, video)
	st := openTempStore(t)
	q := st.WriteQueries()
	if _, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
		GroupID: "pending-delete", Seq: 1, MediaType: "movie", MediaID: 99, Kind: "remove",
		Src: video, Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-16T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CommitFileOpGroup(ctx, "pending-delete"); err != nil {
		t.Fatal(err)
	}

	_, err := radarrimport.Import(ctx, st, radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath})
	if !errors.Is(err, radarrimport.ErrRemovalPending) {
		t.Fatalf("migration = %v, want ErrRemovalPending", err)
	}
	if files, err := st.ReadQueries().ListMovieFiles(ctx); err != nil || len(files) != 0 {
		t.Fatalf("movie_files = %+v (err=%v), want none", files, err)
	}
}

// commitOp records a committed op of another movie.
func commitOp(t *testing.T, q *sqlc.Queries, kind, src, dst string) {
	t.Helper()
	ctx := context.Background()
	if _, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
		GroupID: "pending", Seq: 1, MediaType: "movie", MediaID: 99, Kind: kind,
		Src: src, Dst: dst, Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-16T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CommitFileOpGroup(ctx, "pending"); err != nil {
		t.Fatal(err)
	}
}

// An upgrade in place moved the old video aside before its commit; its
// pending cleanup removes only that, so the video at the path, its keeper,
// is migrated.
func TestMigrationCataloguesTheKeeperOfAPendingInPlaceRetirement(t *testing.T) {
	ctx := context.Background()
	moviesRoot := filepath.Join(t.TempDir(), "movies")
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
	video := filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix (1999) Bluray-1080p.mkv")
	writeMediaFile(t, video)
	st := openTempStore(t)
	commitOp(t, st.WriteQueries(), "retire", video, video)

	if _, err := radarrimport.Import(ctx, st, radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath}); err != nil {
		t.Fatalf("migration = %v, want the keeper migrated", err)
	}
	if files, err := st.ReadQueries().ListMovieFiles(ctx); err != nil || len(files) != 1 || files[0].Path != video {
		t.Fatalf("movie_files = %+v (err=%v), want the keeper", files, err)
	}
}

// The journal records a removal with its parent folders resolved; a
// backup naming the same video through a symlinked folder is refused too.
func TestMigrationRefusesAPendingRemovalOfAVideoItNamesThroughASymlink(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	real := filepath.Join(dir, "real-movies")
	if err := os.Mkdir(real, 0o750); err != nil {
		t.Fatal(err)
	}
	moviesRoot := filepath.Join(dir, "movies")
	if err := os.Symlink(real, moviesRoot); err != nil {
		t.Fatal(err)
	}
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
	video := filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix (1999) Bluray-1080p.mkv")
	writeMediaFile(t, video)
	resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(video))
	if err != nil {
		t.Fatal(err)
	}
	st := openTempStore(t)
	commitOp(t, st.WriteQueries(), "remove", filepath.Join(resolvedDir, filepath.Base(video)), "")

	_, err = radarrimport.Import(ctx, st, radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath})
	if !errors.Is(err, radarrimport.ErrRemovalPending) {
		t.Fatalf("migration = %v, want ErrRemovalPending", err)
	}
	if files, err := st.ReadQueries().ListMovieFiles(ctx); err != nil || len(files) != 0 {
		t.Fatalf("movie_files = %+v (err=%v), want none", files, err)
	}
}
