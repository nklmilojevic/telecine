package scheduler_test

import (
	"fmt"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
)

// An item nothing grabbed that the client first lists as already failed is
// failed like any other: the failure is recorded in history and
// blocklisted once, and later polls of the same failed item add nothing.
func TestADownloadFirstSeenFailedIsRecordedOnce(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			w.list(w.item(title, download.ItemStatusFailed, w.at(0)))
			for poll := 1; poll <= 2; poll++ {
				res, err := w.svc.RefreshMonitoredDownloads(w.ctx)
				if err != nil {
					t.Fatal(err)
				}
				if want := map[int]int{1: 1, 2: 0}[poll]; res.Failed != want {
					t.Fatalf("poll %d failed %d, want %d", poll, res.Failed, want)
				}
				failed := w.rows(`SELECT id FROM history WHERE event_type = 'failed'`)
				blocked := w.rows(`SELECT id FROM blocklist UNION ALL SELECT id FROM series_blocklist`)
				jobs := w.rows(`SELECT state FROM download_jobs`)
				if len(failed) != 1 || len(blocked) != 1 || len(jobs) != 1 || fmt.Sprint(jobs[0]["state"]) != "failed" {
					t.Fatalf("poll %d: failed history %v, blocklist %v, jobs %v; want one each, failed", poll, failed, blocked, jobs)
				}
			}
		})
	}
}

// A failure's history and blocklist commit with the job's failed state:
// when that state cannot be written, neither is recorded, so the next
// poll does not record the failure a second time.
func TestAFailureIsRecordedWithTheJobsFailedState(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.exec(`CREATE TRIGGER refuse_failed BEFORE UPDATE OF state ON download_jobs
				WHEN NEW.state = 'failed' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
			w.list(w.item(title, download.ItemStatusFailed, w.at(0)))
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err == nil {
				t.Fatal("poll succeeded, want the refused transition's error")
			}
			if got := w.rows(`SELECT event_type FROM history WHERE event_type = 'failed'`); len(got) != 0 {
				t.Fatalf("failed history %v written without the failed state", got)
			}
			if got := w.rows(`SELECT id FROM blocklist UNION ALL SELECT id FROM series_blocklist`); len(got) != 0 {
				t.Fatalf("blocklist %v written without the failed state", got)
			}
		})
	}
}

// The blocklist records the protocol the release was grabbed under, even
// when the client reports another one for the failed item.
func TestAFailureIsBlocklistedUnderTheGrabsProtocol(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			it := w.item(title, download.ItemStatusFailed, w.at(0))
			it.Protocol = domain.ProtocolUsenet
			w.list(it)
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			got := w.rows(`SELECT protocol FROM blocklist UNION ALL SELECT protocol FROM series_blocklist`)
			if len(got) != 1 || fmt.Sprint(got[0]["protocol"]) != string(domain.ProtocolTorrent) {
				t.Fatalf("blocklist protocols %v, want the grab's torrent", got)
			}
		})
	}
}
