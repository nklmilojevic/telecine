package scheduler_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
)

// Blocklisting from the queue writes one blocklist row for the grabbed
// release, says it was manual, and records no failure in history.
func TestManualBlocklistFromTheQueueWritesOneRow(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(title, download.ItemStatusDownloading, w.at(time.Minute)))
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			if err := m.remove(w, goldenHash(title), false, true, true); err != nil {
				t.Fatal(err)
			}

			table := "blocklist"
			if m.name == "tv" {
				table = "series_blocklist"
			}
			rows := w.rows(`SELECT source_title, protocol, torrent_infohash, message FROM ` + table)
			want := map[string]any{"source_title": title, "protocol": "torrent", "torrent_infohash": goldenHash(title), "message": "Manually blocklisted from queue"}
			if len(rows) != 1 || !sameRow(rows[0], want) {
				t.Errorf("%s = %v, want one row %v", table, rows, want)
			}
			if failed := w.rows(`SELECT id FROM history WHERE event_type = 'failed'`); len(failed) != 0 {
				t.Errorf("failed history rows = %v, want none for a manual blocklisting", failed)
			}
		})
	}
}

func sameRow(got, want map[string]any) bool {
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	return string(a) == string(b)
}
