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

// ErrCrashed is returned by every simulated filesystem call at and after
// the crash step, until Crash. Fixture helpers such as ReadFile, WriteFile
// and Tree bypass it.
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
	// durablePerm is the mode a crash restores: a file's mode is durable
	// once the file is synced, a directory's once the directory is.
	durablePerm fs.FileMode
}

// change records the previous target of one directory entry and the one
// the call put there.
type change struct {
	dir  *node
	name string
	prev *node
	next *node
	// unlinked is set when prev left the namespace: removed or replaced,
	// not moved by a rename.
	unlinked bool
}

// record is one namespace call. A rename touches two directories; syncing
// either makes the whole rename durable, as a journaling filesystem does.
type record struct {
	changes []change
	// rename is set for a rename; its second change is the destination.
	rename bool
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
// durable, so must be whatever emptied those directories. A directory a
// rename moved is still linked, and what it holds keeps its own syncs.
func (r *record) unlinkedDirs() []*node {
	var out []*node
	for _, c := range r.changes {
		if c.unlinked && c.prev != nil && c.prev.dir {
			out = append(out, c.prev)
		}
	}
	return out
}

// links reports whether the record put any of nodes into a directory.
func (r *record) links(nodes map[*node]bool) bool {
	for _, c := range r.changes {
		if c.next != nil && nodes[c.next] {
			return true
		}
	}
	return false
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
	if dev >= 0 && f.mounted(dev) {
		// The mount is already established, wherever its ancestors moved
		// it: a new directory at its old path is not mounted.
		dev = -1
	}
	if dev < 0 {
		dev = 0
		if parent != nil {
			dev = parent.dev
		}
	}
	n := &node{ino: f.nextIno, dev: dev, dir: dir, perm: perm, durablePerm: perm, mtime: f.tick()}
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

// mounted reports whether a directory linked in the tree is the root of
// device dev: a mount established once stays that one directory.
func (f *FS) mounted(dev int) bool {
	if f.root == nil {
		return false
	}
	if f.root.dev == dev {
		return true
	}
	var walk func(n *node) bool
	walk = func(n *node) bool {
		for _, c := range n.entries {
			if c.dir && (c.dev == dev && n.dev != dev || walk(c)) {
				return true
			}
		}
		return false
	}
	return walk(f.root)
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

// Clone returns an independent copy of a filesystem with nothing pending,
// such as one just restarted by Crash, so a test can resume the same
// durable state more than once. Hard links stay shared within the copy.
func (f *FS) Clone() *FS {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pending) != 0 || f.crashed {
		panic("faultfs: Clone of a filesystem with pending changes")
	}
	c := &FS{nextIno: f.nextIno, ticks: f.ticks, mounts: slices.Clone(f.mounts), gen: f.gen, NoRenameNoReplace: f.NoRenameNoReplace}
	copies := make(map[*node]*node)
	var cp func(n *node) *node
	cp = func(n *node) *node {
		if m, ok := copies[n]; ok {
			return m
		}
		m := &node{ino: n.ino, dev: n.dev, dir: n.dir, perm: n.perm, mtime: n.mtime, durableMtime: n.durableMtime, durablePerm: n.durablePerm,
			data: slices.Clone(n.data), durableData: slices.Clone(n.durableData)}
		copies[n] = m
		if n.dir {
			m.entries = make(map[string]*node, len(n.entries))
			for name, child := range n.entries {
				m.entries[name] = cp(child)
			}
		} else {
			c.files = append(c.files, m)
		}
		return m
	}
	c.root = cp(f.root)
	return c
}

// FailAt makes the n-th step from now crash; 0 disables. A crashed FS fails
// every simulated filesystem call until Crash; fixture helpers still work.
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
	// Only files still linked survive a restart; pre-restart handles die
	// with it, so nothing else can reach the rest.
	seen := make(map[*node]bool)
	f.files = f.files[:0]
	var keep func(d *node)
	keep = func(d *node) {
		for _, c := range d.entries {
			switch {
			case c.dir:
				keep(c)
			case !seen[c]:
				seen[c] = true
				f.files = append(f.files, c)
			}
		}
	}
	keep(f.root)
	clear(f.files[len(f.files):cap(f.files)])
	for _, n := range f.files {
		n.data = slices.Clone(n.durableData)
		n.mtime = n.durableMtime
		n.perm = n.durablePerm
	}
	var restorePerms func(n *node)
	restorePerms = func(n *node) {
		n.perm = n.durablePerm
		for _, c := range n.entries {
			if c.dir {
				restorePerms(c)
			}
		}
	}
	restorePerms(f.root)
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
	for i := range changes {
		changes[i].next = changes[i].dir.entries[changes[i].name]
	}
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

// entry is one name in one directory.
type entry struct {
	parent *node // nil for the root
	path   string
	name   string
	n      *node // nil when absent
	// detached is set when parent was unlinked: nothing can be created in it.
	detached bool
}

// pathOf returns where n is linked in the tree now.
func (f *FS) pathOf(n *node) (string, bool) {
	if n == f.root {
		return "/", true
	}
	var walk func(prefix string, d *node) (string, bool)
	walk = func(prefix string, d *node) (string, bool) {
		for name, c := range d.entries {
			p := prefix + "/" + name
			if c == n {
				return p, true
			}
			if c.dir {
				if found, ok := walk(p, c); ok {
					return found, true
				}
			}
		}
		return "", false
	}
	return walk("", f.root)
}

// within reports whether n is d or a directory below it.
func within(n, d *node) bool {
	if n == d {
		return true
	}
	for _, c := range d.entries {
		if c.dir && within(n, c) {
			return true
		}
	}
	return false
}

// creatable fails when e's directory was unlinked.
func (e entry) creatable(op string) error {
	if e.detached {
		return pathErr(op, e.path, syscall.ENOENT)
	}
	return nil
}

// lookup resolves path to its entry.
func (f *FS) lookup(op, path string) (entry, error) {
	if !filepath.IsAbs(path) {
		return entry{}, pathErr(op, path, syscall.EINVAL)
	}
	clean := filepath.Clean(path)
	// Components are resolved as the kernel does, before ".." is applied:
	// a ".." after a file fails rather than cancelling it.
	var parts []string
	for _, p := range strings.Split(path, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	stack, names := []*node{f.root}, []string{"/"}
	for i, p := range parts {
		dir := stack[len(stack)-1]
		switch p {
		case ".":
			continue
		case "..":
			if len(stack) > 1 {
				stack, names = stack[:len(stack)-1], names[:len(names)-1]
			}
			continue
		}
		next, ok := dir.entries[p]
		if i == len(parts)-1 {
			return entry{parent: dir, path: clean, name: p, n: next}, nil
		}
		if !ok {
			return entry{}, pathErr(op, clean, syscall.ENOENT)
		}
		if !next.dir {
			return entry{}, pathErr(op, clean, syscall.ENOTDIR)
		}
		stack, names = append(stack, next), append(names, p)
	}
	if len(stack) == 1 {
		return entry{path: "/", name: "/", n: f.root}, nil
	}
	return entry{parent: stack[len(stack)-2], path: clean, name: names[len(names)-1], n: stack[len(stack)-1]}, nil
}

func (e entry) must(op string) error {
	if e.n == nil {
		return pathErr(op, e.path, syscall.ENOENT)
	}
	return nil
}

func (f *FS) existing(op, path string) (entry, error) {
	e, err := f.lookup(op, path)
	if err == nil {
		err = e.must(op)
	}
	return e, err
}

func (f *FS) lstat(e entry) (fs.FileInfo, error) {
	if err := e.must("lstat"); err != nil {
		return nil, err
	}
	return e.n.info(e.name), nil
}

func (f *FS) open(e entry) (fsjournal.File, error) {
	if err := e.must("open"); err != nil {
		return nil, err
	}
	if e.n.dir {
		return nil, pathErr("open", e.path, syscall.EISDIR)
	}
	return &file{fs: f, n: e.n, gen: f.gen, name: e.name, read: true}, nil
}

func (f *FS) createExcl(e entry, perm fs.FileMode) (fsjournal.File, error) {
	if err := e.creatable("open"); err != nil {
		return nil, err
	}
	if e.n != nil {
		return nil, pathErr("open", e.path, syscall.EEXIST)
	}
	n := f.newNode(false, perm, e.path, e.parent)
	e.parent.entries[e.name] = n
	f.commit(change{dir: e.parent, name: e.name})
	return &file{fs: f, n: n, gen: f.gen, name: e.name, read: true, write: true}, nil
}

func (f *FS) mkdir(e entry, perm fs.FileMode) error {
	if err := e.creatable("mkdir"); err != nil {
		return err
	}
	if e.n != nil {
		return pathErr("mkdir", e.path, syscall.EEXIST)
	}
	e.parent.entries[e.name] = f.newNode(true, perm, e.path, e.parent)
	f.commit(change{dir: e.parent, name: e.name})
	return nil
}

// linkable checks a link's source.
func (e entry) linkable() error {
	if err := e.must("link"); err != nil {
		return err
	}
	if e.n.dir {
		return pathErr("link", e.path, syscall.EPERM)
	}
	return nil
}

func (f *FS) link(from, to entry) error {
	if err := from.linkable(); err != nil {
		return err
	}
	if err := to.creatable("link"); err != nil {
		return err
	}
	if to.n != nil {
		return pathErr("link", to.path, syscall.EEXIST)
	}
	if from.n.dev != to.parent.dev {
		return pathErr("link", to.path, syscall.EXDEV)
	}
	to.parent.entries[to.name] = from.n
	f.commit(change{dir: to.parent, name: to.name})
	return nil
}

func (f *FS) rename(from, to entry, noReplace bool) error {
	if noReplace && f.NoRenameNoReplace {
		return errors.ErrUnsupported
	}
	if err := from.must("rename"); err != nil {
		return err
	}
	if from.parent == nil {
		return pathErr("rename", from.path, syscall.EBUSY)
	}
	if to.parent == nil {
		return pathErr("rename", to.path, syscall.EBUSY)
	}
	if from.n.dir && within(to.parent, from.n) {
		return pathErr("rename", to.path, syscall.EINVAL)
	}
	if err := to.creatable("rename"); err != nil {
		return err
	}
	if to.n != nil {
		switch {
		case noReplace:
			return pathErr("rename", to.path, syscall.EEXIST)
		case to.n == from.n:
			// Two names of one inode: a rename between them changes nothing.
			return nil
		case to.n.dir && !from.n.dir:
			return pathErr("rename", to.path, syscall.EISDIR)
		case !to.n.dir && from.n.dir:
			return pathErr("rename", to.path, syscall.ENOTDIR)
		case to.n.dir && len(to.n.entries) > 0:
			return pathErr("rename", to.path, syscall.ENOTEMPTY)
		}
	}
	if from.n.dev != to.parent.dev {
		return pathErr("rename", to.path, syscall.EXDEV)
	}
	delete(from.parent.entries, from.name)
	to.parent.entries[to.name] = from.n
	f.commit(change{dir: from.parent, name: from.name, prev: from.n}, change{dir: to.parent, name: to.name, prev: to.n, unlinked: to.n != nil})
	f.pending[len(f.pending)-1].rename = true
	return nil
}

func (f *FS) remove(e entry) error {
	if err := e.must("remove"); err != nil {
		return err
	}
	if e.parent == nil || e.n.dir && e.n.dev != e.parent.dev {
		// The root, or the root of a mount.
		return pathErr("remove", e.path, syscall.EBUSY)
	}
	if e.n.dir && len(e.n.entries) > 0 {
		return pathErr("remove", e.path, syscall.ENOTEMPTY)
	}
	delete(e.parent.entries, e.name)
	f.commit(change{dir: e.parent, name: e.name, prev: e.n, unlinked: true})
	return nil
}

func readDir(n *node) []fs.DirEntry {
	out := make([]fs.DirEntry, 0, len(n.entries))
	for _, entry := range slices.Sorted(maps.Keys(n.entries)) {
		out = append(out, fs.FileInfoToDirEntry(n.entries[entry].info(entry)))
	}
	return out
}

// syncDir makes every pending record durable that touched n. A durable
// record makes every earlier record durable that touched a directory it
// touches, as a journaling filesystem commits in order.
func (f *FS) syncDir(n *node) {
	n.durablePerm = n.perm
	f.persist(map[*node]bool{n: true}, nil, n)
}

// persist makes durable every pending record that changed one of dirs, and
// what such a record depends on: every earlier record that changed a
// directory it changes, whatever emptied a directory it unlinked, and for
// a rename, what linked its destination directory and that directory's
// ancestors, so the moved entry stays reachable. Records in also are
// durable whatever they changed. synced is the directory a sync named: it
// does not vouch for its own entry in its parent, even when a rename into
// it is what became durable, as POSIX promises nothing for that entry
// until the parent is synced. A rename into a new directory whose parent
// was never synced can therefore lose the entry under both names.
func (f *FS) persist(dirs map[*node]bool, also map[*record]bool, synced *node) {
	durable := make(map[*record]bool)
	linked := make(map[*node]bool)
	for i := len(f.pending) - 1; i >= 0; i-- {
		r := f.pending[i]
		if also[r] || r.links(linked) {
			durable[r] = true
		}
		for _, d := range r.changed() {
			if dirs[d] {
				durable[r] = true
				break
			}
		}
		if !durable[r] {
			continue
		}
		for _, d := range append(r.changed(), r.unlinkedDirs()...) {
			dirs[d] = true
		}
		if r.links(linked) || r.rename {
			for _, c := range r.changes {
				if r.rename && c.dir != r.changes[len(r.changes)-1].dir || c.dir == synced {
					continue
				}
				linked[c.dir] = true
			}
		}
	}
	f.pending = slices.DeleteFunc(f.pending, func(r *record) bool { return durable[r] })
}

func (f *FS) Lstat(name string) (fs.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.alive(); err != nil {
		return nil, err
	}
	e, err := f.lookup("lstat", name)
	if err != nil {
		return nil, err
	}
	return f.lstat(e)
}

func (f *FS) Open(name string) (fsjournal.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.alive(); err != nil {
		return nil, err
	}
	e, err := f.lookup("open", name)
	if err != nil {
		return nil, err
	}
	return f.open(e)
}

func (f *FS) CreateExcl(name string, perm fs.FileMode) (fsjournal.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return nil, err
	}
	e, err := f.lookup("open", name)
	if err != nil {
		return nil, err
	}
	return f.createExcl(e, perm)
}

func (f *FS) Mkdir(name string, perm fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	e, err := f.lookup("mkdir", name)
	if err != nil {
		return err
	}
	return f.mkdir(e, perm)
}

// ChmodDir sets the mode of the directory at name; a crash undoes it until
// the directory is synced.
func (f *FS) ChmodDir(name string, mode fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	e, err := f.lookup("chmod", name)
	if err != nil {
		return err
	}
	if err := e.must("chmod"); err != nil {
		return err
	}
	if !e.n.dir {
		return pathErr("chmod", e.path, syscall.ENOTDIR)
	}
	e.n.perm = mode & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	return nil
}

func (f *FS) Link(oldname, newname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	from, err := f.lookup("link", oldname)
	if err != nil {
		return err
	}
	if err := from.linkable(); err != nil {
		return err
	}
	to, err := f.lookup("link", newname)
	if err != nil {
		return err
	}
	return f.link(from, to)
}

func (f *FS) renamePath(oldpath, newpath string, noReplace bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	if noReplace && f.NoRenameNoReplace {
		return errors.ErrUnsupported
	}
	// Both parents resolve before the source leaf is looked at, as in
	// Linux's do_renameat2: f.rename checks the source.
	from, err := f.lookup("rename", oldpath)
	if err != nil {
		return err
	}
	to, err := f.lookup("rename", newpath)
	if err != nil {
		return err
	}
	return f.rename(from, to, noReplace)
}

func (f *FS) RenameNoReplace(oldpath, newpath string) error {
	return f.renamePath(oldpath, newpath, true)
}

// Rename replaces a file at newpath.
func (f *FS) Rename(oldpath, newpath string) error {
	return f.renamePath(oldpath, newpath, false)
}

func (f *FS) Remove(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	e, err := f.lookup("remove", name)
	if err != nil {
		return err
	}
	return f.remove(e)
}

// RemoveDir removes the empty directory name; it never removes a file.
func (f *FS) RemoveDir(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	e, err := f.lookup("rmdir", name)
	if err != nil {
		return err
	}
	if err := e.must("rmdir"); err != nil {
		return err
	}
	if !e.n.dir {
		return pathErr("rmdir", e.path, syscall.ENOTDIR)
	}
	return f.remove(e)
}

func (f *FS) ReadDir(name string) ([]fs.DirEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.alive(); err != nil {
		return nil, err
	}
	e, err := f.existing("readdir", name)
	if err != nil {
		return nil, err
	}
	if !e.n.dir {
		return nil, pathErr("readdir", name, syscall.ENOTDIR)
	}
	return readDir(e.n), nil
}

func (f *FS) SyncDir(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	e, err := f.existing("fsync", name)
	if err != nil {
		return err
	}
	if !e.n.dir {
		return pathErr("fsync", name, syscall.ENOTDIR)
	}
	f.syncDir(e.n)
	return nil
}

// OpenDir opens the directory rel below root. faultfs has no symbolic
// links, so the walk is a plain lookup.
func (f *FS) OpenDir(root, rel string) (fsjournal.Dir, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.alive(); err != nil {
		return nil, err
	}
	e, err := f.existing("open", root)
	if err != nil {
		return nil, err
	}
	n, path := e.n, e.path
	if rel = filepath.Clean(rel); rel != "." {
		for _, part := range strings.Split(rel, "/") {
			if part == "" || part == ".." {
				return nil, pathErr("open", filepath.Join(root, rel), syscall.EINVAL)
			}
			if !n.dir {
				return nil, pathErr("open", path, syscall.ENOTDIR)
			}
			next, ok := n.entries[part]
			if !ok {
				return nil, pathErr("open", filepath.Join(path, part), syscall.ENOENT)
			}
			n, path = next, filepath.Join(path, part)
		}
	}
	if !n.dir {
		return nil, pathErr("open", path, syscall.ENOTDIR)
	}
	return &dir{fs: f, n: n, path: path, gen: f.gen}, nil
}

// dir is an open directory. Like a real descriptor it keeps naming the same
// directory when the directory is renamed, and it dies with a crash.
type dir struct {
	fs     *FS
	n      *node
	path   string
	gen    int
	closed bool
}

var _ fsjournal.Dir = (*dir)(nil)

func (d *dir) Name() string { return d.path }

func (d *dir) usable(op string) error {
	if err := d.fs.alive(); err != nil {
		return err
	}
	if d.closed || d.gen != d.fs.gen {
		return pathErr(op, d.path, fs.ErrClosed)
	}
	return nil
}

// child resolves one entry of d. "." is d itself.
func (d *dir) child(op, name string) (entry, error) {
	if err := d.usable(op); err != nil {
		return entry{}, err
	}
	if name == "." {
		return entry{path: d.path, name: filepath.Base(d.path), n: d.n}, nil
	}
	if name == "" || name == ".." || strings.Contains(name, "/") {
		return entry{}, pathErr(op, filepath.Join(d.path, name), syscall.EINVAL)
	}
	// Devices and errors follow where the directory is now, not the name
	// it was opened by.
	cur, linked := d.fs.pathOf(d.n)
	if !linked {
		cur = d.path
	}
	return entry{parent: d.n, path: filepath.Join(cur, name), name: name, n: d.n.entries[name], detached: !linked}, nil
}

func (d *dir) other(op string, newDir fsjournal.Dir, name string) (entry, error) {
	nd, ok := newDir.(*dir)
	if !ok || nd.fs != d.fs {
		return entry{}, pathErr(op, newDir.Name(), syscall.EXDEV)
	}
	return nd.child(op, name)
}

func (d *dir) Lstat(name string) (fs.FileInfo, error) {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	e, err := d.child("lstat", name)
	if err != nil {
		return nil, err
	}
	return d.fs.lstat(e)
}

func (d *dir) Open(name string) (fsjournal.File, error) {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	e, err := d.child("open", name)
	if err != nil {
		return nil, err
	}
	return d.fs.open(e)
}

func (d *dir) CreateExcl(name string, perm fs.FileMode) (fsjournal.File, error) {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.step(); err != nil {
		return nil, err
	}
	e, err := d.child("open", name)
	if err != nil {
		return nil, err
	}
	return d.fs.createExcl(e, perm)
}

func (d *dir) Mkdir(name string, perm fs.FileMode) error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.step(); err != nil {
		return err
	}
	e, err := d.child("mkdir", name)
	if err != nil {
		return err
	}
	return d.fs.mkdir(e, perm)
}

func (d *dir) OpenDir(name string) (fsjournal.Dir, error) {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	e, err := d.child("open", name)
	if err != nil {
		return nil, err
	}
	if err := e.must("open"); err != nil {
		return nil, err
	}
	if !e.n.dir {
		return nil, pathErr("open", e.path, syscall.ENOTDIR)
	}
	return &dir{fs: d.fs, n: e.n, path: e.path, gen: d.fs.gen}, nil
}

func (d *dir) ReadDir() ([]fs.DirEntry, error) {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.usable("readdir"); err != nil {
		return nil, err
	}
	return readDir(d.n), nil
}

func (d *dir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.step(); err != nil {
		return err
	}
	from, err := d.child("link", oldName)
	if err != nil {
		return err
	}
	to, err := d.other("link", newDir, newName)
	if err != nil {
		return err
	}
	return d.fs.link(from, to)
}

func (d *dir) renameAt(oldName string, newDir fsjournal.Dir, newName string, noReplace bool) error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.step(); err != nil {
		return err
	}
	from, err := d.child("rename", oldName)
	if err != nil {
		return err
	}
	to, err := d.other("rename", newDir, newName)
	if err != nil {
		return err
	}
	return d.fs.rename(from, to, noReplace)
}

func (d *dir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.renameAt(oldName, newDir, newName, true)
}

func (d *dir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.renameAt(oldName, newDir, newName, false)
}

func (d *dir) Remove(name string) error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.step(); err != nil {
		return err
	}
	e, err := d.child("remove", name)
	if err != nil {
		return err
	}
	return d.fs.remove(e)
}

func (d *dir) RemoveDir(name string) error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.step(); err != nil {
		return err
	}
	e, err := d.child("rmdir", name)
	if err != nil {
		return err
	}
	if err := e.must("rmdir"); err != nil {
		return err
	}
	if !e.n.dir {
		return pathErr("rmdir", e.path, syscall.ENOTDIR)
	}
	return d.fs.remove(e)
}

// ChmodDir sets the mode of the directory entry name; a crash undoes it
// until that directory is synced.
func (d *dir) ChmodDir(name string, mode fs.FileMode) error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.step(); err != nil {
		return err
	}
	e, err := d.child("chmod", name)
	if err != nil {
		return err
	}
	if err := e.must("chmod"); err != nil {
		return err
	}
	if !e.n.dir {
		return pathErr("chmod", e.path, syscall.ENOTDIR)
	}
	e.n.perm = mode & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	return nil
}

func (d *dir) Sync() error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.step(); err != nil {
		return err
	}
	if err := d.usable("fsync"); err != nil {
		return err
	}
	d.fs.syncDir(d.n)
	return nil
}

func (d *dir) Close() error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.usable("close"); err != nil {
		return err
	}
	d.closed = true
	return nil
}

// Stat is the Sys() value of a faultfs FileInfo.
type Stat struct {
	Dev int
	Ino uint64
}

// ResolveRoot takes each ".." of path out of a directory of this
// filesystem, which must be there. The fake filesystem has no symbolic
// links, so the path it names is also where it leads.
func (f *FS) ResolveRoot(path string) (string, string, error) {
	cur := "/"
	for _, c := range strings.Split(filepath.ToSlash(path), "/") {
		switch c {
		case "", ".":
		case "..":
			info, err := f.Lstat(cur)
			if err != nil || !info.IsDir() {
				return "", "", fmt.Errorf(`steps out of %q, which is not a directory`, cur)
			}
			cur = filepath.Dir(cur)
		default:
			cur = filepath.Join(cur, c)
		}
	}
	return cur, cur, nil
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

func (h *file) ReadAt(p []byte, off int64) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.usable("read"); err != nil {
		return 0, err
	}
	if !h.read {
		return 0, pathErr("read", h.name, syscall.EBADF)
	}
	if off < 0 {
		return 0, pathErr("readat", h.name, syscall.EINVAL)
	}
	if off >= int64(len(h.n.data)) {
		return 0, io.EOF
	}
	n := copy(p, h.n.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (h *file) Write(p []byte) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	// A handle that cannot write changes nothing, so it spends no step.
	if err := h.usable("write"); err != nil {
		return 0, err
	}
	if !h.write {
		return 0, pathErr("write", h.name, syscall.EBADF)
	}
	// An empty write changes neither data nor mtime: no step either.
	if len(p) == 0 {
		return 0, nil
	}
	if err := h.fs.step(); err != nil {
		return 0, err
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
	if err := h.usable("sync"); err != nil {
		return err
	}
	if err := h.fs.step(); err != nil {
		return err
	}
	h.n.durableData = slices.Clone(h.n.data)
	h.n.durableMtime = h.n.mtime
	h.n.durablePerm = h.n.perm
	return nil
}

func (h *file) Chmod(mode fs.FileMode) error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.fs.step(); err != nil {
		return err
	}
	if err := h.usable("chmod"); err != nil {
		return err
	}
	h.n.perm = mode.Perm()
	return nil
}

// SetModTime changes the modification time to the nanosecond, as Linux
// does; like data, it is durable once the file is synced.
func (h *file) SetModTime(mtime time.Time) error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.fs.step(); err != nil {
		return err
	}
	if err := h.usable("futimes"); err != nil {
		return err
	}
	h.n.mtime = mtime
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
	if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
		panic(fmt.Sprintf("faultfs: fixture path %q is not an absolute file path", path))
	}
	path = filepath.Clean(path)
	dir := f.root
	parts := split(path)
	// Ancestors a pending call linked must survive a crash too, or the
	// fixture would become unreachable.
	ancestors := make(map[*node]bool)
	// So must a pending change to an entry the path goes through: undoing
	// it would put an old inode back over the fixture's ancestor.
	type slot struct {
		dir  *node
		name string
	}
	slots := make(map[slot]bool)
	for i, p := range parts[:len(parts)-1] {
		slots[slot{dir, p}] = true
		next, ok := dir.entries[p]
		if !ok {
			next = f.newNode(true, 0o755, "/"+strings.Join(parts[:i+1], "/"), dir)
			dir.entries[p] = next
		}
		if !next.dir {
			panic(fmt.Sprintf("faultfs: fixture path %q: %q is not a directory", path, "/"+strings.Join(parts[:i+1], "/")))
		}
		ancestors[next] = true
		dir = next
	}
	if existing := dir.entries[parts[len(parts)-1]]; existing != nil && existing.dir {
		panic(fmt.Sprintf("faultfs: fixture path %q is a directory", path))
	}
	also := make(map[*record]bool)
	for _, r := range f.pending {
		if r.links(ancestors) || slices.ContainsFunc(r.changes, func(c change) bool { return slots[slot{c.dir, c.name}] }) {
			also[r] = true
		}
	}
	if len(also) > 0 {
		f.persist(map[*node]bool{}, also, nil)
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

// FileCount returns how many file inodes the filesystem keeps data for.
func (f *FS) FileCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.files)
}

// SetModTime sets the modification time of the file at path, durably. It
// is setup, not a step.
func (f *FS) SetModTime(path string, mtime time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.existing("futimes", path)
	if err != nil || e.n.dir {
		panic(fmt.Sprintf("faultfs: fixture path %q is not a file: %v", path, err))
	}
	e.n.mtime, e.n.durableMtime = mtime, mtime
}

// ReadFile inspects the current in-memory contents of path, even while the
// filesystem is crashed: it is a diagnostic helper, not a simulated read.
// Call Crash first to inspect what survived.
func (f *FS) ReadFile(path string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.existing("open", path)
	if err != nil {
		return nil, err
	}
	if e.n.dir {
		return nil, pathErr("open", path, syscall.EISDIR)
	}
	return slices.Clone(e.n.data), nil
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
