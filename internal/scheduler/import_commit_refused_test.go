package scheduler_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/download"
)

// When the database refuses a job's move to imported, the import's whole
// commit is refused with it: nothing is catalogued, the download keeps its
// files and stays in its client, and the next poll imports and removes it.
func TestARefusedImportCommitCataloguesNothingAndKeepsTheDownload(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			w.removals(true, false)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			source := filepath.Join(w.dl, title, title+".mkv")
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			w.exec(`CREATE TRIGGER refuse_imported BEFORE UPDATE OF state ON download_jobs
				WHEN NEW.state = 'imported' BEGIN SELECT RAISE(ABORT, 'imported-state-refused-by-test'); END`)
			catalogued := `SELECT (SELECT COUNT(*) FROM movie_files) + (SELECT COUNT(*) FROM episode_files) AS n`
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Logf("poll with the commit refused: %v", err)
			}
			if n := w.rows(catalogued)[0]["n"]; n != int64(0) {
				t.Fatalf("catalogued %v files while the import's commit was refused", n)
			}
			if removed := w.client.snapshotRemovals(); len(removed) != 0 {
				t.Fatalf("removed %v from the client while its import was refused", removed)
			}
			if _, err := os.Lstat(source); err != nil {
				t.Fatalf("the download's video after the refused commit: %v", err)
			}
			library := filepath.Join(w.base, map[string]string{"movie": "movies", "tv": "tv"}[m.name])
			if placed := videosUnder(t, library); len(placed) != 0 {
				t.Fatalf("library holds %v after the refused commit, want the placement rolled back", placed)
			}
			if state, msgs := jobOf(t, w, title); state != "import_blocked" || !strings.Contains(msgs, "imported-state-refused-by-test") {
				t.Fatalf("job = %s %s after its commit was refused, want it blocked by the refusal", state, msgs)
			}

			w.exec(`DROP TRIGGER refuse_imported`)
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			if n := w.rows(catalogued)[0]["n"]; n == int64(0) {
				t.Fatal("nothing catalogued once the commit was allowed")
			}
			if placed := videosUnder(t, library); len(placed) != 1 {
				t.Fatalf("library holds %v once the commit was allowed, want the imported video", placed)
			}
			if removed := w.client.snapshotRemovals(); len(removed) != 1 || removed[0].ID != goldenHash(title) {
				t.Fatalf("removed = %v, want the imported download", removed)
			}
		})
	}
}

// videosUnder lists the video files below dir.
func videosUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.EqualFold(filepath.Ext(path), ".mkv") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return out
}
