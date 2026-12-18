package scheduler_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// grabThroughIndexer grabs release for w's media through the world's one
// indexer.
func grabThroughIndexer(t *testing.T, w *goldenWorld, m goldenMedia, release domain.ReleaseInfo) error {
	t.Helper()
	ids := w.rows(`SELECT id FROM indexers`)
	if len(ids) != 1 {
		t.Fatalf("indexers = %v", ids)
	}
	id, ok := ids[0]["id"].(int64)
	if !ok {
		t.Fatalf("indexer id = %v", ids[0]["id"])
	}
	release.IndexerID = id
	if m.name == "tv" {
		_, err := w.svc.GrabEpisodeRelease(w.ctx, domain.Series{ID: w.series.ID, Title: w.series.Title, TVDBID: int(w.series.TvdbID)}, nil, release)
		return err
	}
	_, err := w.svc.GrabRelease(w.ctx, domain.Movie{ID: w.movie.ID, Title: w.movie.Title, Year: int(w.movie.Year)}, release)
	return err
}

// The outcome of fetching a grab's payload from a known indexer is counted
// in that indexer's grab stats, for movies and TV alike: one successful
// grab when the fetch works, one failed grab when it does not. A fetch
// that works counts as successful though no client then takes the
// download.
func TestAGrabCountsInItsIndexersGrabStats(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		for _, tc := range []struct {
			name             string
			fetched, refused bool
		}{{"fetched", true, false}, {"not fetched", false, false}, {"fetched, no client", true, true}} {
			t.Run(fmt.Sprintf("%s %s", m.name, tc.name), func(t *testing.T) {
				w := newGoldenWorld(t, m)
				release := goldenRelease(m.title("1080p.WEB-DL.x264", 1))
				if !tc.fetched {
					release.DownloadURL, release.MagnetURL = "", "magnet:?dn=missing-hash"
				}
				if tc.refused {
					w.exec(`UPDATE download_clients SET enabled = 0`)
				}
				err := grabThroughIndexer(t, w, m, release)
				if (tc.fetched && !tc.refused) != (err == nil) {
					t.Fatalf("grab = %v, want it to succeed only when fetched and taken", err)
				}
				if added := w.client.snapshotAdded(); tc.refused && len(added) != 0 {
					t.Fatalf("added %v with no enabled client", added)
				}
				got := w.rows(`SELECT event_type, successful FROM indexer_stats WHERE event_type = 'grab'`)
				want := "0"
				if tc.fetched {
					want = "1"
				}
				if len(got) != 1 || fmt.Sprint(got[0]["successful"]) != want {
					t.Fatalf("grab stats = %v, want one with successful=%s", got, want)
				}
			})
		}
	}
}

// A release of unknown protocol takes the protocol of the payload its
// indexer serves, a magnet's or an NZB's, and the grab records it in its
// job and history.
func TestAGrabRecordsTheProtocolItsPayloadShows(t *testing.T) {
	nzb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-nzb")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file subject="release"></file></nzb>`)
	}))
	t.Cleanup(nzb.Close)
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		for _, want := range []domain.Protocol{domain.ProtocolTorrent, domain.ProtocolUsenet} {
			t.Run(fmt.Sprintf("%s %s", m.name, want), func(t *testing.T) {
				w := newGoldenWorld(t, m)
				release := goldenRelease(m.title("1080p.WEB-DL.x264", 1))
				release.Protocol = ""
				if want == domain.ProtocolUsenet {
					// The world's one client takes only Usenet downloads.
					release.MagnetURL, release.DownloadURL = "", nzb.URL+"/release.nzb"
					w.client.protocol = domain.ProtocolUsenet
				}
				if err := grabThroughIndexer(t, w, m, release); err != nil {
					t.Fatal(err)
				}
				jobs := w.rows(`SELECT protocol FROM download_jobs`)
				if len(jobs) != 1 || jobs[0]["protocol"] != string(want) {
					t.Fatalf("jobs = %v, want one %s job", jobs, want)
				}
				hist := w.rows(`SELECT json_extract(data_json, '$.protocol') AS protocol FROM history WHERE event_type = 'grabbed'`)
				if len(hist) == 0 {
					t.Fatal("no grabbed history")
				}
				for _, h := range hist {
					if h["protocol"] != string(want) {
						t.Fatalf("grabbed history = %v, want %s", hist, want)
					}
				}
			})
		}
	}
}

// Retain alternate indexers with same infohash/GUID until movie grab succeeds.
func TestMovieRSSAndSearchFallbackToAlternateIndexerOnGrabFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	sharedHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var primaryURL, backupURL string
	var primaryDownloads, backupDownloads atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			primaryDownloads.Add(1)
			http.Error(w, "download broken", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, buildTorznabFeedXML(
			torznabItemXML(
				"Arrival.2016.1080p.WEB-DL.x264-SHARED",
				"guid-shared-1",
				primaryURL+"/download/fail.torrent",
				2<<30,
				sharedHash,
				329865,
				50,
			),
		))
	}))
	defer primarySrv.Close()
	primaryURL = primarySrv.URL

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			backupDownloads.Add(1)
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test.org4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, buildTorznabFeedXML(
			torznabItemXML(
				"Arrival.2016.1080p.WEB-DL.x264-SHARED",
				"guid-shared-1",
				backupURL+"/download/ok.torrent",
				2<<30,
				sharedHash,
				329865,
				20,
			),
		))
	}))
	defer backupSrv.Close()
	backupURL = backupSrv.URL

	// Primary has higher priority (lower number) and more seeders, so Hub prefers it first.
	seedTorznabIndexer(t, st, "primary-failing", primaryURL, 1)
	seedTorznabIndexer(t, st, "backup-working", backupURL, 50)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	rssRes, err := svc.RssSync(ctx)
	if err != nil {
		t.Fatalf("RssSync: %v", err)
	}
	if rssRes.Grabbed != 1 {
		t.Fatalf("RssSync Grabbed = %d, want 1 via backup indexer (errors=%v)", rssRes.Grabbed, rssRes.GrabErrors)
	}
	if primaryDownloads.Load() < 1 || backupDownloads.Load() != 1 {
		t.Fatalf("RssSync downloads primary=%d backup=%d, want >=1 and 1", primaryDownloads.Load(), backupDownloads.Load())
	}

	// Clear the queue, which survives a restart, and verify SearchMovies
	// also falls back to the backup indexer.
	for _, td := range svc.TrackedDownloads() {
		if err := svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(td.DownloadClientID, td.ID), false, false, true); err != nil {
			t.Fatalf("clear the queue: %v", err)
		}
	}
	svc2, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService 2: %v", err)
	}
	primaryBeforeSearch := primaryDownloads.Load()
	grabbed, err := svc2.SearchMovies(ctx, []int64{movieRow.ID}, true)
	if err != nil {
		t.Fatalf("SearchMovies: %v", err)
	}
	if grabbed != 1 {
		t.Fatalf("SearchMovies grabbed = %d, want 1 via backup indexer", grabbed)
	}
	if primaryDownloads.Load() <= primaryBeforeSearch {
		t.Fatalf("expected SearchMovies to try primary indexer before backup fallback: primary before=%d after=%d", primaryBeforeSearch, primaryDownloads.Load())
	}
	if backupDownloads.Load() != 2 {
		t.Fatalf("expected backup download count = 2 after SearchMovies, got %d", backupDownloads.Load())
	}
}

// A movie grab of a download the client already has as a TV grab adds
// nothing to track: it fails, and records no movie grab.
func TestAMovieGrabOfADownloadTrackedAsTVFails(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	_, movie := seedTestProfileAndMovie(t, w.st, filepath.Join(w.base, "movies"), "Dune", 2021, 438631, "tt1160419")
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, title); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.GrabRelease(w.ctx, domain.Movie{ID: movie.ID, Title: movie.Title, Year: int(movie.Year)}, goldenRelease(title)); err == nil {
		t.Fatal("a movie grab of a TV job's download succeeded")
	}
	if rows := w.rows(`SELECT id FROM history WHERE movie_id IS NOT NULL`); len(rows) != 0 {
		t.Fatalf("movie history = %v, want none", rows)
	}
	if rows := w.rows(`SELECT media_type FROM download_jobs`); len(rows) != 1 || rows[0]["media_type"] != "series" {
		t.Fatalf("jobs = %v, want the TV job only", rows)
	}
}

// pollingAddClient lists an added release at once and runs poll before
// Add returns, as a poll that lands between the client's add and the
// grab's record does.
type pollingAddClient struct {
	*mockDownloadClient
	item func(id string) download.DownloadItem
	poll func()
}

func (c *pollingAddClient) Add(ctx context.Context, req download.AddRequest) (string, error) {
	id, err := c.mockDownloadClient.Add(ctx, req)
	if err != nil {
		return id, err
	}
	c.setItems(c.item(id))
	c.poll()
	return id, nil
}

// pollingAddWorld is a world of m whose client lists item, and is polled,
// as each grab adds it, before the grab is recorded; polled runs after
// that poll.
func pollingAddWorld(t *testing.T, m goldenMedia, item func(w *goldenWorld, id string) download.DownloadItem, polled func(w *goldenWorld)) *goldenWorld {
	t.Helper()
	w := newGoldenWorld(t, m)
	c := &pollingAddClient{mockDownloadClient: w.client.mockDownloadClient,
		item: func(id string) download.DownloadItem { return item(w, id) },
		poll: func() {
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Error(err)
			}
			if polled != nil {
				polled(w)
			}
		},
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: w.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return c, nil },
		RootFolders: []string{w.base + "/movies", w.base + "/tv"}, AllowedDownloadDirs: []string{w.dl}, Prober: &stubSchedulerProber{},
		Clock: w.time,
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	w.svc = svc
	return w
}

// A poll that tracks a grab's item before the grab is recorded made an
// external job; the grab adopts it, so the item has one job, the grab's,
// with the grab's target, in the state and generation the poll left.
func TestAGrabAdoptsTheJobAPollMadeForItsItem(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			title := m.title("1080p.WEB-DL.x264", 1)
			var external map[string]any
			w := pollingAddWorld(t, m, func(w *goldenWorld, id string) download.DownloadItem {
				it := w.item(title, download.ItemStatusDownloading, w.at(0))
				it.DownloadID = id
				return it
			}, func(w *goldenWorld) {
				rows := w.rows(`SELECT id, origin, state, generation FROM download_jobs`)
				if len(rows) != 1 || rows[0]["origin"] != "external" {
					t.Fatalf("jobs after the poll = %v, want the poll's external job", rows)
				}
				external = rows[0]
			})
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			if external == nil {
				t.Fatal("the grab's item was never polled before the grab was recorded")
			}
			rows := w.rows(`SELECT id, origin, movie_id, series_id, state, generation FROM download_jobs`)
			if len(rows) != 1 || rows[0]["origin"] != "grab" {
				t.Fatalf("jobs = %v, want one job, the grab's", rows)
			}
			if rows[0]["id"] != external["id"] || rows[0]["state"] != external["state"] || rows[0]["generation"] != external["generation"] {
				t.Fatalf("job = %v, want the poll's job %v with its state and generation", rows[0], external)
			}
			if m.name == "movie" && rows[0]["movie_id"] != w.movie.ID || m.name == "tv" && rows[0]["series_id"] != w.series.ID {
				t.Fatalf("job = %v, want the grab's target", rows[0])
			}
		})
	}
}

// A poll that tracks the grab's item as another movie's or series' before
// the grab is recorded (a client that named an item it already had, as
// Transmission does for a duplicate torrent) keeps that target: the grab
// is a conflict and records nothing.
func TestAGrabDoesNotTakeAPolledJobOfAnotherTarget(t *testing.T) {
	others := map[string]string{"movie": "Zodiac.2007.1080p.WEB-DL.x264-GRP", "tv": "Yellowjackets.S01E01.1080p.WEB-DL.x264-GRP"}
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := pollingAddWorld(t, m, func(w *goldenWorld, id string) download.DownloadItem {
				it := w.item(others[m.name], download.ItemStatusDownloading, w.at(0))
				it.DownloadID = id
				return it
			}, nil)
			m.second(w)
			before := w.rows(`SELECT movie_id, series_id FROM download_jobs`)
			if len(before) != 0 {
				t.Fatalf("jobs before the grab = %v", before)
			}
			if err := m.grab(w, m.title("1080p.WEB-DL.x264", 1)); err == nil {
				t.Fatal("grab = nil, want a conflict with the other target's job")
			}
			rows := w.rows(`SELECT origin, movie_id, series_id FROM download_jobs`)
			if len(rows) != 1 || rows[0]["origin"] != "external" {
				t.Fatalf("jobs = %v, want only the poll's external job", rows)
			}
			if m.name == "movie" && rows[0]["movie_id"] == w.movie.ID || m.name == "tv" && rows[0]["series_id"] == w.series.ID {
				t.Fatalf("job = %v, retargeted to the grab's target", rows[0])
			}
			other := map[string]string{"movie": `SELECT id FROM movies WHERE title = 'Zodiac'`, "tv": `SELECT id FROM series WHERE title = 'Yellowjackets'`}
			col := map[string]string{"movie": "movie_id", "tv": "series_id"}
			if want := w.rows(other[m.name]); len(want) != 1 || rows[0][col[m.name]] != want[0]["id"] {
				t.Fatalf("job = %v, want it still of the other target %v", rows[0], want)
			}
			if hist := w.rows(`SELECT id FROM history WHERE event_type = 'grabbed'`); len(hist) != 0 {
				t.Fatalf("grabbed history = %v, want none", hist)
			}
		})
	}
}

// A poll that tracks the grab's item as other episodes of the same series
// keeps them: the grab of S01E01 is a conflict with a job of S01E02, whose
// episodes the TV importer would otherwise replace on the grab's say-so.
func TestAGrabDoesNotTakeAPolledJobOfOtherEpisodesOfItsSeries(t *testing.T) {
	w := pollingAddWorld(t, goldenTV, func(w *goldenWorld, id string) download.DownloadItem {
		it := w.item(goldenTV.title("1080p.WEB-DL.x264", 2), download.ItemStatusDownloading, w.at(0))
		it.DownloadID = id
		return it
	}, nil)
	if err := goldenTV.grab(w, goldenTV.title("1080p.WEB-DL.x264", 1)); err == nil {
		t.Fatal("grab = nil, want a conflict with the job of the other episode")
	}
	want := w.rows(fmt.Sprintf(`SELECT id FROM episodes WHERE series_id = %d AND season_number = 1 AND episode_number = 2`, w.series.ID))
	if len(want) != 1 {
		t.Fatalf("episode S01E02 = %v", want)
	}
	rows := w.rows(`SELECT origin, series_id, episode_ids FROM download_jobs`)
	if len(rows) != 1 || rows[0]["origin"] != "external" || rows[0]["series_id"] != w.series.ID || fmt.Sprintf("%s", rows[0]["episode_ids"]) != fmt.Sprintf("[%v]", want[0]["id"]) {
		t.Fatalf("jobs = %v, want only the poll's external job of S01E02 (episode %v)", rows, want[0]["id"])
	}
	if hist := w.rows(`SELECT id FROM history WHERE event_type = 'grabbed'`); len(hist) != 0 {
		t.Fatalf("grabbed history = %v, want none", hist)
	}
}

// A poll that imports the grab's item before the grab is recorded has
// started work the job's target and plan describe: the grab does not take
// the job over.
func TestAGrabDoesNotTakeAPolledJobWhoseImportStarted(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			title := m.title("1080p.WEB-DL.x264", 1)
			var external map[string]any
			w := pollingAddWorld(t, m, func(w *goldenWorld, id string) download.DownloadItem {
				w.video(title)
				it := w.item(title, download.ItemStatusCompleted, w.at(0))
				it.DownloadID = id
				return it
			}, func(w *goldenWorld) {
				rows := w.rows(`SELECT id, state, plan_json FROM download_jobs WHERE origin = 'external'`)
				if len(rows) != 1 || rows[0]["state"] == "downloading" || rows[0]["state"] == "completed" || rows[0]["state"] == "grabbed" {
					t.Fatalf("jobs after the poll = %v, want the poll's job past its import", rows)
				}
				external = rows[0]
			})
			_ = m.grab(w, title)
			if external == nil {
				t.Fatal("the grab's item was never polled before the grab was recorded")
			}
			rows := w.rows(fmt.Sprintf(`SELECT origin, plan_json FROM download_jobs WHERE id = %v`, external["id"]))
			if len(rows) != 1 || rows[0]["origin"] != "external" || fmt.Sprint(rows[0]["plan_json"]) != fmt.Sprint(external["plan_json"]) {
				t.Fatalf("polled job = %v, want it as the poll left it (%v)", rows, external)
			}
		})
	}
}

// A poll that finds the grab's item complete before the grab is recorded,
// under a client title that names no movie or series, blocks its external
// job for want of a target before any import starts. The grab supplies the
// target: it adopts the job, and the next poll imports the download.
func TestAGrabFillsTheTargetAPolledJobWasBlockedWithout(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			title := m.title("1080p.WEB-DL.x264", 1)
			const clientTitle = "a7f3c9e1"
			var external map[string]any
			w := pollingAddWorld(t, m, func(w *goldenWorld, id string) download.DownloadItem {
				w.video(clientTitle)
				it := w.item(clientTitle, download.ItemStatusCompleted, w.at(0))
				it.DownloadID = id
				return it
			}, func(w *goldenWorld) {
				rows := w.rows(`SELECT id, state, movie_id, series_id FROM download_jobs WHERE origin = 'external'`)
				if len(rows) != 1 || rows[0]["state"] != "import_blocked" || rows[0]["movie_id"] != nil || rows[0]["series_id"] != nil {
					t.Fatalf("jobs after the poll = %v, want the poll's job blocked without a target", rows)
				}
				external = rows[0]
			})
			if err := m.grab(w, title); err != nil {
				t.Fatalf("grab = %v, want it to adopt the blocked job", err)
			}
			if external == nil {
				t.Fatal("the grab's item was never polled before the grab was recorded")
			}
			rows := w.rows(`SELECT id, origin, movie_id, series_id FROM download_jobs`)
			if len(rows) != 1 || rows[0]["origin"] != "grab" || rows[0]["id"] != external["id"] {
				t.Fatalf("jobs = %v, want the poll's job %v, now the grab's", rows, external["id"])
			}
			if m.name == "movie" && rows[0]["movie_id"] != w.movie.ID || m.name == "tv" && rows[0]["series_id"] != w.series.ID {
				t.Fatalf("job = %v, want the grab's target", rows[0])
			}
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			if rows := w.rows(`SELECT state FROM download_jobs`); len(rows) != 1 || rows[0]["state"] != "imported" {
				t.Fatalf("jobs after the next poll = %v, want the download imported", rows)
			}
			files := map[string]string{
				"movie": fmt.Sprintf(`SELECT id FROM movie_files WHERE movie_id = %d`, w.movie.ID),
				"tv":    fmt.Sprintf(`SELECT f.id FROM episode_files f JOIN episodes e ON e.episode_file_id = f.id WHERE e.series_id = %d AND e.season_number = 1 AND e.episode_number = 1`, w.series.ID),
			}
			if rows := w.rows(files[m.name]); len(rows) != 1 {
				t.Fatalf("catalogued files of the grab's target = %v, want one", rows)
			}
		})
	}
}

// A grab records its client category in history for movies and TV alike,
// and, when its title does not parse as a release, takes its languages
// from the title's words.
func TestAGrabRecordsItsCategoryAndTitleLanguages(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			release := goldenRelease(m.title("1080p.WEB-DL.x264", 1))
			release.Title = "Dune FRENCH"
			if err := grabThroughIndexer(t, w, m, release); err != nil {
				t.Fatal(err)
			}
			hist := w.rows(`SELECT json_extract(data_json, '$.category') AS category, languages_json FROM history WHERE event_type = 'grabbed'`)
			if len(hist) == 0 {
				t.Fatal("no grabbed history")
			}
			for _, h := range hist {
				if h["category"] != m.category || !strings.Contains(fmt.Sprint(h["languages_json"]), "French") {
					t.Fatalf("grabbed history = %v, want category %q and French", hist, m.category)
				}
			}
		})
	}
}
