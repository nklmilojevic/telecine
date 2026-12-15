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
