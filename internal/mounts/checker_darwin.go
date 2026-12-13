package mounts

import (
	"fmt"
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

func cBytesToString[T ~int8 | ~uint8](buf []T) string {
	out := make([]byte, 0, len(buf))
	for _, b := range buf {
		if b == 0 {
			break
		}
		out = append(out, byte(b))
	}
	return string(out)
}

// Checker tells whether paths below a root are on the root's own mount.
type Checker struct {
	rootDev       uint64
	rootFsid      unix.Fsid
	rootMntOnName string
}

// NewChecker returns a Checker for the root at rootPath, which rootInfo
// describes without following a final symlink.
func NewChecker(rootPath string, rootInfo fs.FileInfo) (*Checker, error) {
	if rootInfo == nil {
		return nil, fmt.Errorf("cannot verify mount boundary for root %q: missing file info", rootPath)
	}
	sa, okA := rootInfo.Sys().(*syscall.Stat_t)
	if !okA || sa == nil {
		return nil, fmt.Errorf("cannot verify mount boundary for root %q: missing stat_t", rootPath)
	}
	var rootFS unix.Statfs_t
	if err := unix.Statfs(rootPath, &rootFS); err != nil {
		return nil, fmt.Errorf("statfs root %q: %w", rootPath, err)
	}
	return &Checker{
		rootDev:       uint64(sa.Dev),
		rootFsid:      rootFS.Fsid,
		rootMntOnName: cBytesToString(rootFS.Mntonname[:]),
	}, nil
}

// SameMount reports whether the entry at entryPath, which entryInfo
// describes, is on the root's mount: neither a mount point nor below one.
func (c *Checker) SameMount(entryPath string, entryInfo fs.FileInfo) (bool, error) {
	if entryInfo == nil {
		return false, fmt.Errorf("cannot verify mount boundary for %q: missing file info", entryPath)
	}
	sb, okB := entryInfo.Sys().(*syscall.Stat_t)
	if !okB || sb == nil {
		return false, fmt.Errorf("cannot verify mount boundary for %q: missing stat_t", entryPath)
	}
	if c.rootDev != uint64(sb.Dev) {
		return false, nil
	}
	// Symlinks cannot themselves be mount points on BSD/Darwin; avoid following dangling symlinks with statfs.
	if entryInfo.Mode()&fs.ModeSymlink != 0 {
		return true, nil
	}

	var entryFS unix.Statfs_t
	if err := unix.Statfs(entryPath, &entryFS); err != nil {
		return false, fmt.Errorf("statfs %q: %w", entryPath, err)
	}
	if c.rootFsid != entryFS.Fsid {
		return false, nil
	}
	if c.rootMntOnName != cBytesToString(entryFS.Mntonname[:]) {
		return false, nil
	}
	return true, nil
}
