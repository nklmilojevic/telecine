package crashtest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A resumed scenario serves again after the restart: its Run finishes what
// the crash stopped, its removals are checked like the first run's, and
// Verify sees it as completed.
func TestResumeFinishesWhatTheCrashStoppedAndChecksItsRemovals(t *testing.T) {
	r := movieRelease("ITEM", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	var verifiedAt, worldCrashedAt, runCrashedAt []*Step
	sc := Scenario{
		Name:   "harness/resume",
		Resume: true,
		Seed:   func(_ context.Context, w *World) error { return r.offer(w, "movies", false) },
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			runCrashedAt = append(runCrashedAt, w.CrashedAt)
			return w.Client.RemoveItem(ctx, r.id, true)
		},
		Verify: func(_ context.Context, w *World, _ *store.Store, crashedAt *Step) ([]Problem, error) {
			verifiedAt = append(verifiedAt, crashedAt)
			worldCrashedAt = append(worldCrashedAt, w.CrashedAt)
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
	// The world says the same: the resumed run completed.
	if len(worldCrashedAt) != 1 || worldCrashedAt[0] != nil {
		t.Errorf("Verify's world crashed at %v, want one completed run", worldCrashedAt)
	}
	if out.Step == nil {
		t.Error("the outcome lost the step the first run crashed at")
	}
	// Both runs are runs in progress, the resumed one too.
	if len(runCrashedAt) != 2 || runCrashedAt[0] != nil || runCrashedAt[1] != nil {
		t.Errorf("Run saw the world crashed at %v, want two runs in progress", runCrashedAt)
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
			if _, err := os.Stat(filepath.Join(w.Dir, "restarted", filepath.Base(w.Store.Path()))); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("while down the restarted database exists already: %v", err)
			}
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
		ClientStatusDetail: "3 of 5 pieces",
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
	for _, k := range []string{"sizeleft", "timeleft", "estimatedCompletionTime", "clientStatus", "clientStatusDetail"} {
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

// A client removal while Telecine is down is the client's: it neither
// parks on the crashed process's abort point nor counts as Telecine's.
func TestARemovalWhileDownDoesNotRunTheCrashedProcessHooks(t *testing.T) {
	r := movieRelease("ITEM", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	sc := Scenario{
		Name: "harness/removed-while-down",
		Seed: func(_ context.Context, w *World) error { return r.offer(w, "movies", false) },
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			return w.Client.RemoveItem(ctx, r.id, true)
		},
		WhileDown: func(ctx context.Context, w *World) error {
			return w.Client.RemoveItem(ctx, r.id, true)
		},
		// Checked before the crashed worker is released: the removal while
		// down is what took the item and its payload.
		Verify: func(ctx context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
			var problems []Problem
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			if len(items) != 0 {
				problems = append(problems, Problem{"client", fmt.Sprintf("the client still lists %v after the removal while down", items)})
			}
			if _, err := os.Stat(r.dir(w)); !errors.Is(err, fs.ErrNotExist) {
				problems = append(problems, Problem{"payload", fmt.Sprintf("the payload is still there after the removal while down: %v", err)})
			}
			return problems, nil
		},
	}
	type result struct {
		out Outcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, _, err := run(context.Background(), t.TempDir(), sc, 1, 10*time.Second)
		done <- result{out, err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.out.Step == nil || res.out.Step.Kind != StepClientRemove {
			t.Fatalf("stopped at %v, want the client removal", res.out.Step)
		}
		if res.out.ClientRemovals != 0 {
			t.Errorf("the client's own removal counted as %d Telecine removals", res.out.ClientRemovals)
		}
		if len(res.out.Violations) != 0 {
			t.Errorf("violations %v, want none", res.out.Violations)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the replay hung on a removal made while Telecine was down")
	}
}

// A resumed run that times out keeps running, so the crashed worker parked
// in a client removal stays parked until it exits: released earlier, that
// removal would delete the item beside the resumed run.
func TestACrashedRemovalStaysParkedWhileATimedOutResumeRuns(t *testing.T) {
	r := movieRelease("ITEM", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	unblock := make(chan struct{})
	var release sync.Once
	// The blocked resumed run is let go however the test ends.
	defer release.Do(func() { close(unblock) })
	var world *World
	var crasher *Crasher
	runs := 0
	sc := Scenario{
		Name:   "harness/resume-times-out",
		Resume: true,
		Seed: func(_ context.Context, w *World) error {
			world = w
			return r.offer(w, "movies", false)
		},
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			runs++
			if runs == 1 {
				f, ok := w.FS.(crashFS)
				if !ok {
					return fmt.Errorf("the first run's filesystem is %T, want the crasher's", w.FS)
				}
				crasher = f.c
				return w.Client.RemoveItem(ctx, r.id, true)
			}
			<-unblock
			return nil
		},
	}
	dir := t.TempDir()
	result := make(chan error, 1)
	go func() {
		_, _, err := run(context.Background(), dir, sc, 1, 500*time.Millisecond)
		result <- err
	}()
	var err error
	select {
	case err = <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("the harness waited on the resumed run past its timeout")
	}
	if err == nil || !strings.Contains(err.Error(), "resumed run did not finish within") {
		t.Fatalf("run: %v, want the resumed run's timeout", err)
	}
	items, gerr := world.Client.GetItems(context.Background())
	_, serr := os.Stat(r.dir(world))
	if crasher == nil {
		t.Fatal("the first run never recorded its crasher")
	}
	select {
	case <-crasher.release:
		t.Error("the crashed worker was released while the resumed run was still running")
	default:
	}
	release.Do(func() { close(unblock) })
	if gerr != nil {
		t.Fatal(gerr)
	}
	if len(items) != 1 || serr != nil {
		t.Errorf("while the resumed run is still running the client lists %v and the payload stat is %v; want the parked removal not yet done", items, serr)
	}
	// Once the resumed run exits, the crashed worker is released and
	// finishes its removal.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(r.dir(world)); errors.Is(err, fs.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the crashed worker was never released after the resumed run exited")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// After the restart, the resumed run and Verify reach the restarted store
// through the World, not the crashed or closed one.
func TestTheResumedRunAndVerifySeeTheRestartedStore(t *testing.T) {
	runs := 0
	sc := Scenario{
		Name:   "harness/resumed-store",
		Resume: true,
		Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
			runs++
			// Through a transaction, so the first run parks before its
			// commit with that store still open beside the restarted one.
			return w.Store.WithTx(ctx, func(q *sqlc.Queries) error {
				_, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "crashtest:run", ValueJson: strconv.Itoa(runs), UpdatedAt: w.Now.Format(time.RFC3339)})
				return err
			})
		},
		Verify: func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
			if w.Store != st {
				return []Problem{{"world store", "Verify's World does not hold the restarted store"}}, nil
			}
			got, err := st.ReadQueries().GetSetting(ctx, "crashtest:run")
			if err != nil {
				return nil, err
			}
			if got.ValueJson != "2" {
				return []Problem{{"resumed write", "the restarted store holds run " + got.ValueJson + ", want 2"}}, nil
			}
			return nil, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out.Step == nil || out.Step.Kind != StepCommit {
		t.Fatalf("stopped at %v, want the first run's commit", out.Step)
	}
	if len(out.Violations) != 0 {
		t.Fatalf("violations %v, want none", out.Violations)
	}
}

// A resumed run that ignores its context is a harness error after the
// timeout, not a hang; its store stays open until it exits.
func TestAResumedRunThatIgnoresItsContextTimesOut(t *testing.T) {
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	read := make(chan error, 1)
	runs := 0
	sc := Scenario{
		Name:   "harness/resume-hangs",
		Resume: true,
		Run: func(_ context.Context, w *World, _ *scheduler.Service) error {
			runs++
			if runs == 2 {
				<-release
				// Released only once Run has returned: the restarted
				// store must still be open.
				_, err := w.Store.ReadQueries().ListSettings(context.Background())
				read <- err
			}
			return nil
		},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := run(context.Background(), t.TempDir(), sc, 0, 200*time.Millisecond)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "resumed run did not finish") {
			t.Fatalf("err = %v, want the resume timeout", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run waited on a resumed run that ignores its context")
	}
	released = true
	close(release)
	select {
	case err := <-read:
		if err != nil {
			t.Fatalf("the timed-out resumed run read a closed store: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the released resumed run never read the store")
	}
}

// Taking a snapshot polls no client: a report the client changed since the
// last poll is not in it, however long ago that poll was.
func TestQueueSnapshotDoesNotPollTheClient(t *testing.T) {
	ctx := context.Background()
	w, err := newWorld(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Store.Close() }()
	if _, err := addArrival(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
		t.Fatal(err)
	}
	// One active download of each, the Radarr and the Sonarr queue's.
	if err := offerDownloading(w, arrival1080, "movies"); err != nil {
		t.Fatal(err)
	}
	movie, err := w.Client.GetItems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := offerDownloading(w, severance1080, "tv"); err != nil {
		t.Fatal(err)
	}
	tv, err := w.Client.GetItems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.Client.SetItems(append(movie, tv...)...)
	svc, err := w.service(Scenario{}, NewCrasher(w.Dir, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Stop()
	if err := poll(ctx, svc); err != nil {
		t.Fatal(err)
	}
	items, err := w.Client.GetItems(ctx)
	if err != nil || len(items) != 2 {
		t.Fatalf("client lists %v, %v", items, err)
	}
	for i := range items {
		items[i].RemainingSize = 100
	}
	w.Client.SetItems(items...)
	w.Now = w.Now.Add(time.Hour)
	var mu sync.Mutex
	listings := 0
	w.Client.setListed(func() {
		mu.Lock()
		defer mu.Unlock()
		listings++
	})
	defer w.Client.setListed(nil)
	snap, err := w.LiveQueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	n := listings
	mu.Unlock()
	if n != 0 {
		t.Errorf("the snapshot listed the client %d times, want never", n)
	}
	if len(snap.Movies) != 1 || snap.Movies[0]["sizeleft"] != 600.0 {
		t.Fatalf("snapshot %v, want the last poll's 600 bytes left", snap.Movies)
	}
	if len(snap.TV) != 1 || snap.TV[0]["sizeleft"] != 600.0 {
		t.Fatalf("TV snapshot %v, want the last poll's 600 bytes left", snap.TV)
	}
}

// A paged response that does not hold every record is not a snapshot.
func TestAPartialQueuePageIsRefused(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"totalRecords":1,"records":[{"id":1}]}`: true,
		`{"totalRecords":0,"records":[]}`:         true,
		`{"totalRecords":2,"records":[{"id":1}]}`: false,
		`{"totalRecords":0,"records":[{"id":1}]}`: false,
		`{"records":[{"id":1}]}`:                  false,
		`{"totalRecords":1,"records":[{"id":1}]`:  false,
		`{"totalRecords":0}`:                      false,
		`{"totalRecords":0,"records":null}`:       false,
	} {
		if _, err := wholePage([]byte(body)); (err == nil) != ok {
			t.Errorf("wholePage(%s) err = %v, want ok %v", body, err, ok)
		}
	}
}

// The TV snapshot is the Sonarr queue clients read: fields the Sonarr
// handler derives, such as the episode and whether it has a file, are in it.
func TestTheTVSnapshotIsTheSonarrQueue(t *testing.T) {
	ctx := context.Background()
	w, err := newWorld(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Store.Close() }()
	series, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080)
	if err != nil {
		t.Fatal(err)
	}
	if err := offerDownloading(w, severance1080, "tv"); err != nil {
		t.Fatal(err)
	}
	svc, err := w.service(Scenario{}, NewCrasher(w.Dir, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Stop()
	if err := poll(ctx, svc); err != nil {
		t.Fatal(err)
	}
	snap, err := w.LiveQueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.TV) != 1 {
		t.Fatalf("TV queue %v, want one record", snap.TV)
	}
	rec := snap.TV[0]
	for field, want := range map[string]any{
		"seriesId": float64(series.ID), "episodeHasFile": false, "trackedDownloadState": "downloading",
		"estimatedCompletionTime": w.Now.Add(30 * time.Minute).UTC().Format(time.RFC3339),
	} {
		if rec[field] != want {
			t.Errorf("%s = %v, want %v", field, rec[field], want)
		}
	}
	// severance1080 is S01E01's download; S01E02 stays unlinked.
	var episodeID int64
	if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT id FROM episodes WHERE series_id = ? AND season_number = 1 AND episode_number = 1`, series.ID).Scan(&episodeID); err != nil {
		t.Fatal(err)
	}
	if rec["episodeId"] != float64(episodeID) {
		t.Errorf("episodeId = %v, want S01E01's %d", rec["episodeId"], episodeID)
	}
	// Once S01E01 has a file, the record says so: the field is read from
	// the episode, not left at its zero value.
	res, err := w.Store.WriterDB().ExecContext(ctx, `INSERT INTO episode_files (series_id, season_number, relative_path, path, size, date_added, quality_json)
		VALUES (?, 1, 'S01E01.mkv', ?, 1, 't', '{}')`, series.ID, filepath.Join(w.TV, "Severance", "S01E01.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	fileID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = ? WHERE id = ?`, fileID, episodeID); err != nil {
		t.Fatal(err)
	}
	snap, err = w.LiveQueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.TV) != 1 || snap.TV[0]["episodeHasFile"] != true || snap.TV[0]["episodeId"] != float64(episodeID) {
		t.Errorf("TV queue once S01E01 has a file: %v, want its record with episodeHasFile true", snap.TV)
	}
}
