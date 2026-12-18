package radarrimport_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport"
)

// A pending delete of one hard link of a video leaves the video's own
// entry alone on any volume: the migration catalogues the video at its
// path.
func TestMigrationCataloguesAVideoWhoseOtherHardLinkIsPendingRemoval(t *testing.T) {
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	moviesRoot := filepath.Join(dir, "movies")
	video := filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix (1999) Bluray-1080p.mkv")
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
	writeMediaFile(t, video)
	link := filepath.Join(filepath.Dir(video), "link.mkv")
	if err := os.Link(video, link); err != nil {
		t.Fatal(err)
	}
	st := openTempStore(t)
	commitOp(t, st.WriteQueries(), "remove", link, "")

	if _, err := radarrimport.Import(ctx, st, radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath}); err != nil {
		t.Fatalf("migration = %v; want the video migrated", err)
	}
	files, err := st.ReadQueries().ListMovieFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != video {
		t.Fatalf("movie_files = %+v; want one row at %s", files, video)
	}
}
