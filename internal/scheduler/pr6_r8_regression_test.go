package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

func seedSimpleTVNaming(t *testing.T, st *store.Store, now time.Time) {
	t.Helper()
	tvNamingJSON, err := json.Marshal(map[string]any{
		"renameEpisodes":        true,
		"standardEpisodeFormat": "{Series Title} - S{season:00}E{episode:00} - {Episode Title}",
		"seasonFolderFormat":    "Season {season:00}",
	})
	if err != nil {
		t.Fatalf("marshal tv_naming: %v", err)
	}
	if _, err := st.WriteQueries().UpsertSetting(context.Background(), sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(tvNamingJSON),
		UpdatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("UpsertSetting tv_naming: %v", err)
	}
}

type blockingMockDownloadClient struct {
	mockDownloadClient
	onGetItems func(ctx context.Context) ([]download.DownloadItem, error)
}

func (b *blockingMockDownloadClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	if b.onGetItems != nil {
		return b.onGetItems(ctx)
	}
	return b.mockDownloadClient.GetItems(ctx)
}

// PR #6 Round-8 P0 (4877015307):
// In a move-mode multi-episode pack, if E01's video moves and commits before E01's sidecar fails
// while E02's video remains in the download, attempt 2 scans only E02 (so every file in impRes is
// newly imported and hasAlreadyImportedEpisodeFiles is false). The scheduler must STILL reconcile
// E01's durable pending sidecar before persisting completion and removing client data.
func TestTVMovePackRetryInstallsEveryEpisodeWithItsSubtitle(t *testing.T) {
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
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "nzbget-move")
	seedTVGrab(t, st, seriesRow.ID, dlRow.ID, "TV-MOVE-PACK-1", "Severance.S01.1080p.WEB-DL.x264-MOVEPACK", epRows[0].ID, epRows[1].ID)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatalf("enable remove_completed_downloads: %v", err)
	}

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seedSimpleTVNaming(t, st, baseNow)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	packDir := filepath.Join(dlDir, "Severance.S01.1080p.WEB-DL.x264-MOVEPACK")
	ep1Vid := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-MOVEPACK.mkv")
	ep1Sub := filepath.Join(packDir, "Severance.S01E01.1080p.WEB-DL.x264-MOVEPACK.en.srt")
	ep2Vid := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-MOVEPACK.mkv")
	ep2Sub := filepath.Join(packDir, "Severance.S01E02.1080p.WEB-DL.x264-MOVEPACK.en.srt")
	seedFakeVideoFile(t, ep1Vid, "ep1-move-bytes", baseNow.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep2Vid, "ep2-move-bytes", baseNow.Add(-2*time.Minute))
	if err := os.WriteFile(ep1Sub, []byte("1\n00:00:01,000 --> 00:00:02,000\nE01 sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep2Sub, []byte("1\n00:00:01,000 --> 00:00:02,000\nE02 sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Block E01's subtitle destination with a directory so E01's subtitle, and with it E01,
	// cannot be installed, and E02 remains untouched in packDir for attempt 2.
	seasonDir := filepath.Join(seriesRow.Path, "Season 01")
	ep1SubDest := filepath.Join(seasonDir, "Severance - S01E01 - Episode 1.en.srt")
	ep2SubDest := filepath.Join(seasonDir, "Severance - S01E02 - Episode 2.en.srt")
	if err := os.MkdirAll(filepath.Join(ep1SubDest, "nested-blocker"), 0o755); err != nil {
		t.Fatal(err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                       dlRow.ID,
			Name:                     dlRow.Name,
			Enabled:                  true,
			Priority:                 1,
			RemoveCompletedDownloads: true,
		},
	}
	addedAt := baseNow.Add(-time.Hour)
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "TV-MOVE-PACK-1",
		AddedAt:      &addedAt,
		Title:        "Severance.S01.1080p.WEB-DL.x264-MOVEPACK",
		Category:     "tv",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    4000,
		OutputPath:   packDir,
		CanMoveFiles: true,
		CanBeRemoved: true,
	})

	newSvc := func() *scheduler.Service {
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		return svc
	}

	// Attempt 1: E01's subtitle fails, so E01 does not commit -> blocked, client NOT removed, both videos still in packDir.
	svc1 := newSvc()
	poll1, err := svc1.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1", poll1)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("client item must NOT be removed after E01 sidecar failure, removed=%v", removed)
	}
	if _, err := os.Stat(ep1Vid); err != nil {
		t.Fatalf("expected E01 source video kept in packDir with its uninstalled subtitle, stat err=%v", err)
	}
	if _, err := os.Stat(ep2Vid); err != nil {
		t.Fatalf("expected E02 source video still in packDir for retry, stat err=%v", err)
	}

	// Unblock E01's subtitle destination and retry on a restarted service instance.
	if err := os.RemoveAll(ep1SubDest); err != nil {
		t.Fatalf("remove E01 subtitle blocker dir: %v", err)
	}
	nowNano.Store(baseNow.Add(30 * time.Second).UnixNano())
	svc2 := newSvc()
	poll2, err := svc2.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 (queue=%+v)", poll2, svc2.ListTVQueue())
	}

	// Both E01 and E02 subtitles must now be present in the library, and the download removed.
	gotSub1, err := os.ReadFile(ep1SubDest)
	if err != nil || !strings.Contains(string(gotSub1), "E01 sub") {
		t.Fatalf("expected E01 subtitle recovered at %q, content=%q err=%v", ep1SubDest, string(gotSub1), err)
	}
	gotSub2, err := os.ReadFile(ep2SubDest)
	if err != nil || !strings.Contains(string(gotSub2), "E02 sub") {
		t.Fatalf("expected E02 subtitle transferred at %q, content=%q err=%v", ep2SubDest, string(gotSub2), err)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 || removed[0] != "TV-MOVE-PACK-1" {
		t.Fatalf("expected client item removed only after E01 & E02 sidecars succeeded, removed=%v", removed)
	}
	for i, epRow := range epRows {
		gotEp, err := st.ReadQueries().GetEpisode(ctx, epRow.ID)
		if err != nil || !gotEp.EpisodeFileID.Valid {
			t.Fatalf("expected E0%d linked in DB, got %+v (err=%v)", i+1, gotEp, err)
		}
	}
}

// PR #6 Round-8 P0 (4877015318):
// Two NZBGet clients colliding on the same numeric DownloadID ("42") for different episodes of
// the same series must NOT let client 1's durable completion marker short-circuit or delete
// client 2's download without importing client 2's episode.
func TestTVCompletionMarkerScopedByClientIDPreventsCollidingNZBIDDeletion(t *testing.T) {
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
	_, _, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	clientRow1 := seedMockDownloadClientRow(t, st, "nzbget-1")
	clientRow2 := seedMockDownloadClientRow(t, st, "nzbget-2")
	for _, id := range []int64{clientRow1.ID, clientRow2.ID} {
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, id); err != nil {
			t.Fatalf("enable remove_completed_downloads for %d: %v", id, err)
		}
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ep1Dir := filepath.Join(dlDir, "nzb1-ep1")
	ep2Dir := filepath.Join(dlDir, "nzb2-ep2")
	seedFakeVideoFile(t, filepath.Join(ep1Dir, "Severance.S01E01.1080p.WEB-DL.x264-NZB1.mkv"), "ep1-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, filepath.Join(ep2Dir, "Severance.S01E02.1080p.WEB-DL.x264-NZB2.mkv"), "ep2-bytes", now.Add(-2*time.Minute))

	dl1 := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: clientRow1.ID, Name: clientRow1.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}
	dl2 := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: clientRow2.ID, Name: clientRow2.Name, Enabled: true, Priority: 2, RemoveCompletedDownloads: true},
	}
	// Each client reports its own generation; removal needs that generation's import record.
	added1, added2 := now.Add(-2*time.Hour), now.Add(-time.Hour)
	seedTVGrab(t, st, epRows[0].SeriesID, clientRow1.ID, "42", "Severance.S01E01.1080p.WEB-DL.x264-NZB1", epRows[0].ID)
	seedTVGrab(t, st, epRows[1].SeriesID, clientRow2.ID, "42", "Severance.S01E02.1080p.WEB-DL.x264-NZB2", epRows[1].ID)
	dl1.setItems(download.DownloadItem{
		DownloadID:   "42",
		AddedAt:      &added1,
		Title:        "Severance.S01E01.1080p.WEB-DL.x264-NZB1",
		Category:     "tv",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   ep1Dir,
		CanBeRemoved: true,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			if cfg.ID == clientRow1.ID {
				return dl1, nil
			}
			return dl2, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: client 1 imports E01 with numeric ID "42".
	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 1 {
		t.Fatalf("poll1.Imported = %d, want 1", poll1.Imported)
	}

	// Now client 2 finishes E02 under the SAME numeric ID "42".
	dl2.setItems(download.DownloadItem{
		DownloadID:   "42",
		AddedAt:      &added2,
		Title:        "Severance.S01E02.1080p.WEB-DL.x264-NZB2",
		Category:     "tv",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   ep2Dir,
		CanBeRemoved: true,
	})

	poll2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 (client 2 must import E02 instead of colliding with client 1)", poll2)
	}

	ep2, err := st.ReadQueries().GetEpisode(ctx, epRows[1].ID)
	if err != nil || !ep2.EpisodeFileID.Valid {
		t.Fatalf("expected E02 imported and linked in DB, got %+v (err=%v)", ep2, err)
	}
	if removed2 := dl2.snapshotRemoved(); len(removed2) != 1 || removed2[0] != "42" {
		t.Fatalf("expected client 2 item removed only after E02 import, removed=%v", removed2)
	}
}

// Two clients may report the same download ID, generation and title. One
// client's completed import record must not remove the other's download.
func TestTVRemovalProofIsScopedToTheClient(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	_, series, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	rows := []sqlc.DownloadClient{seedMockDownloadClientRow(t, st, "qbit-1"), seedMockDownloadClientRow(t, st, "qbit-2")}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	addedAt := now.Add(-time.Hour)
	const title = "Severance.S01E01.1080p.WEB-DL"
	clients := make(map[int64]*mockDownloadClient, len(rows))
	for i, row := range rows {
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, row.ID); err != nil {
			t.Fatal(err)
		}
		seedTVGrab(t, st, series.ID, row.ID, "77", title, epRows[0].ID)
		dir := filepath.Join(dlDir, row.Name)
		if i == 0 {
			seedFakeVideoFile(t, filepath.Join(dir, title+".mkv"), "episode one", now.Add(-time.Minute))
		} else if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		clients[row.ID] = &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Name: row.Name, Enabled: true, Priority: i + 1, RemoveCompletedDownloads: true}}
		clients[row.ID].setItems(download.DownloadItem{
			DownloadID: "77", Title: title, OutputPath: dir, Category: "tv", Protocol: domain.ProtocolTorrent,
			Status: download.ItemStatusCompleted, AddedAt: &addedAt, CanBeRemoved: true,
		})
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) { return clients[cfg.ID], nil },
		RootFolders: []string{tvRoot}, AllowedDownloadDirs: []string{dlDir}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if removed := clients[rows[0].ID].snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("first client's proven download removed = %v, want it removed", removed)
	}
	if removed := clients[rows[1].ID].snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("second client's unproven download was removed: %v", removed)
	}
}

// PR #6 Round-8 P0 (4877015330):
// With one episode, a sample video, and an unnumbered english.srt in the episode directory,
// retrying after a subtitle failure across restart must preserve the original single-video
// sidecar match (excluding the sample) and transfer english.srt before marking completion.
func TestTVSidecarRetryWithSampleVideoAndUnnumberedSubtitleAcrossRestart(t *testing.T) {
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
	dlRow := seedMockDownloadClientRow(t, st, "qbit-sample")
	seedTVGrab(t, st, seriesRow.ID, dlRow.ID, "TV-SAMPLE-SUB-1", "Severance.S01E01.1080p.WEB-DL.x264-GRP", epRows[0].ID)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seedSimpleTVNaming(t, st, baseNow)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	relDir := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP")
	epVid := filepath.Join(relDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	sampleVid := filepath.Join(relDir, "Severance.S01E01.sample.mkv")
	unnumberedSub := filepath.Join(relDir, "english.srt")
	seedFakeVideoFile(t, epVid, "main-episode-video", baseNow.Add(-2*time.Minute))
	seedFakeVideoFile(t, sampleVid, "sample-clip-bytes", baseNow.Add(-2*time.Minute))
	const subPayload = "1\n00:00:01,000 --> 00:00:02,000\nUnnumbered English sub\n"
	if err := os.WriteFile(unnumberedSub, []byte(subPayload), 0o644); err != nil {
		t.Fatal(err)
	}

	expectedSubDest := filepath.Join(seriesRow.Path, "Season 01", "Severance - S01E01 - Episode 1.srt")
	if err := os.MkdirAll(filepath.Join(expectedSubDest, "nested-blocker"), 0o755); err != nil {
		t.Fatal(err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}
	addedAt := baseNow.Add(-time.Hour)
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "TV-SAMPLE-SUB-1",
		AddedAt:      &addedAt,
		Title:        "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:     "tv",
		Protocol:     domain.ProtocolTorrent,
		Status:       download.ItemStatusCompleted,
		TotalSize:    4000,
		OutputPath:   relDir,
		CanBeRemoved: true,
	})

	newSvc := func() *scheduler.Service {
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   90 * time.Second, // stubSchedulerProber returns 30s for sample files
			Clock:               func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}

	// Attempt 1: video commits, unnumbered english.srt fails due to directory blocker.
	poll1, err := newSvc().RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1", poll1)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("download must NOT be removed while unnumbered subtitle failed, removed=%v", removed)
	}

	// Unblock and retry on a restarted service (sampleVid is still sitting in relDir!).
	if err := os.RemoveAll(expectedSubDest); err != nil {
		t.Fatal(err)
	}
	nowNano.Store(baseNow.Add(30 * time.Second).UnixNano())
	svcRestarted := newSvc()
	poll2, err := svcRestarted.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0", poll2)
	}

	gotSub, err := os.ReadFile(expectedSubDest)
	if err != nil {
		t.Fatalf("expected unnumbered english.srt transferred to %q despite sample video: %v", expectedSubDest, err)
	}
	if string(gotSub) != subPayload {
		t.Fatalf("subtitle content = %q, want %q", string(gotSub), subPayload)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 || removed[0] != "TV-SAMPLE-SUB-1" {
		t.Fatalf("expected client item removed after subtitle recovery, removed=%v", removed)
	}
}

// PR #6 Round-8 P0 (4877015338):
// When the organized subtitle path is a symlink pointing to another regular file inside the
// series directory (e.g. an episode video), sidecar retry must reject the symlink leaf and
// leave the target episode bytes completely intact.
func TestTVSidecarImportRejectsSymlinkLeafPointingInsideSeriesDir(t *testing.T) {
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
	_, seriesRow, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit-symlink-sub")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seedSimpleTVNaming(t, st, now)
	relDir := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-SYMLINK")
	epVid := filepath.Join(relDir, "Severance.S01E01.1080p.WEB-DL.x264-SYMLINK.mkv")
	epSub := filepath.Join(relDir, "Severance.S01E01.1080p.WEB-DL.x264-SYMLINK.en.srt")
	seedFakeVideoFile(t, epVid, "ep1-video-bytes", now.Add(-2*time.Minute))
	if err := os.WriteFile(epSub, []byte("attacker-subtitle-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	seasonDir := filepath.Join(seriesRow.Path, "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	protectedFile := filepath.Join(seasonDir, "Protected-Episode.mkv")
	const protectedContent = "precious-library-episode-bytes"
	if err := os.WriteFile(protectedFile, []byte(protectedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkSubDest := filepath.Join(seasonDir, "Severance - S01E01 - Episode 1.en.srt")
	if err := os.Symlink(protectedFile, symlinkSubDest); err != nil {
		if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, os.ErrPermission) {
			t.Skipf("symlinks unsupported or unprivileged: %v", err)
		}
		t.Fatalf("Symlink: %v", err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}
	addedAt := now.Add(-time.Hour)
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "TV-SYMLINK-SUB-1",
		AddedAt:      &addedAt,
		Title:        "Severance.S01E01.1080p.WEB-DL.x264-SYMLINK",
		Category:     "tv",
		Protocol:     domain.ProtocolTorrent,
		Status:       download.ItemStatusCompleted,
		TotalSize:    4000,
		OutputPath:   relDir,
		CanBeRemoved: true,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Attempt 1: the symlink subtitle leaf is rejected, and with it its video.
	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1", poll1)
	}

	ep, err := st.ReadQueries().GetEpisode(ctx, episodes[0].ID)
	if err != nil || ep.EpisodeFileID.Valid {
		t.Fatalf("episode video committed without its subtitle: %+v, %v", ep, err)
	}

	// Attempt 2: the retry MUST ALSO reject the symlink subtitle leaf and keep protectedFile intact.
	poll2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 0 || poll2.Blocked != 1 {
		t.Fatalf("poll2 = %+v, want Imported=0 Blocked=1 on symlink subtitle leaf", poll2)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("client item must NOT be removed while symlink subtitle leaf blocks retry, removed=%v", removed)
	}
	gotProtected, err := os.ReadFile(protectedFile)
	if err != nil {
		t.Fatalf("read protectedFile: %v", err)
	}
	if string(gotProtected) != protectedContent {
		t.Fatalf("protectedFile was modified! got %q, want %q", string(gotProtected), protectedContent)
	}
	linfo, err := os.Lstat(symlinkSubDest)
	if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected symlink leaf untouched, lstat info=%v err=%v", linfo, err)
	}

	// Without the symlink the same download imports: it was the refusal.
	if err := os.Remove(symlinkSubDest); err != nil {
		t.Fatal(err)
	}
	poll3, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil || poll3.Imported != 1 {
		t.Fatalf("poll3 = %+v, %v; want the episode imported once the symlink is gone", poll3, err)
	}
	if got, err := os.ReadFile(symlinkSubDest); err != nil || string(got) != "attacker-subtitle-payload" {
		t.Fatalf("installed subtitle = %q, %v", got, err)
	}
	if ep, err := st.ReadQueries().GetEpisode(ctx, episodes[0].ID); err != nil || !ep.EpisodeFileID.Valid {
		t.Fatalf("episode not linked after the retry: %+v, %v", ep, err)
	}
}

// PR #6 Round-8 P1 (4877015549):
// Live refresh must apply progress from a responsive first client immediately rather than
// buffering it until a slow second client exhausts the refresh context deadline.
func TestRefreshActiveDownloadsAppliesHealthyClientDespiteSlowClient(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(movieRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, _ = seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	fastRow := seedMockDownloadClientRow(t, st, "fast-client")
	slowRow := seedMockDownloadClientRow(t, st, "slow-client")

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	fastClient := &blockingMockDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: fastRow.ID, Name: fastRow.Name, Enabled: true, Priority: 1},
		},
	}
	fastClient.setItems(download.DownloadItem{
		DownloadID:    "FAST-DL-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-GRP",
		Category:      "movies",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 800,
	})

	var blockSlow atomic.Bool
	slowEntered := make(chan struct{})
	releaseSlow := make(chan struct{})
	slowClient := &blockingMockDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: slowRow.ID, Name: slowRow.Name, Enabled: true, Priority: 2},
		},
	}
	slowClient.onGetItems = func(callCtx context.Context) ([]download.DownloadItem, error) {
		if blockSlow.Load() {
			select {
			case <-slowEntered:
			default:
				close(slowEntered)
			}
			select {
			case <-releaseSlow:
				return nil, nil
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
		}
		return nil, nil
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			if cfg.ID == fastRow.ID {
				return fastClient, nil
			}
			return slowClient, nil
		},
		RootFolders: []string{movieRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Seed queue with initial RemainingSize=800.
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("seed poll: %v", err)
	}

	// Advance progress on fast client to RemainingSize=200 while slow client blocks until released.
	fastClient.setItems(download.DownloadItem{
		DownloadID:    "FAST-DL-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-GRP",
		Category:      "movies",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 200,
	})
	blockSlow.Store(true)
	nowNano.Store(baseNow.Add(15 * time.Second).UnixNano())

	shortCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		svc.RefreshActiveDownloadsIfStale(shortCtx, 2*time.Second)
	}()

	// Wait until slowClient is confirmed blocked inside GetItems.
	select {
	case <-slowEntered:
	case <-time.After(2 * time.Second):
		close(releaseSlow)
		t.Fatalf("timed out waiting for slowClient.GetItems to block")
	}

	// Observe fast-client progress strictly WHILE slowClient is still blocked.
	deadline := time.Now().Add(2 * time.Second)
	observed := false
	for time.Now().Before(deadline) {
		queue := svc.TrackedDownloads()
		if len(queue) == 1 && queue[0].ID == "FAST-DL-1" && queue[0].SizeLeft == 200 {
			observed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-refreshDone:
		t.Fatalf("RefreshActiveDownloadsIfStale returned before slowClient was unblocked")
	default:
	}
	close(releaseSlow)
	select {
	case <-refreshDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for RefreshActiveDownloadsIfStale to finish after releasing slowClient")
	}
	if !observed {
		t.Fatalf("expected fast client SizeLeft=200 to be observable while slowClient was still blocked; final queue=%+v", svc.TrackedDownloads())
	}

	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET priority = 2 WHERE id = ?`, fastRow.ID); err != nil {
		t.Fatal(err)
	}
	slowClient.onGetItems = func(callCtx context.Context) ([]download.DownloadItem, error) {
		<-callCtx.Done()
		return nil, callCtx.Err()
	}
	fastClient.setItems(download.DownloadItem{
		DownloadID: "FAST-DL-1", Category: "movies", Status: download.ItemStatusDownloading,
		TotalSize: 1000, RemainingSize: 100,
	})
	nowNano.Store(baseNow.Add(30 * time.Second).UnixNano())
	refreshCtx, cancelRefresh := context.WithTimeout(ctx, 2*time.Second)
	defer cancelRefresh()
	svc.RefreshActiveDownloadsIfStale(refreshCtx, 2*time.Second)
	if queue := svc.TrackedDownloads(); len(queue) != 1 || queue[0].SizeLeft != 100 {
		t.Fatalf("first client's timeout prevented the later client from updating progress: %+v", queue)
	}
}

// PR #6 Round-8 P1 (4877015562):
// When grab-space checks are enabled and the disk probe fails, SearchSeries must refuse to grab
// and report the probe error; when skipFreeSpaceCheckWhenGrabbing=true, the probe is skipped and
// the release is grabbed.
func TestTVGrabFreeSpaceProbeFailureBlocksGrabsUnlessCheckDisabled(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	var backendURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test.org4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-PROBEERR</title>
  <guid>probe-err-guid-1</guid>
  <enclosure url="%s/download/probe.torrent" length="%d" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="1"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"/>
</item>
</channel></rss>`, backendURL, int64(50*1024*1024))
	}))
	defer backend.Close()
	backendURL = backend.URL
	seedTorznabIndexer(t, st, "probe-idx", backendURL, 25)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	probeErr := errors.New("simulated statfs I/O failure")
	var probeCalls atomic.Int32
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			RootFolders: []string{tvRoot},
			Clock:       func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(string) (int64, error) {
			probeCalls.Add(1)
			return 0, probeErr
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default (skipFreeSpaceCheckWhenGrabbing=false): probe failure must block grab and return error.
	probeCalls.Store(0)
	grabbed, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err == nil || !errors.Is(err, probeErr) {
		t.Fatalf("SearchSeries with failing disk probe err = %v, want wrapped %v", err, probeErr)
	}
	if grabbed != 0 {
		t.Fatalf("expected 0 grabs when disk probe fails and grab-space check is enabled, got %d", grabbed)
	}
	if probeCalls.Load() == 0 {
		t.Fatalf("expected FreeSpaceProvider to be invoked when skipFreeSpaceCheckWhenGrabbing=false")
	}

	// 2. Explicit skipFreeSpaceCheckWhenGrabbing=true: probe is bypassed and grab succeeds.
	skipCfg, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenGrabbing": true,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(skipCfg),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	probeCalls.Store(0)
	grabbedSkipped, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries with skipFreeSpaceCheckWhenGrabbing=true: %v", err)
	}
	if grabbedSkipped != 1 {
		t.Fatalf("expected 1 grab when skipFreeSpaceCheckWhenGrabbing=true, got %d", grabbedSkipped)
	}
	if calls := probeCalls.Load(); calls != 0 {
		t.Fatalf("expected FreeSpaceProvider NOT to be invoked when skipFreeSpaceCheckWhenGrabbing=true, got %d calls", calls)
	}
}

// PR #6 Round-8 P1 (4877015577):
// When Season 02 sits on a separate mount from the series directory, validateTVImportFreeSpace
// must evaluate available space on Season 02's filesystem rather than the series directory mount.
func TestTVImportFreeSpaceChecksPerDestinationFilesystem(t *testing.T) {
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
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 2, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit-season-mount")

	season2Dir := filepath.Join(seriesRow.Path, "Season 02")
	if err := os.MkdirAll(season2Dir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seedSimpleTVNaming(t, st, now)
	relDir := filepath.Join(dlDir, "Severance.S02E01.1080p.WEB-DL.x264-MOUNT")
	seedFakeVideoFile(t, filepath.Join(relDir, "Severance.S02E01.1080p.WEB-DL.x264-MOUNT.mkv"), "season2-ep1", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-SEASON2-MOUNT-1",
		Title:      "Severance.S02E01.1080p.WEB-DL.x264-MOUNT",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  1000,
		OutputPath: relDir,
	})

	var seriesMountAvail, season2MountAvail atomic.Int64
	resolvedSeason2Dir, _ := filepath.EvalSymlinks(season2Dir)
	isSeason2Path := func(p string) bool {
		clean := filepath.Clean(p)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			clean = resolved
		}
		for _, base := range []string{filepath.Clean(season2Dir), filepath.Clean(resolvedSeason2Dir)} {
			if base != "" && base != "." && (clean == base || strings.HasPrefix(clean, base+string(filepath.Separator))) {
				return true
			}
		}
		return false
	}

	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		},
		scheduler.WithSameFilesystemProvider(func(a, b string) (bool, error) {
			return isSeason2Path(a) == isSeason2Path(b), nil
		}),
		scheduler.WithFreeSpaceProvider(func(path string) (int64, error) {
			if isSeason2Path(path) {
				return season2MountAvail.Load(), nil
			}
			return seriesMountAvail.Load(), nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Series mount has 500 MiB free, but Season 02 mount only has 10 MiB (< 100 MiB default reserve) -> MUST block.
	seriesMountAvail.Store(500 * 1024 * 1024)
	season2MountAvail.Store(10 * 1024 * 1024)
	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1 when Season 02 mount is below reserve", poll1)
	}

	// Case 2: Series mount has only 10 MiB free, but Season 02 mount has 500 MiB free -> MUST succeed!
	seriesMountAvail.Store(10 * 1024 * 1024)
	season2MountAvail.Store(500 * 1024 * 1024)
	poll2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 when Season 02 mount has ample free space", poll2)
	}
}

// PR #6 Round-8 P1 (4877015593) & Local P0 #1:
// Corrupt JSON or incomplete JSON ({}) in TV or Movie durable completion markers must NOT be
// treated as completed in either full poll or live refresh, and must never authorize client removal.
func TestTVAndMovieCorruptOrIncompleteCompletionMarkersStayPending(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	movieRoot := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, movieRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	_, _ = seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit-corrupt-marker")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	var getItemsCalls atomic.Int32
	dlClient := &blockingMockDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
		},
	}
	dlClient.onGetItems = func(ctx context.Context) ([]download.DownloadItem, error) {
		getItemsCalls.Add(1)
		return dlClient.mockDownloadClient.GetItems(ctx)
	}
	makeItems := func(status download.ItemStatus, remaining int64) []download.DownloadItem {
		return []download.DownloadItem{
			{
				DownloadID:    "TV-CORRUPT-1",
				Title:         "Severance.S01E01.1080p.WEB-DL.x264-C1",
				Category:      "tv",
				Protocol:      domain.ProtocolTorrent,
				Status:        status,
				TotalSize:     1000,
				RemainingSize: remaining,
				CanBeRemoved:  true,
			},
			{
				DownloadID:    "TV-EMPTY-2",
				Title:         "Severance.S01E02.1080p.WEB-DL.x264-C2",
				Category:      "tv",
				Protocol:      domain.ProtocolTorrent,
				Status:        status,
				TotalSize:     1000,
				RemainingSize: remaining,
				CanBeRemoved:  true,
			},
			{
				DownloadID:    "MV-CORRUPT-1",
				Title:         "Arrival.2016.1080p.WEB-DL.x264-C1",
				Category:      "movies",
				Protocol:      domain.ProtocolTorrent,
				Status:        status,
				TotalSize:     1000,
				RemainingSize: remaining,
				CanBeRemoved:  true,
			},
			{
				DownloadID:    "MV-EMPTY-2",
				Title:         "Arrival.2016.1080p.BluRay.x264-C2",
				Category:      "movies",
				Protocol:      domain.ProtocolTorrent,
				Status:        status,
				TotalSize:     1000,
				RemainingSize: remaining,
				CanBeRemoved:  true,
			},
		}
	}
	// Seed all 4 items as active downloading first so HasActiveDownloads() is true and
	// RefreshActiveDownloadsIfStale genuinely polls and inspects the malformed markers.
	dlClient.setItems(makeItems(download.ItemStatusDownloading, 500)...)

	var nowNano atomic.Int64
	nowNano.Store(now.UnixNano())

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot, movieRoot},
		Clock:               func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("seed RefreshMonitoredDownloads: %v", err)
	}
	if len(svc.ListTVQueue()) != 2 || len(svc.TrackedDownloads()) != 2 {
		t.Fatalf("expected 2 TV + 2 movie active downloads seeded, got tv=%d movie=%d", len(svc.ListTVQueue()), len(svc.TrackedDownloads()))
	}

	// Now insert invalid JSON and empty JSON completion markers and flip all 4 items to Completed.
	badMarkers := map[string]string{
		fmt.Sprintf("tv:download_import_complete:%d:TV-CORRUPT-1", dlRow.ID):    "{not-json",
		fmt.Sprintf("tv:download_import_complete:%d:TV-EMPTY-2", dlRow.ID):      "{}",
		fmt.Sprintf("movie:download_import_complete:%d:MV-CORRUPT-1", dlRow.ID): "{not-json",
		fmt.Sprintf("movie:download_import_complete:%d:MV-EMPTY-2", dlRow.ID):   "{}",
	}
	for k, v := range badMarkers {
		if _, err := st.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
			CacheKey:    k,
			PayloadJson: v,
			Etag:        "",
			FetchedAt:   nowStr,
			ExpiresAt:   "9999-12-31T23:59:59Z",
		}); err != nil {
			t.Fatalf("seed marker %s: %v", k, err)
		}
	}
	dlClient.setItems(makeItems(download.ItemStatusCompleted, 0)...)

	// Live refresh: must actually poll dlClient, inspect all 4 markers, and leave all 4 items present and non-Imported.
	pollsBeforeLive := getItemsCalls.Load()
	nowNano.Store(now.Add(15 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	if getItemsCalls.Load() <= pollsBeforeLive {
		t.Fatalf("expected RefreshActiveDownloadsIfStale to poll dlClient (before=%d after=%d)", pollsBeforeLive, getItemsCalls.Load())
	}
	tvQueue := svc.ListTVQueue()
	movieQueue := svc.TrackedDownloads()
	if len(tvQueue) != 2 || len(movieQueue) != 2 {
		t.Fatalf("expected all 4 items preserved after live refresh, got tv=%d movie=%d", len(tvQueue), len(movieQueue))
	}
	for _, q := range tvQueue {
		if q.State == domain.TrackedDownloadStateImported {
			t.Fatalf("TV item %s unexpectedly marked Imported by live refresh on corrupt/empty marker", q.ID)
		}
	}
	for _, q := range movieQueue {
		if q.State == domain.TrackedDownloadStateImported {
			t.Fatalf("Movie item %s unexpectedly marked Imported by live refresh on corrupt/empty marker", q.ID)
		}
	}

	// Full poll: must ALSO NOT mark any of the 4 items Imported or remove any of them!
	nowNano.Store(now.Add(30 * time.Second).UnixNano())
	fullPoll, err := svc.RefreshMonitoredDownloads(ctx)
	for _, detail := range []string{
		"decode movie download completion marker", "incomplete movie download completion marker",
		"decode tv download completion marker", "incomplete tv download completion marker",
	} {
		if err == nil || !strings.Contains(err.Error(), detail) {
			t.Fatalf("full poll = %+v, %v; want reconciliation error containing %q", fullPoll, err, detail)
		}
	}
	if fullPoll.Polled != 4 {
		t.Fatalf("full poll = %+v; want all four items checked despite reconciliation errors", fullPoll)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("corrupt/incomplete completion markers must NEVER authorize client removal, removed=%v", removed)
	}
	tvQueue = svc.ListTVQueue()
	movieQueue = svc.TrackedDownloads()
	if len(tvQueue) != 2 || len(movieQueue) != 2 {
		t.Fatalf("expected all 4 items preserved after full poll, got tv=%d movie=%d", len(tvQueue), len(movieQueue))
	}
	for _, q := range tvQueue {
		if q.State == domain.TrackedDownloadStateImported {
			t.Fatalf("TV item %s unexpectedly marked Imported on corrupt/empty marker", q.ID)
		}
	}
	for _, q := range movieQueue {
		if q.State == domain.TrackedDownloadStateImported {
			t.Fatalf("Movie item %s unexpectedly marked Imported on corrupt/empty marker", q.ID)
		}
	}
}

// PR #6 Round-8 P1 (4877015606):
// On a single-file download where the parent directory is searchable (0111) but unreadable,
// os.ReadDir(parentDir) failure must propagate an error instead of treating the sidecar pool
// as empty and marking completion.
func TestTVSingleFileSidecarPlanningPropagatesReadDirError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permission test requires a non-root user")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	restrictedDir := filepath.Join(dlDir, "unreadable-parent")
	for _, d := range []string{tvRoot, restrictedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { _ = os.Chmod(restrictedDir, 0o755) }()

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit-readdir")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Single-file download + sidecar sitting inside restrictedDir.
	vidPath := filepath.Join(restrictedDir, "Severance.S01E01.1080p.WEB-DL.x264-RDIR.mkv")
	subPath := filepath.Join(restrictedDir, "Severance.S01E01.1080p.WEB-DL.x264-RDIR.en.srt")
	seedFakeVideoFile(t, vidPath, "video-bytes", now.Add(-2*time.Minute))
	if err := os.WriteFile(subPath, []byte("subtitle-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate an already-committed episode file (with episode-level history, no completion marker,
	// and no durable pending_sidecars row) so sidecar planning must read the single-file parent.
	destVid := filepath.Join(seriesRow.Path, "Season 01", "Severance - S01E01 - Episode 1.mkv")
	seedFakeVideoFile(t, destVid, "video-bytes", now.Add(-1*time.Minute))
	efRow, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:         seriesRow.ID,
		SeasonNumber:     1,
		RelativePath:     filepath.ToSlash(filepath.Join("Season 01", "Severance - S01E01 - Episode 1.mkv")),
		Path:             destVid,
		Size:             int64(len("video-bytes")),
		DateAdded:        nowStr,
		QualityJson:      `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson:    `[{"id":1,"name":"English"}]`,
		OriginalFilePath: filepath.Base(vidPath),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = ? WHERE id = ?`, efRow.ID, epRows[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
		SeriesID:      sql.NullInt64{Int64: seriesRow.ID, Valid: true},
		EpisodeID:     sql.NullInt64{Int64: epRows[0].ID, Valid: true},
		SourceTitle:   "Severance.S01E01.1080p.WEB-DL.x264-RDIR",
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
		Date:          nowStr,
		EventType:     string(domain.HistoryEventImported),
		DataJson:      fmt.Sprintf(`{"episodeIds":[%d],"downloadClientId":%d}`, epRows[0].ID, dlRow.ID),
		DownloadID:    "TV-READDIR-1",
	}); err != nil {
		t.Fatal(err)
	}

	// Remove read permission from parent dir while keeping execute/search permission (0111).
	if err := os.Chmod(restrictedDir, 0o111); err != nil {
		t.Fatalf("chmod 0111: %v", err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}
	addedAt := now.Add(-time.Hour)
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "TV-READDIR-1",
		AddedAt:      &addedAt,
		Title:        "Severance.S01E01.1080p.WEB-DL.x264-RDIR",
		Category:     "tv",
		Protocol:     domain.ProtocolTorrent,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   vidPath,
		CanBeRemoved: true,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{restrictedDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1 when os.ReadDir(parentDir) fails", pollRes)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("download must NOT be removed when sidecar directory cannot be listed, removed=%v", removed)
	}
	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 {
		t.Fatalf("expected 1 blocked TV queue item, got %d", len(tvQueue))
	}
	var allMsgs []string
	for _, sm := range tvQueue[0].StatusMessages {
		allMsgs = append(allMsgs, sm.Title)
		allMsgs = append(allMsgs, sm.Messages...)
	}
	joined := strings.Join(allMsgs, " | ")
	if !strings.Contains(joined, "read sidecar directory") {
		t.Fatalf("expected StatusMessages to report 'read sidecar directory' failure, got: %q", joined)
	}
}

// PR #6 Round-8 P1 (4877015625):
// When an existing regular subtitle already sits at the retry destination, a failed retry
// must preserve the existing subtitle intact, and a successful retry must stage-replace it
// while moving the previous subtitle into the configured TV recycle bin.
func TestTVLegacySidecarRetryPreservesBothCopiesWithoutBinding(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permission test requires a non-root user")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	recycleBin := filepath.Join(tmp, "tv-recycle")
	for _, d := range []string{tvRoot, dlDir, recycleBin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit-recycle-sub")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)
	seedSimpleTVNaming(t, st, now)

	// Configure TV recycle bin and disable hardlinks so subtitle stages via copy.
	tvMM, _ := json.Marshal(map[string]any{
		"recycleBin":                      recycleBin,
		"copyUsingHardlinks":              false,
		"enableCompletedDownloadHandling": true,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvMM),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	relDir := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-RECY")
	vidPath := filepath.Join(relDir, "Severance.S01E01.1080p.WEB-DL.x264-RECY.mkv")
	subPath := filepath.Join(relDir, "Severance.S01E01.1080p.WEB-DL.x264-RECY.en.srt")
	seedFakeVideoFile(t, vidPath, "video-bytes", now.Add(-2*time.Minute))
	const newSubPayload = "1\n00:00:01,000 --> 00:00:02,000\nNEW subtitle\n"
	if err := os.WriteFile(subPath, []byte(newSubPayload), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(subPath, 0o644) }()

	// Seed already-committed episode file AND an existing regular subtitle at destination.
	destVid := filepath.Join(seriesRow.Path, "Season 01", "Severance - S01E01 - Episode 1.mkv")
	destSub := filepath.Join(seriesRow.Path, "Season 01", "Severance - S01E01 - Episode 1.en.srt")
	seedFakeVideoFile(t, destVid, "video-bytes", now.Add(-1*time.Minute))
	const oldSubPayload = "1\n00:00:01,000 --> 00:00:02,000\nOLD precious subtitle\n"
	if err := os.WriteFile(destSub, []byte(oldSubPayload), 0o644); err != nil {
		t.Fatal(err)
	}

	efRow, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:         seriesRow.ID,
		SeasonNumber:     1,
		RelativePath:     filepath.ToSlash(filepath.Join("Season 01", "Severance - S01E01 - Episode 1.mkv")),
		Path:             destVid,
		Size:             int64(len("video-bytes")),
		DateAdded:        nowStr,
		QualityJson:      `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson:    `[{"id":1,"name":"English"}]`,
		OriginalFilePath: filepath.Base(vidPath),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = ? WHERE id = ?`, efRow.ID, epRows[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
		SeriesID:      sql.NullInt64{Int64: seriesRow.ID, Valid: true},
		EpisodeID:     sql.NullInt64{Int64: epRows[0].ID, Valid: true},
		SourceTitle:   "Severance.S01E01.1080p.WEB-DL.x264-RECY",
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
		Date:          nowStr,
		EventType:     string(domain.HistoryEventImported),
		DataJson:      fmt.Sprintf(`{"episodeIds":[%d],"downloadClientId":%d}`, epRows[0].ID, dlRow.ID),
		DownloadID:    "TV-RECY-SUB-1",
	}); err != nil {
		t.Fatal(err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	addedAt := now.Add(-time.Hour)
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-RECY-SUB-1",
		AddedAt:    &addedAt,
		Title:      "Severance.S01E01.1080p.WEB-DL.x264-RECY",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  2000,
		OutputPath: relDir,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Make incoming subtitle unreadable so staging copy fails: OLD subtitle must remain intact!
	if err := os.Chmod(subPath, 0o000); err != nil {
		t.Fatal(err)
	}
	pollFail, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("pollFail: %v", err)
	}
	if pollFail.Imported != 0 || pollFail.Blocked != 1 {
		t.Fatalf("pollFail = %+v, want Imported=0 Blocked=1", pollFail)
	}
	gotOld, err := os.ReadFile(destSub)
	if err != nil || string(gotOld) != oldSubPayload {
		t.Fatalf("existing subtitle must remain intact on failed retry: got=%q err=%v", string(gotOld), err)
	}

	// Restoring readability does not establish which video this subtitle is for.
	if err := os.Chmod(subPath, 0o644); err != nil {
		t.Fatal(err)
	}
	pollOK, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("pollOK: %v", err)
	}
	if pollOK.Imported != 0 || pollOK.Blocked != 1 {
		t.Fatalf("legacy retry = %+v, want Imported=0 Blocked=1", pollOK)
	}
	if got, err := os.ReadFile(destSub); err != nil || string(got) != oldSubPayload {
		t.Fatalf("installed subtitle was not preserved: %q, %v", got, err)
	}
	if got, err := os.ReadFile(subPath); err != nil || string(got) != newSubPayload {
		t.Fatalf("source subtitle was not preserved: %q, %v", got, err)
	}

	// Once an identical copy is installed (for example by an earlier attempt or
	// Manual Import), nothing is left to transfer and the download completes.
	if err := os.WriteFile(destSub, []byte(newSubPayload), 0o644); err != nil {
		t.Fatal(err)
	}
	if pollDone, err := svc.RefreshMonitoredDownloads(ctx); err != nil || pollDone.Imported != 1 || pollDone.Blocked != 0 {
		t.Fatalf("retry with the subtitle already installed = %+v, %v; want imported", pollDone, err)
	}
	if got, err := os.ReadFile(subPath); err != nil || string(got) != newSubPayload {
		t.Fatalf("source subtitle changed without a transfer: %q, %v", got, err)
	}
}

// Local P0 #1 (Part A):
// Two movie download clients colliding on the same numeric DownloadID ("77") must NOT let
// client 1's completion short-circuit or delete client 2's download without importing client 2's movie.
func TestMovieCompletionMarkerScopedByClientIDPreventsCollidingNZBIDDeletion(t *testing.T) {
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
	qp, movieA := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	movieBDir := filepath.Join(movieRoot, "Dune (2021)")
	if err := os.MkdirAll(movieBDir, 0o750); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	relDateB := time.Date(2021, 6, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	movieB, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              438631,
		ImdbID:              "tt1160419",
		Title:               "Dune",
		OriginalTitle:       "Dune",
		SortTitle:           "dune",
		CleanTitle:          "dune",
		Year:                2021,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                movieBDir,
		RootFolderPath:      movieRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  int64(domain.LanguageEnglish.ID),
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		InCinemas:           sql.NullString{String: relDateB, Valid: true},
		PhysicalRelease:     sql.NullString{String: relDateB, Valid: true},
		DigitalRelease:      sql.NullString{String: relDateB, Valid: true},
		AddedAt:             now.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("CreateMovie movieB: %v", err)
	}
	clientRow1 := seedMockDownloadClientRow(t, st, "nzbget-mv-1")
	clientRow2 := seedMockDownloadClientRow(t, st, "nzbget-mv-2")
	for _, id := range []int64{clientRow1.ID, clientRow2.ID} {
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}

	dirA := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-NZB1")
	dirB := filepath.Join(dlDir, "Dune.2021.1080p.WEB-DL.x264-NZB2")
	seedFakeVideoFile(t, filepath.Join(dirA, "Arrival.2016.1080p.WEB-DL.x264-NZB1.mkv"), "arrival-bytes", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, filepath.Join(dirB, "Dune.2021.1080p.WEB-DL.x264-NZB2.mkv"), "dune-bytes", now.Add(-2*time.Minute))

	dl1 := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: clientRow1.ID, Name: clientRow1.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
	}
	dl2 := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: clientRow2.ID, Name: clientRow2.Name, Enabled: true, Priority: 2, RemoveCompletedDownloads: true},
	}
	dl1.setItems(download.DownloadItem{
		DownloadID:   "77",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-NZB1",
		Category:     "movies",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   dirA,
		CanBeRemoved: true,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			if cfg.ID == clientRow1.ID {
				return dl1, nil
			}
			return dl2, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{movieRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil || poll1.Imported != 1 {
		t.Fatalf("poll1 = %+v err=%v, want Imported=1", poll1, err)
	}
	filesA, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieA.ID)
	if err != nil || len(filesA) != 1 {
		t.Fatalf("expected Movie A imported, got %d files (err=%v)", len(filesA), err)
	}

	// Now client 2 completes Movie B under the SAME numeric DownloadID "77".
	dl2.setItems(download.DownloadItem{
		DownloadID:   "77",
		Title:        "Dune.2021.1080p.WEB-DL.x264-NZB2",
		Category:     "movies",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   dirB,
		CanBeRemoved: true,
	})

	poll2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 for client 2 Movie B", poll2)
	}
	filesB, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieB.ID)
	if err != nil || len(filesB) != 1 {
		t.Fatalf("expected Movie B imported despite colliding DownloadID 77, got %d files (err=%v)", len(filesB), err)
	}
	if removed2 := dl2.snapshotRemoved(); len(removed2) != 1 || removed2[0] != "77" {
		t.Fatalf("expected client 2 item removed after Movie B import, removed=%v", removed2)
	}
}

func TestFullMoviePollOnlyHonorsCompletionMarkerForMatchingItemAndMovie(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	root := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	_, movie := seedTestProfileAndMovie(t, st, root, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "movie-marker")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}

	addedAt := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	replacementAt := addedAt.Add(time.Hour)
	const title = "Arrival.2016.1080p.WEB-DL"
	var items []download.DownloadItem
	for _, entry := range []struct {
		id, title string
		addedAt   *time.Time
	}{
		{"MATCHED", title, &addedAt},
		{"UNMATCHED", "Not.In.Library.2026.1080p.WEB-DL", &addedAt},
		{"NEW-ITEM", title, &replacementAt},
		{"NO-CLIENT-TIME", title, nil},
		{"UNBOUND-MARKER", title, &addedAt},
	} {
		items = append(items, download.DownloadItem{
			DownloadID: entry.id, Title: entry.title, AddedAt: entry.addedAt,
			Protocol: domain.ProtocolTorrent, Status: download.ItemStatusCompleted, CanBeRemoved: true,
		})
		markerTime := addedAt.Format(time.RFC3339)
		if entry.id == "UNBOUND-MARKER" {
			markerTime = ""
		}
		if _, err := st.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
			CacheKey:    fmt.Sprintf("movie:download_import_complete:%d:%s", dlRow.ID, entry.id),
			PayloadJson: fmt.Sprintf(`{"clientId":%d,"movieId":%d,"downloadId":%q,"itemTimestamp":%q}`, dlRow.ID, movie.ID, entry.id, markerTime),
			FetchedAt:   addedAt.Add(time.Minute).Format(time.RFC3339),
			ExpiresAt:   "9999-12-31T23:59:59Z",
		}); err != nil {
			t.Fatal(err)
		}
	}
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true}}
	client.setItems(items...)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, RootFolders: []string{root},
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if poll, err := svc.RefreshMonitoredDownloads(ctx); err != nil || poll.Polled != len(items) || poll.Blocked != len(items)-1 {
		t.Fatalf("poll = %+v, %v; want items without matching completion blocked", poll, err)
	}
	if removed := client.snapshotRemoved(); len(removed) != 1 || removed[0] != "MATCHED" {
		t.Fatalf("removed = %v; want only the item matching the completion marker removed", removed)
	}
}

// Local P0 #1 (Part B):
// When movie ImportDownload commits the movie file and writes HistoryEventImported, then fails
// post-commit source cleanup:
//  1. Notification & EventMovieFile SSE ARE emitted immediately on attempt 1 (not lost on retry).
//  2. Neither full poll nor live refresh short-circuits to Imported or deletes client data while
//     cleanup is pending (even across restart).
//  3. Once unblocked, retry finishes cleanup, persists durable completion, removes client item,
//     and does NOT duplicate notifications or EventMovieFile SSE.
func TestMoviePostCommitCleanupFailureRetainsPendingStateEmitsEffectsAndRecovers(t *testing.T) {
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
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "nzbget-mv-postcommit")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, dlRow.ID); err != nil {
		t.Fatal(err)
	}

	var webhookMu sync.Mutex
	var webhookHits int
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		webhookMu.Lock()
		webhookHits++
		webhookMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSrv.Close()
	seedWebhookNotification(t, st, webhookSrv.URL)

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	relDir := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-POSTCOMMIT")
	srcVid := filepath.Join(relDir, "Arrival.2016.1080p.WEB-DL.x264-POSTCOMMIT.mkv")
	seedFakeVideoFile(t, srcVid, "arrival-postcommit-bytes", baseNow.Add(-2*time.Minute))
	cleanupBlocked := true
	var cleanupAttempts int
	var heldSource string

	var getItemsCalls atomic.Int32
	dlClient := &blockingMockDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true},
		},
	}
	dlClient.onGetItems = func(ctx context.Context) ([]download.DownloadItem, error) {
		getItemsCalls.Add(1)
		return dlClient.mockDownloadClient.GetItems(ctx)
	}
	addedAt := baseNow.Add(-time.Hour)
	postCommitItem := download.DownloadItem{
		DownloadID:   "MV-POSTCOMMIT-1",
		AddedAt:      &addedAt,
		Title:        "Arrival.2016.1080p.WEB-DL.x264-POSTCOMMIT",
		Category:     "movies",
		Protocol:     domain.ProtocolUsenet,
		Status:       download.ItemStatusCompleted,
		TotalSize:    2000,
		OutputPath:   relDir,
		CanMoveFiles: true,
		CanBeRemoved: true,
	}
	dlClient.setItems(postCommitItem)

	resolvedRelDir, err := filepath.EvalSymlinks(relDir)
	if err != nil {
		t.Fatal(err)
	}
	newImp := func() *importer.Importer {
		cfg := importer.DefaultConfig()
		cfg.ReadinessAge = 5 * time.Second
		cfg.SampleMinDuration = 1 * time.Second
		cfg.Clock = func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }
		cfg.FS = hookfs.CrossDevice(resolvedRelDir, func(op, from, _ string) error {
			if op == "remove" && filepath.Base(from) == filepath.Base(srcVid) {
				cleanupAttempts++
				if from != srcVid {
					heldSource = from
				}
				if cleanupBlocked {
					return &os.PathError{Op: "remove", Path: from, Err: os.ErrPermission}
				}
			}
			return nil
		})
		return importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg)
	}

	bus := scheduler.NewEventBus()
	eventsCh, unsub := bus.Subscribe(32)
	defer unsub()

	newSvc := func() *scheduler.Service {
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:    st,
			EventBus: bus,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			Importer:            newImp(),
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{movieRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}

	// Attempt 1: Movie commits to DB (writing HistoryEventImported), then source unlink fails!
	svc1 := newSvc()
	poll1, err := svc1.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1 on post-commit cleanup error", poll1)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("client item must NOT be removed while movie post-commit cleanup is pending, removed=%v", removed)
	}

	// Verify movie file IS committed AND EventMovieFile SSE + webhook notification WERE emitted on attempt 1!
	mfRows, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil || len(mfRows) != 1 {
		t.Fatalf("expected 1 committed movie file, got %d (err=%v)", len(mfRows), err)
	}
	movieFileEvents := 0
	for {
		select {
		case ev := <-eventsCh:
			if ev.Type == scheduler.EventMovieFile && ev.Action == scheduler.EventActionCreated {
				movieFileEvents++
			}
		default:
			goto doneDrain1
		}
	}
doneDrain1:
	if movieFileEvents != 1 {
		t.Fatalf("expected 1 EventMovieFile SSE emitted on committed movie despite post-commit error, got %d", movieFileEvents)
	}
	webhookMu.Lock()
	hits1 := webhookHits
	webhookMu.Unlock()
	if hits1 != 1 {
		t.Fatalf("expected 1 movie download notification emitted on attempt 1, got %d", hits1)
	}

	// Restart service while cleanup is STILL blocked: seed an active downloading item so
	// HasActiveDownloads() is true and RefreshActiveDownloadsIfStale actually polls dlClient
	// and inspects MV-POSTCOMMIT-1 without short-circuiting it to Imported.
	activeSeed := download.DownloadItem{
		DownloadID:    "MV-ACTIVE-KEEPALIVE",
		Title:         "Some.Other.Movie.2026.1080p.WEB-DL-KEEPALIVE",
		Category:      "movies",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 500,
	}
	dlClient.setItems(activeSeed)
	nowNano.Store(baseNow.Add(10 * time.Second).UnixNano())
	svcRestartPending := newSvc()
	if _, err := svcRestartPending.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("seed restarted active download: %v", err)
	}

	dlClient.setItems(postCommitItem, activeSeed)
	pollsBeforeLive := getItemsCalls.Load()
	nowNano.Store(baseNow.Add(25 * time.Second).UnixNano())
	svcRestartPending.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)
	if getItemsCalls.Load() <= pollsBeforeLive {
		t.Fatalf("expected live refresh on restarted service to poll dlClient (before=%d after=%d)", pollsBeforeLive, getItemsCalls.Load())
	}
	foundPostCommit := false
	for _, q := range svcRestartPending.TrackedDownloads() {
		if q.ID == "MV-POSTCOMMIT-1" {
			foundPostCommit = true
			if q.State == domain.TrackedDownloadStateImported {
				t.Fatalf("live refresh must NOT short-circuit pending movie cleanup to Imported: %+v", q)
			}
		}
	}
	if !foundPostCommit {
		t.Fatalf("expected MV-POSTCOMMIT-1 to be present in restarted service TrackedDownloads after live refresh, got %+v", svcRestartPending.TrackedDownloads())
	}

	attemptsBeforeRestartPoll := cleanupAttempts
	pollStillBlocked, err := svcRestartPending.RefreshMonitoredDownloads(ctx)
	if err != nil || pollStillBlocked.Imported != 0 || pollStillBlocked.Blocked != 1 {
		t.Fatalf("full poll after restart with cleanup blocked = %+v, %v", pollStillBlocked, err)
	}
	if cleanupAttempts <= attemptsBeforeRestartPoll {
		t.Fatal("full poll after restart did not retry pending source cleanup")
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("full poll after restart removed a download with pending cleanup: %v", removed)
	}
	// The blocked unlink ran on the source parked in its journal hold.
	if heldSource == "" {
		t.Fatal("the blocked removal never ran on a held source")
	}
	if _, err := os.Lstat(heldSource); err != nil {
		t.Fatalf("held source %q after the blocked poll: %v", heldSource, err)
	}

	dlClient.setItems(postCommitItem)
	cleanupBlocked = false
	nowNano.Store(baseNow.Add(40 * time.Second).UnixNano())
	poll2, err := svcRestartPending.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 after cleanup recovery", poll2)
	}
	if _, err := os.Stat(srcVid); !os.IsNotExist(err) {
		t.Fatalf("expected source video removed on cleanup retry, stat err=%v", err)
	}
	if _, err := os.Lstat(heldSource); !os.IsNotExist(err) {
		t.Fatalf("the held source %q survived the cleanup retry: %v", heldSource, err)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 || removed[0] != "MV-POSTCOMMIT-1" {
		t.Fatalf("expected client item removed after cleanup recovery, removed=%v", removed)
	}

	extraMovieFileEvents := 0
	for {
		select {
		case ev := <-eventsCh:
			if ev.Type == scheduler.EventMovieFile && ev.Action == scheduler.EventActionCreated {
				extraMovieFileEvents++
			}
		default:
			goto doneDrain2
		}
	}
doneDrain2:
	if extraMovieFileEvents != 0 {
		t.Fatalf("expected 0 duplicate EventMovieFile SSE on cleanup retry, got %d", extraMovieFileEvents)
	}
	webhookMu.Lock()
	hits2 := webhookHits
	webhookMu.Unlock()
	if hits2 != 1 {
		t.Fatalf("expected total webhook notifications to stay 1 (no duplicate on retry), got %d", hits2)
	}
}
