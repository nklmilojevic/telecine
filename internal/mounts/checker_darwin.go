package mounts

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Checker tells whether paths below a root are on the root's own mount.
type Checker struct {
	rootDev uint64
	root    volume
}

// volume is the mount an entry is on: its filesystem ID and mount point.
type volume struct {
	fsid       [2]int32
	mountPoint string
}

// volumeOf looks up the mount of the entry at path without following a
// final symlink. It asks getattrlist for metadata only: statfs would also
// refresh the volume's capacity, which on a network volume can mean a
// round trip to the server for every entry.
func volumeOf(path string) (volume, error) {
	attrs := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_FSID,
		Volattr:     unix.ATTR_VOL_INFO | unix.ATTR_VOL_MOUNTPOINT,
	}
	p, err := syscall.BytePtrFromString(path)
	if err != nil {
		return volume{}, err
	}
	var buf [4 + 8 + 8 + unix.PathMax]byte // length, fsid_t, attrreference_t, mount point
	//nolint:staticcheck // x/sys/unix has no getattrlist wrapper.
	_, _, errno := syscall.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), unix.FSOPT_NOFOLLOW, 0)
	if errno != 0 {
		return volume{}, &fs.PathError{Op: "getattrlist", Path: path, Err: errno}
	}
	n := binary.NativeEndian.Uint32(buf[:4])
	if n < 20 || int(n) > len(buf) {
		return volume{}, fmt.Errorf("getattrlist %q: unexpected attribute length %d", path, n)
	}
	var v volume
	v.fsid[0] = int32(binary.NativeEndian.Uint32(buf[4:8]))
	v.fsid[1] = int32(binary.NativeEndian.Uint32(buf[8:12]))
	off := int(int32(binary.NativeEndian.Uint32(buf[12:16])))
	length := int(binary.NativeEndian.Uint32(buf[16:20]))
	start := 12 + off
	if off <= 0 || length < 1 || start+length > int(n) {
		return volume{}, errors.New("getattrlist " + path + ": mount point outside the returned attributes")
	}
	v.mountPoint = string(buf[start : start+length-1])
	return v, nil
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
	v, err := volumeOf(rootPath)
	if err != nil {
		return nil, fmt.Errorf("look up the mount of root %q: %w", rootPath, err)
	}
	return &Checker{rootDev: uint64(sa.Dev), root: v}, nil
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
	// A symlink cannot itself be a mount point on Darwin.
	if entryInfo.Mode()&fs.ModeSymlink != 0 {
		return true, nil
	}
	v, err := volumeOf(entryPath)
	if err != nil {
		return false, fmt.Errorf("look up the mount of %q: %w", entryPath, err)
	}
	return v == c.root, nil
}
