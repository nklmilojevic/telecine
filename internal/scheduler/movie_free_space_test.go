package scheduler_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// A movie search does not grab a release the movie's folder has no room
// for, and grabs it once there is room.
func TestAMovieSearchRejectsAReleaseTheDiskHasNoRoomFor(t *testing.T) {
	ctx := context.Background()
	free := int64(1 << 30)
	_, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return free, nil }))
	if grabbed, err := svc.SearchMovies(ctx, []int64{movie.ID}, false); err != nil || grabbed != 0 {
		t.Fatalf("search with 1 GiB free = %d, %v; want nothing grabbed", grabbed, err)
	}
	if added := client.snapshotAdded(); len(added) != 0 {
		t.Fatalf("grabbed %v without room for it", added)
	}
	free = 1 << 40
	if grabbed, err := svc.SearchMovies(ctx, []int64{movie.ID}, false); err != nil || grabbed != 1 {
		t.Fatalf("search with room = %d, %v; want the release grabbed", grabbed, err)
	}
}

// A movie import that would copy more than the disk holds is blocked and
// kept, as a TV import is; with room it imports.
func TestAMovieImportWaitsForRoomOnTheDisk(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	free := int64(1 << 20)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: w.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return w.client, nil },
		RootFolders: []string{filepath.Join(w.base, "movies")}, AllowedDownloadDirs: []string{w.dl}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: w.time,
	}, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return free, nil }),
		scheduler.WithSameFilesystemProvider(func(string, string) (bool, error) { return false, nil }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if res, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Blocked != 1 {
		t.Fatalf("poll with 1 MiB free = %+v, %v; want the import blocked", res, err)
	}
	if state, msgs := jobOf(t, w, title); state != "import_blocked" || !strings.Contains(msgs, "insufficient disk space") {
		t.Fatalf("job = %s %s, want blocked for disk space", state, msgs)
	}
	if rows := w.rows(`SELECT id FROM movie_files`); len(rows) != 0 {
		t.Fatalf("movie files = %v, want none", rows)
	}
	if _, err := os.Stat(filepath.Join(w.dl, title, title+".mkv")); err != nil {
		t.Fatalf("download video: %v", err)
	}
	free = 1 << 40
	if res, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
		t.Fatalf("poll with room = %+v, %v; want it imported", res, err)
	}
}
