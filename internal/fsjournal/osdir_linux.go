package fsjournal

import (
	"errors"
	"strconv"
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
	ts, err := unix.TimeToTimespec(mtime)
	if err != nil {
		return err
	}
	times := [2]unix.Timespec{ts, ts}
	_, _, errno := unix.Syscall6(unix.SYS_UTIMENSAT, uintptr(fd), 0, uintptr(unsafe.Pointer(&times[0])), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// chmodAt sets the mode of the entry name of the directory dirfd without
// following a symlink. Kernels without fchmodat2 change it through a
// path-only descriptor of the entry, as the C library does.
func chmodAt(dirfd int, name string, mode uint32) error {
	err := unix.Fchmodat(dirfd, name, mode, unix.AT_SYMLINK_NOFOLLOW)
	if !errors.Is(err, unix.EOPNOTSUPP) {
		return err
	}
	fd, err := unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Chmod("/proc/self/fd/"+strconv.Itoa(fd), mode)
}
