package fsjournal

import "golang.org/x/sys/unix"

// modeBits returns the file type and permission bits of st.
func modeBits(st *unix.Stat_t) uint32 { return uint32(st.Mode) }
