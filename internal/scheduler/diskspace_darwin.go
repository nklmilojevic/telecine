//go:build darwin || ios

package scheduler

import (
	"fmt"
	"syscall"
)

func defaultAvailableDiskSpace(targetPath string) (int64, error) {
	cur, err := resolveExistingDiskSpacePath(targetPath)
	if err != nil {
		return 0, err
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(cur, &st); err != nil {
		return 0, fmt.Errorf("statfs %q: %w", cur, err)
	}
	if st.Bsize == 0 {
		return 0, fmt.Errorf("invalid filesystem block size %d for %q", st.Bsize, cur)
	}
	return computeAvailableDiskBytes(st.Bavail, uint64(st.Bsize), cur)
}
