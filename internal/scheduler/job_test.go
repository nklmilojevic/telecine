package scheduler_test

import (
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
)

// A failed download is blocklisted under the protocol its job records,
// whatever the client reports with the failure.
func TestAFailedDownloadIsBlocklistedUnderItsJobsProtocol(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			it := w.item(title, download.ItemStatusFailed, w.at(time.Minute))
			it.Protocol = ""
			w.list(it)
			if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Failed != 1 {
				t.Fatalf("poll = %+v, %v; want one failure", res, err)
			}
			table := "blocklist"
			if m.name == "tv" {
				table = "series_blocklist"
			}
			rows := w.rows(`SELECT protocol FROM ` + table)
			if len(rows) != 1 || rows[0]["protocol"] != "torrent" {
				t.Fatalf("%s protocols = %v, want the grab's torrent", table, rows)
			}
		})
	}
}
