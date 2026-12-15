package scheduler_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// A subtitle matched to an episode but too long to share the unrenamed
// video's name stays in the download, and the download stays in its client
// until the user takes the subtitle out of it.
func TestTVDownloadStaysInClientWhileAMatchedSubtitleCouldNotBeInstalled(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	client := seedMockDownloadClientRow(t, st, "qbit")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, client.ID); err != nil {
		t.Fatal(err)
	}
	const prefix = "Severance.S01E01.1080p.WEB-DL.x264-"
	title := prefix + strings.Repeat("L", 250-len(prefix))
	seedTVGrab(t, st, series.ID, client.ID, "TV-LONG", title, episodes[0].ID)

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	relDir := filepath.Join(dlDir, "Severance.S01E01")
	video, subtitle := filepath.Join(relDir, title+".mkv"), filepath.Join(relDir, "Severance.S01E01.en.srt")
	seedFakeVideoFile(t, video, "episode", now.Add(-time.Minute))
	seedFakeVideoFile(t, subtitle, "english", now.Add(-time.Minute))
	cfg := importer.DefaultConfig()
	cfg.ReadinessAge, cfg.SampleMinDuration = 5*time.Second, time.Second
	cfg.Clock = func() time.Time { return now }

	addedAt := now.Add(-time.Hour)
	dlClient := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: client.ID, Name: client.Name, Enabled: true, RemoveCompletedDownloads: true}}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-LONG", Title: title, OutputPath: relDir, Category: "tv", Protocol: domain.ProtocolUsenet,
		Status: download.ItemStatusCompleted, CanMoveFiles: true, CanBeRemoved: true, AddedAt: &addedAt,
	})
	poll := func() *scheduler.Service {
		t.Helper()
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:                 st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return dlClient, nil },
			Prober:                &stubSchedulerProber{},
			Importer:              importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
			AllowedDownloadDirs:   []string{dlDir},
			RootFolders:           []string{tvRoot},
			ReadinessAge:          5 * time.Second,
			SampleMinDuration:     time.Second,
			Clock:                 func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Logf("poll: %v", err)
		}
		return svc
	}

	for range 2 {
		svc := poll()
		var messages []string
		for _, td := range svc.ListTVQueue() {
			for _, m := range td.StatusMessages {
				messages = append(messages, m.Messages...)
			}
		}
		if !slices.ContainsFunc(messages, func(m string) bool {
			return strings.Contains(m, filepath.Base(subtitle)) && strings.Contains(m, "move it out of the download")
		}) {
			t.Fatalf("queue messages = %q; want the subtitle left in the download named", messages)
		}
		installed, err := filepath.Glob(filepath.Join(tvRoot, "Severance", "*", title+".mkv"))
		if err != nil || len(installed) != 1 {
			t.Fatalf("installed videos = %v, %v; want the episode under its own name", installed, err)
		}
		if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("download removed while its matched subtitle is not installed: %v", removed)
		}
		if got, err := os.ReadFile(subtitle); err != nil || string(got) != "english" {
			t.Fatalf("subtitle in the download = %q, %v", got, err)
		}
	}

	setRemoval := func(on bool) {
		t.Helper()
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = ? WHERE id = ?`, on, client.ID); err != nil {
			t.Fatal(err)
		}
		dlClient.cfg.RemoveCompletedDownloads = on
	}
	key := importer.EpisodeDownloadKey{ClientID: client.ID, DownloadID: "TV-LONG", Generation: addedAt.UTC().Format(time.RFC3339Nano), SeriesID: series.ID, ClientTitle: title}
	aside := filepath.Join(tmp, "aside.en.srt")

	// Taken out, the import is recorded complete while removal is off.
	setRemoval(false)
	if err := os.Rename(subtitle, aside); err != nil {
		t.Fatal(err)
	}
	poll()
	if done, err := importer.EpisodeDownloadCompleted(ctx, st, key); err != nil || !done {
		t.Fatalf("completion once the subtitle is out = %v, %v", done, err)
	}

	// Put back, the removal-time proof still keeps the download.
	if err := os.Rename(aside, subtitle); err != nil {
		t.Fatal(err)
	}
	setRemoval(true)
	poll()
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("a completed download was removed with its unplaced subtitle back in it: %v", removed)
	}

	if err := os.Remove(subtitle); err != nil {
		t.Fatal(err)
	}
	poll()
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removals once the subtitle is out of the download = %v, want one", removed)
	}
}

// An explicit scan that imports an unrenamed long release says which
// matched subtitle it left in the download, after importing the video.
func TestDownloadedEpisodesScanReportsAMatchedSubtitleItLeft(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	_, series, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const prefix = "Severance.S01E01.1080p.WEB-DL.x264-"
	title := prefix + strings.Repeat("L", 250-len(prefix))
	dir := filepath.Join(dlDir, title)
	subtitle := filepath.Join(dir, "Severance.S01E01.en.srt")
	seedFakeVideoFile(t, filepath.Join(dir, title+".mkv"), "episode", now.Add(-time.Minute))
	seedFakeVideoFile(t, subtitle, "english", now.Add(-time.Minute))
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, Prober: &stubSchedulerProber{}, AllowedDownloadDirs: []string{dlDir}, RootFolders: []string{tvRoot},
		ReadinessAge: 5 * time.Second, SampleMinDuration: time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	n, err := svc.DownloadedEpisodesScan(ctx, dir, 0, "copy")
	if n != 1 || err == nil || !strings.Contains(err.Error(), filepath.Base(subtitle)) {
		t.Fatalf("scan = %d, %v; want the video imported and the subtitle reported", n, err)
	}
	if files, ferr := st.ReadQueries().ListEpisodeFilesBySeries(ctx, series.ID); ferr != nil || len(files) != 1 {
		t.Fatalf("catalogued files = %d, %v", len(files), ferr)
	}
}
