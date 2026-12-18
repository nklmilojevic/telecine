package scheduler_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
)

// A release grabbed again under the ID of a job still downloading, after
// the client dropped that job's item and added a new one under the same
// ID, gets its own job: the next listing binds the new item to the grab,
// not to an external job, and the old job is not taken for the grab.
func TestAGrabReaddedUnderTheIDOfALiveJobGetsItsOwnJob(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.BluRay.x264", 1)
			w.client.addedID = goldenHash(title)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
			w.mustPoll()
			// The item is removed from the client and the release added
			// again: the client lists a new item under the same ID.
			readded := w.item(title, download.ItemStatusDownloading, w.at(time.Hour))
			w.list(readded)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.mustPoll()
			gen := download.Generation(w.client.Config().Kind, readded)
			rows := w.rows(fmt.Sprintf(`SELECT origin FROM download_jobs WHERE generation = %q`, gen))
			if len(rows) != 1 || fmt.Sprint(rows[0]["origin"]) != "grab" {
				t.Fatalf("jobs of the re-added item %v, want the grab's own job; all jobs %v", rows,
					w.rows(`SELECT id, origin, state, generation FROM download_jobs`))
			}
		})
	}
}

// A re-added item the client does not list yet when the grab is recorded
// (its listing shows neither the old item nor the new one) is the grab's
// too: the grab gets its own job, which the next listing binds to the new
// item, rather than standing on the old job it cannot confirm.
func TestAGrabReaddedBeforeTheClientListsItGetsItsOwnJob(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.BluRay.x264", 1)
			w.client.addedID = goldenHash(title)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
			w.mustPoll()
			// The old item is gone and the new one not listed yet.
			w.list()
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			readded := w.item(title, download.ItemStatusDownloading, w.at(time.Hour))
			w.list(readded)
			w.mustPoll()
			gen := download.Generation(w.client.Config().Kind, readded)
			rows := w.rows(fmt.Sprintf(`SELECT origin FROM download_jobs WHERE generation = %q`, gen))
			if len(rows) != 1 || fmt.Sprint(rows[0]["origin"]) != "grab" {
				t.Fatalf("jobs of the re-added item %v, want the grab's own job; all jobs %v", rows,
					w.rows(`SELECT id, origin, state, generation FROM download_jobs`))
			}
		})
	}
}

// A grab the client names like a job bound to its item, whose listing
// then fails, records nothing: neither a second job nor a grab in history,
// since which item the client has under the ID is not known.
func TestAGrabWhoseListingFailsRecordsNothing(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			c := &markerClient{goldenClient: w.client}
			w.wrap = func(*goldenClient) download.Client { return c }
			title := m.title("1080p.BluRay.x264", 1)
			w.client.addedID = goldenHash(title)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
			w.mustPoll()
			count := func(query string) int {
				rows := w.rows(query)
				return len(rows)
			}
			jobsBefore := count(`SELECT id FROM download_jobs`)
			historyBefore := count(`SELECT id FROM history WHERE event_type = 'grabbed'`)
			c.failListing = c.listings + 1
			if err := m.grab(w, title); err == nil || !strings.Contains(err.Error(), "client unreachable") || c.listings != c.failListing {
				t.Fatalf("grab = %v after %d listings, want the failed listing %d reported", err, c.listings, c.failListing)
			}
			if n := count(`SELECT id FROM download_jobs`); n != jobsBefore {
				t.Fatalf("jobs %d, want %d", n, jobsBefore)
			}
			if n := count(`SELECT id FROM history WHERE event_type = 'grabbed'`); n != historyBefore {
				t.Fatalf("grabs in history %d, want %d", n, historyBefore)
			}
		})
	}
}
