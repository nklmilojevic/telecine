package scheduler_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
)

// An item whose job cannot be looked up is not taken for an item nothing
// tracks: the client's jobs are uncertain until a lookup succeeds, so a
// job whose item is still listed is not ended as gone.
func TestAJobLookupErrorLeavesTheClientsJobsAlone(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, title); err != nil {
		t.Fatal(err)
	}
	it := w.item(title, download.ItemStatusDownloading, w.at(0))
	w.list(it)
	// A row the lookup of the listed generation reads and cannot scan,
	// and series the refresh cannot load.
	w.exec(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, added_at, created_at, updated_at)
		VALUES (?, upper(?), ?, 'external', 'series', 'unreadable', 'ignored', 't', 't', 't')`,
		w.clientID, goldenHash(title), download.Generation("qbittorrent", it))
	w.exec(`UPDATE series SET genres_json = '{'`)

	for range 3 {
		w.now = w.now.Add(time.Minute)
		w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
	}
	rows := w.rows(`SELECT state FROM download_jobs WHERE state <> 'ignored'`)
	if len(rows) != 1 || fmt.Sprint(rows[0]["state"]) != "grabbed" {
		t.Fatalf("jobs = %v, want the grab's job still grabbed", rows)
	}
}
