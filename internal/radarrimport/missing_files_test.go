package radarrimport_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
)

// A backup whose movie file is not on disk: the dry run lists it with a likely
// cause, a migration without confirmation writes nothing, and a confirmed one
// imports the movie without the file row, so the catalog matches disk (I1).
func TestMigrationSkipsMovieFilesMissingOnDiskOnlyWhenConfirmed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		mounted   bool
		wantCause string
	}{
		{name: "file gone under a reachable root", mounted: true, wantCause: "not found under root folder"},
		{name: "root folder not mounted", mounted: false, wantCause: "not reachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			moviesRoot := filepath.Join(t.TempDir(), "movies")
			if tc.mounted {
				if err := os.MkdirAll(moviesRoot, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
			wantPath := filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix (1999) Bluray-1080p.mkv")
			opts := radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath}
			st := openTempStore(t)

			dryOpts := opts
			dryOpts.DryRun = true
			dry, err := radarrimport.Import(ctx, st, dryOpts)
			if err != nil {
				t.Fatalf("dry run: %v", err)
			}
			if dry.MovieFiles.Skipped != 1 || len(dry.MissingFiles) != 1 ||
				dry.MissingFiles[0].Path != wantPath || !strings.Contains(dry.MissingFiles[0].Cause, tc.wantCause) {
				t.Fatalf("dry run lists %+v (counts %+v), want %s with cause %q", dry.MissingFiles, dry.MovieFiles, wantPath, tc.wantCause)
			}
			if !strings.Contains(radarrimport.FormatReportText(dry), wantPath) {
				t.Fatalf("report text does not list %s:\n%s", wantPath, radarrimport.FormatReportText(dry))
			}

			if _, err := radarrimport.Import(ctx, st, opts); !errors.Is(err, migrationfiles.ErrUnconfirmed) {
				t.Fatalf("unconfirmed migration error = %v, want ErrUnconfirmed", err)
			}
			if movies, err := st.ReadQueries().ListMovies(ctx); err != nil || len(movies) != 0 {
				t.Fatalf("unconfirmed migration wrote %d movies (err=%v), want none", len(movies), err)
			}

			opts.SkipMissingFiles = true
			rep, err := radarrimport.Import(ctx, st, opts)
			if err != nil {
				t.Fatalf("confirmed migration: %v", err)
			}
			if rep.Movies.Created != 1 || rep.MovieFiles.Created != 0 || rep.MovieFiles.Skipped != 1 ||
				len(rep.MissingFiles) != 1 || rep.MissingFiles[0].Path != wantPath || rep.MissingFiles[0].Title != "The Matrix" {
				t.Fatalf("confirmed report movies %+v files %+v missing %+v", rep.Movies, rep.MovieFiles, rep.MissingFiles)
			}
			if files, err := st.ReadQueries().ListMovieFiles(ctx); err != nil || len(files) != 0 {
				t.Fatalf("movie_files = %+v (err=%v), want none", files, err)
			}
			violations, err := invariants.Check(ctx, st.ReaderDB(), invariants.Input{})
			if err != nil {
				t.Fatalf("check invariants: %v", err)
			}
			for _, v := range violations {
				// An unmounted root folder is itself reported (I4); the catalog must still match disk.
				if v.Invariant == invariants.I1CatalogMatchesDisk {
					t.Fatalf("I1 violated after migration: %v", v)
				}
			}
		})
	}
}

// A catalog path that is a symlink to a real file is not a library file the
// catalog invariant accepts, so the migration lists and skips it instead of
// recording the link.
func TestMigrationSkipsMovieFileThatIsASymlink(t *testing.T) {
	ctx := context.Background()
	moviesRoot := filepath.Join(t.TempDir(), "movies")
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
	target := filepath.Join(t.TempDir(), "elsewhere", "matrix.mkv")
	writeMediaFile(t, target)
	link := filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix (1999) Bluray-1080p.mkv")
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	st := openTempStore(t)

	rep, err := radarrimport.Import(ctx, st, radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath, SkipMissingFiles: true})
	if err != nil {
		t.Fatalf("migration: %v", err)
	}
	if len(rep.MissingFiles) != 1 || rep.MissingFiles[0].Path != link || !strings.Contains(rep.MissingFiles[0].Cause, "symbolic link") {
		t.Fatalf("missing files = %+v, want %s listed as a symbolic link", rep.MissingFiles, link)
	}
	if files, err := st.ReadQueries().ListMovieFiles(ctx); err != nil || len(files) != 0 {
		t.Fatalf("movie_files = %+v (err=%v), want none", files, err)
	}
}
