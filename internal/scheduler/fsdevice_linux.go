//go:build linux

package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func defaultSameFilesystem(srcPath, dstPath string) (bool, error) {
	srcExisting, srcInfo, err := resolveExistingPath(srcPath)
	if err != nil {
		return false, err
	}
	dstExisting, dstInfo, err := resolveExistingPath(dstPath)
	if err != nil {
		return false, err
	}
	srcStat, ok1 := srcInfo.Sys().(*syscall.Stat_t)
	dstStat, ok2 := dstInfo.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 || srcStat == nil || dstStat == nil {
		return false, errors.New("filesystem device metadata unavailable")
	}

	srcMnt, hasSrcMnt := linuxMountID(srcExisting)
	dstMnt, hasDstMnt := linuxMountID(dstExisting)
	return sameLinuxFilesystemMeta(
		srcStat.Dev,
		dstStat.Dev,
		srcMnt,
		dstMnt,
		hasSrcMnt,
		hasDstMnt,
	)
}

func defaultSameStorageDevice(srcPath, dstPath string) (bool, error) {
	_, srcInfo, err := resolveExistingPath(srcPath)
	if err != nil {
		return false, err
	}
	_, dstInfo, err := resolveExistingPath(dstPath)
	if err != nil {
		return false, err
	}
	srcStat, ok1 := srcInfo.Sys().(*syscall.Stat_t)
	dstStat, ok2 := dstInfo.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 || srcStat == nil || dstStat == nil {
		return false, errors.New("filesystem device metadata unavailable")
	}
	return sameLinuxSharedCapacity(srcStat.Dev, dstStat.Dev), nil
}

func linuxMountID(existingPath string) (uint64, bool) {
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, existingPath, 0, unix.STATX_MNT_ID, &stx); err == nil {
		if stx.Mask&unix.STATX_MNT_ID != 0 {
			return stx.Mnt_id, true
		}
	}

	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return 0, false
	}
	absPath, err := filepath.Abs(existingPath)
	if err != nil {
		return 0, false
	}
	if evalPath, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = evalPath
	}
	return parseMountInfoForPath(data, absPath)
}
