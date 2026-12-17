package radarrimport_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport"
)

// A dry run refuses a movie file a committed delete still removes, as the
// import it previews would, so a clean preview is not followed by a refused
// import that has already written the destination's config.
func TestMigrationDryRunRefusesAMovieFileAPendingDeleteWillRemove(t *testing.T) {
	ctx := context.Background()
	moviesRoot := filepath.Join(t.TempDir(), "movies")
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
	video := filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix (1999) Bluray-1080p.mkv")
	writeMediaFile(t, video)
	st := openTempStore(t)
	commitOp(t, st.WriteQueries(), "remove", video, "")

	_, err := radarrimport.Import(ctx, st, radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath, DryRun: true})
	if !errors.Is(err, radarrimport.ErrRemovalPending) {
		t.Fatalf("dry run = %v, want ErrRemovalPending", err)
	}
}
