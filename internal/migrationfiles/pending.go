package migrationfiles

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrRemovalPending means a migrated movie or episode file is one an open
// delete or replacement still removes, an unapplied move still takes from
// its path, or an uncommitted group published and can still undo:
// cataloguing it would leave a row the journal then takes the file from
// under.
var ErrRemovalPending = errors.New("an unfinished file operation can change the file's path")

// PendingRemovals refuses, in the migration's transaction and in its dry
// run, a file an open removal still removes, an unapplied move still takes
// from its path, or an uncommitted group can still undo. It reads the journal's open ops once, on the first check,
// and indexes them by spelling and by the folder they are in, so each file
// probes only the ops in its own folder. The journal records a file with
// its parent folders resolved, so a path is checked as the backup names
// it and with its parent's symlinks resolved; distinct hard links stay
// distinct entries.
type PendingRemovals struct {
	q       *sqlc.Queries
	loaded  bool
	refresh bool

	removedAt   map[string]bool    // src or hold of a removal, or src of an unapplied rename, as spelled
	undoneAt    map[string]bool    // dst of an uncommitted op, as spelled
	movedInto   map[string]bool    // dst or unapplied src folder of an uncommitted move_dir, as spelled
	removedIn   map[dirID][]string // the same, by its folder on disk
	undoneIn    map[dirID][]string // dst of an uncommitted op, by its folder on disk
	movedFolder map[dirID][]string // dst or unapplied src of an uncommitted move_dir, by the folder it named on disk
	// unplaced holds the ops whose folder was not on disk when they were
	// read; an op applying meanwhile can create it, so they are probed for
	// every file.
	unplaced []sqlc.FileOp
}

// NewPendingRemovals returns the check for a migration's writer
// transaction: no op opens or closes while it holds the writer, so the
// open ops are read once, through q.
func NewPendingRemovals(q *sqlc.Queries) *PendingRemovals {
	return &PendingRemovals{q: q}
}

// NewPreviewPendingRemovals returns the check for a dry run, which reads
// outside the writer transaction while ops start and finish: it reads the
// open ops again for every file.
func NewPreviewPendingRemovals(q *sqlc.Queries) *PendingRemovals {
	return &PendingRemovals{q: q, refresh: true}
}

// dirID is a folder's identity on disk.
type dirID struct{ dev, ino uint64 }

func idOf(path string) (dirID, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return dirID{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return dirID{}, false
	}
	return dirID{dev: uint64(st.Dev), ino: st.Ino}, true //nolint:unconvert // Dev is int32 on darwin
}

func (p *PendingRemovals) load(ctx context.Context) error {
	ops, err := p.q.ListOpenFileOpsUnordered(ctx)
	if err != nil {
		return err
	}
	p.loaded = true
	p.removedAt, p.undoneAt, p.movedInto = map[string]bool{}, map[string]bool{}, map[string]bool{}
	p.removedIn, p.undoneIn, p.movedFolder = map[dirID][]string{}, map[dirID][]string{}, map[dirID][]string{}
	p.unplaced = nil
	for _, op := range ops {
		if holds(op) {
			p.removedAt[op.HoldPath] = true
			if id, ok := idOf(filepath.Dir(op.HoldPath)); ok {
				p.removedIn[id] = append(p.removedIn[id], op.HoldPath)
			} else {
				p.unplaced = append(p.unplaced, op)
			}
		}
		switch {
		case removes(op):
			p.removedAt[op.Src] = true
			id, ok := idOf(filepath.Dir(op.Src))
			if !ok {
				p.unplaced = append(p.unplaced, op)
				continue
			}
			p.removedIn[id] = append(p.removedIn[id], op.Src)
		case undoable(op):
			p.reserveSource(op)
			p.undoneAt[op.Dst] = true
			id, ok := idOf(filepath.Dir(op.Dst))
			if !ok {
				p.unplaced = append(p.unplaced, op)
				continue
			}
			p.undoneIn[id] = append(p.undoneIn[id], op.Dst)
			if op.Kind == "move_dir" {
				p.movedInto[filepath.Clean(op.Dst)] = true
				folder, ok := idOf(op.Dst)
				if !ok {
					p.unplaced = append(p.unplaced, op)
					continue
				}
				p.movedFolder[folder] = append(p.movedFolder[folder], op.Dst)
			}
		}
	}
	return nil
}

// reserveSource refuses the file or folder an unapplied rename or folder
// move still leaves at its source: Apply needs no writer, so it can take
// the source away while a migration holds it, and the move's commit then
// updates only its own media. Once applied the source is gone, and a
// rollback only brings it back.
func (p *PendingRemovals) reserveSource(op sqlc.FileOp) {
	switch op.Kind {
	case "rename":
		if _, err := os.Lstat(op.Src); err != nil {
			return
		}
		p.removedAt[op.Src] = true
		if id, ok := idOf(filepath.Dir(op.Src)); ok {
			p.removedIn[id] = append(p.removedIn[id], op.Src)
		}
	case "move_dir":
		folder, ok := idOf(op.Src)
		if !ok {
			return
		}
		p.movedInto[filepath.Clean(op.Src)] = true
		p.movedFolder[folder] = append(p.movedFolder[folder], op.Src)
	}
}

// Refuse fails for a file at path that a pending op removes or can undo.
func (p *PendingRemovals) Refuse(ctx context.Context, path string) error {
	if !p.loaded || p.refresh {
		if err := p.load(ctx); err != nil {
			return fmt.Errorf("check unfinished file operations at %q: %w", path, err)
		}
	}
	names := []string{path}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		if resolved := filepath.Join(dir, filepath.Base(path)); resolved != path {
			names = append(names, resolved)
		}
	}
	removed, undone := p.removedHere(names), p.undoneHere(names)
	for _, op := range p.unplaced {
		removed = removed || removes(op) && sameEntry(names, op.Src) || holds(op) && sameEntry(names, op.HoldPath)
		undone = undone || undoable(op) && (sameEntry(names, op.Dst) || op.Kind == "move_dir" && below(names, op.Dst))
	}
	if removed {
		return fmt.Errorf("%w: %q; migrate again once Telecine has finished it", ErrRemovalPending, path)
	}
	if undone {
		return fmt.Errorf("%w: %q is the source or destination of an unfinished file operation; migrate again once Telecine has finished it", ErrRemovalPending, path)
	}
	return nil
}

func (p *PendingRemovals) removedHere(names []string) bool {
	for _, n := range names {
		if p.removedAt[n] {
			return true
		}
	}
	if len(p.removedIn) == 0 {
		return false
	}
	for _, n := range names {
		if id, ok := idOf(filepath.Dir(n)); ok && slices.ContainsFunc(p.removedIn[id], func(src string) bool { return sameEntry(names, src) }) {
			return true
		}
	}
	return false
}

func (p *PendingRemovals) undoneHere(names []string) bool {
	for _, n := range names {
		if p.undoneAt[n] {
			return true
		}
		for d := filepath.Dir(n); ; d = filepath.Dir(d) {
			if p.movedInto[d] {
				return true
			}
			if filepath.Dir(d) == d {
				break
			}
		}
	}
	for _, n := range names {
		if id, ok := idOf(filepath.Dir(n)); ok && slices.ContainsFunc(p.undoneIn[id], func(dst string) bool { return sameEntry(names, dst) }) {
			return true
		}
	}
	if len(p.movedFolder) == 0 {
		return false
	}
	for _, n := range names {
		for d := filepath.Dir(n); ; d = filepath.Dir(d) {
			if id, ok := idOf(d); ok && slices.ContainsFunc(p.movedFolder[id], func(dst string) bool {
				// A rollback may have renamed the folder back since the
				// ops were read: it is the destination only while dst
				// still names it.
				at, ok := idOf(dst)
				return ok && at == id
			}) {
				return true
			}
			if filepath.Dir(d) == d {
				break
			}
		}
	}
	return false
}

// removes reports a removal or retirement of the file at src that has not
// run yet: the journal deletes that file once it finishes or replays it,
// and an intent can still commit once the migration releases the writer.
// A retirement in place (src = dst) moves the old file aside before its
// commit and only ever removes it from there: the file at src is its
// keeper.
func removes(op sqlc.FileOp) bool {
	switch op.Kind {
	case "retire", "remove", "remove_source":
		return (op.Status == "applied" || op.Status == "intent") && (op.Kind != "retire" || op.Src != op.Dst)
	}
	return false
}

// holds reports an open op that parks its file in a hold, whence it
// removes or recycles it, or, for an upgrade in place, restores it on a
// rollback: either takes the file from the hold.
func holds(op sqlc.FileOp) bool {
	switch op.Kind {
	case "retire", "remove", "remove_source":
		return (op.Status == "applied" || op.Status == "intent") && op.HoldPath != ""
	}
	return false
}

// undoable reports an op of a group that has not committed which
// published a file at dst or moved a folder there: if the group rolls
// back, undo removes or renames it away.
func undoable(op sqlc.FileOp) bool {
	switch op.Kind {
	case "place", "rename", "move_dir":
		return op.Status == "intent" && op.Dst != ""
	}
	return false
}

// sameEntry reports whether one of names is the entry at p: the same
// spelling, or, as on a case-insensitive volume, another spelling of the
// same directory entry. Two names of one file that its folder lists apart
// are distinct hard links, not one entry.
func sameEntry(names []string, p string) bool {
	if slices.Contains(names, p) {
		return true
	}
	at, err := os.Lstat(p)
	if err != nil {
		return false
	}
	for _, n := range names {
		info, err := os.Lstat(n)
		if err != nil || !os.SameFile(info, at) || !sameDir(filepath.Dir(n), filepath.Dir(p)) {
			continue
		}
		if filepath.Base(n) == filepath.Base(p) || !bothListed(filepath.Dir(p), filepath.Base(n), filepath.Base(p)) {
			return true
		}
	}
	return false
}

// below reports whether one of names is below the folder dir, by spelling
// or by an ancestor that is that folder on disk.
func below(names []string, dir string) bool {
	for _, n := range names {
		if strings.HasPrefix(n, dir+string(filepath.Separator)) {
			return true
		}
	}
	target, err := os.Stat(dir)
	if err != nil || !target.IsDir() {
		return false
	}
	for _, n := range names {
		for d := filepath.Dir(n); ; d = filepath.Dir(d) {
			if info, err := os.Stat(d); err == nil && os.SameFile(info, target) {
				return true
			}
			if filepath.Dir(d) == d {
				break
			}
		}
	}
	return false
}

// sameDir reports whether a and b are one folder on disk.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	ia, err := os.Stat(a)
	if err != nil {
		return false
	}
	ib, err := os.Stat(b)
	return err == nil && os.SameFile(ia, ib)
}

// bothListed reports whether dir lists both a and b as entries of their
// own.
func bothListed(dir, a, b string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// Unlisted, the names are taken to be one entry: refusing a file
		// is the safe way to be wrong.
		return false
	}
	var seenA, seenB bool
	for _, e := range entries {
		seenA = seenA || e.Name() == a
		seenB = seenB || e.Name() == b
	}
	return seenA && seenB
}
