package fsjournal

import "golang.org/x/sys/unix"

// modeBits returns the file type and permission bits of st.
func modeBits(st *unix.Stat_t) uint32 { return st.Mode }

// searchDir opens a directory only to walk through it: search permission
// is enough.
const searchDir = unix.O_PATH
