package library

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// openOpsUnder returns the media other than self whose open journal ops
// change a path at or below path: a committed delete whose cleanup is
// still pending, for one, removes files there once it is replayed. An open
// folder move above path counts too: its rollback moves path away. Paths
// are compared as written, with symlinks resolved, and by directory
// identity, which also matches a case alias on a case-insensitive volume.
func openOpsUnder(ctx context.Context, st *store.Store, path string, self fsjournal.Media) ([]fsjournal.Media, error) {
	return openOpsIn(ctx, st.ReadQueries(), path, self)
}

// refuseOpsUnder fails, in the write transaction that adds a catalog entry
// at path or moves self there, while another media's journal op still
// changes files there: a delete that committed after the early check
// looked would otherwise be replayed under the new entry.
func refuseOpsUnder(ctx context.Context, q *sqlc.Queries, path string, self fsjournal.Media) error {
	others, err := openOpsIn(ctx, q, path, self)
	if err != nil {
		return err
	}
	if len(others) > 0 {
		return fmt.Errorf("%w: unfinished file operations of %s still change files under %q", ErrInvalidRootFolder, others[0], path)
	}
	return nil
}

func openOpsIn(ctx context.Context, q *sqlc.Queries, path string, self fsjournal.Media) ([]fsjournal.Media, error) {
	if path == "" {
		return nil, nil
	}
	rows, err := q.ListOpenFileOps(ctx)
	if err != nil {
		return nil, fmt.Errorf("list open file operations: %w", err)
	}
	dir := newPathKey(path)
	var out []fsjournal.Media
	seen := map[fsjournal.Media]bool{}
	for _, r := range rows {
		m := fsjournal.Media{Type: fsjournal.MediaType(r.MediaType), ID: r.MediaID}
		if m == self || seen[m] {
			continue
		}
		// The paths the op writes: a place only reads its source, and a
		// retire or remove_source only reads its keeper, which the op that
		// placed it records as a row of its own. A move's removal of its
		// source is a remove_source row too.
		paths := []string{r.Src, r.Dst, r.RecycleTo}
		switch fsjournal.Kind(r.Kind) {
		case fsjournal.KindPlace:
			paths[0] = ""
		case fsjournal.KindRetire, fsjournal.KindRemoveSource:
			paths[1] = ""
		}
		for _, p := range paths {
			if p == "" {
				continue
			}
			op := newPathKey(p)
			if op.within(dir) || r.Kind == string(fsjournal.KindMoveDir) && dir.within(op) {
				seen[m] = true
				out = append(out, m)
				break
			}
		}
	}
	return out, nil
}

// pathKey is a path as written, with its symlinks resolved, and the
// directories its existing ancestors are, nearest first.
type pathKey struct {
	spellings []string
	ancestors []os.FileInfo
}

func newPathKey(path string) pathKey {
	k := pathKey{spellings: []string{filepath.Clean(path)}}
	if resolved, err := resolveWithMissingTail(path); err == nil && resolved != k.spellings[0] {
		k.spellings = append(k.spellings, resolved)
	}
	for d := k.spellings[len(k.spellings)-1]; ; d = filepath.Dir(d) {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			k.ancestors = append(k.ancestors, info)
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return k
}

// within reports whether k is dir or below it.
func (k pathKey) within(dir pathKey) bool {
	for _, p := range k.spellings {
		for _, d := range dir.spellings {
			if within(p, d) {
				return true
			}
		}
	}
	// dir exists: k is below it when one of k's existing folders is it.
	if len(dir.ancestors) == 0 || !dir.exists() {
		return false
	}
	for _, a := range k.ancestors {
		if os.SameFile(a, dir.ancestors[0]) {
			return true
		}
	}
	return false
}

// exists reports whether the folder k names is there itself, not only an
// ancestor of it.
func (k pathKey) exists() bool {
	info, err := os.Stat(k.spellings[len(k.spellings)-1])
	return err == nil && len(k.ancestors) > 0 && os.SameFile(info, k.ancestors[0])
}

// settleOpsUnder finishes the open journal groups of other media that
// change files at or below path, so a new catalog entry there cannot be
// undone by their replay. It fails while any is still open.
func settleOpsUnder(ctx context.Context, st *store.Store, fsys fsjournal.FS, clock func() time.Time, path string, self fsjournal.Media) error {
	others, err := openOpsUnder(ctx, st, path, self)
	if err != nil || len(others) == 0 {
		return err
	}
	roots, err := configuredRootFolders(ctx, st)
	if err != nil {
		return err
	}
	j := fsjournal.New(st, fsys, fsjournal.WithRoots(roots...), fsjournal.WithClock(clock))
	// kept collects the final refusals under path of every media settled,
	// so one media's report does not leave the others unsettled.
	var kept, failed error
	for _, m := range others {
		// A refusal one media's settle closed is reported with any other's
		// failure, whichever comes first: it is final, so no retry would
		// report it again. Every media is settled before either returns.
		lock, err := fsjournal.LockMedia(ctx, st, m)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		report, err := j.Settle(ctx, lock)
		lock.Unlock()
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%w: unfinished file operations of %s under %q: %w", ErrInvalidRootFolder, m, path, errors.Join(err, problemsError(report.Problems))))
			continue
		}
		// A refusal the settle closed is final: no later settle reports it,
		// and nothing of it is left to run. The settle finished every group
		// of m; a refusal elsewhere is logged, not charged to this path.
		dir := newPathKey(path)
		var here, elsewhere []fsjournal.Problem
		for _, p := range report.Problems {
			if newPathKey(p.Path).within(dir) {
				here = append(here, p)
			} else {
				elsewhere = append(elsewhere, p)
			}
		}
		if len(elsewhere) > 0 {
			slog.WarnContext(ctx, "an earlier change kept files", slog.String("media", m.String()), slog.Any("problems", problemsError(elsewhere)))
		}
		if perr := problemsError(here); perr != nil {
			kept = errors.Join(kept, fmt.Errorf("%w: an earlier change of %s kept files under %q: %w", ErrInvalidRootFolder, m, path, perr))
		}
	}
	if err := errors.Join(kept, failed); err != nil {
		return err
	}
	if left, err := openOpsUnder(ctx, st, path, self); err != nil {
		return err
	} else if len(left) > 0 {
		return fmt.Errorf("%w: unfinished file operations of %s still change files under %q", ErrInvalidRootFolder, left[0], path)
	}
	return nil
}
