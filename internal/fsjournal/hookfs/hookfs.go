// Package hookfs is the real filesystem with a hook before every namespace
// change the file journal makes, for tests that fail or observe those calls.
package hookfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// Hook runs before a call. op is "link", "rename", "remove", "mkdir" or
// "create"; to is set for links and renames. An error fails the call.
type Hook func(op, from, to string) error

// New returns the real filesystem with before run ahead of each change.
func New(before Hook) fsjournal.FS { return hookFS{before: before} }

// CrossDevice fails links and renames between dir and anywhere outside it
// with EXDEV, as when dir is on another filesystem. then, if set, runs
// before every call that is not failed.
func CrossDevice(dir string, then Hook) fsjournal.FS {
	return New(func(op, from, to string) error {
		if (op == "link" || op == "rename") && Under(from, dir) != Under(to, dir) {
			return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EXDEV}
		}
		if then != nil {
			return then(op, from, to)
		}
		return nil
	})
}

// Under reports whether p is dir or below it.
func Under(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

type hookFS struct{ before Hook }

func (h hookFS) SysID(info fs.FileInfo) string { return fsjournal.OS{}.SysID(info) }

func (h hookFS) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := fsjournal.OS{}.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return hookDir{Dir: d, h: h}, nil
}

type hookDir struct {
	fsjournal.Dir
	h hookFS
}

func (d hookDir) call(op, name string, other fsjournal.Dir, otherName string) error {
	if d.h.before == nil {
		return nil
	}
	to := ""
	if other != nil {
		to = filepath.Join(other.Name(), otherName)
	}
	return d.h.before(op, filepath.Join(d.Name(), name), to)
}

func bare(dir fsjournal.Dir) fsjournal.Dir {
	if h, ok := dir.(hookDir); ok {
		return h.Dir
	}
	return dir
}

func (d hookDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return hookDir{Dir: next, h: d.h}, nil
}

func (d hookDir) CreateExcl(name string, perm fs.FileMode) (fsjournal.File, error) {
	if err := d.call("create", name, nil, ""); err != nil {
		return nil, err
	}
	return d.Dir.CreateExcl(name, perm)
}

func (d hookDir) Mkdir(name string, perm fs.FileMode) error {
	if err := d.call("mkdir", name, nil, ""); err != nil {
		return err
	}
	return d.Dir.Mkdir(name, perm)
}

func (d hookDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	if err := d.call("link", oldName, newDir, newName); err != nil {
		return err
	}
	return d.Dir.Link(oldName, bare(newDir), newName)
}

func (d hookDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	if err := d.call("rename", oldName, newDir, newName); err != nil {
		return err
	}
	return d.Dir.RenameNoReplace(oldName, bare(newDir), newName)
}

func (d hookDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	if err := d.call("rename", oldName, newDir, newName); err != nil {
		return err
	}
	return d.Dir.Rename(oldName, bare(newDir), newName)
}

func (d hookDir) Remove(name string) error {
	if err := d.call("remove", name, nil, ""); err != nil {
		return err
	}
	return d.Dir.Remove(name)
}

func (d hookDir) RemoveDir(name string) error {
	if err := d.call("remove", name, nil, ""); err != nil {
		return err
	}
	return d.Dir.RemoveDir(name)
}
