// Package crashtest runs lifecycle scenarios, stops them at every abort point
// as if the process died there, restarts against what was left on disk and
// checks the invariants.
package crashtest

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/nklmilojevic/telecine/internal/importer"
)

// StepKind is the class of an abort point.
type StepKind string

const (
	StepLink   StepKind = "link"
	StepRename StepKind = "rename"
	StepRemove StepKind = "remove"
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

// Crasher counts abort points and stops the process at a chosen one. A
// stopped goroutine is parked for good rather than unwound, so no deferred
// cleanup runs: that is what a killed process does.
type Crasher struct {
	base    string
	abortAt int

	mu      sync.Mutex
	armed   bool
	dead    bool
	steps   []Step
	crashed chan struct{}
	never   chan struct{}
}

// NewCrasher returns a crasher that stops at the abortAt-th step after Arm;
// zero never stops. Paths in step details are shown relative to base.
func NewCrasher(base string, abortAt int) *Crasher {
	return &Crasher{base: base, abortAt: abortAt, crashed: make(chan struct{}), never: make(chan struct{})}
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
// goroutine reaches afterwards, the caller never returns.
func (c *Crasher) Step(kind StepKind, detail string) {
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		<-c.never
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
		<-c.never
	}
	c.mu.Unlock()
}

func (c *Crasher) rel(p string) string {
	if r, err := filepath.Rel(c.base, p); err == nil && !strings.HasPrefix(r, "..") {
		return r
	}
	return p
}

// TransferHooks wraps inner so that every link, rename and remove is an
// abort point before it happens. Nil inner hooks fall back to the os calls.
func (c *Crasher) TransferHooks(inner importer.TransferHooks) importer.TransferHooks {
	link, rename, remove := inner.Link, inner.Rename, inner.Remove
	if link == nil {
		link = os.Link
	}
	if rename == nil {
		rename = os.Rename
	}
	if remove == nil {
		remove = os.Remove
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
		RenameNoReplace: inner.RenameNoReplace,
	}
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
