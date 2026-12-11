// Package fsjournal provides the filesystem primitives and the syscall
// interface for the file operation journal.
package fsjournal

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
)

// FS is the set of filesystem calls the journal makes. Production uses OS;
// crash tests use a faulting implementation that loses unsynced state.
type FS interface {
	Lstat(name string) (fs.FileInfo, error)
	// Open opens a regular file for reading. It does not follow a final
	// symlink, never blocks on a FIFO or device, and fails on anything that
	// is not a regular file.
	Open(name string) (File, error)
	// CreateExcl creates a new file for writing and fails if name exists.
	CreateExcl(name string, perm fs.FileMode) (File, error)
	Mkdir(name string, perm fs.FileMode) error
	// Link fails if newname exists.
	Link(oldname, newname string) error
	// RenameNoReplace fails with fs.ErrExist if newpath exists. It returns
	// errors.ErrUnsupported when the filesystem cannot rename without replacing.
	RenameNoReplace(oldpath, newpath string) error
	Remove(name string) error
	ReadDir(name string) ([]fs.DirEntry, error)
	SyncDir(name string) error
	// SysID returns a stable "device:inode" identity for info, or "" if unknown.
	SysID(info fs.FileInfo) string
}

// File is an open file handle.
type File interface {
	io.Reader
	io.Writer
	Stat() (fs.FileInfo, error)
	Sync() error
	Close() error
}

// OS is the real filesystem.
type OS struct{}

var _ FS = OS{}

func (OS) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(name) }

func (OS) Open(name string) (File, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, &fs.PathError{Op: "open", Path: name, Err: fmt.Errorf("not a regular file (mode %s)", info.Mode())}
	}
	return f, nil
}

func (OS) CreateExcl(name string, perm fs.FileMode) (File, error) {
	return os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
}

func (OS) Mkdir(name string, perm fs.FileMode) error { return os.Mkdir(name, perm) }

func (OS) Link(oldname, newname string) error { return os.Link(oldname, newname) }

func (OS) RenameNoReplace(oldpath, newpath string) error {
	err := renameNoReplace(oldpath, newpath)
	if err == nil || errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
}

func (OS) Remove(name string) error { return os.Remove(name) }

func (OS) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(name) }

func (OS) SyncDir(name string) error {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

func (OS) SysID(info fs.FileInfo) string {
	if info == nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}
