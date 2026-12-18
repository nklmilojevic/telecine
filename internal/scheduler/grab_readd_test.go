package scheduler_test

import (
	"fmt"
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
