package scheduler_test

import (
	"context"
	"errors"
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

// acceptingClient names its next adds by ids, in turn, and fails every
// listing once failing is set.
type acceptingClient struct {
	*goldenClient
	ids     []string
	failing bool
}

func (c *acceptingClient) Add(ctx context.Context, req download.AddRequest) (string, error) {
	id, err := c.goldenClient.Add(ctx, req)
	if err == nil && len(c.ids) > 0 {
		id, c.ids = c.ids[0], c.ids[1:]
	}
	return id, err
}

func (c *acceptingClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	if c.failing {
		return nil, errors.New("client unreachable")
	}
	return c.goldenClient.GetItems(ctx)
}

// A search whose first release the client accepts, under the ID of a job
// bound to an item, while the listing that tells which item it is fails,
// tries no other release for the same target, nor searches it again for a
// batch naming it twice: the client has the first, and a second would be a
// second download of it. A movie search reports the grab not recorded.
func TestASearchTriesNoOtherReleaseAfterTheClientAcceptedOne(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    goldenMedia
		rss  bool
	}{{"movie", goldenMovie, false}, {"tv", goldenTV, false}, {"movie rss", goldenMovie, true}} {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.m
			w := newGoldenWorld(t, m)
			c := &acceptingClient{goldenClient: w.client}
			w.wrap = func(*goldenClient) download.Client { return c }
			other := "Unrelated.Home.Video.2020.1080p"
			w.list(w.item(other, download.ItemStatusDownloading, w.at(0)))
			w.mustPoll()
			if bound := w.rows(`SELECT generation FROM download_jobs WHERE generation <> ''`); len(bound) != 1 {
				t.Fatalf("jobs %v, want the other item's bound job", w.rows(`SELECT * FROM download_jobs`))
			}
			// Later than the poll, so its job is not one the grab adopts.
			w.clock.Lock()
			w.now = w.now.Add(time.Minute)
			w.clock.Unlock()
			first, alternative := m.title("1080p.BluRay.x264", 1), m.title("1080p.WEB-DL.x264", 1)
			c.ids = []string{goldenHash(other)}
			c.failing = true
			w.indexer.offer(goldenFeedItem(w, first), goldenFeedItem(w, alternative))
			var grabbed int
			switch {
			case tc.rss:
				res, _ := w.svc.RssSync(w.ctx)
				grabbed = res.Grabbed
			case m.name == "movie":
				// Named twice in the batch: searched once.
				var err error
				grabbed, err = w.svc.SearchMovies(w.ctx, []int64{w.movie.ID, w.movie.ID}, true)
				if err == nil || !strings.Contains(err.Error(), "client unreachable") {
					t.Errorf("search = %d, %v; want the grab that was not recorded reported", grabbed, err)
				}
			default:
				eps := w.rows(`SELECT id FROM episodes WHERE season_number = 1 AND episode_number = 1`)
				id, ok := int64(0), len(eps) == 1
				if ok {
					id, ok = eps[0]["id"].(int64)
				}
				if !ok {
					t.Fatalf("episodes %v, want S01E01", eps)
				}
				grabbed, _ = w.svc.SearchEpisodes(w.ctx, []int64{id}, true)
			}
			added := addedTitles(w.client.snapshotAdded())
			if len(added) != 1 || !strings.HasPrefix(added[0], first+" ") {
				t.Fatalf("added %v, grabbed %d; want only the first release submitted", added, grabbed)
			}
		})
	}
}

// A release the client names like another target's live download, which
// it lists, added nothing for this target: the search tries the next one.
func TestASearchTriesTheNextReleaseAfterAConflict(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    goldenMedia
		rss  bool
	}{{"movie", goldenMovie, false}, {"tv", goldenTV, false}, {"movie rss", goldenMovie, true}} {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.m
			w := newGoldenWorld(t, m)
			c := &acceptingClient{goldenClient: w.client}
			w.wrap = func(*goldenClient) download.Client { return c }
			other := "Unrelated.Home.Video.2020.1080p"
			w.list(w.item(other, download.ItemStatusDownloading, w.at(0)))
			w.mustPoll()
			w.clock.Lock()
			w.now = w.now.Add(time.Minute)
			w.clock.Unlock()
			first, alternative := m.title("1080p.BluRay.x264", 1), m.title("1080p.WEB-DL.x264", 1)
			c.ids = []string{goldenHash(other)}
			w.indexer.offer(goldenFeedItem(w, first), goldenFeedItem(w, alternative))
			switch {
			case tc.rss:
				_, _ = w.svc.RssSync(w.ctx)
			case m.name == "movie":
				_, _ = w.svc.SearchMovies(w.ctx, []int64{w.movie.ID}, true)
			default:
				eps := w.rows(`SELECT id FROM episodes WHERE season_number = 1 AND episode_number = 1`)
				id, ok := int64(0), len(eps) == 1
				if ok {
					id, ok = eps[0]["id"].(int64)
				}
				if !ok {
					t.Fatalf("episodes %v, want S01E01", eps)
				}
				_, _ = w.svc.SearchEpisodes(w.ctx, []int64{id}, true)
			}
			added := addedTitles(w.client.snapshotAdded())
			if len(added) != 2 || !strings.HasPrefix(added[1], alternative+" ") {
				t.Fatalf("added %v, want the alternative submitted after the conflict", added)
			}
			if got := w.rows(fmt.Sprintf(`SELECT id FROM download_jobs WHERE release_title = %q`, alternative)); len(got) != 1 {
				t.Fatalf("jobs %v, want the alternative's grab recorded", w.rows(`SELECT release_title, origin FROM download_jobs`))
			}
		})
	}
}
