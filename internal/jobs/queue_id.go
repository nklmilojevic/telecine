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

// AssignQueueIDs gives every job without a queue ID one, oldest first. A
// queue ID is never given twice, so one shown for a job that ended never
// comes to name another, and a later job whose preferred ID collides with
// it still has an ID of its own to be removed by.
//
// The jobs without one are those made before queue IDs were stored, all
// given theirs in one call before any new job is (Create does so before it
// inserts), or a job just created. Before IDs were stored each was shown
// under its preferred ID, and one two jobs shared named neither. So every
// such ID is reserved first: a job whose preferred ID is its own alone
// keeps it, and a job displaced (its ID shared with another, or already
// given) gets the next ID that is neither given nor reserved. An ID that
// was shared goes to none of its jobs, so a request naming it still
// reaches no job, and an ID shown for another job is never given to a
// displaced one.
func AssignQueueIDs(ctx context.Context, q *sqlc.Queries) error {
	missing, err := q.ListDownloadJobsWithoutQueueID(ctx)
	if err != nil {
		return fmt.Errorf("list download jobs without a queue ID: %w", err)
	}
	preferred := make([]int64, len(missing))
	shownFor := make(map[int64]int, len(missing))
	for i, j := range missing {
		preferred[i] = preferredQueueID(j.ID, j.ClientID, j.DownloadID, j.FirstID)
		shownFor[preferred[i]]++
	}
	taken := func(id int64) (bool, error) {
		taken, err := q.DownloadJobQueueIDTaken(ctx, sql.NullInt64{Int64: id, Valid: true})
		if err != nil {
			return false, fmt.Errorf("look up queue ID %d: %w", id, err)
		}
		return taken, nil
	}
	set := func(jobID, id int64) error {
		if err := q.SetDownloadJobQueueID(ctx, sqlc.SetDownloadJobQueueIDParams{QueueID: sql.NullInt64{Int64: id, Valid: true}, ID: jobID}); err != nil {
			return fmt.Errorf("set the queue ID of download job %d: %w", jobID, err)
		}
		return nil
	}
	var displaced []int
	for i, j := range missing {
		if shownFor[preferred[i]] != 1 {
			displaced = append(displaced, i)
			continue
		}
		used, err := taken(preferred[i])
		if err != nil {
			return err
		}
		if used {
			displaced = append(displaced, i)
			continue
		}
		if err := set(j.ID, preferred[i]); err != nil {
			return err
		}
	}
	for _, i := range displaced {
		id := preferred[i]
		for range maxQueueID {
			id = id%maxQueueID + 1
			if shownFor[id] > 0 {
				continue
			}
			used, err := taken(id)
			if err != nil {
				return err
			}
			if !used {
				break
			}
		}
		if err := set(missing[i].ID, id); err != nil {
			return err
		}
	}
	return nil
}
