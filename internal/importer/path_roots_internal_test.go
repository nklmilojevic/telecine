package importer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A configured root that is a symlink below another configured root is
// checked from itself, in either order the roots are given.
func TestNoSymlinkBelowRootUsesTheMostSpecificRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(base, "downloads")
	target := filepath.Join(base, "elsewhere")
	for _, d := range []string{parent, filepath.Join(target, "release")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	child := filepath.Join(parent, "child")
	if err := os.Symlink(target, child); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, "release"), filepath.Join(target, "linked")); err != nil {
		t.Fatal(err)
	}
	for _, roots := range [][]string{{parent, child}, {child, parent}} {
		if err := ensureNoSymlinkBelowRoot(roots, filepath.Join(child, "release", "movie.mkv")); err != nil {
			t.Fatalf("roots %q: %v", roots, err)
		}
		if err := ensureNoSymlinkBelowRoot(roots, filepath.Join(child, "linked", "movie.mkv")); !errors.Is(err, ErrPathTraversal) {
			t.Fatalf("roots %q: a link below the child root = %v, want ErrPathTraversal", roots, err)
		}
	}
}

// A relative root is taken from the working directory, as containment
// takes it, so an absolute path below it passes.
func TestNoSymlinkBelowRootAcceptsAbsolutePathsBelowARelativeRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "downloads", "release"), 0o750); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	if err := ensureNoSymlinkBelowRoot([]string{"downloads"}, filepath.Join(base, "downloads", "release", "movie.mkv")); err != nil {
		t.Fatalf("absolute source below a relative root: %v", err)
	}
}

// A series root registered under another spelling of a movie root (a
// symlink alias and its target) is the same directory: its registration for
// series is not overridden by the movie root's, while a movie root strictly
// inside it is still the movie root's.
func TestASeriesRootAliasOfAMovieRootIsRefused(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	media, alias := filepath.Join(base, "media"), filepath.Join(base, "alias")
	films := filepath.Join(media, "films")
	if err := os.MkdirAll(films, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(media, alias); err != nil {
		t.Skipf("symlink: %v", err)
	}
	for _, tc := range []struct{ movie, series string }{{alias, media}, {media, alias}} {
		if _, _, err := EnsureContainedInMovieRoots([]string{tc.movie}, []string{tc.series}, filepath.Join(media, "Dune (2021)")); !errors.Is(err, ErrPathOutsideAllowedRoot) {
			t.Fatalf("movie root %s, series root %s: %v, want the path refused", tc.movie, tc.series, err)
		}
		if _, matched, err := EnsureContainedInMovieRoots([]string{tc.movie, films}, []string{tc.series}, filepath.Join(films, "Dune (2021)")); err != nil || matched != films {
			t.Fatalf("movie root %s inside series root %s: matched %q, %v; want it allowed", films, tc.series, matched, err)
		}
	}
}

// A registered series root that is absent, its volume not mounted, still
// holds its place in the movie root: a movie placed there would be hidden
// when the volume is mounted again.
func TestAnAbsentSeriesRootInsideAMovieRootIsRefused(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(base, "media")
	if err := os.MkdirAll(media, 0o755); err != nil {
		t.Fatal(err)
	}
	tv := filepath.Join(media, "TV")
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{tv}, filepath.Join(tv, "Dune (2021)")); !errors.Is(err, ErrPathOutsideAllowedRoot) {
		t.Fatalf("movie inside the absent series root: %v, want it refused", err)
	}
	if _, err := os.Lstat(tv); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("series root after the check: %v, want it still absent", err)
	}
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{tv}, filepath.Join(media, "Dune (2021)")); err != nil {
		t.Fatalf("movie beside the absent series root: %v", err)
	}
	// Whether the filesystem will tell tv from TV cannot be asked of a name
	// that is absent: the place is held in either case.
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{tv}, filepath.Join(media, "tv", "Dune (2021)")); !errors.Is(err, ErrPathOutsideAllowedRoot) {
		t.Fatalf("movie inside the absent series root spelled tv: %v, want it refused", err)
	}
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{filepath.Join(media, "TV", "Shows")}, filepath.Join(media, "tv", "shows", "Dune (2021)")); !errors.Is(err, ErrPathOutsideAllowedRoot) {
		t.Fatalf("movie inside an absent nested series root spelled in lower case: %v, want it refused", err)
	}
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{filepath.Join(media, "TV", "Shows")}, filepath.Join(media, "tv", "Dune (2021)")); err != nil {
		t.Fatalf("movie beside the absent nested series root: %v", err)
	}
}

// On a filesystem that tells case apart, an existing directory spelled
// unlike an absent series root is another directory: the root holds no
// place in it.
func TestAnExistingDirectorySpelledUnlikeAnAbsentSeriesRootIsNotHeld(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(base, "media")
	if err := os.MkdirAll(filepath.Join(media, "tv", "Dune (2021)"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(media, "TV")); err == nil {
		t.Skip("the filesystem ignores case")
	}
	tv := filepath.Join(media, "TV")
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{tv}, filepath.Join(media, "tv", "Dune (2021)", "Dune.mkv")); err != nil {
		t.Fatalf("movie in the existing folder tv beside the absent series root TV: %v", err)
	}
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{filepath.Join(tv, "Shows")}, filepath.Join(media, "tv", "shows", "Dune (2021)")); err != nil {
		t.Fatalf("movie below the existing folder tv beside the absent series root TV/Shows: %v", err)
	}
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{filepath.Join(media, "Films", "TV")}, filepath.Join(media, "films", "tv", "Dune (2021)")); !errors.Is(err, ErrPathOutsideAllowedRoot) {
		t.Fatalf("movie in a folder absent under both spellings: %v, want it refused", err)
	}
}

// On a filesystem that ignores case, a destination naming a series root in
// another case is inside that root, and a movie root registered below it
// under another case still owns its own files.
func TestASeriesRootNamedInAnotherCaseIsRefused(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(base, "media")
	tv := filepath.Join(media, "TV")
	films := filepath.Join(tv, "Films")
	if err := os.MkdirAll(films, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(media, "tv")); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}
	if _, _, err := EnsureContainedInMovieRoots([]string{media}, []string{tv}, filepath.Join(media, "tv", "Dune (2021)")); !errors.Is(err, ErrPathOutsideAllowedRoot) {
		t.Fatalf("movie in the series root spelled tv: %v, want it refused", err)
	}
	if _, _, err := EnsureContainedInMovieRoots([]string{media, films}, []string{tv}, filepath.Join(media, "tv", "films", "Dune (2021)")); err != nil {
		t.Fatalf("movie in the movie root inside it, spelled in lower case: %v", err)
	}
}
