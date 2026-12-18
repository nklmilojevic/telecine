package library

import (
	"testing"

	"golang.org/x/sys/unix"
)

// Linux counts free blocks in f_frsize units, which a FUSE filesystem may
// report apart from f_bsize; one that reports no f_frsize uses f_bsize.
func TestAvailBytesCountsLinuxBlocksInFragmentSize(t *testing.T) {
	for _, tc := range []struct {
		sfs  unix.Statfs_t
		want uint64
	}{
		{unix.Statfs_t{Bavail: 10, Bsize: 131072, Frsize: 4096}, 10 * 4096},
		{unix.Statfs_t{Bavail: 10, Bsize: 4096, Frsize: 65536}, 10 * 65536},
		{unix.Statfs_t{Bavail: 10, Bsize: 4096}, 10 * 4096},
	} {
		if got := availBytes(&tc.sfs); got != tc.want {
			t.Errorf("bsize %d frsize %d: avail = %d; want %d", tc.sfs.Bsize, tc.sfs.Frsize, got, tc.want)
		}
	}
}
