package library_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A movie folder of empty folders needs no hold, so a filesystem out of
// inodes does not stop its delete: removing it frees some.
func TestDeleteMovieOfOnlyEmptyFoldersNeedsNoFreeInode(t *testing.T) {
	e := newMoveEnv(t, nil)
	if err := os.Remove(e.cataloguedFile()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(e.src, "extras"), 0o750); err != nil {
		t.Fatal(err)
	}
	library.FakeVolumes(t, func(string) (uint64, uint64, uint64, uint64) { return 1, 1 << 30, 100, 0 })
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("DeleteMovie = %v, want the empty folders removed", err)
	}
	if _, err := os.Lstat(e.src); !os.IsNotExist(err) {
		t.Fatalf("movie folder after delete: %v", err)
	}
}

// With nested roots the journal names a file by the innermost one. A bin
// that is that root would keep the file beside itself, in the folder being
// deleted from, so the delete is refused.
func TestDeleteMovieFileRefusesABinThatIsTheInnerOfTwoNestedRoots(t *testing.T) {
	e := newMoveEnv(t, nil)
	inner := filepath.Join(e.rootA, "nested")
	folder := filepath.Join(inner, "Arrival (2016)")
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(folder, "Arrival (2016).mkv")
	if err := os.Rename(e.cataloguedFile(), video); err != nil {
		t.Fatal(err)
	}
	e.setFilePath(video)
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movies SET path = ? WHERE id = ?`, folder, e.movieID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := e.st.WriteQueries().CreateRootFolderWithMediaType(e.ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: inner, Accessible: 1, MediaType: string(domain.MediaTypeMovie), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	e.storeRecycleBin(inner)

	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "recycle bin") {
		t.Fatalf("DeleteMovieFile = %v, want a refusal naming the recycle bin", err)
	}
	e.assertRefusedBeforeCommit(err, video)
	entries, err := os.ReadDir(folder)
	if err != nil || len(entries) != 1 {
		t.Fatalf("movie folder holds %v, %v; want only the video", entries, err)
	}
}

// Only files go to the bin. What sits at the bin path of an empty folder
// of the movie does not stop the delete: the journal removes that folder
// in place.
func TestDeleteMovieIgnoresTheBinPathOfAnEmptyFolder(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	if err := os.Mkdir(filepath.Join(e.src, "extras"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bin, "Arrival (2016)"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "Arrival (2016)", "extras"), []byte("someone else's"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("DeleteMovie = %v", err)
	}
	if _, err := os.Lstat(e.src); !os.IsNotExist(err) {
		t.Fatalf("movie folder after delete: %v", err)
	}
	assertContent(t, filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv"), "video")
	assertContent(t, filepath.Join(bin, "Arrival (2016)", "extras"), "someone else's")
}

// A bin on another mount of the same filesystem, as a bind mount is, gets
// a copy: its room is checked before the catalog forgets the file.
func TestDeleteMovieFileRefusesABinOnAnotherMountOfTheSameFilesystemWithoutRoom(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	library.FakeVolumes(t, func(path string) (uint64, uint64, uint64, uint64) {
		if strings.HasPrefix(path, bin) {
			return 1, 1, 100, 100 // the same device, one byte free
		}
		return 1, 1 << 30, 100, 100
	})
	library.FakeMounts(t, func(_, path string) bool { return !strings.HasPrefix(path, bin) })
	video := e.cataloguedFile()
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "bytes free") {
		t.Fatalf("DeleteMovieFile = %v, want a refusal for space", err)
	}
	e.assertRefusedBeforeCommit(err, video)
}

// A bin set inside the media folder is refused before it is made, so the
// refusal leaves nothing new in the library.
func TestDeleteMovieFileRefusesABinInsideTheMediaFolderBeforeMakingIt(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(e.src, "recycle")
	e.storeRecycleBin(bin)
	video := e.cataloguedFile()
	err := e.svc.DeleteMovieFile(e.ctx, e.fileID)
	if err == nil || !strings.Contains(err.Error(), "rescan") {
		t.Fatalf("DeleteMovieFile = %v, want a refusal for a bin in the media folder", err)
	}
	e.assertRefusedBeforeCommit(err, video)
	if _, err := os.Lstat(bin); !os.IsNotExist(err) {
		t.Fatalf("recycle bin after the refusal: %v; want it never made", err)
	}
}
