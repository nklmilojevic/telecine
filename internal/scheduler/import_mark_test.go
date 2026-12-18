package scheduler_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nklmilojevic/telecine/internal/download"
)

// markerClient is a client that says what telling it an import finished
// does (download.ImportMarker), and can fail one listing.
type markerClient struct {
	*goldenClient
	category string
	// failListing is the number of the listing, counted from 1, that
	// fails; 0 fails none.
	failListing, listings int
}

func (c *markerClient) PostImportCategory() string { return c.category }

func (c *markerClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	c.listings++
	if c.listings == c.failListing {
		return nil, errors.New("client unreachable")
	}
	return c.goldenClient.GetItems(ctx)
}

// A client for which telling it an import finished does nothing is not
// listed again for each import that stays, nor told.
func TestAnImportIsNotRecheckedForAClientWhoseMarkDoesNothing(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			c := &markerClient{goldenClient: w.client}
			w.wrap = func(*goldenClient) download.Client { return c }
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
				t.Fatalf("poll = %+v, %v; want the import", res, err)
			}
			if c.listings != 1 {
				t.Fatalf("the client was listed %d times for one poll, want once", c.listings)
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v, want nothing told", marked)
			}
		})
	}
}

// An import whose recheck before telling the client fails is told on a
// later poll that lists it outside its post-import category, once.
func TestAnImportWhoseMarkFailedIsMarkedOnALaterPoll(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			w.client.markMovesOut = true
			// The poll's own listing passes; the recheck before telling the
			// client fails.
			c := &markerClient{goldenClient: w.client, category: "imported", failListing: 2}
			w.wrap = func(*goldenClient) download.Client { return c }
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
				t.Fatalf("poll = %+v, %v; want the import", res, err)
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v after a failed recheck, want nothing yet", marked)
			}
			for range 2 {
				if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
					t.Fatal(err)
				}
			}
			if marked := w.client.snapshotMarked(); len(marked) != 1 {
				t.Fatalf("marked %v, want the import told once", marked)
			}
		})
	}
}

// An import is told again only when the poll lists its own item, of its
// generation, within a day of the import: a job of unknown generation could
// be matched to a re-added item, and a mark that keeps failing, or a
// post-import category set long after the import, is not sent forever.
func TestAnUnmarkedImportIsToldAgainOnlyForItsOwnRecentItem(t *testing.T) {
	for name, seed := range map[string]string{
		"unknown generation": `UPDATE download_jobs SET generation = '', removal = ''`,
		"imported long ago":  `UPDATE download_jobs SET imported_at = '2020-01-01T00:00:00Z'`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newGoldenWorld(t, goldenMovie)
			w.client.markMovesOut = true
			c := &markerClient{goldenClient: w.client, category: "imported", failListing: 2}
			w.wrap = func(*goldenClient) download.Client { return c }
			title := goldenMovie.title("1080p.WEB-DL.x264", 1)
			if err := goldenMovie.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
				t.Fatalf("poll = %+v, %v; want the import", res, err)
			}
			w.exec(seed)
			for range 2 {
				if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
					t.Fatal(err)
				}
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v, want nothing told", marked)
			}
		})
	}
}
