package fsjournal

import (
	"golang.org/x/sys/unix"
)

// pinnedByFlags reports whether the immutable or append-only flag of the
// entry at path, not followed, stops the service renaming or removing it or
// entries of it.
func pinnedByFlags(path string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false, err
	}
	const pinned = unix.UF_IMMUTABLE | unix.SF_IMMUTABLE | unix.UF_APPEND | unix.SF_APPEND
	return st.Flags&pinned != 0, nil
}
