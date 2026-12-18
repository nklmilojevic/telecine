package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// maxQueueID is the largest queue ID: the queue's wire format takes a
// positive 32-bit integer.
const maxQueueID = 0x7fffffff

// QueueIDFor is the preferred queue ID of downloadID on client clientID: a
// positive 31-bit hash of the two, stable for the download.
func QueueIDFor(clientID int64, downloadID string) int64 {
	h := fnv.New32a()
	_, _ = fmt.Fprintf(h, "%d:%s", clientID, strings.ToUpper(strings.TrimSpace(downloadID)))
	id := int64(h.Sum32() & maxQueueID)
	if id == 0 {
		return 1
	}
	return id
}

// preferredQueueID is the queue ID a job would have by its download alone:
// the download's for the first job ever made for it, and one of its own
// for a later job of the same ID (the client reused it).
func preferredQueueID(id, clientID int64, downloadID string, firstID int64) int64 {
	if firstID == id {
		return QueueIDFor(clientID, downloadID)
	}
	return QueueIDFor(clientID, fmt.Sprintf("%s#%d", downloadID, id))
}

// AssignQueueIDs gives every job without a queue ID one, oldest first: its
// preferred ID, or, when another job ever made holds that, the next free
// one after it. A queue ID is never given twice, so one shown for a job
// that ended never comes to name another, and a later job whose preferred
// ID collides with it still has an ID of its own to be removed by. Run
// before any job is given an ID, so the jobs made before queue IDs were
// stored keep the IDs they were shown under.
func AssignQueueIDs(ctx context.Context, q *sqlc.Queries) error {
	missing, err := q.ListDownloadJobsWithoutQueueID(ctx)
	if err != nil {
		return fmt.Errorf("list download jobs without a queue ID: %w", err)
	}
	for _, j := range missing {
		id := preferredQueueID(j.ID, j.ClientID, j.DownloadID, j.FirstID)
		for range maxQueueID {
			taken, err := q.DownloadJobQueueIDTaken(ctx, sql.NullInt64{Int64: id, Valid: true})
			if err != nil {
				return fmt.Errorf("look up queue ID %d: %w", id, err)
			}
			if !taken {
				break
			}
			id = id%maxQueueID + 1
		}
		if err := q.SetDownloadJobQueueID(ctx, sqlc.SetDownloadJobQueueIDParams{QueueID: sql.NullInt64{Int64: id, Valid: true}, ID: j.ID}); err != nil {
			return fmt.Errorf("set the queue ID of download job %d: %w", j.ID, err)
		}
	}
	return nil
}
