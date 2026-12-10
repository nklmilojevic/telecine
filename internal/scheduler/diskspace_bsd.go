//go:build freebsd || dragonfly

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
	if int64(st.Bsize) <= 0 {
		return 0, fmt.Errorf("invalid filesystem block size %d for %q", st.Bsize, cur)
	}
	if st.Bavail <= 0 {
		return 0, nil
	}
	return computeAvailableDiskBytes(uint64(st.Bavail), uint64(st.Bsize), cur)
}
