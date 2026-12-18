package scheduler_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// runCommand runs one command on svc and returns it once it has ended.
func runCommand(t *testing.T, st *store.Store, svc *scheduler.Service, req scheduler.EnqueueCommandRequest) domain.Command {
	t.Helper()
	ctx := context.Background()
	runner := scheduler.NewCommandRunner(st, svc.EventBus(), scheduler.WithWorkerCount(1))
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runner.Stop)
	cmd, err := runner.Enqueue(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return waitCommandTerminal(t, runner, cmd.ID)
}

// A movie rescan that skips one movie still says how many it rescanned,
// beside the movie it skipped.
func TestRescanMovieCommandReportsTheMoviesRescannedBesideOneItSkipped(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	goldenMovie.second(w)
	w.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '[]', 't')`, goldenMovie.legacyKey(w))

	final := runCommand(t, w.st, w.svc, scheduler.EnqueueCommandRequest{Name: scheduler.CommandRescanMovie, Body: scheduler.RescanMovieBody{}})
	report := final.Message + " " + final.Exception
	if final.Status != domain.CommandStatusFailed || !strings.Contains(report, "rescanned 1 movie(s); not all were rescanned") || !strings.Contains(report, fmt.Sprintf("movie %d", w.movie.ID)) {
		t.Fatalf("rescan command = %s %q %q; want the rescanned count and the skipped movie", final.Status, final.Message, final.Exception)
	}
	if rows := w.rows(`SELECT relative_path FROM movie_files`); len(rows) != 1 {
		t.Fatalf("movie files = %v, want the other movie's video catalogued", rows)
	}
}

// A rename command whose rename committed but could not finish says the
// files were renamed, beside the error.
func TestRenameCommandsReportACommittedRenameWhoseJournalCannotFinish(t *testing.T) {
	t.Run("movie", func(t *testing.T) {
		f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
		refuseFinishingFileOps(t, f.st)
		final := runCommand(t, f.st, f.svc, scheduler.EnqueueCommandRequest{Name: scheduler.CommandRenameFiles, Body: scheduler.RenameFilesBody{MovieID: f.movieID}})
		if final.Status != domain.CommandStatusFailed || !strings.Contains(final.Exception, "Renamed 1 file(s)") || !strings.Contains(final.Exception, "refused") {
			t.Fatalf("rename command = %s %q %q; want it failed with the committed rename and the refusal", final.Status, final.Message, final.Exception)
		}
	})
	t.Run("series", func(t *testing.T) {
		f := newSeriesRenameFixture(t)
		refuseFinishingFileOps(t, f.st)
		final := runCommand(t, f.st, f.svc, scheduler.EnqueueCommandRequest{Name: scheduler.CommandRenameSeries, Body: scheduler.RenameSeriesBody{SeriesID: f.seriesID}})
		if final.Status != domain.CommandStatusFailed || !strings.Contains(final.Exception, "Renamed 1 episode file(s)") || !strings.Contains(final.Exception, "refused") {
			t.Fatalf("rename command = %s %q %q; want it failed with the committed rename and the refusal", final.Status, final.Message, final.Exception)
		}
	})
}

// A pre-journal backup beside a movie's file is reported by its path and
// why it was kept, not as a journal operation.
func TestRescanMoviesReportsAPreJournalBackupByPath(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	files := w.rows(`SELECT f.relative_path, m.path FROM movie_files f JOIN movies m ON m.id = f.movie_id`)
	if len(files) != 1 {
		t.Fatalf("movie files = %v", files)
	}
	backup := filepath.Join(fmt.Sprint(files[0]["path"]), fmt.Sprint(files[0]["relative_path"])) + importer.BackupFileSuffix
	writeFile(t, backup, "the old file")

	_, err := w.svc.RescanMovies(w.ctx, []int64{w.movie.ID})
	if err == nil || !strings.Contains(err.Error(), filepath.Base(backup)) || !strings.Contains(err.Error(), "pre-journal backup") ||
		strings.Contains(err.Error(), "of group") {
		t.Fatalf("RescanMovies = %v; want the backup reported by path and reason", err)
	}
	if got := readFile(t, backup); got != "the old file" {
		t.Fatalf("backup after the rescan = %q", got)
	}
}

// A rescan that settles an interrupted import whose replaced file changed
// since reports the file recovery kept.
func TestRescanMoviesReportsWhatItsRecoveryKept(t *testing.T) {
	ctx := context.Background()
	w := newGoldenWorld(t, goldenMovie)
	dir := w.movie.Path
	old, next := filepath.Join(dir, "Dune (2021) old.mkv"), filepath.Join(dir, "Dune (2021).mkv")
	writeFile(t, old, "the replaced file")
	src := filepath.Join(w.dl, "next.mkv")
	seedFakeVideoFile(t, src, "the new file", w.time())

	lock, err := fsjournal.LockMedia(ctx, w.st, fsjournal.Movie(w.movie.ID))
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(w.st, fsjournal.OS{}, fsjournal.WithRoots(filepath.Dir(dir), w.dl)).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, next, fsjournal.PlaceCopy)
	g.Retire(old, next)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	// The replaced file changes before its retirement runs.
	writeFile(t, old, "the replaced file, edited since")

	n, err := w.svc.RescanMovies(ctx, []int64{w.movie.ID})
	kept, ok := err.(*scheduler.RescanKept)
	if n != 1 || !ok || !strings.Contains(kept.Error(), "kept") || !strings.Contains(kept.Error(), filepath.Base(old)) {
		t.Fatalf("RescanMovies = %d, %v; want one rescanned movie and the file recovery kept reported", n, err)
	}
	if got := readFile(t, old); got != "the replaced file, edited since" {
		t.Fatalf("replaced file after the rescan = %q", got)
	}
	if _, err := os.Stat(next); err != nil {
		t.Fatalf("new file after the rescan: %v", err)
	}
}
