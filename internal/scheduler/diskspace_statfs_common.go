//go:build linux || android || darwin || ios || freebsd || dragonfly || openbsd

package scheduler

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

func resolveExistingDiskSpacePath(targetPath string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(targetPath))
	if cleaned == "" || cleaned == "." {
		return "", errors.New("empty path for disk space check")
	}

	cur := cleaned
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat %q: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %q", cleaned)
		}
		cur = parent
	}
}

func computeAvailableDiskBytes(bavail, bsize uint64, target string) (int64, error) {
	if bsize == 0 {
		return 0, fmt.Errorf("invalid filesystem block size %d for %q", bsize, target)
	}
	if bavail > math.MaxInt64/bsize {
		return math.MaxInt64, nil
	}
	return int64(bavail * bsize), nil
}
