package download

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameNoReplace moves from to to, failing with EEXIST rather than
// replacing an entry already at to.
func renameNoReplace(fromfd int, from string, tofd int, to string) error {
	err := unix.Renameat2(fromfd, from, tofd, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) {
		return errors.ErrUnsupported
	}
	return err
}

// systemMountBoundary reports whether the folder name of the folder dirfd
// is a mount point, or on another mount than the folder holding it: by
// the kernel's mount root attribute and mount ID where statx gives them,
// so a bind mount of the same filesystem is one too, and by device
// otherwise. parentDev is the device of the folder at dirfd.
func systemMountBoundary(dirfd int, name string, parentDev uint64) (bool, error) {
	var parent, child unix.Statx_t
	const mask = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_MNT_ID
	if err := unix.Statx(dirfd, ".", unix.AT_SYMLINK_NOFOLLOW, mask, &parent); err != nil {
		return false, err
	}
	if err := unix.Statx(dirfd, name, unix.AT_SYMLINK_NOFOLLOW, mask, &child); err != nil {
		return false, err
	}
	if child.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 && child.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		return true, nil
	}
	if parent.Mask&child.Mask&unix.STATX_MNT_ID != 0 && parent.Mnt_id != child.Mnt_id {
		return true, nil
	}
	return unix.Mkdev(child.Dev_major, child.Dev_minor) != parentDev, nil
}

// pinFlags are the open flags that pin an entry other than a folder: a
// path descriptor, which opens a link, a FIFO or a device without acting on
// it and needs no permission on it.
func pinFlags(uint32) (int, error) {
	return unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC, nil
}
