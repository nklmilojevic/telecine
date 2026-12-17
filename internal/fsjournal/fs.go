// Package fsjournal provides the filesystem primitives and the syscall
// interface for the file operation journal.
package fsjournal

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// ErrSymlinkInPath means a directory on the way to a path is a symbolic
// link. The journal never acts through one.
var ErrSymlinkInPath = errors.New("path crosses a symbolic link")

// FS is the set of filesystem calls the journal makes. Production uses OS;
// crash tests use a faulting implementation that loses unsynced state.
type FS interface {
	// OpenDir opens the directory rel below the absolute root, walking root
	// and rel one component at a time without following symbolic links. A
	// symlinked component, of root or of rel, fails with ErrSymlinkInPath.
	// rel "." opens root itself.
	OpenDir(root, rel string) (Dir, error)
	// SysID returns a stable "device:inode" identity for info, or "" if unknown.
	SysID(info fs.FileInfo) string
}

// Dir is an open directory. Every name is a single entry of it, and no call
// follows a symbolic link in that entry.
type Dir interface {
	// Name returns the path the directory was opened at.
	Name() string
	// Lstat describes the entry; "." describes the directory itself.
	Lstat(name string) (fs.FileInfo, error)
	// Open opens a regular file for reading. It does not follow a final
	// symlink, requests a nonblocking open, and fails on anything that is
	// not a regular file.
	Open(name string) (File, error)
	// CreateExcl creates a new file for writing and fails if name exists.
	CreateExcl(name string, perm fs.FileMode) (File, error)
	Mkdir(name string, perm fs.FileMode) error
	OpenDir(name string) (Dir, error)
	ReadDir() ([]fs.DirEntry, error)
	// Link fails if newName exists in newDir.
	Link(oldName string, newDir Dir, newName string) error
	// RenameNoReplace fails with fs.ErrExist if newName exists in newDir. It
	// returns errors.ErrUnsupported when the filesystem cannot rename
	// without replacing.
	RenameNoReplace(oldName string, newDir Dir, newName string) error
	// Rename replaces newName. The journal uses it only for a case-only
	// rename, where both names are the same entry.
	Rename(oldName string, newDir Dir, newName string) error
	// Remove removes a file or an empty directory.
	Remove(name string) error
	// RemoveDir removes an empty directory; it never removes anything else.
	RemoveDir(name string) error
	// ChmodDir sets the permission, setuid, setgid and sticky bits of the
	// directory entry name without opening it, so it needs no access to
	// the directory itself. A bit the kernel declines without an error is
	// left declined; a mode that grants more than requested, or lost a
	// requested sticky bit, is an error.
	ChmodDir(name string, mode fs.FileMode) error
	Sync() error
	Close() error
}

// File is an open file handle.
type File interface {
	io.Reader
	io.ReaderAt
	io.Writer
	Stat() (fs.FileInfo, error)
	Chmod(mode fs.FileMode) error
	// SetModTime sets the modification time: to the nanosecond on Linux, to
	// the microsecond on macOS.
	SetModTime(mtime time.Time) error
	Sync() error
	Close() error
}

// OS is the real filesystem.
type OS struct{}

var _ FS = OS{}

func (OS) SysID(info fs.FileInfo) string {
	if info == nil {
		return ""
	}
	switch st := info.Sys().(type) {
	case *syscall.Stat_t:
		if st != nil {
			return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
		}
	case *unix.Stat_t:
		if st != nil {
			return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
		}
	}
	return ""
}
