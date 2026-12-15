package importer_test

import (
	"context"
	"errors"
	"testing"
	"time"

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

func TestEpisodeCompletionAndRemovalWithoutASeriesAreUnproven(t *testing.T) {
	for _, id := range []int64{0, -1} {
		env := setupTestEnv(t)
		imp := newTestImporter(env)
		key := importer.EpisodeDownloadKey{ClientID: 1, DownloadID: "DL", Generation: env.now.UTC().Format(time.RFC3339Nano), SeriesID: id}
		if err := imp.CompleteEpisodeDownload(context.Background(), key, env.rootDir); !errors.Is(err, importer.ErrEpisodeDownloadUnproven) {
			t.Fatalf("completion for series %d = %v, want ErrEpisodeDownloadUnproven", id, err)
		}
		removed := false
		err := imp.RemoveProvenEpisodeDownload(context.Background(), key, env.rootDir, env.downloadDir, func(context.Context) error {
			removed = true
			return nil
		})
		if !errors.Is(err, importer.ErrEpisodeDownloadUnproven) || removed {
			t.Fatalf("removal for series %d = %v (removed=%v), want ErrEpisodeDownloadUnproven and no removal", id, err, removed)
		}
	}
}
