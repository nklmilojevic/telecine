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
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Include auto-discovered client output roots in DownloadedEpisodesScan.
func TestDownloadedEpisodesScanIncludesDiscoveredClientRoots(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	discoveredRoot := filepath.Join(tmp, "auto-discovered-client-root")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(discoveredRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	epFile := filepath.Join(discoveredRoot, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	seedFakeVideoFile(t, epFile, "episode-video-bytes", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg:         domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		outputRoots: []string{discoveredRoot},
	}

	// Deliberately omit AllowedDownloadDirs so discoveredRoot is ONLY authorized via client Test() discovery.
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Prober:            &stubSchedulerProber{},
		RootFolders:       []string{tvRoot},
		ReadinessAge:      5 * time.Second,
		SampleMinDuration: 1 * time.Second,
		Clock:             func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	imported, err := svc.DownloadedEpisodesScan(ctx, epFile, 0)
	if err != nil {
		t.Fatalf("DownloadedEpisodesScan failed: %v", err)
	}
	if imported != 1 {
		t.Fatalf("DownloadedEpisodesScan imported = %d, want 1", imported)
	}
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatalf("ListEpisodeFilesBySeries: %v", err)
	}
	if len(efRows) != 1 {
		t.Fatalf("expected 1 imported episode file, got %d", len(efRows))
	}
}

// Forward DownloadedMoviesScanBody.ImportMode to DownloadedMoviesScan.
func TestDownloadedMoviesScanForwardsImportMode(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srcFile := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-MOVE.mkv")
	seedFakeVideoFile(t, srcFile, "movie-move-bytes", now.Add(-2*time.Minute))

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{rootDir},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	runner := scheduler.NewCommandRunner(st, svc.EventBus())
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()

	cmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandDownloadedMoviesScan,
		Body: scheduler.DownloadedMoviesScanBody{
			Path:       srcFile,
			ImportMode: "move",
		},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("EnqueueCommand: %v", err)
	}
	done := waitCommandTerminal(t, runner, cmd.ID)
	if done.Status != domain.CommandStatusCompleted {
		t.Fatalf("command status = %q (%s), want completed", done.Status, done.Message)
	}

	if _, err := os.Stat(srcFile); !os.IsNotExist(err) {
		t.Fatalf("expected source file %q moved away when ImportMode=move, stat err=%v", srcFile, err)
	}
	files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected 1 movie_file imported, got %d (err=%v)", len(files), err)
	}
	// Findings 14 & 15 (TestAbortCommandImmediatelyAfterClaimRaceFree and
	// TestCommandRunnerExecutesQueuedCommandsConcurrently) live in commands_internal_test.go
	// with deterministic worker/claim synchronization barriers.
}

// Conflicting import modes for the same active DownloadedMoviesScan return ErrCommandConflict.
func TestDownloadedMoviesScanDeduplicationRejectsConflictingImportModes(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, t.TempDir())
	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(1))

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	runner.RegisterHandler(scheduler.CommandDownloadedMoviesScan, func(hCtx context.Context, _ domain.Command) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return "ok", nil
		case <-hCtx.Done():
			return "", hCtx.Err()
		}
	})
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()
	defer close(release)

	first, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandDownloadedMoviesScan,
		Body: scheduler.DownloadedMoviesScanBody{
			Path:             "/downloads/Arrival.2016.mkv",
			DownloadClientID: 1,
			ImportMode:       "move",
		},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("enqueue move scan: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for move scan to start")
	}

	// Same normalized mode deduplicates to the active command.
	sameMode, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandDownloadedMoviesScan,
		Body: scheduler.DownloadedMoviesScanBody{
			Path:             "/downloads/Arrival.2016.mkv",
			DownloadClientID: 1,
			ImportMode:       "MOVE",
		},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("same-mode dedup failed: %v", err)
	}
	if sameMode.ID != first.ID {
		t.Fatalf("same-mode enqueue returned ID %d, want deduped %d", sameMode.ID, first.ID)
	}

	// Conflicting mode ("copy" while "move" is active) must return ErrCommandConflict.
	if _, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name: scheduler.CommandDownloadedMoviesScan,
		Body: scheduler.DownloadedMoviesScanBody{
			Path:             "/downloads/Arrival.2016.mkv",
			DownloadClientID: 1,
			ImportMode:       "copy",
		},
		Trigger: domain.CommandTriggerManual,
	}); !errors.Is(err, scheduler.ErrCommandConflict) {
		t.Fatalf("conflicting copy enqueue error = %v, want ErrCommandConflict", err)
	}
}

func TestDownloadedScansPreserveExactLocalPaths(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("DownloadedMoviesScan_whitespace_in_relative_dir", func(t *testing.T) {
		tmp := t.TempDir()
		rootDir := filepath.Join(tmp, "movies")
		dlDir := filepath.Join(tmp, "downloads")
		if err := os.MkdirAll(rootDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}

		st := openTestStore(t, tmp)
		_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Arrival", 2016, 329865, "tt2543164")

		relDirName := " Arrival.2016.1080p.WEB-DL.x264-LEADSPACE "
		srcFile := filepath.Join(dlDir, relDirName, "Arrival.2016.1080p.WEB-DL.x264-LEADSPACE.mkv")
		seedFakeVideoFile(t, srcFile, "movie-leading-space-bytes", now.Add(-2*time.Minute))

		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:               st,
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{rootDir},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}

		t.Chdir(dlDir)
		imported, err := svc.DownloadedMoviesScan(ctx, relDirName, 0, "copy")
		if err != nil {
			t.Fatalf("DownloadedMoviesScan(%q): %v", relDirName, err)
		}
		if imported != 1 {
			t.Fatalf("DownloadedMoviesScan imported = %d, want 1", imported)
		}
		files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
		if err != nil || len(files) != 1 {
			t.Fatalf("expected 1 movie_file imported, got %d (err=%v)", len(files), err)
		}
		if got, err := os.ReadFile(files[0].Path); err != nil || string(got) != "movie-leading-space-bytes" {
			t.Fatalf("imported file contents = %q, %v", got, err)
		}
	})

	t.Run("DownloadedEpisodesScan_whitespace_in_relative_dir", func(t *testing.T) {
		tmp := t.TempDir()
		tvRoot := filepath.Join(tmp, "tv")
		dlDir := filepath.Join(tmp, "downloads")
		if err := os.MkdirAll(tvRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}

		st := openTestStore(t, tmp)
		_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)

		relDirName := " Severance.S01E01.1080p.WEB-DL.x264-LEADSPACE "
		srcFile := filepath.Join(dlDir, relDirName, "Severance.S01E01.1080p.WEB-DL.x264-LEADSPACE.mkv")
		seedFakeVideoFile(t, srcFile, "episode-leading-space-bytes", now.Add(-2*time.Minute))

		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:               st,
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}

		t.Chdir(dlDir)
		imported, err := svc.DownloadedEpisodesScan(ctx, relDirName, 0, "copy")
		if err != nil {
			t.Fatalf("DownloadedEpisodesScan(%q): %v", relDirName, err)
		}
		if imported != 1 {
			t.Fatalf("DownloadedEpisodesScan imported = %d, want 1", imported)
		}
		efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
		if err != nil || len(efRows) != 1 {
			t.Fatalf("expected 1 episode_file imported, got %d (err=%v)", len(efRows), err)
		}
		if got, err := os.ReadFile(efRows[0].Path); err != nil || string(got) != "episode-leading-space-bytes" {
			t.Fatalf("imported file contents = %q, %v", got, err)
		}
	})
}

// Active scan conflict fallback must use an indexed lookup by (name, scan_target) instead of
// scanning all active commands, must populate the target index for custom-dedup-key scans,
// and must handle pre-existing active rows written before command_scan_targets existed.
func TestScanCommandTargetIndexNarrowsFallbackAndBackfillsPreExistingRows(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)

	preExistingDir := filepath.Join(tmp, "dl", "preexisting")
	customKeyDir := filepath.Join(tmp, "dl", "customkey")
	for _, d := range []string{preExistingDir, customKeyDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	nowStr := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	preBody, _ := json.Marshal(map[string]any{"path": preExistingDir, "importMode": "copy"})
	// Insert a pre-existing active scan directly into commands (before command_scan_targets exists),
	// plus unrelated active commands.
	if _, err := st.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
		Name:             "DownloadedMoviesScan",
		BodyJson:         string(preBody),
		Status:           string(domain.CommandStatusQueued),
		Priority:         0,
		TriggerSource:    string(domain.CommandTriggerManual),
		QueuedAt:         nowStr,
		DeduplicationKey: "legacy-custom-key-preexisting",
	}); err != nil {
		t.Fatalf("seed pre-existing scan command: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := st.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
			Name:             "RefreshMovie",
			BodyJson:         fmt.Sprintf(`{"movieId":%d}`, i+1),
			Status:           string(domain.CommandStatusQueued),
			Priority:         0,
			TriggerSource:    string(domain.CommandTriggerManual),
			QueuedAt:         nowStr,
			DeduplicationKey: fmt.Sprintf("RefreshMovie:%d", i+1),
		}); err != nil {
			t.Fatalf("seed unrelated command %d: %v", i, err)
		}
	}

	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(1))
	runner.RegisterHandler("DownloadedMoviesScan", func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})

	// 1. Pre-existing row backfilled: conflicting mode on the same path must return ErrCommandConflict.
	_, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": preExistingDir, "importMode": "move"},
		Trigger: domain.CommandTriggerManual,
	})
	if !errors.Is(err, scheduler.ErrCommandConflict) {
		t.Fatalf("expected ErrCommandConflict against pre-existing active scan, got %v", err)
	}

	// 2. Custom-dedup-key scan populates command_scan_targets and rejects conflicting mode under default key.
	customCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:             "DownloadedMoviesScan",
		Body:             map[string]any{"path": customKeyDir, "importMode": "copy"},
		Trigger:          domain.CommandTriggerManual,
		DeduplicationKey: "caller-custom-key-1",
	})
	if err != nil {
		t.Fatalf("enqueue custom-key scan: %v", err)
	}
	_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": customKeyDir, "importMode": "move"},
		Trigger: domain.CommandTriggerManual,
	})
	if !errors.Is(err, scheduler.ErrCommandConflict) {
		t.Fatalf("expected ErrCommandConflict against custom-key scan, got %v", err)
	}

	// 3. Aborting customCmd removes its target index entry so a conflicting mode can now enqueue cleanly.
	// (EXPLAIN QUERY PLAN coverage for the exact production SQL constants lives in commands_internal_test.go.)
	if _, err := runner.AbortCommand(ctx, customCmd.ID); err != nil {
		t.Fatalf("AbortCommand: %v", err)
	}
	var targetRowCount int
	if err := st.WriterDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM command_scan_targets WHERE command_id = ?`, customCmd.ID).Scan(&targetRowCount); err != nil {
		t.Fatalf("count command_scan_targets after abort: %v", err)
	}
	if targetRowCount != 0 {
		t.Fatalf("command_scan_targets rows for aborted command %d = %d, want 0", customCmd.ID, targetRowCount)
	}
	afterAbort, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": customKeyDir, "importMode": "move"},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("enqueue after abort should succeed, got %v", err)
	}
	if afterAbort.ID == customCmd.ID {
		t.Fatalf("expected new command ID after abort, got same ID %d", afterAbort.ID)
	}
}

// Scan target normalization must resolve symlinks and absolute paths so a real directory and an
// in-root symlink to it produce the same dedup identity and reject conflicting copy/move modes,
// while preserving original command bodies and missing-path behavior.
func TestScanCommandTargetCanonicalizesSymlinksAndPreservesBodyAndMissingPaths(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "downloads", "real-release")
	linkDir := filepath.Join(tmp, "downloads", "symlink-release")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkErr := os.Symlink(realDir, linkDir)

	st := openTestStore(t, tmp)
	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(1))
	for _, name := range []string{"DownloadedMoviesScan", "DownloadedEpisodesScan"} {
		runner.RegisterHandler(name, func(context.Context, domain.Command) (string, error) {
			return "ok", nil
		})
	}

	for _, cmdName := range []string{"DownloadedMoviesScan", "DownloadedEpisodesScan"} {
		t.Run(cmdName+"/symlink", func(t *testing.T) {
			if symlinkErr != nil {
				t.Skipf("symlinks unavailable: %v", symlinkErr)
			}
			// BuildDeduplicationKey must yield identical keys for real path and symlink.
			realBody, _ := json.Marshal(map[string]any{"path": realDir, "importMode": "copy"})
			linkBody, _ := json.Marshal(map[string]any{"path": linkDir, "importMode": "move"})
			kReal, err := scheduler.BuildDeduplicationKey(cmdName, string(realBody))
			if err != nil {
				t.Fatalf("BuildDeduplicationKey real: %v", err)
			}
			kLink, err := scheduler.BuildDeduplicationKey(cmdName, string(linkBody))
			if err != nil {
				t.Fatalf("BuildDeduplicationKey link: %v", err)
			}
			if kReal != kLink {
				t.Fatalf("expected identical dedup keys for real path and symlink: %q vs %q", kReal, kLink)
			}

			// Enqueue copy via linkDir first, then move via realDir -> ErrCommandConflict.
			first, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": linkDir, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("enqueue copy via linkDir: %v", err)
			}
			// Original command body must remain intact (preserving the submitted symlink spelling).
			var decodedFirst struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal([]byte(first.BodyJSON), &decodedFirst); err != nil {
				t.Fatalf("unmarshal first.BodyJSON: %v", err)
			}
			if decodedFirst.Path != linkDir {
				t.Fatalf("expected original BodyJSON path %q, got %q (raw=%s)", linkDir, decodedFirst.Path, first.BodyJSON)
			}

			_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": realDir, "importMode": "move"},
				Trigger: domain.CommandTriggerManual,
			})
			if !errors.Is(err, scheduler.ErrCommandConflict) {
				t.Fatalf("expected ErrCommandConflict for copy(linkDir) vs move(realDir), got %v", err)
			}

			// Same mode (copy) via realDir deduplicates to the original command.
			dup, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": realDir, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("enqueue copy via realDir: %v", err)
			}
			if dup.ID != first.ID {
				t.Fatalf("expected same-mode realDir scan to deduplicate to ID %d, got %d", first.ID, dup.ID)
			}

		})
		t.Run(cmdName+"/missing_path", func(t *testing.T) {
			// Missing paths without traversal segments still normalize cleanly and detect conflicts.
			missingA := filepath.Join(tmp, "downloads", "not-yet-created") + filepath.FromSlash("/./leaf/")
			missingB := filepath.Join(tmp, "downloads", "not-yet-created", "leaf")
			missCmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": missingA, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("enqueue missing path copy: %v", err)
			}
			var decodedMiss struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal([]byte(missCmd.BodyJSON), &decodedMiss); err != nil {
				t.Fatalf("unmarshal missCmd.BodyJSON: %v", err)
			}
			if decodedMiss.Path != missingA {
				t.Fatalf("expected missing path %q preserved in BodyJSON, got %q", missingA, decodedMiss.Path)
			}
			_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": missingB, "importMode": "move"},
				Trigger: domain.CommandTriggerManual,
			})
			if !errors.Is(err, scheduler.ErrCommandConflict) {
				t.Fatalf("expected ErrCommandConflict for missing path mode conflict, got %v", err)
			}

			// Traversal '..' segments must be rejected before binding/normalization.
			traversalPath := filepath.Join(tmp, "downloads", "not-yet-created") + filepath.FromSlash("/sub/../leaf")
			_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": traversalPath, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if !errors.Is(err, importer.ErrPathTraversal) {
				t.Fatalf("expected ErrPathTraversal for '..' scan path, got %v", err)
			}
		})
	}
}

// - Path-targeted scans deduplicate/conflict by cleaned path regardless of downloadClientId or custom dedup key.
// - Client-poll scans (empty path) ignore importMode so different importMode values do not falsely conflict.
func TestScanCommandDeduplicationAndImportModeConflictUseActualTarget(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, t.TempDir())
	runner := scheduler.NewCommandRunner(st, scheduler.NewEventBus(), scheduler.WithWorkerCount(1))
	for _, name := range []string{"DownloadedMoviesScan", "DownloadedEpisodesScan"} {
		runner.RegisterHandler(name, func(context.Context, domain.Command) (string, error) {
			return "ok", nil
		})
	}

	for _, cmdName := range []string{"DownloadedMoviesScan", "DownloadedEpisodesScan"} {
		t.Run(cmdName, func(t *testing.T) {
			// Verify BuildDeduplicationKey uses cleaned path (ignoring downloadClientId) for path scans,
			// and uses downloadClientId for client-poll scans.
			kPath1, err := scheduler.BuildDeduplicationKey(cmdName, `{"path":"/downloads/media/.","downloadClientId":1,"importMode":"copy"}`)
			if err != nil {
				t.Fatalf("BuildDeduplicationKey kPath1: %v", err)
			}
			kPath2, err := scheduler.BuildDeduplicationKey(cmdName, `{"path":"/downloads/media","downloadClientId":99,"importMode":"move"}`)
			if err != nil {
				t.Fatalf("BuildDeduplicationKey kPath2: %v", err)
			}
			if kPath1 != kPath2 {
				t.Fatalf("BuildDeduplicationKey path scans diverged across downloadClientId: %q vs %q", kPath1, kPath2)
			}
			kPoll1, err := scheduler.BuildDeduplicationKey(cmdName, `{"downloadClientId":1}`)
			if err != nil {
				t.Fatalf("BuildDeduplicationKey kPoll1: %v", err)
			}
			kPoll2, err := scheduler.BuildDeduplicationKey(cmdName, `{"downloadClientId":2}`)
			if err != nil {
				t.Fatalf("BuildDeduplicationKey kPoll2: %v", err)
			}
			if kPoll1 == kPoll2 {
				t.Fatalf("BuildDeduplicationKey client-poll scans should differ by downloadClientId: %q", kPoll1)
			}

			// 1. Same cleaned path + same importMode + DIFFERENT downloadClientId -> deduplicates to same command.
			first, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": "/downloads/" + cmdName + "/item/.", "downloadClientId": 1, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("Enqueue first path scan: %v", err)
			}
			dupDiffClient, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"path": "/downloads/" + cmdName + "/item", "downloadClientId": 2, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("Enqueue duplicate path scan with different client ID: %v", err)
			}
			if dupDiffClient.ID != first.ID {
				t.Fatalf("expected same-path scan with different client ID to deduplicate: got %d, want %d", dupDiffClient.ID, first.ID)
			}

			// 2. Same cleaned path + DIFFERENT importMode + custom dedup key -> ErrCommandConflict.
			_, err = runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:             cmdName,
				DeduplicationKey: "custom-override-" + cmdName,
				Body:             map[string]any{"path": "/downloads/" + cmdName + "/item", "downloadClientId": 3, "importMode": "move"},
				Trigger:          domain.CommandTriggerManual,
			})
			if !errors.Is(err, scheduler.ErrCommandConflict) {
				t.Fatalf("expected ErrCommandConflict for conflicting importMode on same path with custom dedup key, got %v", err)
			}

			// 3. Client-poll scans (empty path) ignore importMode: copy vs move must deduplicate, NOT conflict.
			poll1, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"downloadClientId": 7, "importMode": "copy"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("Enqueue client-poll scan 1: %v", err)
			}
			poll2, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
				Name:    cmdName,
				Body:    map[string]any{"downloadClientId": 7, "importMode": "move"},
				Trigger: domain.CommandTriggerManual,
			})
			if err != nil {
				t.Fatalf("Enqueue client-poll scan 2 with different importMode should not conflict: %v", err)
			}
			if poll2.ID != poll1.ID {
				t.Fatalf("expected client-poll scans to deduplicate to %d, got %d", poll1.ID, poll2.ID)
			}
		})
	}
}
