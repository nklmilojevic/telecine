package importer_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// withJob gives req the download job the scheduler imports it for: the
// grab of its episodes, bound to its generation, importing. A retry of the
// same download and generation gets the same job back, importing again.
func withJob(t *testing.T, st *store.Store, req importer.ImportEpisodeRequest) importer.ImportEpisodeRequest {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	clientID := req.DownloadClientID
	if clientID <= 0 {
		clientID = 1
	}
	job, err := jobs.Find(ctx, st.ReadQueries(), clientID, req.DownloadID, req.DownloadGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		job, err = jobs.Create(ctx, st.WriteQueries(), jobs.New{
			ClientID: clientID, DownloadID: req.DownloadID, Origin: domain.DownloadJobOriginGrab,
			MediaType: domain.MediaTypeSeries, SeriesID: req.Series.ID, EpisodeIDs: req.GrabbedEpisodeIDs,
			ReleaseTitle: req.ClientTitle, State: domain.DownloadJobGrabbed, AddedAt: now,
		}, now)
		if err == nil {
			job, err = jobs.TransitionDurable(ctx, st, job.ID, domain.DownloadJobClientCompleted, req.DownloadGeneration, now)
		}
	}
	if err != nil {
		t.Fatalf("download job for %q: %v", req.DownloadID, err)
	}
	switch domain.DownloadJobState(job.State) {
	case domain.DownloadJobCompleted, domain.DownloadJobImportBlocked:
		if job, err = jobs.TransitionDurable(ctx, st, job.ID, domain.DownloadJobImportStarted, req.DownloadGeneration, now); err != nil {
			t.Fatal(err)
		}
	}
	req.JobID = job.ID
	return req
}

// failJobCommit makes the commit that would move a download job to imported
// fail, as a crash or a write error there would: the group that completes
// the plan rolls back, earlier groups commit.
func failJobCommit(t *testing.T, st *store.Store) func() {
	t.Helper()
	if _, err := st.WriterDB().ExecContext(context.Background(), `
		CREATE TRIGGER fail_job_commit BEFORE UPDATE OF state ON download_jobs WHEN NEW.state = 'imported'
		BEGIN SELECT RAISE(ABORT, 'simulated commit failure'); END;`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := st.WriterDB().ExecContext(context.Background(), `DROP TRIGGER fail_job_commit`); err != nil {
			t.Fatal(err)
		}
	}
}

// jobState is a download job's state.
func jobState(t *testing.T, st *store.Store, jobID int64) domain.DownloadJobState {
	t.Helper()
	job, err := st.ReadQueries().GetDownloadJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	return domain.DownloadJobState(job.State)
}

// jobPlaces are the placements a download job's committed groups made.
func jobPlaces(t *testing.T, st *store.Store, jobID int64) []fsjournal.JobPlace {
	t.Helper()
	var places []fsjournal.JobPlace
	err := st.WithTx(context.Background(), func(q *sqlc.Queries) error {
		var err error
		places, err = fsjournal.JobPlaces(context.Background(), q, jobID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return places
}

// finishAndProve finishes the job's import, as the scheduler does after it,
// then proves its removal for source under the series lock, as the
// scheduler does before it asks the client to remove the download.
func finishAndProve(t *testing.T, imp *importer.Importer, st *store.Store, req importer.ImportEpisodeRequest, seriesDir, source string) error {
	t.Helper()
	ctx := context.Background()
	if err := imp.FinishEpisodeJob(ctx, req.JobID); err != nil {
		return err
	}
	return prove(t, imp, st, req, seriesDir, source)
}

// prove proves the job's removal for source under the series lock.
func prove(t *testing.T, imp *importer.Importer, st *store.Store, req importer.ImportEpisodeRequest, seriesDir, source string) error {
	t.Helper()
	ctx := context.Background()
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Series(req.Series.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	return imp.ProveEpisodeDownload(ctx, lock, importer.EpisodeRemoval{
		JobID: req.JobID, SeriesID: req.Series.ID, SeriesDir: seriesDir, Source: source, ClientTitle: req.ClientTitle,
	})
}

// importEpisode imports req as the scheduler does: a download, named by its
// ID, is imported for its download job; a manual import has none.
func importEpisode(t *testing.T, st *store.Store, imp *importer.Importer, ctx context.Context, req importer.ImportEpisodeRequest) (*importer.ImportEpisodeResult, error) {
	t.Helper()
	if req.DownloadID != "" && req.JobID == 0 {
		req = withJob(t, st, req)
	}
	return imp.ImportEpisodeDownload(ctx, req)
}
