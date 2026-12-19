package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// markerClient is a client that says what telling it an import finished
// does (download.ImportMarker), and can fail one listing.
type markerClient struct {
	*goldenClient
	category string
	// failListing is the number of the listing, counted from 1, that
	// fails; 0 fails none.
	failListing, listings int
	// replacedListing is the number of the listing that shows every item
	// re-added, under a new generation; 0 shows none.
	replacedListing int
}

func (c *markerClient) PostImportCategory() string { return c.category }

func (c *markerClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	c.listings++
	if c.listings == c.failListing {
		return nil, errors.New("client unreachable")
	}
	items, err := c.goldenClient.GetItems(ctx)
	if err == nil && c.listings == c.replacedListing {
		// The item re-added under the same ID: a new generation.
		readded := time.Date(2026, 12, 15, 23, 0, 0, 0, time.UTC)
		for i := range items {
			items[i].AddedAt = &readded
		}
	}
	return items, err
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

// An import told again on a later poll is rechecked first: its item,
// listed by the poll as the import's, may be re-added under the same ID by
// the time the client is told, and the replacement is not marked.
func TestAnImportToldAgainIsRecheckedFirst(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	w.client.markMovesOut = true
	// The fresh import's recheck fails; the next poll lists the import's
	// item, and its recheck finds the item re-added.
	c := &markerClient{goldenClient: w.client, category: "imported", failListing: 2, replacedListing: 4}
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
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if c.listings != 4 {
		t.Fatalf("the client was listed %d times, want the second poll's listing and its recheck", c.listings)
	}
	if marked := w.client.snapshotMarked(); len(marked) != 0 {
		t.Fatalf("marked %v, want the replacement left alone", marked)
	}
}

// A TV import that commits its episode but keeps a video it could not
// match is not told finished, on its poll or a later one: telling a client
// with a post-import category moves the download out of the queue, and
// its warning with it, while part of it still needs the user.
func TestAnImportKeptForAnUnmatchedVideoIsNeverMarked(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	w.client.markMovesOut = true
	c := &markerClient{goldenClient: w.client, category: "imported"}
	w.wrap = func(*goldenClient) download.Client { return c }
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.video(title)
	seedFakeVideoFile(t, filepath.Join(w.dl, title, "Fallout.S03E09.1080p.WEB-DL.x264-GRP.mkv"), "no such episode", w.time().Add(-time.Minute))
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	for range 3 {
		if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if marked := w.client.snapshotMarked(); len(marked) != 0 {
		t.Fatalf("marked %v, want a partly imported download left unmarked", marked)
	}
	queue := w.svc.ListTVQueue()
	if len(queue) != 1 {
		t.Fatalf("queue %+v, want the kept download", queue)
	}
	if !slices.ContainsFunc(queue[0].StatusMessages, func(m domain.TrackedDownloadStatusMessage) bool { return m.Title == "Import blocked" }) {
		t.Fatalf("messages %+v, want the import warning", queue[0].StatusMessages)
	}
}

// A download blocked once and then imported whole, whose import committed
// but whose messages could not be written after it, is told it finished,
// once: the block's "Import blocked" message is gone once the import
// starts, so the job does not read as an import that kept part of its
// download.
func TestAWholeImportAfterABlockIsToldWhenItsMessagesWereNotWritten(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	w.client.markMovesOut = true
	c := &markerClient{goldenClient: w.client, category: "imported"}
	w.wrap = func(*goldenClient) download.Client { return c }
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	if err := goldenMovie.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	w.mustPoll()
	// Blocked as a movie short of room is: its message titled "Import
	// blocked".
	w.exec(`UPDATE download_jobs SET status_messages = replace(status_messages, '"Import failed"', '"Import blocked"') WHERE state = 'import_blocked'`)
	// And an obsolete message besides, which the import's own message
	// write drops: that write has something to do.
	w.exec(`UPDATE download_jobs SET status_messages = json_insert(status_messages, '$[#]', json('{"title":"Earlier notice","messages":["obsolete"]}')) WHERE state = 'import_blocked'`)
	if q := w.svc.TrackedDownloads(); len(q) != 1 || !slices.ContainsFunc(q[0].StatusMessages, func(m domain.TrackedDownloadStatusMessage) bool { return m.Title == "Import blocked" }) {
		t.Fatalf("queue %+v, want the download blocked", q)
	}
	w.video(title)
	// The first commit after the job is imported and its cleanup done
	// fails: the import's own message write, where one is left to make.
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	w.st.SetCommitHook(func() {
		if len(w.rows(`SELECT id FROM download_jobs WHERE state = 'imported'`)) == 1 &&
			len(w.rows(`SELECT id FROM file_ops WHERE status IN ('intent', 'applied')`)) == 0 {
			cancel()
		}
	})
	_, perr := w.svc.RefreshMonitoredDownloads(ctx)
	w.st.SetCommitHook(nil)
	if rows := w.rows(`SELECT id FROM download_jobs WHERE state = 'imported' AND status_messages LIKE '%Earlier notice%'`); len(rows) != 1 || ctx.Err() == nil {
		t.Fatalf("poll %v, jobs %v; want the import committed and its message write cancelled", perr, w.rows(`SELECT state, status_messages FROM download_jobs`))
	}
	if marked := w.client.snapshotMarked(); len(marked) != 0 {
		t.Fatalf("marked %v by the interrupted poll", marked)
	}
	for range 2 {
		w.mustPoll()
	}
	if marked := w.client.snapshotMarked(); len(marked) != 1 {
		t.Fatalf("marked %v, want the whole import told once", marked)
	}
}

// A TV import that kept an unmatched video, committed and cleaned up, whose
// warning was never written (the process stopped first), is not told it
// finished on a later poll: a later mark needs the whole import proven, as
// a removal does, not only the warning's absence.
func TestAPartialImportWhoseWarningWasNotWrittenIsNeverMarked(t *testing.T) {
	for _, origin := range []string{"grab", "external"} {
		t.Run(origin, func(t *testing.T) {
			w := newGoldenWorld(t, goldenTV)
			w.client.markMovesOut = true
			c := &markerClient{goldenClient: w.client, category: "imported"}
			w.wrap = func(*goldenClient) download.Client { return c }
			title := goldenTV.title("1080p.WEB-DL.x264", 1)
			if origin == "grab" {
				if err := goldenTV.grab(w, title); err != nil {
					t.Fatal(err)
				}
			}
			w.video(title)
			seedFakeVideoFile(t, filepath.Join(w.dl, title, "Fallout.S03E09.1080p.WEB-DL.x264-GRP.mkv"), "no such episode", w.time().Add(-time.Minute))
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			// The first commit after the job is imported and its cleanup
			// done fails: the import's warning.
			ctx, cancel := context.WithCancel(w.ctx)
			defer cancel()
			w.st.SetCommitHook(func() {
				if len(w.rows(`SELECT id FROM download_jobs WHERE state = 'imported'`)) == 1 &&
					len(w.rows(`SELECT id FROM file_ops WHERE status IN ('intent', 'applied')`)) == 0 {
					cancel()
				}
			})
			_, _ = w.svc.RefreshMonitoredDownloads(ctx)
			w.st.SetCommitHook(nil)
			if ctx.Err() == nil || len(w.rows(fmt.Sprintf(`SELECT id FROM download_jobs WHERE state = 'imported' AND origin = %q AND status_messages NOT LIKE '%%Import blocked%%'`, origin))) != 1 {
				t.Fatalf("jobs %v, want the import committed without its warning", w.rows(`SELECT origin, state, status_messages FROM download_jobs`))
			}
			for range 2 {
				w.mustPoll()
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v, want a partly imported download left unmarked", marked)
			}
		})
	}
}

// An external TV import, which no grab targeted, whose recheck before
// telling the client fails, is told on a later poll: it is proven whole for
// telling, though only a grab's targets can prove it for a removal.
func TestAnExternalTVImportWhoseMarkFailedIsMarkedOnALaterPoll(t *testing.T) {
	for name, hardlinks := range map[string]bool{"copy": false, "hardlink": true} {
		t.Run(name, func(t *testing.T) {
			w := newGoldenWorld(t, goldenTV)
			mm, err := json.Marshal(map[string]any{"copyUsingHardlinks": hardlinks, "enableCompletedDownloadHandling": true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.st.WriteQueries().UpsertSetting(w.ctx, sqlc.UpsertSettingParams{
				Key: "tv_mediamanagement", ValueJson: string(mm), UpdatedAt: w.time().Format(time.RFC3339),
			}); err != nil {
				t.Fatal(err)
			}
			w.client.markMovesOut = true
			c := &markerClient{goldenClient: w.client, category: "imported", failListing: 2}
			w.wrap = func(*goldenClient) download.Client { return c }
			title := goldenTV.title("1080p.WEB-DL.x264", 1)
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
				t.Fatalf("poll = %+v, %v; want the import", res, err)
			}
			if got := w.rows(`SELECT origin FROM download_jobs`); len(got) != 1 || got[0]["origin"] != "external" {
				t.Fatalf("jobs %v, want one external job", got)
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v after a failed recheck, want nothing yet", marked)
			}
			for range 2 {
				w.mustPoll()
			}
			if marked := w.client.snapshotMarked(); len(marked) != 1 {
				t.Fatalf("marked %v, want the import told once", marked)
			}
		})
	}
}

// A mark retried for an external TV release passes over only what the
// import recorded: a sample its scan skipped, still that file, does not
// keep the download, even once a setting changed since would judge it
// otherwise; a sample-sized clip added since, which the import never saw,
// and a real video added since, both keep it.
func TestAnExternalTVImportWithASampleIsMarkedOnALaterPoll(t *testing.T) {
	for _, tc := range []struct {
		name string
		// after runs once the first mark failed.
		after func(w *goldenWorld, dir string)
		want  int
	}{
		{"recorded sample", func(*goldenWorld, string) {}, 1},
		{"recorded sample, threshold changed since", func(w *goldenWorld, _ string) {
			// Now 30 seconds is no sample: judged anew, it would keep the
			// download.
			w.sampleMin = 10 * time.Second
			w.restart()
		}, 1},
		{"unrecorded sample-sized clip", func(w *goldenWorld, dir string) {
			seedFakeVideoFile(t, filepath.Join(dir, "Sample", "fallout.s01e01.extra.sample.mkv"), "bonus clip", w.time().Add(-time.Minute))
		}, 0},
		{"real video added", func(w *goldenWorld, dir string) {
			seedFakeVideoFile(t, filepath.Join(dir, "Fallout.S01E01.Extended.1080p.WEB-DL.x264-GRP.mkv"), "another video", w.time().Add(-time.Minute))
		}, 0},
		{"recorded sample overwritten in place", func(w *goldenWorld, dir string) {
			// The same inode, now holding something else.
			p := filepath.Join(dir, "Sample", "fallout.s01e01.sample.mkv")
			if err := os.WriteFile(p, []byte("a different file written over the sample"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"recorded sample replaced", func(w *goldenWorld, dir string) {
			p := filepath.Join(dir, "Sample", "fallout.s01e01.sample.mkv")
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			seedFakeVideoFile(t, p, "another clip", w.time().Add(-time.Minute))
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newGoldenWorld(t, goldenTV)
			w.client.markMovesOut = true
			c := &markerClient{goldenClient: w.client, category: "imported", failListing: 2}
			w.wrap = func(*goldenClient) download.Client { return c }
			title := goldenTV.title("1080p.WEB-DL.x264", 1)
			dir := filepath.Join(w.dl, title)
			w.video(title)
			seedFakeVideoFile(t, filepath.Join(dir, "Sample", "fallout.s01e01.sample.mkv"), "sample", w.time().Add(-time.Minute))
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
				t.Fatalf("poll = %+v, %v; want the import", res, err)
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v after a failed recheck, want nothing yet", marked)
			}
			tc.after(w, dir)
			for range 2 {
				w.mustPoll()
			}
			if marked := w.client.snapshotMarked(); len(marked) != tc.want {
				t.Fatalf("marked %v, want %d marks", marked, tc.want)
			}
		})
	}
}

// An external TV import whose first mark failed is not told on a later
// poll once the download holds a video it never imported: one put at the
// imported video's path, whether the import copied the old one or linked
// it, or one added beside it.
func TestAnExternalTVImportWhoseSourceWasReplacedIsNotMarked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hardlinks bool
		added     bool
	}{{"copy replaced", false, false}, {"hardlink replaced", true, false}, {"copy added", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newGoldenWorld(t, goldenTV)
			mm, err := json.Marshal(map[string]any{"copyUsingHardlinks": tc.hardlinks, "enableCompletedDownloadHandling": true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.st.WriteQueries().UpsertSetting(w.ctx, sqlc.UpsertSettingParams{
				Key: "tv_mediamanagement", ValueJson: string(mm), UpdatedAt: w.time().Format(time.RFC3339),
			}); err != nil {
				t.Fatal(err)
			}
			w.client.markMovesOut = true
			c := &markerClient{goldenClient: w.client, category: "imported", failListing: 2}
			w.wrap = func(*goldenClient) download.Client { return c }
			title := goldenTV.title("1080p.WEB-DL.x264", 1)
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
				t.Fatalf("poll = %+v, %v; want the import", res, err)
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v after a failed recheck, want nothing yet", marked)
			}
			src := filepath.Join(w.dl, title, title+".mkv")
			if tc.added {
				seedFakeVideoFile(t, filepath.Join(w.dl, title, "Fallout.S01E01.Extended.1080p.WEB-DL.x264-GRP.mkv"), "another video", w.time().Add(-time.Minute))
			} else {
				// Another video put at the imported one's path.
				if err := os.Remove(src); err != nil {
					t.Fatal(err)
				}
				seedFakeVideoFile(t, src, "a different video", w.time().Add(-time.Minute))
			}
			for range 2 {
				w.mustPoll()
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v, want a download holding a video never imported left unmarked", marked)
			}
		})
	}
}

// A TV import that kept an unmatched video, whose cleanup did not finish
// (so its warning was never written, only the unfinished cleanup), is not
// told it finished once its cleanup does: that later mark needs the whole
// import proven too.
func TestAPartialImportIsNotMarkedWhenItsCleanupFinishes(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	w.client.markMovesOut = true
	c := &markerClient{goldenClient: w.client, category: "imported"}
	w.wrap = func(*goldenClient) download.Client { return c }
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.video(title)
	seedFakeVideoFile(t, filepath.Join(w.dl, title, "Fallout.S03E09.1080p.WEB-DL.x264-GRP.mkv"), "no such episode", w.time().Add(-time.Minute))
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	w.mustPoll()
	// As an import whose cleanup failed leaves it: the cleanup's message,
	// not the warning the import never got to write.
	w.exec(`UPDATE download_jobs SET status_messages = '[{"title":"Import cleanup unfinished","messages":["remove source: permission denied"]}]' WHERE state = 'imported'`)
	if got := w.rows(`SELECT id FROM download_jobs WHERE state = 'imported'`); len(got) != 1 {
		t.Fatalf("jobs %v, want the import committed", w.rows(`SELECT state FROM download_jobs`))
	}
	for range 2 {
		w.mustPoll()
	}
	if marked := w.client.snapshotMarked(); len(marked) != 0 {
		t.Fatalf("marked %v, want a partly imported download left unmarked", marked)
	}
}

// A sample replaced while the import's scan probes it is not recorded as
// the sample the scan skipped: the file now at its path was never
// classified, so a retried mark keeps the download.
func TestASampleReplacedWhileItIsScannedKeepsTheDownload(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	w.client.markMovesOut = true
	c := &markerClient{goldenClient: w.client, category: "imported", failListing: 2}
	w.wrap = func(*goldenClient) download.Client { return c }
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	dir := filepath.Join(w.dl, title)
	w.video(title)
	sample := filepath.Join(dir, "Sample", "fallout.s01e01.sample.mkv")
	seedFakeVideoFile(t, sample, "sample", w.time().Add(-time.Minute))
	replaced := false
	w.probing = func(path string) {
		if filepath.Base(path) != filepath.Base(sample) || replaced {
			return
		}
		replaced = true
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		seedFakeVideoFile(t, path, "a full episode put where the sample was", w.time().Add(-time.Minute))
	}
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 || !replaced {
		t.Fatalf("poll = %+v, %v, replaced %v; want the import, with the sample replaced as it was probed", res, err, replaced)
	}
	w.probing = nil
	for range 2 {
		w.mustPoll()
	}
	if marked := w.client.snapshotMarked(); len(marked) != 0 {
		t.Fatalf("marked %v, want a download holding a file the scan never classified left unmarked", marked)
	}
}
