//go:build unix

package scheduler

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func defaultAvailableDiskSpace(targetPath string) (int64, error) {
	cleaned := filepath.Clean(strings.TrimSpace(targetPath))
	if cleaned == "" || cleaned == "." {
		return 0, errors.New("empty path for disk space check")
	}

	cur := cleaned
	for {
		if _, err := os.Stat(cur); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("stat %q: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return 0, fmt.Errorf("no existing ancestor for %q", cleaned)
		}
		cur = parent
	}

	var st syscall.Statfs_t
	if err := syscall.Statfs(cur, &st); err != nil {
		return 0, fmt.Errorf("statfs %q: %w", cur, err)
	}
	if st.Bsize <= 0 {
		return 0, fmt.Errorf("invalid filesystem block size %d for %q", st.Bsize, cur)
	}
	bsize := uint64(st.Bsize)
	if st.Bavail > math.MaxInt64/bsize {
		return math.MaxInt64, nil
	}
	return int64(st.Bavail * bsize), nil
}
