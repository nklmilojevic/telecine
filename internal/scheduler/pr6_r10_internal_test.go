package scheduler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func openR10TestStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(dir, "r10.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// Round-10 P1 (#2, #3, #4, #5):
// - bindScanCommandForExecution rejects replaced target directory (changed filesystem identity)
// - bindScanCommandForExecution preserves exact trailing-space pathnames
// - rewriteScanBodyPath preserves 64-bit integer precision without float64 rounding
// - normalizeScanTargetPath rejects '..' traversal segments before binding
func TestRound10ScanBindingChecksIdentitySpaceAndJSONPrecision(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openR10TestStore(t, tmp)
	runner := NewCommandRunner(st, nil, nil)
	runner.RegisterHandler(CommandDownloadedMoviesScan, func(context.Context, domain.Command) (string, error) {
		return "", nil
	})

	// #4: 64-bit integer precision preserved in rewriteScanBodyPath
	rawBody := `{"path":"/old","largeId":9007199254740993,"Path":"/dup"}`
	rewritten, err := rewriteScanBodyPath(rawBody, "/canonical/path ")
	if err != nil {
		t.Fatalf("rewriteScanBodyPath: %v", err)
	}
	var decoded map[string]any
	dec := json.NewDecoder(strings.NewReader(rewritten))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("decode rewritten body: %v", err)
	}
	if got := decoded["largeId"]; got != json.Number("9007199254740993") {
		t.Fatalf("largeId = %v (%T), want exact JSON number 9007199254740993", got, got)
	}
	if decoded["path"] != "/canonical/path " {
		t.Fatalf("expected exact trailing-space path preserved, got %q", decoded["path"])
	}
	if _, hasUpper := decoded["Path"]; hasUpper {
		t.Fatalf("expected duplicate case-variant Path key removed, got %s", rewritten)
	}

	// #5: '..' segments rejected before binding (both / and \)
	for _, bad := range []string{
		filepath.Join(tmp, "dl") + "/../outside",
		filepath.Join(tmp, "dl") + `\..\outside`,
	} {
		if _, err := normalizeScanTargetPath(bad); !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("normalizeScanTargetPath(%q) err = %v, want ErrPathTraversal", bad, err)
		}
	}

	// #3: Trailing-space pathname preserved end-to-end through Enqueue -> bindScanCommandForExecution
	if runtime.GOOS != "windows" {
		spaceDir := filepath.Join(tmp, "release-dir ")
		if err := os.MkdirAll(spaceDir, 0o755); err != nil {
			t.Fatal(err)
		}
		realSpaceDir, err := filepath.EvalSymlinks(spaceDir)
		if err != nil {
			t.Fatal(err)
		}
		cmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
			Name:    CommandDownloadedMoviesScan,
			Body:    map[string]any{"path": spaceDir, "importMode": "copy"},
			Trigger: domain.CommandTriggerManual,
		})
		if err != nil {
			t.Fatalf("enqueue trailing-space scan: %v", err)
		}
		bound, err := runner.bindScanCommandForExecution(ctx, cmd)
		if err != nil {
			t.Fatalf("bindScanCommandForExecution trailing-space: %v", err)
		}
		var body struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal([]byte(bound.BodyJSON), &body); err != nil {
			t.Fatalf("unmarshal bound body: %v", err)
		}
		if body.Path != realSpaceDir {
			t.Fatalf("bound path = %q, want exact trailing-space path %q", body.Path, realSpaceDir)
		}
	}

	// #2: Replacing the bound directory with a different directory (new inode) at the same path
	// must fail execution-time identity verification.
	targetDir := filepath.Join(tmp, "swap-target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	switch runtime.GOOS {
	case "plan9", "js", "wasip1":
		t.Skip("platform has no scan target identity implementation")
	}
	if scanTargetFileIdentity(targetDir) == "" {
		t.Fatal("scan target identity is empty for an existing directory")
	}
	cmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:    CommandDownloadedMoviesScan,
		Body:    map[string]any{"path": targetDir, "importMode": "copy"},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("enqueue swap-target scan: %v", err)
	}
	backupDir := filepath.Join(tmp, "swap-old")
	replacementDir := filepath.Join(tmp, "swap-new")
	if err := os.MkdirAll(replacementDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Move old dir aside (keeping its inode allocated) and rename new dir into place.
	if err := os.Rename(targetDir, backupDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacementDir, targetDir); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.bindScanCommandForExecution(ctx, cmd); err == nil || !strings.Contains(err.Error(), "filesystem identity changed") {
		t.Fatalf("expected filesystem identity changed error after directory swap, got %v", err)
	}
}

// Round-10 P1 (#15):
// loadHistoryRecordsByDownloadID must return mixed-case and whitespace-padded rows in a single
// query ordered newest-first (date DESC, id DESC).
func TestRound10LoadHistoryRecordsByDownloadIDMixedCaseAndOrdered(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openR10TestStore(t, tmp)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatal(err)
	}

	entries := []struct {
		dlID string
		date string
	}{
		{dlID: "abcdef", date: "2026-12-10T10:00:00Z"},
		{dlID: "  AbCdEf\t", date: "2026-12-10T12:00:00Z"},
		{dlID: "ABCDEF", date: "2026-12-10T11:00:00Z"},
		{dlID: "aBcDeF", date: "2026-12-10T12:00:00Z"},
		{dlID: "OTHER-ID", date: "2026-12-10T13:00:00Z"},
	}
	var ids []int64
	for _, e := range entries {
		row, err := st.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			SourceTitle:   "Movie.2026.1080p",
			QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
			LanguagesJson: `[{"id":1,"name":"English"}]`,
			Date:          e.date,
			EventType:     string(domain.HistoryEventGrabbed),
			DataJson:      `{}`,
			DownloadID:    e.dlID,
		})
		if err != nil {
			t.Fatalf("CreateHistoryEvent(%q): %v", e.dlID, err)
		}
		ids = append(ids, row.ID)
	}

	got, err := svc.loadHistoryRecordsByDownloadID(ctx, "  aBcDeF ")
	if err != nil {
		t.Fatalf("loadHistoryRecordsByDownloadID: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 matching history rows across mixed cases/whitespace, got %d", len(got))
	}
	// Expected order: date DESC, id DESC -> ids[3] (12:00, higher id), ids[1] (12:00, lower id), ids[2] (11:00), ids[0] (10:00).
	wantOrder := []int64{ids[3], ids[1], ids[2], ids[0]}
	for i, wantID := range wantOrder {
		if got[i].ID != wantID {
			t.Fatalf("row[%d].ID = %d, want %d (full order: [%d,%d,%d,%d])", i, got[i].ID, wantID, got[0].ID, got[1].ID, got[2].ID, got[3].ID)
		}
	}
}

// Round-10 P1 (#14):
// Failed history rows are attributed to their downloadClientId, and legacy unattributed failed
// rows from another client are not leaked to a second client reusing the same download ID.
func TestRound10ScopeHistoryRecordsIsolatesFailedEventsAcrossClients(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openR10TestStore(t, tmp)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatal(err)
	}

	records := []historyRecord{
		{
			HistoryEvent: domain.HistoryEvent{
				ID:         1,
				EventType:  domain.HistoryEventGrabbed,
				DownloadID: "SHARED-HASH",
				Data:       map[string]string{"downloadClientId": "1", "downloadClient": "qbit-a"},
			},
		},
		{
			HistoryEvent: domain.HistoryEvent{
				ID:         2,
				EventType:  domain.HistoryEventFailed,
				DownloadID: "SHARED-HASH",
				Data:       map[string]string{"downloadClient": "qbit-a", "message": "corrupt"},
			},
		},
		{
			HistoryEvent: domain.HistoryEvent{
				ID:         3,
				EventType:  domain.HistoryEventFailed,
				DownloadID: "SHARED-HASH",
				Data:       map[string]string{"downloadClientId": "1", "downloadClient": "old-client-name"},
			},
		},
	}

	scopedForClient2, err := svc.scopeHistoryRecordsForClient(ctx, 2, "qbit-b", "SHARED-HASH", records)
	if err != nil {
		t.Fatalf("scopeHistoryRecordsForClient: %v", err)
	}
	for _, r := range scopedForClient2 {
		if r.EventType == domain.HistoryEventFailed {
			t.Fatalf("client 2 must not inherit client 1's failed history event: %+v", r)
		}
	}

	scopedForClient1, err := svc.scopeHistoryRecordsForClient(ctx, 1, "qbit-a", "SHARED-HASH", records)
	if err != nil {
		t.Fatalf("scopeHistoryRecordsForClient client 1: %v", err)
	}
	foundFailed := make(map[int64]bool)
	for _, r := range scopedForClient1 {
		if r.EventType == domain.HistoryEventFailed {
			foundFailed[r.ID] = true
		}
	}
	if !foundFailed[2] || !foundFailed[3] {
		t.Fatalf("expected client 1 to retain failures attributed by name and by ID, got %+v", scopedForClient1)
	}
}

// Round-10 P1 (#20):
// Malformed episodeIds JSON in legacy HistoryEventImported rows must return an error rather than
// being treated as a whole-download completion.
func TestRound10IsTVDownloadImportCompleteRejectsMalformedEpisodeIDs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openR10TestStore(t, tmp)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatal(err)
	}

	series := createTVSidecarTestSeries(t, st, filepath.Join(tmp, "tv", "Show"))
	const downloadID = "TV-BAD-EPIDS"
	if _, err := st.WriteQueries().CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
		SeriesID:    sql.NullInt64{Int64: series.ID, Valid: true},
		SourceTitle: "Show.S01E01",
		EventType:   string(domain.HistoryEventImported),
		DownloadID:  downloadID,
		DataJson:    `{"episodeIds":[1,{}]}`,
		Date:        "2026-12-10T12:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	records, err := svc.loadHistoryRecordsByDownloadID(ctx, downloadID)
	if err != nil {
		t.Fatal(err)
	}
	completion, err := svc.decideDownloadCompletion(ctx, downloadCompletionKey{clientID: 1, downloadID: downloadID, mediaType: domain.MediaTypeSeries, mediaID: series.ID}, "Show.S01E01", records)
	if completion.state != downloadNeedsRecovery || err == nil || !strings.Contains(err.Error(), "decode legacy history episodeIds") {
		t.Fatalf("expected episodeIds decode error, got state=%v err=%v", completion.state, err)
	}
}

// Round-10 P1 (#17, #18):
//   - validateTVImportFreeSpace charges copied sidecar bytes alongside video bytes.
//   - validateTVImportFreeSpace groups destinations by shared backing capacity (isSameCapacityFilesystem)
//     even when bind mounts report distinct rename/link filesystems (isSameFilesystem == false).
func TestRound10ValidateTVImportFreeSpaceSidecarsAndSharedCapacity(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := openR10TestStore(t, tmp)
	dlDir := filepath.Join(tmp, "dl")
	seriesDir := filepath.Join(tmp, "tv", "Severance")
	s1Dir := filepath.Join(seriesDir, "Season 01")
	s2Dir := filepath.Join(seriesDir, "Season 02")
	for _, d := range []string{dlDir, s1Dir, s2Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// #17: Video moves on same FS (0 video copy bytes), but large sidecar copies (5 MiB).
	vidSrc := filepath.Join(dlDir, "Severance.S01E01.mkv")
	subSrc := filepath.Join(dlDir, "Severance.S01E01.en.srt")
	if err := os.WriteFile(vidSrc, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	const sidecarBytes = 5 * 1024 * 1024
	if err := os.WriteFile(subSrc, make([]byte, sidecarBytes), 0o644); err != nil {
		t.Fatal(err)
	}

	var availBytes int64 = 4 * 1024 * 1024 // Less than 5 MiB sidecar!
	svc, err := NewService(
		ServiceConfig{Store: st},
		WithFreeSpaceProvider(func(string) (int64, error) { return availBytes, nil }),
		WithSameFilesystemProvider(func(a, b string) (bool, error) { return true, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}

	series := domain.Series{ID: 1, Title: "Severance", Path: seriesDir, RootFolderPath: filepath.Join(tmp, "tv"), SeasonFolder: true}
	tvMM := tvMediaManagementSettings{minimumFreeSpaceWhenImporting: 0}
	ep1 := domain.Episode{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot"}
	cands := []importer.EpisodeCandidateAssessment{
		{
			SourcePath:      vidSrc,
			DestinationPath: filepath.Join(s1Dir, "Severance - S01E01 - Pilot.mkv"),
			Episodes:        []domain.Episode{ep1},
			EpisodeFile:     domain.EpisodeFile{Size: 1024},
		},
	}
	plannedSidecars := []tvPendingSidecarEntry{
		{
			SourcePath: subSrc,
			DestPath:   filepath.Join(s1Dir, "Severance - S01E01 - Pilot.en.srt"),
			Mode:       string(importer.TransferModeCopy),
		},
	}

	if err := svc.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeMove, domain.ProtocolUsenet, true, cands, plannedSidecars); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("expected ErrInsufficientDiskSpace when copied sidecar exceeds free space, got %v", err)
	}
	availBytes = 6 * 1024 * 1024
	if err := svc.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeMove, domain.ProtocolUsenet, true, cands, plannedSidecars); err != nil {
		t.Fatalf("expected free-space check to pass with 6 MiB available for 5 MiB sidecar, got %v", err)
	}
	oversizedReserve := tvMediaManagementSettings{minimumFreeSpaceWhenImporting: 1 << 43}
	if err := svc.validateTVImportFreeSpace(series, seriesDir, oversizedReserve, importer.TransferModeMove, domain.ProtocolUsenet, true, cands, plannedSidecars); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("reserve outside the byte range should refuse import: %v", err)
	}

	// #18: Separate bind mounts for Season 01 & Season 02 share one backing disk capacity pool.
	// sameFilesystemProvider returns false (distinct mounts -> copy required), while
	// sameCapacityProvider returns true (same backing device -> bytes must be aggregated!).
	vid1 := filepath.Join(dlDir, "ep1.mkv")
	vid2 := filepath.Join(dlDir, "ep2.mkv")
	const epSize = 4 * 1024 * 1024
	if err := os.WriteFile(vid1, make([]byte, 16), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vid2, make([]byte, 16), 0o644); err != nil {
		t.Fatal(err)
	}
	availBytes = 6 * 1024 * 1024 // Fits 1 episode (4 MiB), does NOT fit 2 combined (8 MiB)!
	svcBind, err := NewService(
		ServiceConfig{Store: st},
		WithFreeSpaceProvider(func(string) (int64, error) { return availBytes, nil }),
		WithSameFilesystemProvider(func(a, b string) (bool, error) { return false, nil }),
		WithSameCapacityProvider(func(a, b string) (bool, error) {
			if (a != s1Dir || b != s2Dir) && (a != s2Dir || b != s1Dir) {
				t.Fatalf("capacity comparison = (%q, %q), want %q and %q in either order", a, b, s1Dir, s2Dir)
			}
			return true, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ep2 := domain.Episode{ID: 102, SeriesID: 1, SeasonNumber: 2, EpisodeNumber: 1, Title: "Hello"}
	bindCands := []importer.EpisodeCandidateAssessment{
		{SourcePath: vid1, DestinationPath: filepath.Join(s1Dir, "Severance - S01E01 - Pilot.mkv"), Episodes: []domain.Episode{ep1}, EpisodeFile: domain.EpisodeFile{Size: epSize}},
		{SourcePath: vid2, DestinationPath: filepath.Join(s2Dir, "Severance - S02E01 - Hello.mkv"), Episodes: []domain.Episode{ep2}, EpisodeFile: domain.EpisodeFile{Size: epSize}},
	}
	if err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands, nil); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("expected ErrInsufficientDiskSpace when bind-mounted seasons share backing pool (8 MiB > 6 MiB), got %v", err)
	}
	svcBind.sameCapacityProvider = func(_, _ string) (bool, error) { return false, nil }
	if err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands, nil); err != nil {
		t.Fatalf("imports with known separate capacity should fit: %v", err)
	}
	svcBind.sameCapacityProvider = func(_, _ string) (bool, error) { return false, errors.New("capacity identity unavailable") }
	const combined = 2 * epSize
	for _, shortPath := range []string{"", s1Dir, s2Dir} {
		svcBind.freeSpaceProvider = func(path string) (int64, error) {
			if path == shortPath {
				return combined - 1, nil
			}
			return combined, nil
		}
		err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands, nil)
		if shortPath == "" && err != nil || shortPath != "" && !errors.Is(err, ErrInsufficientDiskSpace) {
			t.Fatalf("unknown capacity with shortfall at %q: %v", shortPath, err)
		}
	}
}

// Round-10 P1 (#22):
// When an episode candidate has AlreadyImported == true and naming config changed since commit,
// planTVPendingSidecars must anchor the subtitle destination to the committed ExistingFiles video path.
func TestRound10PlanTVPendingSidecarsUsesCommittedVideoPathOnAlreadyImported(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openR10TestStore(t, tmp)
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "dl")
	seriesDir := filepath.Join(tvRoot, "Severance")
	s1Dir := filepath.Join(seriesDir, "Season 01")
	for _, d := range []string{dlDir, s1Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	vidSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.mkv")
	subSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.en.srt")
	committedVid := filepath.Join(s1Dir, "OldTemplate - 1x01.mkv")
	for _, f := range []string{vidSrc, subSrc, committedVid} {
		if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	svc, err := NewService(ServiceConfig{
		Store:       st,
		RootFolders: []string{tvRoot},
	})
	if err != nil {
		t.Fatal(err)
	}

	realSeriesDir, _ := filepath.EvalSymlinks(seriesDir)
	realCommittedVid, _ := filepath.EvalSymlinks(committedVid)
	series := domain.Series{ID: 7, Title: "Severance", Path: realSeriesDir, RootFolderPath: tvRoot}
	tvNaming := domain.DefaultTVNamingConfig()
	tvNaming.RenameEpisodes = true
	tvNaming.StandardEpisodeFormat = "NewTemplate - S{season:00}E{episode:00}"
	settings := loadedSettings{tvNaming: tvNaming}
	cands := []importer.EpisodeCandidateAssessment{
		{
			SourcePath:      vidSrc,
			AlreadyImported: true,
			Episodes:        []domain.Episode{{ID: 71, SeriesID: 7, SeasonNumber: 1, EpisodeNumber: 1}},
			// Mirror importer behavior: EpisodeFile is empty newEF, ExistingFiles has committed DB row.
			EpisodeFile: domain.EpisodeFile{},
			ExistingFiles: []domain.EpisodeFile{
				{
					ID:           99,
					SeriesID:     7,
					RelativePath: filepath.ToSlash(filepath.Join("Season 01", "OldTemplate - 1x01.mkv")),
					Path:         realCommittedVid,
				},
			},
		},
	}

	planned, err := svc.planTVPendingSidecars(ctx, series, realSeriesDir, settings, importer.TransferModeCopy, domain.ProtocolTorrent, false, cands, importer.EpisodeSidecarCandidates{Paths: []string{subSrc}, DownloadDir: dlDir})
	if err != nil {
		t.Fatalf("planTVPendingSidecars: %v", err)
	}
	if len(planned) != 1 {
		t.Fatalf("expected 1 planned sidecar, got %d", len(planned))
	}
	wantDest := strings.TrimSuffix(realCommittedVid, ".mkv") + ".en.srt"
	if filepath.Clean(planned[0].DestPath) != filepath.Clean(wantDest) {
		t.Fatalf("planned sidecar dest = %q, want committed video neighbor %q", planned[0].DestPath, wantDest)
	}
}

// Round-10 P1 (#23, #24):
//   - retryPendingTVSidecars rejects pending entries whose old pe.DownloadDir is no longer in allowedDirs.
//   - retryPendingTVSidecars checks os.Lstat(sidecarSrc) after containment succeeds and prunes missing
//     sources only when the validated destination regular file is already in place.
func TestRound10RetryPendingTVSidecarsRevokedDirAndMissingSource(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openR10TestStore(t, tmp)
	tvRoot := filepath.Join(tmp, "tv")
	seriesDir := filepath.Join(tvRoot, "Severance")
	s1Dir := filepath.Join(seriesDir, "Season 01")
	revokedDir := filepath.Join(tmp, "revoked-dl")
	allowedDir := filepath.Join(tmp, "allowed-dl")
	for _, d := range []string{s1Dir, revokedDir, allowedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Seed a series and a committed episode file that owns the pending subtitle.
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)
	prof, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD",
		Cutoff:         3,
		ItemsJson:      `[{"quality":{"id":3,"name":"WEBDL-1080p"},"allowed":true}]`,
		UpgradeAllowed: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	seriesRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:           371980,
		Title:            "Severance",
		SortTitle:        "severance",
		CleanTitle:       "severance",
		TitleSlug:        "severance",
		Path:             seriesDir,
		RootFolderPath:   tvRoot,
		QualityProfileID: prof.ID,
		Monitored:        1,
		SeasonFolder:     1,
		SeriesType:       "standard",
		Status:           "continuing",
		GenresJson:       "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	epRow, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID:      seriesRow.ID,
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "Pilot",
		Monitored:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	committedVid := filepath.Join(s1Dir, "Severance - S01E01.mkv")
	if err := os.WriteFile(committedVid, []byte("vid"), 0o644); err != nil {
		t.Fatal(err)
	}
	efRow, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      seriesRow.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 01/Severance - S01E01.mkv",
		Path:          committedVid,
		Size:          3,
		DateAdded:     nowStr,
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = ? WHERE id = ?`, efRow.ID, epRow.ID); err != nil {
		t.Fatal(err)
	}

	svc, err := NewService(ServiceConfig{
		Store:       st,
		RootFolders: []string{tvRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	series := domain.Series{ID: seriesRow.ID, Title: "Severance", Path: seriesDir, RootFolderPath: tvRoot}
	item := download.DownloadItem{DownloadID: "DL-R10-SIDECAR", Protocol: domain.ProtocolTorrent}

	t.Run("legacy file paths cannot authorize replay", func(t *testing.T) {
		release := filepath.Join(allowedDir, "release")
		if err := os.Mkdir(release, 0o750); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(release, "Severance.S01E01.en.srt")
		if err := os.WriteFile(src, []byte("subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}
		legacyItem := item
		legacyItem.OutputPath = release
		result := &importer.ImportEpisodeResult{AlreadyImported: true, ImportedFiles: []importer.ImportedEpisodeFile{{
			AlreadyImported: true, DestinationPath: committedVid,
			Episodes: []domain.Episode{{ID: epRow.ID, SeasonNumber: 1, EpisodeNumber: 1}},
		}}}
		if err := svc.retryPendingTVSidecars(ctx, 1, series, seriesDir, legacyItem, "", []string{allowedDir}, loadedSettings{}, result, now, time.Time{}); !errors.Is(err, importer.ErrUnboundEpisodeSidecar) {
			t.Fatalf("legacy retry = %v, want unbound error", err)
		}
		if _, err := os.Lstat(src); err != nil {
			t.Fatalf("legacy subtitle was not preserved: %v", err)
		}
	})

	attempt, err := st.WriteQueries().CreateEpisodeImportAttempt(ctx, sqlc.CreateEpisodeImportAttemptParams{
		ClientID: 1, DownloadID: item.DownloadID, SeriesID: series.ID,
		Generation: now.Format(time.RFC3339Nano), PlanJson: "{}", CreatedAt: nowStr,
	})
	if err != nil {
		t.Fatal(err)
	}
	persistBound := func(t *testing.T, entry tvPendingSidecarEntry) {
		t.Helper()
		entry.VideoSource = "imported-source.mkv"
		video, err := os.ReadFile(committedVid)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(committedVid)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(append([]byte(fmt.Sprintf("size:%d\x00", len(video))), video...))
		payload, err := json.Marshal(map[string]any{
			"episodeIds": []int64{epRow.ID}, "destination": committedVid, "sidecars": []importer.EpisodeSidecarIntent{entry.intent()},
			"identity": map[string]any{"size": info.Size(), "modTimeUnix": info.ModTime().UnixNano(), "contentHash": fmt.Sprintf("full:%x", digest)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO episode_import_commits (attempt_id, source_path, episode_file_id, video_json) VALUES (?, ?, ?, ?) ON CONFLICT(attempt_id, source_path) DO UPDATE SET video_json = excluded.video_json`, attempt.ID, entry.VideoSource, efRow.ID, string(payload)); err != nil {
			t.Fatal(err)
		}
		if err := svc.saveTVPendingSidecars(ctx, 1, series.ID, item.DownloadID, []tvPendingSidecarEntry{entry}, now); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("pending retry requires all recorded episode links", func(t *testing.T) {
		src := filepath.Join(allowedDir, "unlinked-video.en.srt")
		if err := os.WriteFile(src, []byte("subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}
		dest := strings.TrimSuffix(committedVid, ".mkv") + ".en.srt"
		persistBound(t, tvPendingSidecarEntry{SourcePath: src, DestPath: dest, VideoDest: committedVid, Mode: string(importer.TransferModeCopy)})
		if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = NULL WHERE id = ?`, epRow.ID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = ? WHERE id = ?`, efRow.ID, epRow.ID); err != nil {
				t.Error(err)
			}
		})
		err := svc.retryPendingTVSidecars(ctx, 1, series, seriesDir, item, "", []string{allowedDir}, loadedSettings{}, nil, now, now)
		if !errors.Is(err, importer.ErrUnboundEpisodeSidecar) || !strings.Contains(err.Error(), "episode link changed") {
			t.Fatalf("expected retry to reject a changed episode link, got %v", err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pending subtitle installed beside unlinked video: %v", err)
		}
	})

	t.Run("pending subtitle stays put when video is replaced at same path", func(t *testing.T) {
		src := filepath.Join(allowedDir, "replacement-check.srt")
		dest := filepath.Join(s1Dir, "replacement-check.srt")
		if err := os.WriteFile(src, []byte("subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}
		persistBound(t, tvPendingSidecarEntry{SourcePath: src, DestPath: dest, VideoDest: committedVid, Mode: string(importer.TransferModeCopy)})
		original, err := os.ReadFile(committedVid)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(committedVid)
		if err != nil {
			t.Fatal(err)
		}
		replacement := append([]byte(nil), original...)
		replacement[0] ^= 1
		if err := os.WriteFile(committedVid, replacement, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(committedVid, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.WriteFile(committedVid, original, 0o644); err != nil {
				t.Error(err)
			}
		})
		if err := svc.retryPendingTVSidecars(ctx, 1, series, seriesDir, item, "", []string{allowedDir}, loadedSettings{}, nil, now, now); !errors.Is(err, importer.ErrUnboundEpisodeSidecar) {
			t.Fatalf("retry after video replacement = %v", err)
		}
		if _, err := os.Stat(src); err != nil {
			t.Fatalf("pending source not preserved: %v", err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("subtitle was installed beside another video: %v", err)
		}
	})

	// #23: Revoked pe.DownloadDir must NOT bypass current allowedDirs.
	revokedSub := filepath.Join(revokedDir, "sub.en.srt")
	if err := os.WriteFile(revokedSub, []byte("sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	persistBound(t, tvPendingSidecarEntry{
		SourcePath:  revokedSub,
		DestPath:    filepath.Join(s1Dir, "Severance - S01E01.en.srt"),
		VideoDest:   committedVid,
		EpisodeIDs:  []int64{epRow.ID},
		Mode:        string(importer.TransferModeCopy),
		MatchedRoot: tvRoot,
		SeriesDir:   seriesDir,
		DownloadDir: revokedDir,
	})
	err = svc.retryPendingTVSidecars(ctx, 1, series, seriesDir, item, "", []string{allowedDir}, loadedSettings{}, nil, now, now)
	if !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("expected ErrPathOutsideAllowedRoot for revoked pe.DownloadDir, got %v", err)
	}

	missingSub := filepath.Join(allowedDir, "already-gone.en.srt")
	destSub := filepath.Join(s1Dir, "Severance - S01E01.en.srt")
	entry := tvPendingSidecarEntry{
		SourcePath: missingSub,
		DestPath:   destSub,
		VideoDest:  committedVid,
		EpisodeIDs: []int64{epRow.ID},
		Mode:       string(importer.TransferModeMove),
		SeriesDir:  seriesDir,
	}
	persist := func() {
		t.Helper()
		persistBound(t, entry)
	}
	retry := func() error {
		return svc.retryPendingTVSidecars(ctx, 1, series, seriesDir, item, "", []string{allowedDir}, loadedSettings{}, nil, now, now)
	}
	persist()
	if err := retry(); err == nil || !strings.Contains(err.Error(), "restore the original subtitle") {
		t.Fatalf("retry with no legacy source: %v", err)
	}

	t.Run("restored legacy bytes do not establish source identity", func(t *testing.T) {
		if err := os.WriteFile(destSub, []byte("library subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(missingSub, []byte("restored subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := retry(); !errors.Is(err, importer.ErrUnboundEpisodeSidecar) {
			t.Fatalf("restoring unrecorded subtitle bytes authorized replay: %v", err)
		}
		for path, want := range map[string]string{destSub: "library subtitle", missingSub: "restored subtitle"} {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Fatalf("subtitle at %q = %q, want %q: %v", path, got, want, err)
			}
		}
	})

	if err := os.WriteFile(missingSub, []byte("new subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	entry.MoveSourceSHA256, err = regularSidecarSHA256(missingSub)
	if err != nil {
		t.Fatal(err)
	}
	persist()
	if err := os.Rename(missingSub, missingSub+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destSub, []byte("old subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := retry(); err == nil || !strings.Contains(err.Error(), "missing before transfer") {
		t.Fatalf("retry with unrelated destination: %v", err)
	}
	if pending, err := svc.loadTVPendingSidecars(ctx, 1, series.ID, item.DownloadID); err != nil || len(pending) != 1 {
		t.Fatalf("pending move was not retained: %+v, %v", pending, err)
	}
	if err := os.Rename(missingSub+".saved", destSub); err != nil {
		t.Fatal(err)
	}
	if err := retry(); err != nil {
		t.Fatalf("retry with verified moved subtitle: %v", err)
	}
	if pending, err := svc.loadTVPendingSidecars(ctx, 1, series.ID, item.DownloadID); err != nil || len(pending) != 0 {
		t.Fatalf("verified move was not retired: %+v, %v", pending, err)
	}

	entry.Mode = string(importer.TransferModeCopy)
	entry.MoveSourceSHA256 = ""
	if err := os.WriteFile(missingSub, []byte("another subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	entry.SourceSHA256, err = regularSidecarSHA256(missingSub)
	if err != nil {
		t.Fatal(err)
	}
	avail := int64(0)
	svc.freeSpaceProvider = func(string) (int64, error) { return avail, nil }
	persist()
	if err := retry(); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("retry with inadequate capacity: %v", err)
	}
	if got, err := os.ReadFile(destSub); err != nil || string(got) != "new subtitle" {
		t.Fatalf("destination changed despite insufficient space: %q, %v", got, err)
	}
	avail = 1024
	if err := os.WriteFile(missingSub, []byte("changed source"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := retry(); err == nil || !strings.Contains(err.Error(), "no longer matches its saved digest") {
		t.Fatalf("copy replay accepted changed source bytes: %v", err)
	}
	if got, err := os.ReadFile(destSub); err != nil || string(got) != "new subtitle" {
		t.Fatalf("destination changed despite invalid source: %q, %v", got, err)
	}
	if err := os.WriteFile(missingSub, []byte("another subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := retry(); err != nil {
		t.Fatalf("retry with original recorded bytes and sufficient capacity: %v", err)
	}
	if got, err := os.ReadFile(destSub); err != nil || string(got) != "another subtitle" {
		t.Fatalf("retried subtitle = %q, %v", got, err)
	}

	t.Run("pending source must be a regular file", func(t *testing.T) {
		entry.SourcePath = filepath.Join(allowedDir, "subtitle-alias.srt")
		if err := os.Symlink(missingSub, entry.SourcePath); err != nil {
			if symlinkPrivilegeNotHeld(err) || errors.Is(err, errors.ErrUnsupported) || errors.Is(err, os.ErrPermission) {
				t.Skipf("symlinks unavailable: %v", err)
			}
			t.Fatal(err)
		}
		persist()
		if err := retry(); !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("pending retry must use a regular source leaf: %v", err)
		}
	})
}

// Round-10 P1 (#25, #26, #27):
// - #25: Long subtitle filenames (>242 bytes) use 255-byte-bounded backup/stage paths instead of failing ENAMETOOLONG.
// - #26: Symlink sidecarDest is rejected BEFORE probing/discarding an existing backupPath.
// - #27: Cross-device recycle copy preserves recycleDest when backupPath identity changes during transfer.
func TestRound10SidecarTransferLongNamesSymlinkDestAndRecyclePreservation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openR10TestStore(t, tmp)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatal(err)
	}

	// #25: Long basename (~246 bytes) + ".telecine.bak" (13 bytes) = 259 > 255.
	rootLong := filepath.Join(tmp, "long-root")
	dlLong := filepath.Join(tmp, "long-dl")
	for _, d := range []string{rootLong, dlLong} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	longName := strings.Repeat("a", 242) + ".srt" // 246 bytes
	longDst := filepath.Join(rootLong, longName)
	longSrc := filepath.Join(dlLong, "incoming.srt")
	if len(filepath.Base(sidecarSuffixedPath(longDst, importer.BackupFileSuffix))) > sidecarMaxTempNameLen {
		t.Fatalf("backup path exceeded 255 bytes: %d", len(filepath.Base(sidecarSuffixedPath(longDst, importer.BackupFileSuffix))))
	}
	if len(filepath.Base(sidecarSuffixedPath(longDst, importer.TempFileSuffix))) > sidecarMaxTempNameLen {
		t.Fatalf("stage path exceeded 255 bytes: %d", len(filepath.Base(sidecarSuffixedPath(longDst, importer.TempFileSuffix))))
	}
	if err := os.WriteFile(longDst, []byte("old-long-sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(longSrc, []byte("new-long-sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.transferSidecarSafely(ctx, longSrc, longDst, rootLong, importer.TransferModeCopy, "", ""); err != nil {
		t.Fatalf("expected long-basename sidecar replacement to succeed, got %v", err)
	}
	gotLong, err := os.ReadFile(longDst)
	if err != nil || string(gotLong) != "new-long-sub" {
		t.Fatalf("longDst = (%q, %v), want %q", string(gotLong), err, "new-long-sub")
	}

	// #26: Symlink sidecarDest must be rejected BEFORE discarding existing backupPath.
	t.Run("preserve backup at symlink destination", func(t *testing.T) {
		symRoot := filepath.Join(tmp, "sym-root")
		symDL := filepath.Join(tmp, "sym-dl")
		for _, d := range []string{symRoot, symDL} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		symSrc := filepath.Join(symDL, "new.srt")
		outsideTarget := filepath.Join(tmp, "outside.srt")
		symDst := filepath.Join(symRoot, "Show.en.srt")
		bakPath := sidecarSuffixedPath(symDst, importer.BackupFileSuffix)
		if err := os.WriteFile(symSrc, []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outsideTarget, []byte("outside"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bakPath, []byte("precious-backup"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideTarget, symDst); err != nil {
			if symlinkPrivilegeNotHeld(err) {
				t.Skipf("symlink creation requires privileges: %v", err)
			}
			t.Fatalf("create subtitle symlink fixture: %v", err)
		}
		if err := svc.transferSidecarSafely(ctx, symSrc, symDst, symRoot, importer.TransferModeCopy, "", ""); !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for symlink sidecarDest, got %v", err)
		}
		gotBak, berr := os.ReadFile(bakPath)
		if berr != nil || string(gotBak) != "precious-backup" {
			t.Fatalf("existing backupPath must NOT be discarded when sidecarDest is a symlink: got (%q, %v)", string(gotBak), berr)
		}
	})

	// #27: moveSidecarBackupToRecycleBin must PRESERVE recycleDest if backupPath changes identity during EXDEV copy.
	recRoot := filepath.Join(tmp, "rec-root")
	recBin := filepath.Join(tmp, "rec-bin")
	recSubDir := filepath.Join(recRoot, "Show", "Season 01")
	for _, d := range []string{recSubDir, recBin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realRecRoot, err := filepath.EvalSymlinks(recRoot)
	if err != nil {
		t.Fatal(err)
	}
	logicalOrig := filepath.Join(realRecRoot, "Show", "Season 01", "Show - S01E01.en.srt")
	bakFile := sidecarSuffixedPath(logicalOrig, importer.BackupFileSuffix)
	if err := os.WriteFile(bakFile, []byte("original-old-subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	hooks := importer.TransferHooks{
		Rename: func(oldp, newp string) error {
			if oldp == bakFile {
				return &os.LinkError{Op: "rename", Err: syscall.EXDEV}
			}
			if err := os.Rename(oldp, newp); err != nil {
				return err
			}
			// Mutate bakFile during EXDEV recycle copy so verification fails with identity mismatch.
			if werr := os.WriteFile(bakFile, []byte("concurrently-overwritten-backup"), 0o644); werr != nil {
				return werr
			}
			future := time.Now().Add(5 * time.Second)
			return os.Chtimes(bakFile, future, future)
		},
	}
	err = moveSidecarBackupToRecycleBin(ctx, bakFile, logicalOrig, realRecRoot, recBin, hooks)
	if !errors.Is(err, errSidecarSourceIdentityChanged) {
		t.Fatalf("expected errSidecarSourceIdentityChanged, got %v", err)
	}
	recDest := filepath.Join(recBin, "Show", "Season 01", "Show - S01E01.en.srt")
	gotRec, rerr := os.ReadFile(recDest)
	if rerr != nil {
		t.Fatalf("expected recycled subtitle copy preserved on source identity mismatch, read err: %v", rerr)
	}
	if string(gotRec) != "original-old-subtitle" {
		t.Fatalf("recycled subtitle content = %q, want %q", string(gotRec), "original-old-subtitle")
	}
}

// Round-10 P1 (#1):
// Enqueue must propagate unexpected errors while reading the scan binding.
func TestRound10EnqueuePropagatesScanBindingLookupFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openR10TestStore(t, tmp)
	runner := NewCommandRunner(st, nil, nil)
	runner.RegisterHandler(CommandDownloadedMoviesScan, func(context.Context, domain.Command) (string, error) {
		return "", nil
	})

	dirA := filepath.Join(tmp, "dl", "a")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:    CommandDownloadedMoviesScan,
		Body:    map[string]any{"path": dirA, "importMode": "copy"},
		Trigger: domain.CommandTriggerManual,
	}); err != nil {
		t.Fatalf("first enqueue: %v", err)
	}

	// Drop command_scan_targets after initialization so reading the binding returns a SQLite error.
	if _, err := st.WriterDB().ExecContext(ctx, `DROP TABLE command_scan_targets`); err != nil {
		t.Fatalf("drop command_scan_targets: %v", err)
	}
	if _, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:    CommandDownloadedMoviesScan,
		Body:    map[string]any{"path": dirA, "importMode": "copy"},
		Trigger: domain.CommandTriggerManual,
	}); err == nil || !strings.Contains(err.Error(), "load bound scan target") || !strings.Contains(err.Error(), "no such table: command_scan_targets") {
		t.Fatalf("expected Enqueue to report the failed bound scan target lookup, got %v", err)
	}
}

type r10StaticProber struct{}

func (r10StaticProber) Probe(_ context.Context, _ string) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{
		RuntimeSeconds: 7200,
		VideoFormat:    "h264",
		Resolution:     "1920x1080",
	}, nil
}

type r10MovieDownloadClient struct {
	cfg     domain.DownloadClientConfig
	items   []download.DownloadItem
	removed []string
}

func (c *r10MovieDownloadClient) Config() domain.DownloadClientConfig { return c.cfg }
func (c *r10MovieDownloadClient) Protocol() domain.Protocol           { return domain.ProtocolTorrent }
func (c *r10MovieDownloadClient) Test(context.Context) (*download.ClientInfo, error) {
	return &download.ClientInfo{Name: c.cfg.Name}, nil
}
func (c *r10MovieDownloadClient) Add(context.Context, download.AddRequest) (string, error) {
	return "", nil
}
func (c *r10MovieDownloadClient) GetItems(context.Context) ([]download.DownloadItem, error) {
	return append([]download.DownloadItem(nil), c.items...), nil
}
func (c *r10MovieDownloadClient) RemoveItem(_ context.Context, id string, _ bool) error {
	c.removed = append(c.removed, id)
	return nil
}
func (c *r10MovieDownloadClient) MarkItemAsImported(context.Context, string) error { return nil }

// Round-10 P1 (#12):
// When persisting the movie completion marker fails after ImportDownload succeeds,
// the tracked queue item must reflect ImportBlocked (not Imported) with the marker error warning.
func TestRound10MovieMarkerWriteFailureShowsImportBlocked(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "dl")
	relDir := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-MKR")
	for _, d := range []string{movieRoot, relDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openR10TestStore(t, tmp)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	prof, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD",
		Cutoff:         3,
		ItemsJson:      `[{"quality":{"id":3,"name":"WEBDL-1080p"},"allowed":true}]`,
		UpgradeAllowed: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	movieDir := filepath.Join(movieRoot, "Arrival (2016)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              329865,
		ImdbID:              "tt2543164",
		Title:               "Arrival",
		SortTitle:           "arrival",
		CleanTitle:          "arrival",
		Year:                2016,
		Path:                movieDir,
		RootFolderPath:      movieRoot,
		QualityProfileID:    prof.ID,
		Monitored:           1,
		MinimumAvailability: "released",
		Status:              "released",
		GenresJson:          "[]",
	}); err != nil {
		t.Fatal(err)
	}
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     "qbittorrent",
		Name:                     "qbit-mkr",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 1,
		SettingsJson:             `{"host":"127.0.0.1","port":8080,"category":"movies"}`,
		TagsJson:                 "[]",
	})
	if err != nil {
		t.Fatal(err)
	}

	vidPath := filepath.Join(relDir, "Arrival.2016.1080p.WEB-DL.x264-MKR.mkv")
	if err := os.WriteFile(vidPath, []byte("movie-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-2 * time.Minute)
	if err := os.Chtimes(vidPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Abort persistence of the movie completion marker in metadata_cache.
	if _, err := st.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_movie_complete_marker
		BEFORE INSERT ON metadata_cache
		WHEN NEW.cache_key LIKE 'movie:download_import_complete:%'
		BEGIN
			SELECT RAISE(ABORT, 'simulated marker write failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	dlClient := &r10MovieDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                       dlRow.ID,
			Name:                     dlRow.Name,
			Enabled:                  true,
			Priority:                 1,
			RemoveCompletedDownloads: true,
		},
		items: []download.DownloadItem{
			{
				DownloadID:   "MV-MKR-FAIL-1",
				Title:        "Arrival.2016.1080p.WEB-DL.x264-MKR",
				Category:     "movies",
				Protocol:     domain.ProtocolTorrent,
				Status:       download.ItemStatusCompleted,
				TotalSize:    1000,
				OutputPath:   relDir,
				CanBeRemoved: true,
			},
		},
	}

	svc, err := NewService(ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:              r10StaticProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{movieRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, WithFreeSpaceProvider(func(string) (int64, error) { return 100 << 30, nil }))
	if err != nil {
		t.Fatal(err)
	}

	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1 when completion marker write fails", pollRes)
	}
	if len(dlClient.removed) != 0 {
		t.Fatalf("expected item NOT removed when completion marker failed, removed=%v", dlClient.removed)
	}
	queue := svc.TrackedDownloads()
	if len(queue) != 1 {
		t.Fatalf("expected 1 tracked download, got %d", len(queue))
	}
	if queue[0].State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("tracked download state = %q, want %q (must not show Imported on marker failure)", queue[0].State, domain.TrackedDownloadStateImportBlocked)
	}
	var msgs []string
	for _, sm := range queue[0].StatusMessages {
		msgs = append(msgs, sm.Title)
		msgs = append(msgs, sm.Messages...)
	}
	if !strings.Contains(strings.Join(msgs, " | "), "simulated marker write failure") {
		t.Fatalf("expected warning with marker write failure, got %v", msgs)
	}
}
