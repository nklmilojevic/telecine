package importer_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A relative recycle bin is below the working directory for an upgrade, as
// it is for an explicit delete.
func TestEpisodeUpgradeRecyclesIntoARelativeRecycleBin(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	wd := t.TempDir()
	t.Chdir(wd)
	imp := newTVTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = "recycle" })
	oldTime := env.now.Add(-time.Minute)

	src720 := filepath.Join(env.downloadDir, "Severance.S01E01.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, src720, 3, oldTime)
	first, err := importEpisode(t, env.store, imp, ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: src720, DownloadID: "rel-bin-720p",
		SceneName: "Severance.S01E01.720p.WEB-DL.x264-OLD", Naming: testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	oldID := first.ImportedFiles[0].EpisodeFile.ID
	env.episodes[0].EpisodeFileID = &oldID

	src1080 := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.Bluray.x264-NEW.mkv")
	generateTestVideo(t, src1080, 3, oldTime)
	if _, err := importEpisode(t, env.store, imp, ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: src1080, DownloadID: "rel-bin-1080p",
		SceneName: "Severance.S01E01.1080p.Bluray.x264-NEW", Naming: testTVNamingConfig(), IsUpgrade: true,
	}); err != nil {
		t.Fatalf("upgrade with a relative recycle bin: %v", err)
	}
	var recycled []string
	_ = filepath.WalkDir(filepath.Join(wd, "recycle"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			recycled = append(recycled, p)
		}
		return nil
	})
	if len(recycled) != 1 {
		t.Fatalf("files in the relative recycle bin = %v; want the replaced episode", recycled)
	}
}

// An episode upgrade that makes its recycle bin syncs the folder naming
// the bin before the catalog commits, as a movie upgrade does: a power
// loss must not lose the bin with the replaced episode in it.
func TestEpisodeUpgradeMakesANewRecycleBinDurable(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "recycle")
	rec := &syncRecorder{FS: fsjournal.OS{}}
	imp := newTVTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = bin; c.FS = rec })
	oldTime := env.now.Add(-time.Minute)

	src720 := filepath.Join(env.downloadDir, "Severance.S01E01.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, src720, 3, oldTime)
	first, err := importEpisode(t, env.store, imp, ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: src720, DownloadID: "sync-bin-720p",
		SceneName: "Severance.S01E01.720p.WEB-DL.x264-OLD", Naming: testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	oldID := first.ImportedFiles[0].EpisodeFile.ID
	env.episodes[0].EpisodeFileID = &oldID

	src1080 := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.Bluray.x264-NEW.mkv")
	generateTestVideo(t, src1080, 3, oldTime)
	if _, err := importEpisode(t, env.store, imp, ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: src1080, DownloadID: "sync-bin-1080p",
		SceneName: "Severance.S01E01.1080p.Bluray.x264-NEW", Naming: testTVNamingConfig(), IsUpgrade: true,
	}); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	rec.mu.Lock()
	synced := slices.Clone(rec.synced)
	rec.mu.Unlock()
	if !slices.Contains(synced, base) {
		t.Fatalf("synced %q; want %q, which names the new recycle bin", synced, base)
	}
}
