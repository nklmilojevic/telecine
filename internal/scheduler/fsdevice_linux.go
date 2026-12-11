//go:build linux

package scheduler

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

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
	src, srcInfo, err := resolveExistingPath(srcPath)
	if err != nil {
		return false, err
	}
	dst, dstInfo, err := resolveExistingPath(dstPath)
	if err != nil {
		return false, err
	}
	srcStat, ok1 := srcInfo.Sys().(*syscall.Stat_t)
	dstStat, ok2 := dstInfo.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 || srcStat == nil || dstStat == nil {
		return false, errors.New("filesystem device metadata unavailable")
	}
	if srcStat.Dev == dstStat.Dev {
		return true, nil
	}

	var srcFS, dstFS unix.Statfs_t
	if err := unix.Statfs(src, &srcFS); err != nil {
		return false, fmt.Errorf("statfs %q: %w", src, err)
	}
	const zfsSuperMagic = 0x2fc12fc1
	srcType := uint32(srcFS.Type)
	if srcType != unix.BTRFS_SUPER_MAGIC && srcType != zfsSuperMagic {
		return false, nil
	}
	if err := unix.Statfs(dst, &dstFS); err != nil {
		return false, fmt.Errorf("statfs %q: %w", dst, err)
	}
	if uint32(dstFS.Type) != srcType {
		return false, nil
	}
	if srcType == zfsSuperMagic {
		return false, errors.New("ZFS pool identity unavailable for distinct datasets")
	}
	// Btrfs can assign a different st_dev and statfs f_fsid to each subvolume.
	srcID, err := linuxBtrfsFilesystemID(src)
	if err != nil {
		return false, err
	}
	dstID, err := linuxBtrfsFilesystemID(dst)
	if err != nil {
		return false, err
	}
	return srcID == dstID, nil
}

func linuxBtrfsFilesystemID(path string) ([16]byte, error) {
	type fsInfo struct {
		_    [16]byte
		fsID [16]byte
		_    [992]byte
	}
	var info fsInfo
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return info.fsID, fmt.Errorf("open Btrfs path %q: %w", path, err)
	}
	defer func() { _ = unix.Close(fd) }()
	// BTRFS_IOC_FS_INFO is _IOR(0x94, 31, struct btrfs_ioctl_fs_info_args).
	// Use the architecture's _IOC_READ bits from another _IOR request.
	const request = (unix.FS_IOC_GETFLAGS & 0xe0000000) | (1024 << 16) | (0x94 << 8) | 31
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(unsafe.Pointer(&info))); errno != 0 {
		return info.fsID, fmt.Errorf("read Btrfs filesystem ID for %q: %w", path, errno)
	}
	if info.fsID == ([16]byte{}) {
		return info.fsID, fmt.Errorf("empty Btrfs filesystem ID for %q", path)
	}
	return info.fsID, nil
}

func linuxMountID(existingPath string) (uint64, bool) {
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, existingPath, 0, unix.STATX_MNT_ID, &stx); err == nil {
		if stx.Mask&unix.STATX_MNT_ID != 0 {
			return stx.Mnt_id, true
		}
	}

	fd, err := unix.Open(existingPath, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, false
	}
	defer func() { _ = unix.Close(fd) }()
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return 0, false
	}
	return parseLinuxMountID(data)
}
