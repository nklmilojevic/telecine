package importer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store"
)

// failCatalogInsert makes the catalog insert of a video whose library path
// contains marker fail, rolling its group back, as a crash or write error
// there would. It returns the function that lifts the failure.
func failCatalogInsert(t *testing.T, st *store.Store, marker string) func() {
	t.Helper()
	ctx := context.Background()
	if _, err := st.WriterDB().ExecContext(ctx, `CREATE TRIGGER fail_catalog_insert BEFORE INSERT ON episode_files
		WHEN NEW.relative_path LIKE '%' || '`+marker+`' || '%'
		BEGIN SELECT RAISE(ABORT, 'simulated catalog failure'); END;`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := st.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_catalog_insert`); err != nil {
			t.Fatal(err)
		}
	}
}

func episodeDir(t *testing.T, env *tvTestEnv, episodes ...string) string {
	t.Helper()
	dir := filepath.Join(env.downloadDir, "Severance.S01.1080p.WEB-DL.x264-GRP")
	for _, ep := range episodes {
		generateTestVideo(t, filepath.Join(dir, "Severance."+ep+".1080p.WEB-DL.x264-GRP.mkv"), 2, env.now.Add(-time.Minute))
	}
	return dir
}

// A grab of E01 whose download also holds a matched E02: E01's commit does
// not complete the job while E02 is uncommitted, and the download is not
// proven imported, so the client never deletes the only copy of E02. The
// retry imports E02 and completes it.
func TestAPlannedVideoLeftUncommittedKeepsTheJobAndItsDownload(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := episodeDir(t, env, "S01E01", "S01E02")
	imp := newTVTestImporter(env)
	req := withJob(t, env.store, grabbedRequest(env, dir, "E01-WITH-E02", 0, importer.TransferModeCopy))

	lift := failCatalogInsert(t, env.store, "S01E02")
	if _, err := imp.ImportEpisodeDownload(ctx, req); err == nil {
		t.Fatal("E02's catalog insert failed, want the import's error")
	}
	if state := jobState(t, env.store, req.JobID); state == domain.DownloadJobImported {
		t.Fatal("the job is imported while E02, which it planned, is uncommitted")
	}
	if err := finishAndProve(t, imp, env.store, req, env.series.Path, mustEvalPath(t, dir)); err == nil {
		t.Fatal("the download was proven imported while E02 is only in the download")
	}
	// The proof alone refuses it too: E02's unchanged bytes are not an import.
	if err := prove(t, imp, env.store, req, env.series.Path, mustEvalPath(t, dir)); err == nil || !strings.Contains(err.Error(), "S01E02") {
		t.Fatalf("proof = %v; want E02, planned and not imported, to keep the download", err)
	}

	lift()
	retry := withJob(t, env.store, req)
	if _, err := imp.ImportEpisodeDownload(ctx, retry); err != nil {
		t.Fatal(err)
	}
	if err := finishAndProve(t, imp, env.store, retry, env.series.Path, mustEvalPath(t, dir)); err != nil {
		t.Fatalf("after the retry imported E02: %v", err)
	}
}

// An earlier attempt's import counts only while its library file stands.
// One the user deleted before the retry is imported again, not skipped, so
// the job never completes without it.
func TestARetryImportsAgainAVideoWhoseLibraryFileWasDeleted(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := episodeDir(t, env, "S01E01", "S01E02")
	imp := newTVTestImporter(env)
	req := grabbedRequest(env, dir, "E01-E02", 0, importer.TransferModeCopy)
	req.GrabbedEpisodeIDs = []int64{env.episodes[0].ID, env.episodes[1].ID}
	req = withJob(t, env.store, req)

	lift := failCatalogInsert(t, env.store, "S01E02")
	_, _ = imp.ImportEpisodeDownload(ctx, req)
	lift()
	files, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("files after the partial import = %+v, %v; want E01's", files, err)
	}
	if err := os.Remove(files[0].Path); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriterDB().ExecContext(ctx, `DELETE FROM episode_files WHERE id = ?`, files[0].ID); err != nil {
		t.Fatal(err)
	}

	retry := withJob(t, env.store, req)
	if _, err := imp.ImportEpisodeDownload(ctx, retry); err != nil {
		t.Fatal(err)
	}
	files, err = env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatal(err)
	}
	var e01 bool
	for _, f := range files {
		if strings.Contains(f.RelativePath, "S01E01") {
			if _, err := os.Stat(f.Path); err == nil {
				e01 = true
			}
		}
	}
	if !e01 {
		t.Fatalf("E01 is not in the library after the retry: %+v (job %s)", files, jobState(t, env.store, retry.JobID))
	}
}

// A video a retry no longer matches to any episode is recorded as such
// before anything commits, and keeps the download while it is there.
func TestAVideoARetryNoLongerMatchesKeepsTheDownload(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := episodeDir(t, env, "S01E01", "S01E03")
	imp := newTVTestImporter(env)
	req := withJob(t, env.store, grabbedRequest(env, dir, "E01-AND-E03", 0, importer.TransferModeCopy))

	lift := failCatalogInsert(t, env.store, "S01E01")
	if _, err := imp.ImportEpisodeDownload(ctx, req); err == nil {
		t.Fatal("E01's catalog insert failed, want the import's error")
	}
	lift()
	// The catalog no longer has E03.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DELETE FROM episodes WHERE id = ?`, env.episodes[2].ID); err != nil {
		t.Fatal(err)
	}
	retry := withJob(t, env.store, req)
	retry.Episodes = env.episodes[:2]
	_, _ = imp.ImportEpisodeDownload(ctx, retry)
	err := finishAndProve(t, imp, env.store, retry, env.series.Path, mustEvalPath(t, dir))
	if err == nil || !strings.Contains(err.Error(), "S01E03") {
		t.Fatalf("proof = %v; want E03, which no episode matches now, to keep the download", err)
	}
}

// The download's video must be the file the library holds, not only bytes
// the import once saw: a retry that imported replacement bytes from the
// source path, after which the original bytes came back, leaves a download
// whose video the library does not hold.
func TestAProofBindsTheVideoInTheDownloadToItsLibraryCopy(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := episodeDir(t, env, "S01E01")
	src := filepath.Join(dir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	original, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	imp := newTVTestImporter(env)
	req := withJob(t, env.store, grabbedRequest(env, dir, "REPLACED-BYTES", 0, importer.TransferModeCopy))
	lift := failCatalogInsert(t, env.store, "S01E01")
	_, _ = imp.ImportEpisodeDownload(ctx, req)
	lift()

	generateTestVideo(t, src, 3, before.ModTime())
	retry := withJob(t, env.store, req)
	if _, err := imp.ImportEpisodeDownload(ctx, retry); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(src, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := finishAndProve(t, imp, env.store, retry, env.series.Path, mustEvalPath(t, dir)); err == nil {
		t.Fatal("the download was proven imported, but the library holds other bytes than its video")
	}
}

// A video found already in place is proven only by a regular library file
// that is the same file: a library path that is a symlink into the download
// holds nothing once the download goes.
func TestAVideoInPlaceThroughASymlinkProvesNothing(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := episodeDir(t, env, "S01E01", "S01E02")
	e02 := filepath.Join(dir, "Severance.S01E02.1080p.WEB-DL.x264-GRP.mkv")
	imp := newTVTestImporter(env)
	// E02 is in the library first, imported from another download that
	// holds the same file.
	other := filepath.Join(env.downloadDir, "Severance.S01E02.1080p.WEB-DL.x264-GRP")
	if err := os.MkdirAll(other, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(e02, filepath.Join(other, filepath.Base(e02))); err != nil {
		t.Fatal(err)
	}
	first := withJob(t, env.store, grabbedRequest(env, other, "E02-FIRST", 1, importer.TransferModeHardlink))
	if _, err := imp.ImportEpisodeDownload(ctx, first); err != nil {
		t.Fatal(err)
	}
	// A grab of E01 from the same download finds E02 already in place.
	second := grabbedRequest(env, dir, "E01-SECOND", 0, importer.TransferModeHardlink)
	second.DownloadGeneration = env.now.Add(-30 * time.Minute).UTC().Format(time.RFC3339Nano)
	second = withJob(t, env.store, second)
	if _, err := imp.ImportEpisodeDownload(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := imp.FinishEpisodeJob(ctx, second.JobID); err != nil {
		t.Fatal(err)
	}
	if err := prove(t, imp, env.store, second, env.series.Path, mustEvalPath(t, dir)); err != nil {
		t.Fatalf("before the symlink: %v", err)
	}
	// E02's library file is then replaced by a symlink into the download.
	files, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !strings.Contains(f.RelativePath, "S01E02") {
			continue
		}
		if err := os.Remove(f.Path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(mustEvalPath(t, e02), f.Path); err != nil {
			t.Fatal(err)
		}
	}
	if err := prove(t, imp, env.store, second, env.series.Path, mustEvalPath(t, dir)); err == nil {
		t.Fatal("the download was proven imported through a library symlink into it")
	}
}
