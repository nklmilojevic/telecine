package importer_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Fatalf("ffmpeg not available: %v", err)
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Fatalf("ffprobe not available: %v", err)
	}
}

func generateTestVideo(t *testing.T, outPath string, durationSec int, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(outPath), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration="+itoa(durationSec)+":size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+itoa(durationSec),
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-ac", "2",
		"-metadata:s:a:0", "language=eng",
		"-f", "matroska",
		outPath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg generate %q failed: %v\n%s", outPath, err, string(out))
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(outPath, mtime, mtime); err != nil {
			t.Fatalf("chtimes %q: %v", outPath, err)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

type testEnv struct {
	store       *store.Store
	rootDir     string
	downloadDir string
	recycleDir  string
	movie       sqlc.Movie
	now         time.Time
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	dbPath := filepath.Join(base, "telecine.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	rootDir := filepath.Join(base, "movies")
	downloadDir := filepath.Join(base, "downloads")
	recycleDir := filepath.Join(base, "recycle")
	for _, d := range []string{rootDir, downloadDir, recycleDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)

	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:       "HD-1080p",
		Cutoff:     int64(domain.QualityBluray1080p.ID),
		ItemsJson:  "[]",
		LanguageID: int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieDir := filepath.Join(rootDir, "Arrival (2016)")
	if err := os.MkdirAll(movieDir, 0o750); err != nil {
		t.Fatalf("mkdir movieDir: %v", err)
	}

	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              329865,
		ImdbID:              "tt2543164",
		Title:               "Arrival",
		OriginalTitle:       "Arrival",
		SortTitle:           "arrival",
		CleanTitle:          "arrival",
		Year:                2016,
		Runtime:             116,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                movieDir,
		RootFolderPath:      rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  int64(domain.LanguageEnglish.ID),
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	return &testEnv{
		store:       st,
		rootDir:     rootDir,
		downloadDir: downloadDir,
		recycleDir:  recycleDir,
		movie:       movie,
		now:         now,
	}
}

func newTestImporter(env *testEnv, opts ...func(*importer.Config)) *importer.Importer {
	cfg := importer.DefaultConfig()
	cfg.HardlinkEnabled = true
	cfg.RecycleBinPath = env.recycleDir
	cfg.ReadinessAge = 10 * time.Second
	cfg.SampleMinDuration = 2 * time.Second
	cfg.AllowedDownloadDirs = []string{env.downloadDir}
	cfg.NamingConfig = organizer.NamingConfig{
		RenameMovies:             true,
		ReplaceIllegalCharacters: true,
		ColonReplacementFormat:   organizer.ColonReplacementSmart,
		MovieFolderFormat:        "{Movie Title} ({Release Year})",
		StandardMovieFormat:      "{Movie Title} ({Release Year}) {Quality Full}",
	}
	cfg.Clock = func() time.Time { return env.now }
	for _, fn := range opts {
		fn(&cfg)
	}
	return importer.New(env.store, mediainfo.NewFFProbe(), organizer.NewBuilder(cfg.NamingConfig), cfg)
}

func sameTestFile(t *testing.T, first, second string) bool {
	t.Helper()
	firstInfo, err := os.Stat(first)
	if err != nil {
		t.Fatalf("stat %q: %v", first, err)
	}
	secondInfo, err := os.Stat(second)
	if err != nil {
		t.Fatalf("stat %q: %v", second, err)
	}
	return os.SameFile(firstInfo, secondInfo)
}

func TestApplyRemotePathMappings(t *testing.T) {
	mappings := []domain.RemotePathMapping{
		{Host: "qbit", RemotePath: "/data", LocalPath: "/mnt/storage"},
		{Host: "qbit", RemotePath: "/data/torrents", LocalPath: "/mnt/fast-torrents"},
		{Host: "other", RemotePath: "/data/torrents", LocalPath: "/mnt/other"},
	}

	got := importer.ApplyRemotePathMappings("QBIT", "/data/torrents/Arrival.2016.mkv", mappings)
	want := filepath.Clean("/mnt/fast-torrents/Arrival.2016.mkv")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Prefix boundary: /data/torrents2 must match /data, NOT /data/torrents.
	got2 := importer.ApplyRemotePathMappings("qbit", "/data/torrents2/file.mkv", mappings)
	want2 := filepath.Clean("/mnt/storage/torrents2/file.mkv")
	if got2 != want2 {
		t.Fatalf("boundary mismatch: got %q, want %q", got2, want2)
	}

	// Unmatched host leaves path untouched.
	got3 := importer.ApplyRemotePathMappings("sab", "/downloads/movie.mkv", mappings)
	want3 := filepath.Clean("/downloads/movie.mkv")
	if got3 != want3 {
		t.Fatalf("unmatched host: got %q, want %q", got3, want3)
	}
}

func TestHardlinkImportWithRealFFProbeAndIdempotency(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)

	// Generate a 1s sample AND a 3s feature file in download folder.
	dlReleaseDir := filepath.Join(env.downloadDir, "Arrival.2016.1080p.BluRay.x264-GROUP")
	oldTime := env.now.Add(-1 * time.Minute)
	sampleFile := filepath.Join(dlReleaseDir, "Sample", "arrival-sample.mkv")
	featureFile := filepath.Join(dlReleaseDir, "Arrival.2016.1080p.BluRay.x264-GROUP.mkv")
	generateTestVideo(t, sampleFile, 1, oldTime)
	generateTestVideo(t, featureFile, 3, oldTime)

	imp := newTestImporter(env)
	td := domain.NewTrackedDownload("dl-hardlink-1", 1, "Arrival.2016.1080p.BluRay.x264-GROUP", domain.ProtocolTorrent, env.now)

	res, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:      "dl-hardlink-1",
		Title:           "Arrival.2016.1080p.BluRay.x264-GROUP",
		SourcePath:      dlReleaseDir,
		MovieID:         env.movie.ID,
		Protocol:        domain.ProtocolTorrent,
		TrackedDownload: &td,
	})
	if err != nil {
		t.Fatalf("ImportDownload failed: %v", err)
	}

	if res.TrackedDownload.State != domain.TrackedDownloadStateImported {
		t.Fatalf("TrackedDownload.State = %q, want imported", res.TrackedDownload.State)
	}
	if res.Transfer.ModeUsed != importer.TransferModeHardlink {
		t.Fatalf("ModeUsed = %q, want hardlink", res.Transfer.ModeUsed)
	}
	if res.AlreadyImported {
		t.Fatalf("expected AlreadyImported=false on first import")
	}

	if !sameTestFile(t, featureFile, res.DestinationPath) {
		t.Fatal("expected source and destination to share the same file")
	}

	// Verify media_info_json persisted in SQLite.
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie: %v", err)
	}
	if len(rows) != 1 || !rows[0].MediaInfoJson.Valid {
		t.Fatalf("expected 1 movie_files row with valid media_info_json, got %+v", rows)
	}
	var persistedMI domain.MediaInfo
	if err := json.Unmarshal([]byte(rows[0].MediaInfoJson.String), &persistedMI); err != nil {
		t.Fatalf("unmarshal media_info_json: %v", err)
	}
	if persistedMI.VideoFormat != "h264" || persistedMI.Width != 640 || persistedMI.Height != 360 {
		t.Fatalf("unexpected persisted MediaInfo: %+v", persistedMI)
	}

	// Re-run with same DownloadID: idempotent, zero duplicate rows.
	res2, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-hardlink-1",
		Title:      "Arrival.2016.1080p.BluRay.x264-GROUP",
		SourcePath: dlReleaseDir,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("second ImportDownload failed: %v", err)
	}
	if !res2.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on DownloadID retry")
	}
	rowsAfter, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie after retry: %v", err)
	}
	if len(rowsAfter) != 1 {
		t.Fatalf("expected 1 movie_files row after retry, got %d", len(rowsAfter))
	}

	// Re-run with empty DownloadID on same inode: also converges idempotently without duplicates.
	res3, err := imp.ImportDownload(ctx, importer.ImportRequest{
		Title:      "Arrival.2016.1080p.BluRay.x264-GROUP",
		SourcePath: dlReleaseDir,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("inode idempotency ImportDownload failed: %v", err)
	}
	if !res3.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on same-inode re-run")
	}
	rowsInode, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie after inode retry: %v", err)
	}
	if len(rowsInode) != 1 {
		t.Fatalf("expected 1 movie_files row after inode retry, got %d", len(rowsInode))
	}
}

func TestEXDEVFallbackAtomicCopyAndStaleTempCleanup(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)

	oldTime := env.now.Add(-1 * time.Minute)
	srcFile := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, srcFile, 3, oldTime)

	// Simulate leftover crashed temp file in destination movie directory and root folder.
	staleDestTmp := filepath.Join(env.movie.Path, "Arrival (2016) WEBDL-1080p.mkv"+fsjournal.TempFileSuffix)
	staleRootTmp := filepath.Join(env.rootDir, "abandoned.mkv"+fsjournal.TempFileSuffix)
	if err := os.WriteFile(staleDestTmp, []byte("partial-crash-garbage"), 0o600); err != nil {
		t.Fatalf("write stale dest tmp: %v", err)
	}
	if err := os.WriteFile(staleRootTmp, []byte("root-crash-garbage"), 0o600); err != nil {
		t.Fatalf("write stale root tmp: %v", err)
	}

	// Only a link from the download to the library crosses devices; a link
	// that publishes the staged copy within the library does not.
	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), nil)
	})

	// Startup recovery sweeps temp files a crashed import left.
	startup, err := importer.RecoverAtStartup(ctx, imp, t.TempDir())
	if err != nil || startup.RootsErr != nil || startup.RecycleBinErr != nil || startup.TempCleanupErr != nil {
		t.Fatalf("RecoverAtStartup = %+v, %v", startup, err)
	}
	if len(startup.RemovedTemp) != 2 {
		t.Fatalf("expected the 2 stale temp files in the root folder removed on startup, got %v", startup.RemovedTemp)
	}

	// A temp file beside the destination that no op of this import staged
	// is not the import's to remove; the copy stages under its own op's
	// name, and the next startup sweeps the stray one.
	if err := os.WriteFile(staleDestTmp, []byte("someone else's"), 0o600); err != nil {
		t.Fatalf("write stray tmp: %v", err)
	}
	res, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-exdev-1",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-GRP",
		SourcePath: srcFile,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("EXDEV fallback ImportDownload failed: %v", err)
	}
	if !res.Transfer.FallbackCopied || res.Transfer.ModeUsed != importer.TransferModeCopy {
		t.Fatalf("expected FallbackCopied=true and ModeUsed=copy, got %+v", res.Transfer)
	}
	if sameTestFile(t, srcFile, res.DestinationPath) {
		t.Fatalf("expected distinct inodes after EXDEV copy fallback")
	}
	if b, err := os.ReadFile(staleDestTmp); err != nil || string(b) != "someone else's" {
		t.Fatalf("stray temp file %q = %q, %v; want it untouched", staleDestTmp, b, err)
	}
}

func TestSafeUpgradeRecycleBinAndTxRollback(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Import initial 720p WEB-DL file.
	src720 := filepath.Join(env.downloadDir, "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, src720, 3, oldTime)

	imp := newTestImporter(env)
	res720, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-720p",
		Title:      "Arrival.2016.720p.WEB-DL.x264-OLD",
		SourcePath: src720,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial 720p import failed: %v", err)
	}

	// Step 2: Simulate SQLite transaction failure during 1080p upgrade via trigger on history.
	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_history_insert BEFORE INSERT ON history
		BEGIN
			SELECT RAISE(ABORT, 'simulated db tx failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	src1080 := filepath.Join(env.downloadDir, "Arrival.2016.1080p.Bluray.x264-NEW.mkv")
	generateTestVideo(t, src1080, 3, oldTime)
	tdFail := domain.NewTrackedDownload("dl-1080p-fail", 1, "Arrival.2016.1080p.Bluray.x264-NEW", domain.ProtocolTorrent, env.now)

	_, err = imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:      "dl-1080p-fail",
		Title:           "Arrival.2016.1080p.Bluray.x264-NEW",
		SourcePath:      src1080,
		MovieID:         env.movie.ID,
		Protocol:        domain.ProtocolTorrent,
		TrackedDownload: &tdFail,
	})
	if err == nil {
		t.Fatalf("expected DB failure during upgrade, got nil")
	}
	if tdFail.State != domain.TrackedDownloadStateFailed {
		t.Fatalf("TrackedDownload.State = %q, want failed", tdFail.State)
	}

	// Old 720p file and DB row MUST still be intact; failed 1080p file MUST be rolled back from disk.
	if _, err := os.Stat(res720.DestinationPath); err != nil {
		t.Fatalf("expected original 720p file to remain intact after tx rollback: %v", err)
	}
	expected1080Path := filepath.Join(env.movie.Path, "Arrival (2016) Bluray-1080p.mkv")
	if _, err := os.Stat(expected1080Path); !os.IsNotExist(err) {
		t.Fatalf("expected rolled-back 1080p file %q not to remain on disk", expected1080Path)
	}
	filesAfterFail, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie: %v", err)
	}
	if len(filesAfterFail) != 1 || filesAfterFail[0].ID != res720.MovieFile.ID {
		t.Fatalf("expected original movie_file row preserved after rollback, got %+v", filesAfterFail)
	}

	// Step 3: Drop trigger and retry upgrade -> succeeds and moves old 720p file to Recycle Bin.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_history_insert;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	res1080, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-1080p-ok",
		Title:      "Arrival.2016.1080p.Bluray.x264-NEW",
		SourcePath: src1080,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("upgrade 1080p import failed: %v", err)
	}

	if _, err := os.Stat(res1080.DestinationPath); err != nil {
		t.Fatalf("expected new 1080p file at %q: %v", res1080.DestinationPath, err)
	}
	if _, err := os.Stat(res720.DestinationPath); !os.IsNotExist(err) {
		t.Fatalf("expected old 720p file removed from movie folder, stat err=%v", err)
	}
	if len(res1080.RecycledFiles) != 1 {
		t.Fatalf("expected 1 recycled file, got %v", res1080.RecycledFiles)
	}
	if _, err := os.Stat(res1080.RecycledFiles[0]); err != nil {
		t.Fatalf("expected old file inside recycle bin at %q: %v", res1080.RecycledFiles[0], err)
	}

	filesAfterUpgrade, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie: %v", err)
	}
	if len(filesAfterUpgrade) != 1 || filesAfterUpgrade[0].ID != res1080.MovieFile.ID {
		t.Fatalf("expected only new movie_file row in DB, got %+v", filesAfterUpgrade)
	}
}

func TestReadinessAndSampleRejections(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	imp := newTestImporter(env)

	for _, marker := range []string{"movie.mkv.!qB", "movie.mkv.part", "movie.mkv.downloading"} {
		t.Run("partial_marker_"+marker, func(t *testing.T) {
			dlDir := filepath.Join(env.downloadDir, "partial_"+marker)
			vid := filepath.Join(dlDir, "Arrival.2016.1080p.mkv")
			generateTestVideo(t, vid, 3, oldTime)
			if err := os.WriteFile(filepath.Join(dlDir, marker), []byte("x"), 0o600); err != nil {
				t.Fatalf("write marker: %v", err)
			}

			td := domain.NewTrackedDownload("dl-"+marker, 1, "Arrival.2016.1080p", domain.ProtocolTorrent, env.now)
			_, err := imp.ImportDownload(ctx, importer.ImportRequest{
				DownloadID:      "dl-" + marker,
				Title:           "Arrival.2016.1080p",
				SourcePath:      dlDir,
				MovieID:         env.movie.ID,
				TrackedDownload: &td,
			})
			if !errors.Is(err, importer.ErrDownloadNotReady) {
				t.Fatalf("expected ErrDownloadNotReady, got %v", err)
			}
			if td.State != domain.TrackedDownloadStateImportBlocked {
				t.Fatalf("TrackedDownload.State = %q, want import_blocked", td.State)
			}
		})
	}

	t.Run("recently_modified_file_deferred", func(t *testing.T) {
		dlDir := filepath.Join(env.downloadDir, "recent")
		vid := filepath.Join(dlDir, "Arrival.2016.1080p.mkv")
		generateTestVideo(t, vid, 3, env.now.Add(-3*time.Second))

		td := domain.NewTrackedDownload("dl-recent", 1, "Arrival.2016.1080p", domain.ProtocolTorrent, env.now)
		_, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID:      "dl-recent",
			Title:           "Arrival.2016.1080p",
			SourcePath:      dlDir,
			MovieID:         env.movie.ID,
			TrackedDownload: &td,
		})
		if !errors.Is(err, importer.ErrDownloadNotReady) {
			t.Fatalf("expected ErrDownloadNotReady for recent file, got %v", err)
		}
		if td.State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("TrackedDownload.State = %q, want import_blocked", td.State)
		}
	})

	t.Run("sample_only_rejected", func(t *testing.T) {
		dlDir := filepath.Join(env.downloadDir, "sample_only")
		vid := filepath.Join(dlDir, "Arrival.2016.1080p.Sample.mkv")
		generateTestVideo(t, vid, 1, oldTime)

		td := domain.NewTrackedDownload("dl-sample", 1, "Arrival.2016.1080p", domain.ProtocolTorrent, env.now)
		_, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID:      "dl-sample",
			Title:           "Arrival.2016.1080p",
			SourcePath:      dlDir,
			MovieID:         env.movie.ID,
			TrackedDownload: &td,
		})
		if !errors.Is(err, importer.ErrSampleOnly) {
			t.Fatalf("expected ErrSampleOnly, got %v", err)
		}
		if td.State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("TrackedDownload.State = %q, want import_blocked", td.State)
		}
	})
}

func TestSymlinkAndTraversalAttacksRejected(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTestImporter(env)

	// External secret/video file outside downloadDir and rootDir.
	outsideDir := t.TempDir()
	outsideVideo := filepath.Join(outsideDir, "secret.mkv")
	generateTestVideo(t, outsideVideo, 3, oldTime)

	t.Run("symlink_inside_download_dir_to_outside_file_rejected", func(t *testing.T) {
		dlDir := filepath.Join(env.downloadDir, "evil_torrent")
		if err := os.MkdirAll(dlDir, 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		evilLink := filepath.Join(dlDir, "Arrival.2016.1080p.mkv")
		if err := os.Symlink("/etc/hosts", evilLink); err != nil {
			t.Fatalf("symlink /etc/hosts: %v", err)
		}

		_, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-evil-hosts",
			Title:      "Arrival.2016.1080p",
			SourcePath: evilLink,
			MovieID:    env.movie.ID,
		})
		if !errors.Is(err, importer.ErrPathOutsideAllowedRoot) && !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected containment rejection for /etc/hosts symlink, got %v", err)
		}

		// Also test symlink inside torrent folder pointing to an outside valid video file.
		dlDir2 := filepath.Join(env.downloadDir, "evil_torrent_video")
		if err := os.MkdirAll(dlDir2, 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		evilVidLink := filepath.Join(dlDir2, "Arrival.2016.1080p.mkv")
		if err := os.Symlink(outsideVideo, evilVidLink); err != nil {
			t.Fatalf("symlink outsideVideo: %v", err)
		}

		_, err = imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-evil-video",
			Title:      "Arrival.2016.1080p",
			SourcePath: dlDir2,
			MovieID:    env.movie.ID,
		})
		if !errors.Is(err, importer.ErrPathOutsideAllowedRoot) && !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected containment rejection for outside video symlink in torrent dir, got %v", err)
		}
	})

	t.Run("symlink_inside_movie_root_escaping_root_rejected", func(t *testing.T) {
		validSrc := filepath.Join(env.downloadDir, "valid_src.mkv")
		generateTestVideo(t, validSrc, 3, oldTime)

		escapeDir := filepath.Join(env.rootDir, "escaped_movie")
		if err := os.Symlink(outsideDir, escapeDir); err != nil {
			t.Fatalf("symlink escapeDir: %v", err)
		}

		nowStr := env.now.Format(time.RFC3339Nano)
		badMovie, err := env.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID:              999001,
			Title:               "Escaped Movie",
			Year:                2025,
			Status:              string(domain.MovieStatusReleased),
			MinimumAvailability: string(domain.MovieStatusReleased),
			Monitored:           1,
			Path:                escapeDir,
			RootFolderPath:      env.rootDir,
			QualityProfileID:    env.movie.QualityProfileID,
			OriginalLanguageID:  int64(domain.LanguageEnglish.ID),
			GenresJson:          "[]",
			RatingsJson:         "{}",
			ImagesJson:          "[]",
			AddedAt:             nowStr,
		})
		if err != nil {
			t.Fatalf("CreateMovie: %v", err)
		}

		_, err = imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-root-escape",
			Title:      "Escaped.Movie.2025.1080p.mkv",
			SourcePath: validSrc,
			MovieID:    badMovie.ID,
		})
		if !errors.Is(err, importer.ErrPathOutsideAllowedRoot) && !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected containment rejection for symlinked movie folder escaping root, got %v", err)
		}
		// Ensure nothing was written into outsideDir.
		entries, err := os.ReadDir(outsideDir)
		if err != nil {
			t.Fatalf("ReadDir outsideDir: %v", err)
		}
		if len(entries) != 1 {
			t.Fatalf("expected outsideDir untouched (1 file), got %d entries", len(entries))
		}
	})

	t.Run("dotdot_traversal_in_paths_rejected", func(t *testing.T) {
		rawTraversal := env.rootDir + string(filepath.Separator) + ".." + string(filepath.Separator) + "etc" + string(filepath.Separator) + "passwd"
		if _, err := importer.EnsureContained(env.rootDir, rawTraversal); !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for raw .. in target, got %v", err)
		}
		if _, err := importer.EnsureContained(env.rootDir, filepath.Join(env.rootDir, "..", "etc", "passwd")); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
			t.Fatalf("expected ErrPathOutsideAllowedRoot for cleaned outside target, got %v", err)
		}

		_, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-dotdot",
			Title:      "Arrival.2016.1080p",
			SourcePath: env.downloadDir + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside.mkv",
			MovieID:    env.movie.ID,
		})
		if !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for .. in SourcePath, got %v", err)
		}
	})
}

func TestRescanMovie(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTestImporter(env)

	// Seed:
	// 1. A vanished DB movie_files row (not on disk).
	// 2. An existing DB movie_files row with NULL media_info_json (lazy probe).
	// 3. A brand-new video file on disk not yet in DB.
	existingOnDisk := filepath.Join(env.movie.Path, "Arrival (2016) WEBDL-1080p.mkv")
	newOnDisk := filepath.Join(env.movie.Path, "Arrival (2016) Bluray-1080p.mkv")
	generateTestVideo(t, existingOnDisk, 2, oldTime)
	generateTestVideo(t, newOnDisk, 3, oldTime)

	nowStr := env.now.Format(time.RFC3339Nano)
	vanishedRow, err := env.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       env.movie.ID,
		RelativePath:  "Arrival (2016) HDTV-720p.mkv",
		Path:          filepath.Join(env.movie.Path, "Arrival (2016) HDTV-720p.mkv"),
		Size:          1234,
		DateAdded:     nowStr,
		QualityJson:   "{}",
		LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateMovieFile vanished: %v", err)
	}

	lazyRow, err := env.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       env.movie.ID,
		RelativePath:  "Arrival (2016) WEBDL-1080p.mkv",
		Path:          existingOnDisk,
		Size:          0,
		DateAdded:     nowStr,
		QualityJson:   "{}",
		LanguagesJson: "[]",
		MediaInfoJson: sql.NullString{Valid: false},
	})
	if err != nil {
		t.Fatalf("CreateMovieFile lazy: %v", err)
	}

	res, err := imp.RescanMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("RescanMovie failed: %v", err)
	}

	if len(res.Removed) != 1 || res.Removed[0] != vanishedRow.ID {
		t.Fatalf("Removed = %v, want [%d]", res.Removed, vanishedRow.ID)
	}
	if len(res.Updated) != 1 || res.Updated[0].ID != lazyRow.ID || res.Updated[0].MediaInfo == nil {
		t.Fatalf("Updated = %+v, want lazyRow %d with populated MediaInfo", res.Updated, lazyRow.ID)
	}
	if len(res.Added) != 1 || res.Added[0].MediaInfo == nil || filepath.Base(res.Added[0].Path) != "Arrival (2016) Bluray-1080p.mkv" {
		t.Fatalf("Added = %+v, want discovered Bluray-1080p with MediaInfo", res.Added)
	}

	allRows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie: %v", err)
	}
	if len(allRows) != 2 {
		t.Fatalf("expected 2 movie_files rows after rescan, got %d", len(allRows))
	}
	for _, r := range allRows {
		if !r.MediaInfoJson.Valid || r.MediaInfoJson.String == "" {
			t.Fatalf("expected non-empty media_info_json on row %d", r.ID)
		}
	}
}

// A series root registered inside the movie's folder is not the movie's:
// a rescan neither catalogues the episodes there as movie files nor drops
// a row whose file is there, while the movie's own video beside it is
// found. On a filesystem that ignores case, a row that spells its file in
// another case than the folder does is left alone too.
func TestRescanMovieLeavesASeriesRootInsideItsFolderAlone(t *testing.T) {
	for _, otherCase := range []bool{false, true} {
		t.Run(fmt.Sprintf("otherCase=%v", otherCase), func(t *testing.T) { rescanLeavesASeriesRootAlone(t, otherCase) })
	}
}

func rescanLeavesASeriesRootAlone(t *testing.T, otherCase bool) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	imp := newTestImporter(env)
	nowStr := env.now.Format(time.RFC3339Nano)

	tvRoot := filepath.Join(env.movie.Path, "TV")
	if _, err := env.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: tvRoot, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: nowStr, UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolderWithMediaType: %v", err)
	}
	own := filepath.Join(env.movie.Path, "Arrival (2016) Bluray-1080p.mkv")
	episode := filepath.Join(tvRoot, "Show", "Show S01E01.mkv")
	listed := filepath.Join(tvRoot, "Show", "Show S01E02.mkv")
	for _, p := range []string{own, episode, listed} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		generateTestVideo(t, p, 2, oldTime)
	}
	if otherCase {
		spelled := filepath.Join(env.movie.Path, "tv", "show", "show s01e02.mkv")
		if _, err := os.Stat(spelled); err != nil {
			t.Skip("the filesystem is case-sensitive")
		}
		listed = spelled
	}
	rel, err := filepath.Rel(env.movie.Path, listed)
	if err != nil {
		t.Fatal(err)
	}
	row, err := env.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: env.movie.ID, RelativePath: filepath.ToSlash(rel), Path: listed, Size: 1234,
		DateAdded: nowStr, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	res, err := imp.RescanMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("RescanMovie: %v", err)
	}
	if len(res.Added) != 1 || filepath.Base(res.Added[0].Path) != filepath.Base(own) || len(res.Removed) != 0 || len(res.Updated) != 0 {
		t.Fatalf("rescan = added %+v, removed %v, updated %+v; want only %s added", res.Added, res.Removed, res.Updated, own)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("movie files = %+v, want the row in the series root and %s", rows, own)
	}
	for _, r := range rows {
		if r.ID == row.ID && (r.Path != listed || r.Size != 1234 || r.MediaInfoJson.Valid) {
			t.Fatalf("row in the series root = %+v, want it unchanged", r)
		}
	}
}

var errSimulatedPostTransferProbe = errors.New("simulated post-transfer probe failure")

type failOnPathProber struct {
	inner    mediainfo.Prober
	failPath string
	hits     int
}

func (p *failOnPathProber) Probe(ctx context.Context, filePath string) (*domain.MediaInfo, error) {
	if filepath.Clean(filePath) == filepath.Clean(p.failPath) {
		p.hits++
		return nil, errSimulatedPostTransferProbe
	}
	return p.inner.Probe(ctx, filePath)
}

func TestMoveEXDEVFallbackPreservesSourceOnFailureAndRemovesOnCommit(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcFile := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-EXDEV.mkv")
	generateTestVideo(t, srcFile, 3, oldTime)
	origBytes, err := os.ReadFile(srcFile)
	if err != nil {
		t.Fatalf("ReadFile src: %v", err)
	}

	expectedDest := filepath.Join(mustEvalPath(t, env.movie.Path), "Arrival (2016) WEBDL-1080p.mkv")

	// Part A: Post-transfer probe failure must preserve src and remove dest.
	namingCfg := organizer.NamingConfig{
		RenameMovies:             true,
		ReplaceIllegalCharacters: true,
		ColonReplacementFormat:   organizer.ColonReplacementSmart,
		MovieFolderFormat:        "{Movie Title} ({Release Year})",
		StandardMovieFormat:      "{Movie Title} ({Release Year}) {Quality Full}",
	}
	probeFailer := &failOnPathProber{inner: mediainfo.NewFFProbe(), failPath: expectedDest}
	impProbeFail := importer.New(
		env.store,
		probeFailer,
		organizer.NewBuilder(namingCfg),
		importer.Config{
			HardlinkEnabled:     false,
			RecycleBinPath:      env.recycleDir,
			ReadinessAge:        10 * time.Second,
			SampleMinDuration:   1 * time.Second,
			AllowedDownloadDirs: []string{env.downloadDir},
			NamingConfig:        namingCfg,
			Clock:               func() time.Time { return env.now },
			FS:                  hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), nil),
		},
	)
	if _, err := impProbeFail.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-exdev-probe-fail",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-EXDEV",
		SourcePath:   srcFile,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		CanMoveFiles: true,
		TransferMode: importer.TransferModeMove,
	}); !errors.Is(err, errSimulatedPostTransferProbe) {
		t.Fatalf("expected injected post-transfer probe error (%v), got: %v", errSimulatedPostTransferProbe, err)
	}
	if probeFailer.hits != 1 {
		t.Fatalf("expected post-transfer probe hook to be reached once, got %d hits", probeFailer.hits)
	}
	if gotBytes, rerr := os.ReadFile(srcFile); rerr != nil || !bytes.Equal(gotBytes, origBytes) {
		t.Fatalf("expected source contents preserved verbatim after probe failure: err=%v len=%d want=%d", rerr, len(gotBytes), len(origBytes))
	}
	if _, serr := os.Stat(expectedDest); !os.IsNotExist(serr) {
		t.Fatalf("expected destination rolled back after probe failure, stat err=%v", serr)
	}

	// Part B: DB commit failure must preserve src and remove dest.
	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_history_exdev BEFORE INSERT ON history
		BEGIN
			SELECT RAISE(ABORT, 'simulated db commit failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.HardlinkEnabled = false
		cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), nil)
	})
	if _, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-exdev-db-fail",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-EXDEV",
		SourcePath:   srcFile,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		CanMoveFiles: true,
		TransferMode: importer.TransferModeMove,
	}); err == nil || !strings.Contains(err.Error(), "simulated db commit failure") {
		t.Fatalf("expected injected DB commit failure after EXDEV fallback move, got: %v", err)
	}
	if gotBytes, rerr := os.ReadFile(srcFile); rerr != nil || !bytes.Equal(gotBytes, origBytes) {
		t.Fatalf("expected source contents preserved verbatim after DB failure: err=%v len=%d want=%d", rerr, len(gotBytes), len(origBytes))
	}
	if _, serr := os.Stat(expectedDest); !os.IsNotExist(serr) {
		t.Fatalf("expected destination rolled back after DB failure, stat err=%v", serr)
	}

	// Part C: Successful commit removes source and leaves destination intact.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_history_exdev;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	res, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-exdev-ok",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-EXDEV",
		SourcePath:   srcFile,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		CanMoveFiles: true,
		TransferMode: importer.TransferModeMove,
	})
	if err != nil {
		t.Fatalf("EXDEV fallback move commit failed: %v", err)
	}
	if !res.Transfer.FallbackCopied {
		t.Fatalf("expected FallbackCopied=true, got %+v", res.Transfer)
	}
	if _, serr := os.Stat(srcFile); !os.IsNotExist(serr) {
		t.Fatalf("expected source removed after successful EXDEV move commit, stat err=%v", serr)
	}
	if gotBytes, rerr := os.ReadFile(res.DestinationPath); rerr != nil || !bytes.Equal(gotBytes, origBytes) {
		t.Fatalf("expected destination contents preserved verbatim at %q: err=%v len=%d want=%d", res.DestinationPath, rerr, len(gotBytes), len(origBytes))
	}
}

func TestSamePathUpgradePromotesBeforeCommitAndRollsBackOnDBFailure(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Import initial 1080p WEB-DL (2s video).
	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	oldSize := statSize(t, srcOld)

	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-same-old",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-OLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import failed: %v", err)
	}

	// Step 2: Same-path upgrade with DB failure must roll back destPath to old file.
	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, srcNew, 5, oldTime)
	newSize := statSize(t, srcNew)
	if newSize == oldSize {
		t.Fatalf("expected distinct sizes for old (%d) and new (%d)", oldSize, newSize)
	}

	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_history_samepath BEFORE INSERT ON history
		BEGIN
			SELECT RAISE(ABORT, 'simulated db commit failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	if _, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-same-dbfail",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	}); err == nil || !strings.Contains(err.Error(), "simulated db commit failure") {
		t.Fatalf("expected simulated db commit failure during same-path upgrade, got: %v", err)
	}
	if gotSize := statSize(t, resOld.DestinationPath); gotSize != oldSize {
		t.Fatalf("destPath size after DB rollback = %d, want original %d", gotSize, oldSize)
	}

	// Step 3: with a recycle bin that is not a directory the upgrade cannot
	// retire the old file, so it is refused before anything changes.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_history_samepath;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	badRecycle := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(badRecycle, []byte("block-mkdir"), 0o600); err != nil {
		t.Fatalf("write badRecycle: %v", err)
	}
	impBadRecycle := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = badRecycle
	})
	if _, err := impBadRecycle.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-same-disposefail",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	}); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("expected the upgrade to reject the recycle bin %q as a non-directory, got %v", badRecycle, err)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != resOld.MovieFile.ID {
		t.Fatalf("refused upgrade changed the movie row: rows=%+v, err=%v", rows, err)
	}
	if gotSize := statSize(t, resOld.DestinationPath); gotSize != oldSize {
		t.Fatalf("refused upgrade changed the movie on disk: size=%d, want %d", gotSize, oldSize)
	}

	// With a working recycle bin the upgrade replaces the file in place.
	bin := filepath.Join(t.TempDir(), "recycle")
	impRecycle := newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = bin })
	resUpgrade, err := impRecycle.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-same-recycle",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if resUpgrade.DestinationPath != resOld.DestinationPath || statSize(t, resOld.DestinationPath) != newSize {
		t.Fatalf("expected the new file at %q, got %+v", resOld.DestinationPath, resUpgrade)
	}
	if len(resUpgrade.RecycledFiles) != 1 || statSize(t, resUpgrade.RecycledFiles[0]) != oldSize {
		t.Fatalf("expected the old file in the recycle bin, got %v", resUpgrade.RecycledFiles)
	}
}

func statSize(t *testing.T, p string) int64 {
	t.Helper()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat %q: %v", p, err)
	}
	return info.Size()
}

func TestMovieImportMoveReportsSourceCleanupFailureAfterCommit(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcFile := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-RO.mkv")
	generateTestVideo(t, srcFile, 2, oldTime)
	resolvedSrcFile := mustEvalPath(t, srcFile)
	unlinkErr := errors.New("injected movie source unlink failure")

	impEXDEV := newTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), func(op, from, _ string) error {
			if op == "remove" && filepath.Base(from) == filepath.Base(srcFile) {
				return unlinkErr
			}
			return nil
		})
	})

	req := importer.ImportRequest{
		Title:        "Arrival.2016.1080p.WEB-DL.x264-RO",
		SourcePath:   srcFile,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		CanMoveFiles: true,
		TransferMode: importer.TransferModeMove,
	}
	res, err := impEXDEV.ImportDownload(ctx, req)
	if !errors.Is(err, unlinkErr) {
		t.Fatalf("expected injected source cleanup error, got %v", err)
	}
	if res == nil || res.MovieFile.ID == 0 || res.DestinationPath == "" {
		t.Fatalf("expected committed MovieFile in result despite source cleanup failure, got %+v", res)
	}
	if _, serr := os.Stat(res.DestinationPath); serr != nil {
		t.Fatalf("expected committed destination file preserved at %q: %v", res.DestinationPath, serr)
	}
	if pending, err := importer.MovieCleanupPending(ctx, env.store, env.movie.ID); err != nil || !pending {
		t.Fatalf("source removal not left pending: %v %v", pending, err)
	}
	// The source waits in its hold, holding the committed bytes.
	open, err := env.store.ReadQueries().ListOpenFileOpsForMedia(ctx, sqlc.ListOpenFileOpsForMediaParams{MediaType: "movie", MediaID: env.movie.ID})
	if err != nil {
		t.Fatal(err)
	}
	var held string
	for _, op := range open {
		if op.Kind == string(fsjournal.KindRemoveSource) {
			held = op.HoldPath
		}
	}
	if held == "" {
		t.Fatalf("open ops = %+v; want the pending source removal with its hold", open)
	}
	if !bytes.Equal(readFile(t, held), readFile(t, res.DestinationPath)) {
		t.Fatal("the held source does not hold the committed bytes")
	}

	// A retry while the removal still fails stays blocked with it pending.
	req.TrackedDownload = res.TrackedDownload
	blocked, err := impEXDEV.ImportDownload(ctx, req)
	if !errors.Is(err, unlinkErr) || blocked == nil || blocked.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("retry with the removal still failing = %+v, %v; want it blocked on the injected error", blocked, err)
	}
	if pending, err := importer.MovieCleanupPending(ctx, env.store, env.movie.ID); err != nil || !pending {
		t.Fatalf("source removal not left pending by the failing retry: %v %v", pending, err)
	}

	// The retry finishes the removal and reports the committed file.
	req.TrackedDownload = blocked.TrackedDownload
	retry, err := newTestImporter(env).ImportDownload(ctx, req)
	if err != nil || retry == nil || !retry.AlreadyImported || retry.MovieFile.ID != res.MovieFile.ID {
		t.Fatalf("retry should return the committed file: %+v, %v", retry, err)
	}
	if retry.TrackedDownload.State != domain.TrackedDownloadStateImported {
		t.Fatalf("retry state = %s, want imported", retry.TrackedDownload.State)
	}
	if _, err := os.Lstat(resolvedSrcFile); !os.IsNotExist(err) {
		t.Fatalf("retry did not finish removing the moved source: %v", err)
	}
	for _, p := range []string{held, filepath.Dir(held)} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("retry left the hold %q: %v", p, err)
		}
	}
	if pending, err := importer.MovieCleanupPending(ctx, env.store, env.movie.ID); err != nil || pending {
		t.Fatalf("source removal still pending after retry: %v %v", pending, err)
	}
}

func TestMovieSamePathUpgradeRefusesDirectoryAtDestination(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Index the old file so the journal plans to retire it during the same-path upgrade.
	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-DIRTEST-OLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-dir-dest-old",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-DIRTEST-OLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}

	expectedDest := resOld.DestinationPath
	if err := os.Remove(expectedDest); err != nil {
		t.Fatalf("remove indexed file before planting directory: %v", err)
	}
	if err := os.MkdirAll(expectedDest, 0o750); err != nil {
		t.Fatalf("mkdir expectedDest: %v", err)
	}
	marker := filepath.Join(expectedDest, "keep.txt")
	if err := os.WriteFile(marker, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-DIRTEST-NEW.mkv")
	generateTestVideo(t, srcNew, 3, oldTime)
	_, err = imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-dir-dest-new",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-DIRTEST-NEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err == nil {
		t.Fatalf("expected error when same-path upgrade destination is a directory")
	}
	if !strings.Contains(err.Error(), "is not a regular file") {
		t.Fatalf("expected a refusal to retire the directory at the destination, got: %v", err)
	}
	info, lerr := os.Lstat(expectedDest)
	if lerr != nil || !info.IsDir() {
		t.Fatalf("expected directory at %q preserved untouched, info=%v err=%v", expectedDest, info, lerr)
	}
	if got, rerr := os.ReadFile(marker); rerr != nil || string(got) != "precious" {
		t.Fatalf("expected directory contents untouched: err=%v got=%q", rerr, string(got))
	}
	entries, err := os.ReadDir(filepath.Dir(expectedDest))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if fsjournal.IsHoldDir(entry.Name()) || strings.HasSuffix(entry.Name(), importer.BackupFileSuffix) {
			t.Fatalf("unexpected journal hold or backup created for directory destination: %q", entry.Name())
		}
	}
}

func TestImportDownloadRetryCopyPreservesSourceOnMoveRetry(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.HardlinkEnabled = false
	})

	srcPath := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, srcPath, 3, env.now.Add(-2*time.Minute))

	// Initial import copies a seeding torrent (CanMoveFiles=false, needsSourceCleanup=false).
	res1, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-copy-seed-retry",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-GRP",
		SourcePath:   srcPath,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolTorrent,
		CanMoveFiles: false,
	})
	if err != nil {
		t.Fatalf("initial copy ImportDownload failed: %v", err)
	}
	if res1.AlreadyImported {
		t.Fatalf("expected initial import AlreadyImported=false")
	}
	if _, err := os.Lstat(srcPath); err != nil {
		t.Fatalf("expected seeding source file to remain after copy import: %v", err)
	}

	// Retry with same DownloadID when Move is requested (e.g. CanMoveFiles later flipped true):
	// must remain idempotent AND preserve the copied/seeding source file.
	res2, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-copy-seed-retry",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-GRP",
		SourcePath:   srcPath,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolTorrent,
		TransferMode: importer.TransferModeMove,
		CanMoveFiles: true,
	})
	if err != nil {
		t.Fatalf("retry ImportDownload failed: %v", err)
	}
	if !res2.AlreadyImported {
		t.Fatalf("expected retry AlreadyImported=true")
	}
	if _, err := os.Lstat(srcPath); err != nil {
		t.Fatalf("expected seeding source file %q preserved on Move retry, err=%v", srcPath, err)
	}
}

func TestMovieImportRejectsSymlinkAtIndexedDestination(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-SYMOLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-sym-dest-old",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-SYMOLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}

	// Replace the indexed movie destination with an in-root symlink pointing to another movie file.
	otherDir := filepath.Join(mustEvalPath(t, env.rootDir), "Other Movie (2020)")
	if err := os.MkdirAll(otherDir, 0o750); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(otherDir, "Other Movie (2020) WEBDL-1080p.mkv")
	sentinel := []byte("do-not-touch-symlink-target-movie")
	if err := os.WriteFile(targetFile, sentinel, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(resOld.DestinationPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetFile, resOld.DestinationPath); err != nil {
		t.Fatal(err)
	}

	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-SYMNEW.mkv")
	generateTestVideo(t, srcNew, 3, oldTime)
	_, err = imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-sym-dest-new",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-SYMNEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal for symlink destination, got: %v", err)
	}

	gotTarget, rerr := os.ReadFile(targetFile)
	if rerr != nil || !bytes.Equal(gotTarget, sentinel) {
		t.Fatalf("symlink target was modified: err=%v got=%q", rerr, string(gotTarget))
	}
	if info, lerr := os.Lstat(resOld.DestinationPath); lerr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected destination symlink left untouched, info=%v err=%v", info, lerr)
	}
	for _, dir := range []string{otherDir, filepath.Dir(resOld.DestinationPath)} {
		entries, derr := os.ReadDir(dir)
		if derr != nil {
			t.Fatal(derr)
		}
		for _, entry := range entries {
			if fsjournal.IsHoldDir(entry.Name()) || strings.HasSuffix(entry.Name(), importer.BackupFileSuffix) {
				t.Fatalf("unexpected journal hold or backup %q created in %q", entry.Name(), dir)
			}
		}
	}
}

func TestRescanMovieWaitsForActiveSamePathUpgradeAcrossInstances(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)

	oldTime := env.now.Add(-1 * time.Minute)
	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	origSize := statSize(t, srcOld)

	impInit := newTestImporter(env)
	resOld, err := impInit.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-movie-race-old",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-OLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	destPath := resOld.DestinationPath

	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, srcNew, 5, oldTime)
	newSize := statSize(t, srcNew)
	if newSize == origSize {
		t.Fatalf("test setup requires distinct replacement size (%d)", newSize)
	}
	wantBytes, err := os.ReadFile(srcNew)
	if err != nil {
		t.Fatal(err)
	}

	promotedCh := make(chan struct{})
	releasePromoteCh := make(chan struct{})
	resolvedNew := mustEvalPath(t, srcNew)
	var pauseOnce sync.Once
	impUpgrade := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
		cfg.FS = hookfs.New(func(op, from, to string) error {
			if filepath.Clean(to) != filepath.Clean(destPath) {
				return nil
			}
			switch {
			case op == "link" && from == resolvedNew:
				// The new file is copied, so the pause is at one known
				// publication whatever the filesystem supports.
				return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EXDEV}
			case (op == "rename" || op == "link") && strings.HasSuffix(from, fsjournal.TempFileSuffix):
				pauseOnce.Do(func() {
					close(promotedCh)
					<-releasePromoteCh
				})
			}
			return nil
		})
	})
	// Separate importer instance sharing the same store, matching scheduler-created importers.
	impRescan := newTestImporter(env)

	type importOutcome struct {
		res *importer.ImportResult
		err error
	}
	importDone := make(chan importOutcome, 1)
	go func() {
		res, ierr := impUpgrade.ImportDownload(ctx, importer.ImportRequest{
			DownloadID:   "dl-movie-race-new",
			Title:        "Arrival.2016.1080p.WEB-DL.x264-NEW",
			SourcePath:   srcNew,
			MovieID:      env.movie.ID,
			Protocol:     domain.ProtocolUsenet,
			CanMoveFiles: true,
			TransferMode: importer.TransferModeMove,
		})
		importDone <- importOutcome{res: res, err: ierr}
	}()

	select {
	case <-promotedCh:
	case <-time.After(10 * time.Second):
		close(releasePromoteCh)
		t.Fatalf("timed out waiting for movie upgrade promotion boundary")
	}

	// The upgrade is paused with the old file moved aside and the staged
	// copy of the new one about to be published in its place.
	if _, err := os.Lstat(destPath); !os.IsNotExist(err) {
		close(releasePromoteCh)
		t.Fatalf("expected the old file moved aside at the pause: %v", err)
	}

	type rescanOutcome struct {
		res *importer.RescanResult
		err error
	}
	rescanDone := make(chan rescanOutcome, 1)
	go func() {
		res, rerr := impRescan.RescanMovie(ctx, env.movie.ID)
		rescanDone <- rescanOutcome{res: res, err: rerr}
	}()

	// Deterministically wait until RescanMovie is queued on the shared per-movie lock.
	waitCtx, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	if err := fsjournal.WaitForContention(waitCtx, env.store, fsjournal.Movie(env.movie.ID)); err != nil {
		close(releasePromoteCh)
		t.Fatalf("timed out waiting for RescanMovie to contend on per-movie lock: %v", err)
	}
	select {
	case out := <-rescanDone:
		close(releasePromoteCh)
		t.Fatalf("RescanMovie completed before active upgrade released lock: res=%+v err=%v", out.res, out.err)
	default:
	}
	if rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID); err != nil || len(rows) != 1 || rows[0].ID != resOld.MovieFile.ID {
		close(releasePromoteCh)
		t.Fatalf("RescanMovie changed the catalog while the upgrade was paused: rows=%+v err=%v", rows, err)
	}

	close(releasePromoteCh)

	var impOut importOutcome
	select {
	case impOut = <-importDone:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for movie upgrade to finish")
	}
	if impOut.err != nil {
		t.Fatalf("upgrade ImportDownload failed: %v", impOut.err)
	}

	var rescanOut rescanOutcome
	select {
	case rescanOut = <-rescanDone:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for RescanMovie to finish after lock release")
	}
	if rescanOut.err != nil {
		t.Fatalf("RescanMovie failed: %v", rescanOut.err)
	}
	if len(rescanOut.res.Removed) != 0 || len(rescanOut.res.Added) != 0 || len(rescanOut.res.Updated) != 0 {
		t.Fatalf("expected clean RescanMovie after upgrade commit, got %+v", rescanOut.res)
	}

	gotBytes, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read final destPath: %v", err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("committed replacement content did not survive: got %d bytes, want %d bytes", len(gotBytes), len(wantBytes))
	}
	if _, err := os.Stat(srcNew); !os.IsNotExist(err) {
		t.Fatalf("expected move source %q removed after upgrade, err=%v", srcNew, err)
	}

	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].Size != newSize {
		t.Fatalf("expected single committed movie_file with size %d, got rows=%+v err=%v", newSize, rows, err)
	}
}

func TestMovieRetryDoesNotInferSourceDeletionForLegacyHistoryRow(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcPath := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-LEGACY.mkv")
	generateTestVideo(t, srcPath, 2, oldTime)

	imp := newTestImporter(env)
	res1, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-legacy-copy",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-LEGACY",
		SourcePath:   srcPath,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolTorrent,
		TransferMode: importer.TransferModeCopy,
		CanMoveFiles: false,
	})
	if err != nil {
		t.Fatalf("initial copy import: %v", err)
	}

	// Simulate a pre-upgrade legacy history row containing only droppedPath and importedPath.
	legacyJSON, err := json.Marshal(map[string]string{
		"droppedPath":  mustEvalPath(t, srcPath),
		"importedPath": res1.DestinationPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriterDB().ExecContext(ctx,
		`UPDATE history SET data_json = ? WHERE download_id = ?`,
		string(legacyJSON), "dl-legacy-copy",
	); err != nil {
		t.Fatalf("update legacy history row: %v", err)
	}
	// Only the legacy history row is left: no journal receipt.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DELETE FROM file_ops`); err != nil {
		t.Fatal(err)
	}
	// The download at the source path is now another video, so the retry
	// can only match the library by importing it.
	if err := os.Remove(srcPath); err != nil {
		t.Fatal(err)
	}
	generateTestVideo(t, srcPath, 4, oldTime)
	wantBytes, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(wantBytes, readFile(t, res1.DestinationPath)) {
		t.Fatal("test setup: the new download holds the legacy copy's bytes")
	}

	res2, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-legacy-copy",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-LEGACY",
		SourcePath:   srcPath,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolTorrent,
		TransferMode: importer.TransferModeMove,
		CanMoveFiles: true,
	})
	if err != nil {
		t.Fatalf("legacy retry failed: %v", err)
	}
	// History proves nothing: the retry imports the source again, and its
	// bytes survive in the library whatever the move does to the source.
	if res2.AlreadyImported {
		t.Fatal("legacy history was taken as proof of an import")
	}
	got, err := os.ReadFile(res2.DestinationPath)
	if err != nil || !bytes.Equal(got, wantBytes) {
		t.Fatalf("the source's bytes are not in the library: %v", err)
	}
}

func TestMovieRetryRequiresDownloadRootContainmentForSourceCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	roDir := filepath.Join(env.downloadDir, "ro-contain-retry")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

	srcFile := filepath.Join(roDir, "Arrival.2016.1080p.WEB-DL.x264-CONTAIN.mkv")
	generateTestVideo(t, srcFile, 2, oldTime)
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}

	impWithRoot := newTestImporter(env)

	req := importer.ImportRequest{
		DownloadID:   "dl-contain-retry",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-CONTAIN",
		SourcePath:   srcFile,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		CanMoveFiles: true,
		TransferMode: importer.TransferModeMove,
	}
	res1, err1 := impWithRoot.ImportDownload(ctx, req)
	if err1 == nil {
		t.Fatalf("expected attempt 1 to fail removing source in read-only dir")
	}

	// Make directory writable so removal would succeed if containment were bypassed.
	if err := os.Chmod(roDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Retry with NO AllowedDownloadDirs configured on importer or request: MUST fail containment and keep source.
	impNoRoots := newTestImporter(env, func(cfg *importer.Config) {
		cfg.AllowedDownloadDirs = nil
	})
	req.TrackedDownload = res1.TrackedDownload
	res2, err2 := impNoRoots.ImportDownload(ctx, req)
	if err2 == nil {
		t.Fatalf("expected containment error when AllowedDownloadDirs is empty on retry")
	}
	if !errors.Is(err2, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("expected ErrPathOutsideAllowedRoot without AllowedDownloadDirs, got: %v", err2)
	}
	if res2 == nil || res2.TrackedDownload == nil || res2.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("expected TrackedDownloadStateImportBlocked, got %+v", res2)
	}
	if _, serr := os.Lstat(srcFile); serr != nil {
		t.Fatalf("expected source file NOT deleted when AllowedDownloadDirs is empty: %v", serr)
	}

	// Retry with AllowedDownloadDirs restored: cleanup completes cleanly.
	req.TrackedDownload = res2.TrackedDownload
	req.AllowedDownloadDirs = []string{env.downloadDir}
	res3, err3 := impNoRoots.ImportDownload(ctx, req)
	if err3 != nil {
		t.Fatalf("expected retry with AllowedDownloadDirs to succeed, got: %v", err3)
	}
	if !res3.AlreadyImported || res3.TrackedDownload.State != domain.TrackedDownloadStateImported {
		t.Fatalf("expected AlreadyImported + Imported, got %+v", res3)
	}
	if _, serr := os.Lstat(srcFile); !os.IsNotExist(serr) {
		t.Fatalf("expected source removed once AllowedDownloadDirs provided, err=%v", serr)
	}
}

func TestMovieRetryDoesNotReplayCompletedCleanupOnReusedPaths(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()

	t.Run("reused source path after completed EXDEV move is preserved", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		srcFile := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-REUSE-SRC.mkv")
		generateTestVideo(t, srcFile, 2, oldTime)
		imp := newTestImporter(env, func(cfg *importer.Config) {
			cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), nil)
		})

		req := importer.ImportRequest{
			DownloadID:   "dl-reuse-src",
			Title:        "Arrival.2016.1080p.WEB-DL.x264-REUSE-SRC",
			SourcePath:   srcFile,
			MovieID:      env.movie.ID,
			Protocol:     domain.ProtocolUsenet,
			CanMoveFiles: true,
			TransferMode: importer.TransferModeMove,
		}
		if _, err := imp.ImportDownload(ctx, req); err != nil {
			t.Fatalf("initial EXDEV move import: %v", err)
		}
		if _, serr := os.Lstat(srcFile); !os.IsNotExist(serr) {
			t.Fatalf("expected original source removed after move, err=%v", serr)
		}

		// A brand-new download reuses the exact same path.
		newContent := []byte("brand-new-download-at-reused-path")
		if err := os.WriteFile(srcFile, newContent, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(srcFile, env.now, env.now); err != nil {
			t.Fatal(err)
		}

		// It is a new download, not the imported one: it is judged on its
		// own (here too fresh to import) and never removed as the old source.
		resRetry, err := imp.ImportDownload(ctx, req)
		if !errors.Is(err, importer.ErrDownloadNotReady) || resRetry.AlreadyImported {
			t.Fatalf("a new file at the reused path was taken for the imported one: %+v %v", resRetry, err)
		}
		got, rerr := os.ReadFile(srcFile)
		if rerr != nil || !bytes.Equal(got, newContent) {
			t.Fatalf("reused source path was clobbered/deleted on retry: err=%v got=%q", rerr, string(got))
		}

		// Once ready, the new download at the same path and ID imports.
		if err := os.Remove(srcFile); err != nil {
			t.Fatal(err)
		}
		generateTestVideo(t, srcFile, 4, oldTime)
		readyBytes := readFile(t, srcFile)
		resReady, err := imp.ImportDownload(ctx, req)
		if err != nil || resReady.AlreadyImported {
			t.Fatalf("ready download at the reused path = %+v, %v; want a fresh import", resReady, err)
		}
		if !bytes.Equal(readFile(t, resReady.DestinationPath), readyBytes) {
			t.Fatal("the library does not hold the new download's bytes")
		}
	})

	t.Run("reused replaced movie path after completed different-path upgrade is preserved", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		imp := newTestImporter(env)

		src720 := filepath.Join(env.downloadDir, "Arrival.2016.720p.WEB-DL.x264-REUSE720.mkv")
		generateTestVideo(t, src720, 2, oldTime)
		resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-reuse-old720",
			Title:      "Arrival.2016.720p.WEB-DL.x264-REUSE720",
			SourcePath: src720,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatalf("initial 720p import: %v", err)
		}

		src1080 := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-REUSE1080.mkv")
		generateTestVideo(t, src1080, 3, oldTime)
		upgradeReq := importer.ImportRequest{
			DownloadID: "dl-reuse-up1080",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-REUSE1080",
			SourcePath: src1080,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		}
		resUp, err := imp.ImportDownload(ctx, upgradeReq)
		if err != nil {
			t.Fatalf("upgrade 1080p import: %v", err)
		}
		if resUp.DestinationPath == resOld.DestinationPath {
			t.Fatalf("expected different destination paths for 720p and 1080p")
		}
		if _, serr := os.Lstat(resOld.DestinationPath); !os.IsNotExist(serr) {
			t.Fatalf("expected replaced 720p file disposed, err=%v", serr)
		}

		// Recreate a new file at the old replaced path.
		recreated := []byte("recreated-file-at-old-movie-path")
		if err := os.WriteFile(resOld.DestinationPath, recreated, 0o644); err != nil {
			t.Fatal(err)
		}

		resRetry, err := imp.ImportDownload(ctx, upgradeReq)
		if err != nil {
			t.Fatalf("retry of completed upgrade failed: %v", err)
		}
		if !resRetry.AlreadyImported {
			t.Fatalf("expected AlreadyImported=true")
		}
		got, rerr := os.ReadFile(resOld.DestinationPath)
		if rerr != nil || !bytes.Equal(got, recreated) {
			t.Fatalf("recreated file at old movie path was deleted on retry: err=%v got=%q", rerr, string(got))
		}
	})
}

func TestMovieRetryStaysBlockedWhenSourceCannotBeInspected(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	roDir := filepath.Join(env.downloadDir, "ro-lstat-fail")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

	srcFile := filepath.Join(roDir, "Arrival.2016.1080p.WEB-DL.x264-LSTAT.mkv")
	generateTestVideo(t, srcFile, 2, oldTime)
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}

	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = hookfs.CrossDevice(mustEvalPath(t, env.downloadDir), nil)
	})

	req := importer.ImportRequest{
		DownloadID:   "dl-lstat-err",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-LSTAT",
		SourcePath:   srcFile,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		CanMoveFiles: true,
		TransferMode: importer.TransferModeMove,
	}
	res1, err1 := imp.ImportDownload(ctx, req)
	if !errors.Is(err1, os.ErrPermission) {
		t.Fatalf("initial cleanup = %v, want permission error", err1)
	}
	if res1 == nil || res1.TrackedDownload == nil || res1.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("expected initial import to remain blocked on cleanup, got %+v", res1)
	}

	// Remove search permission so neither the source nor its cleanup hold can be inspected.
	if err := os.Chmod(roDir, 0o000); err != nil {
		t.Fatal(err)
	}

	req.TrackedDownload = res1.TrackedDownload
	res2, err2 := imp.ImportDownload(ctx, req)
	var pathErr *os.PathError
	if !errors.Is(err2, os.ErrPermission) || !errors.As(err2, &pathErr) || !strings.Contains(err2.Error(), filepath.Base(srcFile)) {
		t.Fatalf("retry cleanup = %v, want a permission error identifying source %q", err2, srcFile)
	}
	if res2 == nil || res2.TrackedDownload == nil || res2.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("expected TrackedDownloadStateImportBlocked, got %+v", res2)
	}

	// Restore permissions and verify retry removes the source file and succeeds.
	if err := os.Chmod(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	req.TrackedDownload = res2.TrackedDownload
	res3, err3 := imp.ImportDownload(ctx, req)
	if err3 != nil {
		t.Fatalf("expected retry after restoring permissions to succeed, got: %v", err3)
	}
	if !res3.AlreadyImported || res3.TrackedDownload.State != domain.TrackedDownloadStateImported {
		t.Fatalf("expected AlreadyImported + Imported, got %+v", res3)
	}
	if _, serr := os.Lstat(srcFile); !os.IsNotExist(serr) {
		t.Fatalf("expected source file removed after restoring permissions, err=%v", serr)
	}
}

func TestMovieInitialDisposalConfinedToMovieDir(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	siblingDir := filepath.Join(env.rootDir, "Sibling Movie (2000)")
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(siblingDir, "Sibling Movie (2000).mkv")
	if err := os.WriteFile(siblingFile, []byte("sibling-movie-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Insert a malicious relative-only movie_files row escaping env.movie.Path into siblingDir.
	if _, err := env.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:      env.movie.ID,
		RelativePath: filepath.Join("..", "Sibling Movie (2000)", "Sibling Movie (2000).mkv"),
		Path:         "",
		Size:         19,
		DateAdded:    env.now.Format(time.RFC3339Nano),
		QualityJson:  `{"quality":{"id":4,"name":"HDTV-720p","source":"tv","resolution":720},"revision":{"version":1,"real":0}}`,
	}); err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	src := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-CONFINED.mkv")
	generateTestVideo(t, src, 3, oldTime)

	imp := newTestImporter(env)
	_, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-movie-confined-disposal",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-CONFINED",
		SourcePath: src,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err == nil || !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal rejecting escaping movie relative_path, got: %v", err)
	}

	got, rerr := os.ReadFile(siblingFile)
	if rerr != nil {
		t.Fatalf("sibling movie file was deleted or recycled via escaping relative_path: %v", rerr)
	}
	if string(got) != "sibling-movie-bytes" {
		t.Fatalf("sibling movie file content altered: %q", string(got))
	}
	mfRows, ferr := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if ferr != nil {
		t.Fatal(ferr)
	}
	if len(mfRows) != 1 {
		t.Fatalf("expected original escaping movie_file row preserved on confinement rejection, got %d rows", len(mfRows))
	}
}

func TestMovieUpgradeRemovesSubtitlesOnlyOfAReplacedFileWithAnotherName(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		next     string
		keepSubs bool
		sameStem bool
		recycle  bool
	}{
		{"another name", "Arrival.2016.1080p.WEB-DL.x264-STEMB.mkv", false, false, false},
		{"same name, another container", "Arrival.2016.720p.WEB-DL.x264-STEMA.mp4", true, true, false},
		{"another name, recycled", "Arrival.2016.1080p.WEB-DL.x264-STEMB.mkv", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTestEnv(t)
			oldTime := env.now.Add(-1 * time.Minute)
			// Without a recycle bin the replaced file's subtitles are deleted
			// with it; a bin keeps them.
			bin := ""
			if tc.recycle {
				bin = env.recycleDir
			}
			imp := newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = bin })
			srcA := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-STEMA.mkv")
			generateTestVideo(t, srcA, 3, oldTime)
			resA, err := imp.ImportDownload(ctx, importer.ImportRequest{
				DownloadID: "dl-stem-a",
				Title:      "Arrival.2016.720p.WEB-DL.x264-STEMA",
				SourcePath: filepath.Dir(srcA),
				MovieID:    env.movie.ID,
				Protocol:   domain.ProtocolTorrent,
			})
			if err != nil {
				t.Fatalf("import A: %v", err)
			}
			sub := strings.TrimSuffix(resA.DestinationPath, filepath.Ext(resA.DestinationPath)) + ".en.srt"
			if err := os.WriteFile(sub, []byte("1\n00:00:01,000 --> 00:00:02,000\nhello\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			srcB := filepath.Join(env.downloadDir, "B", tc.next)
			generateTestVideo(t, srcB, 4, oldTime)
			resB, err := imp.ImportDownload(ctx, importer.ImportRequest{
				DownloadID: "dl-stem-b",
				Title:      strings.TrimSuffix(tc.next, filepath.Ext(tc.next)),
				SourcePath: filepath.Dir(srcB),
				MovieID:    env.movie.ID,
				Protocol:   domain.ProtocolTorrent,
			})
			if err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			if _, err := os.Lstat(resA.DestinationPath); !os.IsNotExist(err) {
				t.Fatalf("replaced file kept: %v", err)
			}
			sameStem := strings.TrimSuffix(resB.DestinationPath, filepath.Ext(resB.DestinationPath)) == strings.TrimSuffix(resA.DestinationPath, filepath.Ext(resA.DestinationPath))
			if sameStem != tc.sameStem {
				t.Fatalf("test setup: new file %q, old %q", resB.DestinationPath, resA.DestinationPath)
			}
			if tc.recycle && len(resB.RecycledFiles) != 1 {
				t.Fatalf("recycled = %v; want the replaced video in the bin", resB.RecycledFiles)
			}
			if _, err := os.Lstat(sub); (tc.keepSubs && err != nil) || (!tc.keepSubs && !os.IsNotExist(err)) {
				t.Fatalf("subtitle %q exists=%v, want %v; kept %+v", sub, err == nil, tc.keepSubs, resB.Kept)
			}
		})
	}
}

func TestRecycledUpgradeReportsTheReplacedLibraryPath(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	for _, samePath := range []bool{false, true} {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-time.Minute)
		bin := filepath.Join(t.TempDir(), "recycle")
		imp := newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = bin })
		first := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
		generateTestVideo(t, first, 2, oldTime)
		resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-old", Title: "Arrival.2016.720p.WEB-DL.x264-OLD",
			SourcePath: filepath.Dir(first), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatal(err)
		}
		title := "Arrival.2016.1080p.WEB-DL.x264-NEW"
		if samePath {
			title = "Arrival.2016.720p.WEB-DL.x264-NEW"
		}
		next := filepath.Join(env.downloadDir, "B", title+".mkv")
		generateTestVideo(t, next, 3, oldTime)
		res, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-new", Title: title,
			SourcePath: filepath.Dir(next), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatal(err)
		}
		if (res.DestinationPath == resOld.DestinationPath) != samePath {
			t.Fatalf("test setup: %q then %q", resOld.DestinationPath, res.DestinationPath)
		}
		if len(res.ReplacedFiles) != 1 || res.ReplacedFiles[0] != resOld.DestinationPath {
			t.Fatalf("same path %v: ReplacedFiles = %v, want the old library path %q", samePath, res.ReplacedFiles, resOld.DestinationPath)
		}
		if len(res.RecycledFiles) != 1 || !strings.HasPrefix(res.RecycledFiles[0], bin+string(filepath.Separator)) {
			t.Fatalf("same path %v: RecycledFiles = %v, want one entry in %q", samePath, res.RecycledFiles, bin)
		}
		if !bytes.Equal(readFile(t, res.RecycledFiles[0]), readFile(t, first)) {
			t.Fatalf("same path %v: %q does not contain the replaced release", samePath, res.RecycledFiles[0])
		}
	}
}

func TestKeptFilesAreReportedEvenWhenAnotherRemovalIsRetried(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-time.Minute)
	plain := newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = "" })
	first := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, first, 2, oldTime)
	resOld, err := plain.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-old", Title: "Arrival.2016.720p.WEB-DL.x264-OLD",
		SourcePath: filepath.Dir(first), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	failed := errors.New("injected source removal failure")
	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
		cfg.FS = hookfs.New(func(op, from, _ string) error {
			switch {
			case op == "rename" && filepath.Base(from) == filepath.Base(resOld.DestinationPath):
				// The old video changes just before it is held: it is kept.
				return os.WriteFile(from, []byte("edited meanwhile"), 0o644)
			case op == "remove" && filepath.Base(from) == filepath.Base(next):
				// The moved source's removal fails and is left for a retry.
				return failed
			}
			return nil
		})
	})
	generateTestVideo(t, next, 3, oldTime)
	res, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-new", Title: "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: filepath.Dir(next), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
	})
	if !errors.Is(err, failed) {
		t.Fatalf("import = %v, want the retried removal's error", err)
	}
	if len(res.Kept) != 1 || res.Kept[0].Kind != fsjournal.KindRetire || res.Kept[0].Path != resOld.DestinationPath {
		t.Fatalf("kept = %+v, want the edited old video %q", res.Kept, resOld.DestinationPath)
	}
	warned := false
	for _, m := range res.TrackedDownload.StatusMessages {
		warned = warned || m.Title == "File kept" && slices.Contains(m.Messages, res.Kept[0].String())
	}
	if !warned {
		t.Fatalf("status messages %+v do not report the kept file", res.TrackedDownload.StatusMessages)
	}
}

func TestMovieImportMoveRetryAfterTheLibraryCopyVanishedKeepsTheSource(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	srcFile := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-RO.mkv")
	generateTestVideo(t, srcFile, 2, env.now.Add(-time.Minute))
	want, err := os.ReadFile(srcFile)
	if err != nil {
		t.Fatal(err)
	}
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
	// The committed library copy disappears before the retry.
	if err := os.Remove(res.DestinationPath); err != nil {
		t.Fatal(err)
	}
	retry, err := newTestImporter(env).ImportDownload(ctx, req)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if retry.AlreadyImported {
		t.Fatal("the retry took a vanished library copy as imported")
	}
	missingKeeper := false
	for _, p := range retry.Kept {
		missingKeeper = missingKeeper || strings.Contains(p.String(), res.DestinationPath)
	}
	if !missingKeeper {
		t.Fatalf("kept = %+v, want the refusal naming the missing keeper %q", retry.Kept, res.DestinationPath)
	}
	got, err := os.ReadFile(retry.DestinationPath)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the download's bytes did not survive into the library: %v", err)
	}
}

// Legacy history and a library copy with the download's very bytes, in a
// distinct file, are no proof of an import either: the retry imports the
// source again.
func TestMovieRetryDoesNotTakeLegacyHistoryAndMatchingBytesForAnImport(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	srcPath := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-LEGACY.mkv")
	generateTestVideo(t, srcPath, 2, env.now.Add(-time.Minute))
	imp := newTestImporter(env)
	req := importer.ImportRequest{
		DownloadID: "dl-legacy-copy", Title: "Arrival.2016.1080p.WEB-DL.x264-LEGACY", SourcePath: srcPath,
		MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeCopy,
	}
	res1, err := imp.ImportDownload(ctx, req)
	if err != nil {
		t.Fatalf("initial copy import: %v", err)
	}
	legacyJSON, err := json.Marshal(map[string]string{"droppedPath": mustEvalPath(t, srcPath), "importedPath": res1.DestinationPath})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriterDB().ExecContext(ctx, `UPDATE history SET data_json = ? WHERE download_id = ?`, string(legacyJSON), "dl-legacy-copy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriterDB().ExecContext(ctx, `DELETE FROM file_ops`); err != nil {
		t.Fatal(err)
	}
	if sameTestFile(t, srcPath, res1.DestinationPath) {
		t.Fatal("test setup: the copy must be a distinct file")
	}
	wantBytes := readFile(t, srcPath)
	if !bytes.Equal(wantBytes, readFile(t, res1.DestinationPath)) {
		t.Fatal("test setup: the library copy must hold the download's bytes")
	}

	req.TransferMode, req.CanMoveFiles = importer.TransferModeMove, true
	res2, err := imp.ImportDownload(ctx, req)
	if err != nil {
		t.Fatalf("legacy retry failed: %v", err)
	}
	if res2.AlreadyImported {
		t.Fatal("legacy history and matching bytes were taken as proof of an import")
	}
	if got, err := os.ReadFile(res2.DestinationPath); err != nil || !bytes.Equal(got, wantBytes) {
		t.Fatalf("the source's bytes are not in the library: %v", err)
	}
}

// A legacy row whose file is under a series root registered inside the
// movie's folder is not the movie's to retire: an upgrade is refused, and
// that file and its row stay.
func TestImportRefusesToRetireAFileInASeriesRootInsideTheMovieFolder(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)
	nowStr := env.now.Format(time.RFC3339Nano)

	tvRoot := filepath.Join(env.movie.Path, "TV")
	if _, err := env.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: tvRoot, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: nowStr, UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolderWithMediaType: %v", err)
	}
	episode := filepath.Join(tvRoot, "Show", "Show S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(episode), 0o750); err != nil {
		t.Fatal(err)
	}
	generateTestVideo(t, episode, 2, oldTime)
	rel, err := filepath.Rel(env.movie.Path, episode)
	if err != nil {
		t.Fatal(err)
	}
	row, err := env.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: env.movie.ID, RelativePath: filepath.ToSlash(rel), Path: episode, Size: 1234,
		DateAdded: nowStr, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	release := filepath.Join(env.downloadDir, "Arrival.2016.1080p.BluRay.x264-GROUP")
	generateTestVideo(t, filepath.Join(release, "Arrival.2016.1080p.BluRay.x264-GROUP.mkv"), 3, oldTime)
	td := domain.NewTrackedDownload("dl-series-root", 1, "Arrival.2016.1080p.BluRay.x264-GROUP", domain.ProtocolTorrent, env.now)
	res, err := newTestImporter(env).ImportDownload(ctx, importer.ImportRequest{
		DownloadID:      "dl-series-root",
		Title:           "Arrival.2016.1080p.BluRay.x264-GROUP",
		SourcePath:      release,
		MovieID:         env.movie.ID,
		Protocol:        domain.ProtocolTorrent,
		TrackedDownload: &td,
	})
	if !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("ImportDownload err = %v, want ErrPathOutsideAllowedRoot", err)
	}
	if res == nil || res.TrackedDownload == nil || res.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("ImportDownload = %+v, want import blocked", res)
	}
	if _, err := os.Stat(episode); err != nil {
		t.Fatalf("the file in the series root: %v", err)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != row.ID || rows[0].Path != episode {
		t.Fatalf("movie files = %+v, want only the row in the series root", rows)
	}
	entries, err := os.ReadDir(env.movie.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "TV" {
			t.Fatalf("movie folder holds %q, want nothing placed", e.Name())
		}
	}
}
