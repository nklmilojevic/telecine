package fsjournal

import (
	"errors"

	"golang.org/x/sys/unix"
)

// pinnedByFlags reports whether the immutable or append-only attribute of
// the entry at path, not followed, stops the service renaming or removing
// it or entries of it. A filesystem without such attributes pins nothing.
func pinnedByFlags(path string) (bool, error) {
	var stx unix.Statx_t
	err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, 0, &stx)
	if errors.Is(err, unix.ENOSYS) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	const pinned = unix.STATX_ATTR_IMMUTABLE | unix.STATX_ATTR_APPEND
	return stx.Attributes&stx.Attributes_mask&pinned != 0, nil
}
