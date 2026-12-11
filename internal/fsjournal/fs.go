// Package fsjournal is the only place that creates, renames, links, copies or
// removes files under a library root, a download root or the recycle bin.
// Every change runs as a journaled group recorded in the file_ops table, so a
// crash at any point is either rolled back or rolled forward by Recover.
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

func (OS) Open(name string) (File, error) { return os.Open(name) }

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
	f, err := os.Open(name)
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
