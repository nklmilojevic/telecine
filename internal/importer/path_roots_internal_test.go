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
