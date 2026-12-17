package fsjournal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ErrOutsideRoots means a path is not under any root the journal was
// configured with. The journal never acts on such a path.
var ErrOutsideRoots = errors.New("path is outside the configured roots")

// pathFS is the path-based view of the filesystem the journal's steps use.
// Every call resolves its path afresh.
type pathFS interface {
	Lstat(name string) (fs.FileInfo, error)
	Open(name string) (File, error)
	CreateExcl(name string, perm fs.FileMode) (File, error)
	Mkdir(name string, perm fs.FileMode) error
	ChmodDir(name string, mode fs.FileMode) error
	Link(oldname, newname string) error
	RenameNoReplace(oldpath, newpath string) error
	Rename(oldpath, newpath string) error
	Remove(name string) error
	RemoveDir(name string) error
	ReadDir(name string) ([]fs.DirEntry, error)
	SyncDir(name string) error
	SysID(info fs.FileInfo) string
}

// root is a configured root as given and as its symlinks resolved when the
// journal was created.
type root struct {
	path string
	real string
}

// resolveRoots resolves the usable roots among paths. A relative root is
// resolved from the working directory, as the kernel would. A root whose
// ".." cannot be resolved is never used, and is returned in the error so the
// user is told.
func resolveRoots(paths []string) ([]root, error) {
	return resolveRootsWith(paths, resolveHostRoot)
}

// resolveHostRoot resolves a root of the host's filesystem: abs with its
// ".." steps taken as the kernel takes them, and where that leads.
func resolveHostRoot(abs string) (clean, real string, err error) {
	clean, ok := resolveParentSteps(abs)
	if !ok {
		// Cleaning would resolve ".." lexically, not through symlinks,
		// and name a directory that was not configured.
		return "", "", errors.New(`contains ".."`)
	}
	return clean, resolveNearest(clean), nil
}

// resolveRootsWith is resolveRoots with resolve taking each absolute root
// path, ".." steps included, in the namespace of the filesystem that
// serves it, to the path it names and the directory that leads to.
func resolveRootsWith(paths []string, resolve func(abs string) (clean, real string, err error)) ([]root, error) {
	var roots []root
	var errs []error
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		abs := p
		if !filepath.IsAbs(p) {
			wd, err := os.Getwd()
			if err != nil {
				errs = append(errs, fmt.Errorf("root %q: %w; not used", p, err))
				continue
			}
			abs = wd + string(filepath.Separator) + p
		}
		clean, real, err := resolve(abs)
		if err != nil {
			errs = append(errs, fmt.Errorf("root %q %w; not used", p, err))
			continue
		}
		r := root{path: clean, real: real}
		roots = append(roots, r)
	}
	sortRoots(roots)
	return roots, errors.Join(errs...)
}

// resolveParentSteps cleans path, resolving each ".." the way the kernel
// would: the parent of a real directory is its lexical parent, but a ".."
// after a symlink, after something missing, or out of a directory the
// service cannot search, cannot be resolved.
func resolveParentSteps(path string) (string, bool) {
	if !slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		return filepath.Clean(path), true
	}
	cur := string(filepath.Separator)
	for _, c := range strings.Split(filepath.ToSlash(path), "/") {
		switch c {
		case "", ".":
		case "..":
			info, err := os.Lstat(cur)
			if err != nil || !info.IsDir() {
				return path, false
			}
			// The kernel must be able to search cur to step out of it.
			if _, err := os.Stat(cur + string(filepath.Separator) + ".."); err != nil {
				return path, false
			}
			cur = filepath.Dir(cur)
		default:
			cur = filepath.Join(cur, c)
		}
	}
	return cur, true
}

// resolveNearest resolves the symlinks of path, or of its nearest existing
// ancestor when path does not exist yet, so a root created later is still
// reached without following a symlink.
func resolveNearest(path string) string {
	rest := ""
	for p := path; ; p = filepath.Dir(p) {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		if filepath.Dir(p) == p {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// sortRoots puts the most specific root first, so its own symlinks are the
// resolved ones.
func sortRoots(roots []root) {
	slices.SortStableFunc(roots, func(a, b root) int { return len(b.path) - len(a.path) })
}

func under(path, dir string) (string, bool) {
	if path == dir {
		return ".", true
	}
	if dir == "/" {
		return strings.TrimPrefix(path, "/"), true
	}
	rest, ok := strings.CutPrefix(path, dir+"/")
	return rest, ok
}

// locate finds the root that contains path: the one whose configured or
// resolved spelling is the longest prefix of path, the first such root on
// a tie. It returns the root's resolved path, the prefix of path that
// names the root, and path relative to it.
func locate(roots []root, path string) (real, base, rel string, err error) {
	path = filepath.Clean(path)
	found := false
	if filepath.IsAbs(path) {
		for _, r := range roots {
			for _, b := range []string{r.path, r.real} {
				if rest, ok := under(path, b); ok && (!found || len(b) > len(base)) {
					real, base, rel, found = r.real, b, rest, true
				}
			}
		}
	}
	if !found {
		return "", "", "", refuse("%q: %w", path, ErrOutsideRoots)
	}
	return real, base, rel, nil
}

// rootedFS confines every call to the configured roots: each path is opened
// from its root one component at a time, without following symbolic links,
// and acted on with the *at call of its parent directory.
type rootedFS struct {
	fs    FS
	roots []root
}

func (r *rootedFS) openDir(path string) (Dir, error) {
	base, _, rel, err := locate(r.roots, path)
	if err != nil {
		return nil, err
	}
	d, err := r.fs.OpenDir(base, rel)
	if errors.Is(err, ErrSymlinkInPath) {
		return nil, &refusal{err: err}
	}
	return d, err
}

// parent opens the directory holding path and returns the entry's name in it.
func (r *rootedFS) parent(path string) (Dir, string, error) {
	base, _, rel, err := locate(r.roots, path)
	if err != nil {
		return nil, "", err
	}
	if rel == "." {
		d, err := r.fs.OpenDir(base, ".")
		if errors.Is(err, ErrSymlinkInPath) {
			return nil, "", &refusal{err: err}
		}
		return d, ".", err
	}
	d, err := r.fs.OpenDir(base, filepath.Dir(rel))
	if errors.Is(err, ErrSymlinkInPath) {
		return nil, "", &refusal{err: err}
	}
	return d, filepath.Base(rel), err
}

func (r *rootedFS) at(path string, fn func(d Dir, name string) error) error {
	d, name, err := r.parent(path)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return fn(d, name)
}

func (r *rootedFS) between(from, to string, fn func(fd Dir, fname string, td Dir, tname string) error) error {
	return r.at(from, func(fd Dir, fname string) error {
		return r.at(to, func(td Dir, tname string) error { return fn(fd, fname, td, tname) })
	})
}

func (r *rootedFS) Lstat(name string) (info fs.FileInfo, err error) {
	err = r.at(name, func(d Dir, n string) error {
		info, err = d.Lstat(n)
		return err
	})
	return info, err
}

func (r *rootedFS) Open(name string) (f File, err error) {
	err = r.at(name, func(d Dir, n string) error {
		f, err = d.Open(n)
		return err
	})
	return f, err
}

func (r *rootedFS) CreateExcl(name string, perm fs.FileMode) (f File, err error) {
	err = r.at(name, func(d Dir, n string) error {
		f, err = d.CreateExcl(n, perm)
		return err
	})
	return f, err
}

func (r *rootedFS) Mkdir(name string, perm fs.FileMode) error {
	return r.at(name, func(d Dir, n string) error { return d.Mkdir(n, perm) })
}

// ChmodDir sets the mode of the directory at name and syncs it, so the mode
// is durable with the group's later syncs.
func (r *rootedFS) ChmodDir(name string, mode fs.FileMode) error {
	return r.at(name, func(d Dir, n string) error {
		if err := d.ChmodDir(n, mode); err != nil {
			return err
		}
		sub, err := d.OpenDir(n)
		if err != nil {
			return err
		}
		defer func() { _ = sub.Close() }()
		return sub.Sync()
	})
}

func (r *rootedFS) Link(oldname, newname string) error {
	return r.between(oldname, newname, func(fd Dir, fname string, td Dir, tname string) error {
		return fd.Link(fname, td, tname)
	})
}

func (r *rootedFS) RenameNoReplace(oldpath, newpath string) error {
	return r.between(oldpath, newpath, func(fd Dir, fname string, td Dir, tname string) error {
		return fd.RenameNoReplace(fname, td, tname)
	})
}

func (r *rootedFS) Rename(oldpath, newpath string) error {
	return r.between(oldpath, newpath, func(fd Dir, fname string, td Dir, tname string) error {
		return fd.Rename(fname, td, tname)
	})
}

// renameCase renames an entry to another spelling of its name through
// one handle of their shared directory, which also checks that both
// spellings still name one entry before any replacing rename.
func (r *rootedFS) renameCase(from, to string) error {
	if filepath.Dir(from) != filepath.Dir(to) {
		return fmt.Errorf("%q and %q are not in one directory", from, to)
	}
	return r.at(from, func(d Dir, fname string) error {
		tname := filepath.Base(to)
		err := d.RenameNoReplace(fname, d, tname)
		if !errors.Is(err, fs.ErrExist) && !errors.Is(err, errors.ErrUnsupported) {
			return err
		}
		a, aerr := d.Lstat(fname)
		b, berr := d.Lstat(tname)
		if aerr != nil || berr != nil || r.SysID(a) == "" || r.SysID(a) != r.SysID(b) {
			return err
		}
		return d.Rename(fname, d, tname)
	})
}

func (r *rootedFS) Remove(name string) error {
	return r.at(name, func(d Dir, n string) error { return d.Remove(n) })
}

func (r *rootedFS) RemoveDir(name string) error {
	return r.at(name, func(d Dir, n string) error { return d.RemoveDir(n) })
}

func (r *rootedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	d, err := r.openDir(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	return d.ReadDir()
}

func (r *rootedFS) SyncDir(name string) error {
	d, err := r.openDir(name)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

func (r *rootedFS) SysID(info fs.FileInfo) string { return r.fs.SysID(info) }
