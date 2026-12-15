package scheduler_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
			`CREATE TEMP VIEW download_jobs AS SELECT * FROM main.download_jobs WHERE telecine_test_job_read('` + fault.base + `')`,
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
