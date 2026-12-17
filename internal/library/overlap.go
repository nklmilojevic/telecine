package library

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
)

// openOpsUnder returns the media other than self whose open journal ops
// change a path at or below path: a committed delete whose cleanup is
// still pending, for one, removes files there once it is replayed.
func openOpsUnder(ctx context.Context, st *store.Store, path string, self fsjournal.Media) ([]fsjournal.Media, error) {
	if path == "" {
		return nil, nil
	}
	rows, err := st.ReadQueries().ListOpenFileOps(ctx)
	if err != nil {
		return nil, fmt.Errorf("list open file operations: %w", err)
	}
	dirs := []string{filepath.Clean(path)}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != dirs[0] {
		dirs = append(dirs, resolved)
	}
	var out []fsjournal.Media
	seen := map[fsjournal.Media]bool{}
	for _, r := range rows {
		m := fsjournal.Media{Type: fsjournal.MediaType(r.MediaType), ID: r.MediaID}
		if m == self || seen[m] {
			continue
		}
		for _, d := range dirs {
			if (r.Src != "" && within(r.Src, d)) || (r.Dst != "" && within(r.Dst, d)) {
				seen[m] = true
				out = append(out, m)
				break
			}
		}
	}
	return out, nil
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
	for _, m := range others {
		lock, err := fsjournal.LockMedia(ctx, st, m)
		if err != nil {
			return err
		}
		_, err = j.Settle(ctx, lock)
		lock.Unlock()
		if err != nil {
			return fmt.Errorf("%w: unfinished file operations of %s under %q: %w", ErrInvalidRootFolder, m, path, err)
		}
	}
	if left, err := openOpsUnder(ctx, st, path, self); err != nil {
		return err
	} else if len(left) > 0 {
		return fmt.Errorf("%w: unfinished file operations of %s still change files under %q", ErrInvalidRootFolder, left[0], path)
	}
	return nil
}
