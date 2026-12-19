package download

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// renameNoReplace moves from to to, failing with EEXIST rather than
// replacing an entry already at to, and with errors.ErrUnsupported on a
// volume without such a rename.
func renameNoReplace(fromfd int, from string, tofd int, to string) error {
	return noReplaceResult(unix.RenameatxNp(fromfd, from, tofd, to, unix.RENAME_EXCL))
}

// noReplaceResult is err, the result of a no-replace rename, as
// errors.ErrUnsupported where the volume or system has none (as
// fsjournal's renameatNoReplace reads it).
func noReplaceResult(err error) error {
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) {
		return errors.ErrUnsupported
	}
	return err
}

// systemMountBoundary reports whether the folder name of the folder dirfd
// is on another mount than the folder holding it. Every mount has a device
// of its own on macOS, which has no bind mounts. parentDev is the device of
// the folder at dirfd.
func systemMountBoundary(dirfd int, name string, parentDev uint64) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	return uint64(st.Dev) != parentDev, nil //nolint:gosec // Dev is int32 on macOS, never negative
}

// pinFlags are the open flags that pin an entry other than a folder: a link
// itself (O_SYMLINK), or a file or FIFO for reading without blocking. macOS
// opens nothing without read permission (O_EVTONLY needs it too), so a file
// the service may not read cannot be pinned, and its item is not removed. A
// device or socket is not opened: opening a device can act on it.
func pinFlags(mode uint16) (int, error) {
	switch mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return unix.O_RDONLY | unix.O_SYMLINK | unix.O_CLOEXEC, nil
	case unix.S_IFREG, unix.S_IFIFO:
		return unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC, nil
	}
	return 0, fmt.Errorf("mode %o cannot be opened safely", mode)
}
