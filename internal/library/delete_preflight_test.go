package library_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/library"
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
