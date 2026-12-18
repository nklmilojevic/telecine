package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/importer"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type renameFixture struct {
	svc     *scheduler.Service
	st      *store.Store
	movieID int64
	fileID  int64
	dir     string
}

// newMovieRenameFixture catalogues the movie Arrival (2016) with one file
// named name, and names movie files "{Movie Title} ({Release Year})".
func newMovieRenameFixture(t *testing.T, name string) renameFixture {
	t.Helper()
	return newMovieRenameFixtureWithFormat(t, name, "{Movie Title} ({Release Year})")
}

// newMovieRenameFixtureWithFormat is newMovieRenameFixture with format as
// the movie file name format.
func newMovieRenameFixtureWithFormat(t *testing.T, name, format string) renameFixture {
	t.Helper()
	ctx := context.Background()
	tmp := resolvedTempDir(t)
	root := filepath.Join(tmp, "movies")
	st := openTestStore(t, tmp)
	_, movie := seedTestProfileAndMovie(t, st, root, "Arrival", 2016, 329865, "tt2543164")
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(movie.Path, name)
	seedFakeVideoFile(t, path, "movie-bytes", now)
	row, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movie.ID,
		RelativePath:  name,
		Path:          path,
		Size:          11,
		DateAdded:     now.Format(time.RFC3339),
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	naming, _ := json.Marshal(organizer.NamingConfig{
		RenameMovies:        true,
		StandardMovieFormat: format,
		MovieFolderFormat:   "{Movie Title} ({Release Year})",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "naming", ValueJson: string(naming)}); err != nil {
		t.Fatal(err)
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{Store: st, RootFolders: []string{root}, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return renameFixture{svc: svc, st: st, movieID: movie.ID, fileID: row.ID, dir: movie.Path}
}

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func (f renameFixture) cataloguedPath(t *testing.T) string {
	t.Helper()
	row, err := f.st.ReadQueries().GetMovieFileByMovieID(context.Background(), f.movieID)
	if err != nil {
		t.Fatal(err)
	}
	return row.Path
}

func TestRenameFilesRenamesTheSubtitlesAVideoOwns(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.srt"), "english")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.de.forced.srt"), "german forced")

	n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil)
	if err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v; want 1 file renamed", n, err)
	}
	want := []string{"Arrival (2016).de.forced.srt", "Arrival (2016).en.srt", "Arrival (2016).mkv"}
	if got := dirNames(t, f.dir); !slices.Equal(got, want) {
		t.Fatalf("movie dir = %v, want %v", got, want)
	}
	if got := readFile(t, filepath.Join(f.dir, "Arrival (2016).en.srt")); got != "english" {
		t.Fatalf("renamed subtitle holds %q", got)
	}
	if got := f.cataloguedPath(t); got != filepath.Join(f.dir, "Arrival (2016).mkv") {
		t.Fatalf("catalogued path = %q", got)
	}
}

func TestRenameFilesChangesOnlyTheCaseOfAName(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival (2016).mkv")
	writeFile(t, filepath.Join(f.dir, "arrival (2016).en.srt"), "english")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v; want 1 file renamed", n, err)
	}
	want := []string{"Arrival (2016).en.srt", "Arrival (2016).mkv"}
	if got := dirNames(t, f.dir); !slices.Equal(got, want) {
		t.Fatalf("movie dir = %v, want %v", got, want)
	}
	if got := readFile(t, filepath.Join(f.dir, "Arrival (2016).mkv")); got != "movie-bytes" {
		t.Fatalf("renamed video holds %q", got)
	}
	if got := f.cataloguedPath(t); got != filepath.Join(f.dir, "Arrival (2016).mkv") {
		t.Fatalf("catalogued path = %q", got)
	}
}

func TestRenameFilesKeepsAFileAlreadyAtTheNewName(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	taken := filepath.Join(f.dir, "Arrival (2016).mkv")
	writeFile(t, taken, "someone else's file")

	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles replaced a file at the new name without an error")
	}
	if got := readFile(t, taken); got != "someone else's file" {
		t.Fatalf("file at the new name holds %q", got)
	}
	old := filepath.Join(f.dir, "arrival.2016.web.mkv")
	if got := readFile(t, old); got != "movie-bytes" {
		t.Fatalf("video holds %q", got)
	}
	if got := f.cataloguedPath(t); got != old {
		t.Fatalf("catalogued path = %q, want the unchanged %q", got, old)
	}
}

func TestRenameFilesWaitsForTheMovieLock(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	lock, err := fsjournal.LockMedia(ctx, f.st, fsjournal.Movie(f.movieID))
	if err != nil {
		t.Fatal(err)
	}
	var unlock sync.Once
	t.Cleanup(func() { unlock.Do(lock.Unlock) })
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.RenameFiles(ctx, f.movieID, nil)
		done <- err
	}()
	waitCtx, stopWaiting := context.WithTimeout(ctx, 30*time.Second)
	defer stopWaiting()
	contended := make(chan error, 1)
	go func() { contended <- fsjournal.WaitForContention(waitCtx, f.st, fsjournal.Movie(f.movieID)) }()
	select {
	case err := <-contended:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("RenameFiles returned (%v) while another holder had the movie's lock", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "arrival.2016.web.mkv")); err != nil {
		t.Fatalf("the video was renamed while another holder had the movie's lock: %v", err)
	}
	unlock.Do(lock.Unlock)
	if err := <-done; err != nil {
		t.Fatalf("RenameFiles after the lock was released: %v", err)
	}
	if got := f.cataloguedPath(t); got != filepath.Join(f.dir, "Arrival (2016).mkv") {
		t.Fatalf("catalogued path = %q", got)
	}
}

type seriesRenameFixture struct {
	svc      *scheduler.Service
	st       *store.Store
	seriesID int64
	fileID   int64
	dir      string
}

// newSeriesRenameFixture catalogues Severance S01E01 as
// "severance - s01e01.mkv" with an English subtitle, and names episodes
// "{Series Title} - S{season:00}E{episode:00}".
func newSeriesRenameFixture(t *testing.T) seriesRenameFixture {
	t.Helper()
	ctx := context.Background()
	tmp := resolvedTempDir(t)
	root := filepath.Join(tmp, "tv")
	st := openTestStore(t, tmp)
	_, series, eps := seedTestSeriesAndEpisodes(t, st, root, "Severance", 371980, 1, 1)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(series.Path, "Season 1")
	path := filepath.Join(dir, "severance - s01e01.mkv")
	seedFakeVideoFile(t, path, "episode-bytes", now)
	writeFile(t, filepath.Join(dir, "severance - s01e01.en.srt"), "english")
	ef, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      series.ID,
		SeasonNumber:  1,
		RelativePath:  "Season 1/severance - s01e01.mkv",
		Path:          path,
		Size:          13,
		DateAdded:     now.Format(time.RFC3339),
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteQueries().SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true},
		ID:            eps[0].ID,
	}); err != nil {
		t.Fatal(err)
	}
	naming, _ := json.Marshal(domain.TVNamingConfig{
		RenameEpisodes:        true,
		StandardEpisodeFormat: "{Series Title} - S{season:00}E{episode:00}",
		SeasonFolderFormat:    "Season {season}",
		SeriesFolderFormat:    "{Series Title}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "tv_naming", ValueJson: string(naming)}); err != nil {
		t.Fatal(err)
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{Store: st, RootFolders: []string{root}, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return seriesRenameFixture{svc: svc, st: st, seriesID: series.ID, fileID: ef.ID, dir: dir}
}

func TestRenameSeriesRenamesAnEpisodeAndItsSubtitleByCase(t *testing.T) {
	ctx := context.Background()
	f := newSeriesRenameFixture(t)
	if n, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err != nil || n != 1 {
		t.Fatalf("RenameSeries = %d, %v; want 1 file renamed", n, err)
	}
	want := []string{"Severance - S01E01.en.srt", "Severance - S01E01.mkv"}
	if got := dirNames(t, f.dir); !slices.Equal(got, want) {
		t.Fatalf("season dir = %v, want %v", got, want)
	}
	row, err := f.st.ReadQueries().GetEpisodeFile(ctx, f.fileID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Path != filepath.Join(f.dir, "Severance - S01E01.mkv") {
		t.Fatalf("catalogued path = %q", row.Path)
	}
}

// refuseFinishingFileOps makes every journal group fail to finish after
// its commit.
func refuseFinishingFileOps(t *testing.T, st *store.Store) {
	t.Helper()
	if _, err := st.WriterDB().ExecContext(context.Background(), `CREATE TRIGGER refuse_done BEFORE UPDATE OF status ON file_ops
		WHEN NEW.status = 'done' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
}

func TestBatchRenamesCountACommittedRenameWhoseJournalCannotFinish(t *testing.T) {
	ctx := context.Background()
	t.Run("movies", func(t *testing.T) {
		f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
		refuseFinishingFileOps(t, f.st)
		if n, err := f.svc.RenameMovies(ctx, []int64{f.movieID}); err == nil || n != 1 {
			t.Fatalf("RenameMovies = %d, %v; want the committed rename counted and the error reported", n, err)
		}
	})
	t.Run("series", func(t *testing.T) {
		f := newSeriesRenameFixture(t)
		refuseFinishingFileOps(t, f.st)
		if n, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err == nil || n != 1 {
			t.Fatalf("RenameSeries = %d, %v; want the committed rename counted and the error reported", n, err)
		}
	})
}

func TestRenameFilesKeepsTheOldNamesWhenOnlyASubtitleNameIsTaken(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	sub := filepath.Join(f.dir, "arrival.2016.web.en.srt")
	writeFile(t, sub, "english")
	taken := filepath.Join(f.dir, "Arrival (2016).en.srt")
	writeFile(t, taken, "someone else's subtitle")

	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles replaced a subtitle at the new name without an error")
	}
	if got := readFile(t, taken); got != "someone else's subtitle" {
		t.Fatalf("subtitle at the new name holds %q", got)
	}
	if got := readFile(t, sub); got != "english" {
		t.Fatalf("subtitle holds %q", got)
	}
	old := filepath.Join(f.dir, "arrival.2016.web.mkv")
	if got := f.cataloguedPath(t); got != old || readFile(t, old) != "movie-bytes" {
		t.Fatalf("catalogued path = %q, want the unchanged %q", got, old)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "Arrival (2016).mkv")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the video was renamed: %v", err)
	}
}

func TestRenameFilesCountsACommittedRenameWhoseJournalCannotFinish(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	refuseFinishingFileOps(t, f.st)
	n, err := f.svc.RenameFiles(ctx, f.movieID, nil)
	if err == nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v; want the committed rename counted and the error reported", n, err)
	}
	renamed := filepath.Join(f.dir, "Arrival (2016).mkv")
	if got := f.cataloguedPath(t); got != renamed {
		t.Fatalf("catalogued path = %q", got)
	}
	if _, err := f.st.WriterDB().ExecContext(ctx, `DROP TRIGGER refuse_done`); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.RenameFiles(ctx, f.movieID, nil); err != nil || n != 0 {
		t.Fatalf("retry = %d, %v; want nothing left to rename", n, err)
	}
	var open int
	if err := f.st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM file_ops WHERE status IN ('intent','applied')`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open file ops after the retry = %d, %v", open, err)
	}
}

func TestRenameFilesKeepsAVobSubIndexWithItsSubtitle(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.sub"), "subtitle")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.idx"), "index")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	want := []string{"Arrival (2016).en.idx", "Arrival (2016).en.sub", "Arrival (2016).mkv"}
	if got := dirNames(t, f.dir); !slices.Equal(got, want) {
		t.Fatalf("movie dir = %v, want %v", got, want)
	}
}

func TestRenameFilesLeavesSubtitlesASameStemVideoShares(t *testing.T) {
	f := newMovieRenameFixture(t, "cut.mkv")
	writeFile(t, filepath.Join(f.dir, "cut.mp4"), "other cut")
	writeFile(t, filepath.Join(f.dir, "cut.en.srt"), "english")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	want := []string{"Arrival (2016).mkv", "cut.en.srt", "cut.mp4"}
	if got := dirNames(t, f.dir); !slices.Equal(got, want) {
		t.Fatalf("movie dir = %v, want %v", got, want)
	}
}

func TestRenameFilesMatchesSubtitleStemsAsTheScannerDoes(t *testing.T) {
	f := newMovieRenameFixture(t, "İstanbul.mkv")
	writeFile(t, filepath.Join(f.dir, "istanbul.tr.hi.srt"), "turkish")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	want := []string{"Arrival (2016).mkv", "Arrival (2016).tr.hi.srt"}
	if got := dirNames(t, f.dir); !slices.Equal(got, want) {
		t.Fatalf("movie dir = %v, want %v", got, want)
	}
}

func TestRenameFilesLeavesRoomForTheLongestSubtitleSuffix(t *testing.T) {
	f := newMovieRenameFixtureWithFormat(t, "arrival.mkv", "{Movie Title} "+strings.Repeat("x", 300))
	writeFile(t, filepath.Join(f.dir, "arrival.en.forced.srt"), "forced")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	names := dirNames(t, f.dir)
	if len(names) != 2 {
		t.Fatalf("movie dir = %v", names)
	}
	sub, video := names[0], names[1]
	if strings.HasSuffix(sub, ".mkv") {
		sub, video = video, sub
	}
	if len(sub) > 255 || !strings.HasSuffix(sub, ".en.forced.srt") || !strings.HasSuffix(video, ".mkv") ||
		strings.TrimSuffix(sub, ".en.forced.srt") != strings.TrimSuffix(video, ".mkv") {
		t.Fatalf("subtitle %q (%d bytes) does not follow video %q", sub, len(sub), video)
	}
}

func TestRenameFilesRefusesASubtitleNameALongerStemVideoWouldClaim(t *testing.T) {
	f := newMovieRenameFixture(t, "old.mkv")
	writeFile(t, filepath.Join(f.dir, "old.en.srt"), "english")
	writeFile(t, filepath.Join(f.dir, "Arrival (2016).en.mkv"), "another video")

	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles gave the subtitle a name another video owns")
	}
	want := []string{"Arrival (2016).en.mkv", "old.en.srt", "old.mkv"}
	if got := dirNames(t, f.dir); !slices.Equal(got, want) {
		t.Fatalf("movie dir = %v, want %v", got, want)
	}
}

func TestRenameFilesWaitingOnAMoveRenamesInTheMovedFolder(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	lock, err := fsjournal.LockMedia(ctx, f.st, fsjournal.Movie(f.movieID))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.RenameFiles(ctx, f.movieID, nil)
		done <- err
	}()
	if err := fsjournal.WaitForContention(ctx, f.st, fsjournal.Movie(f.movieID)); err != nil {
		t.Fatal(err)
	}
	moved := f.dir + " moved"
	if err := os.Rename(f.dir, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE movies SET path = ? WHERE id = ?`, moved, f.movieID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE movie_files SET path = ? WHERE id = ?`, filepath.Join(moved, "arrival.2016.web.mkv"), f.fileID); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := f.cataloguedPath(t); got != filepath.Join(moved, "Arrival (2016).mkv") {
		t.Fatalf("catalogued path = %q", got)
	}
	if _, err := os.Stat(f.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the rename recreated the old folder: %v", err)
	}
}

func TestRenameFilesRefusesANameWhoseSubtitlesLeaveNoRoomForItsStem(t *testing.T) {
	f := newMovieRenameFixtureWithFormat(t, "a.mkv", "É{Movie Title}")
	sub := "a." + strings.Repeat("x", 249) + ".srt"
	writeFile(t, filepath.Join(f.dir, sub), "subtitle")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil || n != 0 {
		t.Fatalf("RenameFiles = %d, %v; want the rename refused", n, err)
	}
	if got, want := dirNames(t, f.dir), []string{"a.mkv", sub}; !slices.Equal(got, want) {
		t.Fatalf("movie dir = %v, want %v", got, want)
	}
}

func TestRenameFilesMovesAVobSubIndexWithOnlyOneSubtitle(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.sub"), "lower")
	if _, err := os.Lstat(filepath.Join(f.dir, "arrival.2016.web.EN.sub")); err == nil {
		t.Skip("needs a case-sensitive filesystem")
	}
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.EN.sub"), "upper")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.idx"), "index")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	if got := readFile(t, filepath.Join(f.dir, "Arrival (2016).en.idx")); got != "index" {
		t.Fatalf("index = %q", got)
	}
	if got := readFile(t, filepath.Join(f.dir, "Arrival (2016).en.sub")); got != "lower" {
		t.Fatalf("subtitle beside the index = %q", got)
	}
	if got := readFile(t, filepath.Join(f.dir, "Arrival (2016).EN.sub")); got != "upper" {
		t.Fatalf("the other-case subtitle = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "arrival.2016.web.EN.sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the other-case subtitle stayed under the old name: %v", err)
	}
}

func TestRenameFilesMovesEveryVobSubIndexOfItsSubtitle(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.idx"), "lower")
	if _, err := os.Lstat(filepath.Join(f.dir, "arrival.2016.web.en.IDX")); err == nil {
		t.Skip("needs a case-sensitive filesystem")
	}
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.IDX"), "upper")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.sub"), "subtitle")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	for name, want := range map[string]string{
		"Arrival (2016).en.sub": "subtitle",
		"Arrival (2016).en.idx": "lower",
		"Arrival (2016).en.IDX": "upper",
	} {
		if got := readFile(t, filepath.Join(f.dir, name)); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestRenameFilesRefusesAVobSubWhoseIndexesWouldShareANewName(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.EN.idx"), "upper")
	if _, err := os.Lstat(filepath.Join(f.dir, "arrival.2016.web.En.idx")); err == nil {
		t.Skip("needs a case-sensitive filesystem")
	}
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.En.idx"), "title")
	writeFile(t, filepath.Join(f.dir, "arrival.2016.web.en.sub"), "subtitle")

	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles split a VobSub from one of its indexes without an error")
	}
	for _, name := range []string{"arrival.2016.web.mkv", "arrival.2016.web.en.sub", "arrival.2016.web.EN.idx", "arrival.2016.web.En.idx"} {
		if _, err := os.Lstat(filepath.Join(f.dir, name)); err != nil {
			t.Fatalf("%s moved: %v", name, err)
		}
	}
}

func TestRenameFilesLeavesACorrectlyNamedVideoWhoseVobSubIndexesWouldShareANewName(t *testing.T) {
	f := newMovieRenameFixture(t, "Arrival (2016).mkv")
	writeFile(t, filepath.Join(f.dir, "Arrival (2016).EN.idx"), "upper")
	if _, err := os.Lstat(filepath.Join(f.dir, "Arrival (2016).En.idx")); err == nil {
		t.Skip("needs a case-sensitive filesystem")
	}
	writeFile(t, filepath.Join(f.dir, "Arrival (2016).En.idx"), "title")
	writeFile(t, filepath.Join(f.dir, "Arrival (2016).en.sub"), "subtitle")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 0 {
		t.Fatalf("RenameFiles = %d, %v; want nothing renamed and no error", n, err)
	}
}

func TestRenameSeriesLeavesACorrectlyNamedEpisodeWhoseVobSubIndexesWouldShareANewName(t *testing.T) {
	ctx := context.Background()
	f := newSeriesRenameFixture(t)
	if _, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.dir, "Severance - S01E01.EN.idx"), "upper")
	if _, err := os.Lstat(filepath.Join(f.dir, "Severance - S01E01.En.idx")); err == nil {
		t.Skip("needs a case-sensitive filesystem")
	}
	writeFile(t, filepath.Join(f.dir, "Severance - S01E01.En.idx"), "title")
	writeFile(t, filepath.Join(f.dir, "Severance - S01E01.en.sub"), "subtitle")

	if n, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err != nil || n != 0 {
		t.Fatalf("RenameSeries = %d, %v; want nothing renamed and no error", n, err)
	}
}

// strandRenameUnderAReplacement leaves an uncommitted journal rename of old
// to aside, then puts a different file at old, so undoing it is refused.
func strandRenameUnderAReplacement(t *testing.T, st *store.Store, media fsjournal.Media, root, old, aside string) {
	t.Helper()
	ctx := context.Background()
	lock, err := fsjournal.LockMedia(ctx, st, media)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	g, err := fsjournal.New(st, fsjournal.OS{}, fsjournal.WithRoots(root)).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Rename(old, aside)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	writeFile(t, old, "replacement")
}

func TestRenamesStayStoppedWhileAnEarlierRenamesUndoIsRefused(t *testing.T) {
	ctx := context.Background()
	t.Run("movies", func(t *testing.T) {
		f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
		old, aside := filepath.Join(f.dir, "arrival.2016.web.mkv"), filepath.Join(f.dir, "aside.mkv")
		strandRenameUnderAReplacement(t, f.st, fsjournal.Movie(f.movieID), filepath.Dir(f.dir), old, aside)

		for range 2 {
			if _, err := f.svc.RenameFiles(ctx, f.movieID, nil); err == nil {
				t.Fatal("RenameFiles planned from a catalog naming a replacement of the file")
			}
		}
		if readFile(t, old) != "replacement" || readFile(t, aside) != "movie-bytes" {
			t.Fatalf("old name holds %q, aside holds %q", readFile(t, old), readFile(t, aside))
		}
		if _, err := os.Lstat(filepath.Join(f.dir, "Arrival (2016).mkv")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the replacement was renamed: %v", err)
		}

		// With the old name free, the undo finishes and the rename goes on.
		moved := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "replacement.mkv")
		if err := os.Rename(old, moved); err != nil {
			t.Fatal(err)
		}
		if n, err := f.svc.RenameFiles(ctx, f.movieID, nil); err != nil || n != 1 {
			t.Fatalf("RenameFiles once the old name is free = %d, %v", n, err)
		}
		renamed := filepath.Join(f.dir, "Arrival (2016).mkv")
		if readFile(t, renamed) != "movie-bytes" || f.cataloguedPath(t) != renamed || readFile(t, moved) != "replacement" {
			t.Fatalf("after recovery: renamed holds %q, catalogue = %q, replacement holds %q", readFile(t, renamed), f.cataloguedPath(t), readFile(t, moved))
		}
		requireNoOpenFileOps(t, f.st)
	})
	t.Run("series", func(t *testing.T) {
		f := newSeriesRenameFixture(t)
		old, aside := filepath.Join(f.dir, "severance - s01e01.mkv"), filepath.Join(f.dir, "aside.mkv")
		strandRenameUnderAReplacement(t, f.st, fsjournal.Series(f.seriesID), filepath.Dir(filepath.Dir(f.dir)), old, aside)

		for range 2 {
			if _, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err == nil {
				t.Fatal("RenameSeries planned from a catalog naming a replacement of the file")
			}
		}
		if readFile(t, old) != "replacement" || readFile(t, aside) != "episode-bytes" {
			t.Fatalf("old name holds %q, aside holds %q", readFile(t, old), readFile(t, aside))
		}
		if names := dirNames(t, f.dir); slices.Contains(names, "Severance - S01E01.mkv") {
			t.Fatalf("the replacement was renamed: %v", names)
		}

		// With the old name free, the undo finishes and the rename goes on.
		moved := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(f.dir))), "replacement.mkv")
		if err := os.Rename(old, moved); err != nil {
			t.Fatal(err)
		}
		if n, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err != nil || n != 1 {
			t.Fatalf("RenameSeries once the old name is free = %d, %v", n, err)
		}
		renamed := filepath.Join(f.dir, "Severance - S01E01.mkv")
		row, err := f.st.ReadQueries().GetEpisodeFile(ctx, f.fileID)
		if err != nil {
			t.Fatal(err)
		}
		if readFile(t, renamed) != "episode-bytes" || row.Path != renamed || readFile(t, moved) != "replacement" {
			t.Fatalf("after recovery: renamed holds %q, catalogue = %q, replacement holds %q", readFile(t, renamed), row.Path, readFile(t, moved))
		}
		requireNoOpenFileOps(t, f.st)
	})
}

func isSymlinkCapabilityError(err error) bool {
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, os.ErrPermission) {
		return true
	}
	return false
}

// Verify path containment BEFORE os.MkdirAll in RenameFiles and renameSeriesFiles.
func TestRenameFilesAndSeriesRejectsEscapeBeforeMkdirAll(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	tvRoot := filepath.Join(tmp, "tv")
	outsideDir := filepath.Join(tmp, "outside-escape")
	for _, d := range []string{movieRoot, tvRoot, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 3)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Movie: configure naming with a symlinked subdir escaping outside movieRoot.
	movieFile := filepath.Join(movieRow.Path, "Arrival.mkv")
	seedFakeVideoFile(t, movieFile, "movie-bytes", now)
	escapeLink := filepath.Join(movieRow.Path, "EscapeSub")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		if isSymlinkCapabilityError(err) {
			t.Skipf("symlinks unsupported or unprivileged on this environment: %v", err)
		}
		t.Fatalf("Symlink movie: %v", err)
	}
	mfRow, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  "Arrival.mkv",
		Path:          movieFile,
		Size:          11,
		DateAdded:     nowStr,
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}
	namingBytes, _ := json.Marshal(organizer.NamingConfig{
		RenameMovies:        true,
		StandardMovieFormat: "EscapeSub/should-not-create/{Movie Title}",
		MovieFolderFormat:   "{Movie Title} ({Release Year})",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "naming",
		ValueJson: string(namingBytes),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting naming: %v", err)
	}

	// Series: symlinked Season 01 pointing to outsideDir so rename tries to mkdir inside outsideDir.
	epFile := filepath.Join(seriesRow.Path, "Severance.S01E01.mkv")
	seedFakeVideoFile(t, epFile, "ep-bytes", now)
	tvEscapeLink := filepath.Join(seriesRow.Path, "EscapeTV")
	if err := os.Symlink(outsideDir, tvEscapeLink); err != nil {
		t.Fatalf("Symlink tv: %v", err)
	}
	efRow, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID:      seriesRow.ID,
		SeasonNumber:  1,
		RelativePath:  "Severance.S01E01.mkv",
		Path:          epFile,
		Size:          8,
		DateAdded:     nowStr,
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p"}}`,
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateEpisodeFile: %v", err)
	}
	if err := st.WriteQueries().SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
		EpisodeFileID: sql.NullInt64{Int64: efRow.ID, Valid: true},
		ID:            epRows[0].ID,
	}); err != nil {
		t.Fatalf("SetEpisodeFileID: %v", err)
	}
	tvNamingBytes, _ := json.Marshal(domain.TVNamingConfig{
		RenameEpisodes:        true,
		StandardEpisodeFormat: "should-not-create-tv/{Series Title} - S{season:00}E{episode:00}",
		SeasonFolderFormat:    "EscapeTV",
		SeriesFolderFormat:    "{Series Title}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(tvNamingBytes),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting tv_naming: %v", err)
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:       st,
		RootFolders: []string{movieRoot, tvRoot},
		Clock:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if _, err := svc.RenameFiles(ctx, movieRow.ID, []int64{mfRow.ID}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("RenameFiles expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "should-not-create")); !os.IsNotExist(err) {
		t.Fatalf("RenameFiles created escaped directory outside root before containment check!")
	}

	if _, err := svc.RenameSeries(ctx, []int64{seriesRow.ID}, []int64{efRow.ID}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("RenameSeries expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "should-not-create-tv")); !os.IsNotExist(err) {
		t.Fatalf("RenameSeries created escaped directory outside root before containment check!")
	}
}

// requireNoOpenFileOps fails if any journal file operation is unfinished.
func requireNoOpenFileOps(t *testing.T, st *store.Store) {
	t.Helper()
	var n int
	if err := st.ReaderDB().QueryRow(`SELECT COUNT(*) FROM file_ops WHERE status IN ('intent','applied')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d file operations still open", n)
	}
}

// A new season folder format moves an episode and its subtitle into a
// season folder that does not exist yet.
func TestRenameSeriesMovesAnEpisodeAndItsSubtitleIntoANewSeasonFolder(t *testing.T) {
	ctx := context.Background()
	f := newSeriesRenameFixture(t)
	naming, _ := json.Marshal(domain.TVNamingConfig{
		RenameEpisodes:        true,
		StandardEpisodeFormat: "{Series Title} - S{season:00}E{episode:00}",
		SeasonFolderFormat:    "Season {season:00}",
		SeriesFolderFormat:    "{Series Title}",
	})
	if _, err := f.st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "tv_naming", ValueJson: string(naming)}); err != nil {
		t.Fatal(err)
	}
	newDir := filepath.Join(filepath.Dir(f.dir), "Season 01")
	if _, err := os.Lstat(newDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the new season folder exists before the rename: %v", err)
	}
	if n, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err != nil || n != 1 {
		t.Fatalf("RenameSeries = %d, %v; want 1 file renamed", n, err)
	}
	want := []string{"Severance - S01E01.en.srt", "Severance - S01E01.mkv"}
	if got := dirNames(t, newDir); !slices.Equal(got, want) {
		t.Fatalf("new season dir = %v, want %v", got, want)
	}
	if got := readFile(t, filepath.Join(newDir, "Severance - S01E01.en.srt")); got != "english" {
		t.Fatalf("moved subtitle holds %q", got)
	}
	if names, err := os.ReadDir(f.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read old season dir: %v", err)
	} else if len(names) != 0 {
		t.Fatalf("old season dir still holds %v", names)
	}
	row, err := f.st.ReadQueries().GetEpisodeFile(ctx, f.fileID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Path != filepath.Join(newDir, "Severance - S01E01.mkv") || row.RelativePath != filepath.Join("Season 01", "Severance - S01E01.mkv") {
		t.Fatalf("catalogued path = %q (%q)", row.Path, row.RelativePath)
	}
	requireNoOpenFileOps(t, f.st)
}

// An episode rename needs only the TV custom formats: a movie format that
// cannot be read does not stop it.
func TestRenameSeriesIgnoresAnUnreadableMovieCustomFormat(t *testing.T) {
	ctx := context.Background()
	f := newSeriesRenameFixture(t)
	if _, err := f.st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name: "Broken", MediaType: string(domain.MediaTypeMovie), SpecificationsJson: "{",
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err != nil || n != 1 {
		t.Fatalf("RenameSeries = %d, %v; want 1 file renamed", n, err)
	}
}

// An episode whose name fits beside its video but not beside its longest
// subtitle is not silently skipped: the rename says why it cannot rename it.
func TestRenameSeriesReportsANameWithNoRoomForItsSubtitle(t *testing.T) {
	ctx := context.Background()
	f := newSeriesRenameFixture(t)
	naming, _ := json.Marshal(domain.TVNamingConfig{
		RenameEpisodes:        true,
		StandardEpisodeFormat: "S{season:00}E{episode:00}" + strings.Repeat("x", 244),
		SeasonFolderFormat:    "Season {season}",
		SeriesFolderFormat:    "{Series Title}",
	})
	if _, err := f.st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "tv_naming", ValueJson: string(naming)}); err != nil {
		t.Fatal(err)
	}
	n, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil)
	if err == nil || !strings.Contains(err.Error(), "beside its subtitles") || n != 0 {
		t.Fatalf("RenameSeries = %d, %v; want the subtitle budget reported", n, err)
	}
	want := []string{"severance - s01e01.en.srt", "severance - s01e01.mkv"}
	if got := dirNames(t, f.dir); !slices.Equal(got, want) {
		t.Fatalf("season dir = %v, want it unchanged %v", got, want)
	}
}

// A series rename that renames one episode and then cannot rename another
// for its subtitle still tells of the rename it committed: the series is
// updated for the clients that watch it.
func TestRenameSeriesTellsOfARenameCommittedBeforeAFailure(t *testing.T) {
	ctx := context.Background()
	f := newSeriesRenameFixture(t)
	// E01 has no subtitle and E02 a subtitle its long name leaves no room for.
	if err := os.Remove(filepath.Join(f.dir, "severance - s01e01.en.srt")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WriterDB().ExecContext(ctx, `INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, runtime, monitored)
		VALUES (?, 371980002, 1, 2, 'Half Loop', '2022-02-25', 55, 1)`, f.seriesID); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	e02 := filepath.Join(f.dir, "severance - s01e02.mkv")
	seedFakeVideoFile(t, e02, "episode-bytes", now)
	writeFile(t, filepath.Join(f.dir, "severance - s01e02.en.srt"), "english")
	ef, err := f.st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: f.seriesID, SeasonNumber: 1, RelativePath: "Season 1/severance - s01e02.mkv", Path: e02, Size: 13,
		DateAdded: now.Format(time.RFC3339), QualityJson: `{"quality":{"id":3,"name":"WEBDL-1080p"}}`, LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = ? WHERE series_id = ? AND episode_number = 2`, ef.ID, f.seriesID); err != nil {
		t.Fatal(err)
	}
	naming, _ := json.Marshal(domain.TVNamingConfig{
		RenameEpisodes:        true,
		StandardEpisodeFormat: "S{season:00}E{episode:00}" + strings.Repeat("x", 244),
		SeasonFolderFormat:    "Season {season}",
		SeriesFolderFormat:    "{Series Title}",
	})
	if _, err := f.st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "tv_naming", ValueJson: string(naming)}); err != nil {
		t.Fatal(err)
	}
	events, unsub := f.svc.EventBus().Subscribe(32)
	defer unsub()
	n, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil)
	if err == nil || !strings.Contains(err.Error(), "beside its subtitles") || n != 1 {
		t.Fatalf("RenameSeries = %d, %v; want E01 renamed and E02's subtitle budget reported", n, err)
	}
	for {
		select {
		case ev := <-events:
			if ev.Type == scheduler.EventSeriesUpdated {
				return
			}
		default:
			t.Fatal("no series update for the committed rename")
		}
	}
}

// A movie rename that fails on a later file still tells of the file it
// renamed before the failure: that rename is committed on disk and in the
// catalog.
func TestRenameFilesTellsOfARenameCommittedBeforeAFailure(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "a.mkv")
	// The second file is catalogued outside every root folder, which
	// fails its rename once the first is committed.
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	second := filepath.Join(resolvedTempDir(t), "elsewhere", "b.mkv")
	seedFakeVideoFile(t, second, "movie-bytes", now)
	if _, err := f.st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: f.movieID, RelativePath: "b.mkv", Path: second, Size: 11, DateAdded: now.Format(time.RFC3339),
		QualityJson: `{"quality":{"id":3,"name":"WEBDL-1080p"}}`, LanguagesJson: `[{"id":1,"name":"English"}]`,
	}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var hooks []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hooks = append(hooks, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer hook.Close()
	seedWebhookNotification(t, f.st, hook.URL)
	n, err := f.svc.RenameFiles(ctx, f.movieID, nil)
	if err == nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v; want a.mkv renamed and b.mkv's failure reported", n, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hooks) != 1 || !strings.Contains(hooks[0], "Rename") {
		t.Fatalf("notifications %q, want one rename", hooks)
	}
}
