package fsjournal

import (
	"errors"

	"golang.org/x/sys/unix"
)

var statxFn = unix.Statx

// pinnedByFlags reports whether the immutable or append-only attribute of
// the entry at path, not followed, stops the service renaming or removing
// it or entries of it. A filesystem without such attributes pins nothing.
func pinnedByFlags(path string) (bool, error) {
	var stx unix.Statx_t
	err := statxFn(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, 0, &stx)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		// Kernels before 4.11 lack statx and some sandboxes deny it.
		return pinnedByInodeFlags(path)
	}
	if err != nil {
		return false, err
	}
	const pinned = unix.STATX_ATTR_IMMUTABLE | unix.STATX_ATTR_APPEND
	if stx.Attributes_mask&pinned != pinned {
		// A filesystem may keep the flags without reporting them through
		// statx, as JFS does; the mask says only what statx knows.
		return pinnedByInodeFlags(path)
	}
	return stx.Attributes&pinned != 0, nil
}

// pinnedByInodeFlags is pinnedByFlags through FS_IOC_GETFLAGS. Like
// lsattr, it reads only regular files and directories: the ioctl on any
// other entry reaches a driver or nothing, and a symlink has no flags.
func pinnedByInodeFlags(path string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false, err
	}
	if mode := st.Mode & unix.S_IFMT; mode != unix.S_IFREG && mode != unix.S_IFDIR {
		return false, nil
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	flags, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS)
	if errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EOPNOTSUPP) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// FS_IMMUTABLE_FL and FS_APPEND_FL, which statx reports as these.
	const pinned = unix.STATX_ATTR_IMMUTABLE | unix.STATX_ATTR_APPEND
	return flags&pinned != 0, nil
}
