package scheduler_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// movedJob is a completed Usenet job of kind whose feature and sample sit in
// dir. Its first poll moves the feature and commits it, but removing the
// feature from the download fails, so the job stays pending.
type movedJob struct {
	t            *testing.T
	st           *store.Store
	client       *blockingMockDownloadClient
	dir          string
	now          time.Time
	removalFails bool
	// held is where the journal held the feature when removing it failed.
	held string
	item download.DownloadItem
	poll func() scheduler.DownloadPollResult
}

func moveWithFailedCleanup(t *testing.T, kind domain.DownloadClientKind) *movedJob {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{movieRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	j := &movedJob{t: t, st: openTestStore(t, tmp), now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), removalFails: true}
	_, movieRow := seedTestProfileAndMovie(t, j.st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, j.st, "usenet")
	if _, err := j.st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET kind = ?, remove_completed_downloads = 1 WHERE id = ?`, string(kind), dlRow.ID); err != nil {
		t.Fatal(err)
	}
	j.dir = filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	feature := filepath.Join(j.dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	seedFakeVideoFile(t, feature, "feature", j.now.Add(-2*time.Minute))
	seedFakeVideoFile(t, filepath.Join(j.dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.sample.mkv"), "the job's sample", j.now.Add(-2*time.Minute))
	seedFakeVideoFile(t, filepath.Join(j.dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.nfo"), "the job's notes", j.now.Add(-2*time.Minute))
	completed := j.now.Add(-time.Minute).Truncate(time.Second)
	// The service grabbed the release.
	if _, err := j.st.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
		MovieID: sql.NullInt64{Int64: movieRow.ID, Valid: true}, EventType: string(domain.HistoryEventGrabbed),
		DownloadID: "NZB-1", SourceTitle: "Arrival.2016.1080p.WEB-DL.x264-GRP", Date: j.now.Add(-time.Hour).Format(time.RFC3339),
		DataJson: fmt.Sprintf(`{"downloadClientId":%d}`, dlRow.ID),
	}); err != nil {
		t.Fatal(err)
	}
	j.client = &blockingMockDownloadClient{mockDownloadClient: mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Kind: kind, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}}
	j.item = download.DownloadItem{
		DownloadID: "NZB-1", AddedAt: &completed, Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", Category: "movies",
		Protocol: domain.ProtocolUsenet, Status: download.ItemStatusCompleted, TotalSize: 2000,
		OutputPath: j.dir, CanMoveFiles: true, CanBeRemoved: true,
	}
	j.client.setItems(j.item)
	resolvedDir, err := filepath.EvalSymlinks(j.dir)
	if err != nil {
		t.Fatal(err)
	}
	j.poll = func() scheduler.DownloadPollResult {
		t.Helper()
		cfg := importer.DefaultConfig()
		cfg.ReadinessAge = 5 * time.Second
		cfg.Clock = func() time.Time { return j.now }
		cfg.FS = hookfs.CrossDevice(resolvedDir, func(op, from, _ string) error {
			if j.removalFails && op == "remove" && filepath.Base(from) == filepath.Base(feature) {
				j.held = from
				return &os.PathError{Op: op, Path: from, Err: os.ErrPermission}
			}
			return nil
		})
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:                 j.st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return j.client, nil },
			Prober:                &stubSchedulerProber{},
			Importer:              importer.New(j.st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
			AllowedDownloadDirs:   []string{dlDir},
			RootFolders:           []string{movieRoot},
			ReadinessAge:          5 * time.Second,
			Clock:                 func() time.Time { return j.now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		res, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := j.poll(); res.Blocked != 1 {
		t.Fatalf("first poll = %+v, want the job blocked on its cleanup", res)
	}
	if files, err := j.st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID); err != nil || len(files) != 1 {
		t.Fatalf("movie files = %v, %v; want the moved feature", files, err)
	}
	if removed := j.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v while the job's cleanup was pending", removed)
	}
	if j.held == "" {
		t.Fatal("the first poll never tried to remove the held feature")
	}
	if _, err := os.Lstat(j.held); err != nil {
		t.Fatalf("the held feature after its removal failed: %v", err)
	}
	if n := j.openOps(); n == 0 {
		t.Fatal("no file operation is open while the job's cleanup is pending")
	}
	return j
}

// openOps counts the journal's unfinished file operations.
func (j *movedJob) openOps() int {
	j.t.Helper()
	var n int
	if err := j.st.ReaderDB().QueryRow(`SELECT COUNT(*) FROM file_ops WHERE status IN ('intent','applied')`).Scan(&n); err != nil {
		j.t.Fatal(err)
	}
	return n
}

// cleanedUp fails unless the retry removed the held feature and closed
// every file operation.
func (j *movedJob) cleanedUp() {
	j.t.Helper()
	if _, err := os.Lstat(j.held); !os.IsNotExist(err) {
		j.t.Fatalf("the held feature after the retry: %v, want it removed", err)
	}
	if n := j.openOps(); n != 0 {
		j.t.Fatalf("%d file operations still open after the retry", n)
	}
}

// retry polls again once the scheduler retries a blocked job.
func (j *movedJob) retry() {
	j.t.Helper()
	j.now = j.now.Add(time.Minute)
	j.poll()
}

// A Usenet job that reuses a moved job's ID, output directory and
// completion second, and holds only a video the sample filter rejects, was
// never imported: its client item and data stay.
func TestAReusedUsenetJobHoldingOnlyARejectedVideoIsNeverRemovedFromItsClient(t *testing.T) {
	j := moveWithFailedCleanup(t, domain.DownloadClientKindNZBGet)
	reused := filepath.Join(j.dir, "Arrival.2016.2160p.WEB-DL.x265-NEW.sample.mkv")
	seedFakeVideoFile(t, reused, "second job's short video", j.now.Add(-time.Minute))
	j.removalFails = false
	j.retry()
	if removed := j.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v from the client for a video that was never imported", removed)
	}
	if _, err := os.Lstat(reused); err != nil {
		t.Fatalf("the second job's video: %v", err)
	}
	// The retry did run: the held feature is removed, the moved feature is
	// gone, and the sample the move left is still there.
	j.cleanedUp()
	if _, err := os.Lstat(filepath.Join(j.dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")); !os.IsNotExist(err) {
		t.Fatalf("the moved feature is still in the download: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(j.dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.sample.mkv")); err != nil {
		t.Fatalf("the sample the move left: %v", err)
	}
}

// Once a moved job's cleanup succeeds, its retry completes it, with the
// files the move left, and removes it from its client.
func TestAMovedJobCompletesOnceItsCleanupSucceeds(t *testing.T) {
	j := moveWithFailedCleanup(t, domain.DownloadClientKindNZBGet)
	j.removalFails = false
	j.retry()
	if removed := j.client.snapshotRemoved(); len(removed) != 1 || removed[0] != "NZB-1" {
		t.Fatalf("removed = %v, want the completed job", removed)
	}
}

// A blackhole reports no job generation. Once the moved job's cleanup
// succeeds its import is done, but Telecine cannot tell the folder from a
// later one with the same name, so the folder stays (I6).
func TestAMovedBlackholeJobIsImportedAndKeptOnceItsCleanupSucceeds(t *testing.T) {
	j := moveWithFailedCleanup(t, domain.DownloadClientKindBlackhole)
	j.removalFails = false
	j.retry()
	j.cleanedUp()
	if removed := j.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v; a download of unknown generation is never removed", removed)
	}
	var state string
	if err := j.st.ReaderDB().QueryRow(`SELECT state FROM download_jobs WHERE download_id = 'NZB-1'`).Scan(&state); err != nil || state != "imported" {
		t.Fatalf("job state %q, %v; want imported", state, err)
	}
}

// A file the scan does not take as a video, arriving in a moved blackhole
// job's directory beside the sample the move left, is not part of that
// import: the retry keeps the directory, which the client deletes whole.
func TestAMovedBlackholeJobKeepsAFileThatArrivedBesideWhatTheMoveLeft(t *testing.T) {
	j := moveWithFailedCleanup(t, domain.DownloadClientKindBlackhole)
	arrived := filepath.Join(j.dir, "Arrival.2016.2160p.NEW.mxf")
	seedFakeVideoFile(t, arrived, "a video the scan does not recognise", j.now.Add(-time.Minute))
	j.removalFails = false
	j.retry()
	if removed := j.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v from the client with a file no import accounts for", removed)
	}
	if _, err := os.Lstat(arrived); err != nil {
		t.Fatalf("the arrived file: %v", err)
	}
}

// A backup-named file the scan passes over, arriving in a moved blackhole
// job's directory, is no more part of that import than any other.
func TestAMovedBlackholeJobKeepsABackupNamedFileThatArrivedSince(t *testing.T) {
	j := moveWithFailedCleanup(t, domain.DownloadClientKindBlackhole)
	arrived := filepath.Join(j.dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv"+importer.BackupFileSuffix)
	seedFakeVideoFile(t, arrived, "a file named as a backup", j.now.Add(-time.Minute))
	j.removalFails = false
	j.retry()
	if removed := j.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v from the client with a file no import accounts for", removed)
	}
	if _, err := os.Lstat(arrived); err != nil {
		t.Fatalf("the arrived file: %v", err)
	}
}

// The extra-file cases again with a known generation, where only the
// removal proof stands between the job and its client's removal.
func TestAMovedUsenetJobKeepsFilesThatArrivedSince(t *testing.T) {
	for name, base := range map[string]string{
		"unrecognised video": "Arrival.2016.2160p.NEW.mxf",
		"backup-named file":  "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv" + importer.BackupFileSuffix,
	} {
		t.Run(name, func(t *testing.T) {
			j := moveWithFailedCleanup(t, domain.DownloadClientKindNZBGet)
			arrived := filepath.Join(j.dir, base)
			seedFakeVideoFile(t, arrived, "a file no import accounts for", j.now.Add(-time.Minute))
			j.removalFails = false
			j.retry()
			j.cleanedUp()
			if removed := j.client.snapshotRemoved(); len(removed) != 0 {
				t.Fatalf("removed %v from the client with a file no import accounts for", removed)
			}
			if _, err := os.Lstat(arrived); err != nil {
				t.Fatalf("the arrived file: %v", err)
			}
		})
	}
}

// A Usenet client that reuses an imported and removed job's ID, output
// directory and completion second lists an item Telecine never imported:
// its new content stays, and so does the item.
func TestAUsenetItemReusingARemovedJobsIDAndCompletionIsLeftAlone(t *testing.T) {
	j := moveWithFailedCleanup(t, domain.DownloadClientKindNZBGet)
	j.removalFails = false
	j.retry()
	if removed := j.client.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removed = %v, want the completed job once", removed)
	}
	reused := filepath.Join(j.dir, "Arrival.2016.2160p.WEB-DL.x265-NEW.mkv")
	seedFakeVideoFile(t, reused, "the reusing item's own feature", j.now.Add(-2*time.Minute))
	j.client.setItems(j.item)
	j.retry()
	j.retry()
	if removed := j.client.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removed = %v; the reusing item was never imported", removed)
	}
	if got, err := os.ReadFile(reused); err != nil || string(got) != "the reusing item's own feature" {
		t.Fatalf("the reusing item's feature = %q, %v", got, err)
	}
}
