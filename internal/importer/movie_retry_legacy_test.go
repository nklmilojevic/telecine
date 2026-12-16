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
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A catalogued hard link of the download is not proof of an import while a
// pre-journal backup sits beside it: an old upgrade may have stopped after
// publishing it and before cataloguing it.
func TestAPreJournalBackupBlocksTheCataloguedHardLinkShortcut(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	src := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-LINK.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	imp := newTestImporter(env)
	req := importer.ImportRequest{DownloadID: "dl-link", Title: "Arrival.2016.1080p.WEB-DL.x264-LINK", SourcePath: src, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent}
	first, err := imp.ImportDownload(ctx, req)
	if err != nil || first.Transfer.ModeUsed != importer.TransferModeHardlink {
		t.Fatalf("import = %+v, %v", first, err)
	}
	// As a pre-journal upgrade left it: no receipt, and the file it moved
	// aside beside the row's path.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DELETE FROM file_ops`); err != nil {
		t.Fatal(err)
	}
	backup := first.DestinationPath + importer.BackupFileSuffix
	if err := os.WriteFile(backup, []byte("the old release"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := imp.ImportDownload(ctx, req)
	if !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("retry = %+v, %v; want ErrLegacyCleanupPending", res, err)
	}
	if res.AlreadyImported || res.TrackedDownload.State == domain.TrackedDownloadStateImported {
		t.Fatalf("retry reported the import done: %+v", res.TrackedDownload)
	}
	for _, p := range []string{src, first.DestinationPath, backup} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%q: %v", p, err)
		}
	}
}

// A rescan that is first to finish an interrupted upgrade reports the old
// file the journal refused to retire.
func TestRescanMovieReportsARetirementItsRecoveryRefused(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldSrc := filepath.Join(env.downloadDir, "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, oldSrc, 2, env.now.Add(-time.Minute))
	first, err := newTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = "" }).ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-old", Title: "Arrival.2016.720p.WEB-DL.x264-OLD", SourcePath: oldSrc, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatal(err)
	}
	old := first.DestinationPath
	resolvedOld := mustEvalPath(t, old)

	// The upgrade commits, but the old file cannot be removed yet.
	newSrc := filepath.Join(env.downloadDir, "Arrival.2016.1080p.BluRay.x264-NEW.mkv")
	generateTestVideo(t, newSrc, 3, env.now.Add(-time.Minute))
	failing := newTestImporter(env, func(c *importer.Config) {
		c.RecycleBinPath = ""
		c.FS = hookfs.New(func(op, from, _ string) error {
			if (op == "remove" || op == "rename") && from == resolvedOld {
				return &os.PathError{Op: op, Path: from, Err: syscall.EIO}
			}
			return nil
		})
	})
	upgrade, err := failing.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-new", Title: "Arrival.2016.1080p.BluRay.x264-NEW", SourcePath: newSrc, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err == nil || upgrade.DestinationPath == "" {
		t.Fatalf("upgrade = %+v, %v; want it committed with the retirement left open", upgrade, err)
	}
	// The keeper changes before the retirement is retried, so the journal
	// refuses it.
	if err := os.Remove(upgrade.DestinationPath); err != nil {
		t.Fatal(err)
	}
	generateTestVideo(t, upgrade.DestinationPath, 4, env.now.Add(-time.Minute))

	res, err := newTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = "" }).RescanMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("RescanMovie: %v", err)
	}
	found := false
	for _, p := range res.Kept {
		found = found || strings.Contains(p.Path, filepath.Base(old))
	}
	if !found {
		t.Fatalf("rescan kept = %+v; want the refused retirement of %q", res.Kept, filepath.Base(old))
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("refused old file: %v", err)
	}
}
