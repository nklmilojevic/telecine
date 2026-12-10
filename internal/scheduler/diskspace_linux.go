//go:build linux || android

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
	blockSize := int64(st.Frsize) //nolint:unconvert // int32 on 32-bit Linux, int64 on 64-bit Linux
	if blockSize <= 0 {
		blockSize = int64(st.Bsize) //nolint:unconvert // int32 on 32-bit Linux, int64 on 64-bit Linux
	}
	if blockSize <= 0 {
		return 0, fmt.Errorf("invalid filesystem block size %d for %q", blockSize, cur)
	}
	return computeAvailableDiskBytes(st.Bavail, uint64(blockSize), cur)
}
