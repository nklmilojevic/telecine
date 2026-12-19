package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// TestEachLiveJobOfAReusedDownloadIDHasItsOwnQueueEntry: a client that
// reuses a download ID lists the new item while the earlier job has not yet
// been missed for long enough to end. Both are in the queue; removing the
// newer row acts on the newer job only.
func TestEachLiveJobOfAReusedDownloadIDHasItsOwnQueueEntry(t *testing.T) {
	for _, mediaType := range []domain.MediaType{domain.MediaTypeMovie, domain.MediaTypeSeries} {
		t.Run(string(mediaType), func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			st := openTestStore(t, tmp)
			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			var target jobs.New
			if mediaType == domain.MediaTypeMovie {
				_, movie := seedTestProfileAndMovie(t, st, filepath.Join(tmp, "movies"), "Dune", 2021, 438631, "tt1160419")
				target.MovieID = movie.ID
			} else {
				_, series, _ := seedTestSeriesAndEpisodes(t, st, filepath.Join(tmp, "tv"), "Fallout", 424823, 1, 1)
				target.SeriesID = series.ID
			}
			row := seedMockDownloadClientRow(t, st, "qbit")
			client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true}}
			svc, err := scheduler.NewService(scheduler.ServiceConfig{
				Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
				Clock: func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			var ids []int64
			for i, gen := range []string{"gen-old", "gen-new"} {
				n := target
				n.ClientID, n.DownloadID, n.Generation = row.ID, "ABC123", gen
				n.Origin, n.MediaType, n.State = domain.DownloadJobOriginExternal, mediaType, domain.DownloadJobDownloading
				n.ReleaseTitle = "Release." + gen
				n.AddedAt = now.Add(time.Duration(i) * time.Minute)
				job, err := jobs.Create(ctx, st.WriteQueries(), n, now)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, job.ID)
			}

			queueIDs := map[string]int64{}
			if mediaType == domain.MediaTypeMovie {
				for _, td := range svc.TrackedDownloads() {
					queueIDs[td.Title] = td.QueueID
				}
			} else {
				for _, td := range svc.ListTVQueue() {
					queueIDs[td.Title] = td.QueueID
				}
			}
			oldID, newID := queueIDs["Release.gen-old"], queueIDs["Release.gen-new"]
			if len(queueIDs) != 2 || oldID == 0 || newID == 0 || oldID == newID {
				t.Fatalf("queue IDs = %v, want two distinct ones", queueIDs)
			}
			if oldID != scheduler.QueueItemID(row.ID, "ABC123") {
				t.Fatalf("the earlier job's queue ID = %d, want the download's %d", oldID, scheduler.QueueItemID(row.ID, "ABC123"))
			}

			remove := svc.RemoveTrackedDownload
			if mediaType == domain.MediaTypeSeries {
				remove = svc.RemoveTVQueueItem
			}
			if err := remove(ctx, newID, false, false, true); err != nil {
				t.Fatal(err)
			}
			for i, want := range []domain.DownloadJobState{domain.DownloadJobDownloading, domain.DownloadJobIgnored} {
				job, err := st.ReadQueries().GetDownloadJob(ctx, ids[i])
				if err != nil {
					t.Fatal(err)
				}
				if domain.DownloadJobState(job.State) != want {
					t.Fatalf("job %d (%s) is %s, want %s", job.ID, job.Generation, job.State, want)
				}
			}
		})
	}
}

// TestAQueueIDOutlivesTheEarlierJobOfItsDownloadID: once the earlier job of
// a reused download ID ends, the later job keeps the ID it was shown
// under, and the earlier job's ID does not come to name it.
func TestAQueueIDOutlivesTheEarlierJobOfItsDownloadID(t *testing.T) {
	for _, mediaType := range []domain.MediaType{domain.MediaTypeMovie, domain.MediaTypeSeries} {
		t.Run(string(mediaType), func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			st := openTestStore(t, tmp)
			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			var target jobs.New
			if mediaType == domain.MediaTypeMovie {
				_, movie := seedTestProfileAndMovie(t, st, filepath.Join(tmp, "movies"), "Dune", 2021, 438631, "tt1160419")
				target.MovieID = movie.ID
			} else {
				_, series, _ := seedTestSeriesAndEpisodes(t, st, filepath.Join(tmp, "tv"), "Fallout", 424823, 1, 1)
				target.SeriesID = series.ID
			}
			row := seedMockDownloadClientRow(t, st, "qbit")
			client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true}}
			svc, err := scheduler.NewService(scheduler.ServiceConfig{
				Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
				Clock: func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			var ids []int64
			for i, gen := range []string{"gen-old", "gen-new"} {
				n := target
				n.ClientID, n.DownloadID, n.Generation = row.ID, "ABC123", gen
				n.Origin, n.MediaType, n.State = domain.DownloadJobOriginExternal, mediaType, domain.DownloadJobDownloading
				n.ReleaseTitle = "Release." + gen
				n.AddedAt = now.Add(time.Duration(i) * time.Minute)
				job, err := jobs.Create(ctx, st.WriteQueries(), n, now)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, job.ID)
			}
			queueIDs := func() map[string]int64 {
				out := map[string]int64{}
				if mediaType == domain.MediaTypeMovie {
					for _, td := range svc.TrackedDownloads() {
						out[td.Title] = td.QueueID
					}
				} else {
					for _, td := range svc.ListTVQueue() {
						out[td.Title] = td.QueueID
					}
				}
				return out
			}
			before := queueIDs()
			oldID, newID := before["Release.gen-old"], before["Release.gen-new"]
			if len(before) != 2 || oldID == newID {
				t.Fatalf("queue IDs = %v, want two distinct ones", before)
			}

			if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET state = 'gone' WHERE id = ?`, ids[0]); err != nil {
				t.Fatal(err)
			}
			after := queueIDs()
			if len(after) != 1 || after["Release.gen-new"] != newID {
				t.Fatalf("after the earlier job ended, queue IDs = %v, want only the later job at %d", after, newID)
			}

			remove := svc.RemoveTrackedDownload
			if mediaType == domain.MediaTypeSeries {
				remove = svc.RemoveTVQueueItem
			}
			if err := remove(ctx, oldID, false, false, true); !errors.Is(err, scheduler.ErrTrackedDownloadNotFound) {
				t.Fatalf("removing the ended job's queue ID: err = %v, want not found", err)
			}
			if job, err := st.ReadQueries().GetDownloadJob(ctx, ids[1]); err != nil || domain.DownloadJobState(job.State) != domain.DownloadJobDownloading {
				t.Fatalf("after removing a stale ID the later job is %s (%v), want downloading", job.State, err)
			}
			if err := remove(ctx, newID, false, false, true); err != nil {
				t.Fatal(err)
			}
			if job, err := st.ReadQueries().GetDownloadJob(ctx, ids[1]); err != nil || domain.DownloadJobState(job.State) != domain.DownloadJobIgnored {
				t.Fatalf("after removing its own ID the later job is %s (%v), want ignored", job.State, err)
			}
		})
	}
}

// TestAMovieSearchStopsWhenTheQueueCannotBeRead: the queue is what keeps a
// release already on its way from being grabbed again, so a search that
// cannot read it grabs nothing and says why.
func TestAMovieSearchStopsWhenTheQueueCannotBeRead(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	_, movie := seedTestProfileAndMovie(t, st, filepath.Join(tmp, "movies"), "Dune", 2021, 438631, "tt1160419")
	const hash = "0123456789ABCDEF0123456789ABCDEF01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, buildTorznabFeedXML(torznabItemXML("Dune.2021.1080p.WEB-DL.x264-GRP", "guid-dune",
			"magnet:?xt=urn:btih:"+hash, 1800*1024*1024, hash, 438631, 30)))
	}))
	t.Cleanup(srv.Close)
	seedTorznabIndexer(t, st, "Torznab", srv.URL, 10)
	row := seedMockDownloadClientRow(t, st, "qbit")
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true}}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `ALTER TABLE download_jobs RENAME TO download_jobs_unreadable`); err != nil {
		t.Fatal(err)
	}
	grabbed, err := svc.SearchMovies(ctx, []int64{movie.ID}, true)
	if err == nil || !strings.Contains(err.Error(), "list download jobs") || grabbed != 0 {
		t.Fatalf("search = %d, %v; want nothing grabbed and the queue read error", grabbed, err)
	}
	if added := client.snapshotAdded(); len(added) != 0 {
		t.Fatalf("the client was sent %+v without a readable queue", added)
	}
	// With the queue readable, the same search grabs the release: the
	// unreadable queue is what stopped it.
	if _, err := st.WriterDB().ExecContext(ctx, `ALTER TABLE download_jobs_unreadable RENAME TO download_jobs`); err != nil {
		t.Fatal(err)
	}
	if grabbed, err := svc.SearchMovies(ctx, []int64{movie.ID}, true); err != nil || grabbed != 1 {
		t.Fatalf("search with the queue readable = %d, %v; want the release grabbed", grabbed, err)
	}
}

// An RSS sync that cannot read the queue grabs nothing, and its command
// says why rather than reporting a sync that found nothing to grab.
func TestAnRSSSyncCommandSaysTheQueueCouldNotBeRead(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	seedTestProfileAndMovie(t, st, filepath.Join(tmp, "movies"), "Dune", 2021, 438631, "tt1160419")
	const hash = "0123456789ABCDEF0123456789ABCDEF01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, buildTorznabFeedXML(torznabItemXML("Dune.2021.1080p.WEB-DL.x264-GRP", "guid-dune",
			"magnet:?xt=urn:btih:"+hash, 1800*1024*1024, hash, 438631, 30)))
	}))
	t.Cleanup(srv.Close)
	seedTorznabIndexer(t, st, "Torznab", srv.URL, 10)
	row := seedMockDownloadClientRow(t, st, "qbit")
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true}}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := scheduler.NewCommandRunner(st, svc.EventBus(), scheduler.WithWorkerCount(1))
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runner.Stop()
	if _, err := st.WriterDB().ExecContext(ctx, `ALTER TABLE download_jobs RENAME TO download_jobs_unreadable`); err != nil {
		t.Fatal(err)
	}
	cmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{Name: scheduler.CommandRssSync})
	if err != nil {
		t.Fatal(err)
	}
	final := waitCommandTerminal(t, runner, cmd.ID)
	if !strings.Contains(final.Message+final.Exception, "list download jobs") {
		t.Fatalf("RSS sync command = %s %q %q; want the queue read failure reported", final.Status, final.Message, final.Exception)
	}
	// An error is counted as one, not as a number of releases skipped.
	if !strings.Contains(final.Message, "1 error(s) during grab evaluation") || strings.Contains(final.Message, "not grabbed") {
		t.Fatalf("RSS sync command message %q, want the error counted as an error", final.Message)
	}
	if added := client.snapshotAdded(); len(added) != 0 {
		t.Fatalf("the client was sent %+v without a readable queue", added)
	}
	// With the queue readable, the same sync grabs the release: the
	// unreadable queue is what stopped it.
	if _, err := st.WriterDB().ExecContext(ctx, `ALTER TABLE download_jobs_unreadable RENAME TO download_jobs`); err != nil {
		t.Fatal(err)
	}
	cmd, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{Name: scheduler.CommandRssSync})
	if err != nil {
		t.Fatal(err)
	}
	if final := waitCommandTerminal(t, runner, cmd.ID); !strings.Contains(final.Message, "grabbed 1") {
		t.Fatalf("RSS sync with the queue readable = %s %q %q; want the release grabbed", final.Status, final.Message, final.Exception)
	}
	if added := client.snapshotAdded(); len(added) != 1 {
		t.Fatalf("the client was sent %+v, want the release once", added)
	}
}

// A TV search that cannot read the queue grabs nothing either, and says
// why.
func TestATVSearchStopsWhenTheQueueCannotBeRead(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	w.indexer.offer(goldenFeedItem(w, title))
	eps, err := w.st.ReadQueries().ListEpisodesBySeries(w.ctx, w.series.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.exec(`ALTER TABLE download_jobs RENAME TO download_jobs_unreadable`)
	grabbed, err := w.svc.SearchEpisodes(w.ctx, []int64{eps[0].ID}, true)
	if err == nil || !strings.Contains(err.Error(), "list download jobs") || grabbed != 0 {
		t.Fatalf("search = %d, %v; want nothing grabbed and the queue read error", grabbed, err)
	}
	if added := w.client.snapshotAdded(); len(added) != 0 {
		t.Fatalf("the client was sent %+v without a readable queue", added)
	}
	// With the queue readable, the same search grabs the release.
	w.exec(`ALTER TABLE download_jobs_unreadable RENAME TO download_jobs`)
	if grabbed, err := w.svc.SearchEpisodes(w.ctx, []int64{eps[0].ID}, true); err != nil || grabbed != 1 {
		t.Fatalf("search with the queue readable = %d, %v; want the release grabbed", grabbed, err)
	}
}

// A queue ID is never reused: when a later job's ID collides with that of a
// job that ended, a stale request naming the ended job's entry does not
// reach the later job, which keeps its item.
func TestAStaleQueueIDThatCollidesWithALiveJobRemovesNothing(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	_, movie := seedTestProfileAndMovie(t, st, filepath.Join(tmp, "movies"), "Dune", 2021, 438631, "tt1160419")
	row := seedMockDownloadClientRow(t, st, "qbit")
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true}}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	// Two download IDs whose queue IDs collide.
	seen := map[int64]string{}
	var ended, later string
	for i := 0; ended == ""; i++ {
		id := fmt.Sprintf("H%08d", i)
		q := scheduler.QueueItemID(row.ID, id)
		if prior, ok := seen[q]; ok {
			ended, later = prior, id
		}
		seen[q] = id
	}
	stale := scheduler.QueueItemID(row.ID, ended)
	var laterJob int64
	for i, id := range []string{ended, later} {
		n := jobs.New{ClientID: row.ID, DownloadID: id, Generation: "gen-" + id, MovieID: movie.ID,
			Origin: domain.DownloadJobOriginExternal, MediaType: domain.MediaTypeMovie, State: domain.DownloadJobDownloading,
			ReleaseTitle: "Release." + id, AddedAt: now.Add(time.Duration(i) * time.Minute)}
		job, err := jobs.Create(ctx, st.WriteQueries(), n, now)
		if err != nil {
			t.Fatal(err)
		}
		laterJob = job.ID
		if id == ended {
			if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET state = 'gone' WHERE id = ?`, job.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := svc.RemoveTrackedDownload(ctx, stale, true, false, true); !errors.Is(err, scheduler.ErrTrackedDownloadNotFound) {
		t.Fatalf("removing the ended job's queue ID: err = %v, want not found", err)
	}
	if job, err := st.ReadQueries().GetDownloadJob(ctx, laterJob); err != nil || domain.DownloadJobState(job.State) != domain.DownloadJobDownloading {
		t.Fatalf("after a stale removal the later job is %s (%v), want downloading", job.State, err)
	}
	if removed := client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("client removed %v, want nothing", removed)
	}
	// The later job has an ID of its own, which removes it.
	queue := svc.TrackedDownloads()
	if len(queue) != 1 || queue[0].QueueID == stale {
		t.Fatalf("queue %+v, want the later job under an ID of its own", queue)
	}
	if err := svc.RemoveTrackedDownload(ctx, queue[0].QueueID, false, false, true); err != nil {
		t.Fatalf("removing the later job by its listed ID: %v", err)
	}
	if job, err := st.ReadQueries().GetDownloadJob(ctx, laterJob); err != nil || domain.DownloadJobState(job.State) != domain.DownloadJobIgnored {
		t.Fatalf("after removing it by its ID the later job is %s (%v), want ignored", job.State, err)
	}
}
