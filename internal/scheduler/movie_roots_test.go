package scheduler_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A movie whose folder is in a root folder registered for series is not
// imported there: the download is blocked and kept, and nothing is
// catalogued. That holds too when no root is registered for movies and
// none is configured: series roots are never movie roots.
func TestAMovieIsNotImportedIntoASeriesRootFolder(t *testing.T) {
	for _, seriesOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("seriesOnly=%v", seriesOnly), func(t *testing.T) { movieIntoSeriesRoot(t, seriesOnly) })
	}
}

func movieIntoSeriesRoot(t *testing.T, seriesOnly bool) {
	ctx := context.Background()
	tmp := resolvedTempDir(t)
	st := openTestStore(t, tmp)
	movieRoot, tvRoot, dl := filepath.Join(tmp, "movies"), filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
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
