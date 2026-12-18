package download

import (
	"golang.org/x/sys/unix"
)

// renameNoReplace moves from to to, failing with EEXIST rather than
// replacing an entry already at to.
func renameNoReplace(fromfd int, from string, tofd int, to string) error {
	return unix.RenameatxNp(fromfd, from, tofd, to, unix.RENAME_EXCL)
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
