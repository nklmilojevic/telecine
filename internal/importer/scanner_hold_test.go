package importer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A hold-shaped folder the service cannot list does not stop the import of
// the video beside it, but what is in it was never seen, so it keeps the
// download.
func TestAnUnreadableHoldShapedFolderDoesNotBlockTheImportButKeepsTheDownload(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	requireFFmpeg(t)
	env := setupTestEnv(t)
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.HardlinkEnabled = false })
	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	generateTestVideo(t, filepath.Join(release, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv"), 3, env.now.Add(-2*time.Minute))
	hold := filepath.Join(release, ".telecine-source-0123456789abcdef")
	if err := os.Mkdir(hold, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hold, "unseen.mkv"), []byte("not imported"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hold, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hold, 0o750) })

	res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-hold", Title: filepath.Base(release), SourcePath: release,
		MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil || res.DestinationPath == "" {
		t.Fatalf("import = %+v, %v; want the video imported past the unreadable folder", res, err)
	}
	if err := proveMovieDownload(t, env, imp, release); err == nil || errors.Is(err, os.ErrPermission) {
		t.Fatalf("removal proof = %v; want the unseen folder to keep the download, not a read failure", err)
	}
}

// A dangling symlink in a hold-shaped folder is recorded as itself, never
// followed: it does not stop the import beside it, and keeps the download.
func TestADanglingLinkInAHoldShapedFolderDoesNotBlockTheImportButKeepsTheDownload(t *testing.T) {
	requireFFmpeg(t)
	env := setupTestEnv(t)
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.HardlinkEnabled = false })
	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	generateTestVideo(t, filepath.Join(release, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv"), 3, env.now.Add(-2*time.Minute))
	hold := filepath.Join(release, ".telecine-source-0123456789abcdef")
	if err := os.Mkdir(hold, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(env.downloadDir, "gone.mkv"), filepath.Join(hold, "gone.mkv")); err != nil {
		t.Fatal(err)
	}
	res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-hold", Title: filepath.Base(release), SourcePath: release,
		MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil || res.DestinationPath == "" {
		t.Fatalf("import = %+v, %v; want the video imported past the dangling link", res, err)
	}
	if err := proveMovieDownload(t, env, imp, release); err == nil {
		t.Fatal("removal proof passed; want the dangling link to keep the download")
	}
}

// A symlink in a folder download that names a file outside that folder,
// as in a sibling download, is not one of this download's files: a move
// takes nothing through it.
func TestALinkToASiblingDownloadIsNotTakenByAMove(t *testing.T) {
	requireFFmpeg(t)
	env := setupTestEnv(t)
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.HardlinkEnabled = false })
	sibling := filepath.Join(env.downloadDir, "Other.Release", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, sibling, 3, env.now.Add(-2*time.Minute))
	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	if err := os.MkdirAll(release, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.mkv", "b.mkv"} {
		if err := os.Symlink(sibling, filepath.Join(release, name)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-alias", Title: filepath.Base(release), SourcePath: release,
		MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
	})
	if err == nil {
		t.Fatal("a move imported a video from a sibling download through links")
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("sibling download's video: %v", err)
	}
}

// A partial marker makes the download not ready even when it is a link
// that resolves out of the download.
func TestAPartialMarkerLinkOutOfTheDownloadKeepsItNotReady(t *testing.T) {
	requireFFmpeg(t)
	env := setupTestEnv(t)
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.HardlinkEnabled = false })
	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	video := filepath.Join(release, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, video, 3, env.now.Add(-2*time.Minute))
	elsewhere := filepath.Join(env.downloadDir, "elsewhere.part")
	if err := os.WriteFile(elsewhere, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(release, "Arrival.mkv.part")); err != nil {
		t.Fatal(err)
	}
	_, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-part", Title: filepath.Base(release), SourcePath: release,
		MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
	})
	if !errors.Is(err, importer.ErrDownloadNotReady) {
		t.Fatalf("import = %v; want the partial marker to keep the download not ready", err)
	}
	if _, err := os.Stat(video); err != nil {
		t.Fatalf("video after the refused move: %v", err)
	}
}
