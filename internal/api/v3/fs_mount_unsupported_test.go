//go:build unix && !linux && !darwin && !freebsd && !dragonfly

package v3

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const wantMovieMoveMountChecker = false

func TestCrossDeviceCopyRejectsUnsupportedMountChecker(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "copy")
	if err := copyDirPreservingModes(context.Background(), src, dst); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("copy with unsupported mount checker: got %v, want errors.ErrUnsupported", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsupported copy created a destination: %v", err)
	}
}
