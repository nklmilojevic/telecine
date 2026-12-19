package fsjournal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrPending means a group could not be completed. Its ops stay open and the
// next Begin for the same media or the next Recover retries them.
var ErrPending = errors.New("file operations left pending")

// refusal is an outcome the journal will not proceed past: the file is kept,
// the op is closed as aborted and the reason is reported. Every other
// failure leaves the op open to be retried.
type refusal struct{ err error }

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

func refuse(format string, args ...any) error {
	return &refusal{err: fmt.Errorf(format, args...)}
}

func isRefusal(err error) bool {
	var r *refusal
	return errors.As(err, &r)
}

func pending(err error) error {
	return fmt.Errorf("%w: %w", ErrPending, err)
}

func sameEntry(fsys pathFS, a, b fs.FileInfo) bool {
	id := fsys.SysID(a)
	return id != "" && id == fsys.SysID(b)
}

// applyNonDestructive performs one non-destructive op. It is resumable: an
// op whose result is already on disk is verified and its directories synced.
func (j *Journal) applyNonDestructive(ctx context.Context, o *op) (Identity, error) {
	fsys := j.fs
	root, err := j.rootOf(o.dst)
	if err != nil {
		return Identity{}, err
	}
	// Every parent the group makes has a make_dir op before this one; a
	// parent missing now was removed by someone else and is not recreated.
	if err := dirsSynced(fsys, root, filepath.Dir(o.dst), false, nil); err != nil {
		return Identity{}, err
	}
	dstInfo, atDst, err := exists(fsys, o.dst)
	if err != nil {
		return Identity{}, err
	}
	switch o.kind {
	case KindPlace:
		if atDst {
			// Resume only from this op's own output: its recorded copy, or in
			// link mode a link of its source. A copy is never a hard link.
			var id Identity
			switch {
			case o.dstID.sameInode(fsys, dstInfo):
				id = o.dstID
			case !o.mode.copies() && o.srcID.sameInode(fsys, dstInfo):
				id = o.srcID
			default:
				return Identity{}, fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
			}
			ok, err := id.matches(ctx, fsys, o.dst, dstInfo)
			if err != nil {
				return Identity{}, err
			}
			if !ok {
				return Identity{}, fmt.Errorf("%q changed after it was placed", o.dst)
			}
			if err := syncFile(fsys, o.dst, dstInfo); err != nil {
				return Identity{}, err
			}
			return id, syncDirs(fsys, filepath.Dir(o.dst))
		}
		meta := copyFresh
		if o.mode&PreserveMeta != 0 {
			meta = copyPreserve
		}
		if !o.mode.copies() {
			err := fsys.Link(o.src, o.dst)
			switch {
			case err == nil:
				info, err := fsys.Lstat(o.dst)
				if err != nil {
					return Identity{}, err
				}
				// A link is checked by stat: the identity was recorded by stat
				// (§7 tiered identity), and a keeper's content is verified in
				// full before anything it supersedes is removed.
				if !o.srcID.statMatches(fsys, info) {
					_ = fsys.Remove(o.dst)
					return Identity{}, fmt.Errorf("source %q changed after it was recorded", o.src)
				}
				// A link shares the source's data, which may never have been synced.
				if err := syncFile(fsys, o.dst, info); err != nil {
					return Identity{}, err
				}
				return o.srcID, syncDirs(fsys, filepath.Dir(o.dst))
			case errors.Is(err, fs.ErrExist):
				return Identity{}, fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
			case linkUnsupported(err):
				// On one filesystem a link, or the rename of a move, would
				// have kept the source's mode; the copy must not be more
				// readable.
				if meta == copyFresh {
					meta = copyNoBroader
				}
			case !isEXDEV(err):
				return Identity{}, err
			}
		}
		if o.beforeCopy != nil {
			if err := o.beforeCopy(ctx, o.srcID.Size); err != nil {
				return Identity{}, fmt.Errorf("copy %q: %w", o.src, err)
			}
		}
		id, err := copyAtomic(ctx, fsys, o.src, o.dst, opTempPath(o.dst, o.id), o.srcID, meta, nil, func(staged Identity, _, _ File) error {
			o.dstID = staged
			return j.recordDstIdentity(ctx, o)
		})
		if err != nil {
			return Identity{}, err
		}
		return id, syncDirs(fsys, filepath.Dir(o.dst))

	case KindMakeDir:
		if atDst {
			if !dstInfo.IsDir() || !o.dstID.sameInode(fsys, dstInfo) {
				return Identity{}, fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
			}
			// A retry of a publish whose mode or flush did not finish.
			return j.finishMakeDir(ctx, o)
		}
		// The directory is made under a name of this op's own and recorded
		// before it is published, so a rollback only ever removes a
		// directory it can prove the group made.
		stage := opTempPath(o.dst, o.id)
		info, staged, err := exists(fsys, stage)
		if err != nil {
			return Identity{}, err
		}
		if staged && (!info.IsDir() || o.dstID.isZero() || !o.dstID.sameInode(fsys, info)) {
			// Only a recorded identity proves this op made what is there.
			return Identity{}, refuse("%q is not the directory this op staged", stage)
		}
		if !staged {
			if err := fsys.Mkdir(stage, 0o750); err != nil {
				return Identity{}, err
			}
			if info, err = fsys.Lstat(stage); err != nil {
				return Identity{}, err
			}
			o.dstID = statIdentity(fsys, info)
			if err := j.recordDstIdentity(ctx, o); err != nil {
				o.dstID = Identity{}
				if now, lerr := fsys.Lstat(stage); lerr == nil && sameEntry(fsys, info, now) {
					_ = fsys.RemoveDir(stage)
				}
				return Identity{}, err
			}
		}
		err = fsys.RenameNoReplace(stage, o.dst)
		if errors.Is(err, errors.ErrUnsupported) {
			// A plain rename would replace an empty directory another
			// process made at the name since it was checked. The directory
			// is made at its path instead and recorded after: a crash in
			// between leaves an empty directory that rollback cannot prove
			// is the op's, so it is kept and reported, never removed.
			if err := fsys.RemoveDir(stage); err != nil {
				return Identity{}, err
			}
			if err = fsys.Mkdir(o.dst, 0o750); err == nil {
				if info, err = fsys.Lstat(o.dst); err == nil {
					o.dstID = statIdentity(fsys, info)
					err = j.recordDstIdentity(ctx, o)
				}
			}
		}
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				err = fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
			}
			return Identity{}, err
		}
		return j.finishMakeDir(ctx, o)

	case KindRename, KindMoveDir:
		srcInfo, atSrc, err := exists(fsys, o.src)
		if err != nil {
			return Identity{}, err
		}
		alias, err := o.caseAlias(fsys, srcInfo, dstInfo)
		if err != nil {
			return Identity{}, err
		}
		if alias == aliasAtSrc {
			if !o.srcID.sameInode(fsys, srcInfo) {
				return Identity{}, fmt.Errorf("%q changed after it was recorded", o.src)
			}
			if err := renameCase(fsys, o.src, o.dst); err != nil {
				return Identity{}, err
			}
			if dstInfo, err = fsys.Lstat(o.dst); err != nil {
				return Identity{}, err
			}
		}
		if alias != notAliased {
			// One entry under either spelling: it must be the recorded one,
			// and it gets the same checks and flushes as any rename below.
			if !o.srcID.sameInode(fsys, dstInfo) || dstInfo.IsDir() != (o.kind == KindMoveDir) {
				return Identity{}, fmt.Errorf("%q is not the renamed entry", o.dst)
			}
		} else if !atDst || !o.srcID.sameInode(fsys, dstInfo) {
			if atDst {
				return Identity{}, fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
			}
			if !atSrc || !o.srcID.sameInode(fsys, srcInfo) || srcInfo.IsDir() != (o.kind == KindMoveDir) {
				return Identity{}, fmt.Errorf("%q changed after it was recorded", o.src)
			}
			if o.kind == KindRename {
				err = renameNoReplaceOrLink(fsys, o.src, o.dst)
			} else if err = fsys.RenameNoReplace(o.src, o.dst); isEXDEV(err) {
				err = fmt.Errorf("directory move crosses filesystems: %w", err)
			}
			if errors.Is(err, fs.ErrExist) {
				err = fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
			}
			if err != nil {
				return Identity{}, err
			}
			if dstInfo, err = fsys.Lstat(o.dst); err != nil {
				return Identity{}, err
			}
			if !o.srcID.sameInode(fsys, dstInfo) {
				return Identity{}, fmt.Errorf("%q is not the renamed entry", o.dst)
			}
		} else if atSrc && o.kind == KindRename && o.srcID.sameInode(fsys, srcInfo) {
			// A link-fallback rename stopped between its link and unlink.
			if err := syncDirs(fsys, filepath.Dir(o.dst)); err != nil {
				return Identity{}, err
			}
			if err := fsys.Remove(o.src); err != nil {
				return Identity{}, err
			}
		}
		if o.kind == KindRename && o.srcID.ContentHash != "" {
			// A renamed keeper must still hold the bytes pinned at Intend.
			ok, err := o.srcID.matchesFile(ctx, fsys, o.dst, dstInfo)
			if err != nil {
				return Identity{}, err
			}
			if !ok {
				return Identity{}, fmt.Errorf("%q changed after it was recorded", o.src)
			}
		}
		if o.kind == KindRename {
			// Rename flushes names, not the file's data.
			if err := syncFile(fsys, o.dst, dstInfo); err != nil {
				return Identity{}, err
			}
		} else if err := syncTree(ctx, fsys, o.dst); err != nil {
			// Nor does a directory move flush what the directory holds.
			return Identity{}, err
		}
		id := statIdentity(fsys, dstInfo)
		id.ContentHash = o.srcID.ContentHash
		// The new entry must be durable before the old one may disappear.
		return id, syncDirs(fsys, filepath.Dir(o.dst), filepath.Dir(o.src))
	}
	return Identity{}, fmt.Errorf("%s is not a non-destructive op", o.kind)
}

type caseAliasState uint8

const (
	// notAliased: src and dst are separate names, as on any case-sensitive
	// filesystem.
	notAliased caseAliasState = iota
	// aliasAtSrc: one entry answers to both names and is still spelled as src.
	aliasAtSrc
	// aliasAtDst: one entry answers to both names and is spelled as dst.
	aliasAtDst
)

// caseOnly reports whether the op renames an entry within its directory to a
// name that differs only in letter case.
func (o *op) caseOnly() bool {
	if o.kind != KindRename && o.kind != KindMoveDir || filepath.Dir(o.src) != filepath.Dir(o.dst) {
		return false
	}
	from, to := filepath.Base(o.src), filepath.Base(o.dst)
	return from != to && strings.EqualFold(from, to)
}

// caseAlias tells whether a case-only rename runs on a case-insensitive
// filesystem, where src and dst are one entry, and which spelling the
// directory holds. Only the directory listing can tell the two names apart.
func (o *op) caseAlias(fsys pathFS, srcInfo, dstInfo fs.FileInfo) (caseAliasState, error) {
	if !o.caseOnly() || srcInfo == nil || dstInfo == nil || !sameEntry(fsys, srcInfo, dstInfo) {
		return notAliased, nil
	}
	entries, err := fsys.ReadDir(filepath.Dir(o.src))
	if err != nil {
		return notAliased, err
	}
	var atSrc, atDst bool
	for _, e := range entries {
		atSrc = atSrc || e.Name() == filepath.Base(o.src)
		atDst = atDst || e.Name() == filepath.Base(o.dst)
	}
	switch {
	case atSrc && atDst:
		return notAliased, nil
	case atSrc:
		return aliasAtSrc, nil
	case atDst:
		return aliasAtDst, nil
	}
	return notAliased, refuse("%q is spelled neither %q nor %q", o.src, filepath.Base(o.src), filepath.Base(o.dst))
}

// finishMakeDir checks that the published directory of a make_dir op is
// the one it staged, gives it its mode and records it, then flushes its
// entry. It is the end of a first publish and of a retry alike.
func (j *Journal) finishMakeDir(ctx context.Context, o *op) (Identity, error) {
	fsys := j.fs
	info, err := fsys.Lstat(o.dst)
	if err != nil {
		return Identity{}, err
	}
	if !info.IsDir() || !o.dstID.sameInode(fsys, info) {
		return Identity{}, fmt.Errorf("%q is not the directory this op staged", o.dst)
	}
	if o.dirMode != nil {
		if err := fsys.ChmodDir(o.dst, *o.dirMode); err != nil {
			return Identity{}, err
		}
		if info, err = fsys.Lstat(o.dst); err != nil {
			return Identity{}, err
		}
		if !o.dstID.sameInode(fsys, info) {
			return Identity{}, fmt.Errorf("%q is not the directory this op staged", o.dst)
		}
	}
	o.dstID = statIdentity(fsys, info)
	if err := j.recordDstIdentity(ctx, o); err != nil {
		return Identity{}, err
	}
	return o.dstID, syncDirs(fsys, filepath.Dir(o.dst))
}

// renameCase renames an entry to another spelling of its name on a
// case-insensitive filesystem, without replacing where the filesystem
// allows it. Where it refuses a no-replace rename onto the entry itself,
// both spellings still name that one entry, so a replacing rename cannot
// replace any other.
func renameCase(fsys pathFS, from, to string) error {
	if r, ok := fsys.(*rootedFS); ok {
		return r.renameCase(from, to)
	}
	err := fsys.RenameNoReplace(from, to)
	if !errors.Is(err, fs.ErrExist) && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	a, aerr := fsys.Lstat(from)
	b, berr := fsys.Lstat(to)
	if aerr != nil || berr != nil || !sameEntry(fsys, a, b) {
		return err
	}
	return fsys.Rename(from, to)
}

// recordDstIdentity durably records the identity of a copy before it is
// published, so rollback can tell the group's copy from any other file.
func (j *Journal) recordDstIdentity(ctx context.Context, o *op) error {
	return j.withTx(ctx, func(q *sqlc.Queries) error {
		n, err := q.SetFileOpDstIdentity(ctx, sqlc.SetFileOpDstIdentityParams{DstIdentity: o.dstID.encode(), ID: o.id})
		if err == nil && n != 1 {
			err = fmt.Errorf("stage copy for %q: %s op %d is no longer an intent", o.dst, o.kind, o.seq)
		}
		return err
	})
}

// stash moves a library file that the group replaces in place into its hold,
// so the new file can be published without replacing anything. It is
// resumable.
func (j *Journal) stash(ctx context.Context, o *op) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fsys := j.fs
	holdInfo, held, err := exists(fsys, o.hold)
	if err != nil {
		return err
	}
	srcInfo, atSrc, err := exists(fsys, o.src)
	if err != nil {
		return err
	}
	if held && o.srcID.sameInode(fsys, holdInfo) {
		if atSrc && sameEntry(fsys, srcInfo, holdInfo) {
			// A link-fallback rename stopped between its link and unlink.
			if err := syncDirs(fsys, filepath.Dir(o.hold)); err != nil {
				return err
			}
			if err := fsys.Remove(o.src); err != nil {
				return err
			}
		}
		return syncDirs(fsys, filepath.Dir(o.hold), filepath.Dir(o.src))
	}
	if !atSrc || !o.srcID.sameInode(fsys, srcInfo) || srcInfo.Size() != o.srcID.Size {
		return fmt.Errorf("%q changed after it was recorded", o.src)
	}
	if err := j.makeHoldDir(o.hold); err != nil {
		return err
	}
	// Rollback puts a stashed file back with a no-replace rename or a link,
	// so the stash needs one of them too: a plain rename into the hold
	// could not be undone.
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
			return refuse("hold %q is not a directory", dir)
		}
		return nil
	}
	if err != nil {
		return err
	}
	// The hold must be durable before a file moves into it.
	return syncDirs(j.fs, filepath.Dir(dir))
}

// moveIntoHold moves the file of a committed removal at src into its hold
// without replacing anything. Where the filesystem has neither a no-replace
// rename nor hard links, a plain rename is used: the hold is the journal's
// own private directory, the name in it is free, and a committed removal
// never moves the file back.
func (j *Journal) moveIntoHold(src, hold string) error {
	err := renameNoReplaceOrLink(j.fs, src, hold)
	if err == nil || !linkUnsupported(err) {
		return err
	}
	if _, taken, lerr := exists(j.fs, hold); lerr != nil || taken {
		return errors.Join(err, lerr)
	}
	return j.fs.Rename(src, hold)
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
	if err := j.fs.RemoveDir(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (j *Journal) cleanHold(o *op) error {
	if err := j.removeHoldDir(o.hold); err != nil {
		return err
	}
	return syncNearest(j.fs, filepath.Dir(o.src))
}

// applyDestructive removes the file of a committed retire, remove_source or
// remove op: it moves the file into the op's hold, verifies it there and
// verifies the keeper, then unlinks it. A refusal means the file was kept;
// any other error leaves the op to be retried, and a retry finds the file in
// the hold or already gone.
func (j *Journal) applyDestructive(ctx context.Context, o *op) error {
	if o.kind == KindRemoveDir {
		return j.removeDir(o)
	}
	fsys := j.fs
	parent := filepath.Dir(o.src)
	heldInfo, held, err := exists(fsys, o.hold)
	if err != nil {
		return err
	}
	srcInfo, atSrc, err := exists(fsys, o.src)
	if err != nil {
		return err
	}
	if !held {
		if o.stash || !atSrc {
			// A stashed file only ever lives in the hold; otherwise it is gone.
			if o.recycle != "" {
				if err := j.reachedBin(ctx, o); err != nil {
					return err
				}
			}
			return j.cleanHold(o)
		}
		if o.recycle != "" && !o.srcID.statMatches(fsys, srcInfo) {
			// The file may have reached the bin before its hold was cleaned
			// up, and its path been taken since; what is there now is not
			// the op's to move. The inode number alone does not tell: a
			// copy across filesystems unlinks the held file, and a new file
			// at the path can be given the freed number. A crash can undo
			// the move into the hold after the copy was published, so a
			// file that still matches by stat is the op's own.
			if err := j.reachedBin(ctx, o); err == nil {
				return j.cleanHold(o)
			} else if !isRefusal(err) {
				return err
			}
		}
		if !srcInfo.Mode().IsRegular() {
			return refuse("%q is not a regular file", o.src)
		}
		if err := j.makeHoldDir(o.hold); err != nil {
			return err
		}
		if err := j.moveIntoHold(o.src, o.hold); err != nil {
			return err
		}
		if heldInfo, err = fsys.Lstat(o.hold); err != nil {
			return err
		}
		if srcInfo, atSrc, err = exists(fsys, o.src); err != nil {
			return err
		}
	}

	matched, err := o.srcID.matches(ctx, fsys, o.hold, heldInfo)
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if err != nil || !matched {
		return j.keep(o, &refusal{err: errors.Join(errors.New("file changed since it was recorded"), err)})
	}
	if o.kind != KindRemove {
		if err := j.verifyKeeper(ctx, o); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if isRefusal(err) {
				return j.keep(o, err)
			}
			return err
		}
	}
	if o.kind == KindRemoveSource && o.srcID.ContentHash == "" && (o.dstID.SysID == "" || o.dstID.SysID != o.srcID.SysID) {
		// The source was pinned by stat only and its keeper is a copy: a
		// rewrite in place that restored size and mtime would pass. The
		// held bytes must be the ones copied before the only other copy of
		// newer bytes is unlinked.
		ok, err := o.dstID.sameContent(ctx, fsys, o.hold, heldInfo)
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if errors.Is(err, fs.ErrPermission) {
			// Unreadable until someone repairs it: it cannot be proven safe.
			return j.keep(o, refuse("%q cannot be read to check it against %q: %v", o.src, o.dst, err))
		}
		if err != nil {
			return err
		}
		if !ok {
			return j.keep(o, refuse("%q no longer holds the bytes copied to %q", o.src, o.dst))
		}
	}
	if atSrc && !o.stash && sameEntry(fsys, srcInfo, heldInfo) {
		// A link-fallback move into the hold stopped before its unlink; the
		// public name is the verified file too.
		if err := fsys.Remove(o.src); err != nil {
			return err
		}
	}
	if err := j.dispose(ctx, o, heldInfo); err != nil {
		if isRefusal(err) {
			return j.restore(o, err)
		}
		return err
	}
	if err := j.removeHoldDir(o.hold); err != nil {
		return err
	}
	return syncDirs(fsys, parent)
}

// dispose deletes the verified held file, or moves it to its recycle
// target. Across filesystems the file is copied, and the held one is
// removed only once the copy is durable.
func (j *Journal) dispose(ctx context.Context, o *op, held fs.FileInfo) error {
	fsys := j.fs
	if o.recycle == "" {
		return fsys.Remove(o.hold)
	}
	root, err := j.rootOf(o.recycle)
	if err != nil {
		return err
	}
	if err := dirsSynced(fsys, root, filepath.Dir(o.recycle), true, binDirMode); err != nil {
		return err
	}
	for tries := 0; ; tries++ {
		err = j.publishRecycled(ctx, o, held)
		if !errors.Is(err, errRecycleTargetTaken) || tries == maxRecycleTargets {
			break
		}
		// Another file took the name after it was chosen: the file goes
		// to a fresh one rather than back into the library.
		if err = j.retargetRecycle(ctx, o); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	return j.finishRecycled(o, held)
}

// binDirMode is the mode of a directory a recycle makes in the bin. Only
// the service may enter it: neither the group the bin gives it nor others
// were granted the source folder by the ancestors that guarded it.
func binDirMode(string) fs.FileMode { return 0o700 }

// errRecycleTargetTaken means a file the op did not put there occupies its
// recycle target.
var errRecycleTargetTaken = errors.New("recycle bin entry is taken by another file")

// maxRecycleTargets bounds the fresh names a recycle tries after its
// target was taken.
const maxRecycleTargets = 100

// retargetRecycle durably points the committed recycle op o at a free name
// next to its taken target.
func (j *Journal) retargetRecycle(ctx context.Context, o *op) error {
	// A copy staged for the old target is the op's to remove; once the
	// target changes nothing records it.
	if err := j.removeRecycleTemp(o); err != nil {
		return err
	}
	var target string
	if err := j.withTx(ctx, func(q *sqlc.Queries) error {
		// Chosen in the writer transaction that records it, so no other
		// group can reserve the same name in between.
		reserved, err := openRecycleTargets(ctx, q)
		if err != nil {
			return err
		}
		// The fresh name stamps the mirrored one, which shares the taken
		// target's folder and the source's name, not the taken target,
		// which may carry a stamp already.
		base := filepath.Join(filepath.Dir(o.recycle), filepath.Base(o.src))
		if target, err = j.freeRecycleName(base, func(name string) bool { return reserved[recycleKey(name)] }); err != nil {
			return err
		}
		n, err := q.SetFileOpRecycleTarget(ctx, sqlc.SetFileOpRecycleTargetParams{RecycleTo: target, ID: o.id})
		if err == nil && n != 1 {
			err = fmt.Errorf("recycle to %q: %s op %d is not committed", target, o.kind, o.seq)
		}
		return err
	}); err != nil {
		return err
	}
	o.recycle, o.recycleID, o.recycleTmp = target, Identity{}, ""
	return nil
}

// publishRecycled puts the held file of o at its recycle target: renamed,
// or copied across filesystems. A target that already holds the op's own
// earlier result is accepted.
func (j *Journal) publishRecycled(ctx context.Context, o *op, held fs.FileInfo) error {
	fsys := j.fs
	// An earlier attempt may have published the file already; a rename onto
	// it can still fail with EXDEV first, so look before staging a new copy.
	_, published, err := exists(fsys, o.recycle)
	if err != nil {
		return err
	}
	if published {
		err = fs.ErrExist
	} else {
		err = renameNoReplaceOrLink(fsys, o.hold, o.recycle)
	}
	if isEXDEV(err) {
		// A copy that a crash interrupted left its temp file behind.
		if err := j.removeRecycleTemp(o); err != nil {
			return err
		}
		tmp, ferr := j.freeRecycleTemp(o)
		if ferr != nil {
			return ferr
		}
		// The staging name is recorded before the file exists, so a
		// crash before its inode is recorded leaves a file recovery
		// knows it named.
		o.recycleID, o.recycleTmp = Identity{}, tmp
		if err := j.recordRecycleIdentity(ctx, o); err != nil {
			return err
		}
		_, err = copyAtomic(ctx, fsys, o.hold, o.recycle, tmp, o.srcID, copyPreserve, func(sysID string) error {
			// Recorded before any byte is written, so a retry can tell the
			// temp file this op made from one it did not.
			o.recycleID, o.recycleTmp = Identity{SysID: sysID}, tmp
			return j.recordRecycleIdentity(ctx, o)
		}, func(staged Identity, src, dst File) error {
			// The held file is unlinked once its copy is published, so the
			// copy must keep what the file had.
			if s, ok := src.(metaFile); ok {
				if d, ok := dst.(metaFile); ok {
					if err := verifyCopyAccess(s, d); err != nil {
						return refuse("recycle copy %q cannot keep the metadata of %q: %v", tmp, o.hold, err)
					}
				}
			}
			// A retry verifies the copy by reading it; one the service
			// cannot read with its final mode would keep the op open forever.
			f, err := fsys.Open(tmp)
			if errors.Is(err, fs.ErrPermission) {
				return refuse("recycle copy %q could not be read back: %v", tmp, err)
			}
			if err != nil {
				return fmt.Errorf("read back recycle copy %q: %w", tmp, err)
			}
			_ = f.Close()
			o.recycleID = staged
			return j.recordRecycleIdentity(ctx, o)
		})
		var open *sourceOpenError
		if errors.As(err, &open) && errors.Is(err, fs.ErrPermission) {
			// A held file the service cannot read can never be copied: it
			// is kept rather than retried until someone repairs it.
			err = refuse("held file %q cannot be read to copy it to %q: %v", o.hold, o.recycle, err)
		}
	}
	if errors.Is(err, fs.ErrExist) || errors.Is(err, ErrDestinationExists) {
		err = j.recycledBefore(ctx, o, held)
	}
	return err
}

// finishRecycled makes the recycled file of o durable in the bin and
// removes what is left in its hold.
func (j *Journal) finishRecycled(o *op, held fs.FileInfo) error {
	fsys := j.fs
	// A rename moves the name, not the data: the bytes of a file renamed
	// into the bin must be durable before the op can finish. A copy synced
	// its own.
	if info, inBin, err := exists(fsys, o.recycle); err != nil {
		return err
	} else if inBin && sameEntry(fsys, info, held) {
		if err := syncFile(fsys, o.recycle, info); err != nil {
			return err
		}
	}
	if err := syncDirs(fsys, filepath.Dir(o.recycle)); err != nil {
		return err
	}
	_, inHold, err := exists(fsys, o.hold)
	if err != nil {
		return err
	}
	if inHold {
		return fsys.Remove(o.hold)
	}
	// Renamed into the bin: the bin entry must be the held file itself.
	info, inBin, err := exists(fsys, o.recycle)
	if err != nil {
		return err
	}
	if !inBin || !sameEntry(fsys, info, held) {
		return refuse("held file %q is neither in its hold nor at %q", o.hold, o.recycle)
	}
	return nil
}

// reachedBin tells whether the file of a recycling op whose hold and source
// are both empty made it into the bin, and makes its bin entry durable. A
// rename into the bin keeps the recorded inode, size and modification time;
// a copy across filesystems must be the copy recorded before it was
// published, content included. Anything else at the target is not the
// recycled file.
func (j *Journal) reachedBin(ctx context.Context, o *op) error {
	fsys := j.fs
	info, ok, err := exists(fsys, o.recycle)
	if err != nil {
		return err
	}
	if !ok {
		return refuse("%q is neither in its hold nor at %q", o.src, o.recycle)
	}
	renamed := o.srcID.statMatches(fsys, info)
	same := renamed
	if !same && !o.recycleID.isZero() {
		if same, err = o.recycleID.matches(ctx, fsys, o.recycle, info); err != nil {
			return err
		}
	}
	if !same {
		return refuse("recycle bin entry %q is not the file recycled from %q", o.recycle, o.src)
	}
	if renamed {
		// The run that renamed it may have stopped before flushing its data.
		if err := syncFile(fsys, o.recycle, info); err != nil {
			return err
		}
	}
	return syncDirs(fsys, filepath.Dir(o.recycle))
}

// probeRecycle checks, before the commit, that the service can move a file
// into the recycle bin, and that a recycle which will have to copy its file
// across filesystems can do so: that the service can read the file and
// that a copy in the bin keeps its owner, group, ACL and extended
// attributes. A refusal or error then fails Apply and the group rolls back,
// rather than stranding the file after its catalog row is gone or its path
// taken by a replacement.
//
// The probe is a new empty file made beside the file and moved into the
// bin the way the recycle will move the file, so neither the file nor its
// bytes appear in the bin before the commit. A probe is only ever removed
// while it is empty, so an occupied probe name loses nothing; one a crash
// leaves beside the file has the temp suffix and is swept at startup.
func (j *Journal) probeRecycle(o *op) error {
	fsys := j.fs
	file := o.recycleSource()
	dir, err := j.recycleProbeDir(o)
	if err != nil || dir == "" {
		// With nothing of the bin there yet to probe, Finish checks.
		return err
	}
	if err := j.removeRecycleProbes(o, false); err != nil {
		return err
	}
	// The recycle flushes the bin directory its file enters, and a probe
	// is only ever made in a directory that can be flushed, so a rollback
	// need not flush one it cannot open.
	if err := syncDirs(fsys, dir); errors.Is(err, fs.ErrPermission) {
		return refuse("recycle bin directory %q cannot be flushed: %v", dir, err)
	} else if err != nil {
		return err
	}
	local := recycleProbePath(filepath.Dir(file), o)
	f, err := fsys.CreateExcl(local, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return errors.Join(err, j.removeRecycleProbes(o, false))
	}
	probe := recycleProbePath(dir, o)
	err = renameNoReplaceOrLink(fsys, local, probe)
	if err == nil {
		// One filesystem: the recycle is a rename, which keeps everything,
		// and then flushes the renamed file, which needs it opened.
		if err := j.removeRecycleProbes(o, false); err != nil {
			return err
		}
		// Flushed now as finishing will flush it: a failure fails Apply
		// rather than the commit's cleanup.
		info, err := fsys.Lstat(file)
		if err != nil {
			return err
		}
		err = syncFile(fsys, file, info)
		if errors.Is(err, fs.ErrPermission) {
			return refuse("%q cannot be read to flush it into the recycle bin: %v", file, err)
		}
		return err
	}
	if !isEXDEV(err) {
		// Any other failure would stop the recycle after the commit.
		return errors.Join(err, j.removeRecycleProbes(o, false))
	}
	if err := j.removeRecycleProbes(o, false); err != nil {
		return err
	}
	in, err := fsys.Open(file)
	if errors.Is(err, fs.ErrPermission) {
		return refuse("%q cannot be read to copy it into the recycle bin: %v", file, err)
	}
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := fsys.CreateExcl(probe, 0o600)
	if err != nil {
		return err
	}
	s, sok := in.(metaFile)
	d, dok := out.(metaFile)
	var verr error
	if sok && dok {
		carryMeta(s, d)
		if err := verifyCopyAccess(s, d); err != nil {
			verr = refuse("a copy of %q in the recycle bin cannot keep its metadata: %v", file, err)
		}
	}
	_ = out.Close()
	return errors.Join(verr, j.removeRecycleProbes(o, false))
}

// recycleSource is the file a recycling op moves into the bin before the
// commit: a stashed file already lives in its hold.
func (o *op) recycleSource() string {
	if o.stash {
		return o.hold
	}
	return o.src
}

func recycleProbePath(dir string, o *op) string {
	return tempPathFor(filepath.Join(dir, ".telecine-recycle-probe-"+strconv.FormatInt(o.id, 10)))
}

// recycleProbeDir is the directory probeRecycle moves its probe into: the
// deepest directory of the bin that exists, or "" when none of it does.
func (j *Journal) recycleProbeDir(o *op) (string, error) {
	root, err := j.rootOf(o.recycle)
	if err != nil {
		return "", err
	}
	for dir := filepath.Dir(o.recycle); ; dir = filepath.Dir(dir) {
		info, ok, err := exists(j.fs, dir)
		if err != nil {
			return "", err
		}
		if ok && info.IsDir() {
			return dir, nil
		}
		if dir == root || filepath.Dir(dir) == dir {
			return "", nil
		}
	}
}

// removeRecycleProbes removes the probes probeRecycle may have left for o
// beside its file and in the bin's existing directories, and makes the
// removals durable. The bin is not swept at startup, so a rollback must
// take its probe away. Only an empty regular file is removed: a probe
// never holds bytes, so whatever else has the name is left alone. A
// rollback also syncs the bin directory a probe enters even when no probe
// is left, since an earlier attempt may have removed the probe and then
// failed to sync it; startup sweeps one beside the file, which needs no
// such retry. It leaves every other directory alone: one the service may
// search but not open would hold the group open forever.
func (j *Journal) removeRecycleProbes(o *op, rollback bool) error {
	root, err := j.rootOf(o.recycle)
	if err != nil {
		return err
	}
	dirs := []string{filepath.Dir(o.recycleSource())}
	for dir := filepath.Dir(o.recycle); ; dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
		if dir == root || filepath.Dir(dir) == dir {
			break
		}
	}
	probed := ""
	if rollback {
		if probed, err = j.recycleProbeDir(o); err != nil {
			return err
		}
	}
	for i, dir := range dirs {
		probe := recycleProbePath(dir, o)
		info, ok, err := exists(j.fs, probe)
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return err
		}
		removed := false
		if ok && info.Mode().IsRegular() && info.Size() == 0 {
			if err := j.fs.Remove(probe); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			removed = true
		}
		if !removed && (!rollback || i == 0 || dir != probed) {
			continue
		}
		err = syncDirs(j.fs, dir)
		if !removed && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission)) {
			// probeRecycle makes no probe in a directory it cannot flush,
			// so one it cannot open now held none unless its mode changed
			// since; then an unflushed removal can at worst bring back an
			// empty probe after power loss, which holds no file. It must
			// not hold the rollback open.
			err = nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// recordRecycleIdentity durably records the copy a recycle is about to
// publish in the bin.
func (j *Journal) recordRecycleIdentity(ctx context.Context, o *op) error {
	return j.withTx(ctx, func(q *sqlc.Queries) error {
		rec := recycleCopy{Identity: o.recycleID, Staging: o.recycleTmp}
		n, err := q.SetFileOpRecycleIdentity(ctx, sqlc.SetFileOpRecycleIdentityParams{RecycleIdentity: rec.encode(), ID: o.id})
		if err == nil && n != 1 {
			err = fmt.Errorf("stage recycle copy at %q: %s op %d is not committed", o.recycle, o.kind, o.seq)
		}
		return err
	})
}

// recycledBefore accepts an occupied recycle target only as this op's own
// earlier result: the held file itself, or the copy it recorded before
// publishing it. The recorded identity is left as it is.
func (j *Journal) recycledBefore(ctx context.Context, o *op, held fs.FileInfo) error {
	fsys := j.fs
	info, err := fsys.Lstat(o.recycle)
	if err != nil {
		return err
	}
	if sameEntry(fsys, info, held) {
		return nil
	}
	if !o.recycleID.isZero() {
		same, err := o.recycleID.matches(ctx, fsys, o.recycle, info)
		if err != nil {
			return err
		}
		if same {
			// The copy is the op's; the held file, about to be unlinked,
			// must still hold the bytes copied.
			if o.recycleID.ContentHash == "" {
				return refuse("recycle copy %q has no recorded digest to check %q against", o.recycle, o.hold)
			}
			ok, err := o.recycleID.sameContent(ctx, fsys, o.hold, held)
			if errors.Is(err, fs.ErrPermission) {
				return refuse("held file %q cannot be read to check it against %q: %v", o.hold, o.recycle, err)
			}
			if err != nil {
				return err
			}
			if !ok {
				return refuse("held file %q no longer holds the bytes copied to %q", o.hold, o.recycle)
			}
			return nil
		}
	}
	return &refusal{err: fmt.Errorf("%w: %q", errRecycleTargetTaken, o.recycle)}
}

// removeTemp removes the temp file op o staged for path, if any.
func (j *Journal) removeTemp(o *op, path string) error {
	tmp := opTempPath(path, o.id)
	info, ok, err := exists(j.fs, tmp)
	if err != nil || !ok || !info.Mode().IsRegular() {
		// The name ends in TempFileSuffix and carries the op's row id: it
		// is reserved for the journal, and Recover sweeps every such file.
		// A copy a crash cut short has no recorded identity yet, and must
		// still go, or the directory the group made could not be undone.
		return err
	}
	if err := j.fs.Remove(tmp); err != nil {
		return err
	}
	return syncDirs(j.fs, filepath.Dir(tmp))
}

// removeRecycleTemp removes the temp file an interrupted recycle copy of
// op o left, once its recorded identity proves the op made it. A copy
// cut short before its inode was recorded wrote no byte yet: an empty file
// at the staging name it recorded holds nothing to keep. Anything else at
// that name is not the op's own and is left as it is. A stage it
// recorded that is gone already may be gone by a removal of its own whose
// flush failed: its folder is flushed again, so the stage cannot come
// back once nothing records it.
func (j *Journal) removeRecycleTemp(o *op) error {
	tmp := o.recycleTmp
	if tmp == "" {
		tmp = opTempPath(o.recycle, o.id)
	}
	info, ok, err := exists(j.fs, tmp)
	if err == nil && !ok && (o.recycleTmp != "" || !o.recycleID.isZero()) {
		return syncNearest(j.fs, filepath.Dir(tmp))
	}
	if err != nil || !ok || !info.Mode().IsRegular() {
		return err
	}
	named := o.recycleTmp != "" && o.recycleID.isZero() && info.Size() == 0
	if !named && !o.recycleID.sameInode(j.fs, info) {
		return nil
	}
	if err := j.fs.Remove(tmp); err != nil {
		return err
	}
	return syncDirs(j.fs, filepath.Dir(tmp))
}

// maxRecycleTemps bounds the staging names a recycle copy tries.
const maxRecycleTemps = 100

// freeRecycleTemp returns the first staging name for a recycle copy of op
// o that nothing occupies: the op's own name, then numbered ones, so a
// file the op cannot prove it made never blocks the recycle.
func (j *Journal) freeRecycleTemp(o *op) (string, error) {
	for n := range maxRecycleTemps {
		tmp := opTempPath(o.recycle, o.id)
		if n > 0 {
			tmp = tempPathFor(o.recycle + "." + strconv.FormatInt(o.id, 10) + "." + strconv.Itoa(n))
		}
		if _, ok, err := exists(j.fs, tmp); err != nil || !ok {
			return tmp, err
		}
	}
	return "", refuse("every staging name for a recycle copy to %q is taken", o.recycle)
}

// removeDir removes the directory of a committed remove_dir op if it is
// still the recorded directory and empty; otherwise it is kept.
func (j *Journal) removeDir(o *op) error {
	fsys := j.fs
	parent := filepath.Dir(o.src)
	if _, _, rel, err := locate(j.roots, o.src); err != nil {
		return err
	} else if rel == "." {
		// A root is configuration, and the journal reaches it only from
		// itself, never as an entry of its parent.
		return refuse("%q is a configured root", o.src)
	}
	info, ok, err := exists(fsys, o.src)
	if errors.Is(err, fs.ErrPermission) {
		// The parent cannot be opened, so the directory can be neither
		// inspected nor removed durably until someone repairs it.
		return refuse("cannot inspect %q: %v", o.src, err)
	}
	if err != nil {
		return err
	}
	if !ok {
		if _, ok, err := exists(fsys, parent); err != nil || !ok {
			return err
		}
		return syncDirs(fsys, parent)
	}
	if !info.IsDir() || !o.srcID.sameInode(fsys, info) {
		return refuse("%q is not the recorded directory", o.src)
	}
	// A removal the service could not flush would stay open for good.
	if err := fsys.SyncDir(parent); errors.Is(err, fs.ErrPermission) {
		return refuse("cannot flush %q to remove %q durably: %v", parent, o.src, err)
	} else if err != nil {
		return fmt.Errorf("flush directory %q: %w", parent, err)
	}
	// rmdir refuses a directory that holds anything, and needs no access
	// to the directory itself.
	if err := fsys.RemoveDir(o.src); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			return refuse("directory %q is not empty", o.src)
		}
		if errors.Is(err, syscall.ENOTDIR) {
			return refuse("%q is no longer a directory", o.src)
		}
		return err
	}
	return syncDirs(fsys, parent)
}

// verifyKeeper proves the superseding file exists with the identity recorded
// at commit, and that its data and directory entry are durable. A keeper
// that is another name of the removed file only needs to still be that
// inode, since removing one name cannot lose the data; any other keeper is
// read in full and must match its recorded digest.
func (j *Journal) verifyKeeper(ctx context.Context, o *op) error {
	if o.kind == KindRemoveSource && !o.keepsSourceBytes() {
		return refuse("keeper %q does not hold the bytes of %q", o.dst, o.src)
	}
	info, err := j.fs.Lstat(o.dst)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse("keeper %q is missing", o.dst)
	}
	if err != nil {
		return err
	}
	if o.dstID.SysID != "" && o.dstID.SysID == o.srcID.SysID {
		if !info.Mode().IsRegular() || !o.dstID.sameInode(j.fs, info) {
			return refuse("keeper %q no longer matches the committed file", o.dst)
		}
	} else {
		if o.dstID.ContentHash == "" {
			return refuse("no recorded digest for keeper %q", o.dst)
		}
		ok, err := o.dstID.matchesFile(ctx, j.fs, o.dst, info)
		if err != nil {
			return refuse("verify keeper %q: %v", o.dst, err)
		}
		if !ok {
			return refuse("keeper %q no longer matches the committed file", o.dst)
		}
	}
	f, err := j.fs.Open(o.dst)
	if err != nil {
		return err
	}
	err = f.Sync()
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("flush keeper %q: %w", o.dst, err)
	}
	if err := verifySnapshot(j.fs, o.dst, info); err != nil {
		return refuse("keeper %q: %v", o.dst, err)
	}
	// The group may not have created the keeper's directories, so every
	// entry on its path is flushed.
	root, err := j.rootOf(o.dst)
	if err != nil {
		return err
	}
	return syncPath(j.fs, root, filepath.Dir(o.dst))
}

// syncPath flushes dir and each ancestor up to its root, creating nothing.
// Like mkdirAllSynced, it passes an ancestor the service cannot read. What
// names the root is configuration, not the journal's.
func syncPath(fsys pathFS, root, dir string) error {
	dir = filepath.Clean(dir)
	for d := dir; ; d = filepath.Dir(d) {
		if err := fsys.SyncDir(d); err != nil && (d == dir || !errors.Is(err, fs.ErrPermission)) {
			return fmt.Errorf("flush directory %q: %w", d, err)
		}
		if d == root || filepath.Dir(d) == d {
			return nil
		}
	}
}

// keep preserves a committed op's file after a refusal. A stashed file
// stays in its hold: its path belongs to the replacement the catalog now
// names. Any other file goes back to its path.
func (j *Journal) keep(o *op, cause error) error {
	if o.stash {
		return &refusal{err: errors.Join(cause, fmt.Errorf("kept at %q", o.hold))}
	}
	return j.restore(o, cause)
}

// restore puts a held file back at its original path and returns cause.
// If that path holds a different file, the held one stays where it is and
// the result is a refusal. A failure to restore is returned for a retry.
func (j *Journal) restore(o *op, cause error) error {
	fsys := j.fs
	holdInfo, held, err := exists(fsys, o.hold)
	if err != nil {
		return err
	}
	if !held {
		if err := j.cleanHold(o); err != nil {
			return err
		}
		return cause
	}
	srcInfo, taken, err := exists(fsys, o.src)
	if err != nil {
		return err
	}
	if taken && !sameEntry(fsys, srcInfo, holdInfo) {
		return j.keptInHold(o, fmt.Errorf("%q is occupied; kept at %q", o.src, o.hold), cause)
	}
	if taken {
		// A link-fallback restore stopped before its unlink.
		err = fsys.Remove(o.hold)
	} else {
		err = renameNoReplaceOrLink(fsys, o.hold, o.src)
		if linkUnsupported(err) {
			// Only a replacing rename is left, and another program may
			// have created o.src since it was found free: the file stays
			// held rather than risk replacing that one.
			return j.keptInHold(o, fmt.Errorf("cannot put %q back without replacing: %w; kept at %q", o.src, err, o.hold), cause)
		}
	}
	if err != nil {
		return err
	}
	if err := j.cleanHold(o); err != nil {
		return err
	}
	return cause
}

// keptInHold refuses an op whose file stays in its hold. The move into the
// hold is flushed first: the refusal closes the op, so a crash that undid
// the move would leave the file where the report does not say it is. A
// failed flush is returned for a retry.
func (j *Journal) keptInHold(o *op, why, cause error) error {
	if err := syncDirs(j.fs, filepath.Dir(o.hold), filepath.Dir(o.src)); err != nil {
		return err
	}
	return &refusal{err: errors.Join(cause, why)}
}

// undo reverses one non-destructive op of a group that never committed. It
// removes only what it can prove the op published: a link of its source, or
// its recorded copy still holding the recorded bytes. stashed is the retire
// op that moves the file previously at o.dst aside, if any.
func (j *Journal) undo(ctx context.Context, groupID string, o, stashed *op) error {
	fsys := j.fs
	switch o.kind {
	case KindPlace:
		// A copy that stopped before publishing left its temp file.
		if err := j.removeTemp(o, o.dst); err != nil {
			return err
		}
		info, ok, err := exists(fsys, o.dst)
		if err != nil {
			return err
		}
		if !ok {
			// A retry after an unlink whose sync failed: make it durable.
			return syncNearest(fsys, filepath.Dir(o.dst))
		}
		if stashed != nil && stashed.srcID.sameInode(fsys, info) {
			// The replaced file was never moved aside, so nothing was placed.
			return nil
		}
		switch {
		case !o.mode.copies() && o.srcID.sameInode(fsys, info):
			// The op's own link; removing it loses nothing while the source
			// still names the same file.
			srcInfo, atSrc, err := exists(fsys, o.src)
			if err != nil {
				return err
			}
			if !atSrc || !sameEntry(fsys, srcInfo, info) {
				return refuse("%q is the last name of its file; source %q is gone", o.dst, o.src)
			}
			// The source name must survive a crash before its only other
			// name goes.
			if err := syncDirs(fsys, filepath.Dir(o.src)); err != nil {
				return err
			}
		case o.dstID.sameInode(fsys, info):
			ok, err := o.dstID.matchesFile(ctx, fsys, o.dst, info)
			if errors.Is(err, fs.ErrPermission) {
				// No retry can read it either; nothing proves it may go.
				return refuse("copy at %q cannot be read to verify it: %v", o.dst, err)
			}
			if err != nil {
				return err
			}
			if !ok {
				return refuse("copy at %q changed after it was published", o.dst)
			}
			// The copy may now be the only one of these bytes.
			srcInfo, atSrc, err := exists(fsys, o.src)
			if err != nil {
				return err
			}
			if !atSrc {
				return refuse("source %q is gone; keeping its copy at %q", o.src, o.dst)
			}
			// A copy recorded the source by stat only; its own digest is of
			// the bytes it took from the source.
			if o.srcID.ContentHash != "" {
				ok, err = o.srcID.matchesFile(ctx, fsys, o.src, srcInfo)
			} else {
				ok, err = o.dstID.sameContent(ctx, fsys, o.src, srcInfo)
			}
			if err != nil {
				return err
			} else if !ok {
				return refuse("source %q changed; keeping its copy at %q", o.src, o.dst)
			}
			if err := syncFile(fsys, o.src, srcInfo); err != nil {
				return err
			}
			root, err := j.rootOf(o.src)
			if err != nil {
				return err
			}
			if err := syncPath(fsys, root, filepath.Dir(o.src)); err != nil {
				return err
			}
		default:
			return refuse("%q holds a file the journal did not write", o.dst)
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
		alias, err := o.caseAlias(fsys, srcInfo, dstInfo)
		if err != nil {
			return err
		}
		switch alias {
		case aliasAtSrc:
			// A retry after a rename back whose sync failed: make it durable.
			return syncDirs(fsys, filepath.Dir(o.src))
		case aliasAtDst:
			if !o.srcID.sameInode(fsys, dstInfo) {
				return refuse("%q is not the renamed entry", o.dst)
			}
			if err := renameCase(fsys, o.dst, o.src); err != nil {
				return err
			}
			return syncDirs(fsys, filepath.Dir(o.src))
		}
		renamed := o.srcID.sameInode(fsys, dstInfo)
		if renamed && !atSrc && o.publishesTemp(groupID) {
			// An earlier rollback may have unlinked the temp, and a file
			// made at the destination since may have its freed inode
			// number, as on ext4, and even its size and time: only the
			// temp's recorded bytes are it.
			if renamed, err = o.srcID.matches(ctx, fsys, o.dst, dstInfo); err != nil {
				return err
			}
		}
		if !atDst || !renamed {
			if atSrc {
				// A retry after a restore whose syncs failed: make both the
				// restored name and the destination unlink durable.
				if err := syncNearest(fsys, filepath.Dir(o.src)); err != nil {
					return err
				}
				return syncNearest(fsys, filepath.Dir(o.dst))
			}
			if o.publishesTemp(groupID) {
				// An unpublished temp an earlier rollback already removed.
				return syncNearest(fsys, filepath.Dir(o.src))
			}
			return refuse("%q is missing and %q is not the renamed entry", o.src, o.dst)
		}
		if stashed != nil && stashed.srcID.sameInode(fsys, dstInfo) {
			// The destination is the stashed original, which can share the
			// source's inode. Unless it is in its hold, it was never moved
			// aside or is already back, and nothing was renamed over it.
			if _, held, err := exists(fsys, stashed.hold); err != nil || !held {
				return err
			}
		}
		if atSrc {
			if o.kind == KindRename && o.srcID.sameInode(fsys, srcInfo) {
				// The restored name must be durable before the other goes.
				if err := syncDirs(fsys, filepath.Dir(o.src)); err != nil {
					return err
				}
				if err := fsys.Remove(o.dst); err != nil {
					return err
				}
				return syncDirs(fsys, filepath.Dir(o.dst))
			}
			if o.ancillary {
				// The catalog does not name it: it stays where the group
				// put it, and the rest of the group rolls back.
				return refuse("%q is occupied; renamed entry kept at %q", o.src, o.dst)
			}
			// The op stays open: closing it would leave the catalog naming
			// whatever took the original name.
			return fmt.Errorf("%q is occupied; renamed entry kept at %q until it is free", o.src, o.dst)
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

	case KindMakeDir:
		// Intend proved the op's staging name free, so a directory there
		// appeared since: made by the op before its identity was recorded,
		// or by someone else. It goes only by rmdir, so one that holds
		// anything is kept; a recorded one must be the op's own.
		stage := opTempPath(o.dst, o.id)
		if info, staged, err := exists(fsys, stage); err != nil {
			return err
		} else if staged {
			if !info.IsDir() || (!o.dstID.isZero() && !o.dstID.sameInode(fsys, info)) {
				return refuse("%q is not the directory this op staged", stage)
			}
			if err := fsys.RemoveDir(stage); err != nil {
				if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
					return refuse("directory %q the group staged is not empty", stage)
				}
				return err
			}
			if err := syncDirs(fsys, filepath.Dir(stage)); err != nil {
				return err
			}
		}
		info, ok, err := exists(fsys, o.dst)
		if err != nil {
			return err
		}
		if !ok || o.dstID.isZero() || !info.IsDir() || !o.dstID.sameInode(fsys, info) {
			// Nothing the group made is there: a directory is only
			// published once its identity is recorded. A retry after a
			// removal whose sync failed makes the removal durable.
			return syncNearest(fsys, filepath.Dir(o.dst))
		}
		// rmdir refuses a directory that holds anything, and needs no
		// access to the directory itself.
		if err := fsys.RemoveDir(o.dst); err != nil {
			if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
				return refuse("directory %q the group made is not empty", o.dst)
			}
			if errors.Is(err, syscall.ENOTDIR) {
				return refuse("%q is no longer a directory", o.dst)
			}
			return err
		}
		return syncDirs(fsys, filepath.Dir(o.dst))
	}
	return refuse("%s cannot be undone", o.kind)
}

func (j *Journal) finish(ctx context.Context, o *op, st status) error {
	finished := sql.NullString{String: j.now(), Valid: true}
	err := j.withTx(ctx, func(q *sqlc.Queries) error {
		var err error
		if st == statusDone {
			_, err = q.MarkFileOpDone(ctx, sqlc.MarkFileOpDoneParams{FinishedAt: finished, ID: o.id})
		} else {
			_, err = q.AbortFileOp(ctx, sqlc.AbortFileOpParams{FinishedAt: finished, ID: o.id})
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("mark %s op %d %s: %w", o.kind, o.seq, st, err)
	}
	o.status = st
	return nil
}

// settle classifies the outcome of one filesystem step. A refusal is
// recorded as a problem and reported as kept; any other failure is recorded
// for a retry and returned as ErrPending. A context error is returned as is.
func (r *Report) settle(ctx context.Context, groupID string, o *op, path string, err error) (kept bool, _ error) {
	if err == nil {
		return false, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return false, cerr
	}
	p := Problem{GroupID: groupID, Seq: o.seq, Kind: o.kind, Path: path, Reason: err.Error()}
	if isRefusal(err) {
		r.Problems = append(r.Problems, p)
		return true, nil
	}
	p.Retry = true
	r.Problems = append(r.Problems, p)
	return false, pending(err)
}

// rollForward completes a committed group.
func (j *Journal) rollForward(ctx context.Context, groupID string, ops []*op, report *Report) error {
	for _, o := range ops {
		if o.status != statusApplied {
			continue
		}
		result := statusDone
		if o.kind.destructive() {
			kept, err := report.settle(ctx, groupID, o, o.src, j.applyDestructive(ctx, o))
			if err != nil {
				return err
			}
			if kept {
				result = statusAborted
				// A copy into the bin the refusal cut short is the op's to
				// remove: once the op is closed nothing records it. One that
				// cannot be removed yet leaves the op open for a retry. An op
				// that recorded neither a staging name nor a copy's identity
				// staged nothing, and its bin is not looked at. A bin whose
				// folders became links or left the roots is not followed:
				// what is there stays, and the refusal says so.
				if o.recycle != "" && (o.recycleTmp != "" || !o.recycleID.isZero()) {
					err := j.removeRecycleTemp(o)
					if errors.Is(err, ErrSymlinkInPath) || errors.Is(err, ErrOutsideRoots) {
						p := &report.Problems[len(report.Problems)-1]
						p.Reason += fmt.Sprintf("; its recycle staging file was left as it is: %v", err)
						err = nil
					}
					if err != nil {
						report.Problems[len(report.Problems)-1].Retry = true
						return pending(err)
					}
				}
			}
		}
		if err := j.finish(ctx, o, result); err != nil {
			if result == statusAborted {
				// The refusal is final only once the op is closed; until
				// then recovery takes it up again.
				report.Problems[len(report.Problems)-1].Retry = true
			}
			return err
		}
	}
	return nil
}

// rollBack reverses a group that never committed. Sources are untouched by
// construction; only what the group provably published is removed.
func (j *Journal) rollBack(ctx context.Context, groupID string, ops []*op, report *Report) error {
	start := len(report.Problems)
	defer func() {
		for i := start; i < len(report.Problems); i++ {
			report.Problems[i].RolledBack = true
		}
	}()
	// Probes first: one may sit in a directory the group made, which the
	// undo below removes only when it is empty.
	for _, o := range ops {
		if o.status == statusIntent && o.recycle != "" {
			if _, err := report.settle(ctx, groupID, o, o.recycle, j.removeRecycleProbes(o, true)); err != nil {
				return err
			}
		}
	}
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
		err := j.undo(ctx, groupID, o, stashed)
		if err == nil && o.publishesTemp(groupID) {
			err = j.removeUnpublishedTemp(ctx, o)
		}
		if _, err := report.settle(ctx, groupID, o, o.dst, err); err != nil {
			return err
		}
	}
	for _, o := range ops {
		if o.status == statusIntent && o.stash {
			if _, err := report.settle(ctx, groupID, o, o.src, j.restore(o, nil)); err != nil {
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

// publishesTemp reports whether o is the rename of group that publishes
// the temp the group created for its destination with CreateTemp. Only
// that file is the group's own: a source merely named like a temp is not.
func (o *op) publishesTemp(group string) bool {
	return o.kind == KindRename && o.src == publishTempPath(o.dst, group)
}

// removeUnpublishedTemp removes the temp file the rolled-back rename o was
// to publish, which publishesTemp proves the group created: once the
// rename is undone nothing names it, and the next Recover would only sweep
// it. Only the recorded file is removed; anything else at its name is left.
func (j *Journal) removeUnpublishedTemp(ctx context.Context, o *op) error {
	fsys := j.fs
	info, ok, err := exists(fsys, o.src)
	if err != nil {
		return err
	}
	if !ok {
		// A retry after an unlink whose sync failed: make it durable.
		return syncNearest(fsys, filepath.Dir(o.src))
	}
	if ours, err := o.srcID.matches(ctx, fsys, o.src, info); err != nil || !ours {
		return err
	}
	if err := fsys.Remove(o.src); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDirs(fsys, filepath.Dir(o.src))
}

// syncTree flushes every regular file and directory under dir, children
// before the directory that names them. Symlinks are not followed. A file
// the service cannot open is skipped: it cannot hold data the service
// wrote and has yet to flush, and moving it needs no access to it.
func syncTree(ctx context.Context, fsys pathFS, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := fsys.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		switch {
		case e.IsDir():
			if err := syncTree(ctx, fsys, p); err != nil {
				return err
			}
		case e.Type().IsRegular():
			info, err := fsys.Lstat(p)
			if err != nil {
				return err
			}
			if err := syncFile(fsys, p, info); err != nil && !errors.Is(err, fs.ErrPermission) {
				return err
			}
		}
	}
	return syncDirs(fsys, dir)
}

// syncDirs flushes each distinct directory in order.
func syncDirs(fsys pathFS, dirs ...string) error {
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

// linkUnsupported reports a hard link the filesystem cannot make at all:
// it has no hard links (EPERM, ENOTSUP) or the file has the most it allows
// (EMLINK). A place in link mode copies instead, as it does across devices.
func linkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EMLINK)
}

// syncFile flushes the data of the file at path, which must still be the
// file described by info.
func syncFile(fsys pathFS, path string, info fs.FileInfo) error {
	f, err := fsys.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("flush %q: %w", path, err)
	}
	return verifySnapshot(fsys, path, info)
}

// syncNearest syncs dir, or its nearest existing ancestor if dir is gone.
func syncNearest(fsys pathFS, dir string) error {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		_, ok, err := exists(fsys, d)
		if err != nil {
			return err
		}
		if ok {
			return syncDirs(fsys, d)
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}
