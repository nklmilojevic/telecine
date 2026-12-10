package scheduler

import (
	"context"
	"errors"
	"path/filepath"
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
		close(releaseClaimCh)
		t.Fatalf("timed out waiting for worker to claim command")
	}

	// Confirm the row is visibly 'started' in SQLite before calling AbortCommand.
	mid, err := runner.GetCommand(ctx, cmd.ID)
	if err != nil {
		close(releaseClaimCh)
		t.Fatalf("GetCommand after claim: %v", err)
	}
	if mid.Status != domain.CommandStatusStarted {
		close(releaseClaimCh)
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

	// Wait until AbortCommand has marked the active entry aborted (and canceled its context),
	// then release the worker into executeClaimedCommand.
	waitDeadline := time.After(2 * time.Second)
	for {
		runner.activeMu.Lock()
		ent := runner.active[cmd.ID]
		isAborted := ent != nil && ent.aborted.Load()
		runner.activeMu.Unlock()
		if isAborted {
			break
		}
		select {
		case <-waitDeadline:
			close(releaseClaimCh)
			t.Fatalf("timed out waiting for AbortCommand to mark active entry aborted")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(releaseClaimCh)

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

// Finding 11 (P1): Failed claim cleanup must only remove its own activeCommand pointer so
// a replacement claim by another worker keeps its cancellation handle intact.
func TestFailedClaimCleanupRespectsActiveEntryOwnership(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	runner := NewCommandRunner(st, NewEventBus(), WithWorkerCount(1))

	// Register a replacement active entry for command ID 42, then simulate an older entry
	// finishing cleanup via executeClaimedCommand / pointer-guarded deletion.
	newCtx, newCancel := context.WithCancel(ctx)
	defer newCancel()
	replacement := &activeCommand{
		ctx:    newCtx,
		cancel: newCancel,
		done:   make(chan struct{}),
	}
	staleCtx, staleCancel := context.WithCancel(ctx)
	stale := &activeCommand{
		ctx:    staleCtx,
		cancel: staleCancel,
		done:   make(chan struct{}),
	}
	stale.aborted.Store(true)

	runner.activeMu.Lock()
	runner.active[42] = replacement
	runner.activeMu.Unlock()

	// Running executeClaimedCommand with the stale entry must NOT delete replacement from r.active[42].
	runner.executeClaimedCommand(ctx, domain.Command{ID: 42, Name: "Noop"}, stale)

	runner.activeMu.Lock()
	got := runner.active[42]
	runner.activeMu.Unlock()
	if got != replacement {
		t.Fatalf("r.active[42] = %p, want replacement %p preserved", got, replacement)
	}
	select {
	case <-stale.done:
	default:
		t.Fatalf("expected stale.done closed")
	}
	if newCtx.Err() != nil {
		t.Fatalf("replacement context unexpectedly canceled: %v", newCtx.Err())
	}
}

func TestValidateCompletedTVUpgradeCandidatesRejectsOverlappingMissingEpisodes(t *testing.T) {
	svc := &Service{}
	series := domain.Series{ID: 1, QualityProfileID: 10}
	tvState := tvDecisionState{
		profiles: map[int64]domain.QualityProfile{
			10: {
				ID:             10,
				UpgradeAllowed: true,
				Cutoff:         domain.QualityWEBDL1080p.ID,
				Items: []domain.QualityProfileItem{
					{Quality: &domain.QualityHDTV720p, Allowed: true},
					{Quality: &domain.QualityWEBDL1080p, Allowed: true},
				},
			},
		},
	}
	ep1 := domain.Episode{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1}
	candidates := []importer.EpisodeCandidateAssessment{
		{
			SourcePath:  "/downloads/A-Show.S01E01.1080p.WEB-DL.mkv",
			Episodes:    []domain.Episode{ep1},
			EpisodeFile: domain.EpisodeFile{Quality: domain.QualityModel{Quality: domain.QualityWEBDL1080p}},
		},
		{
			SourcePath:  "/downloads/Z-Show.S01E01.720p.HDTV.mkv",
			Episodes:    []domain.Episode{ep1},
			EpisodeFile: domain.EpisodeFile{Quality: domain.QualityModel{Quality: domain.QualityHDTV720p}},
		},
	}

	err := svc.validateCompletedTVUpgradeCandidates(series, tvState, "Show.S01E01", tvMediaManagementSettings{}, candidates)
	if !errors.Is(err, importer.ErrAmbiguousEpisodeCandidates) {
		t.Fatalf("validateCompletedTVUpgradeCandidates overlapping missing episodes error = %v, want ErrAmbiguousEpisodeCandidates", err)
	}
}
