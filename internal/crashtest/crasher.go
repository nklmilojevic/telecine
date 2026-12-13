// Package crashtest runs lifecycle scenarios, stops them at every abort point
// as if the process died there, restarts against what was left on disk and
// checks the invariants.
package crashtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// StepKind is the class of an abort point.
type StepKind string

const (
	StepLink   StepKind = "link"
	StepRename StepKind = "rename"
	StepRemove StepKind = "remove"
	// StepMkdir and StepCreate are a directory or a file about to be created
	// through the file journal.
	StepMkdir  StepKind = "mkdir"
	StepCreate StepKind = "create"
	// StepCommit is a database transaction about to commit.
	StepCommit StepKind = "commit"
	// StepClientRemove is a download about to be removed from its client.
	StepClientRemove StepKind = "client-remove"
)

// Step is one abort point reached by a scenario.
type Step struct {
	Kind   StepKind
	Detail string
}

// Crasher counts abort points and stops the process at a chosen one. The
// stopped goroutine is parked rather than unwound, so no deferred cleanup runs
// while the harness inspects the crash state: that is what a killed process
// does. Release then lets it continue, so the harness can join it during
// teardown; replays stay isolated until that teardown has finished.
type Crasher struct {
	base    string
	abortAt int

	mu       sync.Mutex
	armed    bool
	dead     bool
	released bool
	steps    []Step
	crashed  chan struct{}
	release  chan struct{}
}

// NewCrasher returns a crasher that stops at the abortAt-th step after Arm;
// zero never stops. Paths in step details are shown relative to base.
func NewCrasher(base string, abortAt int) *Crasher {
	return &Crasher{base: base, abortAt: abortAt, crashed: make(chan struct{}), release: make(chan struct{})}
}

// Arm starts counting. Steps before it belong to scenario setup.
func (c *Crasher) Arm() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed = true
}

// Crashed is closed once the process has stopped.
func (c *Crasher) Crashed() <-chan struct{} { return c.crashed }

// Steps returns the abort points reached so far.
func (c *Crasher) Steps() []Step {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Step(nil), c.steps...)
}

// Step records an abort point. At the chosen one, and at every point any
// goroutine reaches afterwards, the caller blocks until Release: the process
// is dead and its state can be inspected.
func (c *Crasher) Step(kind StepKind, detail string) {
	c.mu.Lock()
	if c.dead {
		released := c.released
		c.mu.Unlock()
		if !released {
			<-c.release
		}
		return
	}
	if !c.armed {
		c.mu.Unlock()
		return
	}
	c.steps = append(c.steps, Step{Kind: kind, Detail: detail})
	if len(c.steps) == c.abortAt {
		c.dead = true
		close(c.crashed)
		c.mu.Unlock()
		<-c.release
		return
	}
	c.mu.Unlock()
}

// Release lets stopped goroutines run on once their crash state has been
// inspected, so a replay can be joined and its store closed. What they do
// afterwards is never inspected.
func (c *Crasher) Release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.released {
		c.released = true
		close(c.release)
	}
}

// sourceHoldDigest is the per-run part of a source hold's name: it covers
// the held file's inode.
var sourceHoldDigest = regexp.MustCompile(`\.telecine-source-[0-9a-f]{16}`)

// rel shows p relative to the world and without per-run digests, so the
// same abort site has the same detail in every run.
func (c *Crasher) rel(p string) string {
	if r, err := filepath.Rel(c.base, p); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		p = r
	}
	return sourceHoldDigest.ReplaceAllString(p, ".telecine-source-*")
}

// TransferHooks wraps inner so that every link, rename and remove is an
// abort point before it happens. Nil inner hooks fall back to the os calls.
func (c *Crasher) TransferHooks(inner importer.TransferHooks) importer.TransferHooks {
	link, rename, remove, renameNoReplace := inner.Link, inner.Rename, inner.Remove, inner.RenameNoReplace
	if link == nil {
		link = os.Link
	}
	if rename == nil {
		rename = os.Rename
	}
	if remove == nil {
		remove = os.Remove
	}
	if renameNoReplace == nil {
		renameNoReplace = importer.RenameNoReplace
	}
	return importer.TransferHooks{
		Link: func(oldname, newname string) error {
			c.Step(StepLink, c.rel(oldname)+" -> "+c.rel(newname))
			return link(oldname, newname)
		},
		Rename: func(oldpath, newpath string) error {
			c.Step(StepRename, c.rel(oldpath)+" -> "+c.rel(newpath))
			return rename(oldpath, newpath)
		},
		Remove: func(name string) error {
			c.Step(StepRemove, c.rel(name))
			return remove(name)
		},
		RenameNoReplace: func(oldpath, newpath string) error {
			c.Step(StepRename, c.rel(oldpath)+" -> "+c.rel(newpath)+" (no replace)")
			return renameNoReplace(oldpath, newpath)
		},
	}
}

// FS wraps inner so that every change the file journal makes to the
// namespace is an abort point before it happens.
func (c *Crasher) FS(inner fsjournal.FS) fsjournal.FS { return crashFS{FS: inner, c: c} }

type crashFS struct {
	fsjournal.FS
	c *Crasher
}

func (f crashFS) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return crashDir{Dir: d, c: f.c}, nil
}

type crashDir struct {
	fsjournal.Dir
	c *Crasher
}

func (d crashDir) path(name string) string { return d.c.rel(filepath.Join(d.Name(), name)) }

func innerDir(dir fsjournal.Dir) fsjournal.Dir {
	if c, ok := dir.(crashDir); ok {
		return c.Dir
	}
	return dir
}

func (d crashDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return crashDir{Dir: next, c: d.c}, nil
}

func (d crashDir) CreateExcl(name string, perm fs.FileMode) (fsjournal.File, error) {
	d.c.Step(StepCreate, d.path(name))
	return d.Dir.CreateExcl(name, perm)
}

func (d crashDir) Mkdir(name string, perm fs.FileMode) error {
	d.c.Step(StepMkdir, d.path(name))
	return d.Dir.Mkdir(name, perm)
}

func (d crashDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	d.c.Step(StepLink, d.path(oldName)+" -> "+crashDir{Dir: newDir, c: d.c}.path(newName))
	return d.Dir.Link(oldName, innerDir(newDir), newName)
}

func (d crashDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	d.c.Step(StepRename, d.path(oldName)+" -> "+crashDir{Dir: newDir, c: d.c}.path(newName)+" (no replace)")
	return d.Dir.RenameNoReplace(oldName, innerDir(newDir), newName)
}

func (d crashDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	d.c.Step(StepRename, d.path(oldName)+" -> "+crashDir{Dir: newDir, c: d.c}.path(newName))
	return d.Dir.Rename(oldName, innerDir(newDir), newName)
}

func (d crashDir) Remove(name string) error {
	d.c.Step(StepRemove, d.path(name))
	return d.Dir.Remove(name)
}

func (d crashDir) RemoveDir(name string) error {
	d.c.Step(StepRemove, d.path(name))
	return d.Dir.RemoveDir(name)
}

// CommitHook is installed with store.SetCommitHook. The step detail names
// the function that opened the transaction.
func (c *Crasher) CommitHook() {
	c.Step(StepCommit, transactionCaller())
}

func transactionCaller() string {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	for {
		f, more := frames.Next()
		name := f.Function
		if !strings.Contains(name, "/internal/store.") && !strings.Contains(name, "/internal/crashtest.") && !strings.HasPrefix(name, "database/sql.") {
			return name[strings.LastIndex(name, "/")+1:]
		}
		if !more {
			return ""
		}
	}
}
