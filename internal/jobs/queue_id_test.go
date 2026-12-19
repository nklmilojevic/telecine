package jobs

import (
	"context"
	"fmt"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// collidingDownloadIDs are two download IDs of client 1 whose preferred
// queue IDs are the same.
func collidingDownloadIDs() (string, string) {
	seen := map[int64]string{}
	for i := 0; ; i++ {
		id := fmt.Sprintf("H%08d", i)
		q := QueueIDFor(1, id)
		if prior, ok := seen[q]; ok {
			return prior, id
		}
		seen[q] = id
	}
}

// Jobs without a queue ID, as made before IDs were stored, get their
// preferred IDs, oldest first. Two whose preferred IDs collide were shown
// under an ID that named neither: neither gets it, and each gets the next
// free one after it, the older first. A job created
// afterwards never takes an ID already given, and a later job of a reused
// download ID has one of its own.
func TestQueueIDsAreKeptOldestFirstAndNeverGivenTwice(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	older, later := collidingDownloadIDs()
	for _, id := range []string{older, later} {
		if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs (client_id, download_id, client_download_id, generation, origin, media_type,
			movie_id, state, added_at, created_at, updated_at) VALUES (1, ?, ?, '', 'grab', 'movie', 7, 'gone', ?, ?, ?)`,
			id, id, now.Format("2006-01-02T15:04:05Z"), now.Format("2006-01-02T15:04:05Z"), now.Format("2006-01-02T15:04:05Z")); err != nil {
			t.Fatal(err)
		}
	}
	reused := create(t, st, grab(older))
	queueIDs := map[string]int64{}
	rows, err := st.ReaderDB().QueryContext(ctx, `SELECT download_id, id, queue_id FROM download_jobs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	seen := map[int64]bool{}
	for rows.Next() {
		var downloadID string
		var id, queueID int64
		if err := rows.Scan(&downloadID, &id, &queueID); err != nil {
			t.Fatal(err)
		}
		if seen[queueID] {
			t.Fatalf("queue ID %d given twice", queueID)
		}
		seen[queueID] = true
		queueIDs[fmt.Sprintf("%s#%d", downloadID, id)] = queueID
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	preferred := QueueIDFor(1, older)
	if got := queueIDs[older+"#1"]; got != preferred%maxQueueID+1 {
		t.Errorf("colliding older job's queue ID %d, want the next free %d", got, preferred%maxQueueID+1)
	}
	if got := queueIDs[later+"#2"]; got != (preferred+1)%maxQueueID+1 {
		t.Errorf("colliding later job's queue ID %d, want the next free %d", got, (preferred+1)%maxQueueID+1)
	}
	if got, want := reused.QueueID.Int64, QueueIDFor(1, fmt.Sprintf("%s#%d", older, reused.ID)); got != want {
		t.Errorf("reused download's job has queue ID %d, want its own %d", got, want)
	}
}

// Queue IDs keep the values they were shown under before they were stored:
// the hash of the client and the trimmed, upper-cased download ID, and of
// "downloadID#jobID" for a later job of a reused ID. The values are those
// of the release before queue IDs were stored.
func TestTheQueueIDHashIsUnchanged(t *testing.T) {
	if got := QueueIDFor(3, " abc123def "); got != 182877439 {
		t.Errorf("QueueIDFor(3, abc123def) = %d, want 182877439", got)
	}
	if got := preferredQueueID(7, 3, "ABC123DEF", 2); got != 12723673 {
		t.Errorf("later job's preferred queue ID = %d, want 12723673", got)
	}
}

// Upgrade: two older live jobs were shown under the same preferred ID h,
// which named neither, and an ended job under h+1, its own. Each ID they
// were shown under is reserved before any is given: the ended job keeps
// h+1, and the live jobs displaced from h get IDs no request from before
// named, so neither a stale request for h nor one for the ended job's
// h+1 reaches a live job.
func TestQueueIDsShownBeforeTheUpgradeAreNotGivenToDisplacedJobs(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	// Found by search: the first two share client 1's preferred ID h, the
	// third's is h+1.
	first, second, next := "H00916628", "H01054066", "N1260449470"
	h := QueueIDFor(1, first)
	if QueueIDFor(1, second) != h || QueueIDFor(1, next) != h+1 {
		t.Fatalf("preferred IDs %d %d %d, want h, h and h+1", h, QueueIDFor(1, second), QueueIDFor(1, next))
	}
	stamp := now.Format("2006-01-02T15:04:05Z")
	for _, j := range []struct{ id, state string }{{first, "downloading"}, {second, "downloading"}, {next, "failed"}} {
		if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs (client_id, download_id, client_download_id, generation, origin, media_type,
			movie_id, state, added_at, created_at, updated_at) VALUES (1, ?, ?, '', 'grab', 'movie', 7, ?, ?, ?, ?)`,
			j.id, j.id, j.state, stamp, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	// A job created after the upgrade: the jobs from before get theirs
	// first.
	later := create(t, st, grab("LATER"))
	got := map[string]int64{}
	rows, err := st.ReaderDB().QueryContext(ctx, `SELECT download_id, queue_id FROM download_jobs`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	seen := map[int64]bool{}
	for rows.Next() {
		var downloadID string
		var queueID int64
		if err := rows.Scan(&downloadID, &queueID); err != nil {
			t.Fatal(err)
		}
		if seen[queueID] {
			t.Fatalf("queue ID %d given twice", queueID)
		}
		seen[queueID] = true
		got[downloadID] = queueID
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got[next] != h+1 {
		t.Errorf("ended job's queue ID %d, want the %d it was shown under", got[next], h+1)
	}
	for _, id := range []string{first, second} {
		if got[id] == h || got[id] == h+1 {
			t.Errorf("live job %s has queue ID %d, which a request from before the upgrade could name", id, got[id])
		}
	}
	if got["LATER"] != later.QueueID.Int64 || got["LATER"] != QueueIDFor(1, "LATER") {
		t.Errorf("new job's queue ID %d, want its preferred %d", got["LATER"], QueueIDFor(1, "LATER"))
	}
}

// A wire ID two jobs from before the upgrade shared stays retired after the
// backfill: a job made later whose own wire ID it is gets another, so a
// stale request for it reaches no job.
func TestASharedWireIDStaysRetiredForJobsMadeLater(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	// Found by search: all three are client 1's wire ID h.
	first, second, third := "H00916628", "H01054066", "N0580298105"
	h := QueueIDFor(1, first)
	if QueueIDFor(1, second) != h || QueueIDFor(1, third) != h {
		t.Fatalf("wire IDs %d %d %d, want h for all three", h, QueueIDFor(1, second), QueueIDFor(1, third))
	}
	stamp := now.Format("2006-01-02T15:04:05Z")
	for _, id := range []string{first, second} {
		if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs (client_id, download_id, client_download_id, generation, origin, media_type,
			movie_id, state, added_at, created_at, updated_at) VALUES (1, ?, ?, '', 'grab', 'movie', 7, 'downloading', ?, ?, ?)`,
			id, id, stamp, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	// The backfill runs on its own, before the later job.
	if err := st.WithTx(ctx, func(q *sqlc.Queries) error { return AssignQueueIDs(ctx, q) }); err != nil {
		t.Fatal(err)
	}
	later := create(t, st, grab(third))
	if later.QueueID.Int64 == h {
		t.Fatalf("the later job got the retired wire ID %d", h)
	}
	if got := queueIDHolders(t, st, h); len(got) != 0 {
		t.Fatalf("jobs %v hold the retired wire ID %d", got, h)
	}
}

// Upgrade from v0.4.0 with a reused download ID: the ended first job and
// the live later one were both shown under the download's unsuffixed wire
// ID, which the old queue resolved to the live one. The live job keeps it
// after the backfill, rather than the ended job, which a client's request
// for the live entry would then miss.
func TestAReusedDownloadIDsWireIDStaysWithItsLiveJobOnUpgrade(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	stamp := now.Format("2006-01-02T15:04:05Z")
	for _, state := range []string{"ignored", "downloading"} {
		if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs (client_id, download_id, client_download_id, generation, origin, media_type,
			movie_id, state, added_at, created_at, updated_at) VALUES (1, 'REUSED', 'REUSED', '', 'grab', 'movie', 7, ?, ?, ?, ?)`,
			state, stamp, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.WithTx(ctx, func(q *sqlc.Queries) error { return AssignQueueIDs(ctx, q) }); err != nil {
		t.Fatal(err)
	}
	wire := QueueIDFor(1, "REUSED")
	if got := queueIDHolders(t, st, wire); len(got) != 1 || got[0] != 2 {
		t.Fatalf("jobs %v hold the reused download's wire ID %d, want the live job 2 the old queue resolved it to", got, wire)
	}
}

// queueIDHolders are the jobs holding queue ID id.
func queueIDHolders(t *testing.T, st *store.Store, id int64) []int64 {
	t.Helper()
	rows, err := st.ReaderDB().QueryContext(context.Background(), `SELECT id FROM download_jobs WHERE queue_id = ?`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var jobID int64
		if err := rows.Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		out = append(out, jobID)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A job's wire ID is computed once and stored: a new job's queue ID is
// found from the stored wire IDs of its candidates, not by hashing every
// job ever made again. A wire ID stored for an old job is what a later
// allocation goes by, and only the new job's is computed.
func TestWireIDsAreComputedOncePerJob(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	old := create(t, st, grab("OLD"))
	var wire int64
	if err := st.ReaderDB().QueryRowContext(ctx, `SELECT wire_id FROM download_jobs WHERE id = ?`, old.ID).Scan(&wire); err != nil || wire != QueueIDFor(1, "OLD") {
		t.Fatalf("old job's wire ID %d, %v; want %d", wire, err, QueueIDFor(1, "OLD"))
	}
	// Stored as if another job's wire ID were NEW's own: a later
	// allocation reads it, rather than hashing OLD again.
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET wire_id = ? WHERE id = ?`, QueueIDFor(1, "NEW"), old.ID); err != nil {
		t.Fatal(err)
	}
	fresh := create(t, st, grab("NEW"))
	if fresh.QueueID.Int64 == QueueIDFor(1, "NEW") {
		t.Fatalf("new job got the wire ID %d another job's stored wire ID retires", fresh.QueueID.Int64)
	}
	if err := st.ReaderDB().QueryRowContext(ctx, `SELECT wire_id FROM download_jobs WHERE id = ?`, old.ID).Scan(&wire); err != nil || wire != QueueIDFor(1, "NEW") {
		t.Fatalf("old job's stored wire ID became %d, %v; want it left as stored", wire, err)
	}
}
