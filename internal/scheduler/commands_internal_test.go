package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func openInternalTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "scheduler-internal.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// Finding 14 / P2 #27: Deterministic claim-boundary test proving AbortCommand cancels and
// persists aborted status right after claimNextCommand commits status='started'.
func TestAbortCommandImmediatelyAfterClaimRaceFree(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))

	claimedCh := make(chan int64, 1)
	releaseClaimCh := make(chan struct{})
	var releaseClaimOnce sync.Once
	releaseClaim := func() {
		releaseClaimOnce.Do(func() { close(releaseClaimCh) })
	}
	var handlerRan atomic.Bool

	runner.onAfterClaim = func(cmdID int64) {
		claimedCh <- cmdID
		<-releaseClaimCh
	}
	runner.RegisterHandler("SlowAbortable", func(hCtx context.Context, _ domain.Command) (string, error) {
		handlerRan.Store(true)
		select {
		case <-hCtx.Done():
			return "", hCtx.Err()
		case <-time.After(3 * time.Second):
			return "finished", nil
		}
	})

	if err := runner.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer runner.Stop()
	// Registered after runner.Stop so LIFO guarantees releaseClaim runs before Stop waits on workers.
	defer releaseClaim()

	cmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:             "SlowAbortable",
		DeduplicationKey: "abort-claim-boundary",
		Trigger:          domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Wait until the worker has committed status='started' and registered r.active[cmd.ID],
	// paused before handler dispatch.
	select {
	case gotID := <-claimedCh:
		if gotID != cmd.ID {
			t.Fatalf("claimed command ID = %d, want %d", gotID, cmd.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for worker to claim command")
	}

	// Confirm the row is visibly 'started' in SQLite before calling AbortCommand.
	mid, err := runner.GetCommand(ctx, cmd.ID)
	if err != nil {
		t.Fatalf("GetCommand after claim: %v", err)
	}
	if mid.Status != domain.CommandStatusStarted {
		t.Fatalf("command status after claim = %q, want started", mid.Status)
	}

	type abortResult struct {
		cmd domain.Command
		err error
	}
	abortCh := make(chan abortResult, 1)
	go func() {
		aborted, aerr := runner.AbortCommand(ctx, cmd.ID)
		abortCh <- abortResult{cmd: aborted, err: aerr}
	}()

	// Wait until AbortCommand has BOTH marked the active entry aborted AND canceled its context
	// before releasing the worker into executeClaimedCommand.
	waitDeadline := time.After(2 * time.Second)
	var observedCtxErr error
	for {
		runner.activeMu.Lock()
		ent := runner.active[cmd.ID]
		var (
			isAborted bool
			ctxErr    error
		)
		if ent != nil {
			isAborted = ent.aborted.Load()
			ctxErr = ent.ctx.Err()
		}
		runner.activeMu.Unlock()
		if isAborted && ctxErr != nil {
			observedCtxErr = ctxErr
			break
		}
		select {
		case <-waitDeadline:
			t.Fatalf("timed out waiting for AbortCommand to mark active entry aborted and cancel its context")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	if !errors.Is(observedCtxErr, context.Canceled) {
		t.Fatalf("active entry ctx.Err() = %v, want context.Canceled before releasing worker", observedCtxErr)
	}
	releaseClaim()

	select {
	case res := <-abortCh:
		if res.err != nil {
			t.Fatalf("AbortCommand error: %v", res.err)
		}
		if res.cmd.Status != domain.CommandStatusAborted {
			t.Fatalf("AbortCommand returned status %q, want aborted", res.cmd.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for AbortCommand to finish")
	}

	if handlerRan.Load() {
		t.Fatalf("expected handler skipped when aborted before dispatch")
	}
	stored, err := runner.GetCommand(ctx, cmd.ID)
	if err != nil {
		t.Fatalf("GetCommand final: %v", err)
	}
	if stored.Status != domain.CommandStatusAborted {
		t.Fatalf("persisted status = %q, want aborted", stored.Status)
	}
}

// Finding 15 / P2 #28: Synchronize both workers idle on wakeCh, seed two queued commands
// directly in SQLite without sending enqueue wakeups, issue a SINGLE wakeup, and verify
// both workers enter the barrier concurrently via the post-claim cascade wakeup.
func TestCommandRunnerExecutesQueuedCommandsConcurrently(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(2))

	idleCh := make(chan int, 16)
	runner.onWorkerIdle = func(workerID int) {
		select {
		case idleCh <- workerID:
		default:
		}
	}

	entered := make(chan int64, 2)
	release := make(chan struct{})
	runner.RegisterHandler("BarrierCmd", func(hCtx context.Context, cmd domain.Command) (string, error) {
		entered <- cmd.ID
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

	// Wait for three idle-hook notifications: one initial idle entry from each distinct
	// worker plus the re-entry after Start()'s single startup wakeup. No other wakeup is
	// sent before seeding, so once 3 notifications from 2 distinct workers arrive, Start()'s
	// wake token has been consumed and both workers are parked on wakeCh.
	deadline := time.After(2 * time.Second)
	seenWorkers := make(map[int]int, 2)
	for totalIdle := 0; totalIdle < 3; totalIdle++ {
		select {
		case workerID := <-idleCh:
			seenWorkers[workerID]++
		case <-deadline:
			t.Fatalf("timed out waiting for startup idle barrier (total=%d, seenWorkers=%v)", totalIdle, seenWorkers)
		}
	}
	if len(seenWorkers) != 2 {
		t.Fatalf("expected 2 distinct workers to reach idle barrier, got %v", seenWorkers)
	}

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	row1, err := st.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
		Name:             "BarrierCmd",
		BodyJson:         "{}",
		Priority:         0,
		Status:           string(domain.CommandStatusQueued),
		TriggerSource:    string(domain.CommandTriggerManual),
		DeduplicationKey: "cascade-1",
		QueuedAt:         nowStr,
	})
	if err != nil {
		t.Fatalf("CreateCommand 1: %v", err)
	}
	row2, err := st.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
		Name:             "BarrierCmd",
		BodyJson:         "{}",
		Priority:         0,
		Status:           string(domain.CommandStatusQueued),
		TriggerSource:    string(domain.CommandTriggerManual),
		DeduplicationKey: "cascade-2",
		QueuedAt:         nowStr,
	})
	if err != nil {
		t.Fatalf("CreateCommand 2: %v", err)
	}

	// Issue exactly ONE wakeup; the second worker can only wake via post-claim signalWake().
	runner.signalWake()

	enterDeadline := time.After(2 * time.Second)
	gotIDs := make(map[int64]bool, 2)
	for range 2 {
		select {
		case id := <-entered:
			gotIDs[id] = true
		case <-enterDeadline:
			close(release)
			t.Fatalf("expected both workers to run concurrently from one wakeup; entered=%v", gotIDs)
		}
	}
	close(release)

	if !gotIDs[row1.ID] || !gotIDs[row2.ID] {
		t.Fatalf("expected both commands (%d, %d) entered, got %v", row1.ID, row2.ID, gotIDs)
	}

	for _, id := range []int64{row1.ID, row2.ID} {
		termDeadline := time.After(2 * time.Second)
		for {
			cmd, gerr := runner.GetCommand(ctx, id)
			if gerr != nil {
				t.Fatalf("GetCommand(%d): %v", id, gerr)
			}
			if cmd.Status == domain.CommandStatusCompleted {
				break
			}
			select {
			case <-termDeadline:
				t.Fatalf("command %d stayed in status %q", id, cmd.Status)
			default:
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
}

// Failed claim cleanup in claimNextCommand must only remove its own activeCommand pointer so
// a replacement claim by another worker keeps its cancellation handle intact.
func TestFailedClaimCleanupRespectsActiveEntryOwnership(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))

	runner.RegisterHandler("Noop", func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})
	cmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:             "Noop",
		DeduplicationKey: "failed-claim-ownership",
		Trigger:          domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	newCtx, newCancel := context.WithCancel(ctx)
	defer newCancel()
	replacement := &activeCommand{
		ctx:    newCtx,
		cancel: newCancel,
		done:   make(chan struct{}),
	}

	var stale *activeCommand
	simErr := errors.New("simulated claim commit failure")
	runner.onBeforeClaimCommit = func(cmdID int64) error {
		if cmdID != cmd.ID {
			t.Errorf("onBeforeClaimCommit cmdID = %d, want %d", cmdID, cmd.ID)
		}
		runner.activeMu.Lock()
		stale = runner.active[cmdID]
		runner.active[cmdID] = replacement
		runner.activeMu.Unlock()
		return simErr
	}

	_, claimedEntry, claimed, err := runner.claimNextCommand(ctx)
	if !errors.Is(err, simErr) {
		t.Fatalf("claimNextCommand err = %v, want %v", err, simErr)
	}
	if claimed || claimedEntry != nil {
		t.Fatalf("claimNextCommand returned claimed=%v entry=%v on rollback, want false/nil", claimed, claimedEntry)
	}
	if stale == nil {
		t.Fatalf("expected claimNextCommand to register an activeCommand before commit")
	}

	runner.activeMu.Lock()
	got := runner.active[cmd.ID]
	runner.activeMu.Unlock()
	if got != replacement {
		t.Fatalf("r.active[%d] = %p, want replacement %p preserved", cmd.ID, got, replacement)
	}
	if !stale.rolledBack.Load() {
		t.Fatalf("expected stale.rolledBack = true after failed claim")
	}
	select {
	case <-stale.done:
	default:
		t.Fatalf("expected stale.done closed after failed claim")
	}
	if !errors.Is(stale.ctx.Err(), context.Canceled) {
		t.Fatalf("stale context error = %v, want context.Canceled", stale.ctx.Err())
	}
	if newCtx.Err() != nil {
		t.Fatalf("replacement context unexpectedly canceled: %v", newCtx.Err())
	}

	stored, err := runner.GetCommand(ctx, cmd.ID)
	if err != nil {
		t.Fatalf("GetCommand: %v", err)
	}
	if stored.Status != domain.CommandStatusQueued {
		t.Fatalf("persisted status after failed claim = %q, want queued", stored.Status)
	}
}

// Regression test for PR #6 finding: AbortCommand must retry cancellation when the active claim
// it observed rolls back instead of returning a still-queued command.
func TestAbortCommandRetriesWhenObservedClaimRollsBack(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))

	runner.RegisterHandler("RollbackAbortCmd", func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})
	cmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:             "RollbackAbortCmd",
		DeduplicationKey: "abort-rollback-retry",
		Trigger:          domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	beforeCommitCh := make(chan int64, 1)
	releaseRollbackCh := make(chan struct{})
	var releaseOnce sync.Once
	releaseRollback := func() {
		releaseOnce.Do(func() { close(releaseRollbackCh) })
	}
	defer releaseRollback()

	simErr := errors.New("simulated tx commit failure")
	runner.onBeforeClaimCommit = func(cmdID int64) error {
		beforeCommitCh <- cmdID
		<-releaseRollbackCh
		return simErr
	}

	claimErrCh := make(chan error, 1)
	go func() {
		_, _, _, cerr := runner.claimNextCommand(ctx)
		claimErrCh <- cerr
	}()

	select {
	case gotID := <-beforeCommitCh:
		if gotID != cmd.ID {
			t.Fatalf("beforeCommit cmdID = %d, want %d", gotID, cmd.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for claimNextCommand pre-commit hook")
	}

	type abortRes struct {
		cmd domain.Command
		err error
	}
	abortCh := make(chan abortRes, 1)
	go func() {
		aborted, aerr := runner.AbortCommand(ctx, cmd.ID)
		abortCh <- abortRes{cmd: aborted, err: aerr}
	}()

	// Wait until AbortCommand observes the uncommitted active entry and cancels it.
	waitDeadline := time.After(2 * time.Second)
	for {
		runner.activeMu.Lock()
		ent := runner.active[cmd.ID]
		ready := ent != nil && ent.aborted.Load() && ent.ctx.Err() != nil
		runner.activeMu.Unlock()
		if ready {
			break
		}
		select {
		case <-waitDeadline:
			t.Fatalf("timed out waiting for AbortCommand to observe uncommitted active entry")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	// Trigger claim rollback; AbortCommand must wake on entry.done, notice entry.rolledBack,
	// and retry cancellation against the still-queued row.
	releaseRollback()

	select {
	case cerr := <-claimErrCh:
		if !errors.Is(cerr, simErr) {
			t.Fatalf("claimNextCommand err = %v, want %v", cerr, simErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for claimNextCommand rollback")
	}

	select {
	case res := <-abortCh:
		if res.err != nil {
			t.Fatalf("AbortCommand error: %v", res.err)
		}
		if res.cmd.Status != domain.CommandStatusAborted {
			t.Fatalf("AbortCommand returned status %q, want aborted", res.cmd.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for AbortCommand to complete after rollback")
	}

	stored, err := runner.GetCommand(ctx, cmd.ID)
	if err != nil {
		t.Fatalf("GetCommand final: %v", err)
	}
	if stored.Status != domain.CommandStatusAborted {
		t.Fatalf("persisted status = %q, want aborted", stored.Status)
	}
}

// Regression test for PR #6 finding: updateTVStateAfterImport must maintain episodeFilesBySeries
// so subsequent refreshSeriesTVState calls clean up stale per-file index entries.
func TestUpdateTVStateAfterImportUpdatesSeriesFileIndex(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	oldID := int64(10)
	tvState := &tvDecisionState{
		episodesBySeries: map[int64][]domain.Episode{
			1: {
				{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1, EpisodeFileID: &oldID},
				{ID: 102, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 2},
			},
		},
		episodesByID: map[int64]domain.Episode{
			101: {ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1, EpisodeFileID: &oldID},
			102: {ID: 102, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 2},
		},
		episodeFilesByID: map[int64]domain.EpisodeFile{
			10: {ID: 10, SeriesID: 1, Path: "/tv/Show/S01E01-old.mkv"},
		},
		episodesByFileID: map[int64][]domain.Episode{
			10: {{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1, EpisodeFileID: &oldID}},
		},
		episodeFilesBySeries: map[int64][]domain.EpisodeFile{
			1: {{ID: 10, SeriesID: 1, Path: "/tv/Show/S01E01-old.mkv"}},
		},
	}

	updateTVStateAfterImport(tvState, 1, &importer.ImportEpisodeResult{
		ImportedFiles: []importer.ImportedEpisodeFile{
			{
				EpisodeFile:   domain.EpisodeFile{ID: 20, SeriesID: 1, Path: "/tv/Show/S01E01-new.mkv"},
				Episodes:      []domain.Episode{{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1}},
				ReplacedFiles: []domain.EpisodeFile{{ID: 10, SeriesID: 1}},
			},
			{
				EpisodeFile: domain.EpisodeFile{ID: 21, SeriesID: 1, Path: "/tv/Show/S01E02.mkv"},
				Episodes:    []domain.Episode{{ID: 102, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 2}},
			},
		},
	})

	seriesFiles := tvState.episodeFilesBySeries[1]
	if len(seriesFiles) != 2 {
		t.Fatalf("episodeFilesBySeries[1] len = %d, want 2 (%+v)", len(seriesFiles), seriesFiles)
	}
	gotIDs := map[int64]bool{}
	for _, ef := range seriesFiles {
		gotIDs[ef.ID] = true
	}
	if gotIDs[10] || !gotIDs[20] || !gotIDs[21] {
		t.Fatalf("episodeFilesBySeries[1] IDs = %v, want {20, 21} without replaced 10", gotIDs)
	}

	// Reloading series 1 from the empty DB must purge newly added files 20 & 21 from
	// episodeFilesByID and episodesByFileID using episodeFilesBySeries[1].
	if err := svc.refreshSeriesTVState(ctx, tvState, 1); err != nil {
		t.Fatalf("refreshSeriesTVState: %v", err)
	}
	if len(tvState.episodeFilesByID) != 0 {
		t.Fatalf("expected episodeFilesByID purged after refresh, got %+v", tvState.episodeFilesByID)
	}
	if len(tvState.episodesByFileID) != 0 {
		t.Fatalf("expected episodesByFileID purged after refresh, got %+v", tvState.episodesByFileID)
	}
}

func TestAbortCommandUnownedStartedRowReturnsImmediately(t *testing.T) {
	ctx := context.Background()

	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))
	runner.RegisterHandler("OrphanStarted", func(_ context.Context, _ domain.Command) (string, error) {
		return "done", nil
	})

	cmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:             "OrphanStarted",
		DeduplicationKey: "orphan-started-abort",
		Trigger:          domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	now := time.Now().UTC()
	if err := cmd.Start(now); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	if err := st.WithTx(ctx, func(q *sqlc.Queries) error {
		_, uerr := updateCommandRow(ctx, q, cmd)
		return uerr
	}); err != nil {
		t.Fatalf("seed started row: %v", err)
	}

	abortCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	got, err := runner.AbortCommand(abortCtx, cmd.ID)
	if err != nil {
		t.Fatalf("AbortCommand on unowned started row: %v", err)
	}
	if got.Status != domain.CommandStatusStarted {
		t.Fatalf("status = %q, want %q", got.Status, domain.CommandStatusStarted)
	}
}

// Regression test for PR #6 Round-8 P2 (4877015799 & 4877015811):
// Explain the exact production scan-target lookup queries and verify both target-index lookup
// and primary-key lookup on commands alias c without any full table scan.
func TestProductionScanTargetLookupQueryPlansUseIndexes(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))
	if err := runner.ensureScanTargetIndex(ctx); err != nil {
		t.Fatalf("ensureScanTargetIndex: %v", err)
	}

	cases := []struct {
		name      string
		query     string
		args      []any
		wantIndex string
	}{
		{
			name:      "by_scan_target",
			query:     activeScanCommandByTargetSQL,
			args:      []any{"DownloadedMoviesScan", "/downloads/test", "unix:1:2"},
			wantIndex: "idx_command_scan_targets_name_target",
		},
		{
			name:      "by_scan_target_id",
			query:     activeScanCommandByTargetIDSQL,
			args:      []any{"DownloadedMoviesScan", "unix:1:2"},
			wantIndex: "idx_command_scan_targets_name_target_id",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := st.WriterDB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
			}
			defer func() { _ = rows.Close() }()

			var lines []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan plan: %v", err)
				}
				lines = append(lines, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("rows.Err: %v", err)
			}
			plan := strings.Join(lines, "\n")

			for _, forbidden := range []string{"SCAN c", "SCAN commands", "SCAN t", "SCAN command_scan_targets"} {
				if strings.Contains(plan, forbidden) {
					t.Fatalf("query plan must not contain %q:\n%s", forbidden, plan)
				}
			}
			if !strings.Contains(plan, tc.wantIndex) {
				t.Fatalf("expected query plan to use %s, got:\n%s", tc.wantIndex, plan)
			}
			if !strings.Contains(plan, "SEARCH c USING INTEGER PRIMARY KEY") {
				t.Fatalf("expected query plan to search commands alias c by INTEGER PRIMARY KEY, got:\n%s", plan)
			}
		})
	}
}

// Regression test for PR #6 Round-8 P1 (4877015498):
// First path-scan Enqueue (initializing command_scan_targets) overlapping a queued AbortCommand
// must not deadlock on scanTargetMu vs SQLite writer connection.
func TestFirstPathScanEnqueueOverlappingQueuedAbortDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))
	runner.RegisterHandler("RefreshMovie", func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})
	runner.RegisterHandler("DownloadedMoviesScan", func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})

	queuedCmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:             "RefreshMovie",
		DeduplicationKey: "refresh-before-scan-init",
		Trigger:          domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue RefreshMovie: %v", err)
	}

	scanDir := filepath.Join(t.TempDir(), "downloads", "overlap")
	if err := os.MkdirAll(scanDir, 0o755); err != nil {
		t.Fatal(err)
	}

	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	initializing := make(chan struct{})
	releaseInit := make(chan struct{})
	defer close(releaseInit)
	runner.onBeforeScanIndexWrite = func() {
		close(initializing)
		<-releaseInit
	}

	enqueued := make(chan error, 1)
	go func() {
		_, err := runner.Enqueue(opCtx, EnqueueCommandRequest{
			Name:    CommandDownloadedMoviesScan,
			Body:    DownloadedMoviesScanBody{Path: scanDir, ImportMode: "copy"},
			Trigger: domain.CommandTriggerManual,
		})
		enqueued <- err
	}()
	select {
	case <-initializing:
	case <-opCtx.Done():
		t.Fatal("first scan enqueue did not begin index initialization")
	}

	aborted := make(chan error, 1)
	go func() {
		_, err := runner.AbortCommand(opCtx, queuedCmd.ID)
		aborted <- err
	}()
	select {
	case err := <-aborted:
		if err != nil {
			t.Fatalf("AbortCommand while scan index initializes: %v", err)
		}
	case <-opCtx.Done():
		t.Fatal("AbortCommand blocked while scan index initialization held scanTargetMu")
	}

	releaseInit <- struct{}{}
	select {
	case err := <-enqueued:
		if err != nil {
			t.Fatalf("first scan enqueue after abort: %v", err)
		}
	case <-opCtx.Done():
		t.Fatal("first scan enqueue did not finish after abort")
	}
}

// Regression test for PR #6 Round-8 P1 (4877015486):
// Retargeting a symlink alias between enqueue and execution must still execute the scan against
// the originally bound directory (for both newly enqueued and pre-existing backfilled rows),
// detect conflicts against the original directory, and allow enqueueing a scan for the new target.
func TestPathScanBindsResolvedTargetAcrossSymlinkRetarget(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dirA := filepath.Join(tmp, "downloads", "dir-a")
	dirB := filepath.Join(tmp, "downloads", "dir-b")
	alias := filepath.Join(tmp, "downloads", "active-alias")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(dirA, alias); err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Fatalf("create scan alias: %v", err)
	}
	realDirA, err := filepath.EvalSymlinks(dirA)
	if err != nil {
		t.Fatalf("EvalSymlinks(dirA): %v", err)
	}

	t.Run("newly_enqueued", func(t *testing.T) {
		st := openInternalTestStore(t)
		runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))

		var executedPaths []string
		runner.RegisterHandler("DownloadedMoviesScan", func(_ context.Context, cmd domain.Command) (string, error) {
			var body struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal([]byte(cmd.BodyJSON), &body); err != nil {
				return "", err
			}
			executedPaths = append(executedPaths, body.Path)
			return "ok", nil
		})

		cmdA, err := runner.Enqueue(ctx, EnqueueCommandRequest{
			Name:    "DownloadedMoviesScan",
			Body:    map[string]any{"path": alias, "importMode": "copy"},
			Trigger: domain.CommandTriggerManual,
		})
		if err != nil {
			t.Fatalf("Enqueue via alias->dirA: %v", err)
		}

		// Retarget symlink alias from dirA to dirB before execution.
		if err := os.Remove(alias); err != nil {
			t.Fatalf("remove alias: %v", err)
		}
		if err := os.Symlink(dirB, alias); err != nil {
			t.Fatalf("retarget alias->dirB: %v", err)
		}
		defer func() {
			_ = os.Remove(alias)
			_ = os.Symlink(dirA, alias)
		}()

		// Conflicting mode for dirA must still conflict with cmdA.
		if _, err := runner.Enqueue(ctx, EnqueueCommandRequest{
			Name:    "DownloadedMoviesScan",
			Body:    map[string]any{"path": dirA, "importMode": "move"},
			Trigger: domain.CommandTriggerManual,
		}); !errors.Is(err, ErrCommandConflict) {
			t.Fatalf("expected ErrCommandConflict for move(dirA) while copy(alias->dirA) is queued, got %v", err)
		}

		// Enqueueing a move scan for dirB via the retargeted alias must succeed as a distinct command.
		cmdB, err := runner.Enqueue(ctx, EnqueueCommandRequest{
			Name:    "DownloadedMoviesScan",
			Body:    map[string]any{"path": alias, "importMode": "move"},
			Trigger: domain.CommandTriggerManual,
		})
		if err != nil {
			t.Fatalf("Enqueue move via retargeted alias->dirB: %v", err)
		}
		if cmdB.ID == cmdA.ID {
			t.Fatalf("expected distinct command for dirB, got same ID %d", cmdB.ID)
		}

		// Claim and execute cmdA; handler must receive realDirA (not the retargeted alias/dirB).
		claimedCmd, entry, ok, err := runner.claimNextCommand(ctx)
		if err != nil || !ok {
			t.Fatalf("claimNextCommand cmdA: ok=%v err=%v", ok, err)
		}
		if claimedCmd.ID != cmdA.ID {
			t.Fatalf("claimed ID = %d, want %d", claimedCmd.ID, cmdA.ID)
		}
		runner.executeClaimedCommand(ctx, claimedCmd, entry)

		if len(executedPaths) != 1 || executedPaths[0] != realDirA {
			t.Fatalf("cmdA executed paths = %v, want [%q]", executedPaths, realDirA)
		}
	})

	t.Run("pre_existing_backfilled", func(t *testing.T) {
		st := openInternalTestStore(t)
		nowStr := time.Now().UTC().Format(time.RFC3339)
		body, _ := json.Marshal(map[string]any{"path": alias, "importMode": "copy"})
		row, err := st.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
			Name:             "DownloadedEpisodesScan",
			BodyJson:         string(body),
			Status:           string(domain.CommandStatusQueued),
			Priority:         0,
			TriggerSource:    string(domain.CommandTriggerManual),
			QueuedAt:         nowStr,
			DeduplicationKey: "legacy-retarget-key",
		})
		if err != nil {
			t.Fatalf("seed pre-existing scan row: %v", err)
		}

		runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))
		var executedPath string
		runner.RegisterHandler("DownloadedEpisodesScan", func(_ context.Context, cmd domain.Command) (string, error) {
			var parsed struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal([]byte(cmd.BodyJSON), &parsed); err != nil {
				return "", err
			}
			executedPath = parsed.Path
			return "ok", nil
		})

		// Trigger index backfill while alias still points to dirA.
		if err := runner.ensureScanTargetIndex(ctx); err != nil {
			t.Fatalf("ensureScanTargetIndex: %v", err)
		}

		// Retarget alias to dirB before the backfilled command executes.
		if err := os.Remove(alias); err != nil {
			t.Fatalf("remove alias: %v", err)
		}
		if err := os.Symlink(dirB, alias); err != nil {
			t.Fatalf("retarget alias->dirB: %v", err)
		}
		defer func() {
			_ = os.Remove(alias)
			_ = os.Symlink(dirA, alias)
		}()

		claimedCmd, entry, ok, err := runner.claimNextCommand(ctx)
		if err != nil || !ok {
			t.Fatalf("claimNextCommand backfilled: ok=%v err=%v", ok, err)
		}
		if claimedCmd.ID != row.ID {
			t.Fatalf("claimed ID = %d, want %d", claimedCmd.ID, row.ID)
		}
		runner.executeClaimedCommand(ctx, claimedCmd, entry)

		if executedPath != realDirA {
			t.Fatalf("backfilled command executed path = %q, want %q", executedPath, realDirA)
		}
	})
}

// Regression test for PR #6 Round-8 P1 (4877015516):
// On case-insensitive filesystems, differently-cased spellings of the same existing directory
// must deduplicate same-mode scans and reject conflicting copy/move modes.
func TestPathScanRecognizesCaseAliasesOnCaseInsensitiveFS(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storedDir := filepath.Join(tmp, "downloads", "CaseDir")
	lowerDir := filepath.Join(tmp, "downloads", "casedir")
	upperDir := filepath.Join(tmp, "downloads", "CASEDIR")
	if err := os.MkdirAll(storedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	storedInfo, err := os.Stat(storedDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{lowerDir, upperDir} {
		info, err := os.Stat(alias)
		if errors.Is(err, os.ErrNotExist) {
			t.Skip("filesystem is case-sensitive")
		}
		if err != nil {
			t.Fatalf("stat case alias %q: %v", alias, err)
		}
		if !os.SameFile(storedInfo, info) {
			t.Fatalf("case alias %q did not resolve to %q", alias, storedDir)
		}
	}

	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))
	runner.RegisterHandler("DownloadedMoviesScan", func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})

	first, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": lowerDir, "importMode": "copy"},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue lowerDir copy: %v", err)
	}

	if _, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": upperDir, "importMode": "move"},
		Trigger: domain.CommandTriggerManual,
	}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expected ErrCommandConflict for upperDir move against lowerDir copy, got %v", err)
	}

	dup, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:    "DownloadedMoviesScan",
		Body:    map[string]any{"path": upperDir, "importMode": "copy"},
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		t.Fatalf("Enqueue upperDir copy: %v", err)
	}
	if dup.ID != first.ID {
		t.Fatalf("expected upperDir copy to deduplicate to %d, got %d", first.ID, dup.ID)
	}
}

func TestEnqueueScanDoesNotReuseAnOlderOccupantBinding(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	runner := NewCommandRunner(openInternalTestStore(t), nil, nil)
	runner.RegisterHandler(CommandDownloadedMoviesScan, func(context.Context, domain.Command) (string, error) { return "", nil })
	source := filepath.Join(tmp, "release")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	enqueue := func(mode, key string) (domain.Command, error) {
		return runner.Enqueue(ctx, EnqueueCommandRequest{
			Name:             CommandDownloadedMoviesScan,
			Body:             DownloadedMoviesScanBody{Path: source, ImportMode: mode},
			DeduplicationKey: key,
		})
	}
	old, err := enqueue("move", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, filepath.Join(tmp, "archived-release")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.bindScanCommandForExecution(ctx, old); err == nil {
		t.Fatal("archived release still had a usable scan binding")
	}
	current, err := enqueue("copy", "explicit-scan-key")
	if err != nil || current.ID == old.ID {
		t.Fatalf("target index reused stale command: new=%d old=%d err=%v", current.ID, old.ID, err)
	}
	again, err := enqueue("copy", "")
	if err != nil || again.ID != current.ID {
		t.Fatalf("deduplication reused wrong command: got=%d want=%d err=%v", again.ID, current.ID, err)
	}
}

func TestEnqueueScanKeepsDistinctHardLinkNames(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	first := filepath.Join(dir, "First.Movie.2026.mkv")
	second := filepath.Join(dir, "Second.Movie.2026.mkv")
	if err := os.WriteFile(first, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(first, second); err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			t.Skipf("hard links unavailable: %v", err)
		}
		t.Fatal(err)
	}
	runner := NewCommandRunner(openInternalTestStore(t), nil)
	runner.RegisterHandler(CommandDownloadedMoviesScan, func(context.Context, domain.Command) (string, error) { return "", nil })
	var ids []int64
	for _, path := range []string{first, second, second} {
		cmd, err := runner.Enqueue(ctx, EnqueueCommandRequest{
			Name:             CommandDownloadedMoviesScan,
			Body:             DownloadedMoviesScanBody{Path: path},
			DeduplicationKey: "scan",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, cmd.ID)
	}
	if ids[0] == ids[1] || ids[1] != ids[2] {
		t.Fatalf("command IDs = %v; different names must enqueue separately and the same name must deduplicate", ids)
	}
}

func TestEnqueueConcurrentPathScansShareAnActiveCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runner := NewCommandRunner(openInternalTestStore(t), NewEventBus())
	runner.RegisterHandler(CommandDownloadedEpisodesScan, func(context.Context, domain.Command) (string, error) {
		return "ok", nil
	})
	path := t.TempDir()

	start := make(chan struct{})
	var wg sync.WaitGroup
	keys := []string{"client-one", "client-two", "client-three", "client-four"}
	commands := make([]domain.Command, len(keys))
	errs := make([]error, len(keys))
	for i, key := range keys {
		wg.Go(func() {
			<-start
			commands[i], errs[i] = runner.Enqueue(ctx, EnqueueCommandRequest{
				Name:             CommandDownloadedEpisodesScan,
				DeduplicationKey: key,
				Body:             DownloadedEpisodesScanBody{Path: path, ImportMode: "copy"},
			})
		})
	}
	close(start)
	wg.Wait()
	for i, cmd := range commands {
		if errs[i] != nil || cmd.ID == 0 || cmd.ID != commands[0].ID {
			t.Fatalf("enqueue %d: id = %d, err = %v; want active command %d", i, cmd.ID, errs[i], commands[0].ID)
		}
	}
}

func TestFindActiveScanCandidateReleasesReaderBeforeCheckingIndexedTarget(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, nil)
	name, path := CommandDownloadedEpisodesScan, t.TempDir()
	runner.RegisterHandler(name, func(context.Context, domain.Command) (string, error) { return "ok", nil })
	queued, err := runner.Enqueue(ctx, EnqueueCommandRequest{
		Name: name, DeduplicationKey: "first-client", Body: DownloadedEpisodesScanBody{Path: path},
	})
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	reader := st.ReaderDB()
	row, err := findActiveScanCandidate(ctx, reader, "second-client", name, path, scanTargetFileIdentity(path), func(activeScanCandidate) (bool, error) {
		if n := reader.Stats().InUse; n != 0 {
			t.Fatalf("indexed candidate check still holds %d reader connections", n)
		}
		return true, nil
	})
	if err != nil || row.ID != queued.ID {
		t.Fatalf("indexed lookup got command %d, want %d: %v", row.ID, queued.ID, err)
	}
}

func TestValidateBoundScanTargetWithoutFileIdentity(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := validateBoundScanTarget(tmp, ""); err != nil {
		t.Fatalf("regular bound path without ID: %v", err)
	}
	alias := filepath.Join(tmp, "alias")
	if err := os.Symlink(tmp, alias); err != nil {
		t.Fatal(err)
	}
	if err := validateBoundScanTarget(alias, ""); err == nil {
		t.Fatal("bound paths must be canonical even when no file identity is saved")
	}
}

// - bindScanCommandForExecution rejects replaced target directory (changed filesystem identity)
// - bindScanCommandForExecution preserves exact trailing-space pathnames
// - rewriteScanBodyPath preserves 64-bit integer precision without float64 rounding
// - normalizeScanTargetPath rejects '..' traversal segments before binding
func TestScanBindingRejectsReplacedOrTraversingTargetsAndKeepsExactPathsAndIntegers(t *testing.T) {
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

// Enqueue must propagate unexpected errors while reading the scan binding.
func TestEnqueuePropagatesScanBindingLookupFailure(t *testing.T) {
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
