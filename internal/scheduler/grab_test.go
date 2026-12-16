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

// A grab fetched through a known indexer is counted in that indexer's
// grab stats for TV, and not for movies (drift D10, deferred).
func TestOnlyATVGrabCountsInItsIndexersGrabStats(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			ids := w.rows(`SELECT id FROM indexers`)
			if len(ids) != 1 {
				t.Fatalf("indexers = %v", ids)
			}
			title := m.title("1080p.WEB-DL.x264", 1)
			release := goldenRelease(title)
			id, ok := ids[0]["id"].(int64)
			if !ok {
				t.Fatalf("indexer id = %v", ids[0]["id"])
			}
			release.IndexerID = id
			var err error
			if m.name == "tv" {
				_, err = w.svc.GrabEpisodeRelease(w.ctx, domain.Series{ID: w.series.ID, Title: w.series.Title, TVDBID: int(w.series.TvdbID)}, nil, release)
			} else {
				_, err = w.svc.GrabRelease(w.ctx, domain.Movie{ID: w.movie.ID, Title: w.movie.Title, Year: int(w.movie.Year)}, release)
			}
			if err != nil {
				t.Fatal(err)
			}
			got := w.rows(`SELECT event_type, successful FROM indexer_stats WHERE event_type = 'grab'`)
			want := 0
			if m.name == "tv" {
				want = 1
			}
			if len(got) != want || (want == 1 && fmt.Sprint(got[0]["successful"]) != "1") {
				t.Fatalf("grab stats = %v, want %d successful", got, want)
			}
		})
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

// A poll that tracks a grab's item before the grab is recorded made an
// external job; the grab adopts it, so the item has one job, the grab's,
// with the grab's target.
func TestAGrabAdoptsTheJobAPollMadeForItsItem(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			var svc *scheduler.Service
			c := &pollingAddClient{mockDownloadClient: w.client.mockDownloadClient,
				item: func(id string) download.DownloadItem {
					it := w.item(title, download.ItemStatusDownloading, w.at(0))
					it.DownloadID = id
					return it
				},
				poll: func() {
					if _, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil {
						t.Error(err)
					}
				},
			}
			var err error
			svc, err = scheduler.NewService(scheduler.ServiceConfig{
				Store: w.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return c, nil },
				RootFolders: []string{w.base + "/movies", w.base + "/tv"}, AllowedDownloadDirs: []string{w.dl}, Prober: &stubSchedulerProber{},
				Clock: w.time,
			}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.Stop)
			w.svc = svc
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			rows := w.rows(`SELECT origin, movie_id, series_id FROM download_jobs`)
			if len(rows) != 1 || rows[0]["origin"] != "grab" {
				t.Fatalf("jobs = %v, want one job, the grab's", rows)
			}
			if m.name == "movie" && rows[0]["movie_id"] != w.movie.ID || m.name == "tv" && rows[0]["series_id"] != w.series.ID {
				t.Fatalf("job = %v, want the grab's target", rows[0])
			}
		})
	}
}
