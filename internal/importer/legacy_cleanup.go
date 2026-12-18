package importer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	legacyMovieCleanupPrefix  = "importer:pending_cleanup:movie:"
	legacySeriesCleanupPrefix = "importer:pending_cleanup:series:"
)

// convertLegacyCleanup turns each pending-cleanup list an import left before
// imports ran on the file journal into one committed journal group, removing
// the list in the same transaction, so recovery finishes it. A list is
// converted only when every entry is proven as recovery will check it: a
// video's keeper is a catalogued file of the media, a subtitle's keeper is
// inside the media's folder and the episode video it was recorded for still
// verifies, every keeper still holds the recorded bytes, and each file to
// remove still holds its own. A
// list with any entry startup cannot prove, or cannot read, is left in place
// and reported; it keeps the download from being removed by its client and
// the media's files from being changed until the user resolves it. So is
// every list when the root folders could not be listed (rootsErr). A media
// type whose recycle setting could not be read disposes of no replaced file.
func (imp *Importer) convertLegacyCleanup(ctx context.Context, rootFolders []string, rootsErr error, bins recycleBins) (fsjournal.Report, error) {
	var report fsjournal.Report
	rows, err := imp.store.ReadQueries().ListSettings(ctx)
	if err != nil {
		return report, fmt.Errorf("list settings: %w", err)
	}
	rows = slices.DeleteFunc(rows, func(r sqlc.Setting) bool { _, ok := legacyCleanupMedia(r.Key); return !ok })
	if len(rows) == 0 {
		return report, nil
	}
	if rootsErr != nil {
		// Without the root folders nothing about an entry is provable.
		for _, row := range rows {
			report.Problems = append(report.Problems, fsjournal.Problem{Path: row.Key, Reason: fmt.Sprintf("pending cleanup kept: %v", rootsErr)})
		}
		return report, nil
	}
	roots := append([]string(nil), rootFolders...)
	binErrs := make(map[string]error)
	for _, bin := range []*string{&bins.movie, &bins.series} {
		if *bin == "" {
			continue
		}
		// The old code accepted a bin relative to the working directory and
		// created it on first use. A parent step is not cleaned away, which
		// would name another directory than the one through a symlink.
		if hasNativeParentStep(*bin) {
			binErrs[*bin] = fmt.Errorf("%q has a parent step", *bin)
			continue
		}
		abs, err := filepath.Abs(*bin)
		if err != nil {
			binErrs[*bin] = err
			continue
		}
		*bin = abs
		if _, done := binErrs[abs]; done {
			continue
		}
		binErrs[abs] = createDirSynced(abs)
		roots = append(roots, abs)
	}
	j := fsjournal.New(imp.store, fsjournal.OS{}, fsjournal.WithRoots(roots...), fsjournal.WithClock(imp.cfg.Clock))
	// A bin entry an open group will recycle into is taken before replay
	// puts the file there, whether that group is from this startup or one
	// before it.
	open, err := imp.store.ReadQueries().ListOpenFileOps(ctx)
	if err != nil {
		return report, fmt.Errorf("list open file ops: %w", err)
	}
	reserved := make(map[string]bool)
	for _, op := range open {
		if op.RecycleTo != "" {
			reserved[reservationKey(op.RecycleTo)] = true
		}
	}
	plan := legacyPlan{imp: imp, roots: withResolved(rootFolders), bins: bins, binErrs: binErrs, reserved: reserved}
	for _, row := range rows {
		keep := func(reason string) {
			report.Problems = append(report.Problems, fsjournal.Problem{Path: row.Key, Reason: reason})
		}
		media, _ := legacyCleanupMedia(row.Key)
		if media.ID <= 0 {
			keep("pending cleanup for an unknown " + string(media.Type) + " id")
			continue
		}
		var actions []pendingCleanupAction
		if err := json.Unmarshal([]byte(row.ValueJson), &actions); err != nil {
			keep(fmt.Sprintf("unreadable pending cleanup: %v", err))
			continue
		}
		if kinds := unknownKinds(actions); kinds != "" {
			keep("pending cleanup of unknown kind " + kinds)
			continue
		}
		settled, why, err := plan.publishVerifiedStages(ctx, j, media, actions)
		addSettled(&report, settled)
		if err != nil {
			return report, fmt.Errorf("convert %s: %w", row.Key, err)
		} else if why != "" {
			keep("pending cleanup kept: " + why)
			continue
		}
		ops, opRoots, why := plan.ops(ctx, media, actions)
		if why != "" {
			keep("pending cleanup kept: " + why)
			continue
		}
		key := row.Key
		r, err := j.Adopt(ctx, media, opRoots, ops, func(q *sqlc.Queries) error {
			return q.DeleteSetting(ctx, key)
		})
		if err != nil {
			return report, fmt.Errorf("convert %s: %w", key, err)
		}
		for _, op := range ops {
			if op.RecycleTo != "" {
				reserved[reservationKey(op.RecycleTo)] = true
			}
		}
		report.Problems = append(report.Problems, r.Problems...)
	}
	return report, nil
}

// addSettled adds what a settle did to report: the groups it finished are
// not left for the recovery that reports them later.
func addSettled(report *fsjournal.Report, settled fsjournal.Report) {
	report.Problems = append(report.Problems, settled.Problems...)
	report.RolledBack += settled.RolledBack
	report.RolledForward += settled.RolledForward
}

// createDirSynced creates dir and its missing ancestors, then syncs the
// parent of dir and of each ancestor, so an entry an earlier run created
// but failed to sync is synced now. Of an entry that existed, dir itself
// included, a parent the service cannot read is passed, as the journal and
// MkdirAllSynced pass one: nothing here created that entry.
func createDirSynced(dir string) error {
	dir = filepath.Clean(dir)
	var missing []string
	for p := dir; ; p = filepath.Dir(p) {
		if _, err := os.Lstat(p); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(p) == p {
			return err
		}
		missing = append(missing, p)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := syncDir(filepath.Dir(missing[i])); err != nil {
			return err
		}
	}
	for p := dir; filepath.Dir(p) != p; p = filepath.Dir(p) {
		if slices.Contains(missing, p) {
			continue
		}
		if err := syncDir(filepath.Dir(p)); err != nil && !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	return nil
}

// legacyCleanupMedia returns the media a pending-cleanup key belongs to.
func legacyCleanupMedia(key string) (fsjournal.Media, bool) {
	for prefix, media := range map[string]func(int64) fsjournal.Media{
		legacyMovieCleanupPrefix:  fsjournal.Movie,
		legacySeriesCleanupPrefix: fsjournal.Series,
	} {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			id, err := strconv.ParseInt(rest, 10, 64)
			if err != nil {
				id = 0
			}
			return media(id), true
		}
	}
	return fsjournal.Media{}, false
}

// subtitleCleanup reports whether an entry belongs to a subtitle transfer.
func (action pendingCleanupAction) subtitleCleanup() bool {
	return action.IsSidecar || action.SidecarStagePath != "" || action.BoundVideo != nil
}

// syncDir flushes a directory's entries.
var syncDir = func(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

func unknownKinds(actions []pendingCleanupAction) string {
	var kinds []string
	for _, a := range actions {
		if a.rawUnknown != nil {
			kinds = append(kinds, strconv.Quote(string(a.Kind)))
		}
	}
	return strings.Join(kinds, ", ")
}

// withResolved returns dirs and, after them, each one's resolved path: the
// old importer recorded paths below a symlinked root resolved.
func withResolved(dirs []string) []string {
	out := slices.Clone(dirs)
	for _, d := range dirs {
		if r, err := filepath.EvalSymlinks(d); err == nil && r != filepath.Clean(d) {
			out = append(out, r)
		}
	}
	return out
}

// physicalPath resolves the symlinks of path's nearest existing ancestor,
// so two spellings of one bin entry compare equal before it exists.
func physicalPath(path string) string {
	rest := ""
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		if filepath.Dir(p) == p {
			return filepath.Clean(path)
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// reservationKey is how a bin entry an op will recycle into is reserved: by
// physical path, case-folded, since the bin may be on a case-insensitive
// filesystem where names that differ only in case are one entry.
func reservationKey(path string) string {
	return strings.ToLower(physicalPath(path))
}

func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

type legacyPlan struct {
	imp     *Importer
	roots   []string
	bins    recycleBins
	binErrs map[string]error
	// reserved holds the bin entries open groups will recycle into, by
	// reservationKey.
	reserved map[string]bool
}

// legacyLibrary is what startup knows of a media item's place in the library.
type legacyLibrary struct {
	dir   string
	dirs  []string
	files []string
}

func (l legacyLibrary) catalogued(path string) bool {
	return slices.ContainsFunc(l.files, func(f string) bool { return samePath(f, path) })
}

// library reads the folder and catalogued files of media, or why it cannot.
func (p legacyPlan) library(ctx context.Context, media fsjournal.Media) (legacyLibrary, string) {
	q := p.imp.store.ReadQueries()
	var lib legacyLibrary
	if media.Type == fsjournal.MediaSeries {
		series, err := q.GetSeries(ctx, media.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return lib, fmt.Sprintf("%s is not in the library", media)
		} else if err != nil {
			return lib, fmt.Sprintf("read %s: %v", media, err)
		}
		files, err := q.ListEpisodeFilesBySeries(ctx, media.ID)
		if err != nil {
			return lib, fmt.Sprintf("read files of %s: %v", media, err)
		}
		for _, f := range files {
			lib.files = append(lib.files, storedRowPath(f.Path, f.RelativePath, series.Path))
		}
		lib.dir = series.Path
		lib.dirs = withResolved([]string{series.Path})
		return lib, ""
	}
	movie, err := q.GetMovie(ctx, media.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return lib, fmt.Sprintf("%s is not in the library", media)
	} else if err != nil {
		return lib, fmt.Sprintf("read %s: %v", media, err)
	}
	files, err := q.ListMovieFilesByMovie(ctx, media.ID)
	if err != nil {
		return lib, fmt.Sprintf("read files of %s: %v", media, err)
	}
	for _, f := range files {
		lib.files = append(lib.files, f.Path)
	}
	lib.dir = movie.Path
	lib.dirs = withResolved([]string{movie.Path})
	return lib, ""
}

// ops maps a pending-cleanup list to journal removals, or returns why the
// list cannot be converted. A subtitle's keeper is not catalogued; it must
// be in the media's folder and hold the recorded bytes. An interrupted
// subtitle replacement is converted only once its new subtitle is proven
// installed. A moved source is parked
// where the old code parked it, so a file it already held is found; the
// directory holding it is recorded as its root, since the download
// directories of that time are not known at startup. An entry whose file is
// already gone needs no op.
func (p legacyPlan) ops(ctx context.Context, media fsjournal.Media, actions []pendingCleanupAction) ([]fsjournal.LegacyOp, []string, string) {
	lib, why := p.library(ctx, media)
	if why != "" {
		return nil, nil, why
	}
	bin := p.bins.of(media)
	proofs := make(videoProofs)
	var ops []fsjournal.LegacyOp
	var roots []string
	rolledBack := make(map[[2]string]bool)
	for _, a := range actions {
		if p.replacementRolledBack(ctx, media, lib, a, proofs) {
			rolledBack[[2]string{filepath.Clean(a.KeepPath), filepath.Clean(a.SidecarStagePath)}] = true
		}
	}
	for _, a := range actions {
		if a.SidecarStagePath != "" && rolledBack[[2]string{filepath.Clean(a.KeepPath), filepath.Clean(a.SidecarStagePath)}] {
			if a.Kind != pendingCleanupKindReplaced {
				// The paired source removal: the download keeps the new
				// subtitle the replacement never installed.
				continue
			}
			// The replacement stopped before it moved the old subtitle
			// aside: the old one stays, and a staged copy of the new one
			// goes only where the download proves a copy of its bytes.
			backup, why := p.rolledBackBackup(ctx, a)
			if why != "" {
				return nil, nil, why
			}
			if backup != nil {
				ops = append(ops, *backup)
			}
			stage, why := p.rolledBackStage(ctx, a, actions)
			if why != "" {
				return nil, nil, why
			}
			if stage != nil {
				ops = append(ops, *stage)
				roots = append(roots, filepath.Dir(stage.Dst))
			}
			continue
		}
		op := fsjournal.LegacyOp{Src: filepath.Clean(a.Path), Dst: filepath.Clean(a.KeepPath), SrcID: fsjournal.Identity(a.Identity), Kind: fsjournal.KindRetire}
		if a.Kind == pendingCleanupKindSource {
			op.Kind = fsjournal.KindRemoveSource
		}
		var bindErr error
		if a.BoundVideo != nil && media.Type == fsjournal.MediaSeries {
			bindErr = p.boundVideoChanged(ctx, media, lib, a.BoundVideo, proofs)
		}
		switch {
		case a.subtitleCleanup() && media.Type != fsjournal.MediaSeries:
			return nil, nil, "a sidecar cleanup is not a movie cleanup"
		case a.SidecarStagePath != "" && !promotionCompleted(ctx, a):
			return nil, nil, fmt.Sprintf("interrupted subtitle replacement of %q was not proven complete; the previous subtitle is kept at %q and the new one at %q; move the one that belongs to %q",
				a.KeepPath, a.Path, a.SidecarStagePath, a.KeepPath)
		case strings.TrimSpace(a.KeepPath) == "" || a.KeepIdentity == nil || a.KeepIdentity.ContentHash == "":
			return nil, nil, fmt.Sprintf("no recorded keeper for %q", a.Path)
		case bindErr != nil:
			return nil, nil, fmt.Sprintf("the episode video %q the cleanup of %q was recorded for no longer verifies: %v", a.BoundVideo.Destination, a.Path, bindErr)
		case a.subtitleCleanup() && rootOf(lib.dirs, op.Dst) == "":
			return nil, nil, fmt.Sprintf("subtitle %q is outside the folder of %s", a.KeepPath, media)
		case !a.subtitleCleanup() && !lib.catalogued(op.Dst):
			return nil, nil, fmt.Sprintf("keeper %q is not a catalogued file of %s", a.KeepPath, media)
		case rootOf(p.roots, op.Dst) == "":
			return nil, nil, fmt.Sprintf("keeper %q is outside the root folders", a.KeepPath)
		case a.Identity.ContentHash == "":
			return nil, nil, fmt.Sprintf("%q has no recorded content digest", a.Path)
		}
		op.DstID = fsjournal.Identity(*a.KeepIdentity)
		if why := holdsDigest(ctx, op.Dst, a.KeepIdentity.ContentHash); why != "" {
			return nil, nil, "keeper " + why
		}
		switch a.Kind {
		case pendingCleanupKindSource:
			// Only a copy whose content was proven equal to the source may
			// stand in for it.
			if a.Identity.ContentHash != a.KeepIdentity.ContentHash {
				return nil, nil, fmt.Sprintf("moved source %q was not proven to match its copy %q", a.Path, a.KeepPath)
			}
			op.Hold = a.sourceHoldPath(op.Src)
			var found bool
			var why string
			if !mayExist(op.Hold) && !mayExist(filepath.Dir(op.Hold)) {
				// No hold: one read of the source tells the original from
				// another file a later download put at its name. Nothing of
				// the original is left to remove then, and the file there
				// now is not touched.
				var other bool
				found, other, why = sourceHolds(ctx, op.Src, a.Identity)
				if other {
					continue
				}
			} else {
				// The hold first: the download may have written another
				// file at the source's name since, which replay leaves
				// alone.
				found, why = foundHolding(ctx, a.Identity.ContentHash, op.Hold, op.Src)
			}
			if why != "" {
				return nil, nil, why
			}
			if !found {
				// The old code may have unlinked the held source and stopped
				// before removing its hold; replay removes the empty hold.
				if info, err := os.Lstat(filepath.Dir(op.Hold)); errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
					continue
				} else if err != nil {
					return nil, nil, fmt.Sprintf("inspect hold %q: %v", filepath.Dir(op.Hold), err)
				}
			}
			roots = append(roots, filepath.Dir(op.Src))
		case pendingCleanupKindReplaced:
			root := rootOf(p.roots, op.Src)
			switch {
			case root == "":
				return nil, nil, fmt.Sprintf("replaced file %q is outside the root folders", a.Path)
			case rootOf(lib.dirs, op.Src) == "":
				return nil, nil, fmt.Sprintf("replaced file %q is outside the folder of %s", a.Path, media)
			case lib.catalogued(op.Src):
				return nil, nil, fmt.Sprintf("replaced file %q is still catalogued", a.Path)
			case p.bins.errOf(media) != nil:
				return nil, nil, fmt.Sprintf("the recycle bin setting could not be read: %v", p.bins.errOf(media))
			case bin != "" && p.binErrs[bin] != nil:
				return nil, nil, fmt.Sprintf("recycle bin %q: %v", bin, p.binErrs[bin])
			}
			found, why := foundHolding(ctx, a.Identity.ContentHash, op.Src)
			if why != "" {
				return nil, nil, why
			}
			logical := op.Src
			if strings.HasSuffix(op.Src, BackupFileSuffix) || a.IsSidecar {
				// A backup is recycled under the name it replaced.
				logical = op.Dst
			}
			if !found {
				// A cross-device recycle of the old code may have stopped
				// with its copy in the bin and the original parked.
				legacy, why := p.legacyRecycleHold(ctx, a, op.Src, logical, bin)
				if why != "" {
					return nil, nil, why
				}
				if legacy == nil {
					// Nothing of the old file is left to retire; a stage
					// the replacement left is still checked.
					stage, ok, why := leftoverStage(ctx, a)
					if why != "" {
						return nil, nil, why
					}
					if ok {
						ops = append(ops, stage)
					}
					continue
				}
				op.Hold, op.RecycleTo, op.RecycleID = legacy.hold, legacy.copy, legacy.copyID
				break
			}
			if bin == "" {
				break
			}
			// The journal follows no symlink below the bin, so the target is
			// named as it resolves; it must still be in the bin, and a
			// dangling symlink on its way names no directory replay could
			// recycle into.
			target, err := containedNative(bin, legacyRecycleBase(root, logical, bin))
			if err != nil {
				return nil, nil, fmt.Sprintf("recycle target for %q: %v", a.Path, err)
			}
			target, err = p.imp.freeRecycleTarget(target, func(path string) bool {
				key := reservationKey(path)
				return p.reserved[key] || slices.ContainsFunc(ops, func(o fsjournal.LegacyOp) bool { return o.RecycleTo != "" && reservationKey(o.RecycleTo) == key })
			})
			if err != nil {
				return nil, nil, err.Error()
			}
			// Replay parks the original before it publishes into the bin, so
			// a bin it cannot write to, as on a read-only mount, would leave
			// an open group serving cannot start past.
			// Nor can it flush a directory it may write to but not read.
			if dir := nearestExistingDir(filepath.Dir(target)); !writableDir(dir) {
				return nil, nil, fmt.Sprintf("recycle target for %q: %q cannot be written to", a.Path, dir)
			} else if err := syncableDir(dir); err != nil {
				return nil, nil, fmt.Sprintf("recycle target for %q: %q cannot be flushed: %v", a.Path, dir, err)
			}
			op.RecycleTo = target
		}
		ops = append(ops, op)
		stage, ok, why := leftoverStage(ctx, a)
		if why != "" {
			return nil, nil, why
		}
		if ok {
			ops = append(ops, stage)
		}
	}
	return ops, roots, ""
}

// leftoverStage is the retirement of the stage a completed subtitle
// replacement a left, by stagedPromotionCopy, when a is one.
func leftoverStage(ctx context.Context, a pendingCleanupAction) (fsjournal.LegacyOp, bool, string) {
	if a.Kind != pendingCleanupKindReplaced || a.SidecarStagePath == "" {
		return fsjournal.LegacyOp{}, false, ""
	}
	op, ok, why := stagedPromotionCopy(ctx, a)
	if !ok || why != "" {
		return op, ok, why
	}
	// Replay parks the stage beside it and flushes the keeper's directory;
	// what it could not do would hold the group open.
	if err := retirable(op.Src); err != nil {
		return fsjournal.LegacyOp{}, false, fmt.Sprintf("the leftover subtitle stage %q of %q is kept because replay could not remove it: %v", op.Src, a.KeepPath, err)
	}
	if err := syncableKeeperDir(op.Dst); err != nil {
		return fsjournal.LegacyOp{}, false, fmt.Sprintf("the leftover subtitle stage %q is kept because the directory of %q cannot be flushed: %v", op.Src, op.Dst, err)
	}
	return op, true, ""
}

// publishVerifiedStages finishes the subtitle replacements of a series list
// that stopped after moving the old subtitle aside but before installing the
// new one: when the video the replacement was recorded for still verifies,
// the backup and the stage hold the recorded old and new content, and
// nothing is at the subtitle's path, the stage is renamed there in a file
// journal group. Anything else is left for ops to keep and report. The
// series' unfinished groups are settled first, so a publication that stopped
// before its commit is rolled back before its files are read.
func (p legacyPlan) publishVerifiedStages(ctx context.Context, j *fsjournal.Journal, media fsjournal.Media, actions []pendingCleanupAction) (fsjournal.Report, string, error) {
	if media.Type != fsjournal.MediaSeries || !slices.ContainsFunc(actions, func(a pendingCleanupAction) bool { return a.SidecarStagePath != "" }) {
		return fsjournal.Report{}, "", nil
	}
	lock, err := fsjournal.LockMedia(ctx, p.imp.store, media)
	if err != nil {
		return fsjournal.Report{}, "", err
	}
	defer lock.Unlock()
	settled, err := j.Settle(ctx, lock)
	if err != nil {
		return settled, fmt.Sprintf("settle unfinished file operations of %s: %v", media, err), nil
	}
	var lib *legacyLibrary
	proofs := make(videoProofs)
	for _, a := range actions {
		// Only the replacement publishes its stage: a paired source action
		// names the incoming subtitle, not the old one's backup.
		if a.Kind != pendingCleanupKindReplaced || a.SidecarStagePath == "" || a.BoundVideo == nil || a.KeepIdentity == nil || a.KeepIdentity.ContentHash == "" ||
			a.Identity.ContentHash == "" || promotionCompleted(ctx, a) {
			continue
		}
		if lib == nil {
			l, why := p.library(ctx, media)
			if why != "" {
				return settled, why, nil
			}
			lib = &l
		}
		stage, dest := filepath.Clean(a.SidecarStagePath), filepath.Clean(a.KeepPath)
		if restored, err := p.restoreRolledBackBackup(ctx, j, lock, media, *lib, a, proofs); err != nil {
			return settled, fmt.Sprintf("restore the previous subtitle %q at %q: %v", a.Path, dest, err), nil
		} else if restored {
			continue
		}
		if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) ||
			rootOf(lib.dirs, stage) == "" || rootOf(lib.dirs, dest) == "" || rootOf(p.roots, dest) == "" ||
			!a.KeepIdentity.verifies(ctx, stage) || holdsDigest(ctx, a.Path, a.Identity.ContentHash) != "" ||
			p.boundVideoChanged(ctx, media, *lib, a.BoundVideo, proofs) != nil {
			continue
		}
		if err := publishableDirs(stage, dest); err != nil {
			return settled, fmt.Sprintf("publish the verified new subtitle %q at %q: %v", stage, dest, err), nil
		}
		if err := publishStage(ctx, j, lock, stage, dest); err != nil {
			return settled, fmt.Sprintf("publish the verified new subtitle %q at %q: %v", stage, dest, err), nil
		}
	}
	return settled, "", nil
}

// replacementRolledBack reports whether a is a subtitle replacement that
// provably stopped before it changed anything: the subtitle's path still
// holds the old subtitle, as recorded, beside the video the replacement was
// recorded for.
func (p legacyPlan) replacementRolledBack(ctx context.Context, media fsjournal.Media, lib legacyLibrary, a pendingCleanupAction, proofs videoProofs) bool {
	if a.Kind != pendingCleanupKindReplaced || a.SidecarStagePath == "" || a.BoundVideo == nil || media.Type != fsjournal.MediaSeries ||
		a.Identity.ContentHash == "" || a.KeepIdentity == nil || a.KeepIdentity.ContentHash == "" {
		return false
	}
	dest := filepath.Clean(a.KeepPath)
	if rootOf(lib.dirs, dest) == "" || rootOf(p.roots, dest) == "" || rootOf(lib.dirs, filepath.Clean(a.SidecarStagePath)) == "" {
		return false
	}
	return a.Identity.verifies(ctx, dest) && p.boundVideoChanged(ctx, media, lib, a.BoundVideo, proofs) == nil
}

// rolledBackBackup is the removal of the backup name a rolled-back
// replacement a linked to the old subtitle before it stopped, short of
// unlinking the original, or nil when there is no backup. The old
// subtitle stays at its path, the keeper, so removing the other name of
// it loses nothing. Anything else at the backup name keeps the list.
func (p legacyPlan) rolledBackBackup(ctx context.Context, a pendingCleanupAction) (*fsjournal.LegacyOp, string) {
	backup, dest := filepath.Clean(a.Path), filepath.Clean(a.KeepPath)
	info, err := os.Lstat(backup)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ""
	} else if err != nil {
		return nil, fmt.Sprintf("inspect subtitle backup %q: %v", backup, err)
	}
	unknown := fmt.Sprintf("the replacement of %q stopped before it began; %q is not another name of the old subtitle there; move it away if it is not needed", a.KeepPath, backup)
	destInfo, err := os.Lstat(dest)
	if err != nil || backup == dest || !info.Mode().IsRegular() || !os.SameFile(info, destInfo) || rootOf(p.roots, backup) == "" {
		return nil, unknown
	}
	id, err := captureFileIdentity(ctx, dest)
	if err != nil || id.ContentHash != a.Identity.ContentHash {
		return nil, unknown
	}
	// Replay parks the backup name beside it and flushes that directory;
	// one it cannot write to or flush would hold the group open.
	if err := retirable(backup); err != nil {
		return nil, fmt.Sprintf("the replacement of %q stopped before it began; its backup %q is kept because replay could not remove it: %v", a.KeepPath, backup, err)
	}
	return &fsjournal.LegacyOp{Kind: fsjournal.KindRetire, Src: backup, Dst: dest, SrcID: fsjournal.Identity(id), DstID: fsjournal.Identity(id)}, ""
}

// rolledBackStage is the retirement of the stage a rolled-back replacement
// a left, when its paired source removal in actions names a download file
// that still holds the same bytes, or nil when there is no stage. That
// download file is the stage's keeper, so replay removes the stage only
// while the download still holds its bytes; its directory is a root of the
// adopted group. A stage that may be the only copy of the new subtitle
// keeps the list.
func (p legacyPlan) rolledBackStage(ctx context.Context, a pendingCleanupAction, actions []pendingCleanupAction) (*fsjournal.LegacyOp, string) {
	stage := filepath.Clean(a.SidecarStagePath)
	if _, err := os.Lstat(stage); errors.Is(err, fs.ErrNotExist) {
		return nil, ""
	} else if err != nil {
		return nil, fmt.Sprintf("inspect subtitle stage %q: %v", stage, err)
	}
	id, err := captureFileIdentity(ctx, stage)
	if err != nil || id.ContentHash != a.KeepIdentity.ContentHash {
		return nil, fmt.Sprintf("the replacement of %q stopped before it began; its stage %q is not the recorded new subtitle; move it away if it is not needed", a.KeepPath, stage)
	}
	for _, src := range actions {
		if src.Kind != pendingCleanupKindSource || filepath.Clean(src.KeepPath) != filepath.Clean(a.KeepPath) ||
			filepath.Clean(src.SidecarStagePath) != stage {
			continue
		}
		keeper := filepath.Clean(src.Path)
		if info, err := os.Lstat(keeper); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if kid, err := captureFileIdentity(ctx, keeper); err == nil && kid.ContentHash == id.ContentHash {
			// Replay parks the stage beside it and flushes that directory,
			// then flushes the keeper's; a directory it cannot write to or
			// flush would hold the group open.
			if err := retirable(stage); err != nil {
				return nil, fmt.Sprintf("the replacement of %q stopped before it began; its stage %q is kept because replay could not remove it: %v", a.KeepPath, stage, err)
			}
			if err := syncableKeeperDir(keeper); err != nil {
				return nil, fmt.Sprintf("the replacement of %q stopped before it began; its stage %q is kept because the directory of the download copy %q cannot be flushed: %v", a.KeepPath, stage, keeper, err)
			}
			return &fsjournal.LegacyOp{Kind: fsjournal.KindRetire, Src: stage, Dst: keeper, SrcID: fsjournal.Identity(id), DstID: fsjournal.Identity(kid)}, ""
		}
	}
	return nil, fmt.Sprintf("the replacement of %q stopped before it began; its stage %q may be the only copy of the new subtitle; move it beside its video or away", a.KeepPath, stage)
}

// restoreRolledBackBackup puts back the old subtitle of a replacement that
// stopped after moving it aside and before staging the new one: nothing is
// at the subtitle's path or the stage, and the backup holds the old
// subtitle as recorded. The download still holds the new one.
func (p legacyPlan) restoreRolledBackBackup(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, media fsjournal.Media, lib legacyLibrary, a pendingCleanupAction, proofs videoProofs) (bool, error) {
	stage, dest, backup := filepath.Clean(a.SidecarStagePath), filepath.Clean(a.KeepPath), filepath.Clean(a.Path)
	for _, path := range []string{dest, stage} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
	}
	if rootOf(lib.dirs, dest) == "" || rootOf(p.roots, dest) == "" || rootOf(lib.dirs, backup) == "" ||
		!a.Identity.verifies(ctx, backup) {
		return false, nil
	}
	if p.boundVideoChanged(ctx, media, lib, a.BoundVideo, proofs) != nil {
		// Without the video it was recorded for, the replacement is not
		// known to have stopped where this restores it from.
		return false, nil //nolint:nilerr // an unverified video means no restore, not a failure
	}
	if err := publishableDirs(backup, dest); err != nil {
		return false, err
	}
	return true, publishStage(ctx, j, lock, backup, dest)
}

// publishableDirs reports why replay could not rename from to to: it
// changes and flushes both directories.
func publishableDirs(from, to string) error {
	for _, dir := range []string{filepath.Dir(from), filepath.Dir(to)} {
		if err := replayableDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func publishStage(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, stage, dest string) (err error) {
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, closeErr := g.Close(context.WithoutCancel(ctx))
			err = errors.Join(err, closeErr)
		}
	}()
	g.Rename(stage, dest)
	if err := g.Intend(ctx); err != nil {
		return err
	}
	if err := g.Apply(ctx); err != nil {
		return err
	}
	if err := g.Commit(ctx, nil); err != nil {
		return err
	}
	committed = true
	_, err = g.Finish(ctx)
	return err
}

// verifies reports whether the regular file at path is the one id recorded:
// the same inode, size and modification time, holding the same bytes.
func (id fileIdentity) verifies(ctx context.Context, path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	ok, err := id.matchesFile(ctx, path, info)
	return err == nil && ok
}

// promotionCompleted reports whether an interrupted subtitle replacement
// installed its new subtitle: the destination holds the recorded new content.
func promotionCompleted(ctx context.Context, a pendingCleanupAction) bool {
	if a.KeepIdentity == nil || strings.TrimSpace(a.KeepPath) == "" {
		return false
	}
	info, err := os.Lstat(a.KeepPath)
	if err != nil {
		return false
	}
	ok, err := a.KeepIdentity.matchesFile(ctx, a.KeepPath, info)
	return err == nil && ok
}

// stagedPromotionCopy retires the staged copy a completed subtitle
// replacement may have left, when it holds the installed content. No stage
// needs nothing; a stage that cannot be read, or holds anything else, is
// kept and named, so the list stays.
func stagedPromotionCopy(ctx context.Context, a pendingCleanupAction) (fsjournal.LegacyOp, bool, string) {
	stage := filepath.Clean(a.SidecarStagePath)
	if _, err := os.Lstat(stage); errors.Is(err, fs.ErrNotExist) {
		return fsjournal.LegacyOp{}, false, ""
	}
	id, err := captureFileIdentity(ctx, stage)
	if err != nil {
		return fsjournal.LegacyOp{}, false, fmt.Sprintf("the leftover subtitle stage %q of %q cannot be verified: %v; move it away if it is not needed", stage, a.KeepPath, err)
	}
	if id.ContentHash != a.KeepIdentity.ContentHash {
		return fsjournal.LegacyOp{}, false, fmt.Sprintf("the leftover subtitle stage %q is not the subtitle installed at %q; move it away if it is not needed", stage, a.KeepPath)
	}
	return fsjournal.LegacyOp{
		Kind: fsjournal.KindRetire, Src: stage, Dst: filepath.Clean(a.KeepPath),
		SrcID: fsjournal.Identity(id), DstID: fsjournal.Identity(*a.KeepIdentity),
	}, true, ""
}

// The scheduler keyed each planned transfer list by client, series and
// download below this prefix; the end key is the prefix's successor.
const (
	legacyPendingSidecarsPrefix = "tv:pending_sidecars:"
	legacyPendingSidecarsEnd    = "tv:pending_sidecars;"
)

func listLegacyPendingSidecars(ctx context.Context, q *sqlc.Queries) ([]sqlc.MetadataCache, error) {
	return q.ListMetadataCacheByKeyRange(ctx, sqlc.ListMetadataCacheByKeyRangeParams{StartKey: legacyPendingSidecarsPrefix, EndKey: legacyPendingSidecarsEnd})
}

// legacyPendingSidecar is the part of a subtitle transfer the scheduler
// planned before subtitles joined their video's journal group.
type legacyPendingSidecar struct {
	SourcePath       string `json:"sourcePath"`
	DestPath         string `json:"destPath"`
	SourceSHA256     string `json:"sourceSha256"`
	MoveSourceSHA256 string `json:"moveSourceSha256"`
}

// convertLegacyPendingSidecars settles the subtitle transfers the scheduler
// planned before subtitles joined their video's journal group. Nothing was
// committed for them, so nothing is undone. A list whose subtitles are all
// installed with no different subtitle left in the download, or verifiably
// gone from the download, is dropped. Any other list is kept and reported:
// it keeps its download in the client until the user installs the subtitle
// or removes it from the download.
func (imp *Importer) convertLegacyPendingSidecars(ctx context.Context) (fsjournal.Report, error) {
	var report fsjournal.Report
	rows, err := listLegacyPendingSidecars(ctx, imp.store.ReadQueries())
	if err != nil {
		return report, fmt.Errorf("list pending subtitle transfers: %w", err)
	}
	for _, row := range rows {
		problems, settled := settleLegacyPendingSidecars(row)
		report.Problems = append(report.Problems, problems...)
		if !settled {
			continue
		}
		if err := dropLegacyPendingSidecars(ctx, imp.store, row.CacheKey); err != nil {
			return report, err
		}
	}
	return report, nil
}

// settleLegacyPendingSidecars reports what is left of one planned transfer
// list, and whether every subtitle in it is settled.
func settleLegacyPendingSidecars(row sqlc.MetadataCache) ([]fsjournal.Problem, bool) {
	var entries []legacyPendingSidecar
	if err := json.Unmarshal([]byte(row.PayloadJson), &entries); err != nil {
		return []fsjournal.Problem{{Path: row.CacheKey, Reason: fmt.Sprintf("unreadable pending subtitle transfers: %v; the download stays in its client", err)}}, false
	}
	var problems []fsjournal.Problem
	settled := true
	for _, e := range entries {
		p, keep := e.settle()
		if p.Reason != "" {
			problems = append(problems, p)
		}
		settled = settled && !keep
	}
	return problems, settled
}

func dropLegacyPendingSidecars(ctx context.Context, st *store.Store, key string) error {
	if err := st.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		return q.DeleteMetadataCache(ctx, key)
	}); err != nil {
		return fmt.Errorf("drop %s: %w", key, err)
	}
	return nil
}

// settle reports what is left of one planned subtitle transfer, and whether
// its download must stay in the client for it.
func (e legacyPendingSidecar) settle() (fsjournal.Problem, bool) {
	digest := e.SourceSHA256
	if digest == "" {
		digest = e.MoveSourceSHA256
	}
	_, srcErr := os.Lstat(e.SourcePath)
	sourceGone := errors.Is(srcErr, fs.ErrNotExist)
	if srcErr != nil && !sourceGone {
		return fsjournal.Problem{Path: e.DestPath, Reason: fmt.Sprintf(
			"cannot inspect subtitle %q: %v; the download stays in its client until it can", e.SourcePath, srcErr)}, true
	}
	if digest != "" && plainSHA256(e.DestPath) == digest {
		if sourceGone || plainSHA256(e.SourcePath) == digest {
			return fsjournal.Problem{}, false
		}
		return fsjournal.Problem{Path: e.DestPath, Reason: fmt.Sprintf(
			"subtitle %q in the download differs from the one installed at %q; copy it beside its video if it belongs there, or remove it from the download; the download stays in its client until then",
			e.SourcePath, e.DestPath)}, true
	}
	// The scheduler moved an existing subtitle here before installing its
	// replacement.
	backup := suffixedPathForDest(filepath.Clean(e.DestPath), BackupFileSuffix)
	_, destErr := os.Lstat(e.DestPath)
	if _, err := os.Lstat(backup); err == nil && errors.Is(destErr, fs.ErrNotExist) {
		return fsjournal.Problem{Path: e.DestPath, Reason: fmt.Sprintf(
			"an interrupted subtitle replacement left the previous subtitle at %q; renaming it to %q restores it, but the download stays in its client until the backup is resolved and %q is installed there or no longer in the download",
			backup, e.DestPath, e.SourcePath)}, true
	}
	if sourceGone {
		// A download folder that is not there may be on a volume that is not
		// mounted yet: the subtitle is not known to be gone.
		if _, err := os.Stat(filepath.Dir(e.SourcePath)); err != nil {
			return fsjournal.Problem{Path: e.DestPath, Reason: fmt.Sprintf(
				"the download folder of subtitle %q is not available (%v); it is checked again while its download is polled", e.SourcePath, err)}, true
		}
		return fsjournal.Problem{Path: e.DestPath, Reason: fmt.Sprintf("subtitle %q was not installed and is no longer in the download", e.SourcePath)}, false
	}
	return fsjournal.Problem{Path: e.DestPath, Reason: fmt.Sprintf(
		"subtitle %q was not installed; copy it beside its video if it belongs there, or remove it from the download; the download stays in its client until then", e.SourcePath)}, true
}

// LegacySubtitleTransfersPending reports whether startup kept a subtitle
// transfer the scheduler planned for this client download before subtitles
// joined their video's journal group, and that is still unsettled. The
// download is not removed from its client while one is. A list whose
// subtitles have since been settled is dropped.
func LegacySubtitleTransfersPending(ctx context.Context, st *store.Store, clientID int64, downloadID string) (bool, error) {
	rows, err := listLegacyPendingSidecars(ctx, st.ReadQueries())
	if err != nil {
		return false, fmt.Errorf("list pending subtitle transfers: %w", err)
	}
	want := strings.ToUpper(strings.TrimSpace(downloadID))
	for _, row := range rows {
		// The key is prefix + client + ":" + series + ":" + download ID.
		// A key that cannot be read may belong to any download.
		parts := strings.SplitN(strings.TrimPrefix(row.CacheKey, legacyPendingSidecarsPrefix), ":", 3)
		if len(parts) != 3 || parts[0] != strconv.FormatInt(clientID, 10) && !isDecimal(parts[0]) {
			return true, nil
		}
		if parts[0] != strconv.FormatInt(clientID, 10) || strings.ToUpper(strings.TrimSpace(parts[2])) != want {
			continue
		}
		if _, settled := settleLegacyPendingSidecars(row); !settled {
			return true, nil
		}
		if err := dropLegacyPendingSidecars(ctx, st, row.CacheKey); err != nil {
			return true, err
		}
	}
	return false, nil
}

func isDecimal(s string) bool {
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}

// plainSHA256 is the hex SHA-256 of a regular file's content, or "".
func plainSHA256(path string) string {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// holdsDigest returns why the regular file at path does not hold digest.
func holdsDigest(ctx context.Context, path, digest string) string {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Sprintf("%q: %v", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("%q is not a regular file", path)
	}
	got, err := computeFileContentHash(ctx, path, info)
	if err != nil {
		return fmt.Sprintf("%q: %v", path, err)
	}
	if got != digest {
		return fmt.Sprintf("%q changed since the cleanup was recorded", path)
	}
	return ""
}

// nearestExistingDir returns dir, or its nearest ancestor that exists.
func nearestExistingDir(dir string) string {
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		if _, err := os.Lstat(p); err == nil || filepath.Dir(p) == p {
			return p
		}
	}
}

// mayExist reports whether path may exist; an error inspecting it is
// not proof of absence, so it counts as existing.
func mayExist(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// sourceHolds reads the file at path once: found when it exists, other when
// it is a regular file proven to be another file than the one recorded as
// id, a different inode holding content other than its digest, and why
// when it exists and is not proven either way or not a regular file. The
// recorded inode with other content is the original edited in place, whose
// bytes the keeper does not hold.
func sourceHolds(ctx context.Context, path string, id fileIdentity) (found, other bool, why string) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, false, ""
	case err != nil:
		return false, false, fmt.Sprintf("inspect %q: %v", path, err)
	case !info.Mode().IsRegular():
		return true, false, fmt.Sprintf("%q is not a regular file", path)
	}
	got, err := computeFileContentHash(ctx, path, info)
	if err != nil {
		return true, false, fmt.Sprintf("%q: %v", path, err)
	}
	if got == id.ContentHash {
		return true, false, ""
	}
	if !otherInode(statSysID(info), id.SysID) {
		return true, false, fmt.Sprintf("%q changed since its cleanup was recorded and is not proven to be another file; move or delete it to release the cleanup", path)
	}
	return true, true, ""
}

// otherInode reports whether the "dev:ino" identities a and b are proven
// to be different files: the same device, another inode. A device number
// a remount may change, as NFS and FUSE assign one per mount, proves
// nothing on its own.
func otherInode(a, b string) bool {
	aDev, aIno, aok := strings.Cut(a, ":")
	bDev, bIno, bok := strings.Cut(b, ":")
	return aok && bok && aDev == bDev && aIno != bIno
}

// foundHolding reports whether any of paths exists, and returns why when the
// first that does not hold digest.
func foundHolding(ctx context.Context, digest string, paths ...string) (bool, string) {
	for _, path := range paths {
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return false, fmt.Sprintf("inspect %q: %v", path, err)
		}
		return true, holdsDigest(ctx, path, digest)
	}
	return false, ""
}

func rootOf(roots []string, path string) string {
	best := ""
	for _, r := range roots {
		r = filepath.Clean(r)
		if (path == r || isWithinDir(r, path)) && len(r) > len(best) {
			best = r
		}
	}
	return best
}

// legacyRecycleBase mirrors logical below root inside bin.
func legacyRecycleBase(root, logical, bin string) string {
	rel, err := filepath.Rel(root, logical)
	if err != nil {
		return filepath.Join(bin, filepath.Base(logical))
	}
	return filepath.Join(bin, rel)
}

// freeRecycleTarget returns target, or when it is taken, target with a
// timestamp before its extension that fits the name limit, as the old code
// did. An entry is taken when it exists or reserved says so. A taken entry
// is never reused: nothing proves it is this file.
func (imp *Importer) freeRecycleTarget(target string, reserved func(string) bool) (string, error) {
	ext := filepath.Ext(target)
	stamp := imp.cfg.Clock().UTC().UnixNano()
	candidate := target
	for i := int64(0); ; i++ {
		if _, err := os.Lstat(candidate); errors.Is(err, fs.ErrNotExist) && !reserved(candidate) {
			return candidate, nil
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("inspect recycle bin entry %q: %w", candidate, err)
		}
		candidate = suffixedPathForDest(strings.TrimSuffix(target, ext), fmt.Sprintf(".%d%s", stamp+i, ext))
	}
}

type legacyRecycle struct {
	hold, copy string
	copyID     fsjournal.Identity
}

// legacyRecycleHold finds the original a cross-device recycle of the old
// code parked for the replaced file a recorded at src, and the copy it left
// in the bin. The old code parked the original beside src, in the hold of a
// source action for that copy, so the hold's name proves which copy it was:
// the copy is looked for wherever the old code could have named it, under
// any root folder holding the file and with the bin as configured or as it
// resolved. A parked original whose copy is not proven is kept.
func (p legacyPlan) legacyRecycleHold(ctx context.Context, a pendingCleanupAction, src, logical, bin string) (*legacyRecycle, string) {
	dir, base := filepath.Dir(src), filepath.Base(src)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ""
	} else if err != nil {
		return nil, fmt.Sprintf("read %q: %v", dir, err)
	}
	// held are the holds with an original parked in them; the others may
	// be ones the old code unlinked its original from and stopped before
	// removing. Only a hold whose name this action derives is listed, so an
	// unrelated hold the service cannot read stops nothing.
	var held, others []string
	for _, e := range entries {
		if !e.IsDir() || !fsjournal.IsHoldDir(e.Name()) {
			continue
		}
		holdDir := filepath.Join(dir, e.Name())
		if _, err := os.Lstat(filepath.Join(holdDir, base)); err == nil {
			held = append(held, e.Name())
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Sprintf("inspect hold %q: %v", holdDir, err)
		}
		others = append(others, e.Name())
	}
	if len(held) == 0 && len(others) == 0 {
		return nil, ""
	}
	copies, why := p.legacyRecycleCopies(logical, bin)
	if why != "" {
		if len(held) == 0 {
			// No original is parked, so there is nothing to prove: an
			// empty hold the copies could have owned is left alone.
			return nil, ""
		}
		return nil, why
	}
	for _, copied := range copies {
		for _, spelling := range uniquePaths(src, physicalPath(src)) {
			name := filepath.Base(filepath.Dir(newPendingCleanupAction(pendingCleanupKindSource, "", 0, nil, spelling, copied, a.Identity).sourceHoldPath(spelling)))
			parked := slices.Contains(held, name)
			if !parked {
				if !slices.Contains(others, name) {
					continue
				}
				inside, err := os.ReadDir(filepath.Join(dir, name))
				if err != nil {
					return nil, fmt.Sprintf("read hold %q: %v", filepath.Join(dir, name), err)
				}
				if len(inside) > 0 {
					continue
				}
			}
			hold := filepath.Join(dir, name, base)
			if !parked {
				// Only a copy that proves the original reached the bin
				// owns an empty hold; replay checks it and removes the hold.
				if why := holdsDigest(ctx, copied, a.Identity.ContentHash); why != "" {
					continue
				}
			} else if why := holdsDigest(ctx, hold, a.Identity.ContentHash); why != "" {
				return nil, "parked original " + why
			}
			if why := holdsDigest(ctx, copied, a.Identity.ContentHash); why != "" {
				return nil, "recycle copy " + why
			}
			id, err := captureFileIdentity(ctx, copied)
			if err != nil {
				return nil, fmt.Sprintf("inspect recycle copy %q: %v", copied, err)
			}
			return &legacyRecycle{hold: hold, copy: copied, copyID: fsjournal.Identity(id)}, ""
		}
	}
	if len(held) == 0 {
		return nil, ""
	}
	return nil, fmt.Sprintf("an original of %q is parked in %q and no recycle copy of it is proven", src, filepath.Join(dir, held[0]))
}

// legacyRecycleCopies lists the bin entries the old code could have copied
// the file at logical to, each named as it resolves: the mirrored path, or
// beside it with a timestamp.
func (p legacyPlan) legacyRecycleCopies(logical, bin string) ([]string, string) {
	if bin == "" {
		return nil, ""
	}
	var out []string
	for _, l := range uniquePaths(logical, physicalPath(logical)) {
		for _, r := range p.roots {
			if r = filepath.Clean(r); !isWithinDir(r, l) {
				continue
			}
			for _, b := range uniquePaths(bin, physicalPath(bin)) {
				target := legacyRecycleBase(r, l, b)
				ext := filepath.Ext(target)
				stem := filepath.Base(strings.TrimSuffix(target, ext))
				entries, err := os.ReadDir(filepath.Dir(target))
				if errors.Is(err, fs.ErrNotExist) {
					continue
				} else if err != nil {
					return nil, fmt.Sprintf("read recycle bin %q: %v", filepath.Dir(target), err)
				}
				resolved := physicalPath(filepath.Dir(target))
				for _, e := range entries {
					name := e.Name()
					if name != filepath.Base(target) && (!strings.HasPrefix(name, stem+".") || !strings.HasSuffix(name, ext)) {
						continue
					}
					if c := filepath.Join(resolved, name); !slices.Contains(out, c) {
						out = append(out, c)
					}
				}
			}
		}
	}
	return out, ""
}

func uniquePaths(paths ...string) []string {
	var out []string
	for _, p := range paths {
		if p = filepath.Clean(p); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// boundVideoChanged fails when the episode video a legacy subtitle cleanup
// was recorded for is no longer installed and linked as recorded: the
// cleanup's permission came from that video.
func (p legacyPlan) boundVideoChanged(ctx context.Context, media fsjournal.Media, lib legacyLibrary, v *episodeVideoBinding, proofs videoProofs) error {
	if v.SeriesID != media.ID {
		return errVideoUnbound
	}
	return proofs.verify(ctx, p.imp.store, filepath.Clean(lib.dir), v)
}

// recycleBins are the bins serving recycles replaced files into, with the
// error that kept each from being resolved.
type recycleBins struct {
	movie, series       string
	movieErr, seriesErr error
}

func (b recycleBins) of(media fsjournal.Media) string {
	if media.Type == fsjournal.MediaSeries {
		return b.series
	}
	return b.movie
}

func (b recycleBins) errOf(media fsjournal.Media) error {
	if media.Type == fsjournal.MediaSeries {
		return b.seriesErr
	}
	return b.movieErr
}

func (b recycleBins) err() error {
	if b.seriesErr == b.movieErr {
		return b.movieErr
	}
	return errors.Join(b.movieErr, b.seriesErr)
}

// recycleBins resolves the bins as serving does: movies use the configured
// bin or the media management setting; series use the TV media management
// setting when it names one, even as empty, and the movie bin otherwise.
func (imp *Importer) recycleBins(ctx context.Context) recycleBins {
	q := imp.store.ReadQueries()
	var bins recycleBins
	bins.movie = strings.TrimSpace(imp.cfg.RecycleBinPath)
	if bins.movie == "" {
		bins.movie, bins.movieErr = MovieRecycleBin(ctx, q)
	}
	bins.series, bins.seriesErr = SeriesRecycleBin(ctx, q, bins.movie, bins.movieErr)
	return bins
}

// SeriesRecycleBin returns the recycle bin serving recycles series files
// into. A TV media management setting that sets a recycle bin field, even
// to an empty string, decides it: empty disables recycling, so deleted
// series files are removed for good. Only when neither TV field is set does
// it return movieBin and movieErr, the error resolving the movie bin met.
func SeriesRecycleBin(ctx context.Context, q *sqlc.Queries, movieBin string, movieErr error) (string, error) {
	row, err := q.GetSetting(ctx, "tv_mediamanagement")
	if errors.Is(err, sql.ErrNoRows) || err == nil && strings.TrimSpace(row.ValueJson) == "" {
		return movieBin, movieErr
	} else if err != nil {
		return "", fmt.Errorf("read tv_mediamanagement setting: %w", err)
	}
	var tv struct {
		RecycleBin     *string `json:"recycleBin"`
		RecycleBinPath *string `json:"recycleBinPath"`
	}
	if err := json.Unmarshal([]byte(row.ValueJson), &tv); err != nil {
		return "", fmt.Errorf("unmarshal tv_mediamanagement setting: %w", err)
	}
	switch {
	case tv.RecycleBinPath != nil:
		return strings.TrimSpace(*tv.RecycleBinPath), nil
	case tv.RecycleBin != nil:
		return strings.TrimSpace(*tv.RecycleBin), nil
	}
	return movieBin, movieErr
}

// MovieRecycleBin returns the recycle bin configured in the media
// management settings, which serving uses for movie imports.
func MovieRecycleBin(ctx context.Context, q *sqlc.Queries) (string, error) {
	row, err := q.GetSetting(ctx, "mediamanagement")
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read mediamanagement setting: %w", err)
	}
	var mm struct {
		RecycleBin     string `json:"recycleBin"`
		RecycleBinPath string `json:"recycleBinPath"`
	}
	if strings.TrimSpace(row.ValueJson) == "" {
		return "", nil
	}
	if err := json.Unmarshal([]byte(row.ValueJson), &mm); err != nil {
		return "", fmt.Errorf("unmarshal mediamanagement setting: %w", err)
	}
	if p := strings.TrimSpace(mm.RecycleBinPath); p != "" {
		return p, nil
	}
	return strings.TrimSpace(mm.RecycleBin), nil
}

// ErrLegacyCleanupPending means a movie or series still has cleanup the
// pre-journal importer recorded and startup could not convert. Its files
// are not changed until the user resolves it.
var ErrLegacyCleanupPending = errors.New("unconverted pre-journal cleanup is pending")

// checkLegacyCleanupConverted fails while the media still has a legacy
// cleanup record, or a movie a legacy folder move record: one startup kept
// because it could not read, convert or finish it. Until then the movie
// may name a folder its files are not in.
func (imp *Importer) checkLegacyCleanupConverted(ctx context.Context, media fsjournal.Media) error {
	prefixes := []string{legacyMovieCleanupPrefix, legacyMovieMovePrefix}
	if media.Type == fsjournal.MediaSeries {
		prefixes = []string{legacySeriesCleanupPrefix}
	}
	for _, prefix := range prefixes {
		key := prefix + strconv.FormatInt(media.ID, 10)
		_, err := imp.store.ReadQueries().GetSetting(ctx, key)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return fmt.Errorf("read %s: %w", key, err)
		}
		return fmt.Errorf("%w: %s; see the startup report", ErrLegacyCleanupPending, key)
	}
	return nil
}

// containedNative resolves target as EnsureContained does and requires it
// in bin, but takes only the native separator for one: a literal backslash
// is part of a name on Linux and macOS, as MkdirAllSynced takes it.
func containedNative(bin, target string) (string, error) {
	for _, p := range []string{bin, target} {
		if hasNativeParentStep(p) {
			return "", fmt.Errorf("%w: '..' segment in path %q", ErrPathTraversal, p)
		}
	}
	realBin, err := resolveBaseDir(bin)
	if err != nil {
		return "", err
	}
	resolved, err := resolvePathWithMissingTail(target)
	if err != nil {
		return "", err
	}
	if !isWithinDir(realBin, resolved) {
		return "", fmt.Errorf("%w: %q resolved to %q which is outside %q", ErrPathOutsideAllowedRoot, target, resolved, realBin)
	}
	return resolved, nil
}

// writableDir reports whether the service may add and remove entries in
// dir, with the effective credentials replay runs with.
func writableDir(dir string) bool {
	return unix.Faccessat(unix.AT_FDCWD, dir, unix.W_OK|unix.X_OK, unix.AT_EACCESS) == nil
}

// retirable reports why replay could not retire the file at path: park it
// in a hold beside it, which a sticky directory may refuse for an entry the
// service does not own, and flush that directory.
func retirable(path string) error {
	if reason, err := fsjournal.Unremovable(path, sameMountAs); err != nil {
		return err
	} else if reason != "" {
		return errors.New(reason)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	return syncableDir(dir)
}

// replayableDir reports why replay could not rename an entry out of dir
// and flush it.
func replayableDir(dir string) error {
	if !writableDir(dir) {
		return fmt.Errorf("%q cannot be written to", dir)
	}
	return syncableDir(dir)
}

// syncableKeeperDir checks that the directory holding keeper, resolved,
// can be flushed.
func syncableKeeperDir(keeper string) error {
	dir, err := filepath.EvalSymlinks(filepath.Dir(keeper))
	if err != nil {
		return err
	}
	return syncableDir(dir)
}

// syncableDir reports why the journal could not flush dir: replay creates
// or renames an entry there and must make it durable.
func syncableDir(dir string) error {
	d, err := fsjournal.OS{}.OpenDir(dir, ".")
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
