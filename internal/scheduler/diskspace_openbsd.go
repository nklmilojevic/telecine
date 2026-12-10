//go:build openbsd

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
	if st.F_bsize == 0 {
		return 0, fmt.Errorf("invalid filesystem block size %d for %q", st.F_bsize, cur)
	}
	if st.F_bavail <= 0 {
		return 0, nil
	}
	return computeAvailableDiskBytes(uint64(st.F_bavail), uint64(st.F_bsize), cur)
}
