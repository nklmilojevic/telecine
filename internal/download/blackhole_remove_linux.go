package download

import (
	"errors"
	"fmt"

	"github.com/nklmilojevic/telecine/internal/mounts"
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

// statxAt is unix.Statx, which a sandbox may deny; fdMountID is
// mounts.FDMountID.
var (
	statxAt   = unix.Statx
	fdMountID = mounts.FDMountID
)

// systemMountBoundary reports whether the folder name of the folder dirfd
// is a mount point, or on another mount than the folder holding it: by
// the kernel's mount root attribute and mount ID where statx gives them,
// and otherwise by the mount IDs /proc/self/fdinfo gives for dirfd and for
// name opened relative to it, so a bind mount of the same filesystem is
// one too. Where neither says, it is not known. parentDev is the device of
// the folder at dirfd.
func systemMountBoundary(dirfd int, name string, parentDev uint64) (bool, error) {
	var parent, child unix.Statx_t
	const mask = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_MNT_ID
	err := statxAt(dirfd, ".", unix.AT_SYMLINK_NOFOLLOW, mask, &parent)
	if err == nil {
		err = statxAt(dirfd, name, unix.AT_SYMLINK_NOFOLLOW, mask, &child)
	}
	switch {
	case errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES):
		// statx denied, or missing: the descriptors say.
		return fdMountBoundary(dirfd, name, parentDev)
	case err != nil:
		return false, err
	}
	if child.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 && child.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		return true, nil
	}
	if unix.Mkdev(child.Dev_major, child.Dev_minor) != parentDev {
		return true, nil
	}
	if parent.Mask&child.Mask&unix.STATX_MNT_ID == 0 {
		return fdMountBoundary(dirfd, name, parentDev)
	}
	return parent.Mnt_id != child.Mnt_id, nil
}

// fdMountBoundary is systemMountBoundary by the mount IDs of dirfd and of
// name opened relative to it as a path descriptor, which reaches into a
// mount at name and needs no permission on it.
func fdMountBoundary(dirfd int, name string, parentDev uint64) (bool, error) {
	parentID, err := fdMountID(dirfd)
	if err != nil {
		return false, fmt.Errorf("mount of the folder holding %q: %w", name, err)
	}
	fd, err := unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	if st.Dev != parentDev {
		return true, nil
	}
	childID, err := fdMountID(fd)
	if err != nil {
		return false, fmt.Errorf("mount of %q: %w", name, err)
	}
	return parentID != childID, nil
}

// pinFlags are the open flags that pin an entry other than a folder: a
// path descriptor, which opens a link, a FIFO or a device without acting on
// it and needs no permission on it.
func pinFlags(uint32) (int, error) {
	return unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC, nil
}
