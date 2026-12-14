package fsjournal

import (
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// modeBits returns the file type and permission bits of st.
func modeBits(st *unix.Stat_t) uint32 { return st.Mode }

// searchDir opens a directory only to walk through it: search permission
// is enough.
const searchDir = unix.O_PATH

// setModTime sets the access and modification times of the open file fd to
// the nanosecond, as futimens does: utimensat with no path names fd itself.
func setModTime(fd int, mtime time.Time) error {
	ts := unix.NsecToTimespec(mtime.UnixNano())
	times := [2]unix.Timespec{ts, ts}
	_, _, errno := unix.Syscall6(unix.SYS_UTIMENSAT, uintptr(fd), 0, uintptr(unsafe.Pointer(&times[0])), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
