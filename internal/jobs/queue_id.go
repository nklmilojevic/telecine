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
// Before queue IDs were stored (v0.4.0), every job was shown under its
// wire ID, QueueIDFor of its client and download ID, with no job suffix,
// whatever generation of a reused download ID it was. So no job is ever
// given another job's wire ID: a job keeps its own wire ID when no other
// job ever made has it and no job holds it, and otherwise gets its
// preferred ID or the next one after it that no job holds and that is no
// job's wire ID. A wire ID two jobs share (a reused download ID, or two
// whose hashes collide) is retired: it goes to neither, nor to any job made
// later, so a request a client cached for it reaches no job. Jobs are never
// deleted and their download IDs never change, so what is retired stays
// retired. Jobs made before IDs were stored are all given theirs in one
// call before any new job is (Create does so before it inserts).
func AssignQueueIDs(ctx context.Context, q *sqlc.Queries) error {
	missing, err := q.ListDownloadJobsWithoutQueueID(ctx)
	if err != nil {
		return fmt.Errorf("list download jobs without a queue ID: %w", err)
	}
	if len(missing) == 0 {
		return nil
	}
	keys, err := q.ListDownloadJobWireKeys(ctx)
	if err != nil {
		return fmt.Errorf("list download job wire IDs: %w", err)
	}
	wireOf := make(map[int64]int64, len(keys))
	wired := make(map[int64]int, len(keys))
	for _, k := range keys {
		wireOf[k.ID] = QueueIDFor(k.ClientID, k.DownloadID)
		wired[wireOf[k.ID]]++
	}
	// free reports whether id may be given to the job jobID: no job holds
	// it, and it is the wire ID of no other job.
	free := func(id, jobID int64) (bool, error) {
		if others := wired[id]; others > 1 || others == 1 && wireOf[jobID] != id {
			return false, nil
		}
		taken, err := q.DownloadJobQueueIDTaken(ctx, sql.NullInt64{Int64: id, Valid: true})
		if err != nil {
			return false, fmt.Errorf("look up queue ID %d: %w", id, err)
		}
		return !taken, nil
	}
	for _, j := range missing {
		id := wireOf[j.ID]
		ok, err := free(id, j.ID)
		if err != nil {
			return err
		}
		if !ok {
			id = preferredQueueID(j.ID, j.ClientID, j.DownloadID, j.FirstID)
			for range maxQueueID {
				if ok, err = free(id, j.ID); err != nil {
					return err
				} else if ok {
					break
				}
				id = id%maxQueueID + 1
			}
		}
		if err := q.SetDownloadJobQueueID(ctx, sqlc.SetDownloadJobQueueIDParams{QueueID: sql.NullInt64{Int64: id, Valid: true}, ID: j.ID}); err != nil {
			return fmt.Errorf("set the queue ID of download job %d: %w", j.ID, err)
		}
	}
	return nil
}
