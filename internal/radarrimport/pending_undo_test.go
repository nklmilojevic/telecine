package radarrimport_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A file an unfinished group has published is undone if that group's
// catalog commit fails: a move renames the folder back, a placement or
// rename removes or renames the file. A migration does not catalogue such a
// file, whose row would then point at nothing; a file outside the group's
// destinations is migrated.
func TestMigrationRefusesAMovieFileAnUnfinishedGroupCanUndo(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, kind string
		dst        func(root, folder, video string) string
		refused    bool
	}{
		{"move of its folder", "move_dir", func(_, folder, _ string) string { return folder }, true},
		{"move of a parent folder", "move_dir", func(root, _, _ string) string { return root }, true},
		{"move of a sibling folder", "move_dir", func(_, folder, _ string) string { return folder + " 2" }, false},
		{"placement", "place", func(_, _, video string) string { return video }, true},
		{"rename", "rename", func(_, _, video string) string { return video }, true},
		{"placement of another file", "place", func(_, _, video string) string { return video + ".nfo" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			moviesRoot := filepath.Join(t.TempDir(), "movies")
			folder := filepath.Join(moviesRoot, "The Matrix (1999)")
			video := filepath.Join(folder, "The Matrix (1999) Bluray-1080p.mkv")
			dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
			writeMediaFile(t, video)
			st := openTempStore(t)
			if _, err := st.WriteQueries().InsertFileOp(ctx, sqlc.InsertFileOpParams{
				GroupID: "unfinished", Seq: 1, MediaType: "movie", MediaID: 99, Kind: tc.kind,
				Src: filepath.Join(t.TempDir(), "elsewhere"), Dst: tc.dst(moviesRoot, folder, video), Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-17T00:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}

			_, err := radarrimport.Import(ctx, st, radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath})
			files, lerr := st.ReadQueries().ListMovieFiles(ctx)
			if lerr != nil {
				t.Fatal(lerr)
			}
			if !tc.refused {
				if err != nil || len(files) != 1 {
					t.Fatalf("migration = %v, movie_files = %+v; want the file migrated", err, files)
				}
				return
			}
			if !errors.Is(err, radarrimport.ErrRemovalPending) {
				t.Fatalf("migration = %v, want ErrRemovalPending", err)
			}
			if len(files) != 0 {
				t.Fatalf("movie_files = %+v, want none", files)
			}
		})
	}
}
