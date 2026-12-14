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
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A new job reusing the directory of a copied, completed job, where the old
// job's larger feature is still there beside the new job's own video, was
// never imported: its client item and data stay.
func TestANewJobBesideACopiedJobsFeatureIsNeverRemovedFromItsClient(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{movieRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	st := openTestStore(t, tmp)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "usenet")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	seedFakeVideoFile(t, filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv"), "the first job's larger feature", now.Add(-2*time.Minute))
	client := &blockingMockDownloadClient{mockDownloadClient: mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Kind: domain.DownloadClientKindNZBGet, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}}
	job := func(id string) {
		t.Helper()
		if _, err := st.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			MovieID: sql.NullInt64{Int64: movieRow.ID, Valid: true}, EventType: string(domain.HistoryEventGrabbed),
			DownloadID: id, SourceTitle: "Arrival.2016.1080p.WEB-DL.x264-GRP", Date: now.Add(-time.Hour).Format(time.RFC3339),
			DataJson: fmt.Sprintf(`{"downloadClientId":%d}`, dlRow.ID),
		}); err != nil {
			t.Fatal(err)
		}
		completed := now.Add(-time.Minute).Truncate(time.Second)
		client.setItems(download.DownloadItem{
			DownloadID: id, AddedAt: &completed, Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", Category: "movies",
			Protocol: domain.ProtocolUsenet, Status: download.ItemStatusCompleted, TotalSize: 2000,
			OutputPath: dir, CanMoveFiles: false, CanBeRemoved: true,
		})
	}
	poll := func() {
		t.Helper()
		cfg := importer.DefaultConfig()
		cfg.ReadinessAge = 5 * time.Second
		cfg.Clock = func() time.Time { return now }
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:                 st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
			Prober:                &stubSchedulerProber{},
			Importer:              importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
			AllowedDownloadDirs:   []string{dlDir},
			RootFolders:           []string{movieRoot},
			ReadinessAge:          5 * time.Second,
			Clock:                 func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatal(err)
		}
	}

	job("NZB-1")
	poll()
	if removed := client.snapshotRemoved(); len(removed) != 1 || removed[0] != "NZB-1" {
		t.Fatalf("removed = %v, want the copied job", removed)
	}
	// The client kept the first job's data; a new job writes into it.
	now = now.Add(time.Hour)
	arrived := filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	seedFakeVideoFile(t, arrived, "a new cut", now.Add(-time.Minute))
	job("NZB-2")
	poll()
	if removed := client.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removed = %v; the new job's video was never imported", removed)
	}
	if _, err := os.Lstat(arrived); err != nil {
		t.Fatalf("the new job's video: %v", err)
	}
	if rows, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID); err != nil || len(rows) != 1 || rows[0].ID != 1 {
		t.Fatalf("movie files = %v, %v; want only the first job's import", rows, err)
	}
}
