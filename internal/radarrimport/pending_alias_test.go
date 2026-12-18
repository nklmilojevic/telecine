package radarrimport_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// caseInsensitive skips the test unless dir is on a volume that matches
// names case-insensitively.
func caseInsensitive(t *testing.T, dir string) {
	t.Helper()
	probe := filepath.Join(dir, "Case-Probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(probe) }()
	if _, err := os.Lstat(strings.ToLower(probe)); err != nil {
		t.Skip("the volume matches names case-sensitively")
	}
}

// On a case-insensitive volume, the journal and a backup may spell one
// entry differently. A pending op is matched by the entry on disk, not
// only by its spelling: a delete recorded under another case still refuses
// the file, as does an unfinished move of its folder spelled another way.
// A distinct hard link of the file is another entry, which a delete of it
// leaves alone.
func TestMigrationMatchesPendingOpsThroughCaseAliases(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		op      func(folder, video string) (kind, src, dst string, committed bool)
		refused bool
	}{
		{"delete spelled in another case", func(_, video string) (string, string, string, bool) {
			return "remove", filepath.Join(filepath.Dir(video), strings.ToLower(filepath.Base(video))), "", true
		}, true},
		{"move of its folder spelled in another case", func(folder, _ string) (string, string, string, bool) {
			return "move_dir", "/elsewhere", filepath.Join(filepath.Dir(folder), strings.ToUpper(filepath.Base(folder))), false
		}, true},
		{"delete of a distinct hard link", func(_, video string) (string, string, string, bool) {
			link := filepath.Join(filepath.Dir(video), "link.mkv")
			if err := os.Link(video, link); err != nil {
				t.Fatal(err)
			}
			return "remove", link, "", true
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			caseInsensitive(t, dir)
			moviesRoot := filepath.Join(dir, "movies")
			folder := filepath.Join(moviesRoot, "The Matrix (1999)")
			video := filepath.Join(folder, "The Matrix (1999) Bluray-1080p.mkv")
			dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
			writeMediaFile(t, video)
			st := openTempStore(t)
			kind, src, dst, committed := tc.op(folder, video)
			q := st.WriteQueries()
			if _, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
				GroupID: "pending", Seq: 1, MediaType: "movie", MediaID: 99, Kind: kind,
				Src: src, Dst: dst, Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-17T00:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}
			if committed {
				if _, err := q.CommitFileOpGroup(ctx, "pending"); err != nil {
					t.Fatal(err)
				}
			}

			_, err = radarrimport.Import(ctx, st, radarrimport.Options{DBPath: dbPath, ConfigXMLPath: configXMLPath})
			if !tc.refused {
				if err != nil {
					t.Fatalf("migration = %v; want the file migrated", err)
				}
				return
			}
			if !errors.Is(err, radarrimport.ErrRemovalPending) {
				t.Fatalf("migration = %v, want ErrRemovalPending", err)
			}
		})
	}
}
