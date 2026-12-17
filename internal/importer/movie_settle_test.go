package importer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A movie settle whose replay refuses one operation and then fails on
// another reports the refusal with the failure: the refused op is closed,
// so no later settle would report it.
func TestAMovieSettleThatFailsReportsWhatItRefusedFirst(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-time.Minute)
	first := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, first, 2, oldTime)
	resOld, err := newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = "" }).ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-old", Title: "Arrival.2016.720p.WEB-DL.x264-OLD",
		SourcePath: filepath.Dir(first), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, next, 3, oldTime)
	failSource := func(op, from string) error {
		if op == "remove" && filepath.Base(from) == filepath.Base(next) {
			return &os.PathError{Op: op, Path: from, Err: syscall.EIO}
		}
		return nil
	}
	// The old video's retirement and the moved source's removal both fail
	// after the commit, and are left open.
	_, err = newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
		cfg.FS = hookfs.New(func(op, from, _ string) error {
			if op == "rename" && filepath.Base(from) == filepath.Base(resOld.DestinationPath) {
				return &os.PathError{Op: op, Path: from, Err: syscall.EIO}
			}
			return failSource(op, from)
		})
	}).ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-new", Title: "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: filepath.Dir(next), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
	})
	if err == nil {
		t.Fatal("import finished despite the failing removals")
	}

	// The old video changed, so its retirement is refused; the source still
	// cannot be removed.
	if err := os.WriteFile(resOld.DestinationPath, []byte("edited meanwhile"), 0o644); err != nil {
		t.Fatal(err)
	}
	settler := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
		cfg.FS = hookfs.New(func(op, from, _ string) error { return failSource(op, from) })
	})
	lock, err := fsjournal.LockMedia(ctx, env.store, fsjournal.Movie(env.movie.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	err = settler.SettleMovie(ctx, lock, nil)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("settle = %v; want the failing source removal", err)
	}
	if !strings.Contains(err.Error(), filepath.Base(resOld.DestinationPath)) {
		t.Fatalf("settle error = %v; want it to name the old video whose retirement was refused", err)
	}
	if got, err := os.ReadFile(resOld.DestinationPath); err != nil || string(got) != "edited meanwhile" {
		t.Fatalf("old video = %q, %v; want it kept", got, err)
	}
}

// A rescan whose settle refused a retirement, and that then fails, reports
// the refusal with its failure: the refused op is closed, so no later
// rescan would report it.
func TestAMovieRescanThatFailsAfterSettlingReportsWhatItRefused(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-time.Minute)
	first := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, first, 2, oldTime)
	resOld, err := newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = "" }).ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-old", Title: "Arrival.2016.720p.WEB-DL.x264-OLD",
		SourcePath: filepath.Dir(first), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, next, 3, oldTime)
	// The old video's retirement fails after the commit and is left open.
	_, err = newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
		cfg.FS = hookfs.New(func(op, from, _ string) error {
			if op == "rename" && filepath.Base(from) == filepath.Base(resOld.DestinationPath) {
				return &os.PathError{Op: op, Path: from, Err: syscall.EIO}
			}
			return nil
		})
	}).ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-new", Title: "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: filepath.Dir(next), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err == nil {
		t.Fatal("import finished despite the failing retirement")
	}
	// The old video changed, so the rescan's settle refuses its retirement;
	// the rescan then cannot probe what is there now.
	if err := os.WriteFile(resOld.DestinationPath, []byte("edited meanwhile"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = "" }).RescanMovie(ctx, env.movie.ID)
	if err == nil {
		t.Fatal("rescan succeeded; want the probe of the edited file to fail")
	}
	if !strings.Contains(err.Error(), "kept") || !strings.Contains(err.Error(), filepath.Base(resOld.DestinationPath)) {
		t.Fatalf("rescan error = %v; want it to report the refused retirement of %q", err, resOld.DestinationPath)
	}
	if got, err := os.ReadFile(resOld.DestinationPath); err != nil || string(got) != "edited meanwhile" {
		t.Fatalf("old video = %q, %v; want it kept", got, err)
	}
}
