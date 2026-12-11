package fsjournal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func (j *Journal) applyNonDestructive(ctx context.Context, o *op) (Identity, error) {
	fsys := j.fs
	if err := mkdirAllSynced(fsys, filepath.Dir(o.dst)); err != nil {
		return Identity{}, err
	}
	var id Identity
	switch o.kind {
	case KindPlace:
		linked := false
		if o.mode == PlaceLink {
			err := fsys.Link(o.src, o.dst)
			switch {
			case err == nil:
				linked = true
			case errors.Is(err, fs.ErrExist):
				return Identity{}, fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
			case !isEXDEV(err):
				return Identity{}, err
			}
		}
		if linked {
			info, err := fsys.Lstat(o.dst)
			if err != nil {
				return Identity{}, err
			}
			if !o.srcID.sameInode(fsys, info) || statIdentity(fsys, info) != (Identity{Size: o.srcID.Size, ModTimeUnix: o.srcID.ModTimeUnix, SysID: o.srcID.SysID}) {
				_ = fsys.Remove(o.dst)
				return Identity{}, fmt.Errorf("source %q changed after it was recorded", o.src)
			}
			id = o.srcID
		} else {
			var err error
			if id, err = copyAtomic(ctx, fsys, o.src, o.dst, o.srcID); err != nil {
				return Identity{}, err
			}
		}
		return id, syncDirs(fsys, filepath.Dir(o.dst))

	case KindRename, KindMoveDir:
		var err error
		if o.kind == KindRename {
			err = renameNoReplaceOrLink(fsys, o.src, o.dst)
		} else {
			err = fsys.RenameNoReplace(o.src, o.dst)
			if isEXDEV(err) {
				err = fmt.Errorf("directory move crosses filesystems: %w", err)
			}
		}
		if errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
		}
		if err != nil {
			return Identity{}, err
		}
		info, err := fsys.Lstat(o.dst)
		if err != nil {
			return Identity{}, err
		}
		if !o.srcID.sameInode(fsys, info) {
			return Identity{}, fmt.Errorf("%q is not the renamed entry", o.dst)
		}
		// The new entry must be durable before the old one may disappear.
		return statIdentity(fsys, info), syncDirs(fsys, filepath.Dir(o.dst), filepath.Dir(o.src))
	}
	return Identity{}, fmt.Errorf("%s is not a non-destructive op", o.kind)
}

// stash moves a library file that the group replaces in place into its hold,
// so the new file can be published without replacing anything.
func (j *Journal) stash(ctx context.Context, o *op) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fsys := j.fs
	info, err := fsys.Lstat(o.src)
	if err != nil {
		return err
	}
	if !o.srcID.sameInode(fsys, info) || info.Size() != o.srcID.Size {
		return fmt.Errorf("%q changed after it was recorded", o.src)
	}
	if err := j.makeHoldDir(o.hold); err != nil {
		return err
	}
	if err := renameNoReplaceOrLink(fsys, o.src, o.hold); err != nil {
		return fmt.Errorf("hold %q: %w", o.src, err)
	}
	return syncDirs(fsys, filepath.Dir(o.hold), filepath.Dir(o.src))
}

func (j *Journal) makeHoldDir(hold string) error {
	dir := filepath.Dir(hold)
	err := j.fs.Mkdir(dir, 0o700)
	if errors.Is(err, fs.ErrExist) {
		info, lerr := j.fs.Lstat(dir)
		if lerr != nil {
			return lerr
		}
		if !info.IsDir() {
			return fmt.Errorf("hold %q is not a directory", dir)
		}
		return nil
	}
	if err != nil {
		return err
	}
	// The hold must be durable before a file moves into it.
	return syncDirs(j.fs, filepath.Dir(dir))
}

// removeHoldDir removes an empty hold directory; a non-empty one is kept.
func (j *Journal) removeHoldDir(hold string) error {
	dir := filepath.Dir(hold)
	entries, err := j.fs.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || len(entries) != 0 {
		return err
	}
	if err := j.fs.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// applyDestructive removes the file of a committed retire, remove_source or
// remove op. Unless ctx ended, an error means the file was kept.
func (j *Journal) applyDestructive(ctx context.Context, o *op) error {
	fsys := j.fs
	parent := filepath.Dir(o.src)
	heldInfo, held, err := exists(fsys, o.hold)
	if err != nil {
		return err
	}
	if !held {
		if o.stash {
			// A stashed file only ever lives in the hold.
			return j.cleanHold(o)
		}
		info, atSrc, err := exists(fsys, o.src)
		if err != nil {
			return err
		}
		if !atSrc {
			return j.cleanHold(o)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%q is not a regular file", o.src)
		}
		if err := j.makeHoldDir(o.hold); err != nil {
			return err
		}
		if err := renameNoReplaceOrLink(fsys, o.src, o.hold); err != nil {
			return err
		}
		if heldInfo, err = fsys.Lstat(o.hold); err != nil {
			return err
		}
	}

	matched, err := o.srcID.matchesFile(ctx, fsys, o.hold, heldInfo)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err != nil || !matched {
		return j.restore(o, errors.Join(errors.New("file changed since it was recorded"), err))
	}
	if o.kind != KindRemove {
		if err := j.verifyKeeper(ctx, o); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return j.restore(o, err)
		}
	}
	if err := fsys.Remove(o.hold); err != nil {
		return j.restore(o, err)
	}
	if err := j.removeHoldDir(o.hold); err != nil {
		return err
	}
	if err := syncDirs(fsys, parent); err != nil {
		return err
	}
	return nil
}

func (j *Journal) cleanHold(o *op) error {
	if err := j.removeHoldDir(o.hold); err != nil {
		return err
	}
	return syncDirs(j.fs, filepath.Dir(o.src))
}

// verifyKeeper proves the superseding file exists with the identity recorded
// at commit and that its directory entry is durable.
func (j *Journal) verifyKeeper(ctx context.Context, o *op) error {
	if o.dstID.ContentHash == "" {
		return fmt.Errorf("no recorded identity for keeper %q", o.dst)
	}
	info, err := j.fs.Lstat(o.dst)
	if err != nil {
		return fmt.Errorf("keeper %q unavailable: %v", o.dst, err)
	}
	ok, err := o.dstID.matchesFile(ctx, j.fs, o.dst, info)
	if err != nil {
		return fmt.Errorf("verify keeper %q: %v", o.dst, err)
	}
	if !ok {
		return fmt.Errorf("keeper %q no longer matches the committed file", o.dst)
	}
	return syncDirs(j.fs, filepath.Dir(o.dst))
}

// restore puts a held file back at its original path and returns cause
// joined with anything that went wrong. If that path is taken the file stays
// in the hold.
func (j *Journal) restore(o *op, cause error) error {
	var errs []error
	if cause != nil {
		errs = append(errs, cause)
	}
	if _, taken, err := exists(j.fs, o.src); err != nil || taken {
		errs = append(errs, fmt.Errorf("%q is occupied; kept at %q", o.src, o.hold), err)
	} else if err := renameNoReplaceOrLink(j.fs, o.hold, o.src); err != nil {
		errs = append(errs, fmt.Errorf("kept at %q: %w", o.hold, err))
	} else {
		errs = append(errs, j.removeHoldDir(o.hold), syncDirs(j.fs, filepath.Dir(o.src)))
	}
	return errors.Join(errs...)
}

// undo reverses one non-destructive op of a group that never committed.
// Unless ctx ended, an error means something was left in place.
// stashed is the retire op that moves the file previously at o.dst aside.
func (j *Journal) undo(ctx context.Context, o, stashed *op) error {
	fsys := j.fs
	switch o.kind {
	case KindPlace:
		if err := fsys.Remove(tempPathFor(o.dst)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		info, ok, err := exists(fsys, o.dst)
		if err != nil || !ok {
			return err
		}
		ours := o.srcID.sameInode(fsys, info)
		if !ours {
			ours, err = o.srcID.sameContent(ctx, fsys, o.dst, info)
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if err != nil {
				return err
			}
		}
		if !ours {
			if stashed != nil && stashed.srcID.sameInode(fsys, info) {
				// The replaced file was never moved aside, so nothing was placed.
				return nil
			}
			return fmt.Errorf("%q holds a file the journal did not write", o.dst)
		}
		if err := fsys.Remove(o.dst); err != nil {
			return err
		}
		return syncDirs(fsys, filepath.Dir(o.dst))

	case KindRename, KindMoveDir:
		dstInfo, atDst, err := exists(fsys, o.dst)
		if err != nil {
			return err
		}
		srcInfo, atSrc, err := exists(fsys, o.src)
		if err != nil {
			return err
		}
		if !atDst || !o.srcID.sameInode(fsys, dstInfo) {
			if atSrc {
				return nil
			}
			return fmt.Errorf("%q is missing and %q is not the renamed entry", o.src, o.dst)
		}
		if atSrc {
			if o.kind == KindRename && o.srcID.sameInode(fsys, srcInfo) {
				if err := fsys.Remove(o.dst); err != nil {
					return err
				}
				return syncDirs(fsys, filepath.Dir(o.dst))
			}
			return fmt.Errorf("%q is occupied; renamed entry kept at %q", o.src, o.dst)
		}
		if o.kind == KindRename {
			err = renameNoReplaceOrLink(fsys, o.dst, o.src)
		} else {
			err = fsys.RenameNoReplace(o.dst, o.src)
		}
		if err != nil {
			return err
		}
		return syncDirs(fsys, filepath.Dir(o.src), filepath.Dir(o.dst))
	}
	return fmt.Errorf("%s cannot be undone", o.kind)
}

// unstash returns a held library file to its path when the group that
// replaced it never committed.
func (j *Journal) unstash(o *op) error {
	_, held, err := exists(j.fs, o.hold)
	if err != nil {
		return err
	}
	if held {
		return j.restore(o, nil)
	}
	return j.cleanHold(o)
}

func (j *Journal) finish(ctx context.Context, o *op, st status) error {
	err := j.withTx(ctx, func(q *sqlc.Queries) error {
		return q.FinishFileOp(ctx, sqlc.FinishFileOpParams{
			Status:     string(st),
			FinishedAt: sql.NullString{String: j.now(), Valid: true},
			ID:         o.id,
		})
	})
	if err != nil {
		return fmt.Errorf("mark %s op %d %s: %w", o.kind, o.seq, st, err)
	}
	o.status = st
	return nil
}

// keep records err as a kept-file problem, unless ctx ended, in which case
// the caller stops and the op stays open for the next recovery.
func (r *Report) keep(ctx context.Context, groupID string, o *op, path string, err error) error {
	if err == nil {
		return nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	r.Problems = append(r.Problems, Problem{GroupID: groupID, Seq: o.seq, Kind: o.kind, Path: path, Reason: err.Error()})
	return nil
}

// rollForward completes a committed group.
func (j *Journal) rollForward(ctx context.Context, groupID string, ops []*op, report *Report) error {
	for _, o := range ops {
		if o.status != statusApplied {
			continue
		}
		result := statusDone
		if o.kind.destructive() {
			if err := j.applyDestructive(ctx, o); err != nil {
				if kerr := report.keep(ctx, groupID, o, o.src, err); kerr != nil {
					return kerr
				}
				result = statusAborted
			}
		}
		if err := j.finish(ctx, o, result); err != nil {
			return err
		}
	}
	return nil
}

// rollBack reverses a group that never committed. Sources are untouched by
// construction; only what the group published is removed.
func (j *Journal) rollBack(ctx context.Context, groupID string, ops []*op, report *Report) error {
	for i := len(ops) - 1; i >= 0; i-- {
		o := ops[i]
		if o.status != statusIntent || o.kind.destructive() {
			continue
		}
		var stashed *op
		for _, other := range ops {
			if other.stash && other.src == o.dst {
				stashed = other
			}
		}
		if err := report.keep(ctx, groupID, o, o.dst, j.undo(ctx, o, stashed)); err != nil {
			return err
		}
	}
	for _, o := range ops {
		if o.status == statusIntent && o.stash {
			if err := report.keep(ctx, groupID, o, o.src, j.unstash(o)); err != nil {
				return err
			}
		}
	}
	for _, o := range ops {
		if o.status != statusIntent {
			continue
		}
		if err := j.finish(ctx, o, statusAborted); err != nil {
			return err
		}
	}
	return nil
}

// syncDirs flushes each distinct directory in order.
func syncDirs(fsys FS, dirs ...string) error {
	seen := make(map[string]struct{}, len(dirs))
	for _, d := range dirs {
		d = filepath.Clean(d)
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		if err := fsys.SyncDir(d); err != nil {
			return fmt.Errorf("flush directory %q: %w", d, err)
		}
	}
	return nil
}

func isEXDEV(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
