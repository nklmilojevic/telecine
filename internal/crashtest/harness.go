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
	// Setup runs with the service before abort points are counted.
	Setup func(ctx context.Context, w *World, svc *scheduler.Service) error
	// Run is the operation under test; every abort point it reaches is enumerated.
	Run func(ctx context.Context, w *World, svc *scheduler.Service) error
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
	Violations     []invariants.Violation
}

const runTimeout = 60 * time.Second

// Run plays sc against a fresh world in dir, stopping at the abortAt-th
// abort point (zero: never), then restarts and checks the invariants. It
// returns the outcome and every abort point the run reached. Paths under dir
// in violations are made relative to it.
func Run(ctx context.Context, dir string, sc Scenario, abortAt int) (_ Outcome, _ []Step, runErr error) {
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
	defer func() {
		stopWorker()
		crasher.Release()
		if started {
			select {
			case err := <-done:
				_ = err // What a released replay does is never inspected.
			case <-time.After(runTimeout):
				runErr = errors.Join(runErr, fmt.Errorf("released scenario did not exit within %s", runTimeout))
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
	w.Client.beforeRemove = func(r invariants.ClientRemoval) {
		crasher.Step(StepClientRemove, r.DownloadID)
		vs, err := invariants.CheckRemovals(ctx, w.Store.ReaderDB(), []invariants.ClientRemoval{r})
		mu.Lock()
		defer mu.Unlock()
		removalViolations = append(removalViolations, vs...)
		removalErr = errors.Join(removalErr, err)
	}
	removals := 0
	w.Client.afterRemove = func() {
		mu.Lock()
		defer mu.Unlock()
		removals++
	}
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
	case <-time.After(runTimeout):
		return Outcome{}, nil, fmt.Errorf("scenario neither finished nor reached abort point %d within %s", abortAt, runTimeout)
	}
	steps := crasher.Steps()
	if abortAt > 0 && out.Step == nil {
		return Outcome{}, nil, fmt.Errorf("abort point %d not reached: the run had %d steps, so the scenario is not deterministic", abortAt, len(steps))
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
	defer func() { _ = restarted.Close() }()
	mu.Lock()
	removed, rerr := append([]invariants.Violation(nil), removalViolations...), removalErr
	out.ClientRemovals = removals
	mu.Unlock()
	if rerr != nil {
		return Outcome{}, nil, rerr
	}
	vs, err := w.recoverAndCheck(ctx, restarted, sc.Keepers)
	if err != nil {
		return Outcome{}, nil, err
	}
	vs = append(vs, removed...)
	if sc.Verify != nil {
		problems, err := sc.Verify(ctx, w, restarted, out.Step)
		if err != nil {
			return Outcome{}, nil, fmt.Errorf("verify: %w", err)
		}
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
	imp := importer.New(w.Store, stubProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg)
	return scheduler.NewService(scheduler.ServiceConfig{
		Store:                 w.Store,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return w.Client, nil },
		Prober:                stubProber{},
		Importer:              imp,
		AllowedDownloadDirs:   []string{w.Downloads},
		RootFolders:           []string{w.Movies, w.TV},
		ReadinessAge:          time.Second,
		SampleMinDuration:     time.Second,
		Clock:                 w.clock,
	}, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return 1 << 40, nil }))
}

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

// startup runs serving's startup recovery with the importer serving builds
// (cmd/telecine runServe) against the world's data directory.
func (w *World) startup(ctx context.Context, st *store.Store) error {
	imp := importer.New(st, stubProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), importer.DefaultConfig())
	r, err := importer.RecoverAtStartup(ctx, imp, w.DataDir)
	return errors.Join(err, r.RootsErr, r.TempCleanupErr)
}

// recoverAndCheck checks the invariants after the first startup, then runs
// startup again and reports whatever that second run changed as I5.
func (w *World) recoverAndCheck(ctx context.Context, st *store.Store, keepers []invariants.Keeper) ([]invariants.Violation, error) {
	roots := []string{w.DataDir, w.Downloads, w.RecycleBin}
	if err := w.startup(ctx, st); err != nil {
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
	if err := w.startup(ctx, st); err != nil {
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
