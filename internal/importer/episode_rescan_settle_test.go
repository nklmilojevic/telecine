package importer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A rescan whose recovery refuses one removal and then fails on another
// reports the refusal with the failure: the refused op is closed, so no
// later rescan would report it again.
func TestARescanThatFailsToSettleReportsWhatItRefusedFirst(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP")
	video := filepath.Join(dir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, video, 2, env.now.Add(-time.Minute))
	subtitle := filepath.Join(dir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.en.srt")
	writeAged(t, env, subtitle, "english")
	resolvedDir := mustEvalPath(t, dir)

	// Every removal from the download fails, so the committed group leaves
	// both source removals open.
	failing := newTVTestImporter(env, func(c *importer.Config) {
		c.FS = hookfs.New(func(op, from, _ string) error {
			if (op == "remove" || op == "rename") && hookfs.Under(from, resolvedDir) {
				return &os.PathError{Op: op, Path: from, Err: syscall.EIO}
			}
			return nil
		})
	})
	res, err := importEpisode(t, env.store, failing, ctx, grabbedRequest(env, dir, "MOVE", 0, importer.TransferModeMove))
	if err == nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 1 {
		t.Fatalf("import = %+v, %v; want it committed with its source removals failing", res, err)
	}

	// One keeper is gone, so its removal is refused; the other source still
	// cannot be removed.
	if err := os.Remove(res.ImportedFiles[0].DestinationPath); err != nil {
		t.Fatal(err)
	}
	rescanner := newTVTestImporter(env, func(c *importer.Config) {
		c.FS = hookfs.New(func(op, from, _ string) error {
			if (op == "remove" || op == "rename") && hookfs.Under(from, resolvedDir) && strings.HasSuffix(from, ".srt") {
				return &os.PathError{Op: op, Path: from, Err: syscall.EIO}
			}
			return nil
		})
	})
	_, err = rescanner.RescanSeries(ctx, env.series)
	if err == nil {
		t.Fatal("rescan settled despite the failing removal")
	}
	if !strings.Contains(err.Error(), filepath.Base(video)) {
		t.Fatalf("rescan error = %v; want it to name the video whose removal was refused", err)
	}
	if !strings.Contains(err.Error(), filepath.Base(subtitle)) {
		t.Fatalf("rescan error = %v; want it to keep the failure that stopped it", err)
	}
	if _, err := os.Stat(video); err != nil {
		t.Fatalf("refused source: %v", err)
	}
}

// A series rescan whose settle refused a removal, and that then fails,
// reports the refusal with its failure.
func TestASeriesRescanThatFailsAfterSettlingReportsWhatItRefused(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP")
	video := filepath.Join(dir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, video, 2, env.now.Add(-time.Minute))
	resolvedDir := mustEvalPath(t, dir)
	failing := newTVTestImporter(env, func(c *importer.Config) {
		c.FS = hookfs.New(func(op, from, _ string) error {
			if (op == "remove" || op == "rename") && hookfs.Under(from, resolvedDir) {
				return &os.PathError{Op: op, Path: from, Err: syscall.EIO}
			}
			return nil
		})
	})
	res, err := importEpisode(t, env.store, failing, ctx, grabbedRequest(env, dir, "MOVE", 0, importer.TransferModeMove))
	if err == nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("import = %+v, %v; want it committed with its source removal failing", res, err)
	}
	// The keeper is gone, so settling refuses the removal; a file the
	// rescan cannot probe then stops it.
	if err := os.Remove(res.ImportedFiles[0].DestinationPath); err != nil {
		t.Fatal(err)
	}
	junk := filepath.Join(filepath.Dir(res.ImportedFiles[0].DestinationPath), "Severance - S01E02.mkv")
	if err := os.WriteFile(junk, []byte("not a video"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = newTVTestImporter(env).RescanSeries(ctx, env.series)
	if err == nil {
		t.Fatal("rescan succeeded; want the probe of the junk file to fail")
	}
	if !strings.Contains(err.Error(), "kept") || !strings.Contains(err.Error(), filepath.Base(video)) {
		t.Fatalf("rescan error = %v; want it to report the refused removal of %q", err, video)
	}
	if !strings.Contains(err.Error(), junk) {
		t.Fatalf("rescan error = %v; want it to report the failed probe of %q too", err, junk)
	}
	if _, err := os.Stat(video); err != nil {
		t.Fatalf("refused source: %v", err)
	}
}
