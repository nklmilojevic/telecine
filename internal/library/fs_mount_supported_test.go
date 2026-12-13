package library

import (
	"os"
	"testing"
)

func TestNewMovieMoveMountCheckerSupported(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	info, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newMountBoundaryChecker(root, info); err != nil {
		t.Fatalf("initialize mount boundary checker: %v", err)
	}
}
