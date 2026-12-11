// Package faultfs is an in-memory fsjournal.FS for crash tests. It counts
// every mutating call as a step, can crash at any step, and on Crash drops
// what a real crash may lose: directory entries changed since the directory
// was last synced, and file data written since the file was last synced.
package faultfs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// ErrCrashed is returned by every call at and after the crash step.
var ErrCrashed = errors.New("faultfs: crashed")

type node struct {
	ino     uint64
	dev     int
	dir     bool
	perm    fs.FileMode
	entries map[string]*node

	data         []byte
	mtime        time.Time
	durableData  []byte
	durableMtime time.Time
}

// change records the previous target of one directory entry.
type change struct {
	dir  *node
	name string
	prev *node
}

// record is one namespace call. A rename touches two directories; syncing
// either makes the whole rename durable, as a journaling filesystem does.
type record struct {
	changes []change
}

// changed lists the directories whose entries a record changed; only a sync
// of one of them can make the record durable.
func (r *record) changed() []*node {
	out := make([]*node, 0, len(r.changes))
	for _, c := range r.changes {
		out = append(out, c.dir)
	}
	return out
}

// unlinkedDirs lists directories a record unlinked. Once such a record is
// durable, so must be whatever emptied those directories.
func (r *record) unlinkedDirs() []*node {
	var out []*node
	for _, c := range r.changes {
		if c.prev != nil && c.prev.dir {
			out = append(out, c.prev)
		}
	}
	return out
}

// FS is the faulting in-memory filesystem. The zero value is not usable;
// call New.
type FS struct {
	mu      sync.Mutex
	root    *node
	files   []*node
	nextIno uint64
	ticks   int64
	pending []*record
	mounts  []string

	steps   int
	failAt  int
	crashed bool
	// gen counts restarts; handles from an earlier generation are dead.
	gen int

	// NoRenameNoReplace makes RenameNoReplace report errors.ErrUnsupported.
	NoRenameNoReplace bool
}

var _ fsjournal.FS = (*FS)(nil)

// New returns an empty filesystem whose root is durable. Each mount path is
// a separate device: links and renames across mounts fail with EXDEV.
func New(mounts ...string) *FS {
	f := &FS{nextIno: 1}
	for _, m := range mounts {
		f.mounts = append(f.mounts, filepath.Clean(m))
	}
	f.root = f.newNode(true, 0o755, "/", nil)
	return f
}

// newNode creates a node at path under parent. It is on its parent's device
// unless path is a configured mount, so a mount keeps its device wherever
// its ancestors move.
func (f *FS) newNode(dir bool, perm fs.FileMode, path string, parent *node) *node {
	f.nextIno++
	dev := f.mountAt(path)
	if dev < 0 {
		dev = 0
		if parent != nil {
			dev = parent.dev
		}
	}
	n := &node{ino: f.nextIno, dev: dev, dir: dir, perm: perm, mtime: f.tick()}
	n.durableMtime = n.mtime
	if dir {
		n.entries = make(map[string]*node)
	} else {
		f.files = append(f.files, n)
	}
	return n
}

func (f *FS) tick() time.Time {
	f.ticks++
	return time.Unix(1_700_000_000, f.ticks)
}

// mountAt returns the device of the mount configured exactly at path, or -1.
// A mount at / makes the root its own device.
func (f *FS) mountAt(path string) int {
	for i, m := range f.mounts {
		if m == path {
			return i + 1
		}
	}
	return -1
}

// FailAt makes the n-th step from now crash; 0 disables. A crashed FS fails
// every call until Crash.
func (f *FS) FailAt(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps, f.failAt = 0, n
}

// Steps returns how many steps ran since the last FailAt or Crash.
func (f *FS) Steps() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.steps
}

// Crashed reports whether the crash step was reached.
func (f *FS) Crashed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.crashed
}

// Step counts an external abort point, such as a database transaction.
func (f *FS) Step() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.step()
}

func (f *FS) step() error {
	if f.crashed {
		return ErrCrashed
	}
	f.steps++
	if f.failAt > 0 && f.steps >= f.failAt {
		f.crashed = true
		return ErrCrashed
	}
	return nil
}

func (f *FS) alive() error {
	if f.crashed {
		return ErrCrashed
	}
	return nil
}

// Crash simulates power loss and restart: unsynced directory entries and
// unsynced file data are lost, and the FS works again.
func (f *FS) Crash() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.pending) - 1; i >= 0; i-- {
		changes := f.pending[i].changes
		for k := len(changes) - 1; k >= 0; k-- {
			c := changes[k]
			if c.prev == nil {
				delete(c.dir.entries, c.name)
			} else {
				c.dir.entries[c.name] = c.prev
			}
		}
	}
	f.pending = nil
	for _, n := range f.files {
		n.data = slices.Clone(n.durableData)
		n.mtime = n.durableMtime
	}
	f.crashed, f.failAt, f.steps = false, 0, 0
	f.gen++
	f.checkDirsLinkedOnce()
}

func (f *FS) checkDirsLinkedOnce() {
	seen := make(map[*node]bool)
	var walk func(n *node)
	walk = func(n *node) {
		for _, c := range n.entries {
			if !c.dir {
				continue
			}
			if seen[c] {
				panic("faultfs: crash model left a directory linked twice")
			}
			seen[c] = true
			walk(c)
		}
	}
	walk(f.root)
}

func (f *FS) commit(changes ...change) {
	f.pending = append(f.pending, &record{changes: changes})
}

func pathErr(op, path string, err error) error {
	return &fs.PathError{Op: op, Path: path, Err: err}
}

func split(path string) []string {
	path = filepath.Clean(path)
	if path == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(path, "/"), "/")
}

// lookup resolves path to its parent directory, final name and node (nil
// when absent).
func (f *FS) lookup(op, path string) (*node, string, *node, error) {
	if !filepath.IsAbs(path) {
		return nil, "", nil, pathErr(op, path, syscall.EINVAL)
	}
	parts := split(path)
	if len(parts) == 0 {
		return nil, "", f.root, nil
	}
	dir := f.root
	for _, p := range parts[:len(parts)-1] {
		next, ok := dir.entries[p]
		if !ok {
			return nil, "", nil, pathErr(op, path, syscall.ENOENT)
		}
		if !next.dir {
			return nil, "", nil, pathErr(op, path, syscall.ENOTDIR)
		}
		dir = next
	}
	name := parts[len(parts)-1]
	return dir, name, dir.entries[name], nil
}

func (f *FS) existing(op, path string) (*node, string, *node, error) {
	parent, name, n, err := f.lookup(op, path)
	if err == nil && n == nil {
		err = pathErr(op, path, syscall.ENOENT)
	}
	return parent, name, n, err
}

func (f *FS) Lstat(name string) (fs.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.alive(); err != nil {
		return nil, err
	}
	_, _, n, err := f.existing("lstat", name)
	if err != nil {
		return nil, err
	}
	return n.info(filepath.Base(name)), nil
}

func (f *FS) Open(name string) (fsjournal.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.alive(); err != nil {
		return nil, err
	}
	_, _, n, err := f.existing("open", name)
	if err != nil {
		return nil, err
	}
	if n.dir {
		return nil, pathErr("open", name, syscall.EISDIR)
	}
	return &file{fs: f, n: n, gen: f.gen, name: filepath.Base(name), read: true}, nil
}

func (f *FS) CreateExcl(name string, perm fs.FileMode) (fsjournal.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return nil, err
	}
	parent, base, n, err := f.lookup("open", name)
	if err != nil {
		return nil, err
	}
	if n != nil {
		return nil, pathErr("open", name, syscall.EEXIST)
	}
	n = f.newNode(false, perm, filepath.Clean(name), parent)
	n.durableMtime = time.Time{}
	parent.entries[base] = n
	f.commit(change{dir: parent, name: base})
	return &file{fs: f, n: n, gen: f.gen, name: base, write: true}, nil
}

func (f *FS) Mkdir(name string, perm fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	parent, base, n, err := f.lookup("mkdir", name)
	if err != nil {
		return err
	}
	if n != nil {
		return pathErr("mkdir", name, syscall.EEXIST)
	}
	parent.entries[base] = f.newNode(true, perm, filepath.Clean(name), parent)
	f.commit(change{dir: parent, name: base})
	return nil
}

func (f *FS) Link(oldname, newname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	_, _, n, err := f.existing("link", oldname)
	if err != nil {
		return err
	}
	if n.dir {
		return pathErr("link", oldname, syscall.EPERM)
	}
	parent, base, cur, err := f.lookup("link", newname)
	if err != nil {
		return err
	}
	if cur != nil {
		return pathErr("link", newname, syscall.EEXIST)
	}
	if n.dev != parent.dev {
		return pathErr("link", newname, syscall.EXDEV)
	}
	parent.entries[base] = n
	f.commit(change{dir: parent, name: base})
	return nil
}

func (f *FS) RenameNoReplace(oldpath, newpath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	if f.NoRenameNoReplace {
		return errors.ErrUnsupported
	}
	oldParent, oldBase, n, err := f.existing("rename", oldpath)
	if err != nil {
		return err
	}
	if oldParent == nil {
		return pathErr("rename", oldpath, syscall.EBUSY)
	}
	if n.dir && strings.HasPrefix(filepath.Clean(newpath), filepath.Clean(oldpath)+"/") {
		return pathErr("rename", newpath, syscall.EINVAL)
	}
	newParent, newBase, cur, err := f.lookup("rename", newpath)
	if err != nil {
		return err
	}
	if cur != nil {
		return pathErr("rename", newpath, syscall.EEXIST)
	}
	if n.dev != newParent.dev {
		return pathErr("rename", newpath, syscall.EXDEV)
	}
	delete(oldParent.entries, oldBase)
	newParent.entries[newBase] = n
	f.commit(change{dir: oldParent, name: oldBase, prev: n}, change{dir: newParent, name: newBase})
	return nil
}

func (f *FS) Remove(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	parent, base, n, err := f.existing("remove", name)
	if err != nil {
		return err
	}
	if parent == nil {
		return pathErr("remove", name, syscall.EBUSY)
	}
	if n.dir && len(n.entries) > 0 {
		return pathErr("remove", name, syscall.ENOTEMPTY)
	}
	delete(parent.entries, base)
	f.commit(change{dir: parent, name: base, prev: n})
	return nil
}

func (f *FS) ReadDir(name string) ([]fs.DirEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.alive(); err != nil {
		return nil, err
	}
	_, _, n, err := f.existing("readdir", name)
	if err != nil {
		return nil, err
	}
	if !n.dir {
		return nil, pathErr("readdir", name, syscall.ENOTDIR)
	}
	out := make([]fs.DirEntry, 0, len(n.entries))
	for _, entry := range slices.Sorted(maps.Keys(n.entries)) {
		out = append(out, fs.FileInfoToDirEntry(n.entries[entry].info(entry)))
	}
	return out, nil
}

func (f *FS) SyncDir(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	_, _, n, err := f.existing("fsync", name)
	if err != nil {
		return err
	}
	if !n.dir {
		return pathErr("fsync", name, syscall.ENOTDIR)
	}
	// A durable record makes every earlier record durable that touched a
	// directory it touches, as a journaling filesystem commits in order.
	dirs := map[*node]bool{n: true}
	durable := make(map[*record]bool)
	for i := len(f.pending) - 1; i >= 0; i-- {
		r := f.pending[i]
		for _, d := range r.changed() {
			if dirs[d] {
				durable[r] = true
				break
			}
		}
		if durable[r] {
			for _, d := range append(r.changed(), r.unlinkedDirs()...) {
				dirs[d] = true
			}
		}
	}
	f.pending = slices.DeleteFunc(f.pending, func(r *record) bool { return durable[r] })
	return nil
}

// Stat is the Sys() value of a faultfs FileInfo.
type Stat struct {
	Dev int
	Ino uint64
}

func (f *FS) SysID(info fs.FileInfo) string {
	if info == nil {
		return ""
	}
	if st, ok := info.Sys().(*Stat); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}

type fileInfo struct {
	name  string
	size  int64
	mode  fs.FileMode
	mtime time.Time
	sys   *Stat
}

func (i *fileInfo) Name() string       { return i.name }
func (i *fileInfo) Size() int64        { return i.size }
func (i *fileInfo) Mode() fs.FileMode  { return i.mode }
func (i *fileInfo) ModTime() time.Time { return i.mtime }
func (i *fileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i *fileInfo) Sys() any           { return i.sys }

func (n *node) info(name string) fs.FileInfo {
	mode := n.perm
	if n.dir {
		mode |= fs.ModeDir
	}
	return &fileInfo{name: name, size: int64(len(n.data)), mode: mode, mtime: n.mtime, sys: &Stat{Dev: n.dev, Ino: n.ino}}
}

type file struct {
	fs     *FS
	n      *node
	gen    int
	name   string
	read   bool
	off    int
	write  bool
	closed bool
}

// usable reports why the handle cannot be used: the FS crashed, the handle
// was closed, or it was opened before the last restart.
func (h *file) usable(op string) error {
	if err := h.fs.alive(); err != nil {
		return err
	}
	if h.closed || h.gen != h.fs.gen {
		return pathErr(op, h.name, fs.ErrClosed)
	}
	return nil
}

func (h *file) Read(p []byte) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.usable("read"); err != nil {
		return 0, err
	}
	if !h.read {
		return 0, pathErr("read", h.name, syscall.EBADF)
	}
	if h.off >= len(h.n.data) {
		return 0, io.EOF
	}
	n := copy(p, h.n.data[h.off:])
	h.off += n
	return n, nil
}

func (h *file) Write(p []byte) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.fs.step(); err != nil {
		return 0, err
	}
	if err := h.usable("write"); err != nil {
		return 0, err
	}
	if !h.write {
		return 0, pathErr("write", h.name, syscall.EBADF)
	}
	h.n.data = append(h.n.data, p...)
	h.n.mtime = h.fs.tick()
	return len(p), nil
}

func (h *file) Stat() (fs.FileInfo, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.usable("stat"); err != nil {
		return nil, err
	}
	return h.n.info(h.name), nil
}

func (h *file) Sync() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.fs.step(); err != nil {
		return err
	}
	if err := h.usable("sync"); err != nil {
		return err
	}
	h.n.durableData = slices.Clone(h.n.data)
	h.n.durableMtime = h.n.mtime
	return nil
}

func (h *file) Close() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.usable("close"); err != nil {
		return err
	}
	h.closed = true
	return nil
}

var _ io.ReadWriter = (*file)(nil)

// WriteFile creates path and any missing parents with data, all durable. It
// is setup, not a step.
func (f *FS) WriteFile(path string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path = filepath.Clean(path)
	dir := f.root
	parts := split(path)
	for i, p := range parts[:len(parts)-1] {
		next, ok := dir.entries[p]
		if !ok {
			next = f.newNode(true, 0o755, "/"+strings.Join(parts[:i+1], "/"), dir)
			dir.entries[p] = next
		}
		dir = next
	}
	n := f.newNode(false, 0o644, path, dir)
	n.data = slices.Clone(data)
	n.durableData = slices.Clone(data)
	name := parts[len(parts)-1]
	dir.entries[name] = n
	// A fixture write is durable: no pending change may undo this entry.
	for _, r := range f.pending {
		r.changes = slices.DeleteFunc(r.changes, func(c change) bool { return c.dir == dir && c.name == name })
	}
}

// ReadFile returns the contents of path.
func (f *FS) ReadFile(path string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _, n, err := f.existing("open", path)
	if err != nil {
		return nil, err
	}
	if n.dir {
		return nil, pathErr("open", path, syscall.EISDIR)
	}
	return slices.Clone(n.data), nil
}

// Entry describes one path in a Tree.
type Entry struct {
	Dir     bool
	Ino     uint64
	Content string // sha256 of the data, for files
}

// Tree returns every path in the filesystem.
func (f *FS) Tree() map[string]Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]Entry)
	var walk func(prefix string, n *node)
	walk = func(prefix string, n *node) {
		for name, c := range n.entries {
			p := prefix + "/" + name
			if c.dir {
				out[p] = Entry{Dir: true, Ino: c.ino}
				walk(p, c)
				continue
			}
			sum := sha256.Sum256(c.data)
			out[p] = Entry{Ino: c.ino, Content: hex.EncodeToString(sum[:])}
		}
	}
	walk("", f.root)
	return out
}
