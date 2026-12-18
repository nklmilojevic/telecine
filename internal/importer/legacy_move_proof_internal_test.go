package importer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// A move made before the journal whose source removal startup finished
// proves its download once nothing is left in it, and only then.
func TestALegacyMoveStartupFinishedProvesItsEmptiedDownload(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	moved := e.write("downloads/A/movie.mkv", "new release")
	e.catalog(keeper)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindSource, moved, keeper))
	e.finished(e.startup(""), key, []string{moved}, keeper)

	imp := New(e.st, stubProber{}, nil, Config{RootFolders: []string{e.movies}, AllowedDownloadDirs: []string{e.dl}})
	prove := func() error {
		t.Helper()
		lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(1))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Unlock()
		return imp.ProveMovieDownload(e.ctx, lock, ImportRequest{SourcePath: filepath.Join(e.dl, "A"), SourcePathIsLocal: true, MovieID: 1})
	}
	if err := prove(); err != nil {
		t.Fatalf("proof of the finished legacy move: %v", err)
	}

	// Anything left in the download is not something the move recorded.
	extra := e.write("downloads/A/movie.nfo", "notes")
	if err := prove(); !errors.Is(err, ErrDownloadNotProven) {
		t.Fatalf("proof with a file left in the download = %v, want ErrDownloadNotProven", err)
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	// Nor is a keeper that has gone since.
	if err := os.Remove(keeper); err != nil {
		t.Fatal(err)
	}
	if err := prove(); !errors.Is(err, ErrDownloadNotProven) {
		t.Fatalf("proof without the keeper = %v, want ErrDownloadNotProven", err)
	}
}

// A root a case-insensitive file system names through another spelling of
// a folder still depends on that folder: its identity is compared too.
func TestHoldsRootComparesFolderIdentity(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(base, "movies", "Arrival")
	if err := os.MkdirAll(filepath.Join(folder, "extras"), 0o750); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "movies", "ARRIVAL")
	if _, err := os.Stat(other); err != nil {
		t.Skip("the file system distinguishes case")
	}
	roots := legacyRoots{all: []string{filepath.Join(other, "extras")}}
	if why := roots.holdsRoot(folder); why == "" {
		t.Fatalf("holdsRoot(%q) = \"\"; want the root %q under another spelling of it", folder, roots.all[0])
	}
	if why := roots.holdsRoot(filepath.Join(base, "movies", "Other")); why != "" {
		t.Fatalf("holdsRoot of an unrelated folder = %q", why)
	}
}
