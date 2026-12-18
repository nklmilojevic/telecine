package scheduler_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
)

// importOver imports have over the movie's file, then polls a completed
// download of next that Telecine did not grab, running during when that
// poll lists the client, and returns next's job state and messages.
func importOver(t *testing.T, w *goldenWorld, have, next string, during func()) (string, string) {
	t.Helper()
	w.video(have)
	w.list(w.item(have, download.ItemStatusCompleted, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.video(next)
	w.list(w.item(next, download.ItemStatusCompleted, w.at(time.Minute)))
	w.client.listed = during
	defer func() { w.client.listed = nil }()
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	return jobOf(t, w, next)
}

func jobOf(t *testing.T, w *goldenWorld, title string) (string, string) {
	t.Helper()
	rows := w.rows(`SELECT state, status_messages FROM download_jobs WHERE download_id = '` + goldenHash(title) + `'`)
	if len(rows) != 1 {
		t.Fatalf("jobs of %s = %v", title, rows)
	}
	return fmt.Sprint(rows[0]["state"]), fmt.Sprint(rows[0]["status_messages"])
}

// A download whose quality cannot be told does not replace a movie's file:
// it is not shown to be an upgrade.
func TestAnUnknownQualityDoesNotReplaceAMovieFile(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	have, next := goldenMovie.title("1080p.WEB-DL.x264", 1), "Dune.2021-GRP"
	w.video(have)
	w.list(w.item(have, download.ItemStatusCompleted, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	catalogued := `SELECT f.id, f.relative_path, f.size, f.quality_json, m.path FROM movie_files f JOIN movies m ON m.id = f.movie_id`
	before := w.rows(catalogued)
	if len(before) != 1 {
		t.Fatalf("movie files after the first import = %v", before)
	}
	installed := filepath.Join(fmt.Sprint(before[0]["path"]), fmt.Sprint(before[0]["relative_path"]))
	content, err := os.ReadFile(installed)
	if err != nil {
		t.Fatal(err)
	}
	// Neither the title nor the folder and video it holds name a quality,
	// even by the video's extension.
	item := w.item(next, download.ItemStatusCompleted, w.at(time.Minute))
	item.OutputPath = filepath.Join(w.dl, "incoming")
	seedFakeVideoFile(t, filepath.Join(item.OutputPath, "video.mkv"), "video of "+next, w.time().Add(-time.Minute))
	w.list(item)
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	state, msgs := jobOf(t, w, next)
	if state != "import_blocked" || !strings.Contains(msgs, "Unknown quality") || strings.Contains(msgs, "existing quality is higher") {
		t.Fatalf("job = %s %s, want blocked for its unknown quality", state, msgs)
	}
	if after := w.rows(catalogued); !reflect.DeepEqual(after, before) {
		t.Fatalf("movie files after the blocked import = %v, want %v", after, before)
	}
	if got, err := os.ReadFile(installed); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("the movie's file after the blocked import = %q, %v; want %q", got, err, content)
	}
}

// A download whose client title names no quality is judged by the quality
// of the video it holds, as the importer catalogs it.
func TestAMovieUpgradeIsJudgedByTheSelectedVideo(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	have, next := goldenMovie.title("1080p.WEB-DL.x264", 1), "Dune.2021-GRP"
	w.video(have)
	w.list(w.item(have, download.ItemStatusCompleted, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	seedFakeVideoFile(t, filepath.Join(w.dl, next, goldenMovie.title("1080p.BluRay.x264", 1)+".mkv"), "video of "+next, w.time().Add(-time.Minute))
	w.list(w.item(next, download.ItemStatusCompleted, w.at(time.Minute)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if state, msgs := jobOf(t, w, next); state != "imported" {
		t.Fatalf("job = %s %s, want imported as a BluRay upgrade", state, msgs)
	}
}

// A download already in the library is recognised as imported even when
// its quality is unknown: it replaces nothing, so there is no upgrade to
// judge.
func TestAnAlreadyImportedDownloadOfUnknownQualityIsNotJudged(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := "Dune.2021-GRP"
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if state, msgs := jobOf(t, w, title); state != "imported" {
		t.Fatalf("first import = %s %s", state, msgs)
	}
	// The import outlives its job, as one made before jobs existed does.
	w.exec(`DELETE FROM download_jobs`)
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if state, msgs := jobOf(t, w, title); state != "imported" {
		t.Fatalf("job = %s %s, want imported as already in the library", state, msgs)
	}
}

// When the quality profiles cannot be read, a download that would replace
// a movie's file is blocked with the error, and the next poll imports it.
func TestAProfileLoadErrorBlocksAMovieUpgradeUntilTheNextPoll(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	have, next := goldenMovie.title("1080p.WEB-DL.x264", 1), goldenMovie.title("1080p.BluRay.x264", 1)
	// The poll has read the profiles by the time it lists the client; they
	// break before the import reads them again.
	state, msgs := importOver(t, w, have, next, func() { w.exec(`UPDATE quality_profiles SET format_items_json = '{'`) })
	if state != "import_blocked" || !strings.Contains(msgs, "Import blocked") || !strings.Contains(msgs, "quality profile") {
		t.Fatalf("job = %s %s, want blocked with the profile error", state, msgs)
	}
	w.exec(`UPDATE quality_profiles SET format_items_json = '[]'`)
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if state, msgs := jobOf(t, w, next); state != "imported" {
		t.Fatalf("job after the next poll = %s %s, want imported", state, msgs)
	}
}

// A movie whose quality profile is missing is not judged: the download
// replaces its file, as on TV.
func TestAMovieWithoutItsProfileTakesADownloadOverItsFile(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	have, next := goldenMovie.title("1080p.BluRay.x264", 1), goldenMovie.title("720p.WEB-DL.x264", 1)
	w.video(have)
	w.list(w.item(have, download.ItemStatusCompleted, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.exec(`PRAGMA foreign_keys = OFF`)
	w.exec(`UPDATE movies SET quality_profile_id = quality_profile_id + 1000`)
	w.video(next)
	w.list(w.item(next, download.ItemStatusCompleted, w.at(time.Minute)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if state, msgs := jobOf(t, w, next); state != "imported" {
		t.Fatalf("job = %s %s, want imported", state, msgs)
	}
}

// A download already in the library at the quality of the movie's file is
// recognised as imported, not judged a non-upgrade of itself.
func TestAnAlreadyImportedDownloadOfEqualQualityIsNotJudged(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	// The import outlives its job, as a manual import does.
	w.exec(`DELETE FROM download_jobs`)
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if state, msgs := jobOf(t, w, title); state != "imported" {
		t.Fatalf("job = %s %s, want imported as already in the library", state, msgs)
	}
}
