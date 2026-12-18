package library_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func refuseDeletes(t *testing.T, st *store.Store, table string) {
	t.Helper()
	if _, err := st.WriterDB().ExecContext(context.Background(), `CREATE TRIGGER refuse_delete BEFORE DELETE ON `+table+`
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteMovieMovesItsFolderIntoTheRecycleBin(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	e.write("extras/notes.txt", "notes", 0o640)

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); !errors.Is(err, library.ErrMovieNotFound) {
		t.Fatalf("movie after delete: %v", err)
	}
	assertGone(t, e.src)
	assertContent(t, filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv"), "video")
	assertContent(t, filepath.Join(bin, "Arrival (2016)", "extras", "notes.txt"), "notes")
}

func TestDeleteMovieWithoutARecycleBinDeletesItsFolder(t *testing.T) {
	e := newMoveEnv(t, nil)
	e.write("extras/notes.txt", "notes", 0o640)

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	assertGone(t, e.src)
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); !errors.Is(err, library.ErrMovieNotFound) {
		t.Fatalf("movie after delete: %v", err)
	}
}

func TestDeleteMovieKeepsItsFolderWhenTheCatalogCannotDeleteIt(t *testing.T) {
	e := newMoveEnv(t, nil)
	refuseDeletes(t, e.st, "movies")
	video := e.cataloguedFile()

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil {
		t.Fatal("DeleteMovie succeeded although the catalog refused to delete the movie")
	}
	assertContent(t, video, "video")
}

// tvEnv is a series with one episode file in a root folder, and a recycle
// bin beside that root.
type tvEnv struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	svc     *library.SeriesService
	root    string
	bin     string
	series  sqlc.Series
	episode string
	fileID  int64
}

func newTVEnv(t *testing.T) *tvEnv {
	t.Helper()
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &tvEnv{t: t, ctx: ctx, root: filepath.Join(dir, "tv"), bin: filepath.Join(dir, "recycle")}
	if e.st, err = store.Open(ctx, filepath.Join(dir, "telecine.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.st.Close() })
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	q := e.st.WriteQueries()
	if _, err := q.CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: e.root, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	e.series, err = q.CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID: 371980, Title: "Severance", CleanTitle: "severance", SortTitle: "severance", TitleSlug: "severance",
		Status: "continuing", SeriesType: "standard", Path: filepath.Join(e.root, "Severance"), RootFolderPath: e.root,
		QualityProfileID: qp.ID, Monitored: 1, GenresJson: "[]", ImagesJson: "[]", RatingsJson: "{}", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.episode = e.write("Season 1/Severance.S01E01.mkv", "episode")
	ef, err := q.CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: e.series.ID, SeasonNumber: 1, RelativePath: "Season 1/Severance.S01E01.mkv", Path: e.episode,
		Size: 7, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.fileID = ef.ID
	e.svc = library.NewSeriesService(e.st, nil)
	return e
}

func (e *tvEnv) write(rel, content string) string {
	e.t.Helper()
	p := filepath.Join(e.series.Path, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o640); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *tvEnv) storeRecycleBin(key string) {
	e.t.Helper()
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{
		Key: key, ValueJson: fmt.Sprintf(`{"recycleBinPath":%q}`, e.bin), UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		e.t.Fatal(err)
	}
}

func TestDeleteSeriesMovesItsFolderIntoTheRecycleBin(t *testing.T) {
	e := newTVEnv(t)
	e.storeRecycleBin("tv_mediamanagement")
	e.write("extras/notes.txt", "notes")

	if err := e.svc.Delete(e.ctx, e.series.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Get(e.ctx, e.series.ID); !errors.Is(err, library.ErrSeriesNotFound) {
		t.Fatalf("series after delete: %v", err)
	}
	assertGone(t, e.series.Path)
	assertContent(t, filepath.Join(e.bin, "Severance", "Season 1", "Severance.S01E01.mkv"), "episode")
	assertContent(t, filepath.Join(e.bin, "Severance", "extras", "notes.txt"), "notes")
}

func TestDeleteSeriesUsesTheMovieRecycleBinWhenTVSettingsNameNone(t *testing.T) {
	e := newTVEnv(t)
	e.storeRecycleBin("mediamanagement")

	if err := e.svc.Delete(e.ctx, e.series.ID, true); err != nil {
		t.Fatal(err)
	}
	assertGone(t, e.series.Path)
	assertContent(t, filepath.Join(e.bin, "Severance", "Season 1", "Severance.S01E01.mkv"), "episode")
}

func TestDeleteSeriesKeepsItsFolderWhenTheCatalogCannotDeleteIt(t *testing.T) {
	e := newTVEnv(t)
	refuseDeletes(t, e.st, "series")

	if err := e.svc.Delete(e.ctx, e.series.ID, true); err == nil {
		t.Fatal("Delete succeeded although the catalog refused to delete the series")
	}
	assertContent(t, e.episode, "episode")
}

func TestDeleteEpisodeFileMovesTheFileIntoTheRecycleBin(t *testing.T) {
	e := newTVEnv(t)
	e.storeRecycleBin("tv_mediamanagement")

	if err := e.svc.DeleteEpisodeFile(e.ctx, e.fileID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ReadQueries().GetEpisodeFile(e.ctx, e.fileID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("episode file row after delete: %v", err)
	}
	assertGone(t, e.episode)
	assertContent(t, filepath.Join(e.bin, "Severance", "Season 1", "Severance.S01E01.mkv"), "episode")
}

func TestDeleteEpisodeFileKeepsTheFileWhenTheCatalogCannotForgetIt(t *testing.T) {
	e := newTVEnv(t)
	ep, err := e.st.WriteQueries().CreateEpisode(e.ctx, sqlc.CreateEpisodeParams{
		SeriesID: e.series.ID, TvdbID: 1, SeasonNumber: 1, EpisodeNumber: 1, Title: "Good News About Hell",
		AirDate: "2022-02-18", Monitored: 1, EpisodeFileID: sql.NullInt64{Int64: e.fileID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	refuseDeletes(t, e.st, "episode_files")

	if err := e.svc.DeleteEpisodeFile(e.ctx, e.fileID, true); err == nil {
		t.Fatal("DeleteEpisodeFile succeeded although the catalog refused to forget the file")
	}
	assertContent(t, e.episode, "episode")
	if got, err := e.st.ReadQueries().GetEpisode(e.ctx, ep.ID); err != nil || got.EpisodeFileID.Int64 != e.fileID {
		t.Fatalf("episode after a refused delete = %+v, %v; want it still linked to file %d", got.EpisodeFileID, err, e.fileID)
	}
}

// The refusal comes from the catalog's own transaction, so the episode
// link it rolls back is the one the delete changed.
func TestDeleteEpisodeFileFailsAtTheCatalogAndKeepsTheEpisodeLink(t *testing.T) {
	e := newTVEnv(t)
	ep, err := e.st.WriteQueries().CreateEpisode(e.ctx, sqlc.CreateEpisodeParams{
		SeriesID: e.series.ID, TvdbID: 1, SeasonNumber: 1, EpisodeNumber: 1, Title: "Good News About Hell",
		AirDate: "2022-02-18", Monitored: 1, EpisodeFileID: sql.NullInt64{Int64: e.fileID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	refuseDeletes(t, e.st, "episode_files")

	if err := e.svc.DeleteEpisodeFile(e.ctx, e.fileID, true); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("DeleteEpisodeFile = %v; want the catalog's refusal", err)
	}
	assertContent(t, e.episode, "episode")
	if got, err := e.st.ReadQueries().GetEpisode(e.ctx, ep.ID); err != nil || got.EpisodeFileID.Int64 != e.fileID {
		t.Fatalf("episode after a refused delete = %+v, %v; want it still linked to file %d", got.EpisodeFileID, err, e.fileID)
	}
}

func TestDeleteMovieRefusesAFolderHoldingASymlinkAndKeepsTheMovie(t *testing.T) {
	e := newMoveEnv(t, nil)
	outside := filepath.Join(filepath.Dir(e.rootA), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(e.src, "link.txt")); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil {
		t.Fatal("DeleteMovie deleted a folder holding a symlink")
	}
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); err != nil {
		t.Fatalf("movie after a refused delete: %v", err)
	}
	assertContent(t, e.cataloguedFile(), "video")
	assertContent(t, outside, "outside")
	if got, err := os.Readlink(filepath.Join(e.src, "link.txt")); err != nil || got != outside {
		t.Fatalf("link after a refused delete = %q, %v; want %q", got, err, outside)
	}
}

func TestDeleteMovieKeepsTheMovieWhenItCannotRemoveItsFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from any directory")
	}
	e := newMoveEnv(t, nil)
	notes := e.write("extras/notes.txt", "notes", 0o640)
	extras := filepath.Dir(notes)
	if err := os.Chmod(extras, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(extras, 0o750) })

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil {
		t.Fatal("DeleteMovie deleted a movie whose folder it cannot remove")
	}
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); err != nil {
		t.Fatalf("movie after a refused delete: %v", err)
	}
	assertContent(t, e.cataloguedFile(), "video")
	assertContent(t, notes, "notes")
}

func TestDeleteEpisodeFileRefusesADirectoryInTheFilesPlace(t *testing.T) {
	e := newTVEnv(t)
	if err := os.Remove(e.episode); err != nil {
		t.Fatal(err)
	}
	other := e.write("Season 1/Severance.S01E01.mkv/other.mkv", "other")

	if err := e.svc.DeleteEpisodeFile(e.ctx, e.fileID, true); err == nil {
		t.Fatal("DeleteEpisodeFile deleted a directory standing in for the episode file")
	}
	if _, err := e.st.ReadQueries().GetEpisodeFile(e.ctx, e.fileID); err != nil {
		t.Fatalf("episode file row after a refused delete: %v", err)
	}
	assertContent(t, other, "other")
}
