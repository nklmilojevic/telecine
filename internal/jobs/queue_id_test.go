package jobs

import (
	"context"
	"fmt"
	"testing"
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
// preferred IDs, oldest first: of two whose preferred IDs collide the
// older keeps it and the later gets the next free one. A job created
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
	if got := queueIDs[older+"#1"]; got != preferred {
		t.Errorf("older job's queue ID %d, want its preferred %d", got, preferred)
	}
	if got := queueIDs[later+"#2"]; got != preferred%maxQueueID+1 {
		t.Errorf("colliding later job's queue ID %d, want the next free %d", got, preferred%maxQueueID+1)
	}
	if got, want := reused.QueueID.Int64, QueueIDFor(1, fmt.Sprintf("%s#%d", older, reused.ID)); got != want {
		t.Errorf("reused download's job has queue ID %d, want its own %d", got, want)
	}
}
