package fsjournal

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// OpenDir opens "/", then each component of root and of rel, all with
// O_NOFOLLOW: a root, or any of its ancestors, replaced by a symlink after
// it was resolved is refused too.
func (OS) OpenDir(root, rel string) (Dir, error) {
	root, rel = filepath.Clean(root), filepath.Clean(rel)
	if !filepath.IsAbs(root) {
		return nil, &fs.PathError{Op: "open", Path: root, Err: unix.EINVAL}
	}
	var parts []string
	for _, p := range []string{strings.TrimPrefix(root, "/"), rel} {
		if p == "." || p == "" {
			continue
		}
		for _, part := range strings.Split(p, "/") {
			if part == ".." || part == "" {
				return nil, &fs.PathError{Op: "open", Path: filepath.Join(root, rel), Err: unix.EINVAL}
			}
			parts = append(parts, part)
		}
	}
	// Every directory on the way is opened for search only, so an ancestor
	// the service may pass through but not list does not stop the walk; the
	// directory returned is opened for reading.
	access := func(last bool) int {
		if last {
			return unix.O_RDONLY
		}
		return searchDir
	}
	fd, err := unix.Open("/", access(len(parts) == 0)|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: "/", Err: err}
	}
	d := &osDir{f: os.NewFile(uintptr(fd), "/")}
	for i, part := range parts {
		last := i == len(parts)-1
		next, err := d.openDirAs(part, access(last))
		if last && errors.Is(err, fs.ErrPermission) {
			// A directory the service may search but not read still serves
			// every call on its entries; only listing and flushing it fail.
			if next, err = d.openDirAs(part, searchDir); err == nil {
				next.searchOnly = true
			}
		}
		_ = d.Close()
		if err != nil {
			return nil, err
		}
		d = next
	}
	return d, nil
}

type osDir struct {
	f *os.File
	// searchOnly is set on a directory opened only for search: its entries
	// can be used, but it cannot be listed or flushed.
	searchOnly bool
}

// entry checks that name is one entry of the directory, or "." for the
// directory itself, as every call on a Dir requires.
func (d *osDir) entry(op, name string) error {
	if name == "" || name == ".." || strings.Contains(name, "/") {
		return d.pathErr(op, name, unix.EINVAL)
	}
	return nil
}

func (d *osDir) fd() int { return int(d.f.Fd()) }

func (d *osDir) Name() string { return d.f.Name() }

func (d *osDir) path(name string) string { return filepath.Join(d.f.Name(), name) }

func (d *osDir) pathErr(op, name string, err error) error {
	return &fs.PathError{Op: op, Path: d.path(name), Err: err}
}

func other(dir Dir) (*osDir, error) {
	o, ok := dir.(*osDir)
	if !ok {
		return nil, fmt.Errorf("directory %q is not an OS directory", dir.Name())
	}
	return o, nil
}

func (d *osDir) Lstat(name string) (fs.FileInfo, error) {
	if err := d.entry("lstat", name); err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(d.fd(), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, d.pathErr("lstat", name, err)
	}
	if name == "." {
		name = filepath.Base(d.f.Name())
	}
	return &statInfo{name: name, st: st}, nil
}

func (d *osDir) openat(op, name string, flags int, perm fs.FileMode) (*os.File, error) {
	if err := d.entry(op, name); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(d.fd(), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(perm.Perm()))
	if err != nil {
		return nil, d.pathErr(op, name, err)
	}
	return os.NewFile(uintptr(fd), d.path(name)), nil
}

func (d *osDir) openFile(op, name string, flags int, perm fs.FileMode) (File, error) {
	f, err := d.openat(op, name, flags, perm)
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

// Open opens a regular file without following a final symlink, never
// blocking on a FIFO or device.
func (d *osDir) Open(name string) (File, error) {
	f, err := d.openat("open", name, unix.O_RDONLY|unix.O_NONBLOCK, 0)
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
		return nil, d.pathErr("open", name, fmt.Errorf("not a regular file (mode %s)", info.Mode()))
	}
	return osFile{f}, nil
}

func (d *osDir) CreateExcl(name string, perm fs.FileMode) (File, error) {
	// Readable too, so the creator can verify what it wrote through the
	// same descriptor, whatever mode the file is given later.
	return d.openFile("open", name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, perm)
}

type osFile struct{ *os.File }

func (f osFile) SetModTime(mtime time.Time) error {
	if err := setModTime(int(f.Fd()), mtime); err != nil {
		return &fs.PathError{Op: "futimes", Path: f.Name(), Err: err}
	}
	return nil
}

func (d *osDir) Mkdir(name string, perm fs.FileMode) error {
	if err := d.entry("mkdir", name); err != nil {
		return err
	}
	if err := unix.Mkdirat(d.fd(), name, uint32(perm.Perm())); err != nil {
		return d.pathErr("mkdir", name, err)
	}
	return nil
}

func (d *osDir) ChmodDir(name string, mode fs.FileMode) error {
	if err := d.entry("chmod", name); err != nil {
		return err
	}
	m := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		m |= unix.S_ISUID
	}
	if mode&fs.ModeSetgid != 0 {
		m |= unix.S_ISGID
	}
	if mode&fs.ModeSticky != 0 {
		m |= unix.S_ISVTX
	}
	const bits = 0o7777
	// The directory is pinned in a descriptor, so the type check and the
	// chmod are of one inode, whatever replaces the entry meanwhile.
	fd, err := unix.Openat(d.fd(), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Fchmod(fd, m); err != nil {
			return d.pathErr("chmod", name, err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return d.pathErr("chmod", name, err)
		}
		if err := keptMode(modeBits(&st)&bits, m); err != nil {
			return d.pathErr("chmod", name, err)
		}
		return nil
	}
	var st unix.Stat_t
	if serr := unix.Fstatat(d.fd(), name, &st, unix.AT_SYMLINK_NOFOLLOW); serr != nil {
		return d.pathErr("chmod", name, serr)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
	case unix.S_IFLNK:
		return d.pathErr("chmod", name, ErrSymlinkInPath)
	default:
		return d.pathErr("chmod", name, syscall.ENOTDIR)
	}
	if !errors.Is(err, unix.EACCES) {
		return d.pathErr("chmod", name, err)
	}
	// A directory the service cannot read is changed by name, as it was
	// checked just now.
	if err := chmodAt(d.fd(), name, m); err != nil {
		return d.pathErr("chmod", name, err)
	}
	if err := unix.Fstatat(d.fd(), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return d.pathErr("chmod", name, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return d.pathErr("chmod", name, syscall.ENOTDIR)
	}
	if err := keptMode(modeBits(&st)&bits, m); err != nil {
		return d.pathErr("chmod", name, err)
	}
	return nil
}

// keptMode refuses a directory whose mode after a successful chmod grants
// a permission the request did not, or lost a requested sticky bit, which
// lets anyone who may write the directory remove others' entries. The
// kernel may decline a bit without an error, as it does a setgid bit for
// a caller outside the directory's group, and a filesystem may ignore
// chmod altogether; a mode narrower than the one requested gives no one
// access the source did not have.
func keptMode(got, want uint32) error {
	if extra := got & 0o777 &^ want; extra != 0 {
		return fmt.Errorf("mode is %o, which grants %o beyond the %o requested", got, extra, want)
	}
	if want&unix.S_ISVTX != 0 && got&unix.S_ISVTX == 0 {
		return fmt.Errorf("mode is %o, which lost the sticky bit of the %o requested", got, want)
	}
	return nil
}

func (d *osDir) OpenDir(name string) (Dir, error) {
	next, err := d.openDir(name)
	if err != nil {
		return nil, err
	}
	return next, nil
}

func (d *osDir) openDir(name string) (*osDir, error) {
	return d.openDirAs(name, unix.O_RDONLY)
}

// openDirAs opens the directory name with the access mode given, never
// through a symlink.
func (d *osDir) openDirAs(name string, access int) (*osDir, error) {
	f, err := d.openat("open", name, access|unix.O_DIRECTORY, 0)
	if err == nil {
		return &osDir{f: f}, nil
	}
	var st unix.Stat_t
	if serr := unix.Fstatat(d.fd(), name, &st, unix.AT_SYMLINK_NOFOLLOW); serr == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return nil, d.pathErr("open", name, ErrSymlinkInPath)
	}
	return nil, err
}

func (d *osDir) ReadDir() ([]fs.DirEntry, error) {
	if d.searchOnly {
		return nil, d.pathErr("readdir", ".", unix.EACCES)
	}
	if _, err := d.f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return d.f.ReadDir(-1)
}

func (d *osDir) Link(oldName string, newDir Dir, newName string) error {
	nd, err := other(newDir)
	if err != nil {
		return err
	}
	if err := errors.Join(d.entry("link", oldName), nd.entry("link", newName)); err != nil {
		return err
	}
	if err := unix.Linkat(d.fd(), oldName, nd.fd(), newName, 0); err != nil {
		return &os.LinkError{Op: "link", Old: d.path(oldName), New: nd.path(newName), Err: err}
	}
	return nil
}

func (d *osDir) RenameNoReplace(oldName string, newDir Dir, newName string) error {
	nd, err := other(newDir)
	if err != nil {
		return err
	}
	if err := errors.Join(d.entry("rename", oldName), nd.entry("rename", newName)); err != nil {
		return err
	}
	err = renameatNoReplace(d.fd(), oldName, nd.fd(), newName)
	if err == nil || errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return &os.LinkError{Op: "rename", Old: d.path(oldName), New: nd.path(newName), Err: err}
}

func (d *osDir) Rename(oldName string, newDir Dir, newName string) error {
	nd, err := other(newDir)
	if err != nil {
		return err
	}
	if err := errors.Join(d.entry("rename", oldName), nd.entry("rename", newName)); err != nil {
		return err
	}
	if err := unix.Renameat(d.fd(), oldName, nd.fd(), newName); err != nil {
		return &os.LinkError{Op: "rename", Old: d.path(oldName), New: nd.path(newName), Err: err}
	}
	return nil
}

// Remove unlinks a file or removes an empty directory, as os.Remove does.
func (d *osDir) Remove(name string) error {
	if err := d.entry("remove", name); err != nil {
		return err
	}
	err := unix.Unlinkat(d.fd(), name, 0)
	if err == nil {
		return nil
	}
	rerr := unix.Unlinkat(d.fd(), name, unix.AT_REMOVEDIR)
	if rerr == nil {
		return nil
	}
	if rerr != unix.ENOTDIR {
		err = rerr
	}
	return d.pathErr("remove", name, err)
}

func (d *osDir) RemoveDir(name string) error {
	if err := d.entry("rmdir", name); err != nil {
		return err
	}
	if err := unix.Unlinkat(d.fd(), name, unix.AT_REMOVEDIR); err != nil {
		return d.pathErr("rmdir", name, err)
	}
	return nil
}

func (d *osDir) Sync() error {
	if d.searchOnly {
		return d.pathErr("fsync", ".", unix.EACCES)
	}
	return d.f.Sync()
}

func (d *osDir) Close() error { return d.f.Close() }

// statInfo is the fs.FileInfo of an fstatat result.
type statInfo struct {
	name string
	st   unix.Stat_t
}

func (i *statInfo) Name() string       { return i.name }
func (i *statInfo) Size() int64        { return i.st.Size }
func (i *statInfo) IsDir() bool        { return i.Mode().IsDir() }
func (i *statInfo) Sys() any           { return &i.st }
func (i *statInfo) ModTime() time.Time { return time.Unix(i.st.Mtim.Unix()) }

func (i *statInfo) Mode() fs.FileMode {
	raw := modeBits(&i.st)
	mode := fs.FileMode(raw & 0o777)
	switch raw & unix.S_IFMT {
	case unix.S_IFBLK:
		mode |= fs.ModeDevice
	case unix.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFSOCK:
		mode |= fs.ModeSocket
	}
	if raw&unix.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if raw&unix.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if raw&unix.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}
