package library_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestDeleteMovieFileRefusesAnImmutableFileAndKeepsItsRow(t *testing.T) {
	e := newMoveEnv(t, nil)
	video := e.cataloguedFile()
	setImmutable(t, video)

	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("DeleteMovieFile of an immutable file = %v, want a refusal naming it", err)
	}
	if e.cataloguedFile() != video {
		t.Fatal("the refused delete changed the catalogued path")
	}
	assertContent(t, video, "video")
}

// Removing a file takes access to its folder, not to the file.
func TestDeleteMovieFileDeletesAFileItCannotOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a file without permissions")
	}
	e := newMoveEnv(t, nil)
	video := e.cataloguedFile()
	if err := os.Chmod(video, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatalf("DeleteMovieFile of a file without permissions: %v", err)
	}
	e.assertForgotten()
	assertGone(t, video)
}

func TestDeleteMovieRemovesAnEmptyFolderItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any directory")
	}
	e := newMoveEnv(t, nil)
	empty := filepath.Join(e.src, "extras", "empty")
	if err := os.MkdirAll(empty, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(empty, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(empty, 0o750) })

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("DeleteMovie with an empty read-only folder: %v", err)
	}
	assertGone(t, e.src)
}

func TestDeleteMovieFileNamesTheMissingReadAccessToItsFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newMoveEnv(t, nil)
	video := e.cataloguedFile()
	if err := os.Chmod(e.src, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.src, 0o750) })

	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "read, write and search access") {
		t.Fatalf("DeleteMovieFile in an unreadable folder = %v, want an error naming the access it needs", err)
	}
	if err := os.Chmod(e.src, 0o750); err != nil {
		t.Fatal(err)
	}
	if e.cataloguedFile() != video {
		t.Fatal("the refused delete changed the catalogued path")
	}
	assertContent(t, video, "video")
}

func TestDeleteMovieKeepsAPrivateFolderPrivateInTheRecycleBin(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	if err := os.Chmod(e.src, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(bin, "Arrival (2016)"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("recycled folder has mode %v; want the private 0700 of the folder it came from", perm)
	}
	assertContent(t, filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv"), "video")
}

// A folder the library shares with everyone is not shared from the bin:
// ancestors above the root may have kept it private, which the bin does
// not repeat. Folders the bin makes are the service's alone.
func TestDeleteMovieDoesNotOpenAFolderToOthersInTheRecycleBin(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	if err := os.Chmod(e.src, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(bin, "Arrival (2016)"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("recycled folder has mode %v; want 0700", perm)
	}
	assertContent(t, filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv"), "video")
}

func (e *moveEnv) storeSetting(key, value string) {
	e.t.Helper()
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{
		Key: key, ValueJson: value, UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *moveEnv) setFilePath(path string) {
	e.t.Helper()
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movie_files SET path = ? WHERE id = ?`, path, e.fileID); err != nil {
		e.t.Fatal(err)
	}
}

// assertRefusedBeforeCommit checks that a delete was refused and changed
// neither the row nor the video.
func (e *moveEnv) assertRefusedBeforeCommit(err error, video string) {
	e.t.Helper()
	if err == nil {
		e.t.Fatal("the delete succeeded")
	}
	if errors.Is(err, library.ErrDeleteUnfinished) {
		e.t.Fatalf("the delete committed: %v", err)
	}
	if e.cataloguedFile() != video {
		e.t.Fatal("the refused delete changed the catalogued path")
	}
	assertContent(e.t, video, "video")
}

func TestDeleteMovieFileForgetsAFileAlreadyGoneDespiteAnUnreadableRecycleSetting(t *testing.T) {
	e := newMoveEnv(t, nil)
	e.storeSetting("mediamanagement", "{not json")
	if err := os.Remove(e.cataloguedFile()); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
}

func TestDeleteMovieFileWithAnUnreadableRecycleSettingKeepsTheFileAndRow(t *testing.T) {
	e := newMoveEnv(t, nil)
	e.storeSetting("mediamanagement", "{not json")
	video := e.cataloguedFile()
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "mediamanagement") {
		t.Fatalf("DeleteMovieFile = %v, want the settings error", err)
	}
	e.assertRefusedBeforeCommit(err, video)
}

func TestDeleteMovieFileDeletesThroughASymlinkedFolderInsideTheRoot(t *testing.T) {
	e := newMoveEnv(t, nil)
	alias := filepath.Join(e.rootA, "alias")
	if err := os.Symlink(e.src, alias); err != nil {
		t.Fatal(err)
	}
	video := e.cataloguedFile()
	e.setFilePath(filepath.Join(alias, filepath.Base(video)))

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	assertGone(t, video)
}

func TestDeleteMovieFileDeletesAFileStoredRelativeToTheWorkingDirectory(t *testing.T) {
	e := newMoveEnv(t, nil)
	t.Chdir(filepath.Dir(e.rootA))
	video := e.cataloguedFile()
	rel, err := filepath.Rel(filepath.Dir(e.rootA), video)
	if err != nil {
		t.Fatal(err)
	}
	e.setFilePath(rel)

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	assertGone(t, video)
}

func TestDeleteMovieFileDeletesAFileInTheMoviesFolderOutsideEveryRoot(t *testing.T) {
	e := newMoveEnv(t, nil)
	outside := filepath.Join(filepath.Dir(e.rootA), "elsewhere", "Arrival (2016)")
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(outside, "Arrival (2016).mkv")
	if err := os.WriteFile(video, []byte("video"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movies SET path = ? WHERE id = ?`, outside, e.movieID); err != nil {
		t.Fatal(err)
	}
	e.setFilePath(video)

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	assertGone(t, video)
}

func TestDeleteMovieDeletesItsFolderUnderItsStoredRootOnceNoRootIsConfigured(t *testing.T) {
	e := newMoveEnv(t, nil)
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `DELETE FROM root_folders`); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	assertGone(t, e.src)
}

func TestDeleteMovieFileRefusesTheRootFolderAsRecycleBin(t *testing.T) {
	e := newMoveEnv(t, nil)
	e.storeRecycleBin(e.rootA)
	video := e.cataloguedFile()
	e.assertRefusedBeforeCommit(e.svc.DeleteMovieFile(e.ctx, e.fileID), video)
	entries, err := os.ReadDir(e.src)
	if err != nil || len(entries) != 1 {
		t.Fatalf("movie folder after a refused delete = %v, %v; want only the video", entries, err)
	}
}

func TestDeleteMovieFileRefusesARecycleBinInsideTheMoviesFolder(t *testing.T) {
	e := newMoveEnv(t, nil)
	e.storeRecycleBin(filepath.Join(e.src, ".recycle"))
	video := e.cataloguedFile()
	e.assertRefusedBeforeCommit(e.svc.DeleteMovieFile(e.ctx, e.fileID), video)
}

func TestDeleteMovieRefusesARecycleBinInsideTheFolderItDeletes(t *testing.T) {
	e := newMoveEnv(t, nil)
	e.storeRecycleBin(filepath.Join(e.src, "bin"))
	video := e.cataloguedFile()
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil {
		t.Fatal("DeleteMovie recycled a folder into a bin inside it")
	}
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); err != nil {
		t.Fatalf("movie after a refused delete: %v", err)
	}
	assertContent(t, video, "video")
}

// A bin spelled with another case than the folder it is in names that
// folder on a volume that folds case: the delete is refused as for a bin
// inside the folder, before the catalog changes.
func TestDeleteMovieRefusesARecycleBinInsideTheFolderItDeletesUnderAnotherCase(t *testing.T) {
	e := newMoveEnv(t, nil)
	alias := filepath.Join(filepath.Dir(e.src), strings.ToUpper(filepath.Base(e.src)))
	if info, err := os.Stat(alias); err != nil || !sameDir(t, info, e.src) {
		t.Skip("the volume does not fold case")
	}
	e.storeRecycleBin(filepath.Join(alias, "bin"))
	video := e.cataloguedFile()
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil {
		t.Fatal("DeleteMovie recycled a folder into a bin inside it")
	}
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); err != nil {
		t.Fatalf("movie after a refused delete: %v", err)
	}
	assertContent(t, video, "video")
	if _, err := os.Lstat(filepath.Join(e.src, "bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bin inside the movie folder: %v; want none made", err)
	}
}

// The same file check for a bin spelled with another case than the folder
// of the file it deletes.
func TestDeleteMovieFileRefusesARecycleBinInsideTheMoviesFolderUnderAnotherCase(t *testing.T) {
	e := newMoveEnv(t, nil)
	alias := filepath.Join(filepath.Dir(e.src), strings.ToUpper(filepath.Base(e.src)))
	if info, err := os.Stat(alias); err != nil || !sameDir(t, info, e.src) {
		t.Skip("the volume does not fold case")
	}
	e.storeRecycleBin(filepath.Join(alias, ".recycle"))
	video := e.cataloguedFile()
	e.assertRefusedBeforeCommit(e.svc.DeleteMovieFile(e.ctx, e.fileID), video)
}

func sameDir(t *testing.T, info os.FileInfo, dir string) bool {
	t.Helper()
	other, err := os.Stat(dir)
	return err == nil && os.SameFile(info, other)
}

func TestDeleteMovieFileRefusesToRecycleAFileItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	e := newMoveEnv(t, nil)
	e.storeRecycleBin(filepath.Join(filepath.Dir(e.rootA), "recycle"))
	video := e.cataloguedFile()
	if err := os.Chmod(video, 0o200); err != nil {
		t.Fatal(err)
	}
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err := os.Chmod(video, 0o640); err != nil {
		t.Fatal(err)
	}
	e.assertRefusedBeforeCommit(err, video)
}

func TestDeleteMovieFileRefusesARecycleBinItCannotAddTo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any folder")
	}
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	if err := os.Mkdir(bin, 0o550); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bin, 0o750) })
	e.storeRecycleBin(bin)
	video := e.cataloguedFile()
	e.assertRefusedBeforeCommit(e.svc.DeleteMovieFile(e.ctx, e.fileID), video)
}

func TestDeleteMovieFileRefusesARecycleBinOnAFullFilesystem(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	library.FakeVolumes(t, func(path string) (uint64, uint64, uint64, uint64) {
		if strings.HasPrefix(path, bin) {
			return 2, 1, 100, 100 // another filesystem with one byte free
		}
		return 1, 1 << 30, 100, 100
	})
	video := e.cataloguedFile()
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "bytes free") {
		t.Fatalf("DeleteMovieFile = %v, want a refusal for space", err)
	}
	e.assertRefusedBeforeCommit(err, video)
}

func TestDeleteMovieFileRefusesAFilesystemWithoutFreeInodes(t *testing.T) {
	e := newMoveEnv(t, nil)
	library.FakeVolumes(t, func(string) (uint64, uint64, uint64, uint64) { return 1, 1 << 30, 100, 0 })
	video := e.cataloguedFile()
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "inodes") {
		t.Fatalf("DeleteMovieFile = %v, want a refusal for inodes", err)
	}
	e.assertRefusedBeforeCommit(err, video)
}

func TestDeleteMovieFileReportsACommittedDeleteWhoseRemovalIsPending(t *testing.T) {
	var fail atomic.Bool
	e := newMoveEnv(t, func(string) fsjournal.FS {
		return hookfs.New(func(op, from, _ string) error {
			if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) && fail.Load() {
				return errors.New("injected I/O error")
			}
			return nil
		})
	})
	video := e.cataloguedFile()
	fail.Store(true)
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if !errors.Is(err, library.ErrDeleteUnfinished) {
		t.Fatalf("DeleteMovieFile = %v, want ErrDeleteUnfinished", err)
	}
	e.assertForgotten()
	assertContent(t, video, "video")
	// Settling the movie finishes the removal.
	fail.Store(false)
	lock, err := e.svc.LockMovie(e.ctx, e.movieID)
	if err != nil {
		t.Fatal(err)
	}
	err = e.svc.SettleMovie(e.ctx, lock)
	lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	assertGone(t, video)
}

func TestDeleteMovieFileDoesNotReportARefusalAsFinalBeforeItIsRecorded(t *testing.T) {
	var video string
	e := newMoveEnv(t, func(string) fsjournal.FS {
		return hookfs.New(func(op, from, _ string) error {
			if op == "rename" && from == video {
				// The file changes after the commit, so the journal refuses it.
				return os.WriteFile(video, []byte("changed video"), 0o640)
			}
			return nil
		})
	})
	video = e.cataloguedFile()
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `CREATE TRIGGER refuse_abort BEFORE UPDATE OF status ON file_ops
		WHEN NEW.status = 'aborted' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}

	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if !errors.Is(err, library.ErrDeleteUnfinished) || !strings.Contains(err.Error(), "waits for recovery") {
		t.Fatalf("DeleteMovieFile = %v, want a removal that waits for recovery", err)
	}
	e.assertForgotten()
	open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx)
	if err != nil || len(open) == 0 {
		t.Fatalf("open ops = %d, %v; want the refused op still open", len(open), err)
	}
}

// A file that changes after the commit is refused and kept where it is;
// the delete is reported unfinished, naming the kept file, and nothing
// is left for recovery.
func TestDeleteMovieFileReportsAFileTheJournalKeptAfterTheCommit(t *testing.T) {
	var video string
	e := newMoveEnv(t, func(string) fsjournal.FS {
		return hookfs.New(func(op, from, _ string) error {
			if op == "rename" && from == video {
				// The file changes after the commit, so the journal refuses it.
				return os.WriteFile(video, []byte("changed video"), 0o640)
			}
			return nil
		})
	})
	video = e.cataloguedFile()

	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if !errors.Is(err, library.ErrDeleteUnfinished) || !strings.Contains(err.Error(), "kept") || strings.Contains(err.Error(), "waits for recovery") {
		t.Fatalf("DeleteMovieFile = %v, want an unfinished delete that kept the file", err)
	}
	e.assertForgotten()
	assertContent(t, video, "changed video")
	open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx)
	if err != nil || len(open) != 0 {
		t.Fatalf("open ops = %d, %v; want none", len(open), err)
	}
}

// A folder delete that keeps one file the journal refused and leaves
// another for recovery reports both, not only the kept file.
func TestDeleteMovieReportsAKeptFileAndARemovalThatWaitsForRecovery(t *testing.T) {
	var video, subtitle string
	e := newMoveEnv(t, func(string) fsjournal.FS {
		return hookfs.New(func(op, from, _ string) error {
			switch {
			case op == "rename" && from == video:
				// The file changes after the commit, so the journal refuses it.
				return os.WriteFile(video, []byte("changed video"), 0o640)
			case op == "rename" && from == subtitle:
				return errors.New("injected I/O error")
			}
			return nil
		})
	})
	video = e.cataloguedFile()
	subtitle = filepath.Join(e.src, "Arrival (2016).srt")
	if err := os.WriteFile(subtitle, []byte("subtitle"), 0o640); err != nil {
		t.Fatal(err)
	}

	err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true})
	if !errors.Is(err, library.ErrDeleteUnfinished) || !strings.Contains(err.Error(), "kept") || !strings.Contains(err.Error(), "waits for recovery") {
		t.Fatalf("DeleteMovie = %v, want an unfinished delete that kept a file and waits for recovery", err)
	}
	assertContent(t, video, "changed video")
	assertContent(t, subtitle, "subtitle")
	open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx)
	if err != nil || len(open) == 0 {
		t.Fatalf("open ops = %d, %v; want the subtitle's removal still open", len(open), err)
	}
}

// A stored root folder that no longer exists does not hide the movie's own
// folder, which holds the file.
func TestDeleteMovieFileDeletesAFileInTheMoviesFolderOnceItsStoredRootIsGone(t *testing.T) {
	e := newMoveEnv(t, nil)
	outside := filepath.Join(filepath.Dir(e.rootA), "elsewhere", "Arrival (2016)")
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(outside, "Arrival (2016).mkv")
	if err := os.WriteFile(video, []byte("video"), 0o640); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(filepath.Dir(e.rootA), "unmounted")
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movies SET path = ?, root_folder_path = ? WHERE id = ?`, outside, gone, e.movieID); err != nil {
		t.Fatal(err)
	}
	e.setFilePath(video)

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	assertGone(t, video)
}

// A copy to a bin on another filesystem takes an inode for each folder it
// adds there and one for the file: one free inode is not enough when the
// movie's folder is new to the bin.
func TestDeleteMovieFileRefusesARecycleBinOnAnotherFilesystemWithoutInodesForItsFolder(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	e.storeRecycleBin(bin)
	library.FakeVolumes(t, func(path string) (uint64, uint64, uint64, uint64) {
		if strings.HasPrefix(path, bin) {
			return 2, 1 << 30, 100, 1 // another filesystem with one free inode
		}
		return 1, 1 << 30, 100, 100
	})
	video := e.cataloguedFile()
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "inodes") {
		t.Fatalf("DeleteMovieFile = %v, want a refusal for inodes", err)
	}
	e.assertRefusedBeforeCommit(err, video)
}

// A recycle within the filesystem renames the file, but adds the folders
// the bin lacks while the file's hold folder still stands: one free inode
// is not enough when the movie's folder is new to the bin.
func TestDeleteMovieFileRefusesARecycleBinOnItsFilesystemWithoutInodesForItsFolder(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	e.storeRecycleBin(bin)
	library.FakeVolumes(t, func(string) (uint64, uint64, uint64, uint64) { return 1, 1 << 30, 100, 1 })
	video := e.cataloguedFile()
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "inodes") {
		t.Fatalf("DeleteMovieFile = %v, want a refusal for inodes", err)
	}
	e.assertRefusedBeforeCommit(err, video)
}

// The hold folder and the folder the bin adds are all the inodes a recycle
// within the filesystem takes.
func TestDeleteMovieFileRecyclesOnItsFilesystemWithInodesForTheHoldAndItsFolder(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	e.storeRecycleBin(bin)
	library.FakeVolumes(t, func(string) (uint64, uint64, uint64, uint64) { return 1, 1 << 30, 100, 2 })
	video := e.cataloguedFile()
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatalf("DeleteMovieFile = %v", err)
	}
	assertContent(t, filepath.Join(bin, filepath.Base(filepath.Dir(video)), filepath.Base(video)), "video")
}

// The folder the copy adds and the file it copies are all the inodes it
// takes.
func TestDeleteMovieFileRecyclesToAnotherFilesystemWithInodesForItsFolderAndFile(t *testing.T) {
	e := newMoveEnv(t, func(rootB string) fsjournal.FS {
		return hookfs.CrossDevice(filepath.Join(filepath.Dir(rootB), "recycle"), nil)
	})
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	e.storeRecycleBin(bin)
	library.FakeVolumes(t, func(path string) (uint64, uint64, uint64, uint64) {
		if strings.HasPrefix(path, bin) {
			return 2, 1 << 30, 100, 2
		}
		return 1, 1 << 30, 100, 100
	})
	video := e.cataloguedFile()
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatalf("DeleteMovieFile = %v", err)
	}
	assertContent(t, filepath.Join(bin, filepath.Base(filepath.Dir(video)), filepath.Base(video)), "video")
}

// The journal flushes the bin folder a file goes to, which takes a handle
// it can read: a write-and-search-only folder there is refused before the
// catalog forgets the file.
func TestDeleteMovieFileRefusesARecycleBinFolderItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	video := e.cataloguedFile()
	folder := filepath.Join(bin, filepath.Base(filepath.Dir(video)))
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(folder, 0o330); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(folder, 0o750) })
	e.storeRecycleBin(bin)
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "read") {
		t.Fatalf("DeleteMovieFile = %v, want a refusal for read access to the bin", err)
	}
	e.assertRefusedBeforeCommit(err, video)
}

// A folder its own group may read is not opened to the group the bin gives
// the folder it makes, which may be another one: the bin's folders are the
// service's alone.
func TestDeleteMovieDoesNotOpenAFolderToTheRecycleBinsGroup(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	other := -1
	for _, g := range groups {
		if g != os.Getegid() {
			other = g
			break
		}
	}
	if other < 0 {
		t.Skip("the user is in one group only")
	}
	if err := os.Chown(e.src, -1, other); err != nil {
		t.Skipf("give the folder group %d: %v", other, err)
	}
	if err := os.Chmod(e.src, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(bin, "Arrival (2016)"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("recycled folder has mode %v; the bin's group need not be the folder's group %d", perm, other)
	}
	assertContent(t, filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv"), "video")
}

// A bin that is a bind mount of a folder below the movie's folder shares
// no ancestor with it: the delete is refused before the catalog changes.
func TestDeleteMovieRefusesARecycleBinThatIsAnAliasOfAFolderInside(t *testing.T) {
	for _, folder := range []bool{true, false} {
		t.Run(map[bool]string{true: "movie", false: "file"}[folder], func(t *testing.T) {
			e := newMoveEnv(t, nil)
			inside := filepath.Join(e.src, "extras")
			bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
			for _, d := range []string{inside, bin} {
				if err := os.Mkdir(d, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			e.storeRecycleBin(bin)
			library.FakeDirAlias(t, bin, inside)
			video := e.cataloguedFile()
			if folder {
				if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil || !strings.Contains(err.Error(), "of the media being deleted") {
					t.Fatalf("DeleteMovie = %v, want the bin inside the folder refused", err)
				}
				if _, err := e.svc.GetMovie(e.ctx, e.movieID); err != nil {
					t.Fatalf("movie after a refused delete: %v", err)
				}
				assertContent(t, video, "video")
				return
			}
			e.assertRefusedBeforeCommit(e.svc.DeleteMovieFile(e.ctx, e.fileID), video)
		})
	}
}

// A folder of the movie's tree the service cannot list, as a NAS's root-
// owned thumbnail folder is, does not stop deleting one of its files.
func TestDeleteMovieFileRecyclesBesideAFolderItCannotList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists any folder")
	}
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	private := filepath.Join(e.src, "@eaDir")
	if err := os.Mkdir(private, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(private, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0o750) })
	video := e.cataloguedFile()
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatalf("DeleteMovieFile = %v", err)
	}
	assertContent(t, filepath.Join(bin, filepath.Base(e.src), filepath.Base(video)), "video")
}

// A folder the bin already has for a file of the movie, below the movie's
// own folder in the bin, may be a bind mount of another folder of the
// movie: the file would be recycled back into the tree being deleted, so
// the delete is refused before the catalog changes.
func TestDeleteMovieRefusesABinSubfolderThatIsAnAliasOfAnotherFolderInside(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	mirrored := filepath.Join(bin, filepath.Base(e.src), "extras")
	other := filepath.Join(e.src, "other")
	for _, d := range []string{mirrored, other, filepath.Join(e.src, "extras")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	extra := filepath.Join(e.src, "extras", "video.mkv")
	if err := os.WriteFile(extra, []byte("extra"), 0o640); err != nil {
		t.Fatal(err)
	}
	e.storeRecycleBin(bin)
	library.FakeDirAlias(t, mirrored, other)
	video := e.cataloguedFile()

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil || !strings.Contains(err.Error(), "of the media being deleted") {
		t.Fatalf("DeleteMovie = %v, want the bin subfolder inside the movie refused", err)
	}
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); err != nil {
		t.Fatalf("movie after a refused delete: %v", err)
	}
	assertContent(t, video, "video")
	assertContent(t, extra, "extra")
}

// A folder delete with many folders looks each folder of the tree up once,
// each bin folder its files go to once, and the folders the bin folders
// share once, not once for every file's bin folder.
func TestDeleteMovieLooksUpEachBinFolderOnce(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	const n = 40
	for i := range n {
		sub := fmt.Sprintf("extras-%03d", i)
		if err := os.MkdirAll(filepath.Join(e.src, sub), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(e.src, sub, "clip.mkv"), []byte("clip"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(bin, filepath.Base(e.src), sub), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	e.storeRecycleBin(bin)
	stats := library.CountDirStats(t)
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("DeleteMovie = %v", err)
	}
	depth := len(strings.Split(filepath.Clean(bin), string(filepath.Separator)))
	if limit := 2*(n+1) + depth + 4; *stats > limit {
		t.Fatalf("looked up %d folders for %d tree folders and bin folders; want at most %d", *stats, n+1, limit)
	}
}
