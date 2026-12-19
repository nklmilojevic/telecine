//go:build linux

package mounts

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

type linuxMountIDSpace uint8

const (
	linuxMountIDUnique linuxMountIDSpace = iota + 1
	linuxMountIDLegacy
)

// ErrAutomount means an entry is an automount point that has not been
// mounted: what it leads to is a mount of its own, unknown until mounted.
var ErrAutomount = errors.New("entry is an automount point")

var (
	linuxLiveMountIDFn = linuxLiveMountID
	statxFn            = unix.Statx
)

// Checker tells whether paths below a root are on the root's own mount.
// It trusts only the kernel's live mount identity of each entry: a
// snapshot of the mount table could miss a mount made during a walk.
type Checker struct {
	rootMountID uint64
	root        syscall.Stat_t
	idSpace     linuxMountIDSpace
}

// NewChecker returns a Checker for the root at rootPath, which rootInfo
// describes without following a final symlink.
func NewChecker(rootPath string, rootInfo fs.FileInfo) (*Checker, error) {
	st, err := statOf(rootPath, rootInfo)
	if err != nil {
		return nil, err
	}
	id, space, err := linuxLiveMountIDFn(rootPath, 0)
	if err != nil {
		return nil, fmt.Errorf("determine mount identity for root %q: %w", rootPath, err)
	}
	return &Checker{rootMountID: id, root: *st, idSpace: space}, nil
}

// SameMount reports whether the entry at entryPath, which entryInfo
// describes, is on the root's mount: neither a mount point nor below one.
// The mount identity decides for a file, even where device numbers
// differ, as they do between an overlay's directories and files. A
// directory must also be on the root's device: a Btrfs subvolume that is
// not mounted of its own shares its parent's mount but has a device of its
// own, and removing what is in it is not removing what is in the root.
func (c *Checker) SameMount(entryPath string, entryInfo fs.FileInfo) (bool, error) {
	st, err := statOf(entryPath, entryInfo)
	if err != nil {
		return false, err
	}
	if entryInfo.IsDir() && st.Dev != c.root.Dev {
		return false, nil
	}
	id, _, err := linuxLiveMountIDFn(entryPath, c.idSpace)
	if err != nil {
		return false, fmt.Errorf("determine mount identity for %q: %w", entryPath, err)
	}
	return id == c.rootMountID, nil
}

func statOf(path string, info fs.FileInfo) (*syscall.Stat_t, error) {
	if info == nil {
		return nil, fmt.Errorf("cannot verify mount boundary for %q: missing file info", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return nil, fmt.Errorf("cannot verify mount boundary for %q: missing stat_t", path)
	}
	return st, nil
}

// statxMountID returns the mount identity statx reported, whether it
// reported one, or ErrAutomount for an automount point not yet mounted.
func statxMountID(path string, stx *unix.Statx_t, mask uint32) (uint64, bool, error) {
	if stx.Attributes_mask&unix.STATX_ATTR_AUTOMOUNT != 0 && stx.Attributes&unix.STATX_ATTR_AUTOMOUNT != 0 {
		return 0, false, fmt.Errorf("%q: %w", path, ErrAutomount)
	}
	return stx.Mnt_id, stx.Mask&mask != 0, nil
}

func linuxLiveMountID(path string, requiredSpace linuxMountIDSpace) (uint64, linuxMountIDSpace, error) {
	// AT_NO_AUTOMOUNT: deciding whether to keep an entry must not mount
	// what it leads to.
	const flags = unix.AT_SYMLINK_NOFOLLOW | unix.AT_NO_AUTOMOUNT
	if requiredSpace == 0 || requiredSpace == linuxMountIDUnique {
		var stx unix.Statx_t
		if err := statxFn(unix.AT_FDCWD, path, flags, unix.STATX_MNT_ID_UNIQUE, &stx); err == nil {
			if id, ok, err := statxMountID(path, &stx, unix.STATX_MNT_ID_UNIQUE); err != nil || ok {
				return id, linuxMountIDUnique, err
			}
		}
		if requiredSpace == linuxMountIDUnique {
			return 0, 0, fmt.Errorf("statx STATX_MNT_ID_UNIQUE unavailable for %q", path)
		}
	}

	var stx unix.Statx_t
	if err := statxFn(unix.AT_FDCWD, path, flags, unix.STATX_MNT_ID, &stx); err == nil {
		if id, ok, err := statxMountID(path, &stx, unix.STATX_MNT_ID); err != nil || ok {
			return id, linuxMountIDLegacy, err
		}
	}

	id, err := linuxFDInfoMountID(path)
	if err != nil {
		return 0, 0, fmt.Errorf("live mount identity unavailable for %q (requires statx mount IDs or /proc/self/fdinfo): %w", path, err)
	}
	return id, linuxMountIDLegacy, nil
}

func linuxFDInfoMountID(path string) (uint64, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("open O_PATH %q: %w", path, err)
	}
	defer func() { _ = unix.Close(fd) }()
	return FDMountID(fd)
}

// FDMountID is the mount ID of the open descriptor fd, as
// /proc/self/fdinfo gives it, for a system or sandbox without statx mount
// IDs.
func FDMountID(fd int) (uint64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return 0, fmt.Errorf("read /proc/self/fdinfo/%d: %w", fd, err)
	}
	id, ok := parseFDInfoMountID(data)
	if !ok {
		return 0, fmt.Errorf("mnt_id not found in /proc/self/fdinfo/%d", fd)
	}
	return id, nil
}
