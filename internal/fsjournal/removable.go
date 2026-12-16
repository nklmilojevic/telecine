package fsjournal

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/mounts"
)

// Unremovable returns why the journal could not remove the tree at root:
// an entry on another mount than root's parent, which a removal would
// reach into, or one whose mount it cannot tell; a directory, root's parent
// included, the service cannot write and search, where it could not hold a
// file before removing it; or an entry of a sticky directory the service
// may not rename.
func Unremovable(root string, sameMountAs MountCheck) (string, error) {
	parent := filepath.Dir(root)
	// The parent may be a configured root given as a symlink; the journal
	// removes from the directory it leads to, so that is the one checked.
	// A symlink anywhere else is refused by the journal itself.
	real, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(real)
	if err != nil {
		return "", err
	}
	sameMount, err := sameMountAs(real, info)
	if err != nil {
		return fmt.Sprintf("cannot tell which mount %q is on: %v", parent, err), nil
	}
	if !writable(parent) {
		return fmt.Sprintf("cannot remove %q from %q without write access to it", root, parent), nil
	}
	dirs := map[string]fs.FileInfo{parent: info}
	caller := currentStickyCaller()
	var reason string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if same, err := sameMount(path, info); err != nil {
			reason = fmt.Sprintf("cannot tell whether %q is on the mount of %q: %v", path, parent, err)
			return filepath.SkipAll
		} else if !same {
			reason = fmt.Sprintf("%q is on another mount than %q", path, parent)
			return filepath.SkipAll
		}
		if dir := filepath.Dir(path); !caller.mayRemove(dirs[dir], info) {
			reason = fmt.Sprintf("the sticky directory %q does not let the service remove %q", dir, path)
			return filepath.SkipAll
		}
		if d.IsDir() {
			if !writable(path) {
				reason = fmt.Sprintf("cannot remove files from %q without write access to it", path)
				return filepath.SkipAll
			}
			dirs[path] = info
		}
		return nil
	})
	return reason, err
}

// MountCheck returns a check of whether an entry is on the mount of the
// directory root.
type MountCheck func(root string, info fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error)

// SameMount is the MountCheck of the running kernel.
func SameMount(root string, info fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error) {
	c, err := mounts.NewChecker(root, info)
	if err != nil {
		return nil, err
	}
	return c.SameMount, nil
}

// stickyCaller is the process asking to remove an entry of a directory
// that may be sticky: its effective user, and whether the kernel lets it
// override the sticky bit.
type stickyCaller struct {
	euid      int
	overrides bool
}

// mayRemove reports whether c may rename or remove entry from dir: always,
// unless dir is sticky, where only a process that overrides the sticky bit
// and the owners of dir and of entry may.
func (c stickyCaller) mayRemove(dir, entry fs.FileInfo) bool {
	if dir.Mode()&fs.ModeSticky == 0 || c.overrides {
		return true
	}
	owner := func(fi fs.FileInfo) int {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return int(st.Uid)
		}
		return -1
	}
	return owner(dir) == c.euid || owner(entry) == c.euid
}

// writable reports whether the service may add and remove entries in the
// directory at path.
func writable(path string) bool {
	// With the effective credentials and capabilities, as the removal
	// itself runs.
	return unix.Faccessat(unix.AT_FDCWD, path, unix.W_OK|unix.X_OK, unix.AT_EACCESS) == nil
}
