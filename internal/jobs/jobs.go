// Package jobs persists download jobs: one row per client item behind a
// download ID, the single record of where a download is in its lifecycle.
// domain.DownloadJobFacts.Next decides every change of state; this package
// is the only code that writes one, as a compare-and-set on what it read.
package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrStale means the job changed after it was read: another writer moved it
// first. Nothing was written; the caller reads the job again next time.
var ErrStale = errors.New("download job changed since it was read")

// ErrImportedFrom means an import read the download's files, so they may be
// the only copy of what it did not finish: a failed download is not cleaned
// up and a blocked one does not go back to downloading.
var ErrImportedFrom = errors.New("an import read this download's files")

// New is a job as it starts.
type New struct {
	ClientID   int64
	DownloadID string
	// Generation is "" until the client names its item.
	Generation   string
	Origin       domain.DownloadJobOrigin
	MediaType    domain.MediaType
	MovieID      int64 // 0 when unknown
	SeriesID     int64 // 0 when unknown
	EpisodeIDs   []int64
	SeasonNumber *int
	ReleaseTitle string
	Protocol     domain.Protocol
	Indexer      string
	QualityJSON  string
	Size         int64
	OutputPath   string
	GrabJSON     string
	State        domain.DownloadJobState
	AddedAt      time.Time
}

// NormalizeDownloadID is a download ID as jobs store and compare it.
func NormalizeDownloadID(id string) string { return strings.ToUpper(strings.TrimSpace(id)) }

// Create inserts a job in its starting state, which must be one its origin
// can see the item in.
func Create(ctx context.Context, q *sqlc.Queries, n New, now time.Time) (sqlc.DownloadJob, error) {
	downloadID := NormalizeDownloadID(n.DownloadID)
	if n.ClientID <= 0 || downloadID == "" {
		return sqlc.DownloadJob{}, fmt.Errorf("a download job needs a client and a download ID, got %d %q", n.ClientID, n.DownloadID)
	}
	if err := domain.ValidDownloadJobStart(n.Origin, n.State, n.Generation); err != nil {
		return sqlc.DownloadJob{}, err
	}
	episodes := n.EpisodeIDs
	if episodes == nil {
		episodes = []int64{}
	}
	episodeJSON, err := json.Marshal(episodes)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("encode episode ids: %w", err)
	}
	grabJSON := n.GrabJSON
	if grabJSON == "" {
		grabJSON = "{}"
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	job, err := q.CreateDownloadJob(ctx, sqlc.CreateDownloadJobParams{
		ClientID: n.ClientID, DownloadID: downloadID, Generation: n.Generation,
		Origin: string(n.Origin), MediaType: string(n.MediaType),
		MovieID: optionalID(n.MovieID), SeriesID: optionalID(n.SeriesID),
		EpisodeIds: string(episodeJSON), SeasonNumber: optionalInt(n.SeasonNumber),
		ReleaseTitle: n.ReleaseTitle, Protocol: string(n.Protocol), Indexer: n.Indexer,
		QualityJson: n.QualityJSON, Size: n.Size, OutputPath: n.OutputPath, GrabJson: grabJSON,
		State: string(n.State), AddedAt: n.AddedAt.UTC().Format(time.RFC3339Nano), CreatedAt: stamp, UpdatedAt: stamp,
	})
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("create download job for %q: %w", downloadID, err)
	}
	return job, nil
}

// Facts are the parts of a job its transitions decide on.
func Facts(j sqlc.DownloadJob) domain.DownloadJobFacts {
	return domain.DownloadJobFacts{
		State: domain.DownloadJobState(j.State), Generation: j.Generation, Removal: domain.DownloadJobRemoval(j.Removal),
	}
}

// Transition applies ev to job id inside q's transaction: the commit of a
// file journal group, for an import's commit. observed is the generation
// the client reports for the item now, "" when it reports none.
func Transition(ctx context.Context, q *sqlc.Queries, id int64, ev domain.DownloadJobEvent, observed string, now time.Time) (sqlc.DownloadJob, error) {
	job, err := q.GetDownloadJob(ctx, id)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("read download job %d: %w", id, err)
	}
	return apply(ctx, q, job, ev, observed, now)
}

// TransitionDurable applies ev to job id in a transaction of its own that
// is on disk when it returns.
func TransitionDurable(ctx context.Context, st *store.Store, id int64, ev domain.DownloadJobEvent, observed string, now time.Time) (sqlc.DownloadJob, error) {
	var out sqlc.DownloadJob
	err := st.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		var err error
		out, err = Transition(ctx, q, id, ev, observed, now)
		return err
	})
	return out, err
}

// apply writes what the machine decides for job as read. The update is a
// compare-and-set on the state, generation and removal it was read with.
func apply(ctx context.Context, q *sqlc.Queries, job sqlc.DownloadJob, ev domain.DownloadJobEvent, observed string, now time.Time) (sqlc.DownloadJob, error) {
	next, err := Facts(job).Next(ev, observed)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("download job %d: %w", job.ID, err)
	}
	if err := checkFiles(ctx, q, job, ev); err != nil {
		return sqlc.DownloadJob{}, err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	params := sqlc.TransitionDownloadJobParams{
		ToState: string(next.State), ToGeneration: next.Generation, ToRemoval: string(next.Removal), UpdatedAt: stamp,
		ID: job.ID, FromState: job.State, FromGeneration: job.Generation, FromRemoval: job.Removal,
	}
	switch next.State {
	case domain.DownloadJobImported:
		params.ImportedAt = sql.NullString{String: stamp, Valid: true}
	case domain.DownloadJobRemoved:
		params.RemovedAt = sql.NullString{String: stamp, Valid: true}
	}
	n, err := q.TransitionDownloadJob(ctx, params)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("download job %d on %s: %w", job.ID, ev, err)
	}
	if n == 0 {
		return sqlc.DownloadJob{}, fmt.Errorf("download job %d on %s: %w", job.ID, ev, ErrStale)
	}
	return q.GetDownloadJob(ctx, job.ID)
}

// checkFiles refuses the events that would let a download's files go,
// or treat them as still downloading, once an import has read them.
func checkFiles(ctx context.Context, q *sqlc.Queries, job sqlc.DownloadJob, ev domain.DownloadJobEvent) error {
	var read bool
	var err error
	switch ev {
	case domain.DownloadJobFailedCleanup:
		// Any generation counts: a reused ID's earlier import may have
		// left its only copy in the files the client would delete.
		read, err = q.DownloadHasFileOps(ctx, sqlc.DownloadHasFileOpsParams{ClientID: job.ClientID, DownloadID: job.DownloadID})
	case domain.DownloadJobClientResumed:
		read, err = q.DownloadJobHasFileOps(ctx, sql.NullInt64{Int64: job.ID, Valid: true})
	default:
		return nil
	}
	if err != nil {
		return fmt.Errorf("download job %d: check file operations: %w", job.ID, err)
	}
	if read {
		return fmt.Errorf("download job %d on %s: %w", job.ID, ev, ErrImportedFrom)
	}
	return nil
}

// Live lists the jobs the queue shows: every job not finished, oldest first.
func Live(ctx context.Context, q *sqlc.Queries) ([]sqlc.DownloadJob, error) {
	return q.ListLiveDownloadJobs(ctx)
}

func optionalID(id int64) sql.NullInt64 {
	return sql.NullInt64{Int64: id, Valid: id > 0}
}

func optionalInt(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}
