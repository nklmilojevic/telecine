package importer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// copyImportedRelease imports a release folder by copy and returns its path
// and the library file.
func copyImportedRelease(t *testing.T, env *testEnv, imp *importer.Importer) (string, string) {
	t.Helper()
	requireFFmpeg(t)
	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	generateTestVideo(t, filepath.Join(release, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv"), 3, env.now.Add(-2*time.Minute))
	res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-proof", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", SourcePath: release,
		MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("ImportDownload: %v", err)
	}
	if res.Transfer.ModeUsed != importer.TransferModeCopy {
		t.Fatalf("ModeUsed = %q, want copy", res.Transfer.ModeUsed)
	}
	return release, res.DestinationPath
}

func proveMovieDownload(t *testing.T, env *testEnv, imp *importer.Importer, source string) error {
	t.Helper()
	ctx := context.Background()
	lock, err := fsjournal.LockMedia(ctx, env.store, fsjournal.Movie(env.movie.ID))
	if err != nil {
		t.Fatalf("LockMedia: %v", err)
	}
	defer lock.Unlock()
	return imp.ProveMovieDownload(ctx, lock, importer.ImportRequest{SourcePath: source, MovieID: env.movie.ID})
}

func TestMovieRemovalProofRefusesALibraryCopyDamagedInPlace(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.HardlinkEnabled = false })
	release, dest := copyImportedRelease(t, env, imp)
	if err := proveMovieDownload(t, env, imp, release); err != nil {
		t.Fatalf("proof of the intact import: %v", err)
	}

	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(dest, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1)
	if _, err := f.ReadAt(b, info.Size()/2); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0xff
	if _, err := f.WriteAt(b, info.Size()/2); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dest, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(dest); err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		t.Fatalf("damaged copy must keep size and mtime: %v, %v", after, err)
	}

	err = proveMovieDownload(t, env, imp, release)
	if !errors.Is(err, importer.ErrDownloadNotProven) {
		t.Fatalf("proof with a damaged library copy = %v, want ErrDownloadNotProven", err)
	}
}

func TestMovieRemovalProofRefusesFilesInAHoldShapedDirectory(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.HardlinkEnabled = false })
	release, _ := copyImportedRelease(t, env, imp)
	if err := proveMovieDownload(t, env, imp, release); err != nil {
		t.Fatalf("proof of the intact import: %v", err)
	}

	hold := filepath.Join(release, fsjournal.HoldDirPrefix+"0123456789abcdef")
	if !fsjournal.IsHoldDir(filepath.Base(hold)) {
		t.Fatalf("%q must look like a hold", hold)
	}
	if err := os.MkdirAll(hold, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hold, "keep.nfo"), []byte("user file"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := proveMovieDownload(t, env, imp, release)
	if err == nil {
		t.Fatal("proof accepted a download holding a file no import accounts for")
	}
	// Refused for the file the import did not leave, not for another failure.
	if !strings.Contains(err.Error(), "its import did not leave") {
		t.Fatalf("proof = %v; want it refused for the file beside the video", err)
	}
	if _, err := os.Stat(filepath.Join(hold, "keep.nfo")); err != nil {
		t.Fatalf("file in the hold-shaped directory: %v", err)
	}
}

// A receipt whose library file is gone does not veto the import that
// restores it because a file beside the video changed since.
func TestAStaleReceiptDoesNotBlockRestoringTheLibraryFile(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.HardlinkEnabled = false })
	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	nfo := filepath.Join(release, "Arrival.nfo")
	if err := os.MkdirAll(release, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nfo, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, dest := copyImportedRelease(t, env, imp)
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nfo, []byte("second, longer"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-proof", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", SourcePath: release,
		MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil || res.AlreadyImported {
		t.Fatalf("repair import = %+v, %v; want the library file restored", res, err)
	}
	if _, err := os.Stat(res.DestinationPath); err != nil {
		t.Fatalf("restored library file: %v", err)
	}
	if got, err := os.ReadFile(nfo); err != nil || string(got) != "second, longer" {
		t.Fatalf("changed file beside the video = %q, %v", got, err)
	}
}
