package importer_test

import (
	"bytes"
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
	"github.com/nklmilojevic/telecine/internal/mediainfo"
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

type countingProber struct {
	inner  mediainfo.Prober
	probes map[string]int
}

func (p *countingProber) Probe(ctx context.Context, path string) (*domain.MediaInfo, error) {
	p.probes[path]++
	return p.inner.Probe(ctx, path)
}

// An import of a movie that already has a journaled import probes each
// candidate of the new download once, even when it refuses the download.
func TestAnImportScansTheDownloadOnceBesideAnEarlierReceipt(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	first := filepath.Join(env.downloadDir, "Arrival.2016.1080p.BluRay.x264-GOOD.mkv")
	generateTestVideo(t, first, 3, env.now.Add(-time.Minute))
	imp := newTestImporter(env)
	if _, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-good", Title: "Arrival.2016.1080p.BluRay.x264-GOOD", SourcePath: first, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	}); err != nil {
		t.Fatal(err)
	}

	worse := filepath.Join(env.downloadDir, "Arrival.2016.480p.WEB-DL.x264-WORSE.mkv")
	generateTestVideo(t, worse, 2, env.now.Add(-time.Minute))
	prober := &countingProber{inner: mediainfo.NewFFProbe(), probes: make(map[string]int)}
	cfg := importer.DefaultConfig()
	cfg.HardlinkEnabled, cfg.ReadinessAge, cfg.SampleMinDuration = true, 10*time.Second, 2*time.Second
	cfg.AllowedDownloadDirs = []string{env.downloadDir}
	cfg.Clock = func() time.Time { return env.now }
	counted := importer.New(env.store, prober, nil, cfg)
	refused := errors.New("a downgrade")
	_, err := counted.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-worse", Title: "Arrival.2016.480p.WEB-DL.x264-WORSE", SourcePath: worse, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
		CheckReplacement: func(context.Context, domain.MovieFile) error { return refused },
	})
	if !errors.Is(err, refused) {
		t.Fatalf("import = %v, want the downgrade refused", err)
	}
	if n := prober.probes[mustEvalPath(t, worse)]; n != 1 {
		t.Fatalf("the refused download was probed %d times, want once: %v", n, prober.probes)
	}
}

// changesPlacedProber fails the probe of a placed library file after
// changing it, so the import rolls back a file that is no longer the one
// it placed.
type changesPlacedProber struct {
	inner mediainfo.Prober
	root  string
	dest  string
}

func (p *changesPlacedProber) Probe(ctx context.Context, path string) (*domain.MediaInfo, error) {
	if hookfs.Under(path, p.root) {
		p.dest = path
		if err := os.Remove(path); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, []byte("someone else's file"), 0o644); err != nil {
			return nil, err
		}
		return nil, errors.New("simulated verification failure")
	}
	return p.inner.Probe(ctx, path)
}

// What the rollback of a failed import keeps is reported with the failure.
func TestAFailedMovieImportReportsWhatItsRollbackKept(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	src := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-ROLL.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	prober := &changesPlacedProber{inner: mediainfo.NewFFProbe(), root: mustEvalPath(t, env.rootDir)}
	cfg := importer.DefaultConfig()
	cfg.ReadinessAge, cfg.SampleMinDuration = 10*time.Second, 2*time.Second
	cfg.AllowedDownloadDirs = []string{env.downloadDir}
	cfg.Clock = func() time.Time { return env.now }
	imp := importer.New(env.store, prober, nil, cfg)

	res, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-roll", Title: "Arrival.2016.1080p.WEB-DL.x264-ROLL", SourcePath: src, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err == nil || !strings.Contains(err.Error(), "simulated verification failure") || prober.dest == "" {
		t.Fatalf("import = %v; want the verification failure", err)
	}
	if _, err := os.Stat(prober.dest); err != nil {
		t.Fatalf("the changed library file: %v", err)
	}
	// A failed job persists only the error, so it names the kept file too.
	if !strings.Contains(err.Error(), filepath.Base(prober.dest)) {
		t.Fatalf("import error = %v; want it to name the file the rollback kept", err)
	}
	found := false
	for _, p := range res.Kept {
		found = found || strings.Contains(p.Path, filepath.Base(prober.dest))
	}
	if !found {
		t.Fatalf("kept = %+v; want the library file the rollback kept", res.Kept)
	}
	warned := false
	for _, m := range res.TrackedDownload.StatusMessages {
		warned = warned || strings.Contains(strings.Join(m.Messages, " "), filepath.Base(prober.dest))
	}
	if !warned {
		t.Fatalf("status messages = %+v; want a warning naming the kept file", res.TrackedDownload.StatusMessages)
	}
}

// A hard link of the download already at the organized destination, with no
// catalog row, is adopted and catalogued, not refused as an occupied path.
func TestAMovieImportAdoptsAnUncataloguedHardLinkAtItsDestination(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	src := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-STAGED.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	imp := newTestImporter(env)
	req := importer.ImportRequest{DownloadID: "dl-staged", Title: "Arrival.2016.1080p.WEB-DL.x264-STAGED", SourcePath: src, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent}

	// An earlier hard link import leaves the link; forgetting its row and
	// receipt leaves a link staged by hand.
	first, err := imp.ImportDownload(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	dest := first.DestinationPath
	for _, stmt := range []string{`DELETE FROM movie_files`, `DELETE FROM file_ops`} {
		if _, err := env.store.WriterDB().ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if !sameTestFile(t, src, dest) {
		t.Fatal("the destination must be a hard link of the download")
	}

	res, err := imp.ImportDownload(ctx, req)
	if err != nil {
		t.Fatalf("import with a staged hard link: %v", err)
	}
	if res.DestinationPath != dest || !res.Transfer.AlreadyPresent {
		t.Fatalf("import = %+v; want the staged link adopted at %q", res, dest)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].Path != dest {
		t.Fatalf("rows = %+v, %v; want the staged link catalogued", rows, err)
	}
	if !sameTestFile(t, src, dest) {
		t.Fatal("the adopted link is no longer the download's file")
	}
	// A second import finds it done, and a further group of the movie runs.
	if again, err := imp.ImportDownload(ctx, req); err != nil || !again.AlreadyImported {
		t.Fatalf("re-import = %+v, %v", again, err)
	}
}

// A symlink in the download to its own feature is the feature, not a second
// video the import leaves beside it.
func TestAMovieImportTakesAFeatureWithAnAliasBesideIt(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-ALIAS")
	feature := filepath.Join(release, "Arrival.2016.1080p.WEB-DL.x264-ALIAS.mkv")
	generateTestVideo(t, feature, 3, env.now.Add(-time.Minute))
	if err := os.Symlink(filepath.Base(feature), filepath.Join(release, "alias.mkv")); err != nil {
		t.Fatal(err)
	}
	res, err := newTestImporter(env).ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-alias", Title: "Arrival.2016.1080p.WEB-DL.x264-ALIAS", SourcePath: release, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("import with an alias beside the feature: %v", err)
	}
	if !sameTestFile(t, feature, res.DestinationPath) {
		t.Fatal("the library file is not the feature")
	}
}

// A backup-named symlink to the feature is passed over as itself, not as
// the feature, so a move still places the feature.
func TestAMovieMoveTakesAFeatureWithABackupNamedLinkToIt(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	for _, link := range []string{"a" + importer.BackupFileSuffix, "z" + importer.BackupFileSuffix} {
		t.Run(link, func(t *testing.T) {
			env := setupTestEnv(t)
			release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-BAK")
			feature := filepath.Join(release, "m.mkv")
			generateTestVideo(t, feature, 3, env.now.Add(-time.Minute))
			if err := os.Symlink(filepath.Base(feature), filepath.Join(release, link)); err != nil {
				t.Fatal(err)
			}
			res, err := newTestImporter(env).ImportDownload(ctx, importer.ImportRequest{
				DownloadID: "dl-bak", Title: "Arrival.2016.1080p.WEB-DL.x264-BAK", SourcePath: release, MovieID: env.movie.ID,
				Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove, CanMoveFiles: true,
			})
			if err != nil {
				t.Fatalf("move with a backup-named link beside the feature: %v", err)
			}
			if _, err := os.Stat(res.DestinationPath); err != nil {
				t.Fatalf("library file: %v", err)
			}
			if _, err := os.Lstat(feature); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("feature after the move: %v; want it moved out of the download", err)
			}
		})
	}
}

// A rescan that settles a move's pending source removal after the library
// copy vanished keeps the source, and a retry then imports it again.
func TestARescanBeforeTheMoveRetryKeepsTheSourceWhoseLibraryCopyVanished(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	srcFile := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-RO.mkv")
	generateTestVideo(t, srcFile, 2, env.now.Add(-time.Minute))
	want := readFile(t, srcFile)
	unlinkErr := errors.New("injected movie source unlink failure")
	req := importer.ImportRequest{
		Title: "Arrival.2016.1080p.WEB-DL.x264-RO", SourcePath: srcFile, MovieID: env.movie.ID,
		Protocol: domain.ProtocolUsenet, CanMoveFiles: true, TransferMode: importer.TransferModeMove,
	}
	res, err := newTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), func(op, from, _ string) error {
			if op == "remove" && filepath.Base(from) == filepath.Base(srcFile) {
				return unlinkErr
			}
			return nil
		})
	}).ImportDownload(ctx, req)
	if !errors.Is(err, unlinkErr) {
		t.Fatalf("import = %v, want the injected unlink failure", err)
	}
	if err := os.Remove(res.DestinationPath); err != nil {
		t.Fatal(err)
	}

	if _, err := newTestImporter(env).RescanMovie(ctx, env.movie.ID); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got, err := os.ReadFile(srcFile); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the source after the rescan = %d bytes, %v; want the download's bytes kept", len(got), err)
	}

	retry, err := newTestImporter(env).ImportDownload(ctx, req)
	if err != nil || retry.AlreadyImported {
		t.Fatalf("retry = %+v, %v; want a fresh import", retry, err)
	}
	if !bytes.Equal(readFile(t, retry.DestinationPath), want) {
		t.Fatal("the download's bytes did not survive into the library")
	}
}
