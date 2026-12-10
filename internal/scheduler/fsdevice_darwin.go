//go:build darwin || ios

package scheduler

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func defaultSameStorageDevice(srcPath, dstPath string) (bool, error) {
	same, err := defaultSameFilesystem(srcPath, dstPath)
	if same || err != nil {
		return same, err
	}
	for _, path := range []string{srcPath, dstPath} {
		existing, _, err := resolveExistingPath(path)
		if err != nil {
			return false, err
		}
		var stat unix.Statfs_t
		if err := unix.Statfs(existing, &stat); err != nil {
			return false, fmt.Errorf("statfs %q: %w", existing, err)
		}
		if unix.ByteSliceToString(stat.Fstypename[:]) != "apfs" {
			return false, nil
		}
	}
	return false, errors.New("APFS container identity unavailable for distinct volumes")
}
