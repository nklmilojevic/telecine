package fsjournal_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// TestUnremovableChecksTheMountOfAResolvedSymlinkParent puts a file
// directly under a symlinked root folder whose target is on another mount
// than the symlink: the file's mount is the target's.
func TestUnremovableChecksTheMountOfAResolvedSymlinkParent(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "mnt", "movies")
	if err := os.MkdirAll(real, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "movies")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "movie.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatal(err)
	}
	// The symlink is on its own mount; everything below its target is on
	// the target's. An entry named through the symlink is on the
	// symlink's mount, so the walk must pass resolved paths.
	var checked []string
	onTargetMount := func(root string, info fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error) {
		rootOnTarget := root == real && info.Mode()&fs.ModeSymlink == 0
		return func(path string, _ fs.FileInfo) (bool, error) {
			checked = append(checked, path)
			return rootOnTarget && strings.HasPrefix(path, real+string(filepath.Separator)), nil
		}, nil
	}

	reason, err := fsjournal.Unremovable(filepath.Join(link, "movie.mkv"), onTargetMount)
	if err != nil || reason != "" {
		t.Fatalf("Unremovable through a symlinked root = %q, %v; want removable", reason, err)
	}
	if want := []string{filepath.Join(real, "movie.mkv")}; !slices.Equal(checked, want) {
		t.Fatalf("mount checked for %q; want %q", checked, want)
	}
}
