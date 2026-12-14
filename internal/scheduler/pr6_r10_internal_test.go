package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	spaceDir := filepath.Join(tmp, "release-dir ")
	if err := os.MkdirAll(spaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realSpaceDir, err := filepath.EvalSymlinks(spaceDir)
	if err != nil {
		t.Fatal(err)
	}
	spaceCmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:    CommandDownloadedMoviesScan,
		Body:    map[string]any{"path": spaceDir, "importMode": "copy"},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("enqueue trailing-space scan: %v", err)
	}
	spaceBound, err := runner.bindScanCommandForExecution(ctx, spaceCmd)
	if err != nil {
		t.Fatalf("bindScanCommandForExecution trailing-space: %v", err)
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(spaceBound.BodyJSON), &body); err != nil {
		t.Fatalf("unmarshal bound body: %v", err)
	}
	if body.Path != realSpaceDir {
		t.Fatalf("bound path = %q, want exact trailing-space path %q", body.Path, realSpaceDir)
	}

	// #2: Replacing the bound directory with a different directory (new inode) at the same path
	// must fail execution-time identity verification.
	targetDir := filepath.Join(tmp, "swap-target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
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
			Sidecars: []importer.EpisodeSidecarIntent{{
				Source:      subSrc,
				Destination: filepath.Join(s1Dir, "Severance - S01E01 - Pilot.en.srt"),
				Mode:        importer.TransferModeCopy,
			}},
		},
	}
	if err := svc.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeMove, domain.ProtocolUsenet, true, cands); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("expected ErrInsufficientDiskSpace when copied sidecar exceeds free space, got %v", err)
	}
	availBytes = 6 * 1024 * 1024
	if err := svc.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeMove, domain.ProtocolUsenet, true, cands); err != nil {
		t.Fatalf("expected free-space check to pass with 6 MiB available for 5 MiB sidecar, got %v", err)
	}
	oversizedReserve := tvMediaManagementSettings{minimumFreeSpaceWhenImporting: 1 << 43}
	if err := svc.validateTVImportFreeSpace(series, seriesDir, oversizedReserve, importer.TransferModeMove, domain.ProtocolUsenet, true, cands); !errors.Is(err, ErrInsufficientDiskSpace) {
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
	if err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("expected ErrInsufficientDiskSpace when bind-mounted seasons share backing pool (8 MiB > 6 MiB), got %v", err)
	}
	svcBind.sameCapacityProvider = func(_, _ string) (bool, error) { return false, nil }
	if err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands); err != nil {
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
		err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands)
		if shortPath == "" && err != nil || shortPath != "" && !errors.Is(err, ErrInsufficientDiskSpace) {
			t.Fatalf("unknown capacity with shortfall at %q: %v", shortPath, err)
		}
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
