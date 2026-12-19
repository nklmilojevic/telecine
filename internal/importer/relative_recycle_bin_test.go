package importer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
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

// syncFailer fails, once armed, every sync of the directory at path.
type syncFailer struct {
	fsjournal.FS
	path  string
	armed atomic.Bool
}

func (f *syncFailer) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return syncFailDir{Dir: d, f: f}, nil
}

type syncFailDir struct {
	fsjournal.Dir
	f *syncFailer
}

func unwrapSyncFail(d fsjournal.Dir) fsjournal.Dir {
	if s, ok := d.(syncFailDir); ok {
		return s.Dir
	}
	return d
}

func (d syncFailDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return syncFailDir{Dir: next, f: d.f}, nil
}

func (d syncFailDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Link(oldName, unwrapSyncFail(newDir), newName)
}

func (d syncFailDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, unwrapSyncFail(newDir), newName)
}

func (d syncFailDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.RenameNoReplace(oldName, unwrapSyncFail(newDir), newName)
}

var errBinSync = errors.New("injected sync failure")

func (d syncFailDir) Sync() error {
	if d.f.armed.Load() && d.Name() == d.f.path {
		return errBinSync
	}
	return d.Dir.Sync()
}

// An episode upgrade whose new recycle bin cannot be made durable fails
// before its commit: the replaced episode stays where it was and linked,
// and the replacement is not catalogued.
func TestEpisodeUpgradeKeepsTheOldFileWhenItsNewRecycleBinCannotBeSynced(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "recycle")
	fsys := &syncFailer{FS: fsjournal.OS{}, path: base}
	imp := newTVTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = bin; c.FS = fsys })
	oldTime := env.now.Add(-time.Minute)

	src720 := filepath.Join(env.downloadDir, "Severance.S01E01.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, src720, 3, oldTime)
	first, err := importEpisode(t, env.store, imp, ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: src720, DownloadID: "fail-bin-720p",
		SceneName: "Severance.S01E01.720p.WEB-DL.x264-OLD", Naming: testTVNamingConfig(),
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	old := first.ImportedFiles[0].EpisodeFile
	env.episodes[0].EpisodeFileID = &old.ID

	src1080 := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.Bluray.x264-NEW.mkv")
	generateTestVideo(t, src1080, 3, oldTime)
	fsys.armed.Store(true)
	if _, err := importEpisode(t, env.store, imp, ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: src1080, DownloadID: "fail-bin-1080p",
		SceneName: "Severance.S01E01.1080p.Bluray.x264-NEW", Naming: testTVNamingConfig(), IsUpgrade: true,
	}); !errors.Is(err, errBinSync) {
		t.Fatalf("upgrade = %v; want it stopped by the failed sync of its recycle bin's parent", err)
	}
	if _, err := os.Stat(old.Path); err != nil {
		t.Fatalf("replaced episode %q: %v; want it kept", old.Path, err)
	}
	row, err := env.store.ReadQueries().GetEpisode(ctx, env.episodes[0].ID)
	if err != nil || !row.EpisodeFileID.Valid || row.EpisodeFileID.Int64 != old.ID {
		t.Fatalf("episode file link = %+v, %v; want the old file %d", row.EpisodeFileID, err, old.ID)
	}
	files, err := env.store.ReadQueries().ListEpisodeFilesBySeries(ctx, env.series.ID)
	if err != nil || len(files) != 1 || files[0].ID != old.ID {
		t.Fatalf("episode files = %+v, %v; want only the old one", files, err)
	}
}
