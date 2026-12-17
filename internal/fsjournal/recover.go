package fsjournal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Report summarises what recovery or a finished group did.
type Report struct {
	RolledBack    int
	RolledForward int
	// Problems lists safety refusals that keep files, and failures that
	// leave an operation open for a retry (Retry is set).
	Problems []Problem
	// RemovedTemp lists stale temp files Recover deleted.
	RemovedTemp []string
	// TempCleanupErr is set when the temp-file sweep failed part way.
	TempCleanupErr error
}

func (r *Report) merge(other Report) {
	r.RolledBack += other.RolledBack
	r.RolledForward += other.RolledForward
	r.Problems = append(r.Problems, other.Problems...)
}

// Recover finishes every open group on the real filesystem and deletes stale
// temp files under roots, which are also the only directories it changes.
// Run it at startup before anything else touches files.
func Recover(ctx context.Context, st *store.Store, roots []string) (Report, error) {
	return New(st, OS{}, WithRoots(roots...)).Recover(ctx)
}

// Recover rolls back every group that never committed, rolls forward every
// group that did, then deletes stale temp files under the journal's roots. A
// group that fails on a filesystem error stays open and is listed with Retry
// problems; the others are still recovered, but Recover then returns
// ErrPending without sweeping temp files. An op whose file is outside the
// roots or behind a symbolic link is refused: the file is kept and reported.
// Running it again changes nothing.
func (j *Journal) Recover(ctx context.Context) (Report, error) {
	rows, err := j.st.ReadQueries().ListOpenFileOps(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("list open file operations: %w", err)
	}
	var report Report
	var stuck []error
	for _, group := range groupRows(rows) {
		media := Media{Type: MediaType(group[0].MediaType), ID: group[0].MediaID}
		lock, err := LockMedia(ctx, j.st, media)
		if err != nil {
			return report, err
		}
		r, err := j.recoverGroup(ctx, group)
		lock.Unlock()
		report.merge(r)
		if errors.Is(err, ErrPending) {
			stuck = append(stuck, fmt.Errorf("group %s of %s: %w", group[0].GroupID, media, err))
			continue
		}
		if err != nil {
			return report, err
		}
	}
	if len(stuck) > 0 {
		// Serving must not start over an unfinished group; temp files stay
		// until every group is closed.
		return report, errors.Join(stuck...)
	}
	report.RemovedTemp, report.TempCleanupErr = j.removeStaleTemps(ctx)
	if err := ctx.Err(); err != nil {
		return report, err
	}
	return report, nil
}

// recoverMedia finishes the open groups of one media. The caller holds its lock.
func (j *Journal) recoverMedia(ctx context.Context, media Media) (Report, error) {
	rows, err := j.st.ReadQueries().ListOpenFileOpsForMedia(ctx, sqlc.ListOpenFileOpsForMediaParams{
		MediaType: string(media.Type),
		MediaID:   media.ID,
	})
	if err != nil {
		return Report{}, fmt.Errorf("list open file operations: %w", err)
	}
	var report Report
	for _, group := range groupRows(rows) {
		r, err := j.recoverGroup(ctx, group)
		report.merge(r)
		if err != nil {
			return report, err
		}
	}
	return report, nil
}

func groupRows(rows []sqlc.FileOp) [][]sqlc.FileOp {
	var groups [][]sqlc.FileOp
	for i, row := range rows {
		if i == 0 || row.GroupID != rows[i-1].GroupID {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], row)
	}
	return groups
}

func (j *Journal) recoverGroup(ctx context.Context, rows []sqlc.FileOp) (Report, error) {
	var report Report
	recorded, err := decodeRoots(rows)
	if err != nil {
		return report, err
	}
	groupID := rows[0].GroupID
	// Only the roots the open rows still act under must resolve as they
	// did; one only finished ops used may have changed since.
	recorded = usedRoots(recorded, rows)
	if j, err = j.includingRecorded(recorded); err != nil {
		// The group stays open for a later recovery; others still replay.
		first := rows[0]
		report.Problems = append(report.Problems, Problem{GroupID: groupID, Seq: first.Seq, Kind: Kind(first.Kind), Path: first.Src, Reason: err.Error(), Retry: true})
		return report, pending(err)
	}
	ops := make([]*op, 0, len(rows))
	committed := true
	for _, row := range rows {
		o, err := opFromRow(row)
		if err != nil {
			return report, err
		}
		if o.status == statusIntent {
			committed = false
		}
		ops = append(ops, o)
	}
	if committed {
		// A place op that already finished is not open any more, but it
		// still proves what the keeper of its remove_source holds.
		all, err := j.st.ReadQueries().ListFileOpsByGroup(ctx, groupID)
		if err != nil {
			return report, fmt.Errorf("list file operations of group %s: %w", groupID, err)
		}
		placed := make(map[[2]string]bool)
		for _, row := range all {
			if Kind(row.Kind) == KindPlace {
				placed[[2]string{row.Src, row.Dst}] = true
			}
		}
		for _, o := range ops {
			if o.kind == KindRemoveSource && placed[[2]string{o.src, o.dst}] {
				o.placedFromSrc = true
			}
		}
		err = j.rollForward(ctx, groupID, ops, &report)
		if err == nil {
			report.RolledForward++
		}
		return report, err
	}
	err = j.rollBack(ctx, groupID, ops, &report)
	if err == nil {
		report.RolledBack++
	}
	return report, err
}

// usedRoots keeps the recorded roots that some path of rows acts under:
// for each path, the root whose recorded or resolved spelling is its
// longest prefix, as the journal picks it. A broader root that merely
// contains a nested one's paths is not used by them.
func usedRoots(recorded []recordedRoot, rows []sqlc.FileOp) []recordedRoot {
	used := make([]bool, len(recorded))
	for _, row := range rows {
		for _, p := range []string{row.Src, row.Dst, row.HoldPath, row.RecycleTo} {
			if p == "" {
				continue
			}
			best, bestLen := -1, -1
			for i, r := range recorded {
				for _, base := range []string{filepath.Clean(r.Path), r.Real} {
					if _, ok := under(filepath.Clean(p), base); ok && len(base) > bestLen {
						best, bestLen = i, len(base)
					}
				}
			}
			if best >= 0 {
				used[best] = true
			}
		}
	}
	var out []recordedRoot
	for i, r := range recorded {
		if used[i] {
			out = append(out, r)
		}
	}
	return out
}

// preJournalSubtitleTemp is the name the subtitle writer gave its temp files
// before it ran on the journal.
var preJournalSubtitleTemp = regexp.MustCompile(`^\.telecine-sub-[0-9]+\.tmp$`)

// IsLegacySubtitleTempName reports whether name is a temp file name of the
// subtitle writer from before the journal, which startup sweeps.
func IsLegacySubtitleTempName(name string) bool { return preJournalSubtitleTemp.MatchString(name) }

// removeStaleTemps deletes every regular *.telecine.tmp file under roots,
// and every .telecine-sub-<digits>.tmp the subtitle writer left before it
// ran on the journal; that writer only ever renamed such a file into place.
// No group is open once journal recovery has run, so none of them is in
// use. A root that fails does not stop the sweep of the others.
func (j *Journal) removeStaleTemps(ctx context.Context) ([]string, error) {
	var removed []string
	var errs []error
	seen := make(map[string]struct{})
	var walk func(dir string) error
	walk = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := j.fs.ReadDir(dir)
		if err != nil {
			return err
		}
		swept := false
		defer func() {
			// A removal must survive a crash, or recovery is not complete.
			if swept {
				if err := syncDirs(j.fs, dir); err != nil {
					errs = append(errs, err)
				}
			}
		}()
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			switch {
			case e.IsDir() && IsHoldDir(e.Name()):
				// A hold's contents belong to the journal, whatever their names.
			case e.IsDir():
				if err := walk(p); err != nil {
					errs = append(errs, err)
				}
			case e.Type().IsRegular() && (strings.HasSuffix(e.Name(), TempFileSuffix) || IsLegacySubtitleTempName(e.Name())):
				if _, dup := seen[p]; dup {
					continue
				}
				if err := j.fs.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
					errs = append(errs, fmt.Errorf("remove stale temp file %q: %w", p, err))
					continue
				}
				seen[p] = struct{}{}
				swept = true
				removed = append(removed, p)
			}
		}
		return nil
	}
	for _, r := range j.roots {
		root := r.path
		info, ok, err := exists(j.fs, root)
		if err != nil {
			errs = append(errs, fmt.Errorf("stat cleanup root %q: %w", root, err))
			continue
		}
		if !ok || !info.IsDir() {
			continue
		}
		if err := walk(root); err != nil {
			errs = append(errs, err)
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
	}
	return removed, errors.Join(append([]error{j.rootErr}, errs...)...)
}
