package library_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func (e *tvEnv) storeBin(key, value string) {
	e.t.Helper()
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{Key: key, ValueJson: value}); err != nil {
		e.t.Fatal(err)
	}
}

func TestDeleteEpisodeFileWithAnExplicitlyEmptyTVBinDeletesRatherThanUseTheMovieBin(t *testing.T) {
	e := newTVEnv(t)
	movieBin := filepath.Join(filepath.Dir(e.root), "movie-recycle")
	e.storeBin("mediamanagement", `{"recycleBinPath":"`+movieBin+`"}`)
	e.storeBin("tv_mediamanagement", `{"recycleBinPath":""}`)

	if err := e.svc.DeleteEpisodeFile(e.ctx, e.fileID, true); err != nil {
		t.Fatal(err)
	}
	assertGone(t, e.episode)
	assertGone(t, movieBin)
}

func TestDeleteEpisodeFilePrefersTheTVBinOverTheMovieBin(t *testing.T) {
	e := newTVEnv(t)
	movieBin := filepath.Join(filepath.Dir(e.root), "movie-recycle")
	e.storeBin("mediamanagement", `{"recycleBinPath":"`+movieBin+`"}`)
	e.storeRecycleBin("tv_mediamanagement")

	if err := e.svc.DeleteEpisodeFile(e.ctx, e.fileID, true); err != nil {
		t.Fatal(err)
	}
	assertGone(t, e.episode)
	assertContent(t, filepath.Join(e.bin, "Severance", "Season 1", "Severance.S01E01.mkv"), "episode")
	assertGone(t, movieBin)
}

func TestDeleteSeriesStopsWhenAnEarlierOperationIsRefused(t *testing.T) {
	e := newTVEnv(t)
	ctx := context.Background()
	// An earlier group committed the removal of a folder someone has since
	// put a file in, so settling it refuses.
	busy := filepath.Join(e.series.Path, "Season 2")
	if err := os.MkdirAll(busy, 0o750); err != nil {
		t.Fatal(err)
	}
	lock, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Series(e.series.ID))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.RemoveDir(busy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	late := e.write("Season 2/Severance.S02E01.mkv", "late")

	if err := e.svc.Delete(e.ctx, e.series.ID, true); err == nil {
		t.Fatal("Delete went ahead although an earlier operation was refused")
	}
	if _, err := e.svc.Get(e.ctx, e.series.ID); err != nil {
		t.Fatalf("series after a refused delete: %v", err)
	}
	assertContent(t, e.episode, "episode")
	assertContent(t, late, "late")
}

func TestDeleteSeriesRecordsTheImportExclusionWithTheCommittedDelete(t *testing.T) {
	e := newTVEnv(t)
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `CREATE TRIGGER refuse_done BEFORE UPDATE OF status ON file_ops
		WHEN NEW.status = 'done' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}

	err := e.svc.DeleteSeries(e.ctx, e.series.ID, library.SeriesDeleteOptions{DeleteFiles: true, AddImportExclusion: true})
	if !errors.Is(err, library.ErrDeleteUnfinished) {
		t.Fatalf("DeleteSeries = %v, want ErrDeleteUnfinished", err)
	}
	if _, err := e.svc.Get(e.ctx, e.series.ID); !errors.Is(err, library.ErrSeriesNotFound) {
		t.Fatalf("series after delete: %v", err)
	}
	if _, err := e.st.ReadQueries().GetSeriesImportExclusionByTVDBID(e.ctx, e.series.TvdbID); err != nil {
		t.Fatalf("import exclusion after a committed delete: %v", err)
	}
}

func TestDeleteMovieRetriesAnEmptyFolderDeleteThatRolledBack(t *testing.T) {
	e := newMoveEnv(t, nil)
	if err := os.Remove(e.cataloguedFile()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `DELETE FROM movie_files`); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.src, "extras"), 0o750); err != nil {
		t.Fatal(err)
	}
	refuseDeletes(t, e.st, "movies")
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil {
		t.Fatal("DeleteMovie succeeded although the catalog refused")
	}
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `DROP TRIGGER refuse_delete`); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("retry after the rollback: %v", err)
	}
	assertGone(t, e.src)
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); !errors.Is(err, library.ErrMovieNotFound) {
		t.Fatalf("movie after delete: %v", err)
	}
}

type fixedMovieProvider struct {
	metadata.Provider
	movie domain.Movie
}

func (p fixedMovieProvider) LookupTMDB(context.Context, int) (*domain.Movie, error) {
	m := p.movie
	return &m, nil
}

// A movie added at the folder of one whose delete committed but did not
// finish waits for that delete, so replaying it cannot remove files the
// new movie catalogues.
func TestAddMovieFinishesAnUnfinishedDeleteOfItsFolderFirst(t *testing.T) {
	var fail atomic.Bool
	e := newMoveEnv(t, func(string) fsjournal.FS {
		return hookfs.New(func(op, from, _ string) error {
			if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) && fail.Load() {
				return errors.New("injected I/O error")
			}
			return nil
		})
	})
	fail.Store(true)
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, library.ErrDeleteUnfinished) {
		t.Fatalf("DeleteMovie = %v, want ErrDeleteUnfinished", err)
	}
	fail.Store(false)
	var profile int64
	if err := e.st.WriterDB().QueryRowContext(e.ctx, `SELECT id FROM quality_profiles LIMIT 1`).Scan(&profile); err != nil {
		t.Fatal(err)
	}
	svc, err := library.NewService(library.ServiceConfig{Store: e.st, Provider: fixedMovieProvider{movie: domain.Movie{TMDBID: 329865, Title: "Arrival", Year: 2016}}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.AddMovie(e.ctx, library.AddMovieRequest{TMDBID: 329865, QualityProfileID: profile, RootFolderPath: e.rootA, Path: e.src}); err != nil {
		t.Fatal(err)
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) != 0 {
		t.Fatalf("open ops after the add = %d, %v; want the earlier delete finished", len(open), err)
	}
	assertGone(t, filepath.Join(e.src, "Arrival (2016).mkv"))
}

// An add that finishes an earlier delete reports the folder that delete
// kept because a file arrived in it since: the refusal is final once the
// settle closes it, so no later settle would tell of it.
func TestAddMovieReportsTheFolderAnEarlierDeleteItFinishedKept(t *testing.T) {
	var fail atomic.Bool
	e := newMoveEnv(t, func(string) fsjournal.FS {
		return hookfs.New(func(op, from, _ string) error {
			if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) && fail.Load() {
				return errors.New("injected I/O error")
			}
			return nil
		})
	})
	fail.Store(true)
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, library.ErrDeleteUnfinished) {
		t.Fatalf("DeleteMovie = %v, want ErrDeleteUnfinished", err)
	}
	fail.Store(false)
	arrived := filepath.Join(e.src, "arrived.nfo")
	if err := os.WriteFile(arrived, []byte("arrived since"), 0o640); err != nil {
		t.Fatal(err)
	}
	var profile int64
	if err := e.st.WriterDB().QueryRowContext(e.ctx, `SELECT id FROM quality_profiles LIMIT 1`).Scan(&profile); err != nil {
		t.Fatal(err)
	}
	svc, err := library.NewService(library.ServiceConfig{Store: e.st, Provider: fixedMovieProvider{movie: domain.Movie{TMDBID: 329865, Title: "Arrival", Year: 2016}}})
	if err != nil {
		t.Fatal(err)
	}

	_, err = svc.AddMovie(e.ctx, library.AddMovieRequest{TMDBID: 329865, QualityProfileID: profile, RootFolderPath: e.rootA, Path: e.src})
	if err == nil || !strings.Contains(err.Error(), e.src) || !strings.Contains(err.Error(), "not empty") || !strings.Contains(err.Error(), "kept files") || strings.Contains(err.Error(), "unfinished") {
		t.Fatalf("AddMovie = %v; want the folder the earlier delete kept reported", err)
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) != 0 {
		t.Fatalf("open ops after the add = %d, %v; want the refusal closed", len(open), err)
	}
	assertContent(t, arrived, "arrived since")
}

// An add that settles two media under its folder reports the refusal the
// first closed even when the second fails and stays open: the first is
// final, so no later attempt would report it.
func TestAddMovieReportsAClosedRefusalWhenALaterSettleFails(t *testing.T) {
	var fail, failOther atomic.Bool
	e := newMoveEnv(t, func(string) fsjournal.FS {
		return hookfs.New(func(op, from, _ string) error {
			if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) {
				if fail.Load() || failOther.Load() && strings.Contains(from, "other-sub") {
					return errors.New("injected I/O error")
				}
			}
			return nil
		})
	})
	fail.Store(true)
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, library.ErrDeleteUnfinished) {
		t.Fatalf("DeleteMovie = %v, want ErrDeleteUnfinished", err)
	}
	fail.Store(false)
	// Another movie's committed removal of a file in the folder, cut short
	// before it ran: its file keeps the folder, whose removal the first
	// settle refuses, and its own replay fails and stays open.
	other := filepath.Join(e.src, "other-sub", "other.mkv")
	if err := os.MkdirAll(filepath.Dir(other), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("other"), 0o640); err != nil {
		t.Fatal(err)
	}
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(e.movieID+100))
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.rootA, e.rootB)).Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(other)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	failOther.Store(true)

	var profile int64
	if err := e.st.WriterDB().QueryRowContext(e.ctx, `SELECT id FROM quality_profiles LIMIT 1`).Scan(&profile); err != nil {
		t.Fatal(err)
	}
	svc, err := library.NewService(library.ServiceConfig{Store: e.st, FS: hookfs.New(func(op, from, _ string) error {
		if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) && strings.Contains(from, "other-sub") {
			return errors.New("injected I/O error")
		}
		return nil
	}), Provider: fixedMovieProvider{movie: domain.Movie{TMDBID: 329865, Title: "Arrival", Year: 2016}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.AddMovie(e.ctx, library.AddMovieRequest{TMDBID: 329865, QualityProfileID: profile, RootFolderPath: e.rootA, Path: e.src})
	if err == nil || !strings.Contains(err.Error(), "kept files") || !strings.Contains(err.Error(), "unfinished file operations") {
		t.Fatalf("AddMovie = %v; want both the closed refusal and the open failure reported", err)
	}
	assertContent(t, other, "other")
}

// A settle finishes every group of the media whose delete holds the new
// folder; a refusal it closes elsewhere is not the new folder's, and does
// not fail the add.
func TestAddMovieIsNotRefusedForFilesAnEarlierChangeKeptElsewhere(t *testing.T) {
	var fail atomic.Bool
	e := newMoveEnv(t, func(string) fsjournal.FS {
		return hookfs.New(func(op, from, _ string) error {
			if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) && fail.Load() {
				return errors.New("injected I/O error")
			}
			return nil
		})
	})
	fail.Store(true)
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, library.ErrDeleteUnfinished) {
		t.Fatalf("DeleteMovie = %v, want ErrDeleteUnfinished", err)
	}
	fail.Store(false)
	// Another committed group of the same movie removes a file elsewhere
	// that it has no identity for, which the settle refuses and keeps.
	elsewhere := filepath.Join(e.rootB, "Other", "kept.mkv")
	if err := os.MkdirAll(filepath.Dir(elsewhere), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(elsewhere, []byte("kept"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at)
		VALUES ('elsewhere', 1, 'movie', ?, 'remove', ?, '', 'applied', ?)`, e.movieID, elsewhere, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	var profile int64
	if err := e.st.WriterDB().QueryRowContext(e.ctx, `SELECT id FROM quality_profiles LIMIT 1`).Scan(&profile); err != nil {
		t.Fatal(err)
	}
	svc, err := library.NewService(library.ServiceConfig{Store: e.st, Provider: fixedMovieProvider{movie: domain.Movie{TMDBID: 329865, Title: "Arrival", Year: 2016}}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.AddMovie(e.ctx, library.AddMovieRequest{TMDBID: 329865, QualityProfileID: profile, RootFolderPath: e.rootA, Path: e.src}); err != nil {
		t.Fatalf("AddMovie = %v; want a refusal elsewhere not charged to the new folder", err)
	}
	assertGone(t, filepath.Join(e.src, "Arrival (2016).mkv"))
	assertContent(t, elsewhere, "kept")
}

// A kept subtitle action whose promotion already installed the subtitle
// has no stage path left but is still proven against the video it names.
func TestDeleteEpisodeFileRefusesAVideoAnInstalledKeptSubtitleIsBoundTo(t *testing.T) {
	e := newTVEnv(t)
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{
		Key:       fmt.Sprintf("importer:pending_cleanup:series:%d", e.series.ID),
		ValueJson: fmt.Sprintf(`[{"id":"promotion","kind":"replaced","isSidecar":true,"boundVideo":{"seriesId":%d,"fileId":%d}}]`, e.series.ID, e.fileID),
	}); err != nil {
		t.Fatal(err)
	}
	for _, fromDisk := range []bool{false, true} {
		if err := e.svc.DeleteEpisodeFile(e.ctx, e.fileID, fromDisk); !errors.Is(err, library.ErrEpisodeFileBusy) {
			t.Fatalf("delete (from disk %v) = %v, want the file kept for its subtitle cleanup", fromDisk, err)
		}
	}
	assertContent(t, e.episode, "episode")
}

// A delete at the new movie's folder that commits after the add finished
// the earlier ones, but before the movie is inserted, refuses the add: the
// insert's own transaction checks for open ops again.
func TestAddMovieRefusesADeleteOfItsFolderThatCommitsBeforeTheInsert(t *testing.T) {
	e := newMoveEnv(t, nil)
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(e.src, "Arrival (2016).mkv")
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `CREATE TRIGGER late_delete AFTER INSERT ON movies BEGIN
		INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, status, created_at)
		VALUES ('late', 1, 'movie', 999, 'remove', '`+video+`', 'applied', '2026-01-01T00:00:00Z'); END`); err != nil {
		t.Fatal(err)
	}
	var profile int64
	if err := e.st.WriterDB().QueryRowContext(e.ctx, `SELECT id FROM quality_profiles LIMIT 1`).Scan(&profile); err != nil {
		t.Fatal(err)
	}
	svc, err := library.NewService(library.ServiceConfig{Store: e.st, Provider: fixedMovieProvider{movie: domain.Movie{TMDBID: 329865, Title: "Arrival", Year: 2016}}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.AddMovie(e.ctx, library.AddMovieRequest{TMDBID: 329865, QualityProfileID: profile, RootFolderPath: e.rootA, Path: e.src}); err == nil || !strings.Contains(err.Error(), "unfinished file operations") {
		t.Fatalf("AddMovie = %v, want it refused for the open delete", err)
	}
	var n int
	if err := e.st.WriterDB().QueryRowContext(e.ctx, `SELECT COUNT(*) FROM movies`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("movies = %d, %v; want the add rolled back", n, err)
	}
	assertContent(t, video, "video")
}

// A series delete stopped by an earlier refused operation says so: the
// error names that operation's refusal of the folder that is not empty.
func TestDeleteSeriesNamesTheEarlierOperationsRefusal(t *testing.T) {
	e := newTVEnv(t)
	ctx := context.Background()
	busy := filepath.Join(e.series.Path, "Season 2")
	if err := os.MkdirAll(busy, 0o750); err != nil {
		t.Fatal(err)
	}
	lock, err := fsjournal.LockMedia(ctx, e.st, fsjournal.Series(e.series.ID))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.RemoveDir(busy)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	e.write("Season 2/Severance.S02E01.mkv", "late")

	err = e.svc.Delete(e.ctx, e.series.ID, true)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("directory %q is not empty", busy)) {
		t.Fatalf("Delete = %v, want the earlier operation's refusal of %q", err, busy)
	}
}

// The video an installed kept subtitle is bound to keeps its catalog row
// through each refused delete, not only its bytes.
func TestDeleteEpisodeFileKeepsTheRowAnInstalledKeptSubtitleIsBoundTo(t *testing.T) {
	e := newTVEnv(t)
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{
		Key:       fmt.Sprintf("importer:pending_cleanup:series:%d", e.series.ID),
		ValueJson: fmt.Sprintf(`[{"id":"promotion","kind":"replaced","isSidecar":true,"boundVideo":{"seriesId":%d,"fileId":%d}}]`, e.series.ID, e.fileID),
	}); err != nil {
		t.Fatal(err)
	}
	for _, fromDisk := range []bool{false, true} {
		if err := e.svc.DeleteEpisodeFile(e.ctx, e.fileID, fromDisk); !errors.Is(err, library.ErrEpisodeFileBusy) {
			t.Fatalf("delete (from disk %v) = %v, want the file kept for its subtitle cleanup", fromDisk, err)
		}
		row, err := e.st.ReadQueries().GetEpisodeFile(e.ctx, e.fileID)
		if err != nil || row.Path != e.episode {
			t.Fatalf("episode file row after the refused delete (from disk %v) = %+v, %v; want it naming %q", fromDisk, row, err, e.episode)
		}
	}
}
