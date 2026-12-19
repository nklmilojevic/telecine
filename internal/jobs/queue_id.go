package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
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
// and a request for a wire ID reached the oldest live job that had it. So
// a wire ID is given only as that queue resolved it:
//   - one that jobs of two downloads share (their hashes collide) is
//     retired, given to none of them nor to any job made later, so a
//     request a client cached for it reaches no job;
//   - one the generations of one reused download share goes to the oldest
//     of them still live, which the old queue reached by it, or, none
//     live, to the first of them it is free for.
//
// A job that does not get its wire ID gets its preferred ID, or the next
// one after it that no job holds and that is no job's wire ID. Jobs are
// never deleted and their download IDs never change, so what is retired
// stays retired. Jobs made before IDs were stored are all given theirs in
// one call before any new job is (Create does so before it inserts).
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
	type wire struct {
		clientID   int64
		downloadID string
		shared     bool  // by jobs of two downloads: retired
		owner      int64 // the oldest live job of the one download, or 0
	}
	wires := make(map[int64]*wire, len(keys))
	wireOf := make(map[int64]int64, len(keys))
	for _, k := range keys {
		id := QueueIDFor(k.ClientID, k.DownloadID)
		wireOf[k.ID] = id
		w, ok := wires[id]
		if !ok {
			w = &wire{clientID: k.ClientID, downloadID: k.DownloadID}
			wires[id] = w
		}
		if w.clientID != k.ClientID || w.downloadID != k.DownloadID {
			w.shared = true
		}
		switch domain.DownloadJobState(k.State) {
		case domain.DownloadJobRemoved, domain.DownloadJobIgnored, domain.DownloadJobGone:
		default:
			if w.owner == 0 {
				w.owner = k.ID
			}
		}
	}
	// free reports whether id may be given to the job jobID: no job holds
	// it, and it is no job's wire ID but jobID's own, which the old queue
	// resolved to jobID.
	free := func(id, jobID int64) (bool, error) {
		if w, ok := wires[id]; ok && (w.shared || wireOf[jobID] != id || w.owner != 0 && w.owner != jobID) {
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
