package library

import "golang.org/x/sys/unix"

// availBytes is the space statfs reports free to the service. Darwin
// counts blocks in f_bsize units, its fundamental block size.
func availBytes(sfs *unix.Statfs_t) uint64 {
	return sfs.Bavail * uint64(sfs.Bsize)
}
