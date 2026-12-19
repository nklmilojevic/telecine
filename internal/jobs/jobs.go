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
	"reflect"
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
	// ClientDownloadID is the ID as the client spells it; DownloadID
	// trimmed when "".
	ClientDownloadID string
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
	clientID := strings.TrimSpace(n.ClientDownloadID)
	if clientID == "" {
		clientID = strings.TrimSpace(n.DownloadID)
	}
	// Jobs made before queue IDs were stored get theirs first, among
	// themselves, before this one is given its own.
	if err := AssignQueueIDs(ctx, q); err != nil {
		return sqlc.DownloadJob{}, err
	}
	job, err := q.CreateDownloadJob(ctx, sqlc.CreateDownloadJobParams{
		ClientID: n.ClientID, DownloadID: downloadID, ClientDownloadID: clientID, Generation: n.Generation,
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
	if err := AssignQueueIDs(ctx, q); err != nil {
		return sqlc.DownloadJob{}, err
	}
	return q.GetDownloadJob(ctx, job.ID)
}

// AdoptGrab makes the external job id, which a poll created for an item
// before its grab was recorded, the grab's job: its origin, target and
// grab details become n's. Its state, generation and removal are kept.
// A job an import has started on, or one of another movie or series, is
// not adopted: ok is false and nothing changes. The query compares only the
// movie and series; the caller checks a known episode set or season first
// (the scheduler's fillsGrabTarget), in the same transaction.
func AdoptGrab(ctx context.Context, q *sqlc.Queries, id int64, n New, now time.Time) (sqlc.DownloadJob, bool, error) {
	episodes := n.EpisodeIDs
	if episodes == nil {
		episodes = []int64{}
	}
	episodeJSON, err := json.Marshal(episodes)
	if err != nil {
		return sqlc.DownloadJob{}, false, fmt.Errorf("encode episode ids: %w", err)
	}
	grabJSON := n.GrabJSON
	if grabJSON == "" {
		grabJSON = "{}"
	}
	job, err := q.AdoptExternalDownloadJobAsGrab(ctx, sqlc.AdoptExternalDownloadJobAsGrabParams{
		MovieID: optionalID(n.MovieID), SeriesID: optionalID(n.SeriesID), EpisodeIds: string(episodeJSON),
		SeasonNumber: optionalInt(n.SeasonNumber), ReleaseTitle: n.ReleaseTitle, Indexer: n.Indexer,
		QualityJson: n.QualityJSON, GrabJson: grabJSON, UpdatedAt: now.UTC().Format(time.RFC3339Nano), ID: id,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return sqlc.DownloadJob{}, false, nil
	}
	if err != nil {
		return sqlc.DownloadJob{}, false, fmt.Errorf("adopt download job %d for its grab: %w", id, err)
	}
	return job, true, nil
}

// Facts are the parts of a job its transitions decide on.
func Facts(j sqlc.DownloadJob) domain.DownloadJobFacts {
	return domain.DownloadJobFacts{
		State: domain.DownloadJobState(j.State), Generation: j.Generation, Removal: domain.DownloadJobRemoval(j.Removal),
		Imported: j.ImportedAt.Valid,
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
	if err := st.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		var err error
		out, err = Transition(ctx, q, id, ev, observed, now)
		return err
	}); err != nil {
		// What the transaction read is not on disk.
		return sqlc.DownloadJob{}, err
	}
	return out, nil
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
// or treat them as still downloading, once an import has read them: it
// recorded its plan, which it does before anything can stop it, or had a
// file operation.
func checkFiles(ctx context.Context, q *sqlc.Queries, job sqlc.DownloadJob, ev domain.DownloadJobEvent) error {
	var read sql.NullBool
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
	if read.Bool {
		return fmt.Errorf("download job %d on %s: %w", job.ID, ev, ErrImportedFrom)
	}
	return nil
}

// Find returns the job of the item a client lists now under downloadID,
// with generation as the client reports it ("" when it reports none): the
// job bound to that generation; else the open job still waiting for one,
// which a transition will bind; else the newest job of unknown generation
// that is neither removed nor gone, matched but never bound: an import
// recorded before generations were, never removed, a job the user ignored
// before the client named a generation, which stays ignored, or, while the
// client still names none, one that failed: a failure cannot bind it, so
// an item with a generation gets a job of its own.
// sql.ErrNoRows when none is the item.
func Find(ctx context.Context, q *sqlc.Queries, clientID int64, downloadID, generation string) (sqlc.DownloadJob, error) {
	id := NormalizeDownloadID(downloadID)
	if generation != "" {
		job, err := q.GetDownloadJobByGeneration(ctx, sqlc.GetDownloadJobByGenerationParams{ClientID: clientID, DownloadID: id, Generation: generation})
		if !errors.Is(err, sql.ErrNoRows) {
			return job, err
		}
	}
	job, err := q.GetOpenUnboundDownloadJob(ctx, sqlc.GetOpenUnboundDownloadJobParams{ClientID: clientID, DownloadID: id})
	if !errors.Is(err, sql.ErrNoRows) {
		return job, err
	}
	return q.GetNewestKnownUnboundDownloadJob(ctx, sqlc.GetNewestKnownUnboundDownloadJobParams{ClientID: clientID, DownloadID: id, ListedGeneration: generation})
}

// Details are what a job shows, apart from where it is in its lifecycle.
type Details struct {
	ClientDownloadID string
	MovieID          int64 // 0 when unknown
	SeriesID         int64 // 0 when unknown
	EpisodeIDs       []int64
	SeasonNumber     *int
	Title            string
	Protocol         domain.Protocol
	Indexer          string
	QualityJSON      string
	Size             int64
	OutputPath       string
	// Messages are Telecine's own about the job; the client's are live data.
	Messages []domain.TrackedDownloadStatusMessage
}

// DetailsOf reads a job's details. Undecodable messages read as none.
func DetailsOf(j sqlc.DownloadJob) Details {
	d := Details{
		ClientDownloadID: j.ClientDownloadID, MovieID: j.MovieID.Int64, SeriesID: j.SeriesID.Int64, Title: j.ReleaseTitle,
		Protocol: domain.Protocol(j.Protocol), Indexer: j.Indexer, QualityJSON: j.QualityJson,
		Size: j.Size, OutputPath: j.OutputPath,
	}
	_ = json.Unmarshal([]byte(j.StatusMessages), &d.Messages)
	_ = json.Unmarshal([]byte(j.EpisodeIds), &d.EpisodeIDs)
	if len(d.EpisodeIDs) == 0 {
		d.EpisodeIDs = nil
	}
	if j.SeasonNumber.Valid {
		n := int(j.SeasonNumber.Int64)
		d.SeasonNumber = &n
	}
	if d.ClientDownloadID == "" {
		d.ClientDownloadID = j.DownloadID
	}
	return d
}

// SetDetails writes a job's details. It cannot change the job's state,
// generation or removal.
func SetDetails(ctx context.Context, q *sqlc.Queries, id int64, d Details, now time.Time) (sqlc.DownloadJob, error) {
	messages := d.Messages
	if messages == nil {
		messages = []domain.TrackedDownloadStatusMessage{}
	}
	raw, err := json.Marshal(messages)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("encode download job messages: %w", err)
	}
	episodes := d.EpisodeIDs
	if episodes == nil {
		episodes = []int64{}
	}
	episodeJSON, err := json.Marshal(episodes)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("encode episode ids: %w", err)
	}
	n, err := q.SetDownloadJobDetails(ctx, sqlc.SetDownloadJobDetailsParams{
		ClientDownloadID: strings.TrimSpace(d.ClientDownloadID), MovieID: optionalID(d.MovieID),
		SeriesID: optionalID(d.SeriesID), EpisodeIds: string(episodeJSON), SeasonNumber: optionalInt(d.SeasonNumber), ReleaseTitle: d.Title,
		Protocol: string(d.Protocol), Indexer: d.Indexer, QualityJson: d.QualityJSON, Size: d.Size,
		OutputPath: d.OutputPath, StatusMessages: string(raw), UpdatedAt: now.UTC().Format(time.RFC3339Nano), ID: id,
	})
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("set download job %d details: %w", id, err)
	}
	if n == 0 {
		return sqlc.DownloadJob{}, fmt.Errorf("set download job %d details: %w", id, sql.ErrNoRows)
	}
	return q.GetDownloadJob(ctx, id)
}

// MergeDetails writes the change from base to next onto job id as it is
// now, inside q's transaction. base is the details next was derived from;
// a field another writer changed since then (a grab adopting the job, for
// one) keeps that writer's value, and every other field next changed is
// written. A merge that changes nothing writes nothing.
func MergeDetails(ctx context.Context, q *sqlc.Queries, id int64, base, next Details, now time.Time) (sqlc.DownloadJob, error) {
	job, err := q.GetDownloadJob(ctx, id)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("read download job %d: %w", id, err)
	}
	cur := DetailsOf(job)
	out := cur
	merge := func(changed, concurrent bool, take func()) {
		if changed && !concurrent {
			take()
		}
	}
	// The target is one value: its parts are never taken from two writers.
	target := func(d Details) Details {
		return Details{MovieID: d.MovieID, SeriesID: d.SeriesID, EpisodeIDs: d.EpisodeIDs, SeasonNumber: d.SeasonNumber}
	}
	merge(!reflect.DeepEqual(target(base), target(next)), !reflect.DeepEqual(target(base), target(cur)), func() {
		out.MovieID, out.SeriesID, out.EpisodeIDs, out.SeasonNumber = next.MovieID, next.SeriesID, next.EpisodeIDs, next.SeasonNumber
	})
	merge(base.ClientDownloadID != next.ClientDownloadID, base.ClientDownloadID != cur.ClientDownloadID, func() { out.ClientDownloadID = next.ClientDownloadID })
	merge(base.Title != next.Title, base.Title != cur.Title, func() { out.Title = next.Title })
	merge(base.Protocol != next.Protocol, base.Protocol != cur.Protocol, func() { out.Protocol = next.Protocol })
	merge(base.Indexer != next.Indexer, base.Indexer != cur.Indexer, func() { out.Indexer = next.Indexer })
	merge(base.QualityJSON != next.QualityJSON, base.QualityJSON != cur.QualityJSON, func() { out.QualityJSON = next.QualityJSON })
	merge(base.Size != next.Size, base.Size != cur.Size, func() { out.Size = next.Size })
	merge(base.OutputPath != next.OutputPath, base.OutputPath != cur.OutputPath, func() { out.OutputPath = next.OutputPath })
	merge(!reflect.DeepEqual(base.Messages, next.Messages), !reflect.DeepEqual(base.Messages, cur.Messages), func() { out.Messages = next.Messages })
	if reflect.DeepEqual(cur, out) {
		return job, nil
	}
	return SetDetails(ctx, q, id, out, now)
}

// SetPlan writes the import plan a job froze. It cannot change the job's
// state, generation or removal.
func SetPlan(ctx context.Context, q *sqlc.Queries, id int64, planJSON string, now time.Time) error {
	n, err := q.SetDownloadJobPlan(ctx, sqlc.SetDownloadJobPlanParams{PlanJson: planJSON, UpdatedAt: now.UTC().Format(time.RFC3339Nano), ID: id})
	if err != nil {
		return fmt.Errorf("set download job %d plan: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("set download job %d plan: %w", id, sql.ErrNoRows)
	}
	return nil
}

// CountKeptUnknownGeneration counts imported downloads Telecine never
// removes because their client gave no generation, on clients that
// otherwise remove completed downloads.
func CountKeptUnknownGeneration(ctx context.Context, q *sqlc.Queries) (int64, error) {
	return q.CountKeptUnknownGenerationDownloads(ctx)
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
