package scheduler

import (
	"errors"
	"strconv"
	"strings"
)

// sameLinuxFilesystemMeta compares Linux device and mount IDs for rename/link compatibility.
// Separate bind mounts of the same device share Dev but have distinct mount IDs and return
// EXDEV on link/rename. Unavailable mount IDs return an error so callers budget a copy.
func sameLinuxFilesystemMeta(srcDev, dstDev, srcMntID, dstMntID uint64, hasSrcMnt, hasDstMnt bool) (bool, error) {
	if !hasSrcMnt || !hasDstMnt {
		return false, errors.New("linux mount id metadata unavailable")
	}
	return srcDev == dstDev && srcMntID == dstMntID, nil
}

func parseLinuxMountID(fdInfo []byte) (uint64, bool) {
	for line := range strings.SplitSeq(string(fdInfo), "\n") {
		if value, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			id, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			return id, err == nil && id != 0
		}
	}
	return 0, false
}
