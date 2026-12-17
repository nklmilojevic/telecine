package scheduler_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/scheduler"

	"modernc.org/sqlite"

	"github.com/nklmilojevic/telecine/internal/download"
)

// jobReadFault fails one read of download_jobs by a store's readers when
// armed. The store's reader connections see download_jobs through a temp
// view that asks it about every row, so the read is the real query.
type jobReadFault struct {
	base  string
	armed atomic.Bool
}

var jobReadFaults struct {
	sync.Mutex
	byBase map[string]*jobReadFault
}

// jobReadFaultFor returns the fault whose store the name is in, if any.
func jobReadFaultFor(name string) *jobReadFault {
	jobReadFaults.Lock()
	defer jobReadFaults.Unlock()
	for base, f := range jobReadFaults.byBase {
		if strings.Contains(name, base) {
			return f
		}
	}
	return nil
}

var registerJobReadFaults = sync.OnceFunc(func() {
	sqlite.MustRegisterScalarFunction("telecine_test_job_read", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if f := jobReadFaultFor(fmt.Sprint(args[0])); f != nil && f.armed.CompareAndSwap(true, false) {
			return nil, errors.New("injected job read failure")
		}
		return int64(1), nil
	})
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
		if !strings.Contains(dsn, "mode=ro") {
			return nil
		}
		fault := jobReadFaultFor(dsn)
		if fault == nil {
			return nil
		}
		for _, q := range []string{
			`PRAGMA query_only = OFF`,
			// The fault is read once per query, before any row (CROSS
			// JOIN keeps it the outer loop), so a lookup an index answers
			// with no row still sees it.
			`CREATE TEMP VIEW download_jobs AS WITH fault AS MATERIALIZED (SELECT telecine_test_job_read('` + fault.base + `') AS ok)
				SELECT d.* FROM fault CROSS JOIN main.download_jobs AS d WHERE fault.ok`,
			`PRAGMA query_only = ON`,
		} {
			if _, err := conn.ExecContext(context.Background(), q, nil); err != nil {
				return err
			}
		}
		return nil
	})
})

// newJobReadFault installs a fault on the world's store readers.
func newJobReadFault(t *testing.T, w *goldenWorld) *jobReadFault {
	t.Helper()
	registerJobReadFaults()
	f := &jobReadFault{base: w.base}
	jobReadFaults.Lock()
	if jobReadFaults.byBase == nil {
		jobReadFaults.byBase = make(map[string]*jobReadFault)
	}
	jobReadFaults.byBase[f.base] = f
	jobReadFaults.Unlock()
	t.Cleanup(func() {
		jobReadFaults.Lock()
		delete(jobReadFaults.byBase, f.base)
		jobReadFaults.Unlock()
	})
	// Readers opened before the fault existed do not see the view.
	db := w.st.ReaderDB()
	db.SetMaxIdleConns(0)
	db.SetMaxIdleConns(8)
	return f
}

// A job lookup that fails once is not taken for an item nothing tracks.
// The old fallback would route the item as untracked, by its movie
// category, and the tracking's own lookup, healthy again, would give the
// series job the movie as its target. The job is left alone until a
// lookup succeeds, and then tracked as before.
func TestAJobLookupErrorLeavesTheJobAlone(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	it := w.item(title, download.ItemStatusDownloading, w.at(0))
	w.list(it)
	w.exec(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, release_title, state, added_at, created_at, updated_at)
		VALUES (?, upper(?), ?, 'external', 'series', ?, 'grabbed', 't', 't', 't')`,
		w.clientID, goldenHash(title), download.Generation("qbittorrent", it), title)
	job := func() string {
		rows := w.rows(`SELECT state, media_type, movie_id FROM download_jobs`)
		if len(rows) != 1 {
			t.Fatalf("jobs = %v, want the one job", rows)
		}
		return fmt.Sprint(rows[0]["state"], " ", rows[0]["media_type"], " ", rows[0]["movie_id"])
	}
	fault := newJobReadFault(t, w)
	w.client.listed = func() { fault.armed.Store(true) }
	w.now = w.now.Add(time.Minute)
	w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
	w.client.listed = nil
	if fault.armed.Load() {
		t.Fatal("the refresh never read the job")
	}
	if got := job(); got != "grabbed series <nil>" {
		t.Fatalf("job after the failed lookup = %s, want it untouched", got)
	}

	w.now = w.now.Add(time.Minute)
	w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
	if got := job(); got != "downloading series <nil>" {
		t.Fatalf("job after a healthy refresh = %s, want it tracked as a series download", got)
	}
}

// A live refresh that cannot load the series for an item nothing tracks
// is uncertain about the client's jobs: a job whose item it missed once
// before is not ended as gone.
func TestASeriesLoadErrorLeavesAMissedJobAlone(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.list()
	w.now = w.now.Add(time.Minute)
	w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)

	w.list(w.item(goldenTV.title("1080p.WEB-DL.x264", 2), download.ItemStatusDownloading, w.at(0)))
	w.exec(`UPDATE series SET genres_json = '{'`)
	w.now = w.now.Add(time.Minute)
	w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)

	rows := w.rows(`SELECT state FROM download_jobs`)
	if len(rows) != 1 || fmt.Sprint(rows[0]["state"]) != "grabbed" {
		t.Fatalf("jobs = %v, want the grab's job still grabbed", rows)
	}
}

// Persistent warned/blocked downloads must not accumulate duplicate StatusMessages across polls.
func TestTrackedDownloadStatusMessagesDoNotAccumulateAcrossPolls(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(
		download.DownloadItem{
			DownloadID: "WARN-PERSIST-1",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-WARN",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusWarning,
			Message:    "Disk space low on download client",
			TotalSize:  1000,
		},
		download.DownloadItem{
			DownloadID: "BLOCKED-PERSIST-2",
			Title:      "Completely.Unknown.Movie.2099.1080p.WEB-DL-UNK",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1000,
			OutputPath: filepath.Join(dlDir, "unknown.mkv"),
		},
	)

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{rootDir},
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	for range 5 {
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatalf("RefreshMonitoredDownloads: %v", err)
		}
	}

	tracked := svc.TrackedDownloads()
	if len(tracked) != 2 {
		t.Fatalf("expected 2 tracked downloads, got %d", len(tracked))
	}
	for _, td := range tracked {
		if len(td.StatusMessages) != 1 {
			t.Fatalf("download %q accumulated %d status messages across 5 polls, want 1: %+v", td.ID, len(td.StatusMessages), td.StatusMessages)
		}
	}
}

// Repeated message-less warnings retain warning severity across polls.
func TestRepeatedMessagelessClientWarningRetainsWarningStatus(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "WARN-EMPTY-MSG",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-EMPTYWARN",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusWarning,
		Message:    "",
		TotalSize:  1000,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{rootDir},
		Clock:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	for poll := 1; poll <= 2; poll++ {
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatalf("poll %d: %v", poll, err)
		}
		tracked := svc.TrackedDownloads()
		if len(tracked) != 1 {
			t.Fatalf("poll %d tracked len = %d, want 1", poll, len(tracked))
		}
		if tracked[0].State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("poll %d state = %q, want import_blocked", poll, tracked[0].State)
		}
		if tracked[0].Status != domain.TrackedDownloadStatusWarning {
			t.Fatalf("poll %d status = %q, want warning", poll, tracked[0].Status)
		}
	}

	dlClient.setItems(download.DownloadItem{
		DownloadID: "WARN-EMPTY-MSG",
		Status:     download.ItemStatusDownloading,
		Protocol:   domain.ProtocolTorrent,
	})
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	tracked := svc.TrackedDownloads()
	if len(tracked) != 1 || tracked[0].State != domain.TrackedDownloadStateDownloading || tracked[0].Status != domain.TrackedDownloadStatusOk || len(tracked[0].StatusMessages) != 0 {
		t.Fatalf("queue after client resumed downloading = %+v", tracked)
	}
}

// A full poll whose job lookup fails reports the lookup and is uncertain
// about the client's jobs: a job it missed once before is not ended as
// gone.
func TestAFullPollJobLookupErrorIsReportedAndLeavesMissedJobsAlone(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	missed := goldenMovie.title("1080p.WEB-DL.x264", 1)
	if err := goldenMovie.grab(w, missed); err != nil {
		t.Fatal(err)
	}
	w.list()
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}

	w.list(w.item(goldenMovie.title("2160p.WEB-DL.x265", 1), download.ItemStatusDownloading, w.at(0)))
	fault := newJobReadFault(t, w)
	w.client.listed = func() { fault.armed.Store(true) }
	_, err := w.svc.RefreshMonitoredDownloads(w.ctx)
	w.client.listed = nil
	if fault.armed.Load() {
		t.Fatal("the poll never read a job")
	}
	if err == nil || !strings.Contains(err.Error(), "find the job of download") {
		t.Fatalf("poll = %v, want the failed job lookup reported", err)
	}
	if rows := w.rows(`SELECT state FROM download_jobs WHERE download_id = '` + goldenHash(missed) + `'`); len(rows) != 1 || rows[0]["state"] != "grabbed" {
		t.Fatalf("missed job = %v, want it still grabbed", rows)
	}
}

// History is a log, not the poll's input: an unreadable history row does
// not stop the download poll from following a tracked download.
func TestAnUnreadableHistoryRowDoesNotStopThePoll(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE history SET quality_json = '{'`)
	w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if rows := w.rows(`SELECT state FROM download_jobs`); len(rows) != 1 || fmt.Sprint(rows[0]["state"]) != "downloading" {
		t.Fatalf("jobs = %v, want the grab's job downloading", rows)
	}
}
