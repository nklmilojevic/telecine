//go:build linux

package v3

import (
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

var linuxLiveMountIDFn = linuxLiveMountID

type mountBoundaryChecker struct {
	rootDev        uint64
	rootMountID    uint64
	idSpace        linuxMountIDSpace
	requireLive    bool
	mountInfoRead  bool
	mountInfoTable *mountInfoTable
	mountInfoError error
}

func newMountBoundaryChecker(rootPath string, rootInfo fs.FileInfo, requireLive bool) (*mountBoundaryChecker, error) {
	if rootInfo == nil {
		return nil, fmt.Errorf("cannot verify mount boundary for root %q: missing file info", rootPath)
	}
	sa, okA := rootInfo.Sys().(*syscall.Stat_t)
	if !okA || sa == nil {
		return nil, fmt.Errorf("cannot verify mount boundary for root %q: missing stat_t", rootPath)
	}
	c := &mountBoundaryChecker{rootDev: sa.Dev, requireLive: requireLive}
	id, space, err := c.detectMountID(rootPath, 0)
	if err != nil {
		return nil, fmt.Errorf("determine mount identity for root %q: %w", rootPath, err)
	}
	c.rootMountID = id
	c.idSpace = space
	return c, nil
}

func (c *mountBoundaryChecker) sameMount(entryPath string, entryInfo fs.FileInfo) (bool, error) {
	if entryInfo == nil {
		return false, fmt.Errorf("cannot verify mount boundary for %q: missing file info", entryPath)
	}
	sb, okB := entryInfo.Sys().(*syscall.Stat_t)
	if !okB || sb == nil {
		return false, fmt.Errorf("cannot verify mount boundary for %q: missing stat_t", entryPath)
	}
	if c.rootDev != sb.Dev {
		return false, nil
	}
	entryMntID, _, err := c.detectMountID(entryPath, c.idSpace)
	if err != nil {
		return false, fmt.Errorf("determine mount identity for %q: %w", entryPath, err)
	}
	return c.rootMountID == entryMntID, nil
}

func sameMountBoundary(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
	c, err := newMountBoundaryChecker(rootPath, rootInfo, false)
	if err != nil {
		return false, err
	}
	return c.sameMount(entryPath, entryInfo)
}

func (c *mountBoundaryChecker) detectMountID(path string, requiredSpace linuxMountIDSpace) (uint64, linuxMountIDSpace, error) {
	id, space, err := linuxLiveMountIDFn(path, requiredSpace)
	if err == nil || c.requireLive || requiredSpace == linuxMountIDUnique {
		return id, space, err
	}

	resolved, err := resolvePathWithoutFinalSymlink(path)
	if err != nil {
		return 0, 0, fmt.Errorf("resolve path for mountinfo fallback: %w", err)
	}
	table, err := c.cachedMountInfoTable()
	if err != nil {
		return 0, 0, err
	}
	id, err = table.lookup(resolved)
	if err != nil {
		return 0, 0, err
	}
	return id, linuxMountIDLegacy, nil
}

func linuxLiveMountID(path string, requiredSpace linuxMountIDSpace) (uint64, linuxMountIDSpace, error) {
	if requiredSpace == 0 || requiredSpace == linuxMountIDUnique {
		var stx unix.Statx_t
		if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID_UNIQUE, &stx); err == nil && stx.Mask&unix.STATX_MNT_ID_UNIQUE != 0 {
			return stx.Mnt_id, linuxMountIDUnique, nil
		}
		if requiredSpace == linuxMountIDUnique {
			return 0, 0, fmt.Errorf("statx STATX_MNT_ID_UNIQUE unavailable for %q", path)
		}
	}

	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &stx); err == nil && stx.Mask&unix.STATX_MNT_ID != 0 {
		return stx.Mnt_id, linuxMountIDLegacy, nil
	}

	id, err := linuxFDInfoMountID(path)
	if err != nil {
		return 0, 0, fmt.Errorf("live mount identity unavailable for %q (requires statx mount IDs or /proc/self/fdinfo): %w", path, err)
	}
	return id, linuxMountIDLegacy, nil
}

func (c *mountBoundaryChecker) cachedMountInfoTable() (*mountInfoTable, error) {
	if !c.mountInfoRead {
		c.mountInfoRead = true
		data, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			c.mountInfoError = fmt.Errorf("read /proc/self/mountinfo: %w", err)
		} else {
			table, perr := parseMountInfoTable(data)
			if perr != nil {
				c.mountInfoError = perr
			} else {
				c.mountInfoTable = table
			}
		}
	}
	if c.mountInfoError != nil {
		return nil, c.mountInfoError
	}
	return c.mountInfoTable, nil
}

func linuxFDInfoMountID(path string) (uint64, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("open O_PATH %q: %w", path, err)
	}
	defer func() { _ = unix.Close(fd) }()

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
