package importer_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// stagedLink leaves a hard link of a release's video at the movie's
// organized destination with no catalog row or journal record, as a link
// made by hand leaves it, and returns the release, its video and the link.
func stagedLink(t *testing.T, env *testEnv, extras ...string) (string, string, string) {
	t.Helper()
	requireFFmpeg(t)
	ctx := context.Background()
	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-STAGED")
	video := filepath.Join(release, "Arrival.2016.1080p.WEB-DL.x264-STAGED.mkv")
	generateTestVideo(t, video, 2, env.now.Add(-time.Minute))
	for _, name := range extras {
		writeOld(t, filepath.Join(release, name), "extra", env.now.Add(-time.Minute))
	}
	first, err := newTestImporter(env).ImportDownload(ctx, stagedRequest(env, release, ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`DELETE FROM movie_files`, `DELETE FROM file_ops`} {
		if _, err := env.store.WriterDB().ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if !sameTestFile(t, video, first.DestinationPath) {
		t.Fatal("the destination must be a hard link of the download")
	}
	return release, video, first.DestinationPath
}

func stagedRequest(env *testEnv, release string, mode importer.TransferMode) importer.ImportRequest {
	return importer.ImportRequest{
		DownloadID: "dl-staged", Title: filepath.Base(release), SourcePath: release,
		MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: mode,
	}
}

func writeOld(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func movieRowCount(t *testing.T, env *testEnv) int {
	t.Helper()
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(context.Background(), env.movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// A copy keeps the library apart from the download, so a copy import does
// not adopt a hard link of the download staged at its destination.
func TestACopyImportDoesNotAdoptAStagedHardLink(t *testing.T) {
	env := setupTestEnv(t)
	release, video, dest := stagedLink(t, env)

	if _, err := newTestImporter(env).ImportDownload(context.Background(), stagedRequest(env, release, importer.TransferModeCopy)); err == nil {
		t.Fatal("a copy import adopted the staged hard link")
	}
	if !sameTestFile(t, video, dest) {
		t.Fatal("the refused copy import changed the staged link")
	}
	if n := movieRowCount(t, env); n != 0 {
		t.Fatalf("catalog rows = %d; want the refused import to catalogue nothing", n)
	}
}

// An adopted link proves its download once the download holds nothing but
// that video; a file the adoption never recorded keeps the download.
func TestAnAdoptedHardLinkProvesADownloadThatHoldsNothingElse(t *testing.T) {
	env := setupTestEnv(t)
	release, _, dest := stagedLink(t, env)
	imp := newTestImporter(env)
	res, err := imp.ImportDownload(context.Background(), stagedRequest(env, release, ""))
	if err != nil || !res.Transfer.AlreadyPresent || res.DestinationPath != dest {
		t.Fatalf("import = %+v, %v; want the staged link adopted", res, err)
	}
	if err := proveMovieDownload(t, env, imp, release); err != nil {
		t.Fatalf("removal proof of the adopted link: %v", err)
	}

	writeOld(t, filepath.Join(release, "extra.txt"), "arrived later", env.now.Add(-time.Minute))
	if err := proveMovieDownload(t, env, imp, release); !errors.Is(err, importer.ErrDownloadNotProven) {
		t.Fatalf("removal proof = %v; want an unrecorded file to keep the download", err)
	}
}

// An adoption that only leaves the download's other files has nothing for
// the journal to do, and still imports.
func TestAnAdoptionBesideAnNFOImports(t *testing.T) {
	env := setupTestEnv(t)
	release, video, dest := stagedLink(t, env, "movie.nfo")
	imp := newTestImporter(env)
	res, err := imp.ImportDownload(context.Background(), stagedRequest(env, release, ""))
	if err != nil || !res.Transfer.AlreadyPresent {
		t.Fatalf("import = %+v, %v; want the staged link adopted beside the NFO", res, err)
	}
	if !sameTestFile(t, video, dest) || movieRowCount(t, env) != 1 {
		t.Fatal("want the staged link kept and catalogued")
	}
	// The NFO was never recorded, so it keeps the download.
	if err := proveMovieDownload(t, env, imp, release); !errors.Is(err, importer.ErrDownloadNotProven) {
		t.Fatalf("removal proof = %v; want the unrecorded NFO to keep the download", err)
	}
}

var errAdoptSync = errors.New("injected directory sync failure")

// failDirSync fails the sync of the directory named dir.
type failDirSync struct {
	fsjournal.FS
	dir string
}

type failDirSyncDir struct {
	fsjournal.Dir
	dir string
}

func (f failDirSync) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return failDirSyncDir{Dir: d, dir: f.dir}, nil
}

func (d failDirSyncDir) Sync() error {
	if filepath.Clean(d.Name()) == d.dir {
		return errAdoptSync
	}
	return d.Dir.Sync()
}

// A staged link is made durable before the catalog names it; a link that
// cannot be is not catalogued, and stays where it was.
func TestAnAdoptedHardLinkThatCannotBeSyncedIsNotCatalogued(t *testing.T) {
	env := setupTestEnv(t)
	release, video, dest := stagedLink(t, env)
	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = failDirSync{FS: fsjournal.OS{}, dir: filepath.Dir(dest)}
	})
	if _, err := imp.ImportDownload(context.Background(), stagedRequest(env, release, "")); !errors.Is(err, errAdoptSync) {
		t.Fatalf("import = %v; want the failed sync of the adopted link's directory", err)
	}
	if !sameTestFile(t, video, dest) {
		t.Fatal("the failed adoption removed or replaced the staged link")
	}
	if n := movieRowCount(t, env); n != 0 {
		t.Fatalf("catalog rows = %d; want an unsynced link left uncatalogued", n)
	}
}

// A staged link's folder may be as new as the link: the library folder
// that names it is flushed too before the catalog names the link.
func TestAnAdoptedHardLinkWhoseFolderEntryCannotBeSyncedIsNotCatalogued(t *testing.T) {
	env := setupTestEnv(t)
	release, video, dest := stagedLink(t, env)
	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = failDirSync{FS: fsjournal.OS{}, dir: filepath.Dir(filepath.Dir(dest))}
	})
	if _, err := imp.ImportDownload(context.Background(), stagedRequest(env, release, "")); !errors.Is(err, errAdoptSync) {
		t.Fatalf("import = %v; want the failed sync of the folder that names the adopted link's folder", err)
	}
	if !sameTestFile(t, video, dest) {
		t.Fatal("the failed adoption removed or replaced the staged link")
	}
	if n := movieRowCount(t, env); n != 0 {
		t.Fatalf("catalog rows = %d; want an unsynced folder's link left uncatalogued", n)
	}
}

// permDirSync fails the sync of the directory named dir as a directory the
// service may search but not read fails it.
type permDirSync struct {
	fsjournal.FS
	dir string
}

type permDirSyncDir struct {
	fsjournal.Dir
	dir string
}

func (f permDirSync) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return permDirSyncDir{Dir: d, dir: f.dir}, nil
}

func (d permDirSyncDir) Sync() error {
	if filepath.Clean(d.Name()) == d.dir {
		return &os.PathError{Op: "fsync", Path: d.dir, Err: fs.ErrPermission}
	}
	return d.Dir.Sync()
}

// A folder above the staged link that the service may search but not
// flush leaves the link's folder entry unproven: the link stays
// uncatalogued.
func TestAnAdoptedHardLinkUnderAFolderItCannotFlushIsNotCatalogued(t *testing.T) {
	env := setupTestEnv(t)
	release, video, dest := stagedLink(t, env)
	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = permDirSync{FS: fsjournal.OS{}, dir: filepath.Dir(filepath.Dir(dest))}
	})
	if _, err := imp.ImportDownload(context.Background(), stagedRequest(env, release, "")); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("import = %v; want the folder it cannot flush to stop the adoption", err)
	}
	if !sameTestFile(t, video, dest) {
		t.Fatal("the failed adoption removed or replaced the staged link")
	}
	if n := movieRowCount(t, env); n != 0 {
		t.Fatalf("catalog rows = %d; want the link left uncatalogued", n)
	}
}

// A download that is the catalogued file itself, or a folder holding it,
// has no second name for the client's removal to leave: proof needs the
// catalogued entry outside what the client would delete.
func TestADownloadThatIsTheCataloguedFileIsNotProven(t *testing.T) {
	env := setupTestEnv(t)
	release, video, dest := stagedLink(t, env)
	imp := newTestImporter(env)
	if _, err := imp.ImportDownload(context.Background(), stagedRequest(env, release, "")); err != nil {
		t.Fatalf("adopt the staged link: %v", err)
	}
	// The catalogued file is left with its library name only.
	if err := os.Remove(video); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{dest, filepath.Dir(dest)} {
		lock, err := fsjournal.LockMedia(context.Background(), env.store, fsjournal.Movie(env.movie.ID))
		if err != nil {
			t.Fatal(err)
		}
		err = imp.ProveMovieDownload(context.Background(), lock, importer.ImportRequest{
			SourcePath: source, MovieID: env.movie.ID, SourcePathIsLocal: true,
			AllowedDownloadDirs: []string{env.downloadDir, env.rootDir},
		})
		lock.Unlock()
		if !errors.Is(err, importer.ErrDownloadNotProven) {
			t.Fatalf("removal proof of %q = %v; want the catalogued file itself kept", source, err)
		}
		if _, err := os.Stat(dest); err != nil {
			t.Fatalf("catalogued file: %v", err)
		}
	}
}

// A move that adopts a staged link removes the download's video and leaves
// its other files recorded, so those files, unchanged, do not keep the
// download; one changed since does.
func TestAMoveThatAdoptedAStagedLinkProvesADownloadLeftAsRecorded(t *testing.T) {
	env := setupTestEnv(t)
	release, video, dest := stagedLink(t, env, "movie.nfo")
	imp := newTestImporter(env)
	res, err := imp.ImportDownload(context.Background(), stagedRequest(env, release, importer.TransferModeMove))
	if err != nil || !res.Transfer.AlreadyPresent || res.DestinationPath != dest {
		t.Fatalf("import = %+v, %v; want the staged link adopted", res, err)
	}
	if _, err := os.Lstat(video); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("download video after the move: %v; want it removed", err)
	}
	if err := proveMovieDownload(t, env, imp, release); err != nil {
		t.Fatalf("removal proof = %v; want the recorded NFO not to keep the download", err)
	}

	writeOld(t, filepath.Join(release, "movie.nfo"), "edited", env.now.Add(-time.Minute))
	if err := proveMovieDownload(t, env, imp, release); !errors.Is(err, importer.ErrDownloadNotProven) {
		t.Fatalf("removal proof = %v; want the changed NFO to keep the download", err)
	}
}

// A move that adopted a staged link proves its download through the files
// later upgrades replaced the adopted one with, as a placement does: the
// download has no video left to import again.
func TestAMoveThatAdoptedAStagedLinkIsProvenAfterAnUpgrade(t *testing.T) {
	env := setupTestEnv(t)
	release, _, dest := stagedLink(t, env, "movie.nfo")
	imp := newTestImporter(env)
	res, err := imp.ImportDownload(context.Background(), stagedRequest(env, release, importer.TransferModeMove))
	if err != nil || !res.Transfer.AlreadyPresent || res.DestinationPath != dest {
		t.Fatalf("import = %+v, %v; want the staged link adopted", res, err)
	}
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.2160p.WEB-DL.x265-NEW.mkv")
	generateTestVideo(t, next, 3, env.now.Add(-time.Minute))
	upgrade := importOnce(t, imp, env, "dl-new", filepath.Dir(next), importer.TransferModeCopy)
	if _, err := os.Lstat(dest); upgrade.DestinationPath != dest && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("adopted file after the upgrade: %v; want it replaced", err)
	}
	if err := proveMovieDownload(t, env, imp, release); err != nil {
		t.Fatalf("removal proof = %v; want the upgrade to stand for the adopted file", err)
	}
}
