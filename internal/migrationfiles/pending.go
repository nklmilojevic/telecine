package migrationfiles

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrRemovalPending means a migrated movie or episode file is one a
// committed delete or replacement has not finished removing, or one an
// uncommitted group published and can still undo: cataloguing it would
// leave a row the journal then takes the file from under.
var ErrRemovalPending = errors.New("a committed removal of the file has not finished")

// RefusePendingRemoval fails, in the migration's transaction and in its
// dry run, for a file a committed delete still removes or an uncommitted
// group can still undo. The journal records the file with its parent
// folders resolved, so the path is checked as the backup names it and
// with its parent's symlinks resolved; distinct hard links stay distinct
// entries.
func RefusePendingRemoval(ctx context.Context, q *sqlc.Queries, path string) error {
	ops, err := q.ListOpenFileOpsUnordered(ctx)
	if err != nil {
		return fmt.Errorf("check unfinished file operations at %q: %w", path, err)
	}
	if len(ops) == 0 {
		return nil
	}
	names := []string{path}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		if resolved := filepath.Join(dir, filepath.Base(path)); resolved != path {
			names = append(names, resolved)
		}
	}
	for _, op := range ops {
		if removes(op) && sameEntry(names, op.Src) {
			return fmt.Errorf("%w: %q; migrate again once Telecine has finished it", ErrRemovalPending, path)
		}
		if undoable(op) && (sameEntry(names, op.Dst) || op.Kind == "move_dir" && below(names, op.Dst)) {
			return fmt.Errorf("%w: %q is the destination of an unfinished file operation; migrate again once Telecine has finished it", ErrRemovalPending, path)
		}
	}
	return nil
}

// removes reports a committed removal or retirement of the file at src
// that has not run yet: the journal deletes that file once it finishes or
// replays it. A retirement in place (src = dst) moved the old file aside
// before its commit and only ever removes it from there: the file at src
// now is its keeper.
func removes(op sqlc.FileOp) bool {
	switch op.Kind {
	case "retire", "remove", "remove_source":
		return op.Status == "applied" && (op.Kind != "retire" || op.Src != op.Dst)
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
