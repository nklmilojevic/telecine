package sonarrimport_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
)

// The missing files a preview lists carry the fingerprint the import checks,
// and a backup whose missing file now comes from another source row at the
// same path no longer matches the reviewed preview.
func TestMissingFilesFingerprintIsBoundToTheSourceRows(t *testing.T) {
	ctx := context.Background()
	tvRoot := filepath.Join(t.TempDir(), "tv")
	dbPath, configXMLPath, _ := buildSyntheticSonarrV4FixtureAt(t, tvRoot)
	st, targetDB := openTempStore(t)
	opts := sonarrimport.Options{FromDB: dbPath, ConfigXML: configXMLPath, TargetDB: targetDB, TargetStore: st}

	dryOpts := opts
	dryOpts.DryRun = true
	dry, err := sonarrimport.Run(ctx, dryOpts)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(dry.MissingFiles) != 1 {
		t.Fatalf("dry run lists %+v, want one missing file", dry.MissingFiles)
	}
	snap, err := sonarrimport.ReadSnapshot(ctx, opts)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	listed, err := sonarrimport.MissingFiles(snap, nil)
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
	if _, err := src.ExecContext(ctx, `UPDATE EpisodeFiles SET Id = 89 WHERE Id = 88; UPDATE Episodes SET EpisodeFileId = 89 WHERE EpisodeFileId = 88`); err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	opts.SkipMissingFiles = true
	opts.ReviewedMissingFiles = dry.MissingFilesFingerprint
	if _, err := sonarrimport.Run(ctx, opts); !errors.Is(err, migrationfiles.ErrChangedSincePreview) {
		t.Fatalf("import after the source row changed: err = %v, want ErrChangedSincePreview", err)
	}
	// The refusal changed nothing.
	if series, err := st.ReadQueries().ListSeries(ctx); err != nil || len(series) != 0 {
		t.Fatalf("refused import wrote %d series (err=%v), want none", len(series), err)
	}
}
