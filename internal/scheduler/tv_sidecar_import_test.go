package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// With one episode, a sample video, and an unnumbered english.srt in the episode directory,
// retrying after a subtitle failure across restart must preserve the original single-video
// sidecar match (excluding the sample) and transfer english.srt before marking completion.
func TestTVSidecarRetryAcrossRestartSkipsSampleAndInstallsUnnumberedSubtitle(t *testing.T) {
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

	// Attempt 1: the directory at the subtitle destination blocks the episode import.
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
	// Nothing in history counts as an import any more, so the import reads
	// the download itself and reports the folder it cannot list.
	joined := strings.Join(allMsgs, " | ")
	if !strings.Contains(joined, "permission denied") {
		t.Fatalf("expected StatusMessages to report the unreadable folder, got: %q", joined)
	}
	// The message is the sidecar listing's own, naming the video whose
	// folder it could not read.
	if !strings.Contains(joined, "list subtitles beside") || !strings.Contains(joined, filepath.Base(vidPath)) {
		t.Fatalf("expected StatusMessages to name the failed subtitle listing beside %q, got: %q", vidPath, joined)
	}
}

// When an existing regular subtitle already sits at the retry destination, a failed retry
// must preserve the existing subtitle intact, and a successful retry must stage-replace it
// while moving the previous subtitle into the configured TV recycle bin.
func TestTVSubtitleRetryRecyclesTheSubtitleItReplaces(t *testing.T) {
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

	// Readable again, the download imports as any other: nothing records an
	// earlier import of it, so its video and subtitle are installed, and the
	// ones they replace go to the recycle bin intact.
	if err := os.Chmod(subPath, 0o644); err != nil {
		t.Fatal(err)
	}
	pollOK, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil || pollOK.Imported != 1 || pollOK.Blocked != 0 {
		t.Fatalf("retry = %+v, %v; want imported", pollOK, err)
	}
	if got, err := os.ReadFile(destSub); err != nil || string(got) != newSubPayload {
		t.Fatalf("installed subtitle = %q, %v; want the download's", got, err)
	}
	recycledSub := filepath.Join(recycleBin, "Severance", "Season 01", filepath.Base(destSub))
	if got, err := os.ReadFile(recycledSub); err != nil || string(got) != oldSubPayload {
		t.Fatalf("replaced subtitle in the recycle bin = %q, %v; want it intact", got, err)
	}
	if got, err := os.ReadFile(subPath); err != nil || string(got) != newSubPayload {
		t.Fatalf("source subtitle was not preserved by the copy: %q, %v", got, err)
	}
}
