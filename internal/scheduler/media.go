package scheduler

import (
	"context"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// mediaAdapter is what a download's movie or series decides. The loops,
// the job's transitions and the removal are the scheduler's; only these
// choices differ between a movie and a series.
type mediaAdapter interface {
	mediaType() domain.MediaType
	// prepare loads what target needs for an item, whose job, if it has
	// one, targets knownSeriesID (0 when none). The live refresh loads
	// lazily; the full poll has loaded everything and returns nil.
	prepare(ctx context.Context, title string, knownSeriesID int64) error
	// target fills in what d does not know yet: the movie, or the series,
	// episodes and season, that an item's title names.
	target(title string, d *jobs.Details)

	// completedHandling reports whether completed downloads are imported.
	completedHandling() bool
	// importable says why a completed job cannot be imported now, as a
	// block title and message, or "" when it can.
	importable(ctx context.Context, job sqlc.DownloadJob, item download.DownloadItem) (title, msg string)
	// importDownload runs the import for a job in state importing and
	// reads the durable job back; the importer commits it imported itself.
	// A returned error is reported by the poll and does not imply that the
	// import failed to commit.
	importDownload(ctx context.Context, p *clientPoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, importOutcome, error)

	// owns reports whether the job names its movie or series; loaded,
	// whether this poll has it.
	owns(job sqlc.DownloadJob) bool
	loaded(job sqlc.DownloadJob) bool
	// settle runs, under the media lock, what the import left to retry.
	// cleanup is why the import's cleanup is unfinished, or nil. removal,
	// when not nil, is why the client may not delete the item, which
	// settle already knows; when nil, proveRemoval decides. err is a
	// failure the poll reports.
	settle(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem) (cleanup, removal, err error)
	// proveRemoval completes, under the media lock and after a settle that
	// returned no removal error, the proof that the client may delete the
	// item now. Removal needs both to pass.
	proveRemoval(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem) error
	// proveWhole is proveRemoval for telling the client the import
	// finished rather than deleting the item: the download holds nothing
	// the import did not take, whatever named its targets.
	proveWhole(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem) error

	// importUnfinished: a client failure is not acted on while true;
	// false does not veto it.
	importUnfinished(ctx context.Context, job sqlc.DownloadJob) (bool, error)
	// retryLater queues a search again for what a job that just failed in
	// this poll targeted; retry runs the queued searches once the poll has
	// released its gate.
	retryLater(job sqlc.DownloadJob)
	retry(ctx context.Context) (int, []error)
	// recordFailure blocklists the job's release with message and, given
	// hist, records the failed download in history, in q's transaction.
	recordFailure(ctx context.Context, q *sqlc.Queries, job sqlc.DownloadJob, message string, hist *failureHistory, now time.Time) error
	// failed is told of a job that just failed in this poll.
	failed(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, failMsg string, now time.Time)
	// redownload searches again after the user blocklisted a queue item.
	redownload(ctx context.Context, job sqlc.DownloadJob)
}

// failureHistory is what history records of a failed download.
type failureHistory struct {
	cfg        domain.DownloadClientConfig
	downloadID string
}

// importOutcome is what an import left, for the shared bookkeeping.
type importOutcome struct {
	// committedErr: the import committed, and its cleanup did not finish.
	committedErr error
	// keepErr: imported, but the download holds what the import did not
	// take.
	keepErr error
	// err and title: why the job was not imported, and its block title.
	err   error
	title string
	// kept are the job's messages once imported.
	kept []domain.TrackedDownloadStatusMessage
}

// adapterFor is the adapter of a media type: series downloads are TV's,
// every other one a movie's.
func adapterFor(mediaType domain.MediaType, movie *movieAdapter, tv *tvAdapter) mediaAdapter {
	if mediaType == domain.MediaTypeSeries {
		return tv
	}
	return movie
}
