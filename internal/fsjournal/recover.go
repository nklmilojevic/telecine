package fsjournal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Report summarises what recovery or a finished group did.
type Report struct {
	RolledBack    int
	RolledForward int
	// Problems lists safety refusals, which keep their files, and failures
	// that leave an operation open for retry (Retry is set).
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
// temp files under roots. Run it at startup before anything else touches
// files.
func Recover(ctx context.Context, st *store.Store, roots []string) (Report, error) {
	return New(st, OS{}).Recover(ctx, roots)
}

// Recover rolls back every group that never committed, rolls forward every
// group that did, then deletes stale temp files under roots. A group that
// fails on a filesystem error stays open and is listed with Retry problems;
// the others are still recovered, but Recover then returns ErrPending
// without sweeping temp files. Running it again changes nothing.
func (j *Journal) Recover(ctx context.Context, roots []string) (Report, error) {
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
	report.RemovedTemp, report.TempCleanupErr = j.removeStaleTemps(ctx, roots)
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
	groupID := rows[0].GroupID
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
		err := j.rollForward(ctx, groupID, ops, &report)
		if err == nil {
			report.RolledForward++
		}
		return report, err
	}
	err := j.rollBack(ctx, groupID, ops, &report)
	if err == nil {
		report.RolledBack++
	}
	return report, err
}

// removeStaleTemps deletes every regular *.telecine.tmp file under roots. No
// group is open once journal recovery has run, so none of them is in use. A
// root that fails does not stop the sweep of the others.
func (j *Journal) removeStaleTemps(ctx context.Context, roots []string) ([]string, error) {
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
			case e.Type().IsRegular() && strings.HasSuffix(e.Name(), TempFileSuffix):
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
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		root, err := resolveParentSteps(j.fs, root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("cleanup root %q: %w; not swept", root, err))
			continue
		}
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
	return removed, errors.Join(errs...)
}

// resolveParentSteps cleans path, resolving each ".." the way the kernel
// would: the parent of a real directory is its lexical parent, but a ".."
// after a symlink is refused rather than cleaned to the wrong directory. A
// relative path is resolved from the working directory. A trailing "/" or
// "/." is kept, so a root named that way still traverses a final symlink.
func resolveParentSteps(fsys FS, path string) (string, error) {
	slashed := filepath.ToSlash(path)
	follow := strings.HasSuffix(slashed, "/") || strings.HasSuffix(slashed, "/.")
	cur, err := resolveSteps(fsys, path)
	if err != nil || !follow || cur == string(filepath.Separator) {
		return cur, err
	}
	return cur + string(filepath.Separator), nil
}

func resolveSteps(fsys FS, path string) (string, error) {
	if !slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		return filepath.Clean(path), nil
	}
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return path, err
		}
		path = wd + string(filepath.Separator) + path
	}
	cur := string(filepath.Separator)
	for _, c := range strings.Split(filepath.ToSlash(path), "/") {
		switch c {
		case "", ".":
		case "..":
			info, err := fsys.Lstat(cur)
			if err != nil {
				return path, err
			}
			if !info.IsDir() {
				return path, fmt.Errorf("\"..\" follows %q, which is not a directory", cur)
			}
			cur = filepath.Dir(cur)
		default:
			cur = filepath.Join(cur, c)
		}
	}
	return cur, nil
}
