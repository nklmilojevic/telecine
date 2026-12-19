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
// stays retired. Each job's wire ID is stored once (migration 026), so a
// candidate is looked up by index, not by hashing every job ever made. Jobs
// made before IDs were stored are all given theirs in one call before any
// new job is (Create does so before it inserts).
func AssignQueueIDs(ctx context.Context, q *sqlc.Queries) error {
	// Each job's wire ID is computed once and stored (it depends only on
	// the job's client and download ID), so a candidate is looked up by it.
	unwired, err := q.ListDownloadJobsWithoutWireID(ctx)
	if err != nil {
		return fmt.Errorf("list download jobs without a wire ID: %w", err)
	}
	for _, j := range unwired {
		if err := q.SetDownloadJobWireID(ctx, sqlc.SetDownloadJobWireIDParams{
			WireID: sql.NullInt64{Int64: QueueIDFor(j.ClientID, j.DownloadID), Valid: true}, ID: j.ID,
		}); err != nil {
			return fmt.Errorf("set the wire ID of download job %d: %w", j.ID, err)
		}
	}
	missing, err := q.ListDownloadJobsWithoutQueueID(ctx)
	if err != nil {
		return fmt.Errorf("list download jobs without a queue ID: %w", err)
	}
	// free reports whether id may be given to the job jobID, whose wire ID
	// is wire: no job holds it, and it is no job's wire ID but wire, of the
	// one download jobID is of, with jobID its oldest live job (or none of
	// them live).
	free := func(id, jobID, wire int64) (bool, error) {
		sharing, err := q.ListDownloadJobsByWireID(ctx, sql.NullInt64{Int64: id, Valid: true})
		if err != nil {
			return false, fmt.Errorf("look up the jobs of wire ID %d: %w", id, err)
		}
		if len(sharing) > 0 {
			if id != wire {
				return false, nil
			}
			var owner int64
			for _, k := range sharing {
				if k.ClientID != sharing[0].ClientID || k.DownloadID != sharing[0].DownloadID {
					// Jobs of two downloads: retired.
					return false, nil
				}
				switch domain.DownloadJobState(k.State) {
				case domain.DownloadJobRemoved, domain.DownloadJobIgnored, domain.DownloadJobGone:
				default:
					if owner == 0 {
						owner = k.ID
					}
				}
			}
			if owner != 0 && owner != jobID {
				return false, nil
			}
		}
		taken, err := q.DownloadJobQueueIDTaken(ctx, sql.NullInt64{Int64: id, Valid: true})
		if err != nil {
			return false, fmt.Errorf("look up queue ID %d: %w", id, err)
		}
		return !taken, nil
	}
	for _, j := range missing {
		wire := QueueIDFor(j.ClientID, j.DownloadID)
		id := wire
		ok, err := free(id, j.ID, wire)
		if err != nil {
			return err
		}
		if !ok {
			id = preferredQueueID(j.ID, j.ClientID, j.DownloadID, j.FirstID)
			for range maxQueueID {
				if ok, err = free(id, j.ID, wire); err != nil {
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
