package scheduler_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

type failedImportFixture struct {
	t        *testing.T
	ctx      context.Context
	st       *store.Store
	tvRoot   string
	dlDir    string
	dir      string
	subtitle string
	dest     string
	client   *mockDownloadClient
	item     download.DownloadItem
	now      time.Time
}

// newFailedImportFixture seeds a grabbed episode download holding a video
// and its subtitle, on a client that removes failed downloads.
func newFailedImportFixture(t *testing.T, kind domain.DownloadClientKind, protocol domain.Protocol) *failedImportFixture {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	f := &failedImportFixture{t: t, ctx: ctx, tvRoot: filepath.Join(tmp, "tv"), dlDir: filepath.Join(tmp, "downloads"),
		now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	f.st = openTestStore(t, tmp)
	_, series, episodes := seedTestSeriesAndEpisodes(t, f.st, f.tvRoot, "Severance", 371980, 1, 1)
	row := seedMockDownloadClientRow(t, f.st, "client")
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET kind = ?, remove_failed_downloads = 1 WHERE id = ?`, string(kind), row.ID); err != nil {
		t.Fatal(err)
	}
	const title = "Severance.S01E01.1080p.WEB-DL.x264-GRP"
	seedTVGrab(t, f.st, series.ID, row.ID, "DL-1", title, episodes[0].ID)
	f.dir = filepath.Join(f.dlDir, title)
	seedFakeVideoFile(t, filepath.Join(f.dir, title+".mkv"), "episode", f.now.Add(-time.Minute))
	f.subtitle = filepath.Join(f.dir, title+".en.srt")
	seedFakeVideoFile(t, f.subtitle, "english", f.now.Add(-time.Minute))
	f.dest = filepath.Join(f.tvRoot, "Severance", "Season 1", title+".en.srt")
	f.client = &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Name: row.Name, Kind: kind, Enabled: true, RemoveFailedDownloads: true}}
	addedAt := f.now.Add(-time.Hour)
	f.item = download.DownloadItem{
		DownloadID: "DL-1", Title: title, OutputPath: f.dir, Category: "tv", Protocol: protocol,
		Status: download.ItemStatusCompleted, CanMoveFiles: true, CanBeRemoved: true, AddedAt: &addedAt,
	}
	return f
}

func (f *failedImportFixture) poll() scheduler.DownloadPollResult {
	f.t.Helper()
	f.client.setItems(f.item)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: f.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return f.client, nil },
		Prober: &stubSchedulerProber{}, AllowedDownloadDirs: []string{f.dlDir}, RootFolders: []string{f.tvRoot},
		ReadinessAge: 5 * time.Second, SampleMinDuration: time.Second, Clock: func() time.Time { return f.now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := svc.RefreshMonitoredDownloads(f.ctx)
	if err != nil {
		f.t.Logf("poll: %v", err)
	}
	return res
}

// failLater has the client report the download failed and checks that the
// download and its files stay.
func (f *failedImportFixture) failLater() {
	f.t.Helper()
	f.item.Status = download.ItemStatusFailed
	f.poll()
	if removed := f.client.snapshotRemoved(); len(removed) != 0 {
		f.t.Fatalf("the download of an unfinished import was removed when its client reported it failed: %v", removed)
	}
	if got, err := os.ReadFile(f.subtitle); err != nil || string(got) != "english" {
		f.t.Fatalf("subtitle in the download = %q, %v", got, err)
	}
}

// An import stopped by a symlink at its subtitle's destination keeps the
// download when the client later reports it failed.
func TestFailedTVDownloadWhoseSubtitleDestinationIsASymlinkStaysInClient(t *testing.T) {
	f := newFailedImportFixture(t, domain.DownloadClientKindQBittorrent, domain.ProtocolTorrent)
	if err := os.MkdirAll(filepath.Dir(f.dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere.srt"), f.dest); err != nil {
		t.Fatal(err)
	}
	if res := f.poll(); res.Imported != 0 {
		t.Fatalf("poll = %+v; want the import blocked by the symlink", res)
	}
	f.failLater()
}

// A Usenet download whose import rolled back keeps the download when the
// client later reports it failed, though a failed Usenet item carries no
// time that names the import attempt.
func TestFailedUsenetTVDownloadWithARolledBackImportStaysInClient(t *testing.T) {
	f := newFailedImportFixture(t, domain.DownloadClientKindSABnzbd, domain.ProtocolUsenet)
	if err := os.MkdirAll(filepath.Join(f.dest, "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if res := f.poll(); res.Imported != 0 {
		t.Fatalf("poll = %+v; want the import rolled back by the blocked subtitle", res)
	}
	f.failLater()
}

// A torrent whose client gives no time it was added names no generation for
// an import to record, so a failure keeps its data.
func TestFailedTorrentTVDownloadWithoutAnAddedTimeStaysInClient(t *testing.T) {
	f := newFailedImportFixture(t, domain.DownloadClientKindQBittorrent, domain.ProtocolTorrent)
	f.item.AddedAt = nil
	if err := os.MkdirAll(filepath.Dir(f.dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere.srt"), f.dest); err != nil {
		t.Fatal(err)
	}
	if res := f.poll(); res.Imported != 0 {
		t.Fatalf("poll = %+v; want the import blocked by the symlink", res)
	}
	f.failLater()
}

// A torrent added again under the same hash is a new download: an import
// attempt of the earlier one does not keep it when it fails.
func TestFailedTorrentReaddedAfterAnEarlierImportIsRemoved(t *testing.T) {
	f := newFailedImportFixture(t, domain.DownloadClientKindQBittorrent, domain.ProtocolTorrent)
	if err := os.MkdirAll(filepath.Join(f.dest, "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if res := f.poll(); res.Imported != 0 {
		t.Fatalf("poll = %+v; want the import rolled back by the blocked subtitle", res)
	}
	readded := f.now.Add(-time.Minute)
	f.item.AddedAt = &readded
	f.item.Status = download.ItemStatusFailed
	f.poll()
	if removed := f.client.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removals = %v; want the re-added download that never imported removed", removed)
	}
}
