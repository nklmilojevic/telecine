package importer_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func importOnce(t *testing.T, imp *importer.Importer, env *testEnv, id, source string, mode importer.TransferMode) *importer.ImportResult {
	t.Helper()
	res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: id, Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
		SourcePath: source, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: mode,
	})
	if err != nil {
		t.Fatalf("import %s: %v", id, err)
	}
	return res
}

func TestARetryWhoseLibraryCopyIsGoneImportsAgain(t *testing.T) {
	for _, id := range []string{"dl-1", "dl-other"} {
		t.Run(id, func(t *testing.T) {
			env := setupTestEnv(t)
			imp := newTestImporter(env)
			src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
			generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
			first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
			if err := os.Remove(first.DestinationPath); err != nil {
				t.Fatal(err)
			}
			res := importOnce(t, imp, env, id, filepath.Dir(src), importer.TransferModeCopy)
			if res.AlreadyImported || res.Transfer.AlreadyPresent {
				t.Fatal("a retry whose library copy is gone was reported as already imported")
			}
			if !bytes.Equal(readFile(t, res.DestinationPath), readFile(t, src)) {
				t.Fatal("the retry did not restore the library copy")
			}
		})
	}
}

func TestARetryFollowsTheLibraryCopyWhenItWasRenamed(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
	renamed := filepath.Join(filepath.Dir(first.DestinationPath), "renamed.mkv")
	if err := os.Rename(first.DestinationPath, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriterDB().Exec(`UPDATE movie_files SET path = ?, relative_path = 'renamed.mkv'`, renamed); err != nil {
		t.Fatal(err)
	}
	res := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
	if !res.AlreadyImported || res.DestinationPath != renamed {
		t.Fatalf("retry after a rename: already=%v dest=%q", res.AlreadyImported, res.DestinationPath)
	}
}

func TestARetryOfASupersededDownloadIsAlreadyImported(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	old := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, old, 2, env.now.Add(-time.Minute))
	importOnce(t, imp, env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, next, 3, env.now.Add(-time.Minute))
	upgrade := importOnce(t, imp, env, "dl-new", filepath.Dir(next), importer.TransferModeCopy)
	res := importOnce(t, imp, env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	if !res.AlreadyImported {
		t.Fatal("a download an upgrade superseded was imported again")
	}
	if !bytes.Equal(readFile(t, upgrade.DestinationPath), readFile(t, next)) {
		t.Fatal("the upgrade's library file changed")
	}
}

func TestAReusedDownloadDirectoryWithANewVideoIsImported(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	dir := filepath.Join(env.downloadDir, "Arrival")
	first := filepath.Join(dir, "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, first, 2, env.now.Add(-time.Minute))
	importOnce(t, imp, env, "dl-1", dir, importer.TransferModeMove)
	if _, err := os.Lstat(first); !os.IsNotExist(err) {
		t.Fatalf("move left its source: %v", err)
	}
	second := filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, second, 3, env.now.Add(-time.Minute))
	want := readFile(t, second)
	res := importOnce(t, imp, env, "dl-2", dir, importer.TransferModeCopy)
	if res.AlreadyImported || res.Transfer.AlreadyPresent {
		t.Fatal("a new video in a reused download directory was reported as already imported")
	}
	if !bytes.Equal(readFile(t, res.DestinationPath), want) {
		t.Fatal("the new video was not imported")
	}
}

func TestASymlinkBelowARootBlocksTheImport(t *testing.T) {
	t.Run("movie folder", func(t *testing.T) {
		env := setupTestEnv(t)
		movieDir := filepath.Join(env.rootDir, "Arrival (2016)")
		real := filepath.Join(env.rootDir, "elsewhere")
		if err := os.Rename(movieDir, real); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, movieDir); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
		generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
		_, err := newTestImporter(env).ImportDownload(context.Background(), importer.ImportRequest{
			DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
			SourcePath: filepath.Dir(src), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeCopy,
		})
		if !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("import = %v, want ErrPathTraversal", err)
		}
		if entries, _ := os.ReadDir(real); len(entries) != 0 {
			t.Fatalf("wrote through the symlinked movie folder: %v", entries)
		}
	})
	t.Run("download path", func(t *testing.T) {
		env := setupTestEnv(t)
		src := filepath.Join(env.downloadDir, "real", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
		generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
		link := filepath.Join(env.downloadDir, "link")
		if err := os.Symlink(filepath.Dir(src), link); err != nil {
			t.Fatal(err)
		}
		_, err := newTestImporter(env).ImportDownload(context.Background(), importer.ImportRequest{
			DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
			SourcePath: link, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
		})
		if !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("import = %v, want ErrPathTraversal", err)
		}
		if _, err := os.Lstat(src); err != nil {
			t.Fatalf("source behind the symlink: %v", err)
		}
	})
}

// legacyBackup parks the movie's library file as the pre-journal importer
// did, tagged with its catalog row, and returns the backup's path.
func legacyBackup(t *testing.T, env *testEnv, res *importer.ImportResult) string {
	t.Helper()
	bak := res.DestinationPath + ".id" + strconv.FormatInt(res.MovieFile.ID, 10) + importer.BackupFileSuffix
	if err := os.Rename(res.DestinationPath, bak); err != nil {
		t.Fatal(err)
	}
	return bak
}

func TestRescanKeepsARowWhoseFileIsOnlyALegacyBackup(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
	bak := legacyBackup(t, env, first)
	want := readFile(t, bak)

	res, err := imp.RescanMovie(context.Background(), env.movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("rescan removed rows %v whose file is a legacy backup", res.Removed)
	}
	if len(res.Kept) == 0 || !strings.Contains(res.Kept[0].String(), bak) {
		t.Fatalf("kept = %+v, want the backup reported", res.Kept)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(context.Background(), env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != first.MovieFile.ID {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if !bytes.Equal(readFile(t, bak), want) {
		t.Fatal("the backup changed")
	}
	if _, err := os.Lstat(first.DestinationPath); !os.IsNotExist(err) {
		t.Fatalf("rescan restored the backup without proof: %v", err)
	}
}

func TestRescanDoesNotTakeAFileBesideALegacyBackupAsTheRow(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
	legacyBackup(t, env, first)
	// An uncommitted replacement the old importer published at the name.
	generateTestVideo(t, first.DestinationPath, 3, env.now.Add(-time.Minute))

	res, err := imp.RescanMovie(context.Background(), env.movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 0 || len(res.Removed) != 0 || len(res.Kept) == 0 {
		t.Fatalf("rescan = %+v, want the row left alone and reported", res)
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(context.Background(), env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].Size != first.MovieFile.Size {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
}

func TestAnImportWaitsForLegacyCleanupStartupCouldNotConvert(t *testing.T) {
	env := setupTestEnv(t)
	if _, err := env.store.WriterDB().Exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '{not json', '')`,
		"importer:pending_cleanup:movie:"+strconv.FormatInt(env.movie.ID, 10)); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	res, err := newTestImporter(env).ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
		SourcePath: filepath.Dir(src), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
	})
	if !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("import = %v, want ErrLegacyCleanupPending", err)
	}
	if res == nil || res.TrackedDownload == nil || len(res.TrackedDownload.StatusMessages) == 0 {
		t.Fatal("the reason was not surfaced on the tracked download")
	}
	if _, err := os.Lstat(src); err != nil {
		t.Fatalf("source: %v", err)
	}
	if _, err := imp(env).RescanMovie(context.Background(), env.movie.ID); !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("rescan = %v, want ErrLegacyCleanupPending", err)
	}
}

func imp(env *testEnv) *importer.Importer { return newTestImporter(env) }

func TestAMoveCopiesWhenTheFilesystemCannotHardLink(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EPERM, syscall.ENOTSUP, syscall.EMLINK} {
		t.Run(errno.Error(), func(t *testing.T) {
			env := setupTestEnv(t)
			imp := newTestImporter(env, func(cfg *importer.Config) {
				cfg.FS = hookfs.New(func(op, from, to string) error {
					if op == "link" {
						return &os.LinkError{Op: op, Old: from, New: to, Err: errno}
					}
					return nil
				})
			})
			src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
			generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
			want := readFile(t, src)
			res := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeMove)
			if !bytes.Equal(readFile(t, res.DestinationPath), want) {
				t.Fatal("the library copy does not hold the download")
			}
			if _, err := os.Lstat(src); !os.IsNotExist(err) {
				t.Fatalf("the moved source is still there: %v", err)
			}
		})
	}
	t.Run("other link errors still fail", func(t *testing.T) {
		env := setupTestEnv(t)
		imp := newTestImporter(env, func(cfg *importer.Config) {
			cfg.FS = hookfs.New(func(op, from, to string) error {
				if op == "link" {
					return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EIO}
				}
				return nil
			})
		})
		src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
		generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
		if _, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
			DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
			SourcePath: filepath.Dir(src), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
		}); !errors.Is(err, syscall.EIO) {
			t.Fatalf("import = %v, want the I/O error", err)
		}
		if _, err := os.Lstat(src); err != nil {
			t.Fatalf("source: %v", err)
		}
	})
}

// A link the filesystem cannot make (no hard links, or the source has the
// most it allows) is replaced by a copy, which places the whole video. The
// placement is checked again as a copy before that copy starts, so one the
// destination has no room for is blocked: nothing is placed and the source
// stays.
func TestAFallbackCopyIsCheckedAsACopyBeforeItStarts(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EPERM, syscall.EMLINK} {
		t.Run(errno.Error(), func(t *testing.T) {
			env := setupTestEnv(t)
			imp := newTestImporter(env, func(cfg *importer.Config) {
				cfg.FS = hookfs.New(func(op, from, to string) error {
					if op == "link" {
						return &os.LinkError{Op: op, Old: from, New: to, Err: errno}
					}
					return nil
				})
			})
			src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
			generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
			noRoom := errors.New("no room for a copy")
			var checked []importer.TransferMode
			res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
				DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
				SourcePath: filepath.Dir(src), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeHardlink,
				CheckPlacement: func(_ context.Context, p importer.Placement) error {
					checked = append(checked, p.Mode)
					if p.Mode == importer.TransferModeCopy {
						return noRoom
					}
					return nil
				},
			})
			if !errors.Is(err, noRoom) {
				t.Fatalf("import = %v, want the copy's placement refused", err)
			}
			if len(checked) != 2 || checked[0] != importer.TransferModeHardlink || checked[1] != importer.TransferModeCopy {
				t.Fatalf("placements checked = %v, want the link, then the copy", checked)
			}
			if res == nil || res.TrackedDownload == nil || res.TrackedDownload.State != domain.TrackedDownloadStateImportBlocked {
				t.Fatalf("result = %+v, want the import blocked", res)
			}
			if _, err := os.Lstat(src); err != nil {
				t.Fatalf("source: %v", err)
			}
			if entries, err := os.ReadDir(env.movie.Path); err != nil || len(entries) != 0 {
				t.Fatalf("movie folder = %v, %v; want it readable and empty", entries, err)
			}
		})
	}
}

func TestARetryOfAPreJournalHardLinkImportIsAlreadyImported(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeHardlink)
	// An import made before the journal left no file_ops receipt.
	if _, err := env.store.WriterDB().Exec(`DELETE FROM file_ops`); err != nil {
		t.Fatal(err)
	}
	res := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeHardlink)
	if !res.AlreadyImported || res.MovieFile.ID != first.MovieFile.ID {
		t.Fatalf("retry: already=%v file=%d, want the existing file %d", res.AlreadyImported, res.MovieFile.ID, first.MovieFile.ID)
	}
	if entries, _ := os.ReadDir(env.recycleDir); len(entries) != 0 {
		t.Fatalf("the retry recycled a hard link of its own source: %v", entries)
	}
	if !sameTestFile(t, src, first.DestinationPath) {
		t.Fatal("the library file is no longer the download's hard link")
	}
}

// syncSpy records the directories synced through it.
type syncSpy struct {
	fsjournal.FS
	mu     sync.Mutex
	synced []string
	// onSync, when set, runs as each directory is synced.
	onSync func(dir string)
}

type syncSpyDir struct {
	fsjournal.Dir
	s *syncSpy
}

func (s *syncSpy) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := s.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return syncSpyDir{Dir: d, s: s}, nil
}

func (d syncSpyDir) OpenDir(name string) (fsjournal.Dir, error) {
	n, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return syncSpyDir{Dir: n, s: d.s}, nil
}

func (d syncSpyDir) unwrap(o fsjournal.Dir) fsjournal.Dir {
	if w, ok := o.(syncSpyDir); ok {
		return w.Dir
	}
	return o
}

func (d syncSpyDir) Link(o string, nd fsjournal.Dir, n string) error {
	return d.Dir.Link(o, d.unwrap(nd), n)
}

func (d syncSpyDir) RenameNoReplace(o string, nd fsjournal.Dir, n string) error {
	return d.Dir.RenameNoReplace(o, d.unwrap(nd), n)
}

func (d syncSpyDir) Rename(o string, nd fsjournal.Dir, n string) error {
	return d.Dir.Rename(o, d.unwrap(nd), n)
}

func (d syncSpyDir) Sync() error {
	d.s.mu.Lock()
	d.s.synced = append(d.s.synced, d.Name())
	onSync := d.s.onSync
	d.s.mu.Unlock()
	if onSync != nil {
		onSync(d.Name())
	}
	return d.Dir.Sync()
}

func TestARecycleBinCreatedForAnUpgradeIsDurable(t *testing.T) {
	env := setupTestEnv(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "new", "recycle")
	spy := &syncSpy{FS: fsjournal.OS{}}
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = bin; cfg.FS = spy })
	old := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, old, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	// Each directory naming the bin is synced while the catalog still names
	// the old file: before the upgrade's commit, which may depend on it.
	// A sync counts only once the directory names the child created in it.
	beforeCommit := make(map[string]bool)
	child := map[string]string{base: filepath.Join(base, "new"), filepath.Join(base, "new"): bin}
	spy.onSync = func(dir string) {
		created, ok := child[dir]
		if !ok || beforeCommit[dir] {
			return
		}
		if info, err := os.Lstat(created); err != nil || !info.IsDir() {
			return
		}
		rows, err := env.store.ReadQueries().ListMovieFilesByMovie(context.Background(), env.movie.ID)
		beforeCommit[dir] = err == nil && len(rows) == 1 && rows[0].ID == first.MovieFile.ID
	}
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, next, 3, env.now.Add(-time.Minute))
	importOnce(t, imp, env, "dl-new", filepath.Dir(next), importer.TransferModeCopy)
	for _, dir := range []string{base, filepath.Join(base, "new")} {
		if !slices.Contains(spy.synced, dir) {
			t.Errorf("%q, which names a directory created for the bin, was never synced", dir)
		}
		if !beforeCommit[dir] {
			t.Errorf("%q, which names a directory created for the bin, was not synced before the upgrade committed", dir)
		}
	}
}

// upgradeWithSubtitles imports old then next without a recycle bin, with the
// given extra files written beside the first library file before the
// upgrade, and returns both results.
func upgradeWithSubtitles(t *testing.T, env *testEnv, oldFormat, newFormat, oldTitle, newTitle string, beside func(dest string), opts ...func(*importer.Config)) (*importer.ImportResult, *importer.ImportResult, error) {
	t.Helper()
	cfgFor := func(format string) func(*importer.Config) {
		return func(cfg *importer.Config) {
			cfg.RecycleBinPath = ""
			if format != "" {
				cfg.NamingConfig.StandardMovieFormat = format
			}
		}
	}
	old := filepath.Join(env.downloadDir, "A", oldTitle+".mkv")
	generateTestVideo(t, old, 2, env.now.Add(-time.Minute))
	first := importOnce(t, newTestImporter(env, cfgFor(oldFormat)), env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	beside(first.DestinationPath)
	next := filepath.Join(env.downloadDir, "B", newTitle+".mkv")
	generateTestVideo(t, next, 3, env.now.Add(-time.Minute))
	res, err := newTestImporter(env, append([]func(*importer.Config){cfgFor(newFormat)}, opts...)...).ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-new", Title: newTitle, SourcePath: filepath.Dir(next), MovieID: env.movie.ID,
		Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeCopy,
	})
	return first, res, err
}

func writeSub(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

const byGroup = "{Movie Title} ({Release Year}) {Release Group}"

func stem(p string) string { return strings.TrimSuffix(p, filepath.Ext(p)) }

func TestAnExactPathUpgradeKeepsTheSubtitles(t *testing.T) {
	env := setupTestEnv(t)
	var sub string
	_, res, err := upgradeWithSubtitles(t, env, "", "", "Arrival.2016.1080p.WEB-DL.x264-OLD", "Arrival.2016.1080p.WEB-DL.x264-NEW",
		func(dest string) { sub = stem(dest) + ".en.srt"; writeSub(t, sub) })
	if err != nil {
		t.Fatal(err)
	}
	if stem(res.DestinationPath)+".en.srt" != sub {
		t.Fatalf("not an exact-path upgrade: %q", res.DestinationPath)
	}
	if _, err := os.Lstat(sub); err != nil {
		t.Fatalf("the replacement's subtitle was deleted: %v", err)
	}
}

func TestAnUpgradeKeepsSubtitlesOfItsLongerNamedReplacement(t *testing.T) {
	env := setupTestEnv(t)
	var ownSub, newSub string
	_, res, err := upgradeWithSubtitles(t, env, "{Movie Title} ({Release Year})", "{Movie Title} ({Release Year}).Extended",
		"Arrival.2016.720p.WEB-DL.x264-OLD", "Arrival.2016.1080p.WEB-DL.x264-NEW",
		func(dest string) {
			ownSub = stem(dest) + ".en.srt"
			newSub = stem(dest) + ".Extended.en.srt"
			writeSub(t, ownSub)
			writeSub(t, newSub)
		})
	if err != nil {
		t.Fatal(err)
	}
	if stem(res.DestinationPath)+".en.srt" != newSub {
		t.Fatalf("replacement at %q", res.DestinationPath)
	}
	if _, err := os.Lstat(newSub); err != nil {
		t.Fatalf("the replacement's own subtitle was deleted: %v", err)
	}
	if _, err := os.Lstat(ownSub); !os.IsNotExist(err) {
		t.Fatalf("the replaced video's subtitle survived: %v", err)
	}
}

func TestAnUpgradeLeavesASymlinkedSubtitleAlone(t *testing.T) {
	env := setupTestEnv(t)
	target := filepath.Join(env.downloadDir, "elsewhere.srt")
	writeSub(t, target)
	var link string
	_, _, err := upgradeWithSubtitles(t, env, byGroup, byGroup, "Arrival.2016.720p.WEB-DL.x264-OLD", "Arrival.2016.1080p.WEB-DL.x264-NEW",
		func(dest string) {
			link = stem(dest) + ".en.srt"
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		})
	if err != nil {
		t.Fatalf("a symlinked subtitle blocked the upgrade: %v", err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlinked subtitle: %v", err)
	}
}

func TestAnUpgradeKeepsSubtitlesWhenRetiringTheirVideoIsRefused(t *testing.T) {
	env := setupTestEnv(t)
	var oldDest, sub string
	_, res, err := upgradeWithSubtitles(t, env, byGroup, byGroup, "Arrival.2016.720p.WEB-DL.x264-OLD", "Arrival.2016.1080p.WEB-DL.x264-NEW",
		func(dest string) { oldDest = dest; sub = stem(dest) + ".en.srt"; writeSub(t, sub) },
		func(cfg *importer.Config) {
			cfg.FS = hookfs.New(func(op, from, to string) error {
				if op == "rename" && from == oldDest && fsjournal.IsHoldDir(filepath.Base(filepath.Dir(to))) {
					// The old video changes after it was recorded.
					later := env.now.Add(time.Hour)
					return os.Chtimes(from, later, later)
				}
				return nil
			})
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Kept) == 0 {
		t.Fatal("the refused retirement was not reported")
	}
	warned := false
	for _, m := range res.TrackedDownload.StatusMessages {
		warned = warned || m.Title == "File kept"
	}
	if !warned || res.TrackedDownload.State != domain.TrackedDownloadStateImported {
		t.Fatalf("state %s, messages %+v: the kept file is not shown on the imported download", res.TrackedDownload.State, res.TrackedDownload.StatusMessages)
	}
	if _, err := os.Lstat(oldDest); err != nil {
		t.Fatalf("the refused video: %v", err)
	}
	if _, err := os.Lstat(sub); err != nil {
		t.Fatalf("the subtitle of a video that was kept was deleted: %v", err)
	}
}

func TestAnUpgradeKeepsSubtitlesOfAReplacementLongerOnlyOnceCaseFolded(t *testing.T) {
	env := setupTestEnv(t)
	// The Kelvin sign is three bytes but folds to the one-byte "k", so
	// "K.a" is the longer name to the subtitle scanner.
	var newSub string
	_, res, err := upgradeWithSubtitles(t, env, "\u212a", "K.a",
		"Arrival.2016.720p.WEB-DL.x264-OLD", "Arrival.2016.1080p.WEB-DL.x264-NEW",
		func(dest string) {
			newSub = filepath.Join(filepath.Dir(dest), "K.a.en.srt")
			writeSub(t, newSub)
		})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(res.DestinationPath) != "K.a.mkv" {
		t.Fatalf("replacement at %q", res.DestinationPath)
	}
	if _, err := os.Lstat(newSub); err != nil {
		t.Fatalf("the replacement's own subtitle was deleted: %v", err)
	}
}

func TestADownloadRewrittenInPlaceIsNotTakenAsImported(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)

	// The client rewrites the file in place: same inode, length and mtime,
	// different bytes.
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	data := readFile(t, src)
	data[len(data)/2] ^= 0xff
	f, err := os.OpenFile(src, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := os.Chtimes(src, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-2", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
		SourcePath: filepath.Dir(src), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeCopy,
	})
	if res != nil && res.AlreadyImported {
		t.Fatal("a download rewritten in place was taken as already imported")
	}
	// The rewritten download is imported afresh, with its new bytes.
	if err != nil || res == nil || res.DestinationPath == "" {
		t.Fatalf("import of the rewritten download = %+v, %v", res, err)
	}
	if !bytes.Equal(readFile(t, res.DestinationPath), data) {
		t.Fatal("the library does not hold the rewritten download's bytes")
	}
}

func TestARetryOfADownloadUpgradedAfterARenameIsAlreadyImported(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	old := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, old, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	renamed := filepath.Join(filepath.Dir(first.DestinationPath), "renamed.mkv")
	if err := os.Rename(first.DestinationPath, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriterDB().Exec(`UPDATE movie_files SET path = ?, relative_path = 'renamed.mkv'`, renamed); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, next, 3, env.now.Add(-time.Minute))
	upgrade := importOnce(t, imp, env, "dl-new", filepath.Dir(next), importer.TransferModeCopy)
	res := importOnce(t, imp, env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	if !res.AlreadyImported {
		t.Fatal("the original download replaced the upgrade that superseded its renamed file")
	}
	if !bytes.Equal(readFile(t, upgrade.DestinationPath), readFile(t, next)) {
		t.Fatal("the upgrade's library file changed")
	}
}

func TestAnImportStopsAtALegacyBackupOfAFileItWouldReplace(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
	bak := legacyBackup(t, env, first)
	want := readFile(t, bak)
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, next, 3, env.now.Add(-time.Minute))
	res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: "dl-2", Title: "Arrival.2016.1080p.WEB-DL.x264-NEW",
		SourcePath: filepath.Dir(next), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeCopy,
	})
	if !errors.Is(err, importer.ErrLegacyCleanupPending) || !strings.Contains(err.Error(), bak) {
		t.Fatalf("import = %v, want ErrLegacyCleanupPending naming %q", err, bak)
	}
	if res == nil || res.TrackedDownload == nil || len(res.TrackedDownload.StatusMessages) == 0 {
		t.Fatal("the backup was not reported on the tracked download")
	}
	rows, err := env.store.ReadQueries().ListMovieFilesByMovie(context.Background(), env.movie.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != first.MovieFile.ID {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if !bytes.Equal(readFile(t, bak), want) {
		t.Fatal("the backup changed")
	}
}

// generateLargeShortVideo writes a one-second video at a high bitrate, a
// sample that is larger than a short feature.
func generateLargeShortVideo(t *testing.T, outPath string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-f", "lavfi", "-i", "testsrc=duration=1:size=1920x1080:rate=24",
		"-c:v", "libx264", "-preset", "ultrafast", "-qp", "0", "-pix_fmt", "yuv420p", "-f", "matroska", outPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %q: %v\n%s", outPath, err, out)
	}
	if err := os.Chtimes(outPath, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// The sample filter only decides what is not imported; it proves nothing
// is disposable. A move leaves a rejected video where it is, and a retry,
// even from a client that reports no job generation, recognises the moved
// import while that video is still the one the move left.
func TestAMoveLeavesARejectedVideoAndItsRetryRecognisesTheImport(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failRemoval bool
		replaced    bool
	}{
		{name: "the move finished"},
		{name: "removing the source failed after commit", failRemoval: true},
		{name: "the left video was replaced", replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTestEnv(t)
			dir := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
			feature := filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
			bonus := filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.Featurette.mkv")
			generateTestVideo(t, feature, 3, env.now.Add(-time.Minute))
			generateLargeShortVideo(t, bonus, env.now.Add(-time.Minute))
			bonusBytes := readFile(t, bonus)
			failed := false
			first := newTestImporter(env, func(cfg *importer.Config) {
				cfg.FS = hookfs.New(func(op, from, to string) error {
					if tc.failRemoval && !failed && op == "rename" && filepath.Base(from) == filepath.Base(feature) && fsjournal.IsHoldDir(filepath.Base(filepath.Dir(to))) {
						failed = true
						return syscall.EIO
					}
					return nil
				})
			})
			req := importer.ImportRequest{
				DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", SourcePath: dir, MovieID: env.movie.ID,
				Protocol: domain.ProtocolUsenet, TransferMode: importer.TransferModeMove,
			}
			res, err := first.ImportDownload(context.Background(), req)
			if tc.failRemoval != (err != nil) || res == nil || res.MovieFile.ID == 0 {
				t.Fatalf("import = %+v, %v", res, err)
			}
			if !bytes.Equal(readFile(t, bonus), bonusBytes) {
				t.Fatal("the move changed the rejected video")
			}
			if tc.replaced {
				// The original stays allocated outside the download, so
				// the replacement cannot reuse its inode.
				if err := os.Rename(bonus, filepath.Join(env.downloadDir, "original-bonus.mkv")); err != nil {
					t.Fatal(err)
				}
				generateLargeShortVideo(t, bonus, env.now.Add(-time.Minute))
			}
			retry, err := newTestImporter(env).ImportDownload(context.Background(), req)
			if tc.replaced {
				if (retry != nil && retry.AlreadyImported) || !errors.Is(err, importer.ErrSampleOnly) {
					t.Fatalf("retry = %+v, %v; want blocked as sample only", retry, err)
				}
				return
			}
			if err != nil || retry == nil || !retry.AlreadyImported || retry.MovieFile.ID != res.MovieFile.ID {
				t.Fatalf("retry = %+v, %v; want the imported file", retry, err)
			}
			if _, err := os.Lstat(feature); !os.IsNotExist(err) {
				t.Fatalf("the moved feature is still in the download: %v", err)
			}
			if !bytes.Equal(readFile(t, bonus), bonusBytes) {
				t.Fatal("the retry changed the rejected video")
			}
		})
	}
}

// A directory holding only videos the sample filter rejects proves nothing
// about which client job it belongs to, so a moved import's receipt never
// completes a job from it: the job is blocked and its files stay.
func TestADirectoryWithOnlyRejectedSamplesIsNeverTakenAsImported(t *testing.T) {
	for _, tc := range []struct{ name, id, left string }{
		{"a sample that appeared after the move", "dl-1", "Arrival.2016.1080p.WEB-DL.x264-GRP.sample.mkv"},
		{"another job reusing the directory", "dl-2", "Arrival.2016.2160p.WEB-DL.x265-NEW.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTestEnv(t)
			imp := newTestImporter(env)
			dir := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
			feature := filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
			generateTestVideo(t, feature, 3, env.now.Add(-time.Minute))
			first := importOnce(t, imp, env, "dl-1", dir, importer.TransferModeMove)
			if _, err := os.Lstat(feature); !os.IsNotExist(err) {
				t.Fatalf("the moved feature is still there: %v", err)
			}
			left := filepath.Join(dir, tc.left)
			generateLargeShortVideo(t, left, env.now.Add(-time.Minute))
			td := domain.NewTrackedDownload(tc.id, 1, "Arrival.2016.1080p.WEB-DL.x264-GRP", domain.ProtocolTorrent, env.now)
			res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
				DownloadID: tc.id, Title: td.Title, SourcePath: dir, MovieID: env.movie.ID,
				Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove, TrackedDownload: &td,
			})
			if res != nil && res.AlreadyImported {
				t.Fatal("a directory with only rejected samples completed the job")
			}
			if !errors.Is(err, importer.ErrSampleOnly) || td.State != domain.TrackedDownloadStateImportBlocked {
				t.Fatalf("import = %v, state %q; want blocked as sample only", err, td.State)
			}
			if _, err := os.Lstat(left); err != nil {
				t.Fatalf("the rejected video: %v", err)
			}
			if _, err := os.Lstat(first.DestinationPath); err != nil {
				t.Fatalf("the imported file: %v", err)
			}
		})
	}
}

func TestAnUpgradeRecyclesIntoABinThatIsASymlink(t *testing.T) {
	env := setupTestEnv(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "real-bin")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "bin")
	if err := os.Symlink(target, bin); err != nil {
		t.Fatal(err)
	}
	imp := newTestImporter(env, func(cfg *importer.Config) { cfg.RecycleBinPath = bin })
	old := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, old, 2, env.now.Add(-time.Minute))
	importOnce(t, imp, env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, next, 3, env.now.Add(-time.Minute))
	res := importOnce(t, imp, env, "dl-new", filepath.Dir(next), importer.TransferModeCopy)
	if len(res.RecycledFiles) != 1 {
		t.Fatalf("recycled = %v", res.RecycledFiles)
	}
	if resolved, err := filepath.EvalSymlinks(res.RecycledFiles[0]); err != nil || !hookfs.Under(resolved, target) {
		t.Fatalf("recycled to %q (%v); want it below the bin's target %q", res.RecycledFiles[0], err, target)
	}
	if !bytes.Equal(readFile(t, res.RecycledFiles[0]), readFile(t, old)) {
		t.Fatal("the recycled file is not the old release")
	}
	if info, err := os.Lstat(bin); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the bin symlink was replaced: %v", err)
	}
}

func TestAMoveImportsPastAnUnreadableSidecarAndItsRetryKeepsTheDownload(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	env := setupTestEnv(t)
	dir := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	feature := filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, feature, 3, env.now.Add(-time.Minute))
	nfo := filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-GRP.nfo")
	if err := os.WriteFile(nfo, []byte("notes"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(nfo, 0o644) })
	failed := false
	first := newTestImporter(env, func(cfg *importer.Config) {
		cfg.FS = hookfs.New(func(op, from, to string) error {
			if !failed && op == "rename" && filepath.Base(from) == filepath.Base(feature) && fsjournal.IsHoldDir(filepath.Base(filepath.Dir(to))) {
				failed = true
				return syscall.EIO
			}
			return nil
		})
	})
	req := importer.ImportRequest{
		DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", SourcePath: dir, MovieID: env.movie.ID,
		Protocol: domain.ProtocolUsenet, TransferMode: importer.TransferModeMove,
	}
	// Removing the moved feature fails after commit, so a retry follows.
	if res, err := first.ImportDownload(context.Background(), req); err == nil || res == nil || res.MovieFile.ID == 0 {
		t.Fatalf("import = %+v, %v; want the movie imported with its cleanup pending", res, err)
	}
	// The sidecar it could not read is not proven to be the job's, so the
	// retry does not take the download for an import the client may delete.
	retry, err := newTestImporter(env).ImportDownload(context.Background(), req)
	if (retry != nil && retry.AlreadyImported) || !errors.Is(err, importer.ErrNoVideoFiles) {
		t.Fatalf("retry = %+v, %v; want it blocked with only the unreadable sidecar left", retry, err)
	}
	if _, err := os.Lstat(nfo); err != nil {
		t.Fatalf("the unreadable sidecar: %v", err)
	}
}

// A cross-device move whose download the client rewrites after the copy
// commits is not done: the journal keeps the rewritten source, and the
// import must not report success the client could delete it on.
func TestAMoveWhoseSourceChangedAfterCommitIsNotReportedImported(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	srcFile := filepath.Join(env.downloadDir, "Arrival.2016.1080p.WEB-DL.x264-RW.mkv")
	generateTestVideo(t, srcFile, 2, env.now.Add(-time.Minute))
	orig, err := os.ReadFile(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := bytes.Clone(orig)
	rewritten[len(rewritten)-1] ^= 0xff
	dl := mustEvalPath(t, env.downloadDir)
	rewrote := false
	imp := newTestImporter(env, func(cfg *importer.Config) {
		cfg.HardlinkEnabled = false
		cfg.FS = hookfs.CrossDevice(dl, func(op, from, to string) error {
			// The client repairs the file just as the journal parks it.
			if op == "rename" && !rewrote && filepath.Base(from) == filepath.Base(srcFile) && hookfs.Under(to, dl) {
				rewrote = true
				return os.WriteFile(srcFile, rewritten, 0o644)
			}
			return nil
		})
	})
	td := domain.NewTrackedDownload("dl-rewritten", 1, "Arrival.2016.1080p.WEB-DL.x264-RW", domain.ProtocolUsenet, env.now)
	res, err := imp.ImportDownload(ctx, importer.ImportRequest{
		TrackedDownload: &td, DownloadID: "dl-rewritten", Title: "Arrival.2016.1080p.WEB-DL.x264-RW", SourcePath: srcFile,
		MovieID: env.movie.ID, Protocol: domain.ProtocolUsenet, CanMoveFiles: true, TransferMode: importer.TransferModeMove,
	})
	if err == nil {
		t.Fatal("the import reported success with its download's source kept")
	}
	if res == nil || res.TrackedDownload == nil || res.TrackedDownload.State == domain.TrackedDownloadStateImported {
		t.Fatalf("result %+v: the tracked download must not be imported", res)
	}
	if got, rerr := os.ReadFile(srcFile); rerr != nil || !bytes.Equal(got, rewritten) {
		t.Fatalf("the rewritten download was not kept: %v", rerr)
	}
	if got, rerr := os.ReadFile(res.DestinationPath); rerr != nil || !bytes.Equal(got, orig) {
		t.Fatalf("the committed library copy: %v", rerr)
	}
}
