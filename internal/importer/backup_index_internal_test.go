package importer

import (
	"os"
	"path/filepath"
	"testing"
)

// A rescan reads each directory once for pre-journal backups, however many
// catalogued files it holds.
func TestRescanMovieReadsEachDirectoryOnceForBackups(t *testing.T) {
	e := newLegacyEnv(t)
	first := e.write("movies/Arrival (2016)/Arrival (2016) 1080p.mkv", "1080p")
	second := e.write("movies/Arrival (2016)/Arrival (2016) 2160p.mkv", "2160p")
	e.catalog(first)
	e.catalog(second)

	reads := make(map[string]int)
	saved := readDirForBackups
	readDirForBackups = func(dir string) ([]os.DirEntry, error) {
		reads[dir]++
		return saved(dir)
	}
	t.Cleanup(func() { readDirForBackups = saved })

	imp := New(e.st, stubProber{}, nil, Config{RootFolders: []string{e.movies}})
	if _, err := imp.RescanMovie(e.ctx, 1); err != nil {
		t.Fatal(err)
	}
	if n := reads[filepath.Dir(first)]; n != 1 {
		t.Fatalf("the movie folder was read %d times for backups, want once", n)
	}
}
