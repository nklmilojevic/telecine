package importer_test

import (
	"context"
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
}
