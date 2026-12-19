package scheduler_test

import (
	"context"
	"errors"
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
	"github.com/nklmilojevic/telecine/internal/store"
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
		// The episode is in the library: the job is imported while the
		// subtitle is still in the download; only the removal waits.
		var state string
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT state FROM download_jobs WHERE download_id = 'TV-LONG'`).Scan(&state); err != nil || state != "imported" {
			t.Fatalf("job with the subtitle still in the download = %q, %v; want imported", state, err)
		}
	}

	setRemoval := func(on bool) {
		t.Helper()
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = ? WHERE id = ?`, on, client.ID); err != nil {
			t.Fatal(err)
		}
		dlClient.cfg.RemoveCompletedDownloads = on
	}
	aside := filepath.Join(tmp, "aside.en.srt")

	// The episode is in the library, so its job is imported whatever the
	// subtitle does; only the removal waits for it.
	setRemoval(false)
	if err := os.Rename(subtitle, aside); err != nil {
		t.Fatal(err)
	}
	poll()
	var state string
	if err := st.ReaderDB().QueryRowContext(ctx, `SELECT state FROM download_jobs WHERE download_id = 'TV-LONG'`).Scan(&state); err != nil || state != "imported" {
		t.Fatalf("job once the subtitle is out = %q, %v; want imported", state, err)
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
	if got, err := os.ReadFile(subtitle); err != nil || string(got) != "english" {
		t.Fatalf("subtitle the scan left = %q, %v; want it untouched in the download", got, err)
	}
}

// A download nothing grabbed, with completed-download removal off, never
// reaches the removal proof that names a subtitle left in it: the import
// itself says which subtitle it could not install, and the queue keeps
// saying so on later polls.
func TestATVImportSaysWhichSubtitleItLeftWithoutARemoval(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	client := seedMockDownloadClientRow(t, st, "qbit")
	const prefix = "Severance.S01E01.1080p.WEB-DL.x264-"
	title := prefix + strings.Repeat("L", 250-len(prefix))
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	relDir := filepath.Join(dlDir, "Severance.S01E01")
	subtitle := filepath.Join(relDir, "Severance.S01E01.en.srt")
	seedFakeVideoFile(t, filepath.Join(relDir, title+".mkv"), "episode", now.Add(-time.Minute))
	seedFakeVideoFile(t, subtitle, "english", now.Add(-time.Minute))
	cfg := importer.DefaultConfig()
	cfg.ReadinessAge, cfg.SampleMinDuration = 5*time.Second, time.Second
	cfg.Clock = func() time.Time { return now }
	addedAt := now.Add(-time.Hour)
	dlClient := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: client.ID, Name: client.Name, Enabled: true}}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-LONG", Title: title, OutputPath: relDir, Category: "tv", Protocol: domain.ProtocolUsenet,
		Status: download.ItemStatusCompleted, CanMoveFiles: true, CanBeRemoved: true, AddedAt: &addedAt,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:                 st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return dlClient, nil },
		Prober:                &stubSchedulerProber{},
		Importer:              importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
		AllowedDownloadDirs:   []string{dlDir}, RootFolders: []string{tvRoot},
		ReadinessAge: 5 * time.Second, SampleMinDuration: time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	for poll := 1; poll <= 2; poll++ {
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatalf("poll %d: %v", poll, err)
		}
		var messages []string
		for _, td := range svc.ListTVQueue() {
			for _, m := range td.StatusMessages {
				messages = append(messages, m.Title+": "+strings.Join(m.Messages, " "))
			}
		}
		if !slices.ContainsFunc(messages, func(m string) bool {
			return strings.HasPrefix(m, "Subtitle not installed") && strings.Contains(m, filepath.Base(subtitle))
		}) {
			t.Fatalf("poll %d: queue messages = %q; want the subtitle left in the download named", poll, messages)
		}
	}
	if got, err := os.ReadFile(subtitle); err != nil || string(got) != "english" {
		t.Fatalf("subtitle in the download = %q, %v", got, err)
	}
}

// longSubtitleScan is a download of one unrenamed long release with a
// matched subtitle too long to share its name, and a scheduler whose free
// space is freeSpace.
func longSubtitleScan(t *testing.T, freeSpace int64) (svc *scheduler.Service, st *store.Store, dir, subtitle string, seriesID int64) {
	t.Helper()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st = openTestStore(t, tmp)
	_, series, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const prefix = "Severance.S01E01.1080p.WEB-DL.x264-"
	title := prefix + strings.Repeat("L", 250-len(prefix))
	dir = filepath.Join(dlDir, title)
	subtitle = filepath.Join(dir, "Severance.S01E01.en.srt")
	seedFakeVideoFile(t, filepath.Join(dir, title+".mkv"), "episode", now.Add(-time.Minute))
	seedFakeVideoFile(t, subtitle, "english", now.Add(-time.Minute))
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, Prober: &stubSchedulerProber{}, AllowedDownloadDirs: []string{dlDir}, RootFolders: []string{tvRoot},
		ReadinessAge: 5 * time.Second, SampleMinDuration: time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return freeSpace, nil }))
	if err != nil {
		t.Fatal(err)
	}
	return svc, st, dir, subtitle, series.ID
}

// A scan whose video never reached the library (here, for lack of free
// space) reports why, and no subtitle left beside a video it did not
// import.
func TestAScanThatImportedNothingReportsNoSubtitleLeft(t *testing.T) {
	svc, _, dir, subtitle, _ := longSubtitleScan(t, 1)
	n, err := svc.DownloadedEpisodesScan(context.Background(), dir, 0, "copy")
	if n != 0 || !errors.Is(err, scheduler.ErrInsufficientDiskSpace) || strings.Contains(err.Error(), filepath.Base(subtitle)) {
		t.Fatalf("scan = %d, %v; want nothing imported and only the free-space failure", n, err)
	}
}

// A scan command that imported its video and only left a subtitle it
// could not install completes, with the count and what it left.
func TestADownloadedEpisodesScanCommandThatOnlyLeftASubtitleCompletes(t *testing.T) {
	ctx := context.Background()
	svc, st, dir, subtitle, _ := longSubtitleScan(t, 1<<50)
	runner := scheduler.NewCommandRunner(st, svc.EventBus(), scheduler.WithWorkerCount(1))
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runner.Stop()
	cmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{Name: scheduler.CommandDownloadedEpisodesScan,
		Body: scheduler.DownloadedEpisodesScanBody{Path: dir, ImportMode: "copy"}})
	if err != nil {
		t.Fatal(err)
	}
	final := waitCommandTerminal(t, runner, cmd.ID)
	if final.Status != domain.CommandStatusCompleted || !strings.Contains(final.Message, "imported 1 item(s)") || !strings.Contains(final.Message, filepath.Base(subtitle)) {
		t.Fatalf("scan command = %s %q %q; want it completed with the count and the subtitle it left", final.Status, final.Message, final.Exception)
	}
}
