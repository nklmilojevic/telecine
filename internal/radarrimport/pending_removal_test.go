package radarrimport_test

import (
	"context"
	"errors"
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
