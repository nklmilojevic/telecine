package library

import "golang.org/x/sys/unix"

// availBytes is the space statfs reports free to the service. Linux counts
// blocks in f_frsize units; f_bsize is only the preferred I/O size, and a
// FUSE filesystem may report the two apart.
func availBytes(sfs *unix.Statfs_t) uint64 {
	size := sfs.Frsize
	if size <= 0 {
		size = sfs.Bsize
	}
	return sfs.Bavail * uint64(size) //nolint:gosec // a block size is never negative
}
