package sonarrimport_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
)

// A backup whose episode file is not on disk: the dry run lists it with a
// likely cause, a migration without confirmation writes nothing, and a
// confirmed one imports the series without the file row, so its episode stays
// missing and the catalog matches disk (I1).
func TestMigrationSkipsEpisodeFilesMissingOnDiskOnlyWhenConfirmed(t *testing.T) {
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
			tvRoot := filepath.Join(t.TempDir(), "tv")
			if tc.mounted {
				if err := os.MkdirAll(tvRoot, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			dbPath, configXMLPath, _ := buildSyntheticSonarrV4FixtureAt(t, tvRoot)
			wantPath := filepath.Join(tvRoot, "Frieren", "Season 01", "Frieren - S01E01.mkv")
			st, targetDB := openTempStore(t)
			opts := sonarrimport.Options{FromDB: dbPath, ConfigXML: configXMLPath, TargetDB: targetDB, TargetStore: st}

			dryOpts := opts
			dryOpts.DryRun = true
			dry, err := sonarrimport.Run(ctx, dryOpts)
			if err != nil {
				t.Fatalf("dry run: %v", err)
			}
			if dry.Counts.EpisodeFiles.Skipped != 1 || len(dry.MissingFiles) != 1 ||
				dry.MissingFiles[0].Path != wantPath || !strings.Contains(dry.MissingFiles[0].Cause, tc.wantCause) {
				t.Fatalf("dry run lists %+v (counts %+v), want %s with cause %q", dry.MissingFiles, dry.Counts.EpisodeFiles, wantPath, tc.wantCause)
			}
			if !strings.Contains(sonarrimport.FormatReportText(*dry), wantPath) {
				t.Fatalf("report text does not list %s:\n%s", wantPath, sonarrimport.FormatReportText(*dry))
			}

			if _, err := sonarrimport.Run(ctx, opts); !errors.Is(err, migrationfiles.ErrUnconfirmed) {
				t.Fatalf("unconfirmed migration error = %v, want ErrUnconfirmed", err)
			}
			if series, err := st.ReadQueries().ListSeries(ctx); err != nil || len(series) != 0 {
				t.Fatalf("unconfirmed migration wrote %d series (err=%v), want none", len(series), err)
			}

			opts.SkipMissingFiles = true
			rep, err := sonarrimport.Run(ctx, opts)
			if err != nil {
				t.Fatalf("confirmed migration: %v", err)
			}
			if rep.Counts.Series.Created != 1 || rep.Counts.EpisodeFiles.Created != 0 || rep.Counts.EpisodeFiles.Skipped != 1 ||
				len(rep.MissingFiles) != 1 || rep.MissingFiles[0].Path != wantPath || !strings.HasSuffix(rep.MissingFiles[0].Title, "season 1") {
				t.Fatalf("confirmed report series %+v files %+v missing %+v", rep.Counts.Series, rep.Counts.EpisodeFiles, rep.MissingFiles)
			}
			if files, err := st.ReadQueries().ListEpisodeFiles(ctx); err != nil || len(files) != 0 {
				t.Fatalf("episode_files = %+v (err=%v), want none", files, err)
			}
			series, err := st.ReadQueries().ListSeries(ctx)
			if err != nil || len(series) != 1 {
				t.Fatalf("series = %d (err=%v), want 1", len(series), err)
			}
			episodes, err := st.ReadQueries().ListEpisodesBySeries(ctx, series[0].ID)
			if err != nil || len(episodes) == 0 {
				t.Fatalf("episodes = %d (err=%v), want the series' episodes", len(episodes), err)
			}
			for _, ep := range episodes {
				if ep.EpisodeFileID.Valid {
					t.Fatalf("episode %d links file %d that was skipped", ep.ID, ep.EpisodeFileID.Int64)
				}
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

// Re-running a migration after a file went missing keeps the row the first
// run wrote, still linked to its episode: skipping never deletes.
func TestMigrationRerunKeepsEpisodeFileRowWhoseFileWentMissing(t *testing.T) {
	ctx := context.Background()
	tvRoot := filepath.Join(t.TempDir(), "tv")
	dbPath, configXMLPath, _ := buildSyntheticSonarrV4FixtureAt(t, tvRoot)
	file := filepath.Join(tvRoot, "Frieren", "Season 01", "Frieren - S01E01.mkv")
	writeMediaFile(t, file)
	st, targetDB := openTempStore(t)
	opts := sonarrimport.Options{FromDB: dbPath, ConfigXML: configXMLPath, TargetDB: targetDB, TargetStore: st}

	if _, err := sonarrimport.Run(ctx, opts); err != nil {
		t.Fatalf("first migration: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	opts.SkipMissingFiles = true
	rep, err := sonarrimport.Run(ctx, opts)
	if err != nil {
		t.Fatalf("second migration: %v", err)
	}
	if len(rep.MissingFiles) != 1 || rep.MissingFiles[0].Path != file {
		t.Fatalf("second migration lists %+v, want %s", rep.MissingFiles, file)
	}
	files, err := st.ReadQueries().ListEpisodeFiles(ctx)
	if err != nil || len(files) != 1 {
		t.Fatalf("episode_files = %+v (err=%v), want the first run's row", files, err)
	}
	linked, err := st.ReadQueries().ListEpisodesByEpisodeFile(ctx, sql.NullInt64{Int64: files[0].ID, Valid: true})
	if err != nil || len(linked) != 1 {
		t.Fatalf("episodes linked to file %d = %d (err=%v), want 1", files[0].ID, len(linked), err)
	}
}

// episodeLinks returns each episode's file link in the store, by season and
// episode number.
func episodeLinks(t *testing.T, st interface{ ReaderDB() *sql.DB }) map[string]sql.NullInt64 {
	t.Helper()
	rows, err := st.ReaderDB().Query(`SELECT season_number, episode_number, episode_file_id FROM episodes`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]sql.NullInt64{}
	for rows.Next() {
		var season, episode int64
		var link sql.NullInt64
		if err := rows.Scan(&season, &episode, &link); err != nil {
			t.Fatal(err)
		}
		out[fmt.Sprintf("S%02dE%02d", season, episode)] = link
	}
	return out
}

// When the source's file is skipped, an episode telecine already has keeps
// the file it is linked to, even one at another path, and an episode the
// migration creates gets no link, even when a telecine row has the skipped
// file's relative path.
func TestMigrationSkippedEpisodeFileLeavesEpisodeLinksAlone(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*sonarrimport.Options, string, interface {
		ReaderDB() *sql.DB
		WriterDB() *sql.DB
	}) {
		t.Helper()
		tvRoot := filepath.Join(t.TempDir(), "tv")
		dbPath, configXMLPath, _ := buildSyntheticSonarrV4FixtureAt(t, tvRoot)
		file := filepath.Join(tvRoot, "Frieren", "Season 01", "Frieren - S01E01.mkv")
		writeMediaFile(t, file)
		st, targetDB := openTempStore(t)
		opts := &sonarrimport.Options{FromDB: dbPath, ConfigXML: configXMLPath, TargetDB: targetDB, TargetStore: st}
		if _, err := sonarrimport.Run(ctx, *opts); err != nil {
			t.Fatalf("first migration: %v", err)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		opts.SkipMissingFiles = true
		return opts, tvRoot, st
	}

	t.Run("existing episode keeps its link to a file at another path", func(t *testing.T) {
		opts, tvRoot, st := setup(t)
		renamed := filepath.Join(tvRoot, "Frieren", "Season 01", "Frieren - S01E01 - Renamed.mkv")
		writeMediaFile(t, renamed)
		if _, err := st.WriterDB().Exec(`UPDATE episode_files SET relative_path = ?, path = ?`, "Season 01/Frieren - S01E01 - Renamed.mkv", renamed); err != nil {
			t.Fatal(err)
		}
		before := episodeLinks(t, st)
		if !before["S01E01"].Valid {
			t.Fatalf("first migration did not link S01E01: %v", before)
		}
		if _, err := sonarrimport.Run(ctx, *opts); err != nil {
			t.Fatalf("second migration: %v", err)
		}
		if after := episodeLinks(t, st); after["S01E01"] != before["S01E01"] {
			t.Fatalf("S01E01 link = %v, want it kept at %v", after["S01E01"], before["S01E01"])
		}
	})

	t.Run("new episode is not linked to a row with the skipped file's path", func(t *testing.T) {
		opts, _, st := setup(t)
		if _, err := st.WriterDB().Exec(`DELETE FROM episodes WHERE season_number = 1 AND episode_number = 1`); err != nil {
			t.Fatal(err)
		}
		if _, err := sonarrimport.Run(ctx, *opts); err != nil {
			t.Fatalf("second migration: %v", err)
		}
		links := episodeLinks(t, st)
		if link, ok := links["S01E01"]; !ok || link.Valid {
			t.Fatalf("recreated S01E01 link = %v (present %t), want none", link, ok)
		}
	})
}
