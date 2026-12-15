package scheduler_test

import (
	"fmt"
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
	state, msgs := importOver(t, w, goldenMovie.title("1080p.WEB-DL.x264", 1), "Dune.2021-GRP", nil)
	if state != "import_blocked" || !strings.Contains(msgs, "Not an upgrade") {
		t.Fatalf("job = %s %s, want blocked as not an upgrade", state, msgs)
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
