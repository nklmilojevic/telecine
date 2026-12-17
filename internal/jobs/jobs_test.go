package jobs

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var (
	now  = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	gen1 = "2026-12-10T11:00:00Z"
	gen2 = "2026-12-10T13:00:00Z"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func grab(downloadID string) New {
	return New{
		ClientID: 1, DownloadID: downloadID, Origin: domain.DownloadJobOriginGrab, MediaType: domain.MediaTypeMovie,
		MovieID: 7, ReleaseTitle: "Arrival.2016.1080p.WEB-DL.x264-GRP", State: domain.DownloadJobGrabbed, AddedAt: now,
	}
}

func create(t *testing.T, st *store.Store, n New) sqlc.DownloadJob {
	t.Helper()
	j, err := Create(context.Background(), st.WriteQueries(), n, now)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func step(t *testing.T, st *store.Store, id int64, ev domain.DownloadJobEvent, observed string) sqlc.DownloadJob {
	t.Helper()
	j, err := TransitionDurable(context.Background(), st, id, ev, observed, now)
	if err != nil {
		t.Fatalf("%s: %v", ev, err)
	}
	return j
}

func TestCreateNormalisesTheDownloadIDAndRefusesAnImpossibleStart(t *testing.T) {
	st := openStore(t)
	j := create(t, st, grab("  abc123 "))
	if j.DownloadID != "ABC123" || j.State != string(domain.DownloadJobGrabbed) || j.Generation != "" {
		t.Fatalf("created %+v", j)
	}
	bad := grab("DEF")
	bad.State = domain.DownloadJobDownloading
	if _, err := Create(context.Background(), st.WriteQueries(), bad, now); !errors.Is(err, domain.ErrInvalidStateTransition) {
		t.Fatalf("a grab starting as downloading: %v, want ErrInvalidStateTransition", err)
	}
	empty := grab("   ")
	if _, err := Create(context.Background(), st.WriteQueries(), empty, now); err == nil {
		t.Fatal("a job without a download ID was created")
	}
}

// A job's life through to removal, as the poll will drive it: the generation
// is bound once, and the import and removal times are recorded.
func TestTransitionsPersistWhatTheMachineDecides(t *testing.T) {
	st := openStore(t)
	j := create(t, st, grab("ABC"))
	j = step(t, st, j.ID, domain.DownloadJobListed, gen1)
	if j.State != string(domain.DownloadJobDownloading) || j.Generation != gen1 {
		t.Fatalf("after listed: %+v", j)
	}
	for _, ev := range []domain.DownloadJobEvent{domain.DownloadJobClientCompleted, domain.DownloadJobImportStarted, domain.DownloadJobImportCommitted} {
		j = step(t, st, j.ID, ev, gen1)
	}
	if j.State != string(domain.DownloadJobImported) || !j.ImportedAt.Valid {
		t.Fatalf("after import: %+v", j)
	}
	j = step(t, st, j.ID, domain.DownloadJobAuthorise, gen1)
	if j.State != string(domain.DownloadJobRemovalAuthorised) || j.Removal != string(domain.DownloadJobRemovalImport) || j.RemovedAt.Valid {
		t.Fatalf("after authorise: %+v", j)
	}
	j = step(t, st, j.ID, domain.DownloadJobClientRemoved, gen1)
	if j.State != string(domain.DownloadJobRemoved) || !j.RemovedAt.Valid || j.Removal != string(domain.DownloadJobRemovalImport) {
		t.Fatalf("after removal: %+v", j)
	}
}

func TestAnIllegalOrStaleTransitionChangesNothing(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	j := create(t, st, grab("ABC"))
	if _, err := TransitionDurable(ctx, st, j.ID, domain.DownloadJobAuthorise, gen1, now); !errors.Is(err, domain.ErrInvalidStateTransition) {
		t.Fatalf("authorising a grab: %v, want ErrInvalidStateTransition", err)
	}
	stale := j
	step(t, st, j.ID, domain.DownloadJobListed, gen1)
	// A writer that read the job before that change loses: its update is a
	// compare-and-set on the state, generation and removal it read.
	err := st.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		_, err := apply(ctx, q, stale, domain.DownloadJobClientCompleted, gen2, now)
		return err
	})
	if !errors.Is(err, ErrStale) {
		t.Fatalf("stale transition: %v, want ErrStale", err)
	}
	got, err := st.ReadQueries().GetDownloadJob(ctx, j.ID)
	if err != nil || got.State != string(domain.DownloadJobDownloading) || got.Generation != gen1 {
		t.Fatalf("job after the stale write: %+v, %v", got, err)
	}
	if _, err := TransitionDurable(ctx, st, 999, domain.DownloadJobListed, "", now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing job: %v, want sql.ErrNoRows", err)
	}
}

// addFileOp records a file operation of the job, as an import does.
func addFileOp(t *testing.T, st *store.Store, jobID int64, group string) {
	t.Helper()
	if _, err := st.WriteQueries().InsertFileOp(context.Background(), sqlc.InsertFileOpParams{
		GroupID: group, Seq: 1, JobID: sql.NullInt64{Int64: jobID, Valid: true}, MediaType: "movie", MediaID: 7,
		Kind: "place", PlaceMode: "link", Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: now.Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
}

// A failed download is cleaned up only when no generation of it was ever
// read by an import: an earlier generation's files may be all that is left.
func TestAFailedDownloadAnImportReadIsNotCleanedUp(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	first := create(t, st, New{
		ClientID: 1, DownloadID: "ABC", Generation: gen1, Origin: domain.DownloadJobOriginExternal,
		MediaType: domain.MediaTypeMovie, State: domain.DownloadJobCompleted, AddedAt: now,
	})
	second := create(t, st, New{
		ClientID: 1, DownloadID: "ABC", Generation: gen2, Origin: domain.DownloadJobOriginExternal,
		MediaType: domain.MediaTypeMovie, State: domain.DownloadJobFailed, AddedAt: now,
	})
	other := create(t, st, New{
		ClientID: 1, DownloadID: "XYZ", Generation: gen2, Origin: domain.DownloadJobOriginExternal,
		MediaType: domain.MediaTypeMovie, State: domain.DownloadJobFailed, AddedAt: now,
	})
	addFileOp(t, st, first.ID, "g1")
	if _, err := TransitionDurable(ctx, st, second.ID, domain.DownloadJobFailedCleanup, gen2, now); !errors.Is(err, ErrImportedFrom) {
		t.Fatalf("cleanup of a download an import read: %v, want ErrImportedFrom", err)
	}
	if j := step(t, st, other.ID, domain.DownloadJobFailedCleanup, gen2); j.Removal != string(domain.DownloadJobRemovalFailed) {
		t.Fatalf("cleanup of an untouched failed download: %+v", j)
	}
}

// A job an import has touched does not go back to downloading: its files
// are what the import read.
func TestAJobAnImportTouchedDoesNotResumeDownloading(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	blocked := func(id string) sqlc.DownloadJob {
		j := create(t, st, New{
			ClientID: 1, DownloadID: id, Generation: gen1, Origin: domain.DownloadJobOriginExternal,
			MediaType: domain.MediaTypeMovie, State: domain.DownloadJobCompleted, AddedAt: now,
		})
		return step(t, st, j.ID, domain.DownloadJobImportFailed, gen1)
	}
	touched, untouched := blocked("A"), blocked("B")
	addFileOp(t, st, touched.ID, "g1")
	if _, err := TransitionDurable(ctx, st, touched.ID, domain.DownloadJobClientResumed, gen1, now); !errors.Is(err, ErrImportedFrom) {
		t.Fatalf("resuming a job an import touched: %v, want ErrImportedFrom", err)
	}
	if j := step(t, st, untouched.ID, domain.DownloadJobClientResumed, gen1); j.State != string(domain.DownloadJobDownloading) {
		t.Fatalf("resumed %+v", j)
	}
}

// Live jobs are the ones the queue shows: every job not finished.
func TestLiveListsJobsUntilTheyFinish(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	j := step(t, st, create(t, st, grab("ABC")).ID, domain.DownloadJobListed, gen1)
	live, err := Live(ctx, st.ReadQueries())
	if err != nil || len(live) != 1 || live[0].ID != j.ID {
		t.Fatalf("live jobs %+v, %v", live, err)
	}
	step(t, st, j.ID, domain.DownloadJobVanish, "")
	if live, err := Live(ctx, st.ReadQueries()); err != nil || len(live) != 0 {
		t.Fatalf("live jobs after the item vanished: %+v, %v", live, err)
	}
}

// Find maps what the client lists to a job: the job of the generation it
// reports, else the open job still waiting for one, else the newest live
// job of unknown generation, which is matched but never bound (an import
// from before generations were recorded). A job of another generation is
// not the item.
func TestFindMatchesTheItemTheClientListsNow(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	q := st.ReadQueries()
	find := func(downloadID, generation string) (sqlc.DownloadJob, error) {
		return Find(ctx, q, 1, downloadID, generation)
	}
	if _, err := find("ABC", gen1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("nothing tracked: %v, want sql.ErrNoRows", err)
	}
	unbound := create(t, st, grab("ABC"))
	if j, err := find("abc", gen1); err != nil || j.ID != unbound.ID {
		t.Fatalf("the open grab takes the reported generation: %+v, %v", j, err)
	}
	bound := step(t, st, unbound.ID, domain.DownloadJobListed, gen1)
	if j, err := find("ABC", gen1); err != nil || j.ID != bound.ID {
		t.Fatalf("the bound generation: %+v, %v", j, err)
	}
	if _, err := find("ABC", gen2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("another generation: %v, want sql.ErrNoRows", err)
	}
	if _, err := find("ABC", ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("no generation reported, only a bound job: %v, want sql.ErrNoRows", err)
	}

	legacy := insertLegacy(t, st, "OLD")
	for _, g := range []string{gen1, ""} {
		j, err := find("OLD", g)
		if err != nil || j.ID != legacy {
			t.Fatalf("a legacy import, %q reported: %+v, %v", g, j, err)
		}
		if j.Generation != "" {
			t.Fatalf("finding a legacy import bound it: %+v", j)
		}
	}
	// A new grab of the same ID is the open job, and comes first.
	grabbed := create(t, st, grab("OLD"))
	if j, err := find("OLD", gen1); err != nil || j.ID != grabbed.ID {
		t.Fatalf("a new grab beside a legacy import: %+v, %v", j, err)
	}

	// A job the user ignored before the client named a generation is still
	// the item's, with none or with the one it names later: the item does
	// not come back as a new job.
	queued := create(t, st, grab("NZB"))
	ignored := step(t, st, queued.ID, domain.DownloadJobIgnore, "")
	for _, g := range []string{"", gen1} {
		if j, err := find("NZB", g); err != nil || j.ID != ignored.ID || j.Generation != "" {
			t.Fatalf("an ignored unbound job, %q reported: %+v, %v", g, j, err)
		}
	}
	// A new grab of the ID is the open job, and comes first.
	regrab := create(t, st, grab("NZB"))
	if j, err := find("NZB", gen1); err != nil || j.ID != regrab.ID {
		t.Fatalf("a new grab beside an ignored job: %+v, %v", j, err)
	}
}

// insertLegacy inserts an import from before download jobs, as migration
// 015 converts one: imported, generation unknown.
func insertLegacy(t *testing.T, st *store.Store, downloadID string) int64 {
	t.Helper()
	res, err := st.WriterDB().ExecContext(context.Background(), `INSERT INTO download_jobs
		(client_id, download_id, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (1, ?, 'grab', 'movie', 7, 'imported', '', '', '')`, downloadID)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Details change what a job shows, never where it is in its lifecycle.
func TestSetDetailsKeepsTheLifecycle(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	j := step(t, st, create(t, st, grab("ABC")).ID, domain.DownloadJobListed, gen1)
	d := DetailsOf(j)
	d.Title = "Arrival.2016.2160p"
	d.Messages = []domain.TrackedDownloadStatusMessage{{Title: "Import blocked", Messages: []string{"why"}}}
	got, err := SetDetails(ctx, st.WriteQueries(), j.ID, d, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReleaseTitle != d.Title || got.State != j.State || got.Generation != j.Generation || got.Removal != j.Removal {
		t.Fatalf("after details: %+v", got)
	}
	if back := DetailsOf(got); len(back.Messages) != 1 || back.Messages[0].Messages[0] != "why" {
		t.Fatalf("messages read back as %+v", back.Messages)
	}
}

// Imported downloads of unknown generation on clients that remove completed
// downloads are the ones Telecine keeps that the user would expect removed.
func TestCountKeptUnknownGeneration(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO download_clients (id, kind, name, remove_completed_downloads)
		VALUES (1, 'qbittorrent', 'qbit', 1), (2, 'sabnzbd', 'sab', 0)`); err != nil {
		t.Fatal(err)
	}
	insertLegacy(t, st, "A")
	insertLegacy(t, st, "B")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET client_id = 2 WHERE download_id = 'B'`); err != nil {
		t.Fatal(err)
	}
	create(t, st, grab("C"))
	if n, err := CountKeptUnknownGeneration(ctx, st.ReadQueries()); err != nil || n != 1 {
		t.Fatalf("kept = %d, %v; want 1", n, err)
	}
}

// A transition whose commit fails returns no job: what the transaction
// read is not on disk.
func TestADurableTransitionWhoseCommitFailsReturnsNoJob(t *testing.T) {
	st := openStore(t)
	j := create(t, st, grab("ABC"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st.SetCommitHook(cancel)
	got, err := TransitionDurable(ctx, st, j.ID, domain.DownloadJobListed, gen1, now)
	st.SetCommitHook(nil)
	if err == nil {
		t.Fatal("the commit did not fail")
	}
	if got != (sqlc.DownloadJob{}) {
		t.Fatalf("a failed commit returned %+v", got)
	}
	stored, err := st.ReadQueries().GetDownloadJob(context.Background(), j.ID)
	if err != nil || stored.State != string(domain.DownloadJobGrabbed) || stored.Generation != "" {
		t.Fatalf("stored job %+v, %v; want it unchanged", stored, err)
	}
}

// A recorded plan is evidence on its own: an import stopped before its
// first file operation still read the download.
func TestAPlanAloneKeepsAFailedOrBlockedDownload(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	plan := func(id int64) {
		t.Helper()
		if err := SetPlan(ctx, st.WriteQueries(), id, `{"videos":{"/dl/a.mkv":[1]}}`, now); err != nil {
			t.Fatal(err)
		}
	}
	first := create(t, st, New{
		ClientID: 1, DownloadID: "ABC", Generation: gen1, Origin: domain.DownloadJobOriginExternal,
		MediaType: domain.MediaTypeMovie, State: domain.DownloadJobCompleted, AddedAt: now,
	})
	failed := create(t, st, New{
		ClientID: 1, DownloadID: "ABC", Generation: gen2, Origin: domain.DownloadJobOriginExternal,
		MediaType: domain.MediaTypeMovie, State: domain.DownloadJobFailed, AddedAt: now,
	})
	plan(first.ID)
	if _, err := TransitionDurable(ctx, st, failed.ID, domain.DownloadJobFailedCleanup, gen2, now); !errors.Is(err, ErrImportedFrom) {
		t.Fatalf("cleanup of a download whose import recorded a plan: %v, want ErrImportedFrom", err)
	}
	blocked := create(t, st, New{
		ClientID: 1, DownloadID: "B", Generation: gen1, Origin: domain.DownloadJobOriginExternal,
		MediaType: domain.MediaTypeMovie, State: domain.DownloadJobCompleted, AddedAt: now,
	})
	blocked = step(t, st, blocked.ID, domain.DownloadJobImportFailed, gen1)
	plan(blocked.ID)
	if _, err := TransitionDurable(ctx, st, blocked.ID, domain.DownloadJobClientResumed, gen1, now); !errors.Is(err, ErrImportedFrom) {
		t.Fatalf("resuming a job whose import recorded a plan: %v, want ErrImportedFrom", err)
	}
	if got, err := st.ReadQueries().GetDownloadJob(ctx, blocked.ID); err != nil || got.State != string(domain.DownloadJobImportBlocked) {
		t.Fatalf("job after the refused resume: %+v, %v; want it still import_blocked", got, err)
	}
}

// A job that failed before the client named a generation is the item's
// only while it still names none.
func TestAFailedUnboundJobIsNotTheItemOnceItHasAGeneration(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	failed := create(t, st, New{
		ClientID: 1, DownloadID: "NZB", Origin: domain.DownloadJobOriginExternal,
		MediaType: domain.MediaTypeMovie, State: domain.DownloadJobFailed, AddedAt: now,
	})
	if j, err := Find(ctx, st.ReadQueries(), 1, "NZB", ""); err != nil || j.ID != failed.ID {
		t.Fatalf("no generation: %+v, %v; want the failed job", j, err)
	}
	if _, err := Find(ctx, st.ReadQueries(), 1, "NZB", gen1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a known generation matched the failed unbound job: %v", err)
	}
	// A legacy import from before the failed job is not the item either:
	// the item gets its own job.
	legacy := insertLegacy(t, st, "OLD")
	create(t, st, New{
		ClientID: 1, DownloadID: "OLD", Origin: domain.DownloadJobOriginExternal,
		MediaType: domain.MediaTypeMovie, State: domain.DownloadJobFailed, AddedAt: now,
	})
	if j, err := Find(ctx, st.ReadQueries(), 1, "OLD", gen1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a known generation past a newer failed job matched %+v (legacy import %d), %v; want no job", j, legacy, err)
	}
	// With no failed job after it, the legacy import still matches.
	alone := insertLegacy(t, st, "LEGACY")
	if j, err := Find(ctx, st.ReadQueries(), 1, "LEGACY", gen1); err != nil || j.ID != alone {
		t.Fatalf("a known generation beside a legacy import: %+v, %v; want the legacy import", j, err)
	}
}

// Live jobs come oldest first by the time they were added, whatever the
// fractional digits of that time.
func TestLiveJobsAreOldestFirstAcrossFractionalSeconds(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	later := grab("LATER")
	later.AddedAt = now.Add(100 * time.Millisecond)
	first := create(t, st, later)
	earlier := grab("EARLIER")
	earlier.AddedAt = now
	second := create(t, st, earlier)
	live, err := Live(ctx, st.ReadQueries())
	if err != nil || len(live) != 2 || live[0].ID != second.ID || live[1].ID != first.ID {
		t.Fatalf("live jobs %+v, %v; want %q added at the whole second first", live, err, "EARLIER")
	}
}

// A disabled client's downloads are not counted as kept: it is not
// polled, so nothing it lists could clear them.
func TestCountKeptUnknownGenerationLeavesOutDisabledClients(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO download_clients (id, kind, name, remove_completed_downloads, enabled)
		VALUES (1, 'qbittorrent', 'qbit', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	insertLegacy(t, st, "A")
	if n, err := CountKeptUnknownGeneration(ctx, st.ReadQueries()); err != nil || n != 0 {
		t.Fatalf("kept = %d, %v; want 0 for a disabled client", n, err)
	}
}

// A job's facts say whether an import of it committed, which its recorded
// import time shows whatever state it moved on to.
func TestFactsSayWhetherAJobImported(t *testing.T) {
	for _, tc := range []struct {
		importedAt sql.NullString
		want       bool
	}{
		{sql.NullString{String: "2026-12-17T00:00:00Z", Valid: true}, true},
		{sql.NullString{}, false},
	} {
		job := sqlc.DownloadJob{State: string(domain.DownloadJobRemovalAuthorised), Removal: string(domain.DownloadJobRemovalUser), ImportedAt: tc.importedAt}
		if got := Facts(job).Imported; got != tc.want {
			t.Errorf("Facts(imported_at %+v).Imported = %v; want %v", tc.importedAt, got, tc.want)
		}
	}
}
