package importer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/importer"
)

// A video the first attempt matched to no episode, and that a retry matched
// once the episode was known and imported, does not keep the download.
func TestAVideoARetryMatchedAndImportedDoesNotKeepTheDownload(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := filepath.Join(env.downloadDir, "Severance.S01.1080p.WEB-DL.x264-GRP")
	generateTestVideo(t, filepath.Join(dir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv"), 2, env.now.Add(-time.Minute))
	second := filepath.Join(dir, "Severance.S01E02.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, second, 2, env.now.Add(-time.Minute))
	imp := newTVTestImporter(env)

	// The catalog does not know E02 yet, so its video matches nothing; the
	// attempt rolls back at the commit that would finish the job.
	first := withJob(t, env.store, grabbedRequest(env, dir, "PACK", 0, importer.TransferModeCopy))
	first.Episodes = env.episodes[:1]
	restore := failJobCommit(t, env.store)
	if _, err := imp.ImportEpisodeDownload(ctx, first); err == nil || !strings.Contains(err.Error(), "simulated commit failure") {
		t.Fatalf("first attempt = %v; want it rolled back at its commit", err)
	}
	restore()

	retry := withJob(t, env.store, grabbedRequest(env, dir, "PACK", 0, importer.TransferModeCopy))
	res, err := imp.ImportEpisodeDownload(ctx, retry)
	if err != nil || len(res.ImportedFiles) != 2 {
		t.Fatalf("retry = %+v, %v; want both videos imported", res, err)
	}
	if err := finishAndProve(t, imp, env.store, retry, env.series.Path, mustEvalPath(t, dir)); err != nil {
		t.Fatalf("removal proof = %v; the retry imported %q", err, filepath.Base(second))
	}

	// A directory now at the matched video's path holds files the retry
	// never imported.
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(second, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "notes.txt"), []byte("not imported"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prove(t, imp, env.store, retry, env.series.Path, mustEvalPath(t, dir)); err == nil || !strings.Contains(err.Error(), filepath.Base(second)) {
		t.Fatalf("removal proof = %v; want the directory at %q to keep the download", err, filepath.Base(second))
	}
}

// A subtitle an attempt that rolled back could not install, and that a retry
// with a shorter name installed, does not keep the download.
func TestASubtitleARetryInstalledAfterARolledBackAttemptDoesNotKeepTheDownload(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	stem := "Severance.S01E01.1080p.WEB-DL.x264-" + strings.Repeat("L", 250-len("Severance.S01E01.1080p.WEB-DL.x264-"))
	setup := func() (*tvTestEnv, string, string, *importer.Importer, importer.ImportEpisodeRequest) {
		env := setupTVTestEnv(t)
		dir := filepath.Join(env.downloadDir, "Severance.S01E01")
		generateTestVideo(t, filepath.Join(dir, stem+".mkv"), 2, env.now.Add(-time.Minute))
		subtitle := filepath.Join(dir, "Severance.S01E01.en.srt")
		writeAged(t, env, subtitle, "english")
		long := grabbedRequest(env, dir, "LONG", 0, importer.TransferModeCopy)
		long.SceneName, long.Naming.RenameEpisodes = "", false
		return env, dir, subtitle, newTVTestImporter(env), withJob(t, env.store, long)
	}

	// The same long-name import that commits leaves the subtitle unplaced:
	// it does not fit beside the long name.
	{
		_, _, _, imp, long := setup()
		if res, err := imp.ImportEpisodeDownload(ctx, long); err != nil || len(res.Unplaced) != 1 ||
			len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 0 {
			t.Fatalf("committed long-name import = %+v, %v; want the video in and its subtitle unplaced", res, err)
		}
	}

	env, dir, subtitle, imp, long := setup()
	restore := failJobCommit(t, env.store)
	// The subtitle does not fit beside the long name; a video that never
	// reached the library reports no subtitle left for it.
	if res, err := imp.ImportEpisodeDownload(ctx, long); err == nil || !strings.Contains(err.Error(), "simulated commit failure") || len(res.Unplaced) != 0 {
		t.Fatalf("first attempt = %+v, %v; want the attempt rolled back with nothing reported unplaced", res, err)
	}
	if _, err := os.Stat(subtitle); err != nil {
		t.Fatalf("the download's subtitle after the rolled-back attempt: %v", err)
	}
	restore()

	retry := withJob(t, env.store, grabbedRequest(env, dir, "LONG", 0, importer.TransferModeCopy))
	res, err := imp.ImportEpisodeDownload(ctx, retry)
	if err != nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 1 || len(res.Unplaced) != 0 {
		t.Fatalf("retry = %+v, %v; want the video and its subtitle installed", res, err)
	}
	if err := finishAndProve(t, imp, env.store, retry, env.series.Path, mustEvalPath(t, dir)); err != nil {
		t.Fatalf("removal proof = %v; the retry installed the subtitle", err)
	}

	// A changed subtitle in the download is not what the retry installed.
	writeAged(t, env, subtitle, "another english")
	if err := prove(t, imp, env.store, retry, env.series.Path, mustEvalPath(t, dir)); err == nil || !strings.Contains(err.Error(), filepath.Base(subtitle)) {
		t.Fatalf("removal proof = %v; want the changed subtitle to keep the download", err)
	}
}
