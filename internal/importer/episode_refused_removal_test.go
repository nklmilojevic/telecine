package importer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
)

func grabbedRequest(env *tvTestEnv, dir, downloadID string, episode int, mode importer.TransferMode) importer.ImportEpisodeRequest {
	return importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: dir, DownloadID: downloadID,
		Mode: mode, CanMoveFiles: mode == importer.TransferModeMove, Naming: testTVNamingConfig(),
		DownloadClientID: 1, DownloadGeneration: env.now.Add(-time.Hour),
		GrabbedEpisodeIDs: []int64{env.episodes[episode].ID},
		SceneName:         filepath.Base(dir), ClientTitle: filepath.Base(dir),
	}
}

func downloadKey(req importer.ImportEpisodeRequest) importer.EpisodeDownloadKey {
	return importer.EpisodeDownloadKey{
		ClientID: req.DownloadClientID, DownloadID: req.DownloadID, Generation: req.DownloadGeneration,
		SeriesID: req.Series.ID, ClientTitle: req.ClientTitle,
	}
}

// A subtitle the journal refused to remove from a download keeps that
// download, but not a later download that reuses the folder once the user
// has taken the kept subtitle out: the subtitle there now is the one the
// later import installed.
func TestARefusedSubtitleRemovalDoesNotHoldALaterDownloadOfTheSamePath(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := filepath.Join(env.downloadDir, "Severance.S01.1080p.WEB-DL.x264-GRP")
	subtitle := filepath.Join(dir, "english.srt")
	first := filepath.Join(dir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, first, 2, env.now.Add(-time.Minute))
	writeAged(t, env, subtitle, "english")

	resolved := mustEvalPath(t, subtitle)
	replaced := false
	imp := newTVTestImporter(env, func(c *importer.Config) {
		c.FS = hookfs.CrossDevice(mustEvalPath(t, dir), func(op, from, _ string) error {
			if op == "rename" && from == resolved && !replaced {
				replaced = true
				return os.WriteFile(resolved, []byte("someone else's subtitle"), 0o644)
			}
			return nil
		})
	})
	moved := grabbedRequest(env, dir, "MOVED", 0, importer.TransferModeMove)
	if _, err := imp.ImportEpisodeDownload(ctx, moved); err != nil || !replaced {
		t.Fatalf("move = %v, replaced = %v", err, replaced)
	}
	if err := imp.CompleteEpisodeDownload(ctx, downloadKey(moved), env.series.Path); err == nil {
		t.Fatal("the download holding the refused subtitle was proven imported")
	}

	// The user takes the kept subtitle out; a later download reuses the folder.
	if err := os.Remove(subtitle); err != nil {
		t.Fatal(err)
	}
	generateTestVideo(t, filepath.Join(dir, "Severance.S01E02.1080p.WEB-DL.x264-GRP.mkv"), 2, env.now.Add(-time.Minute))
	writeAged(t, env, subtitle, "english again")
	copied := grabbedRequest(env, dir, "COPIED", 1, importer.TransferModeCopy)
	copied.DownloadGeneration = env.now.Add(-30 * time.Minute)
	res, err := newTVTestImporter(env).ImportEpisodeDownload(ctx, copied)
	if err != nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 1 {
		t.Fatalf("later import = %+v, %v; want the episode and its subtitle", res, err)
	}
	if err := imp.CompleteEpisodeDownload(ctx, downloadKey(copied), env.series.Path); err != nil {
		t.Fatalf("the later download is held by the earlier refusal: %v", err)
	}
}

// A move whose group rolled back before it committed refused nothing: once
// a later attempt imports the video, the source it left is not held.
func TestARolledBackMoveDoesNotHoldTheDownloadALaterImportCompletes(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP")
	video := filepath.Join(dir, "Severance.S01E01.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, video, 2, env.now.Add(-time.Minute))
	imp := newTVTestImporter(env)

	// The library already holds a hard link of the video, so the move only
	// removes its source.
	planned := grabbedRequest(env, dir, "LINKED", 0, importer.TransferModeMove)
	var dest string
	planned.ValidateCandidates = func(c []importer.EpisodeCandidateAssessment) error {
		dest = c[0].DestinationPath
		return errPlanned
	}
	if _, err := imp.ImportEpisodeDownload(ctx, planned); !errors.Is(err, errPlanned) {
		t.Fatalf("plan: %v", err)
	}
	link(t, video, dest)

	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_receipt BEFORE INSERT ON episode_import_commits
		BEGIN SELECT RAISE(ABORT, 'simulated receipt failure'); END;`); err != nil {
		t.Fatal(err)
	}
	move := grabbedRequest(env, dir, "LINKED", 0, importer.TransferModeMove)
	if _, err := imp.ImportEpisodeDownload(ctx, move); err == nil {
		t.Fatal("the move committed despite the receipt failure")
	}
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_receipt`); err != nil {
		t.Fatal(err)
	}

	retry := grabbedRequest(env, dir, "LINKED", 0, importer.TransferModeHardlink)
	if res, err := imp.ImportEpisodeDownload(ctx, retry); err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	if err := imp.CompleteEpisodeDownload(ctx, downloadKey(retry), env.series.Path); err != nil {
		t.Fatalf("the rolled-back move holds the download: %v", err)
	}
}

func writeAged(t *testing.T, env *tvTestEnv, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := env.now.Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}
