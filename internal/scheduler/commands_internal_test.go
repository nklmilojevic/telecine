package scheduler

import (
	"context"
	"errors"
	"path/filepath"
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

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

	got, err := runner.AbortCommand(ctx, cmd.ID)
	if err != nil {
		t.Fatalf("AbortCommand on unowned started row: %v", err)
	}
	if got.Status != domain.CommandStatusStarted {
		t.Fatalf("status = %q, want %q", got.Status, domain.CommandStatusStarted)
	}
}
