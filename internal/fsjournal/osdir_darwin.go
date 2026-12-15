package fsjournal

import (
	"time"

	"golang.org/x/sys/unix"
)

// modeBits returns the file type and permission bits of st.
func modeBits(st *unix.Stat_t) uint32 { return uint32(st.Mode) }

// searchDir opens a directory only to walk through it: search permission
// is enough.
const searchDir = unix.O_SEARCH

// setModTime sets the access and modification times of the open file fd,
// to the microsecond.
func setModTime(fd int, mtime time.Time) error {
	tv := unix.NsecToTimeval(mtime.UnixNano())
	return unix.Futimes(fd, []unix.Timeval{tv, tv})
}

// chmodAt sets the mode of the entry name of the directory dirfd without
// following a symlink.
func chmodAt(dirfd int, name string, mode uint32) error {
	return unix.Fchmodat(dirfd, name, mode, unix.AT_SYMLINK_NOFOLLOW)
}
