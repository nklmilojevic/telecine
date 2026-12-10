//go:build windows

package scheduler

import (
	"fmt"
	"math"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func defaultAvailableDiskSpace(targetPath string) (int64, error) {
	cur, info, err := resolveExistingPath(targetPath)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		cur = filepath.Dir(cur)
	}
	dirPtr, err := windows.UTF16PtrFromString(cur)
	if err != nil {
		return 0, fmt.Errorf("encode windows path %q: %w", cur, err)
	}
	var freeBytesAvailable, totalBytes, totalFreeBytes uint64
	if err := windows.GetDiskFreeSpaceEx(dirPtr, &freeBytesAvailable, &totalBytes, &totalFreeBytes); err != nil {
		return 0, fmt.Errorf("GetDiskFreeSpaceEx %q: %w", cur, err)
	}
	if freeBytesAvailable > math.MaxInt64 {
		return math.MaxInt64, nil
	}
	return int64(freeBytesAvailable), nil
}
