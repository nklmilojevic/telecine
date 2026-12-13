package importer_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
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

func generateEqualLengthDistinctVideos(t *testing.T, outA, outB string, durationSec int, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(outA), 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(outA), err)
	}
	if err := os.MkdirAll(filepath.Dir(outB), 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(outB), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const tagA = "telecine-fixture-AAAA"
	const tagB = "telecine-fixture-BBBB"
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration="+itoa(durationSec)+":size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+itoa(durationSec),
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-ac", "2",
		"-metadata", "title="+tagA,
		"-metadata:s:a:0", "language=eng",
		"-f", "matroska",
		outA,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg generate %q failed: %v\n%s", outA, err, string(out))
	}
	dataA, err := os.ReadFile(outA)
	if err != nil {
		t.Fatalf("read %q: %v", outA, err)
	}
	if !bytes.Contains(dataA, []byte(tagA)) {
		t.Fatalf("expected title metadata marker %q in %q", tagA, outA)
	}
	dataB := bytes.ReplaceAll(dataA, []byte(tagA), []byte(tagB))
	if len(dataA) != len(dataB) || bytes.Equal(dataA, dataB) {
		t.Fatalf("expected distinct equal-length video bytes: lenA=%d lenB=%d equal=%v", len(dataA), len(dataB), bytes.Equal(dataA, dataB))
	}
	if err := os.WriteFile(outB, dataB, 0o644); err != nil {
		t.Fatalf("write %q: %v", outB, err)
	}
	if !mtime.IsZero() {
		for _, p := range []string{outA, outB} {
			if err := os.Chtimes(p, mtime, mtime); err != nil {
				t.Fatalf("chtimes %q: %v", p, err)
			}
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
	staleDestTmp := filepath.Join(env.movie.Path, "Arrival (2016) WEBDL-1080p.mkv"+importer.TempFileSuffix)
	staleRootTmp := filepath.Join(env.rootDir, "abandoned.mkv"+importer.TempFileSuffix)
	if err := os.WriteFile(staleDestTmp, []byte("partial-crash-garbage"), 0o600); err != nil {
		t.Fatalf("write stale dest tmp: %v", err)
	}
	if err := os.WriteFile(staleRootTmp, []byte("root-crash-garbage"), 0o600); err != nil {
		t.Fatalf("write stale root tmp: %v", err)
	}

	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.TransferHooks = importer.TransferHooks{
			Link: func(oldname, newname string) error {
				return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
			},
		}
	})

	startup, err := importer.RecoverAtStartup(ctx, imp, t.TempDir())
	if err != nil || startup.RootsErr != nil || startup.TempCleanupErr != nil {
		t.Fatalf("RecoverAtStartup = %+v, %v", startup, err)
	}
	if len(startup.RemovedTemp) != 2 {
		t.Fatalf("expected the 2 stale temp files in the root folder removed on startup, got %v", startup.RemovedTemp)
	}

	// Re-create a stale temp file right in movie dir to verify pre-import cleanup too.
	if err := os.WriteFile(staleDestTmp, []byte("retry-crash"), 0o600); err != nil {
		t.Fatalf("write retry stale tmp: %v", err)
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
	if _, err := os.Stat(staleDestTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp file %q to be removed", staleDestTmp)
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

	crossDeviceRename := func(oldpath, newpath string) error {
		if filepath.Dir(oldpath) != filepath.Dir(newpath) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
		}
		return os.Rename(oldpath, newpath)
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
			TransferHooks:       importer.TransferHooks{Rename: crossDeviceRename},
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
		cfg.TransferHooks = importer.TransferHooks{Rename: crossDeviceRename}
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

	// Step 3: Drop trigger, force disposal failure (RecycleBinPath points to a file, not a dir).
	// New file must ALREADY be promoted at destPath matching committed DB row.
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

	resUpgrade, err := impBadRecycle.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-same-disposefail",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err == nil {
		t.Fatalf("expected recycle bin disposal error")
	}
	if resUpgrade == nil || resUpgrade.MovieFile.ID == 0 {
		t.Fatalf("expected committed MovieFile in result despite disposal error, got %+v", resUpgrade)
	}
	if resUpgrade.DestinationPath != resOld.DestinationPath {
		t.Fatalf("expected same-path upgrade: got %q, want %q", resUpgrade.DestinationPath, resOld.DestinationPath)
	}
	if gotSize := statSize(t, resOld.DestinationPath); gotSize != newSize {
		t.Fatalf("destPath size after post-commit disposal failure = %d, want promoted new size %d", gotSize, newSize)
	}

	if _, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "another-download",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-OLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	}); err == nil || !strings.Contains(err.Error(), "retry pending import cleanup") {
		t.Fatalf("another download should not supersede the retained movie, got %v", err)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != resUpgrade.MovieFile.ID {
		t.Fatalf("blocked upgrade changed the retained movie row: rows=%+v, err=%v", rows, err)
	}
	if gotSize := statSize(t, resOld.DestinationPath); gotSize != newSize {
		t.Fatalf("blocked upgrade changed the retained movie on disk: size=%d, want %d", gotSize, newSize)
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

func TestMovieInterruptedUpgradeBackupPreservedAcrossStaleCleanupAndRetry(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	oldSize := statSize(t, srcOld)

	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-interrupted-old",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-OLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import failed: %v", err)
	}
	destPath := resOld.DestinationPath
	backupPath := destPath + importer.BackupFileSuffix
	stagedTmp := destPath + importer.TempFileSuffix

	// Simulate crash right after renaming original -> backup and before promoting staged temp.
	if err := os.Rename(destPath, backupPath); err != nil {
		t.Fatalf("simulate backup rename: %v", err)
	}
	if err := os.WriteFile(stagedTmp, []byte("half-written-stage"), 0o644); err != nil {
		t.Fatalf("write staged tmp: %v", err)
	}

	// CleanupStaleTempFiles must remove .telecine.tmp but MUST preserve .telecine.bak.
	removed, err := importer.CleanupStaleTempFiles(ctx, []string{mustEvalPath(t, env.rootDir)})
	if err != nil {
		t.Fatalf("CleanupStaleTempFiles: %v", err)
	}
	if len(removed) != 1 || filepath.Clean(removed[0]) != filepath.Clean(stagedTmp) {
		t.Fatalf("CleanupStaleTempFiles removed %v, want only [%q]", removed, stagedTmp)
	}
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("recovery backup %q was lost during stale temp cleanup: %v", backupPath, err)
	}

	// Retry upgrade when DB commit fails: reconciliation must restore original at destPath,
	// and DB failure must keep original intact.
	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, srcNew, 5, oldTime)
	newSize := statSize(t, srcNew)

	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_interrupted_retry BEFORE INSERT ON history
		BEGIN
			SELECT RAISE(ABORT, 'retry db failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	_, err = imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-interrupted-new",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err == nil || !strings.Contains(err.Error(), "retry db failure") {
		t.Fatalf("expected DB failure 'retry db failure' on retry, got: %v", err)
	}
	if got := statSize(t, destPath); got != oldSize {
		t.Fatalf("destPath size after interrupted-backup recovery + DB failure = %d, want original %d", got, oldSize)
	}

	// Drop trigger and retry with recycle bin: upgrade succeeds and original is recycled.
	if _, err := env.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_interrupted_retry;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	recycleDir := filepath.Join(t.TempDir(), "recycle")
	impRecycle := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = recycleDir
	})
	resRetry, err := impRecycle.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-interrupted-new",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("retry upgrade failed: %v", err)
	}
	if got := statSize(t, destPath); got != newSize {
		t.Fatalf("destPath size after clean retry = %d, want %d", got, newSize)
	}
	if len(resRetry.RecycledFiles) != 1 || statSize(t, resRetry.RecycledFiles[0]) != oldSize {
		t.Fatalf("expected original file recycled with size %d, got %+v", oldSize, resRetry.RecycledFiles)
	}
}

func TestMovieRollbackSamePathUpgradePreservesDestOnRestoreError(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-restore-old",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-OLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	destPath := resOld.DestinationPath
	backupPath := importer.BackupPathForRow(destPath, resOld.MovieFile.ID)

	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, srcNew, 5, oldTime)
	newSize := statSize(t, srcNew)

	if _, err := env.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_restore_commit BEFORE INSERT ON history
		BEGIN
			SELECT RAISE(ABORT, 'simulated commit failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	restoreSentinel := errors.New("simulated backup vanished")
	impFailRestore := newTestImporter(env, func(cfg *importer.Config) {
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Clean(oldpath) == filepath.Clean(backupPath) && filepath.Clean(newpath) == filepath.Clean(destPath) {
					return restoreSentinel
				}
				return os.Rename(oldpath, newpath)
			},
		}
	})

	_, err = impFailRestore.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-restore-new",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err == nil {
		t.Fatalf("expected error on failed commit + failed restore")
	}
	if !errors.Is(err, restoreSentinel) {
		t.Fatalf("expected joined restore error (%v), got: %v", restoreSentinel, err)
	}
	if !strings.Contains(err.Error(), backupPath) || !strings.Contains(err.Error(), destPath) {
		t.Fatalf("expected error to include backup and destination paths, got: %v", err)
	}
	// destPath MUST NOT have been unlinked when backup restore failed.
	if got := statSize(t, destPath); got != newSize {
		t.Fatalf("destPath was altered/unlinked on restore error: got size %d, want %d", got, newSize)
	}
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
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Clean(oldpath) == filepath.Clean(resolvedSrcFile) {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			},
			Remove: func(name string) error {
				if filepath.Base(name) == filepath.Base(srcFile) {
					return unlinkErr
				}
				return os.Remove(name)
			},
		}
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
	if !strings.Contains(err.Error(), resolvedSrcFile) {
		t.Fatalf("expected error to identify source path %q, got: %v", resolvedSrcFile, err)
	}
	if res == nil || res.MovieFile.ID == 0 || res.DestinationPath == "" {
		t.Fatalf("expected committed MovieFile in result despite source cleanup failure, got %+v", res)
	}
	if _, serr := os.Stat(res.DestinationPath); serr != nil {
		t.Fatalf("expected committed destination file preserved at %q: %v", res.DestinationPath, serr)
	}
	if err := os.Remove(srcFile); err != nil {
		t.Fatalf("finish source removal before retry: %v", err)
	}
	retry, err := newTestImporter(env).ImportDownload(ctx, req)
	if err != nil || retry == nil || !retry.AlreadyImported || retry.MovieFile.ID != res.MovieFile.ID {
		t.Fatalf("empty manual retry should return the committed file: %+v, %v", retry, err)
	}
	key := "importer:pending_cleanup:movie:" + itoa(int(env.movie.ID))
	if _, err := env.store.ReadQueries().GetSetting(ctx, key); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty manual retry did not retire source cleanup: %v", err)
	}
}

func TestMovieBackupReconciliationRejectsSymlinkBackup(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-SYMOLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-sym-old",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-SYMOLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	destPath := resOld.DestinationPath
	backupPath := destPath + importer.BackupFileSuffix

	// Create an outside-root file and plant a symlink at backupPath while destPath is missing.
	outsideFile := filepath.Join(t.TempDir(), "outside-secret.mkv")
	if err := os.WriteFile(outsideFile, []byte("secret-outside-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(destPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, backupPath); err != nil {
		t.Fatal(err)
	}

	// RescanMovie must reject the symlink backup and NOT restore it to destPath.
	if _, err := imp.RescanMovie(ctx, env.movie.ID); !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("RescanMovie symlink backup error = %v, want ErrPathTraversal", err)
	}
	if _, err := os.Lstat(destPath); !os.IsNotExist(err) {
		t.Fatalf("expected destPath %q not restored from symlink backup, lstat err=%v", destPath, err)
	}

	// Retry ImportDownload must also reject the symlink backup and NOT install it.
	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-SYMNEW.mkv")
	generateTestVideo(t, srcNew, 3, oldTime)
	if _, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-sym-new",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-SYMNEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	}); !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("ImportDownload symlink backup error = %v, want ErrPathTraversal", err)
	}
	if _, err := os.Lstat(destPath); !os.IsNotExist(err) {
		t.Fatalf("expected destPath %q still absent after rejected import, lstat err=%v", destPath, err)
	}
}

func TestRescanMovieRecoversInterruptedBackupBeforeSnapshot(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()

	t.Run("recovers backup when interrupted before promotion", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-PRE.mkv")
		generateTestVideo(t, srcOld, 2, oldTime)
		origSize := statSize(t, srcOld)

		imp := newTestImporter(env)
		resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-rescan-pre",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-PRE",
			SourcePath: srcOld,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}
		destPath := resOld.DestinationPath
		backupPath := destPath + importer.BackupFileSuffix

		// Simulate crash right after renaming original to backupPath, before promoting replacement.
		if err := os.Rename(destPath, backupPath); err != nil {
			t.Fatal(err)
		}

		rescanRes, err := imp.RescanMovie(ctx, env.movie.ID)
		if err != nil {
			t.Fatalf("RescanMovie: %v", err)
		}
		if len(rescanRes.Removed) != 0 {
			t.Fatalf("expected 0 removed movie_files, got %v", rescanRes.Removed)
		}
		if got := statSize(t, destPath); got != origSize {
			t.Fatalf("restored destPath size = %d, want %d", got, origSize)
		}
		if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
			t.Fatalf("expected backupPath %q restored away, stat err=%v", backupPath, err)
		}
		rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
		if err != nil || len(rows) != 1 || rows[0].Size != origSize {
			t.Fatalf("expected committed movie_file preserved with size %d, got rows=%+v err=%v", origSize, rows, err)
		}
	})

	t.Run("recovers committed original when interrupted after uncommitted promotion", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-POSTOLD.mkv")
		generateTestVideo(t, srcOld, 2, oldTime)
		origSize := statSize(t, srcOld)

		imp := newTestImporter(env)
		resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-rescan-post-old",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-POSTOLD",
			SourcePath: srcOld,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}
		destPath := resOld.DestinationPath
		backupPath := importer.BackupPathForRow(destPath, resOld.MovieFile.ID)

		// Simulate crash after promoting a differently sized replacement, before DB commit.
		srcUncommitted := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-POSTNEW.mkv")
		generateTestVideo(t, srcUncommitted, 5, oldTime)
		if statSize(t, srcUncommitted) == origSize {
			t.Fatalf("test setup requires distinct sizes")
		}
		if err := os.Rename(destPath, backupPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(srcUncommitted, destPath); err != nil {
			t.Fatal(err)
		}

		rescanRes, err := imp.RescanMovie(ctx, env.movie.ID)
		if err != nil {
			t.Fatalf("RescanMovie: %v", err)
		}
		if len(rescanRes.Removed) != 0 || len(rescanRes.Updated) != 0 {
			t.Fatalf("expected no DB deletion/update after restoring original, got %+v", rescanRes)
		}
		if got := statSize(t, destPath); got != origSize {
			t.Fatalf("destPath size = %d, want restored original %d", got, origSize)
		}
		rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
		if err != nil || len(rows) != 1 || rows[0].Size != origSize {
			t.Fatalf("expected committed movie_file size %d intact, got rows=%+v err=%v", origSize, rows, err)
		}
	})

	t.Run("aborts without metadata changes on ambiguous backup", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-AMB.mkv")
		generateTestVideo(t, srcOld, 2, oldTime)
		origSize := statSize(t, srcOld)

		imp := newTestImporter(env)
		resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-rescan-amb",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-AMB",
			SourcePath: srcOld,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}
		destPath := resOld.DestinationPath
		backupPath := destPath + importer.BackupFileSuffix
		origBytes, err := os.ReadFile(destPath)
		if err != nil {
			t.Fatal(err)
		}
		// Both destPath and backupPath match committed size -> ambiguous.
		if err := os.WriteFile(backupPath, origBytes, 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := imp.RescanMovie(ctx, env.movie.ID); err == nil {
			t.Fatalf("expected RescanMovie error on ambiguous backup")
		}
		rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
		if err != nil || len(rows) != 1 || rows[0].Size != origSize {
			t.Fatalf("expected movie_file metadata unchanged on ambiguous abort, got rows=%+v err=%v", rows, err)
		}
	})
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
	backupPath := importer.BackupPathForRow(destPath, resOld.MovieFile.ID)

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
	impUpgrade := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if err := os.Rename(oldpath, newpath); err != nil {
					return err
				}
				if filepath.Clean(newpath) == filepath.Clean(destPath) && strings.HasSuffix(oldpath, importer.TempFileSuffix) {
					close(promotedCh)
					<-releasePromoteCh
				}
				return nil
			},
		}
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

	// Verify we are paused right between promotion and DB commit: backup exists and dest holds new file.
	if _, err := os.Lstat(backupPath); err != nil {
		close(releasePromoteCh)
		t.Fatalf("expected backup %q present at promotion boundary: %v", backupPath, err)
	}
	if got := statSize(t, destPath); got != newSize {
		close(releasePromoteCh)
		t.Fatalf("destPath size at promotion boundary = %d, want %d", got, newSize)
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
	if err := importer.WaitForMovieLockContention(waitCtx, env.store, env.movie.ID); err != nil {
		close(releasePromoteCh)
		t.Fatalf("timed out waiting for RescanMovie to contend on per-movie lock: %v", err)
	}
	select {
	case out := <-rescanDone:
		close(releasePromoteCh)
		t.Fatalf("RescanMovie completed before active upgrade released lock: res=%+v err=%v", out.res, out.err)
	default:
	}
	if got := statSize(t, destPath); got != newSize {
		close(releasePromoteCh)
		t.Fatalf("RescanMovie modified destPath while upgrade paused: size=%d want=%d", got, newSize)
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
	if _, err := os.Lstat(backupPath); !os.IsNotExist(err) {
		t.Fatalf("expected backup %q disposed after upgrade, err=%v", backupPath, err)
	}
	if _, err := os.Stat(srcNew); !os.IsNotExist(err) {
		t.Fatalf("expected move source %q removed after upgrade, err=%v", srcNew, err)
	}

	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].Size != newSize {
		t.Fatalf("expected single committed movie_file with size %d, got rows=%+v err=%v", newSize, rows, err)
	}
}

func TestMovieBackupReconciliationByRowIdentitySameLength(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()

	t.Run("restores uncommitted same-length promotion even when DB size matches dest", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-SAME1.mkv")
		generateTestVideo(t, srcOld, 2, oldTime)

		imp := newTestImporter(env)
		resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-same-len-old",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-SAME1",
			SourcePath: srcOld,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}
		destPath := resOld.DestinationPath
		oldBytes, err := os.ReadFile(destPath)
		if err != nil {
			t.Fatal(err)
		}
		backupPath := importer.BackupPathForRow(destPath, resOld.MovieFile.ID)

		// Construct distinct content with the exact same byte length as the committed file.
		uncommittedBytes := append([]byte(nil), oldBytes...)
		uncommittedBytes[len(uncommittedBytes)-1] ^= 0xff
		if bytes.Equal(uncommittedBytes, oldBytes) {
			t.Fatalf("expected distinct bytes with identical length")
		}

		// Simulate crash after promoting uncommitted replacement, before DB commit.
		if err := os.Rename(destPath, backupPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destPath, uncommittedBytes, 0o644); err != nil {
			t.Fatal(err)
		}

		rescanRes, err := imp.RescanMovie(ctx, env.movie.ID)
		if err != nil {
			t.Fatalf("RescanMovie failed: %v", err)
		}
		if len(rescanRes.Removed) != 0 || len(rescanRes.Updated) != 0 {
			t.Fatalf("expected no DB changes after restoring original, got %+v", rescanRes)
		}
		gotBytes, err := os.ReadFile(destPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotBytes, oldBytes) {
			t.Fatalf("expected original committed bytes restored by row identity")
		}
		if _, err := os.Lstat(backupPath); !os.IsNotExist(err) {
			t.Fatalf("expected backup %q moved back to destPath, err=%v", backupPath, err)
		}
	})

	t.Run("disposes stale backup after committed same-length upgrade", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)
		srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-SAME2A.mkv")
		srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-SAME2B.mkv")
		generateEqualLengthDistinctVideos(t, srcOld, srcNew, 2, oldTime)

		imp := newTestImporter(env)
		resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-same-len-commit-old",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-SAME2A",
			SourcePath: srcOld,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}

		oldBytes, err := os.ReadFile(resOld.DestinationPath)
		if err != nil {
			t.Fatal(err)
		}

		resNew, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-same-len-commit-new",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-SAME2B",
			SourcePath: srcNew,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatalf("upgrade import: %v", err)
		}
		if resNew.MovieFile.ID <= resOld.MovieFile.ID {
			t.Fatalf("expected strictly increasing row IDs: new=%d old=%d", resNew.MovieFile.ID, resOld.MovieFile.ID)
		}
		newBytes, err := os.ReadFile(resNew.DestinationPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(oldBytes) != len(newBytes) {
			t.Fatalf("expected equal-length old and new video bytes, got old=%d new=%d", len(oldBytes), len(newBytes))
		}
		if bytes.Equal(oldBytes, newBytes) {
			t.Fatalf("expected distinct old and new video bytes")
		}

		// Simulate crash after DB commit of resNew, before disposing old row's backup (even with identical size).
		staleBackup := importer.BackupPathForRow(resNew.DestinationPath, resOld.MovieFile.ID)
		if err := os.WriteFile(staleBackup, oldBytes, 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := imp.RescanMovie(ctx, env.movie.ID); err != nil {
			t.Fatalf("RescanMovie failed: %v", err)
		}
		if _, err := os.Lstat(staleBackup); !os.IsNotExist(err) {
			t.Fatalf("expected stale backup %q disposed after committed upgrade, err=%v", staleBackup, err)
		}
		gotBytes, err := os.ReadFile(resNew.DestinationPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotBytes, newBytes) {
			t.Fatalf("expected committed replacement bytes preserved")
		}
	})
}

func TestMovieSamePathUpgradeRefusesDirectoryAtDestination(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// First import an indexed movie file so the subsequent import exercises the same-path upgrade backup guard.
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
	if !strings.Contains(err.Error(), "non-regular destination") {
		t.Fatalf("expected non-regular destination error from same-path upgrade guard, got: %v", err)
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
		if strings.HasSuffix(entry.Name(), importer.BackupFileSuffix) {
			t.Fatalf("unexpected recovery backup created for directory destination: %q", entry.Name())
		}
	}
}

func TestMoviePostCommitCleanupFailureRemainsActionableAcrossRetries(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()

	t.Run("EXDEV move source cleanup failure stays ImportBlocked until resolved", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		srcDir := filepath.Join(env.downloadDir, "retry-src")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}

		srcFile := filepath.Join(srcDir, "Arrival.2016.1080p.WEB-DL.x264-RORETRY.mkv")
		generateTestVideo(t, srcFile, 2, oldTime)
		resolvedSrcFile := mustEvalPath(t, srcFile)
		unlinkErr := errors.New("injected movie source unlink failure")
		blockUnlink := true

		impEXDEV := newTestImporter(env, func(cfg *importer.Config) {
			cfg.TransferHooks = importer.TransferHooks{
				Rename: func(oldpath, newpath string) error {
					if filepath.Clean(oldpath) == filepath.Clean(resolvedSrcFile) {
						return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
					}
					return os.Rename(oldpath, newpath)
				},
				Remove: func(path string) error {
					if blockUnlink && filepath.Base(path) == filepath.Base(srcFile) {
						return unlinkErr
					}
					return os.Remove(path)
				},
			}
		})

		req := importer.ImportRequest{
			DownloadID:   "dl-move-ro-retry",
			Title:        "Arrival.2016.1080p.WEB-DL.x264-RORETRY",
			SourcePath:   srcFile,
			MovieID:      env.movie.ID,
			Protocol:     domain.ProtocolUsenet,
			CanMoveFiles: true,
			TransferMode: importer.TransferModeMove,
		}

		// Attempt 1: DB commits, source removal fails -> ImportBlocked + error.
		res1, err1 := impEXDEV.ImportDownload(ctx, req)
		if !errors.Is(err1, unlinkErr) {
			t.Fatalf("attempt 1: expected injected source cleanup error, got %v", err1)
		}
		if res1 == nil || res1.TrackedDownload == nil || res1.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("attempt 1: expected TrackedDownloadStateImportBlocked, got %+v", res1)
		}

		// Attempt 2 with unlink still blocked must report the same failure.
		req.TrackedDownload = res1.TrackedDownload
		res2, err2 := impEXDEV.ImportDownload(ctx, req)
		if !errors.Is(err2, unlinkErr) {
			t.Fatalf("attempt 2: expected injected source cleanup error, got %v", err2)
		}
		if res2 == nil || res2.TrackedDownload == nil || res2.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("attempt 2: expected TrackedDownloadStateImportBlocked, got %+v", res2)
		}
		if _, serr := os.Stat(srcFile); serr != nil {
			t.Fatalf("attempt 2: expected source file still present while unlink is blocked: %v", serr)
		}

		// Attempt 3: allow the unlink so cleanup completes and marks Imported.
		blockUnlink = false
		req.TrackedDownload = res2.TrackedDownload
		res3, err3 := impEXDEV.ImportDownload(ctx, req)
		if err3 != nil {
			t.Fatalf("attempt 3: expected retry after allowing unlink to succeed, got: %v", err3)
		}
		if !res3.AlreadyImported {
			t.Fatalf("attempt 3: expected AlreadyImported=true")
		}
		if res3.TrackedDownload == nil || res3.TrackedDownload.State != domain.TrackedDownloadStateImported {
			t.Fatalf("attempt 3: expected TrackedDownloadStateImported, got %+v", res3.TrackedDownload)
		}
		if _, serr := os.Stat(srcFile); !os.IsNotExist(serr) {
			t.Fatalf("attempt 3: expected source file removed on retry, stat err=%v", serr)
		}
	})

	t.Run("same-path upgrade backup disposal failure stays ImportBlocked until resolved", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-UPOLD.mkv")
		generateTestVideo(t, srcOld, 2, oldTime)
		oldSize := statSize(t, srcOld)
		imp := newTestImporter(env)
		resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-bak-retry-old",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-UPOLD",
			SourcePath: srcOld,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		})
		if err != nil {
			t.Fatalf("initial import: %v", err)
		}
		backupPath := importer.BackupPathForRow(resOld.DestinationPath, resOld.MovieFile.ID)

		srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-UPNEW.mkv")
		generateTestVideo(t, srcNew, 5, oldTime)

		badRecycle := filepath.Join(t.TempDir(), "file-blocking-recycle")
		if err := os.WriteFile(badRecycle, []byte("block"), 0o600); err != nil {
			t.Fatal(err)
		}
		impBad := newTestImporter(env, func(cfg *importer.Config) {
			cfg.RecycleBinPath = badRecycle
		})

		req := importer.ImportRequest{
			DownloadID: "dl-bak-retry-new",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-UPNEW",
			SourcePath: srcNew,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		}

		res1, err1 := impBad.ImportDownload(ctx, req)
		if err1 == nil {
			t.Fatalf("attempt 1: expected recycle bin disposal failure")
		}
		if res1 == nil || res1.TrackedDownload == nil || res1.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("attempt 1: expected TrackedDownloadStateImportBlocked, got %+v", res1)
		}
		if _, serr := os.Lstat(backupPath); serr != nil {
			t.Fatalf("attempt 1: expected backup %q still on disk after failed disposal: %v", backupPath, serr)
		}

		// Retry with same broken recycle bin: must stay ImportBlocked and error.
		req.TrackedDownload = res1.TrackedDownload
		res2, err2 := impBad.ImportDownload(ctx, req)
		if err2 == nil {
			t.Fatalf("attempt 2: expected retry with broken recycle bin to keep failing")
		}
		if res2 == nil || res2.TrackedDownload == nil || res2.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
			t.Fatalf("attempt 2: expected TrackedDownloadStateImportBlocked, got %+v", res2)
		}

		// Retry with working recycle bin: disposes backup and marks Imported.
		goodRecycle := filepath.Join(t.TempDir(), "good-recycle")
		impGood := newTestImporter(env, func(cfg *importer.Config) {
			cfg.RecycleBinPath = goodRecycle
		})
		req.TrackedDownload = res2.TrackedDownload
		res3, err3 := impGood.ImportDownload(ctx, req)
		if err3 != nil {
			t.Fatalf("attempt 3: expected retry with healthy recycle bin to succeed, got: %v", err3)
		}
		if !res3.AlreadyImported || res3.TrackedDownload.State != domain.TrackedDownloadStateImported {
			t.Fatalf("attempt 3: expected AlreadyImported=true and Imported state, got %+v", res3)
		}
		if _, serr := os.Lstat(backupPath); !os.IsNotExist(serr) {
			t.Fatalf("attempt 3: expected backup %q disposed, err=%v", backupPath, serr)
		}
		if len(res3.RecycledFiles) != 1 || statSize(t, res3.RecycledFiles[0]) != oldSize {
			t.Fatalf("attempt 3: expected old backup recycled with size %d, got %+v", oldSize, res3.RecycledFiles)
		}
	})
}

func TestMovieBackupRecoveryPreservesStoredFilenameWhitespace(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()

	t.Run("RescanMovie preserves leading whitespace in RelativePath", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		realMovieDir := mustEvalPath(t, env.movie.Path)
		fileName := " Arrival (2016) WEBDL-1080p.mkv"
		destPath := filepath.Join(realMovieDir, fileName)
		generateTestVideo(t, destPath, 2, oldTime)
		origBytes, err := os.ReadFile(destPath)
		if err != nil {
			t.Fatal(err)
		}

		qualJSON, err := json.Marshal(domain.QualityModel{Quality: domain.QualityWEBDL1080p})
		if err != nil {
			t.Fatal(err)
		}
		mfRow, err := env.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID:       env.movie.ID,
			RelativePath:  fileName,
			Path:          "",
			Size:          int64(len(origBytes)),
			DateAdded:     env.now.Format(time.RFC3339Nano),
			QualityJson:   string(qualJSON),
			LanguagesJson: "[]",
			ReleaseGroup:  "GRP",
		})
		if err != nil {
			t.Fatalf("CreateMovieFile: %v", err)
		}

		backupPath := importer.BackupPathForRow(destPath, mfRow.ID)
		if err := os.Rename(destPath, backupPath); err != nil {
			t.Fatalf("simulate interrupted backup: %v", err)
		}

		imp := newTestImporter(env)
		rescanRes, err := imp.RescanMovie(ctx, env.movie.ID)
		if err != nil {
			t.Fatalf("RescanMovie failed: %v", err)
		}
		if len(rescanRes.Removed) != 0 {
			t.Fatalf("expected 0 removed rows, got %+v", rescanRes)
		}
		gotBytes, err := os.ReadFile(destPath)
		if err != nil {
			t.Fatalf("expected leading-space movie file restored at %q: %v", destPath, err)
		}
		if !bytes.Equal(gotBytes, origBytes) {
			t.Fatalf("restored bytes mismatch for leading-space movie filename")
		}
		if _, err := os.Lstat(backupPath); !os.IsNotExist(err) {
			t.Fatalf("expected backup %q restored away, err=%v", backupPath, err)
		}
	})

	t.Run("ImportDownload preserves trailing whitespace in stored Path", func(t *testing.T) {
		env := setupTestEnv(t)
		oldTime := env.now.Add(-1 * time.Minute)

		realMovieDir := mustEvalPath(t, env.movie.Path)
		fileName := "Arrival (2016) WEBDL-1080p.mkv "
		destPath := filepath.Join(realMovieDir, fileName)
		generateTestVideo(t, destPath, 2, oldTime)
		origBytes, err := os.ReadFile(destPath)
		if err != nil {
			t.Fatal(err)
		}

		qualJSON, err := json.Marshal(domain.QualityModel{Quality: domain.QualityWEBDL1080p})
		if err != nil {
			t.Fatal(err)
		}
		mfRow, err := env.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID:       env.movie.ID,
			RelativePath:  fileName,
			Path:          destPath,
			Size:          int64(len(origBytes)),
			DateAdded:     env.now.Format(time.RFC3339Nano),
			QualityJson:   string(qualJSON),
			LanguagesJson: "[]",
			ReleaseGroup:  "GRP",
		})
		if err != nil {
			t.Fatalf("CreateMovieFile: %v", err)
		}

		backupPath := importer.BackupPathForRow(destPath, mfRow.ID)
		if err := os.Rename(destPath, backupPath); err != nil {
			t.Fatalf("simulate interrupted backup: %v", err)
		}

		// Trigger ImportDownload with a DB commit failure so backup recovery runs without deleting the old file.
		if _, err := env.store.WriterDB().ExecContext(ctx, `
			CREATE TRIGGER fail_ws_import BEFORE INSERT ON history
			BEGIN
				SELECT RAISE(ABORT, 'abort after recovery');
			END;
		`); err != nil {
			t.Fatal(err)
		}
		srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-WS.mkv")
		generateTestVideo(t, srcNew, 3, oldTime)
		imp := newTestImporter(env)
		if _, err := imp.ImportDownload(ctx, importer.ImportRequest{
			DownloadID: "dl-ws-path",
			Title:      "Arrival.2016.1080p.WEB-DL.x264-WS",
			SourcePath: srcNew,
			MovieID:    env.movie.ID,
			Protocol:   domain.ProtocolTorrent,
		}); err == nil || !strings.Contains(err.Error(), "abort after recovery") {
			t.Fatalf("expected injected history failure, got %v", err)
		}

		gotBytes, err := os.ReadFile(destPath)
		if err != nil {
			t.Fatalf("expected trailing-space movie file restored at %q: %v", destPath, err)
		}
		if !bytes.Equal(gotBytes, origBytes) {
			t.Fatalf("restored bytes mismatch for trailing-space movie Path")
		}
		if _, err := os.Lstat(backupPath); !os.IsNotExist(err) {
			t.Fatalf("expected backup %q restored away, err=%v", backupPath, err)
		}
	})
}

func TestStoreLockScopePreservesDatabaseFilenameWhitespace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	dbNormal := filepath.Join(dir, "telecine.db")
	dbTrailingSpace := filepath.Join(dir, "telecine.db ")
	dbSymlink := filepath.Join(dir, "alias.db")

	stNormal, err := store.Open(ctx, dbNormal)
	if err != nil {
		t.Fatalf("open normal db: %v", err)
	}
	t.Cleanup(func() { _ = stNormal.Close() })

	stSpace, err := store.Open(ctx, dbTrailingSpace)
	if err != nil {
		t.Fatalf("open trailing-space db: %v", err)
	}
	t.Cleanup(func() { _ = stSpace.Close() })

	if err := os.Symlink(dbTrailingSpace, dbSymlink); err != nil {
		t.Fatalf("symlink db: %v", err)
	}
	stAlias, err := store.Open(ctx, dbSymlink)
	if err != nil {
		t.Fatalf("open symlink db: %v", err)
	}
	t.Cleanup(func() { _ = stAlias.Close() })

	scopeNormal := importer.StoreLockScopeForTest(stNormal)
	scopeSpace := importer.StoreLockScopeForTest(stSpace)
	scopeAlias := importer.StoreLockScopeForTest(stAlias)

	if scopeNormal == scopeSpace {
		t.Fatalf("expected distinct lock scopes for %q and %q, both got %q", dbNormal, dbTrailingSpace, scopeNormal)
	}
	if scopeSpace != scopeAlias {
		t.Fatalf("expected symlink to trailing-space DB to share lock scope: space=%q alias=%q", scopeSpace, scopeAlias)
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
			if strings.HasSuffix(entry.Name(), importer.BackupFileSuffix) {
				t.Fatalf("unexpected backup file %q created in %q", entry.Name(), dir)
			}
		}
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
	if !res2.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true")
	}
	if _, err := os.Lstat(srcPath); err != nil {
		t.Fatalf("legacy copied source %q must not be deleted on Move retry: %v", srcPath, err)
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
	resolvedSrc := mustEvalPath(t, srcFile)
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}

	impWithRoot := newTestImporter(env, func(cfg *importer.Config) {
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Clean(oldpath) == filepath.Clean(resolvedSrc) {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			},
		}
	})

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
		resolvedSrc := mustEvalPath(t, srcFile)

		imp := newTestImporter(env, func(cfg *importer.Config) {
			cfg.TransferHooks = importer.TransferHooks{
				Rename: func(oldpath, newpath string) error {
					if filepath.Clean(oldpath) == filepath.Clean(resolvedSrc) {
						return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
					}
					return os.Rename(oldpath, newpath)
				},
			}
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

		resRetry, err := imp.ImportDownload(ctx, req)
		if err != nil {
			t.Fatalf("retry of completed move failed: %v", err)
		}
		if !resRetry.AlreadyImported {
			t.Fatalf("expected AlreadyImported=true")
		}
		got, rerr := os.ReadFile(srcFile)
		if rerr != nil || !bytes.Equal(got, newContent) {
			t.Fatalf("reused source path was clobbered/deleted on retry: err=%v got=%q", rerr, string(got))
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

func TestMovieRescanDoesNotAdoptFilePendingDisposal(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	src720 := filepath.Join(env.downloadDir, "Arrival.2016.720p.WEB-DL.x264-ADOPT720.mkv")
	generateTestVideo(t, src720, 2, oldTime)
	impGood := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = env.recycleDir
	})
	resOld, err := impGood.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-adopt-720",
		Title:      "Arrival.2016.720p.WEB-DL.x264-ADOPT720",
		SourcePath: src720,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial 720p import: %v", err)
	}

	// Break the recycle bin so disposing the 720p file fails after committing the 1080p file.
	badRecycle := filepath.Join(t.TempDir(), "blocked-recycle-file")
	if err := os.WriteFile(badRecycle, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	impBad := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = badRecycle
	})

	src1080 := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-ADOPT1080.mkv")
	generateTestVideo(t, src1080, 3, oldTime)
	upgradeReq := importer.ImportRequest{
		DownloadID: "dl-adopt-1080",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-ADOPT1080",
		SourcePath: src1080,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	}
	res1, err1 := impBad.ImportDownload(ctx, upgradeReq)
	if err1 == nil {
		t.Fatalf("expected recycle bin failure for superseded 720p file")
	}
	if res1 == nil || res1.TrackedDownload == nil || res1.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
		t.Fatalf("expected TrackedDownloadStateImportBlocked, got %+v", res1)
	}
	if _, serr := os.Lstat(resOld.DestinationPath); serr != nil {
		t.Fatalf("expected superseded 720p file still on disk pending disposal: %v", serr)
	}

	// Intervening RescanMovie MUST NOT adopt the superseded file pending disposal.
	rescanRes, err := impBad.RescanMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatalf("RescanMovie failed: %v", err)
	}
	if len(rescanRes.Added) != 0 || len(rescanRes.Removed) != 0 {
		t.Fatalf("expected RescanMovie to ignore file pending disposal, got %+v", rescanRes)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || filepath.Clean(rows[0].Path) != filepath.Clean(res1.DestinationPath) {
		t.Fatalf("expected only the 1080p row after rescan, got %+v", rows)
	}

	// Once recycle bin is fixed, retry disposes the superseded 720p file and marks Imported.
	upgradeReq.TrackedDownload = res1.TrackedDownload
	res2, err2 := impGood.ImportDownload(ctx, upgradeReq)
	if err2 != nil {
		t.Fatalf("retry after fixing recycle bin failed: %v", err2)
	}
	if !res2.AlreadyImported || res2.TrackedDownload.State != domain.TrackedDownloadStateImported {
		t.Fatalf("expected AlreadyImported + Imported, got %+v", res2)
	}
	if _, serr := os.Lstat(resOld.DestinationPath); !os.IsNotExist(serr) {
		t.Fatalf("expected superseded 720p file disposed on retry, err=%v", serr)
	}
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
	resolvedSrc := mustEvalPath(t, srcFile)
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}

	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Clean(oldpath) == filepath.Clean(resolvedSrc) {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			},
		}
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
	if !errors.Is(err2, os.ErrPermission) || !errors.As(err2, &pathErr) || pathErr.Op != "lstat" || !strings.Contains(err2.Error(), resolvedSrc) {
		t.Fatalf("retry cleanup = %v, want an lstat permission error identifying source %q", err2, resolvedSrc)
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

func TestMovieRecycleBinCrossDeviceDoesNotDuplicateOnUnlinkFailure(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	src720 := filepath.Join(env.downloadDir, "Arrival.2016.720p.WEB-DL.x264-RECY720.mkv")
	generateTestVideo(t, src720, 2, oldTime)
	impBase := newTestImporter(env)
	resOld, err := impBase.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-recy-dup-720",
		Title:      "Arrival.2016.720p.WEB-DL.x264-RECY720",
		SourcePath: src720,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial 720p import: %v", err)
	}

	// Commit 1080p upgrade while leaving old 720p file pending disposal via a broken recycle bin.
	badRecycle := filepath.Join(t.TempDir(), "blocked-recycle")
	if err := os.WriteFile(badRecycle, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	impBad := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = badRecycle
	})
	src1080 := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-RECY1080.mkv")
	generateTestVideo(t, src1080, 3, oldTime)
	upgradeReq := importer.ImportRequest{
		DownloadID: "dl-recy-dup-1080",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-RECY1080",
		SourcePath: src1080,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	}
	res1, err1 := impBad.ImportDownload(ctx, upgradeReq)
	if err1 == nil {
		t.Fatalf("expected initial upgrade disposal error")
	}

	failUnlink := true
	impEXDEVRecycle := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = env.recycleDir
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Clean(oldpath) == filepath.Clean(resOld.DestinationPath) {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			},
			Remove: func(path string) error {
				if filepath.Clean(path) == filepath.Clean(resOld.DestinationPath) {
					t.Fatalf("recycle tried to unlink the public source name %q", path)
				}
				if failUnlink && filepath.Base(path) == filepath.Base(resOld.DestinationPath) {
					return &os.PathError{Op: "remove", Path: path, Err: os.ErrPermission}
				}
				return os.Remove(path)
			},
		}
	})

	countRegularFiles := func(root string) int {
		t.Helper()
		count := 0
		if err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() {
				count++
			}
			return nil
		}); err != nil {
			t.Fatalf("walk recycle bin %q: %v", root, err)
		}
		return count
	}

	upgradeReq.TrackedDownload = res1.TrackedDownload
	for attempt := 0; attempt < 3; attempt++ {
		resRetry, errRetry := impEXDEVRecycle.ImportDownload(ctx, upgradeReq)
		if errRetry == nil {
			t.Fatalf("retry %d: expected injected unlink failure", attempt+1)
		}
		var pathErr *os.PathError
		if !errors.As(errRetry, &pathErr) || pathErr.Op != "remove" || filepath.Base(pathErr.Path) != filepath.Base(resOld.DestinationPath) || !errors.Is(errRetry, os.ErrPermission) {
			t.Fatalf("retry %d: expected remove permission error for held %q, got %v", attempt+1, resOld.DestinationPath, errRetry)
		}
		upgradeReq.TrackedDownload = resRetry.TrackedDownload
		if gotCount := countRegularFiles(env.recycleDir); gotCount != 0 {
			t.Fatalf("retry %d: expected rolled-back recycle bin with 0 files, got %d", attempt+1, gotCount)
		}
	}

	// Confirm retry leaves a single recycled copy once unlink succeeds.
	failUnlink = false
	resFinal, errFinal := impEXDEVRecycle.ImportDownload(ctx, upgradeReq)
	if errFinal != nil {
		t.Fatalf("final retry after clearing unlink failure failed: %v", errFinal)
	}
	if !resFinal.AlreadyImported || resFinal.TrackedDownload.State != domain.TrackedDownloadStateImported {
		t.Fatalf("expected AlreadyImported + Imported, got %+v", resFinal)
	}
	if _, serr := os.Lstat(resOld.DestinationPath); !os.IsNotExist(serr) {
		t.Fatalf("expected old 720p file removed, err=%v", serr)
	}
	if gotCount := countRegularFiles(env.recycleDir); gotCount != 1 {
		t.Fatalf("expected exactly 1 recycled file after final retry, got %d", gotCount)
	}
}

func TestImportRejectsMismatchedMoveCopyBeforeCommit(t *testing.T) {
	fixture := func(t *testing.T, st *store.Store, downloads, name string, now time.Time) (*importer.Importer, string) {
		t.Helper()
		source := filepath.Join(downloads, name)
		if err := os.WriteFile(source, []byte("source video"), 0o644); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-time.Hour)
		if err := os.Chtimes(source, old, old); err != nil {
			t.Fatal(err)
		}
		cfg := importer.DefaultConfig()
		cfg.AllowedDownloadDirs = []string{downloads}
		cfg.Clock = func() time.Time { return now }
		cfg.TransferHooks.Rename = func(from, to string) error {
			if filepath.Base(from) == name {
				return syscall.EXDEV
			}
			if strings.HasSuffix(from, importer.TempFileSuffix) {
				if err := os.WriteFile(from, []byte("copied video"), 0o644); err != nil {
					return err
				}
			}
			return os.Rename(from, to)
		}
		prober := funcProber(func(context.Context, string) (*domain.MediaInfo, error) {
			return &domain.MediaInfo{RuntimeSeconds: 3600}, nil
		})
		return importer.New(st, prober, nil, cfg), source
	}
	check := func(t *testing.T, source string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "differs from the move source") {
			t.Fatalf("import should report a mismatched copy, got %v", err)
		}
		if got, err := os.ReadFile(source); err != nil || string(got) != "source video" {
			t.Fatalf("source was not preserved: %q, %v", got, err)
		}
	}
	t.Run("movie", func(t *testing.T) {
		env := setupTestEnv(t)
		imp, source := fixture(t, env.store, env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-COPY.mkv", env.now)
		_, err := imp.ImportDownload(t.Context(), importer.ImportRequest{
			MovieID: env.movie.ID, SourcePath: source, Title: filepath.Base(source),
			Protocol: domain.ProtocolUsenet, TransferMode: importer.TransferModeMove, CanMoveFiles: true,
		})
		check(t, source, err)
		if rows, err := env.store.ReadQueries().ListMovieFilesByMovie(t.Context(), env.movie.ID); err != nil || len(rows) != 0 {
			t.Fatalf("mismatched copy must not be committed: rows=%+v, err=%v", rows, err)
		}
	})
	t.Run("episode", func(t *testing.T) {
		env := setupTVTestEnv(t)
		imp, source := fixture(t, env.store, env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-COPY.mkv", env.now)
		_, err := imp.ImportEpisodeDownload(t.Context(), importer.ImportEpisodeRequest{
			Series: env.series, Episodes: env.episodes, SourcePath: source, Naming: testTVNamingConfig(),
			Mode: importer.TransferModeMove, CanMoveFiles: true,
		})
		check(t, source, err)
		if rows, err := env.store.ReadQueries().ListEpisodeFilesBySeries(t.Context(), env.series.ID); err != nil || len(rows) != 0 {
			t.Fatalf("mismatched copy must not be committed: rows=%+v, err=%v", rows, err)
		}
	})
}

func TestMovieFirstPostCommitMoveUnlinkVerifiesPreTransferIdentity(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	src := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-FIRSTUNLINK.mkv")
	generateTestVideo(t, src, 3, oldTime)

	replacementPayload := []byte("brand-new-replacement-from-download-client")
	replaced := false

	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.TransferHooks = importer.TransferHooks{
			Rename: func(oldpath, newpath string) error {
				if filepath.Base(oldpath) == filepath.Base(src) {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				// Right when staging promotes to final destination (after copy has finished,
				// before DB commit and first post-commit source unlink), replace src with a new file.
				if strings.HasSuffix(oldpath, importer.TempFileSuffix) && !replaced {
					replaced = true
					if err := os.Rename(oldpath, newpath); err != nil {
						return err
					}
					if err := os.Remove(src); err != nil {
						return err
					}
					return os.WriteFile(src, replacementPayload, 0o644)
				}
				return os.Rename(oldpath, newpath)
			},
		}
	})

	_, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-movie-first-unlink-id",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-FIRSTUNLINK",
		SourcePath:   src,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		TransferMode: importer.TransferModeMove,
		CanMoveFiles: true,
	})
	if err != nil {
		t.Fatalf("ImportDownload failed: %v", err)
	}
	if !replaced {
		t.Fatalf("expected promotion hook to replace source before post-commit unlink")
	}
	got, rerr := os.ReadFile(src)
	if rerr != nil {
		t.Fatalf("expected replacement source file to survive first post-commit unlink: %v", rerr)
	}
	if !bytes.Equal(got, replacementPayload) {
		t.Fatalf("source file content changed unexpectedly: got %q", string(got))
	}
}

func TestMovieEXDEVMoveRetryRefusesSourceDeleteWhenDestinationRemoved(t *testing.T) {
	requireFFmpeg(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores read-only directory permissions")
	}

	for _, withRescan := range []bool{false, true} {
		name := "without_rescan"
		if withRescan {
			name = "with_rescan"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			env := setupTestEnv(t)
			oldTime := env.now.Add(-1 * time.Minute)

			dlSubDir := filepath.Join(env.downloadDir, "exdev-dest-removed")
			src := filepath.Join(dlSubDir, "Arrival.2016.1080p.WEB-DL.x264-MISSINGDEST.mkv")
			generateTestVideo(t, src, 3, oldTime)
			origBytes, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}

			// Make dlSubDir read-only after copy finishes so first post-commit source unlink fails.
			locked := false
			t.Cleanup(func() { _ = os.Chmod(dlSubDir, 0o755) })
			imp := newTestImporter(env, func(cfg *importer.Config) {
				cfg.TransferHooks = importer.TransferHooks{
					Rename: func(oldpath, newpath string) error {
						if filepath.Base(oldpath) == filepath.Base(src) {
							return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
						}
						if strings.HasSuffix(oldpath, importer.TempFileSuffix) && !locked {
							locked = true
							if err := os.Rename(oldpath, newpath); err != nil {
								return err
							}
							return os.Chmod(dlSubDir, 0o555)
						}
						return os.Rename(oldpath, newpath)
					},
				}
			})

			req := importer.ImportRequest{
				DownloadID:   "dl-exdev-missing-dest-" + name,
				Title:        "Arrival.2016.1080p.WEB-DL.x264-MISSINGDEST",
				SourcePath:   src,
				MovieID:      env.movie.ID,
				Protocol:     domain.ProtocolUsenet,
				TransferMode: importer.TransferModeMove,
				CanMoveFiles: true,
			}
			res1, err1 := imp.ImportDownload(ctx, req)
			if err1 == nil {
				t.Fatalf("expected post-commit source unlink failure on read-only dlSubDir")
			}

			// Remove the library copy before retrying, and optionally rescan to remove DB row too.
			if err := os.Remove(res1.DestinationPath); err != nil {
				t.Fatalf("remove library destination: %v", err)
			}
			if withRescan {
				if _, err := imp.RescanMovie(ctx, env.movie.ID); err != nil {
					t.Fatalf("RescanMovie: %v", err)
				}
			}

			// Restore dlSubDir writable and retry: source MUST NOT be deleted because library copy is gone.
			if err := os.Chmod(dlSubDir, 0o755); err != nil {
				t.Fatal(err)
			}
			req.TrackedDownload = res1.TrackedDownload
			_, errRetry := imp.ImportDownload(ctx, req)
			if errRetry == nil {
				t.Fatalf("expected retry to fail when library copy is missing")
			}
			gotSrc, rerr := os.ReadFile(src)
			if rerr != nil || !bytes.Equal(gotSrc, origBytes) {
				t.Fatalf("expected surviving source file intact, err=%v equal=%v", rerr, bytes.Equal(gotSrc, origBytes))
			}
		})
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

func TestMovieManualUpgradeResumesPendingCleanupAfterRecycleFix(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Initial manual (empty DownloadID) 720p import.
	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.720p.WEB-DL.x264-MANUALOLD.mkv")
	generateTestVideo(t, srcOld, 3, oldTime)
	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "",
		Title:      "Arrival.2016.720p.WEB-DL.x264-MANUALOLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial manual import: %v", err)
	}

	// Step 2: Manual 1080p upgrade with broken RecycleBinPath (regular file).
	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-MANUALNEW.mkv")
	generateTestVideo(t, srcNew, 4, oldTime)
	badRecycle := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badRecycle, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	impBad := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = badRecycle
	})
	_, errUpgrade := impBad.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-MANUALNEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if errUpgrade == nil {
		t.Fatalf("expected disposal failure with broken RecycleBinPath")
	}
	if _, serr := os.Lstat(resOld.DestinationPath); serr != nil {
		t.Fatalf("expected old 720p file still present before retry: %v", serr)
	}
	// Verify pending cleanup journal exists under the real settings key before retry.
	key := "importer:pending_cleanup:movie:" + itoa(int(env.movie.ID))
	rowBefore, qerr := env.store.ReadQueries().GetSetting(ctx, key)
	if qerr != nil || strings.TrimSpace(rowBefore.ValueJson) == "" || strings.TrimSpace(rowBefore.ValueJson) == "[]" {
		t.Fatalf("expected pending cleanup journal persisted at %q before retry, got row=%+v err=%v", key, rowBefore, qerr)
	}

	// Step 3: Fix RecycleBinPath and retry manual import (still DownloadID="").
	resRetry, errRetry := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-MANUALNEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if errRetry != nil {
		t.Fatalf("manual retry after fixing recycle bin failed: %v", errRetry)
	}
	if !resRetry.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on manual pending-cleanup retry")
	}
	if _, serr := os.Lstat(resOld.DestinationPath); !os.IsNotExist(serr) {
		t.Fatalf("expected old 720p file removed after manual retry, err=%v", serr)
	}
	// Verify pending cleanup journal is retired in DB.
	rowAfter, qerr := env.store.ReadQueries().GetSetting(ctx, key)
	if !errors.Is(qerr, sql.ErrNoRows) {
		t.Fatalf("expected pending cleanup journal %q deleted after retry, got row=%+v err=%v", key, rowAfter, qerr)
	}
}

func TestMoviePendingReplacedCleanupProtectsCurrentSameStemSubtitles(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Import A.mkv (720p).
	srcA := filepath.Join(env.downloadDir, "Arrival.2016.720p.WEB-DL.x264-STEMA.mkv")
	generateTestVideo(t, srcA, 3, oldTime)
	imp := newTestImporter(env)
	resA, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-stem-a",
		Title:      "Arrival.2016.720p.WEB-DL.x264-STEMA",
		SourcePath: srcA,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import A.mkv: %v", err)
	}

	// Step 2: Upgrade to B.mkv (1080p) with broken recycle bin -> A.mkv disposal is pending.
	srcB := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-STEMB.mkv")
	generateTestVideo(t, srcB, 4, oldTime)
	badRecycle := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badRecycle, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	impBad := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = badRecycle
	})
	resB, errB := impBad.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-stem-b",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-STEMB",
		SourcePath: srcB,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if errB == nil {
		t.Fatalf("expected disposal failure for A.mkv")
	}

	// Step 3: Before retrying B, install A.mp4 sharing stem A as the committed movie file
	// along with subtitle A.en.srt.
	stemA := strings.TrimSuffix(resA.DestinationPath, filepath.Ext(resA.DestinationPath))
	newAMP4 := stemA + ".mp4"
	if err := os.WriteFile(newAMP4, []byte("current-mp4-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	subPath := stemA + ".en.srt"
	if err := os.WriteFile(subPath, []byte("1\n00:00:01,000 --> 00:00:02,000\nKeep me!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	relAMP4, err := filepath.Rel(env.movie.Path, newAMP4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:      env.movie.ID,
		RelativePath: relAMP4,
		Path:         newAMP4,
		Size:         17,
		DateAdded:    env.now.Format(time.RFC3339Nano),
		QualityJson:  `{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080},"revision":{"version":1,"real":0}}`,
	}); err != nil {
		t.Fatalf("CreateMovieFile A.mp4: %v", err)
	}

	// Step 4: Retry B with RecycleBinPath disabled so the direct deletion + shared-stem
	// orphan-subtitle guard (hasCommittedSameDirStem) is actually exercised.
	impNoRecycle := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = ""
	})
	_, errRetry := impNoRecycle.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:      "dl-stem-b",
		Title:           "Arrival.2016.1080p.WEB-DL.x264-STEMB",
		SourcePath:      srcB,
		MovieID:         env.movie.ID,
		Protocol:        domain.ProtocolTorrent,
		TrackedDownload: resB.TrackedDownload,
	})
	if errRetry != nil {
		t.Fatalf("retry B with direct deletion failed: %v", errRetry)
	}
	if _, serr := os.Lstat(resA.DestinationPath); !os.IsNotExist(serr) {
		t.Fatalf("expected old A.mkv deleted, err=%v", serr)
	}
	if _, serr := os.Stat(newAMP4); serr != nil {
		t.Fatalf("expected current A.mp4 preserved: %v", serr)
	}
	if _, serr := os.Stat(subPath); serr != nil {
		t.Fatalf("expected current A.en.srt preserved when A.mp4 shares stem: %v", serr)
	}
}

type chmodAfterProbe struct {
	inner      mediainfo.Prober
	targetPath string
}

func (p *chmodAfterProbe) Probe(ctx context.Context, path string) (*domain.MediaInfo, error) {
	info, err := p.inner.Probe(ctx, path)
	if err != nil {
		return nil, err
	}
	if filepath.Base(path) == filepath.Base(p.targetPath) {
		if cerr := os.Chmod(path, 0o000); cerr != nil {
			return nil, cerr
		}
	}
	return info, nil
}

func TestMovieMoveFailsClosedWhenSourceIdentityCaptureFails(t *testing.T) {
	requireFFmpeg(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 0000 permissions")
	}
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	src := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-IDFAIL.mkv")
	generateTestVideo(t, src, 3, oldTime)
	t.Cleanup(func() { _ = os.Chmod(src, 0o644) })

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

	prober := &chmodAfterProbe{inner: mediainfo.NewFFProbe(), targetPath: src}
	imp := importer.New(env.store, prober, organizer.NewBuilder(cfg.NamingConfig), cfg)

	_, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-movie-id-capture-fail",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-IDFAIL",
		SourcePath:   src,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		TransferMode: importer.TransferModeMove,
		CanMoveFiles: true,
	})
	if err == nil {
		t.Fatalf("expected move import to fail closed when source identity capture fails")
	}
	if !strings.Contains(err.Error(), "inspect source file") || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected source identity inspection permission error, got: %v", err)
	}
	files, ferr := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if ferr != nil {
		t.Fatal(ferr)
	}
	if len(files) != 0 {
		t.Fatalf("expected 0 committed movie_files after identity capture failure, got %d", len(files))
	}
	history, herr := env.store.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: env.movie.ID, Valid: true})
	if herr != nil {
		t.Fatal(herr)
	}
	if len(history) != 0 {
		t.Fatalf("expected 0 history rows after identity capture failure, got %d", len(history))
	}
}

func TestMovieImportKeepsReplacementRecoverableAfterInspectionError(t *testing.T) {
	requireFFmpeg(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 0000 permissions")
	}
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Import 720p movie file.
	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.720p.WEB-DL.x264-INSPOLD.mkv")
	generateTestVideo(t, srcOld, 3, oldTime)
	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-movie-insp-old",
		Title:      "Arrival.2016.720p.WEB-DL.x264-INSPOLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}

	// Step 2: Make old 720p file unreadable so captureFileIdentity fails during upgrade prep.
	if err := os.Chmod(resOld.DestinationPath, 0o000); err != nil {
		t.Fatalf("chmod 0000 old file: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(resOld.DestinationPath, 0o644) })

	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-INSPNEW.mkv")
	generateTestVideo(t, srcNew, 4, oldTime)
	_, errUpgrade := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-movie-insp-new",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-INSPNEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if errUpgrade == nil || !errors.Is(errUpgrade, os.ErrPermission) {
		t.Fatalf("expected permission error inspecting replaced movie file, got: %v", errUpgrade)
	}

	// Old movie_file row MUST remain in DB (not committed away without a cleanup journal).
	filesBefore, err := env.store.ReadQueries().ListMovieFilesByMovie(ctx, env.movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(filesBefore) != 1 || filesBefore[0].ID != resOld.MovieFile.ID {
		t.Fatalf("expected original movie_file row %d preserved before retry, got %+v", resOld.MovieFile.ID, filesBefore)
	}

	// Step 3: Restore permissions and retry upgrade -> succeeds and disposes old 720p file.
	if err := os.Chmod(resOld.DestinationPath, 0o644); err != nil {
		t.Fatalf("restore chmod: %v", err)
	}
	resRetry, errRetry := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "dl-movie-insp-new",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-INSPNEW",
		SourcePath: srcNew,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if errRetry != nil {
		t.Fatalf("retry upgrade after restoring permissions failed: %v", errRetry)
	}
	if _, serr := os.Lstat(resOld.DestinationPath); !os.IsNotExist(serr) {
		t.Fatalf("expected old 720p file disposed after retry, err=%v", serr)
	}
	if _, serr := os.Stat(resRetry.DestinationPath); serr != nil {
		t.Fatalf("expected new 1080p file present: %v", serr)
	}
}

func TestMovieManualMovePersistsBackupOnlyCleanupAcrossRetry(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Initial manual import of 1080p WEB-DL.
	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-BAKOLD.mkv")
	generateTestVideo(t, srcOld, 3, oldTime)
	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: "",
		Title:      "Arrival.2016.1080p.WEB-DL.x264-BAKOLD",
		SourcePath: srcOld,
		MovieID:    env.movie.ID,
		Protocol:   domain.ProtocolTorrent,
	})
	if err != nil {
		t.Fatalf("initial manual import: %v", err)
	}

	// Step 2: Same-path manual MOVE upgrade (same quality -> same destination path -> backupTmp created).
	// Use a broken RecycleBinPath so promoting & moving source succeed, while disposing backupTmp fails.
	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-BAKNEW.mkv")
	generateTestVideo(t, srcNew, 5, oldTime)
	newSize := statSize(t, srcNew)
	badRecycle := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badRecycle, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	impBad := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = badRecycle
	})
	_, errUpgrade := impBad.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-BAKNEW",
		SourcePath:   srcNew,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		TransferMode: importer.TransferModeMove,
		CanMoveFiles: true,
	})
	if errUpgrade == nil {
		t.Fatalf("expected backup disposal failure with broken RecycleBinPath")
	}

	// Source was moved away, new dest is committed, backup remains on disk, and journal MUST exist.
	if _, serr := os.Lstat(srcNew); !os.IsNotExist(serr) {
		t.Fatalf("expected manual move source removed during promotion, err=%v", serr)
	}
	if got := statSize(t, resOld.DestinationPath); got != newSize {
		t.Fatalf("expected promoted dest size %d, got %d", newSize, got)
	}
	bakMatches, err := filepath.Glob(resOld.DestinationPath + ".*" + importer.BackupFileSuffix)
	if err != nil || len(bakMatches) != 1 {
		t.Fatalf("expected 1 leftover backup file for %q, got %v (err=%v)", resOld.DestinationPath, bakMatches, err)
	}
	key := "importer:pending_cleanup:movie:" + itoa(int(env.movie.ID))
	rowBefore, qerr := env.store.ReadQueries().GetSetting(ctx, key)
	if qerr != nil || strings.TrimSpace(rowBefore.ValueJson) == "" || strings.TrimSpace(rowBefore.ValueJson) == "[]" {
		t.Fatalf("expected backup-only pending cleanup journal persisted at %q, got row=%+v err=%v", key, rowBefore, qerr)
	}

	retryReq := importer.ImportRequest{
		Title:        "Arrival.2016.1080p.WEB-DL.x264-BAKNEW",
		SourcePath:   srcNew,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		TransferMode: importer.TransferModeMove,
		CanMoveFiles: true,
	}
	savedDest := resOld.DestinationPath + ".saved"
	if err := os.Rename(resOld.DestinationPath, savedDest); err != nil {
		t.Fatal(err)
	}
	if _, err := imp.ImportDownload(ctx, retryReq); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), resOld.DestinationPath) {
		t.Fatalf("empty manual retry should report its missing retained copy, got %v", err)
	}
	if _, err := os.Lstat(bakMatches[0]); err != nil {
		t.Fatalf("retry without retained copy should preserve the backup: %v", err)
	}
	if err := os.Rename(savedDest, resOld.DestinationPath); err != nil {
		t.Fatal(err)
	}
	resRetry, errRetry := imp.ImportDownload(ctx, retryReq)
	if errRetry != nil {
		t.Fatalf("manual backup-only cleanup retry failed: %v", errRetry)
	}
	if !resRetry.AlreadyImported {
		t.Fatalf("expected AlreadyImported=true on manual backup-only cleanup retry")
	}
	if _, serr := os.Lstat(bakMatches[0]); !os.IsNotExist(serr) {
		t.Fatalf("expected backup file %q disposed after retry, err=%v", bakMatches[0], serr)
	}
	if _, qerr := env.store.ReadQueries().GetSetting(ctx, key); !errors.Is(qerr, sql.ErrNoRows) {
		t.Fatalf("expected pending cleanup journal %q retired after retry, got err=%v", key, qerr)
	}
}

func TestMoviePendingBackupPreservedWhenPromotedDestMutatedOnRetryAndRescan(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	oldTime := env.now.Add(-1 * time.Minute)

	// Step 1: Initial movie import so same-path upgrade produces a tagged recovery backup.
	srcOld := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-MUTOLD.mkv")
	generateTestVideo(t, srcOld, 2, oldTime)
	imp := newTestImporter(env)
	resOld, err := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-mut-old",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-MUTOLD",
		SourcePath:   srcOld,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		TransferMode: importer.TransferModeCopy,
		CanMoveFiles: true,
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	origBytes, err := os.ReadFile(resOld.DestinationPath)
	if err != nil {
		t.Fatalf("read original dest: %v", err)
	}

	// Step 2: Same-path upgrade with broken RecycleBinPath so backup disposal fails and
	// a pendingCleanupKindReplaced action with KeepIdentity is persisted.
	srcNew := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-MUTNEW.mkv")
	generateTestVideo(t, srcNew, 3, oldTime)

	brokenRecycle := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(brokenRecycle, []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	impBad := newTestImporter(env, func(cfg *importer.Config) {
		cfg.RecycleBinPath = brokenRecycle
	})
	_, errUpgrade := impBad.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-mut-new",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-MUTNEW",
		SourcePath:   srcNew,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		TransferMode: importer.TransferModeCopy,
		CanMoveFiles: true,
	})
	if errUpgrade == nil {
		t.Fatalf("expected backup disposal failure with broken RecycleBinPath")
	}

	bakMatches, err := filepath.Glob(resOld.DestinationPath + ".*" + importer.BackupFileSuffix)
	if err != nil || len(bakMatches) != 1 {
		t.Fatalf("expected 1 leftover backup file, got %v (err=%v)", bakMatches, err)
	}
	bakPath := bakMatches[0]

	// Step 3: Mutate the promoted destination file so it no longer matches KeepIdentity.
	mutatedVideo := filepath.Join(t.TempDir(), "mutated.mkv")
	generateTestVideo(t, mutatedVideo, 4, env.now)
	mutatedBytes, err := os.ReadFile(mutatedVideo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resOld.DestinationPath, mutatedBytes, 0o644); err != nil {
		t.Fatalf("mutate promoted dest: %v", err)
	}

	// Step 4: RescanMovie must NOT blindly dispose the pending-tracked backup.
	if _, err := imp.RescanMovie(ctx, env.movie.ID); err != nil {
		t.Fatalf("RescanMovie with mutated dest and pending backup failed: %v", err)
	}
	if gotBak, rerr := os.ReadFile(bakPath); rerr != nil || !bytes.Equal(gotBak, origBytes) {
		t.Fatalf("RescanMovie deleted or altered pending-tracked backup %q: err=%v len=%d want=%d", bakPath, rerr, len(gotBak), len(origBytes))
	}

	// Step 5: Retry ImportDownload with fixed RecycleBinPath must fail KeepIdentity verification
	// and preserve the backup file and pending cleanup journal.
	_, errRetry := imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID:   "dl-mut-new",
		Title:        "Arrival.2016.1080p.WEB-DL.x264-MUTNEW",
		SourcePath:   srcNew,
		MovieID:      env.movie.ID,
		Protocol:     domain.ProtocolUsenet,
		TransferMode: importer.TransferModeCopy,
		CanMoveFiles: true,
	})
	if errRetry == nil {
		t.Fatalf("expected retry to refuse disposing backup when promoted destination was mutated")
	}
	if gotBak, rerr := os.ReadFile(bakPath); rerr != nil || !bytes.Equal(gotBak, origBytes) {
		t.Fatalf("retry deleted or altered pending-tracked backup %q: err=%v len=%d want=%d", bakPath, rerr, len(gotBak), len(origBytes))
	}
	key := "importer:pending_cleanup:movie:" + itoa(int(env.movie.ID))
	rowAfter, qerr := env.store.ReadQueries().GetSetting(ctx, key)
	if qerr != nil || strings.TrimSpace(rowAfter.ValueJson) == "" || strings.TrimSpace(rowAfter.ValueJson) == "[]" {
		t.Fatalf("expected pending cleanup journal %q preserved after KeepIdentity mismatch, got row=%+v err=%v", key, rowAfter, qerr)
	}
}
