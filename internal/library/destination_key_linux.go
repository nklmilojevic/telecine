package library

import (
	"golang.org/x/sys/unix"
)

// parentSharesRules is false: ext4, f2fs and tmpfs fold case per folder,
// so a parent's rule says nothing of its child's.
const parentSharesRules = false

// fsCasefoldFL is FS_CASEFOLD_FL, the inode flag of a folder whose names
// ext4, f2fs and tmpfs look up folding case and normalization.
const fsCasefoldFL = 0x40000000

// ownRules reads the rules of dir from its filesystem: the casefold flag of
// the folder itself where the filesystem keeps one, and strict rules for a
// filesystem that never folds. Any other filesystem states nothing.
func ownRules(dir string) (r spellingRules, caseKnown, formKnown bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return spellingRules{}, false, false
	}
	switch uint32(st.Type) { //nolint:gosec // a filesystem magic fits 32 bits
	case unix.EXT4_SUPER_MAGIC, unix.F2FS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return spellingRules{}, false, false
		}
		defer func() { _ = unix.Close(fd) }()
		flags, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS)
		if err != nil {
			return spellingRules{}, false, false
		}
		folds := flags&fsCasefoldFL != 0
		return spellingRules{foldsCase: folds, foldsForm: folds}, true, true
	case unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC:
		return spellingRules{}, true, true
	}
	return spellingRules{}, false, false
}
