package importer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/importer"
)

// A download whose folder is the series folder holds the library file the
// import placed: removing the download would remove it, so the import
// does not prove the download.
func TestADownloadThatHoldsItsLibraryFileIsNotProven(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := env.series.Path
	video := filepath.Join(dir, "Season 01", "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, video, 2, env.now.Add(-time.Minute))
	imp := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.AllowedDownloadDirs = []string{env.downloadDir, env.tvRoot}
	})
	req := grabbedRequest(env, dir, "OVERLAP", 0, importer.TransferModeCopy)
	req.Naming.RenameEpisodes, req.SceneName = false, ""
	req = withJob(t, env.store, req)
	res, err := imp.ImportEpisodeDownload(ctx, req)
	if err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("import = %+v, %v; want the episode imported", res, err)
	}
	dest := res.ImportedFiles[0].DestinationPath
	if err := finishAndProve(t, imp, env.store, req, env.series.Path, mustEvalPath(t, dir)); !errors.Is(err, importer.ErrEpisodeDownloadUnproven) {
		t.Fatalf("removal proof = %v; want the library file %q inside the download to keep it", err, dest)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatal(err)
	}
}

// A video an attempt matched to no episode and a retry catalogued in place,
// in a download that is the series folder, is the library file itself.
func TestARetryMatchedVideoCataloguedInPlaceDoesNotProveTheDownload(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := env.series.Path
	generateTestVideo(t, filepath.Join(dir, "Season 01", "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv"), 2, env.now.Add(-time.Minute))
	second := filepath.Join(dir, "Season 01", "Severance.S01E02.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, second, 2, env.now.Add(-time.Minute))
	imp := newTVTestImporter(env, func(cfg *importer.Config) {
		cfg.AllowedDownloadDirs = []string{env.downloadDir, env.tvRoot}
	})
	inPlace := func() importer.ImportEpisodeRequest {
		req := grabbedRequest(env, dir, "OVERLAP", 0, importer.TransferModeCopy)
		req.Naming.RenameEpisodes, req.SceneName = false, ""
		return req
	}

	first := inPlace()
	first.Episodes = env.episodes[:1]
	first = withJob(t, env.store, first)
	restore := failJobCommit(t, env.store)
	if _, err := imp.ImportEpisodeDownload(ctx, first); err == nil || !strings.Contains(err.Error(), "simulated commit failure") {
		t.Fatalf("first attempt = %v; want it rolled back at its commit", err)
	}
	restore()

	retry := withJob(t, env.store, inPlace())
	res, err := imp.ImportEpisodeDownload(ctx, retry)
	if err != nil || len(res.ImportedFiles) != 2 {
		t.Fatalf("retry = %+v, %v; want both videos imported", res, err)
	}
	if err := finishAndProve(t, imp, env.store, retry, env.series.Path, mustEvalPath(t, dir)); !errors.Is(err, importer.ErrEpisodeDownloadUnproven) {
		t.Fatalf("removal proof = %v; want the in-place library files to keep the download", err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatal(err)
	}
}

// A single-file download a move took is gone: nothing of it is left to
// hold a library file, so its import still proves it.
func TestAMovedSingleFileEpisodeDownloadIsProven(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	video := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, video, 2, env.now.Add(-time.Minute))
	imp := newTVTestImporter(env)
	source := mustEvalPath(t, video)
	req := withJob(t, env.store, grabbedRequest(env, video, "SINGLE", 0, importer.TransferModeMove))
	if res, err := imp.ImportEpisodeDownload(ctx, req); err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("import = %+v, %v; want the episode moved in", res, err)
	}
	if _, err := os.Lstat(video); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("download after the move: %v; want it gone", err)
	}
	if err := finishAndProve(t, imp, env.store, req, env.series.Path, source); err != nil {
		t.Fatalf("removal proof = %v; want the moved download proven", err)
	}
}
