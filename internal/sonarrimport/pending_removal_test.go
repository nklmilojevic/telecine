package sonarrimport_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/sonarrimport"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// An episode file a committed delete has not finished removing, or one an
// unfinished group published and can still undo, is not catalogued by a
// migration, even in its dry run: the journal would take the file from
// under the new row. A file outside such an op is migrated.
func TestMigrationRefusesAnEpisodeFileAPendingOpStillChanges(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, kind string
		committed  bool
		src, dst   func(root, folder, video string) string
		refused    bool
	}{
		{"committed delete", "remove", true, func(_, _, video string) string { return video }, func(string, string, string) string { return "" }, true},
		{"committed delete of another file", "remove", true, func(_, _, video string) string { return video + ".nfo" }, func(string, string, string) string { return "" }, false},
		{"move of its series folder", "move_dir", false, elsewhere, func(_, folder, _ string) string { return folder }, true},
		{"move of the library folder", "move_dir", false, elsewhere, func(root, _, _ string) string { return root }, true},
		{"placement", "place", false, elsewhere, func(_, _, video string) string { return video }, true},
		{"placement of another file", "place", false, elsewhere, func(_, _, video string) string { return video + ".nfo" }, false},
	} {
		for _, dryRun := range []bool{false, true} {
			name := tc.name
			if dryRun {
				name += " dry run"
			}
			t.Run(name, func(t *testing.T) {
				tvRoot := filepath.Join(t.TempDir(), "tv")
				folder := filepath.Join(tvRoot, "Frieren")
				video := filepath.Join(folder, "Season 01", "Frieren - S01E01.mkv")
				dbPath, configXMLPath, _ := buildSyntheticSonarrV4FixtureAt(t, tvRoot)
				writeMediaFile(t, video)
				st, targetDB := openTempStore(t)
				q := st.WriteQueries()
				if _, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
					GroupID: "pending", Seq: 1, MediaType: "series", MediaID: 99, Kind: tc.kind,
					Src: tc.src(tvRoot, folder, video), Dst: tc.dst(tvRoot, folder, video), Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-17T00:00:00Z",
				}); err != nil {
					t.Fatal(err)
				}
				if tc.committed {
					if _, err := q.CommitFileOpGroup(ctx, "pending"); err != nil {
						t.Fatal(err)
					}
				}

				_, err := sonarrimport.Run(ctx, sonarrimport.Options{FromDB: dbPath, ConfigXML: configXMLPath, TargetDB: targetDB, TargetStore: st, DryRun: dryRun})
				files, lerr := st.ReadQueries().ListEpisodeFiles(ctx)
				if lerr != nil {
					t.Fatal(lerr)
				}
				if !tc.refused {
					if err != nil || len(files) != map[bool]int{false: 1, true: 0}[dryRun] {
						t.Fatalf("migration = %v, episode_files = %+v; want the file migrated", err, files)
					}
					return
				}
				if !errors.Is(err, sonarrimport.ErrRemovalPending) {
					t.Fatalf("migration = %v, want ErrRemovalPending", err)
				}
				if len(files) != 0 {
					t.Fatalf("episode_files = %+v, want none", files)
				}
			})
		}
	}
}

func elsewhere(string, string, string) string { return "/elsewhere/file.mkv" }

// An episode file a migration catalogued already is reused unchanged on a
// later run, and the run links its episodes to it again: that row is
// refused as a new one is while a pending op still removes the file.
func TestMigrationRefusesAnUnchangedEpisodeFileAPendingOpStillRemoves(t *testing.T) {
	ctx := context.Background()
	for _, dryRun := range []bool{false, true} {
		t.Run(map[bool]string{false: "run", true: "dry run"}[dryRun], func(t *testing.T) {
			tvRoot := filepath.Join(t.TempDir(), "tv")
			video := filepath.Join(tvRoot, "Frieren", "Season 01", "Frieren - S01E01.mkv")
			dbPath, configXMLPath, _ := buildSyntheticSonarrV4FixtureAt(t, tvRoot)
			writeMediaFile(t, video)
			st, targetDB := openTempStore(t)
			opts := sonarrimport.Options{FromDB: dbPath, ConfigXML: configXMLPath, TargetDB: targetDB, TargetStore: st}
			if _, err := sonarrimport.Run(ctx, opts); err != nil {
				t.Fatal(err)
			}
			q := st.WriteQueries()
			if _, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
				GroupID: "pending", Seq: 1, MediaType: "series", MediaID: 99, Kind: "remove",
				Src: video, Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-17T00:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.CommitFileOpGroup(ctx, "pending"); err != nil {
				t.Fatal(err)
			}

			opts.DryRun = dryRun
			if _, err := sonarrimport.Run(ctx, opts); !errors.Is(err, sonarrimport.ErrRemovalPending) {
				t.Fatalf("second migration = %v, want ErrRemovalPending", err)
			}
		})
	}
}
