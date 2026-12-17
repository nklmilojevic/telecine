package scheduler_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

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

// Between the live refresh that first sees an item already failed and the
// full poll that fails its job, the queue shows it in error, not on its
// way, so it holds back no replacement.
func TestADownloadFirstSeenFailedByTheLiveRefreshShowsFailed(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			grabbed := m.title("720p.HDTV.x264", 1)
			if err := m.grab(w, grabbed); err != nil {
				t.Fatal(err)
			}
			failed := m.title("1080p.WEB-DL.x264", 1)
			w.list(w.item(grabbed, download.ItemStatusDownloading, w.at(0)), w.item(failed, download.ItemStatusFailed, w.at(time.Minute)))
			w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
			statuses := map[string]domain.TrackedDownloadStatus{}
			if m.name == "movie" {
				for _, td := range w.svc.TrackedDownloads() {
					statuses[td.Title] = td.Status
				}
			} else {
				for _, td := range w.svc.ListTVQueue() {
					statuses[td.Title] = td.Status
				}
			}
			if statuses[failed] != domain.TrackedDownloadStatusError || statuses[grabbed] != domain.TrackedDownloadStatusOk {
				t.Fatalf("queue statuses = %v, want %s in error and %s ok", statuses, failed, grabbed)
			}
			if got := w.rows(`SELECT id FROM history WHERE event_type = 'failed'`); len(got) != 0 {
				t.Fatalf("the live refresh recorded failed history %v; the full poll records it", got)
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

// Between the live refresh that first sees a grabbed item failed and the
// full poll that blocklists it, a search that finds the same release again
// does not count the client's existing, failed item as its grab: it grabs
// the next release instead.
func TestASearchDoesNotGrabAgainAReleaseTheClientHasFailed(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			failed, alternative := m.title("1080p.BluRay.x264", 1), m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, failed); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(failed, download.ItemStatusFailed, w.at(0)))
			w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
			w.indexer.offer(goldenFeedItem(w, failed), goldenFeedItem(w, alternative))
			var grabbed int
			var err error
			if m.name == "movie" {
				grabbed, err = w.svc.SearchMovies(w.ctx, []int64{w.movie.ID}, true)
			} else {
				eps := w.rows(`SELECT id FROM episodes WHERE season_number = 1 AND episode_number = 1`)
				id, ok := int64(0), len(eps) == 1
				if ok {
					id, ok = eps[0]["id"].(int64)
				}
				if !ok {
					t.Fatalf("episodes %v, want S01E01", eps)
				}
				grabbed, err = w.svc.SearchEpisodes(w.ctx, []int64{id}, true)
			}
			if err != nil {
				t.Fatal(err)
			}
			got := w.rows(`SELECT release_title FROM download_jobs ORDER BY id`)
			if grabbed != 1 || len(got) != 2 || fmt.Sprint(got[1]["release_title"]) != alternative {
				t.Fatalf("grabbed %d, jobs %v; want the alternative grabbed", grabbed, got)
			}
		})
	}
}

// A failure the last live refresh saw is checked against the client again
// before a grab is refused on it: a grab of the release the user has since
// resumed in the client is that download's grab, not a refusal.
func TestAGrabOfADownloadResumedSinceItsFailureWasSeenIsNotRefused(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.BluRay.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(title, download.ItemStatusFailed, w.at(0)))
			w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
			w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
			if err := m.grab(w, title); err != nil {
				t.Fatalf("grab of the resumed download: %v", err)
			}
			if jobs := w.rows(`SELECT state FROM download_jobs`); len(jobs) != 1 || fmt.Sprint(jobs[0]["state"]) == string(domain.DownloadJobFailed) {
				t.Fatalf("jobs %v; want the one download's job, not failed", jobs)
			}
		})
	}
}

// A failure the client still lists when the grab is checked again refuses
// the grab, as the last live refresh said.
func TestAGrabOfADownloadStillFailedIsRefused(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.BluRay.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(title, download.ItemStatusFailed, w.at(0)))
			w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
			if err := m.grab(w, title); err == nil || !strings.Contains(err.Error(), "already failed") {
				t.Fatalf("grab of the failed download = %v, want it refused as failed", err)
			}
		})
	}
}

// SABnzbd's IDs are case-sensitive, and a job keeps the spelling the client
// named the grab by: the check of a failure the last listing saw finds a
// mixed-case SABnzbd item the user has since resumed, and records the grab.
func TestAGrabOfAResumedSABnzbdDownloadWithAMixedCaseIDIsNotRefused(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			w.exec(`UPDATE download_clients SET kind = ? WHERE id = ?`, string(domain.DownloadClientKindSABnzbd), w.clientID)
			const id = "SABnzbd_nzo_AbCdEf"
			w.client.addedID = id
			title := m.title("1080p.BluRay.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			listed := func(status download.ItemStatus) download.DownloadItem {
				it := w.item(title, status, w.at(0))
				it.DownloadID, it.Protocol = id, domain.ProtocolUsenet
				return it
			}
			w.list(listed(download.ItemStatusFailed))
			w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
			w.list(listed(download.ItemStatusDownloading))
			if err := m.grab(w, title); err != nil {
				t.Fatalf("grab of the resumed download: %v", err)
			}
			if jobs := w.rows(`SELECT state FROM download_jobs`); len(jobs) != 1 || fmt.Sprint(jobs[0]["state"]) == string(domain.DownloadJobFailed) {
				t.Fatalf("jobs %v; want the one download's job, not failed", jobs)
			}
		})
	}
}
