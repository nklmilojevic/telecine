package radarrimport_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
)

// The missing files a preview lists carry the fingerprint the import checks,
// and a backup whose missing file now comes from another source row at the
// same path no longer matches the reviewed preview.
func TestMissingFilesFingerprintIsBoundToTheSourceRows(t *testing.T) {
	ctx := context.Background()
	moviesRoot := filepath.Join(t.TempDir(), "movies")
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
	opts := radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath}
	st := openTempStore(t)

	dryOpts := opts
	dryOpts.DryRun = true
	dry, err := radarrimport.Import(ctx, st, dryOpts)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(dry.MissingFiles) != 1 {
		t.Fatalf("dry run lists %+v, want one missing file", dry.MissingFiles)
	}
	snap, err := radarrimport.ReadSnapshot(ctx, opts)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	listed, err := radarrimport.MissingFiles(snap, nil)
	if err != nil {
		t.Fatalf("missing files: %v", err)
	}
	if got := migrationfiles.Fingerprint(listed); got != dry.MissingFilesFingerprint {
		t.Fatalf("MissingFiles fingerprint %q, import report %q", got, dry.MissingFilesFingerprint)
	}

	src, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.ExecContext(ctx, `UPDATE MovieFiles SET Id = 89 WHERE Id = 88; UPDATE Movies SET MovieFileId = 89 WHERE MovieFileId = 88`); err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	opts.SkipMissingFiles = true
	opts.ReviewedMissingFiles = dry.MissingFilesFingerprint
	if _, err := radarrimport.Import(ctx, st, opts); !errors.Is(err, migrationfiles.ErrChangedSincePreview) {
		t.Fatalf("import after the source row changed: err = %v, want ErrChangedSincePreview", err)
	}
	if movies, err := st.ReadQueries().ListMovies(ctx); err != nil || len(movies) != 0 {
		t.Fatalf("refused import wrote %d movies (err=%v), want none", len(movies), err)
	}
}
