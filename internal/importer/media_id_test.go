package importer_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
)

func TestImportsAndRescansOfANonPositiveMovieIDAreMovieNotFound(t *testing.T) {
	// A cancelled context shows the answer does not depend on a lookup.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, id := range []int64{0, -1} {
		env := setupTestEnv(t)
		imp := newTestImporter(env)
		res, err := imp.ImportDownload(ctx, importer.ImportRequest{DownloadID: "dl", SourcePath: env.downloadDir, MovieID: id})
		if !errors.Is(err, importer.ErrMovieNotFound) {
			t.Fatalf("import of movie %d = %v, want ErrMovieNotFound", id, err)
		}
		if res == nil || res.TrackedDownload == nil || len(res.TrackedDownload.StatusMessages) == 0 || res.TrackedDownload.StatusMessages[0].Title != "Movie not found" {
			t.Fatalf("import of movie %d: tracked download %+v, want a Movie not found message", id, res)
		}
		if _, err := imp.RescanMovie(ctx, id); !errors.Is(err, importer.ErrMovieNotFound) {
			t.Fatalf("rescan of movie %d = %v, want ErrMovieNotFound", id, err)
		}
	}
}

func TestEpisodeRemovalWithoutASeriesIsUnproven(t *testing.T) {
	for _, id := range []int64{0, -1} {
		env := setupTestEnv(t)
		imp := newTestImporter(env)
		lock, err := fsjournal.LockMedia(context.Background(), env.store, fsjournal.Series(1))
		if err != nil {
			t.Fatal(err)
		}
		err = imp.ProveEpisodeDownload(context.Background(), lock, importer.EpisodeRemoval{JobID: 1, SeriesID: id, SeriesDir: env.rootDir, Source: env.downloadDir})
		lock.Unlock()
		if !errors.Is(err, importer.ErrEpisodeDownloadUnproven) {
			t.Fatalf("removal proof for series %d = %v, want ErrEpisodeDownloadUnproven", id, err)
		}
	}
}
