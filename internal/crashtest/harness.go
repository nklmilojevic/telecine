package crashtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// World is one scenario's temp library, download directory, database and
// download client.
type World struct {
	Dir string
	// DataDir is the application data directory. The database lives here
	// until the crash; recovery runs against this directory after it.
	DataDir    string
	Movies     string
	TV         string
	Downloads  string
	RecycleBin string
	Store      *store.Store
	Client     *FakeClient
	Now        time.Time
	// FS is the filesystem the run's services change files through, with
	// the crasher's abort points.
	FS fsjournal.FS
	// CrashedAt is the abort point the run stopped at, nil while it runs
	// and once it completed. WhileDown and Verify can read it.
	CrashedAt *Step
	// CatalogBeforeRecovery are the paths movie_files and episode_files
	// held after the restart and before recovery ran, sorted: which side
	// of its catalog commit the crash left an operation on, which recovery
	// must not change.
	CatalogBeforeRecovery []string
	// SameFilesystem, when set, is what the scheduler asks whether two
	// paths share a filesystem, so its planning models the boundary the
	// scenario's FS fakes.
	SameFilesystem func(a, b string) (bool, error)
}

// Scenario is one lifecycle operation run against a fresh World.
type Scenario struct {
	Name string
	// Skip, when set, says why the scenario cannot run yet.
	Skip string
	// Short scenarios also run under -short.
	Short bool
	// RemovesDownload scenarios must complete a client removal, item and
	// payload, in their dry run.
	RemovesDownload bool
	// RequiredSteps must each be a substring of some "kind detail" the dry run
	// reaches, so a scenario cannot silently take another code path. One
	// ending in "$" must be a whole "kind detail".
	RequiredSteps []string
	// NoAbortPoints scenarios are expected to change nothing: their dry run
	// must reach no abort point, and is still checked.
	NoAbortPoints bool
	// Seed creates database rows and files. It runs before anything else.
	Seed func(ctx context.Context, w *World) error
	// Configure adjusts the importer the scheduler uses.
	Configure func(w *World, cfg *importer.Config)
	// BeforeRecovery checks the restarted store and the files as the crash
	// left them, before startup recovery runs. Its problems are
	// postcondition violations, like Verify's.
	BeforeRecovery func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error)
	// Setup runs with the service before abort points are counted.
	Setup func(ctx context.Context, w *World, svc *scheduler.Service) error
	// Run is the operation under test; every abort point it reaches is enumerated.
	Run func(ctx context.Context, w *World, svc *scheduler.Service) error
	// WhileDown changes the world while the process is down: after the run
	// stopped at its abort point, or completed, and before the restart. It
	// models what the download client does meanwhile, and may read the
	// store as the process left it.
	WhileDown func(ctx context.Context, w *World) error
	// Resume scenarios start serving again after the restart and recovery:
	// a new service on the restarted store runs Run once more, without
	// abort points, and every removal it makes is checked like the first
	// run's. Verify then sees the resumed run's result, as if completed.
	// The resumed run and Verify get a World whose Store is the restarted
	// one.
	Resume bool
	// Keepers are contents that must survive every abort point.
	Keepers []invariants.Keeper
	// Verify checks scenario-specific outcomes on the restarted store, such as
	// "the download was imported" after a run that completed (crashedAt nil).
	// Each problem is reported as a Postcondition violation about its
	// subject; an error means the check itself could not run.
	Verify func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error)
}

// Problem is one failed postcondition: what it is about (stable across runs,
// it is part of the baseline key) and what was wrong.
type Problem struct {
	Subject, Detail string
}

// Postcondition marks a failed Scenario.Verify check.
const Postcondition invariants.Invariant = "postcondition"

// Outcome is the state found after stopping a scenario at one abort point,
// restarting and running startup recovery.
type Outcome struct {
	AbortAt int
	// Step is where the process stopped, nil when the scenario completed.
	Step   *Step
	RunErr error
	// ClientRemovals counts removals the client finished, item and payload,
	// while the scenario ran.
	ClientRemovals int
	// ResumeRemovals counts those of the resumed run.
	ResumeRemovals int
	Violations     []invariants.Violation
}

const runTimeout = 60 * time.Second

// Run plays sc against a fresh world in dir, stopping at the abortAt-th
// abort point (zero: never), then restarts and checks the invariants. It
// returns the outcome and every abort point the run reached. Paths under dir
// in violations are made relative to it.
func Run(ctx context.Context, dir string, sc Scenario, abortAt int) (Outcome, []Step, error) {
	return run(ctx, dir, sc, abortAt, runTimeout)
}

// run is Run with timeout bounding each wait on a scenario's worker.
func run(ctx context.Context, dir string, sc Scenario, abortAt int, timeout time.Duration) (_ Outcome, _ []Step, runErr error) {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Outcome{}, nil, err
	}
	w, err := newWorld(ctx, dir)
	if err != nil {
		return Outcome{}, nil, err
	}
	crasher := NewCrasher(dir, abortAt)
	// Joining the scenario before closing its store is what makes a replay
	// release everything it holds. After inspection the worker's context is
	// cancelled so it stops early; a worker that still does not exit is a
	// harness error, and its store is closed only once it does.
	workerCtx, stopWorker := context.WithCancel(ctx)
	done := make(chan error, 1)
	started := false
	// A resumed run that timed out may still use the store and the client:
	// it is set while that run has not exited.
	var resumeRunning <-chan struct{}
	defer func() {
		stopWorker()
		if resumeRunning != nil {
			// The crashed worker stays parked while the resumed one runs:
			// released now, a call parked in the client would carry on
			// beside it. The run already failed for the timeout.
			go func() {
				<-resumeRunning
				crasher.Release()
				if started {
					err := <-done
					_ = err // What a released replay does is never inspected.
				}
				_ = w.Store.Close()
			}()
			return
		}
		crasher.Release()
		if started {
			select {
			case err := <-done:
				_ = err // What a released replay does is never inspected.
			case <-time.After(timeout):
				runErr = errors.Join(runErr, fmt.Errorf("released scenario did not exit within %s", timeout))
				go func() {
					err := <-done
					_ = err // A late replay's result is never inspected either.
					_ = w.Store.Close()
				}()
				return
			}
		}
		_ = w.Store.Close()
	}()

	if sc.Seed != nil {
		if err := sc.Seed(ctx, w); err != nil {
			return Outcome{}, nil, fmt.Errorf("seed: %w", err)
		}
	}
	svc, err := w.service(sc, crasher)
	if err != nil {
		return Outcome{}, nil, err
	}
	if sc.Setup != nil {
		if err := sc.Setup(ctx, w, svc); err != nil {
			return Outcome{}, nil, fmt.Errorf("setup: %w", err)
		}
	}
	w.Store.SetCommitHook(crasher.CommitHook)
	var mu sync.Mutex
	var removalViolations []invariants.Violation
	var removalErr error
	removals := 0
	w.Client.setRemovalHooks(func(r invariants.ClientRemoval) {
		crasher.Step(StepClientRemove, r.DownloadID)
		vs, err := invariants.CheckRemovals(ctx, w.Store.ReaderDB(), []invariants.ClientRemoval{r})
		mu.Lock()
		defer mu.Unlock()
		removalViolations = append(removalViolations, vs...)
		removalErr = errors.Join(removalErr, err)
	}, func() {
		mu.Lock()
		defer mu.Unlock()
		removals++
	})
	crasher.Arm()

	out := Outcome{AbortAt: abortAt}
	started = true
	go func() { done <- sc.Run(workerCtx, w, svc) }()
	select {
	case out.RunErr = <-done:
		started = false
	case <-crasher.Crashed():
		steps := crasher.Steps()
		out.Step = &steps[len(steps)-1]
	case <-time.After(timeout):
		return Outcome{}, nil, fmt.Errorf("scenario neither finished nor reached abort point %d within %s", abortAt, timeout)
	}
	steps := crasher.Steps()
	if abortAt > 0 && out.Step == nil {
		return Outcome{}, nil, fmt.Errorf("abort point %d not reached: the run had %d steps, so the scenario is not deterministic", abortAt, len(steps))
	}
	// The crashed process's hooks go with it: a removal while it is down is
	// the client's, not Telecine's, and must not park on the dead process's
	// abort point. A call already parked there captured its hooks earlier.
	w.Client.setRemovalHooks(nil, nil)
	w.CrashedAt = out.Step
	// WhileDown may read the store as the process left it, so it runs
	// before a finished run's store is closed.
	if sc.WhileDown != nil {
		if err := sc.WhileDown(ctx, w); err != nil {
			return Outcome{}, nil, fmt.Errorf("while down: %w", err)
		}
	}
	if out.Step == nil {
		if err := w.Store.Close(); err != nil {
			return Outcome{}, nil, err
		}
	}

	restarted, err := w.restart(ctx)
	if err != nil {
		return Outcome{}, nil, err
	}
	// A resumed run that timed out may still use the store: it is closed
	// once that run exits.
	defer func() {
		if resumeRunning == nil {
			_ = restarted.Close()
			return
		}
		go func() {
			<-resumeRunning
			_ = restarted.Close()
		}()
	}()
	// The process serving after the restart sees the restarted store.
	after := *w
	after.Store = restarted
	// The crashed process's filesystem parks every change on its dead
	// crasher: the restarted machine is the filesystem underneath.
	machine := sc.machineFS(&after)
	if machine == nil {
		machine = fsjournal.OS{}
	}
	after.FS = machine
	if after.CatalogBeforeRecovery, err = cataloguedPaths(ctx, restarted); err != nil {
		return Outcome{}, nil, err
	}
	var early []Problem
	if sc.BeforeRecovery != nil {
		if early, err = sc.BeforeRecovery(ctx, &after, restarted, out.Step); err != nil {
			return Outcome{}, nil, fmt.Errorf("before recovery: %w", err)
		}
	}
	mu.Lock()
	removed, rerr := append([]invariants.Violation(nil), removalViolations...), removalErr
	out.ClientRemovals = removals
	mu.Unlock()
	if rerr != nil {
		return Outcome{}, nil, rerr
	}
	vs, err := w.recoverAndCheck(ctx, restarted, sc.Keepers, machine)
	if err != nil {
		return Outcome{}, nil, err
	}
	vs = append(vs, removed...)
	verifyAt := out.Step
	if sc.Resume {
		resumed, running, err := after.resume(ctx, sc, timeout)
		resumeRunning = running
		if err != nil {
			return Outcome{}, nil, err
		}
		out.ResumeRemovals = resumed.removals
		vs = append(vs, resumed.violations...)
		// Verify sees a completed run, in its argument and its world.
		verifyAt = nil
		after.CrashedAt = nil
	}
	problems := early
	if sc.Verify != nil {
		later, err := sc.Verify(ctx, &after, restarted, verifyAt)
		if err != nil {
			return Outcome{}, nil, fmt.Errorf("verify: %w", err)
		}
		problems = append(problems, later...)
	}
	{
		for _, p := range problems {
			vs = append(vs, invariants.Violation{Invariant: Postcondition, Subject: p.Subject, Detail: p.Detail})
		}
	}
	prefix := dir + string(filepath.Separator)
	for i := range vs {
		vs[i].Subject = strings.ReplaceAll(vs[i].Subject, prefix, "")
		vs[i].Detail = strings.ReplaceAll(vs[i].Detail, prefix, "")
	}
	out.Violations = vs
	return out, steps, nil
}

func newWorld(ctx context.Context, dir string) (*World, error) {
	w := &World{
		Dir:        dir,
		DataDir:    filepath.Join(dir, "data"),
		Movies:     filepath.Join(dir, "movies"),
		TV:         filepath.Join(dir, "tv"),
		Downloads:  filepath.Join(dir, "downloads"),
		RecycleBin: filepath.Join(dir, "recycle"),
		Now:        time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
	}
	for _, d := range []string{w.DataDir, w.Movies, w.TV, w.Downloads, w.RecycleBin} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	st, err := store.Open(ctx, filepath.Join(w.DataDir, "telecine.db"))
	if err != nil {
		return nil, err
	}
	w.Store = st
	clientID, err := seedLibrary(ctx, w)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	w.Client = NewFakeClient(clientID, "fake")
	return w, nil
}

type stubProber struct{}

func (stubProber) Probe(context.Context, string) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{VideoFormat: "x265", Resolution: "1920x1080", RuntimeSeconds: 6300}, nil
}

var _ mediainfo.Prober = stubProber{}

func (w *World) clock() time.Time { return w.Now }

func (w *World) service(sc Scenario, crasher *Crasher) (*scheduler.Service, error) {
	return w.serviceOn(w.Store, sc, crasher)
}

// serviceOn builds the scheduler serving builds, on st, with the crasher's
// abort points in its filesystem.
func (w *World) serviceOn(st *store.Store, sc Scenario, crasher *Crasher) (*scheduler.Service, error) {
	cfg := importer.DefaultConfig()
	cfg.RootFolders = []string{w.Movies, w.TV}
	cfg.AllowedDownloadDirs = []string{w.Downloads}
	cfg.ReadinessAge = time.Second
	cfg.SampleMinDuration = time.Second
	cfg.Clock = w.clock
	if sc.Configure != nil {
		sc.Configure(w, &cfg)
	}
	if cfg.FS == nil {
		cfg.FS = fsjournal.OS{}
	}
	cfg.FS = crasher.FS(cfg.FS)
	w.FS = cfg.FS
	imp := importer.New(st, stubProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg)
	opts := []scheduler.ServiceOption{scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return 1 << 40, nil })}
	if w.SameFilesystem != nil {
		opts = append(opts, scheduler.WithSameFilesystemProvider(w.SameFilesystem))
	}
	return scheduler.NewService(scheduler.ServiceConfig{
		Store:                 st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return w.Client, nil },
		Prober:                stubProber{},
		Importer:              imp,
		AllowedDownloadDirs:   []string{w.Downloads},
		RootFolders:           []string{w.Movies, w.TV},
		ReadinessAge:          time.Second,
		SampleMinDuration:     time.Second,
		Clock:                 w.clock,
	}, opts...)
}

// cataloguedPaths are the paths of every movie and episode file row, sorted.
func cataloguedPaths(ctx context.Context, st *store.Store) ([]string, error) {
	rows, err := st.ReaderDB().QueryContext(ctx, `SELECT path FROM movie_files UNION ALL SELECT path FROM episode_files ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("list catalogued paths: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// resumed is what a resumed run did.
type resumed struct {
	removals   int
	violations []invariants.Violation
}

// resumeSubject is the subject of a resumed run that failed.
const resumeSubject = "resumed run"

// resume serves again on w's store, the restarted one: a new service runs
// sc.Run with no abort point, each client removal it makes is checked for
// I3 and I6 against that store, and the invariants are checked once it is
// done. A failed resumed run is a postcondition violation: after a restart
// the operation must be able to finish. A run still going after timeout is
// a harness error; the returned channel closes once it exits, and the store
// must stay open until then.
func (w *World) resume(ctx context.Context, sc Scenario, timeout time.Duration) (resumed, <-chan struct{}, error) {
	st := w.Store
	var (
		mu   sync.Mutex
		out  resumed
		cerr error
	)
	w.Client.setRemovalHooks(func(r invariants.ClientRemoval) {
		vs, err := invariants.CheckRemovals(ctx, st.ReaderDB(), []invariants.ClientRemoval{r})
		mu.Lock()
		defer mu.Unlock()
		out.violations = append(out.violations, vs...)
		cerr = errors.Join(cerr, err)
	}, func() {
		mu.Lock()
		defer mu.Unlock()
		out.removals++
	})
	defer w.Client.setRemovalHooks(nil, nil)
	svc, err := w.serviceOn(st, sc, NewCrasher(w.Dir, 0))
	if err != nil {
		return resumed{}, nil, err
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		err := sc.Run(runCtx, w, svc)
		svc.Stop()
		done <- err
	}()
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(timeout):
		return resumed{}, exited, fmt.Errorf("resumed run did not finish within %s", timeout)
	}
	mu.Lock()
	defer mu.Unlock()
	if cerr != nil {
		return resumed{}, nil, cerr
	}
	if runErr != nil {
		out.violations = append(out.violations, invariants.Violation{Invariant: Postcondition, Subject: resumeSubject, Detail: runErr.Error()})
	}
	vs, err := invariants.Check(ctx, st.ReaderDB(), invariants.Input{Roots: w.roots(), Keepers: sc.Keepers})
	if err != nil {
		return resumed{}, nil, err
	}
	out.violations = append(out.violations, vs...)
	return out, nil, nil
}

// roots are the directories the invariants are checked below, besides the
// catalog's own.
func (w *World) roots() []string { return []string{w.DataDir, w.Downloads, w.RecycleBin} }

// restart copies the database files as the crashed process left them and
// opens a new store on the copy, which runs migrations as serving does. The
// crashed store cannot be reopened in place: its stopped goroutine still
// holds it until the replay is released.
func (w *World) restart(ctx context.Context) (*store.Store, error) {
	return reopenCopy(ctx, w.Store.Path(), filepath.Join(w.Dir, "restarted"))
}

func reopenCopy(ctx context.Context, src, dstDir string) (*store.Store, error) {
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return nil, err
	}
	dst := filepath.Join(dstDir, filepath.Base(src))
	if err := copyFile(src, dst); err != nil {
		return nil, fmt.Errorf("copy database: %w", err)
	}
	if err := copyFile(src+"-wal", dst+"-wal"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("copy database WAL: %w", err)
	}
	return store.Open(ctx, dst)
}

// machineFS is the filesystem the scenario's Configure fakes (separate
// devices, say), without abort points: a property of the machine, which
// recovery after the restart meets as the crashed run did. nil is the
// real one.
func (sc Scenario) machineFS(w *World) fsjournal.FS {
	if sc.Configure == nil {
		return nil
	}
	cfg := importer.DefaultConfig()
	sc.Configure(w, &cfg)
	return cfg.FS
}

// startup runs serving's startup recovery with the importer serving builds
// (cmd/telecine runServe) against the world's data directory, on fsys when
// it is set.
func (w *World) startup(ctx context.Context, st *store.Store, fsys fsjournal.FS) error {
	cfg := importer.DefaultConfig()
	if fsys != nil {
		cfg.FS = fsys
	}
	imp := importer.New(st, stubProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg)
	r, err := importer.RecoverAtStartup(ctx, imp, w.DataDir)
	return errors.Join(err, r.RootsErr, r.RecycleBinErr, r.TempCleanupErr)
}

// recoverAndCheck checks the invariants after the first startup, then runs
// startup again and reports whatever that second run changed as I5.
func (w *World) recoverAndCheck(ctx context.Context, st *store.Store, keepers []invariants.Keeper, fsys fsjournal.FS) ([]invariants.Violation, error) {
	roots := w.roots()
	if err := w.startup(ctx, st, fsys); err != nil {
		return nil, fmt.Errorf("startup: %w", err)
	}
	vs, err := invariants.Check(ctx, st.ReaderDB(), invariants.Input{Roots: roots, Keepers: keepers})
	if err != nil {
		return nil, err
	}
	first, err := invariants.TakeSnapshot(ctx, st.ReaderDB(), roots)
	if err != nil {
		return nil, err
	}
	if err := w.startup(ctx, st, fsys); err != nil {
		return nil, fmt.Errorf("second startup: %w", err)
	}
	second, err := invariants.TakeSnapshot(ctx, st.ReaderDB(), roots)
	if err != nil {
		return nil, err
	}
	return append(vs, invariants.Diff(first, second)...), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
