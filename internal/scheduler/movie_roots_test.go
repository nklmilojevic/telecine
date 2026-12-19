package scheduler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A movie whose folder is in a root folder registered for series is not
// imported there: the download is blocked and kept, and nothing is
// catalogued. That holds too when no root is registered for movies and
// none is configured: series roots are never movie roots.
// A series root registered inside a movie root (/media for movies,
// /media/tv for series) is the series root's all the same.
func TestAMovieIsNotImportedIntoASeriesRootFolder(t *testing.T) {
	for _, seriesOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("seriesOnly=%v", seriesOnly), func(t *testing.T) { movieIntoSeriesRoot(t, seriesOnly, false) })
	}
	t.Run("nested", func(t *testing.T) { movieIntoSeriesRoot(t, false, true) })
}

func movieIntoSeriesRoot(t *testing.T, seriesOnly, nested bool) {
	ctx := context.Background()
	tmp := resolvedTempDir(t)
	st := openTestStore(t, tmp)
	movieRoot, tvRoot, dl := filepath.Join(tmp, "movies"), filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	if nested {
		tvRoot = filepath.Join(movieRoot, "tv")
	}
	_, movie := seedTestProfileAndMovie(t, st, movieRoot, "Dune", 2021, 438631, "tt1160419")
	for _, d := range []string{movieRoot, tvRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: tvRoot, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE movies SET path = ?, root_folder_path = ? WHERE id = ?`, filepath.Join(tvRoot, "Dune (2021)"), tvRoot, movie.ID); err != nil {
		t.Fatal(err)
	}
	if seriesOnly {
		if _, err := st.WriterDB().ExecContext(ctx, `DELETE FROM root_folders WHERE media_type <> 'series'`); err != nil {
			t.Fatal(err)
		}
	}
	title := "Dune.2021.1080p.WEB-DL.x264-GRP"
	video := filepath.Join(dl, title, title+".mkv")
	seedFakeVideoFile(t, video, "dune", now.Add(-time.Hour))
	row := seedMockDownloadClientRow(t, st, "qbit")
	added := now.Add(-time.Hour)
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true}}
	client.setItems(download.DownloadItem{
		DownloadID: "DUNE", Title: title, OutputPath: filepath.Join(dl, title), Category: "movies",
		Protocol: domain.ProtocolTorrent, Status: download.ItemStatusCompleted, TotalSize: 4, AddedAt: &added,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		AllowedDownloadDirs: []string{dl}, Prober: &stubSchedulerProber{}, ReadinessAge: 5 * time.Second,
		Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Imported != 0 || res.Blocked != 1 {
		t.Fatalf("poll = %+v, want the import blocked", res)
	}
	if files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movie.ID); err != nil || len(files) != 0 {
		t.Fatalf("movie files = %v, %v; want none", files, err)
	}
	if _, err := os.Stat(video); err != nil {
		t.Fatalf("download video: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tvRoot, "Dune (2021)")); !os.IsNotExist(err) {
		t.Fatalf("movie folder in the series root: %v", err)
	}
}

// A movie file in a root folder registered for series, in a database with
// no root registered for movies and none configured, is not renamed.
func TestAMovieInASeriesOnlyRootIsNotRenamed(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE root_folders SET media_type = 'series'`); err != nil {
		t.Fatal(err)
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{Store: f.st, Clock: func() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	if n, err := svc.RenameFiles(ctx, f.movieID, nil); err == nil || n != 0 {
		t.Fatalf("RenameFiles = %d, %v; want it refused", n, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "arrival.2016.web.mkv")); err != nil {
		t.Fatalf("the movie file was moved: %v", err)
	}
}

// A movie root registered inside a series root that is itself inside a
// movie root is the movie root's: the most specific root decides.
func TestAMovieIsImportedIntoAMovieRootInsideASeriesRoot(t *testing.T) {
	ctx := context.Background()
	tmp := resolvedTempDir(t)
	st := openTestStore(t, tmp)
	media := filepath.Join(tmp, "media")
	tvRoot, filmRoot, dl := filepath.Join(media, "tv"), filepath.Join(media, "tv", "films"), filepath.Join(tmp, "downloads")
	_, movie := seedTestProfileAndMovie(t, st, media, "Dune", 2021, 438631, "tt1160419")
	for _, d := range []string{tvRoot, filmRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for path, mediaType := range map[string]domain.MediaType{tvRoot: domain.MediaTypeSeries, filmRoot: domain.MediaTypeMovie} {
		if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path: path, Accessible: 1, MediaType: string(mediaType), CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
	}
	dest := filepath.Join(filmRoot, "Dune (2021)")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE movies SET path = ?, root_folder_path = ? WHERE id = ?`, dest, filmRoot, movie.ID); err != nil {
		t.Fatal(err)
	}
	title := "Dune.2021.1080p.WEB-DL.x264-GRP"
	seedFakeVideoFile(t, filepath.Join(dl, title, title+".mkv"), "dune", now.Add(-time.Hour))
	row := seedMockDownloadClientRow(t, st, "qbit")
	added := now.Add(-time.Hour)
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true}}
	client.setItems(download.DownloadItem{
		DownloadID: "DUNE", Title: title, OutputPath: filepath.Join(dl, title), Category: "movies",
		Protocol: domain.ProtocolTorrent, Status: download.ItemStatusCompleted, TotalSize: 4, AddedAt: &added,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		AllowedDownloadDirs: []string{dl}, Prober: &stubSchedulerProber{}, ReadinessAge: 5 * time.Second,
		Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 {
		t.Fatalf("poll = %+v, %v; want the movie imported into its own root", res, err)
	}
	files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movie.ID)
	if err != nil || len(files) != 1 || filepath.Dir(files[0].Path) != dest {
		t.Fatalf("movie files = %v, %v; want one in %s", files, err, dest)
	}
}

// A movie file in a series root registered inside a movie root is not
// renamed.
func TestAMovieInASeriesRootInsideAMovieRootIsNotRenamed(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "arrival.2016.web.mkv")
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if _, err := f.st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: f.dir, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: at, UpdatedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.RenameFiles(ctx, f.movieID, nil); err == nil || n != 0 {
		t.Fatalf("RenameFiles = %d, %v; want it refused", n, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "arrival.2016.web.mkv")); err != nil {
		t.Fatalf("the movie file was moved: %v", err)
	}
}

// A naming format that puts the file in a series root registered below the
// movie's folder (TV/ inside the folder) is refused at the rendered file:
// the download stays, and nothing is placed there or catalogued.
func TestAMovieIsNotImportedIntoASeriesRootItsNamingRendersInto(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	seriesRoot := filepath.Join(w.movie.Path, "TV")
	if err := os.MkdirAll(seriesRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	w.exec(`INSERT INTO root_folders (path, accessible, media_type, created_at, updated_at) VALUES (?, 1, 'series', 't', 't')`, seriesRoot)
	naming := organizer.DefaultNamingConfig()
	naming.RenameMovies = true
	naming.StandardMovieFormat = "TV/{Movie CleanTitle} ({Release Year})"
	raw, err := json.Marshal(naming)
	if err != nil {
		t.Fatal(err)
	}
	w.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES ('naming', ?, 't')
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, string(raw))
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 0 || res.Blocked != 1 {
		t.Fatalf("poll = %+v, %v; want the import blocked", res, err)
	}
	if rows := w.rows(`SELECT id FROM movie_files`); len(rows) != 0 {
		t.Fatalf("movie files = %v, want none", rows)
	}
	if _, err := os.Stat(filepath.Join(w.dl, title, title+".mkv")); err != nil {
		t.Fatalf("download video: %v", err)
	}
	requireDir(t, seriesRoot)
}

// A rename whose naming format renders the file into a series root
// registered below the movie's folder is refused, and nothing moves.
func TestAMovieIsNotRenamedIntoASeriesRootItsNamingRendersInto(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixtureWithFormat(t, "arrival.2016.web.mkv", "TV/{Movie Title} ({Release Year})")
	seriesRoot := filepath.Join(f.dir, "TV")
	if err := os.MkdirAll(seriesRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if _, err := f.st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: seriesRoot, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: at, UpdatedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.RenameFiles(ctx, f.movieID, nil); err == nil || n != 0 {
		t.Fatalf("RenameFiles = %d, %v; want it refused", n, err)
	}
	requireDir(t, f.dir, "TV", "arrival.2016.web.mkv")
	requireDir(t, seriesRoot)
}

// The inverse: a catalogued movie file inside a series root registered
// below the movie's folder is not renamed out of it, though the naming
// format renders outside it.
func TestAMovieFileInASeriesRootBelowItsFolderIsNotRenamedOutOfIt(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixtureWithFormat(t, filepath.Join("TV", "arrival.2016.web.mkv"), "{Movie Title} ({Release Year})")
	seriesRoot := filepath.Join(f.dir, "TV")
	writeFile(t, filepath.Join(seriesRoot, "arrival.2016.web.en.srt"), "subtitle")
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if _, err := f.st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: seriesRoot, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: at, UpdatedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.RenameFiles(ctx, f.movieID, nil); err == nil || n != 0 {
		t.Fatalf("RenameFiles = %d, %v; want it refused", n, err)
	}
	requireDir(t, seriesRoot, "arrival.2016.web.en.srt", "arrival.2016.web.mkv")
	requireDir(t, f.dir, "TV")
}
