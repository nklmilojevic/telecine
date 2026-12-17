package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// lockProbingClient asks, from inside RemoveItem, for the series lock: the
// proof of the download's removal must still hold it, so the request waits,
// and the wait is observed as contention, not inferred from a timeout.
type lockProbingClient struct {
	*mockDownloadClient
	st        *store.Store
	seriesID  int64
	contended bool
	probed    error
	calls     int
}

func (c *lockProbingClient) RemoveItem(ctx context.Context, downloadID string, deleteData bool) error {
	c.calls++
	media := fsjournal.Series(c.seriesID)
	probeCtx, cancelProbe := context.WithCancel(ctx)
	acquired := make(chan error, 1)
	go func() {
		lock, err := fsjournal.LockMedia(probeCtx, c.st, media)
		if err == nil {
			lock.Unlock()
		}
		acquired <- err
	}()
	watchCtx, stopWatch := context.WithTimeout(ctx, 10*time.Second)
	contended := make(chan error, 1)
	go func() { contended <- fsjournal.WaitForContention(watchCtx, c.st, media) }()

	probeDone, watchDone := false, false
	select {
	case err := <-acquired:
		probeDone = true
		c.probed = fmt.Errorf("the series lock request returned during RemoveItem without waiting: %v", err)
	case err := <-contended:
		watchDone = true
		if err != nil {
			c.probed = fmt.Errorf("no wait for the series lock observed during RemoveItem: %w", err)
		} else {
			c.contended = true
		}
	}
	// Both goroutines end while RemoveItem still runs.
	cancelProbe()
	stopWatch()
	if !probeDone {
		if err := <-acquired; err == nil {
			c.contended = false
			c.probed = errors.New("the series lock was taken during RemoveItem")
		}
	}
	if !watchDone {
		// The watch was cancelled above; only an error of its own counts.
		if err := <-contended; err != nil && !errors.Is(err, context.Canceled) && c.probed == nil {
			c.probed = err
		}
	}
	return c.mockDownloadClient.RemoveItem(ctx, downloadID, deleteData)
}

// The client removes a TV download while the scheduler still holds the
// series lock its removal proof was made under, so no library change can
// slip between the proof and the removal.
func TestTVDownloadRemovalHoldsTheSeriesLockThroughRemoveItem(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")
	seedTVGrab(t, st, seriesRow.ID, dlRow.ID, "TV-LOCK-1", "Severance.S01E01.1080p.WEB-DL.x264-LOCK", epRows[0].ID)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	naming, _ := json.Marshal(map[string]any{
		"renameEpisodes": true, "standardEpisodeFormat": "{Series Title} - S{season:00}E{episode:00} - {Episode Title}", "seasonFolderFormat": "Season {season:00}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "tv_naming", ValueJson: string(naming), UpdatedAt: now.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	relDir := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-LOCK")
	seedFakeVideoFile(t, filepath.Join(relDir, "Severance.S01E01.1080p.WEB-DL.x264-LOCK.mkv"), "ep1-video-bytes", now.Add(-2*time.Minute))

	client := &lockProbingClient{
		mockDownloadClient: &mockDownloadClient{cfg: domain.DownloadClientConfig{
			ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true,
		}},
		st: st, seriesID: seriesRow.ID,
	}
	addedAt := now.Add(-time.Hour)
	client.setItems(download.DownloadItem{
		DownloadID: "TV-LOCK-1", AddedAt: &addedAt, Title: "Severance.S01E01.1080p.WEB-DL.x264-LOCK", Category: "tv",
		Protocol: domain.ProtocolTorrent, Status: download.ItemStatusCompleted, TotalSize: 4000, OutputPath: relDir, CanBeRemoved: true,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:                 st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		Prober:                &stubSchedulerProber{},
		AllowedDownloadDirs:   []string{dlDir},
		RootFolders:           []string{tvRoot},
		ReadinessAge:          5 * time.Second,
		SampleMinDuration:     time.Second,
		Clock:                 func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if client.calls > 0 {
			break
		}
	}
	if client.calls != 1 {
		t.Fatalf("RemoveItem calls = %d; want the imported download removed", client.calls)
	}
	if !client.contended {
		t.Fatalf("taking the series lock during RemoveItem = %v; want it held by the removal", client.probed)
	}
}
