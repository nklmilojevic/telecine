package importer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A legacy folder move startup kept for a retry leaves the movie naming its
// original folder while the files are at the destination. A rescan or an
// import reads that absent folder as empty, so both wait for the record.
func TestARescanAndAnImportWaitForAPendingLegacyMovieMove(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
	orig := filepath.Dir(first.DestinationPath)
	if err := os.Rename(orig, orig+" moved"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriterDB().Exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '{}', '')`,
		"pending_movie_move:"+strconv.FormatInt(env.movie.ID, 10)); err != nil {
		t.Fatal(err)
	}

	if _, err := imp.RescanMovie(context.Background(), env.movie.ID); !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("rescan = %v, want ErrLegacyCleanupPending", err)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(context.Background(), env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != first.MovieFile.ID {
		t.Fatalf("rows = %+v, %v; want the movie's file row kept", rows, err)
	}

	src2 := filepath.Join(env.downloadDir, "B", "Arrival.2016.2160p.WEB-DL.x265-GRP.mkv")
	generateTestVideo(t, src2, 2, env.now.Add(-time.Minute))
	if _, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-2", Title: "Arrival.2016.2160p.WEB-DL.x265-GRP",
		SourcePath: filepath.Dir(src2), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
	}); !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("import = %v, want ErrLegacyCleanupPending", err)
	}
	if _, err := os.Lstat(src2); err != nil {
		t.Fatalf("source: %v", err)
	}
}
