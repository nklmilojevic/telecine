package importer

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// Two spellings a file system folds to one name are one directory entry:
// a catalogued name that is only another spelling of a single-file
// download goes with it.
func TestOutsideDownloadRefusesAnotherSpellingOfTheDownloadFile(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	composed, decomposed := "Am\u00e9lie.mkv", "Ame\u0301lie.mkv"
	keeper := filepath.Join(dir, composed)
	if err := os.WriteFile(keeper, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{decomposed, "AM\u00c9LIE.mkv"} {
		source := filepath.Join(dir, alias)
		info, err := os.Stat(source)
		if err != nil {
			t.Logf("%q is not another spelling of %q on this file system", alias, composed)
			continue
		}
		if outside, err := outsideDownload(source, info, keeper); err != nil || outside {
			t.Fatalf("outsideDownload(%q, %q) = %v, %v; want the one entry refused", source, keeper, outside, err)
		}
	}

	// A second link under another name in the same directory is a
	// separate entry.
	other := filepath.Join(dir, "Amelie (2001).mkv")
	if err := os.Link(keeper, other); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(keeper)
	if err != nil {
		t.Fatal(err)
	}
	if outside, err := outsideDownload(keeper, info, other); err != nil || !outside {
		t.Fatalf("outsideDownload(%q, %q) = %v, %v; want a separate entry", keeper, other, outside, err)
	}
}

// A library folder that is a bind mount of a directory inside a folder
// download names that directory's entries: no ancestor of the catalogued
// file is the download folder, yet removing the download removes it.
func TestOutsideDownloadRefusesALibraryFolderAliasingADownloadSubdirectory(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(base, "downloads", "Arrival.2016")
	sub := filepath.Join(release, "Feature")
	movie := filepath.Join(base, "movies", "Arrival (2016)")
	for _, d := range []string{sub, movie} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sub, "Arrival.mkv"), []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(sub, "Arrival.mkv"), filepath.Join(movie, "Arrival.mkv")); err != nil {
		t.Fatal(err)
	}
	// Stand in for the bind mount: the library folder has the download
	// subdirectory's identity.
	prev := statDir
	statDir = func(p string) (fs.FileInfo, error) {
		if p == movie {
			p = sub
		}
		return os.Stat(p)
	}
	t.Cleanup(func() { statDir = prev })
	info, err := os.Stat(release)
	if err != nil {
		t.Fatal(err)
	}
	if outside, err := outsideDownload(release, info, filepath.Join(movie, "Arrival.mkv")); err != nil || outside {
		t.Fatalf("outsideDownload = %v, %v; want the aliased library folder refused", outside, err)
	}

	statDir = prev
	if outside, err := outsideDownload(release, info, filepath.Join(movie, "Arrival.mkv")); err != nil || !outside {
		t.Fatalf("outsideDownload = %v, %v; want a library folder of its own outside the download", outside, err)
	}
}

// A proof checks each library file against one listing of the download's
// directories, not a fresh walk of the download per file.
func TestADownloadScopeListsTheDownloadOnce(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(base, "downloads", "Severance.S01")
	library := filepath.Join(base, "tv", "Severance", "Season 01")
	for _, d := range []string{filepath.Join(release, "Extras"), library} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(release)
	if err != nil {
		t.Fatal(err)
	}
	scope := &downloadScope{source: release, info: info}
	for i, name := range []string{"E01.mkv", "E02.mkv"} {
		if outside, err := scope.leaves(filepath.Join(library, name)); err != nil || !outside {
			t.Fatalf("leaves(%q) = %v, %v; want the library file outside", name, outside, err)
		}
		if len(scope.inside) != 2 {
			t.Fatalf("listed %d directories; want the download and its Extras", len(scope.inside))
		}
		if i == 0 {
			// A directory made after the listing is not seen: the listing
			// is not repeated.
			if err := os.Mkdir(filepath.Join(release, "Later"), 0o750); err != nil {
				t.Fatal(err)
			}
		}
	}
}
