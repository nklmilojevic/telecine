package crashtest

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// A resumed scenario serves again after the restart: its Run finishes what
// the crash stopped, its removals are checked like the first run's, and
// Verify sees it as completed.
func TestResumeFinishesWhatTheCrashStoppedAndChecksItsRemovals(t *testing.T) {
	r := movieRelease("ITEM", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	var verifiedAt []*Step
	sc := Scenario{
		Name:   "harness/resume",
		Resume: true,
		Seed:   func(_ context.Context, w *World) error { return r.offer(w, "movies", false) },
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			return w.Client.RemoveItem(ctx, r.id, true)
		},
		Verify: func(_ context.Context, _ *World, _ *store.Store, crashedAt *Step) ([]Problem, error) {
			verifiedAt = append(verifiedAt, crashedAt)
			return nil, nil
		},
	}
	out, steps, err := Run(context.Background(), t.TempDir(), sc, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].Kind != StepClientRemove {
		t.Fatalf("first run reached %v, want only the client removal", steps)
	}
	if out.ClientRemovals != 0 || out.ResumeRemovals != 1 {
		t.Errorf("removals: first run %d, resumed %d; want 0 and 1", out.ClientRemovals, out.ResumeRemovals)
	}
	// Nothing proves this download imported, so the resumed removal is I3.
	if !slices.Contains(invariantsOf(out.Violations), invariants.I3RemovalProof) {
		t.Errorf("the resumed removal was not checked: %v", out.Violations)
	}
	if len(verifiedAt) != 1 || verifiedAt[0] != nil {
		t.Errorf("Verify saw %v, want one completed run", verifiedAt)
	}
}

// A resumed run that fails is a postcondition violation about the resume.
func TestAFailedResumedRunIsAPostcondition(t *testing.T) {
	fail := errors.New("cannot finish")
	runs := 0
	sc := Scenario{
		Name:   "harness/resume-fails",
		Resume: true,
		Run: func(context.Context, *World, *scheduler.Service) error {
			runs++
			if runs == 2 {
				return fail
			}
			return nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := invariants.Violation{Invariant: Postcondition, Subject: resumeSubject, Detail: fail.Error()}
	if !slices.Contains(out.Violations, want) {
		t.Fatalf("violations %v, want %v", out.Violations, want)
	}
}

// WhileDown runs after the process stopped and before the restart, and what
// it does to the client is what the restarted process sees.
func TestWhileDownChangesTheClientBetweenTheCrashAndTheRestart(t *testing.T) {
	first := movieRelease("ITEM", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	second := movieRelease("ITEM", "Arrival.2016.1080p.BluRay.x264-NEW", -30*time.Minute)
	var mu sync.Mutex
	var order []string
	note := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, s)
	}
	sc := Scenario{
		Name: "harness/while-down",
		Seed: func(_ context.Context, w *World) error { return first.offer(w, "movies", false) },
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			return w.Client.RemoveItem(ctx, first.id, true)
		},
		WhileDown: func(ctx context.Context, w *World) error {
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return err
			}
			if len(items) != 1 || items[0].Title != first.title {
				t.Errorf("while down the client lists %v, want the item the crash left", items)
			}
			note("while-down")
			return second.offer(w, "movies", false)
		},
		Verify: func(ctx context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
			note("verify")
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			if len(items) != 1 || items[0].Title != second.title {
				t.Errorf("after the restart the client lists %v, want %s", items, second.title)
			}
			return nil, nil
		},
	}
	if _, _, err := Run(context.Background(), t.TempDir(), sc, 1); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"while-down", "verify"}) {
		t.Fatalf("order %v, want while-down before verify", order)
	}
}

// A client that hides its generation lists items without an added time, and
// removing one is a removal of an unknown generation: I6, not I3.
func TestAHiddenGenerationReachesTheRemovalCheckAsUnknown(t *testing.T) {
	r := movieRelease("ITEM", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	sc := Scenario{
		Name: "harness/hidden-generation",
		Seed: func(ctx context.Context, w *World) error {
			w.Client.HideGeneration(true)
			if err := r.offer(w, "movies", false); err != nil {
				return err
			}
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return err
			}
			if len(items) != 1 || items[0].AddedAt != nil {
				t.Errorf("listed %v, want one item without an added time", items)
			}
			return nil
		},
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			return w.Client.RemoveItem(ctx, r.id, true)
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := invariantsOf(out.Violations); !slices.Equal(got, []invariants.Invariant{invariants.I6AmbiguityKeeps}) {
		t.Fatalf("violations %v, want only I6", out.Violations)
	}
}

// The queue snapshot leaves out what only a live client poll fills, and it
// stays the same while the client cannot be reached.
func TestQueueSnapshotLeavesOutLiveProgress(t *testing.T) {
	ctx := context.Background()
	w, err := newWorld(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Store.Close() }()
	if _, err := addArrival(ctx, w); err != nil {
		t.Fatal(err)
	}
	added := w.Now.Add(-time.Hour)
	left := 30 * time.Minute
	w.Client.SetItems(download.DownloadItem{
		DownloadID: "DL1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", Category: "movies",
		Protocol: w.Client.Protocol(), Status: download.ItemStatusDownloading, OutputPath: filepath.Join(w.Downloads, "Arrival.2016.1080p.WEB-DL.x264-GRP"),
		AddedAt: &added, TotalSize: 1000, RemainingSize: 600, RemainingTime: &left, ClientStatus: "downloading",
	})
	svc, err := w.service(Scenario{}, NewCrasher(w.Dir, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Stop()
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := w.QueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Movies) != 1 || before.Movies[0]["downloadId"] != "DL1" || len(before.TV) != 0 {
		t.Fatalf("snapshot %+v, want the one movie download", before)
	}
	for _, k := range liveQueueFields {
		if _, ok := before.Movies[0][k]; ok {
			t.Errorf("snapshot keeps live field %q", k)
		}
	}
	if before.Movies[0]["trackedDownloadState"] != "downloading" {
		t.Errorf("state %v, want downloading", before.Movies[0]["trackedDownloadState"])
	}
	w.Client.SetUnreachable(true)
	if _, err := w.Client.GetItems(ctx); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("an unreachable client listed its items: %v", err)
	}
	w.Now = w.Now.Add(time.Minute)
	after, err := w.QueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("snapshot changed while the client was down:\nbefore %+v\nafter  %+v", before, after)
	}
}
