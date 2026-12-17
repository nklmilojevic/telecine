package migrationfiles

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrRemovalPending means a migrated movie or episode file is one a
// committed delete or replacement has not finished removing, or one an
// uncommitted group published and can still undo: cataloguing it would
// leave a row the journal then takes the file from under.
var ErrRemovalPending = errors.New("a committed removal of the file has not finished")

// RefusePendingRemoval fails, in the migration's transaction and in its dry run, for a
// file a committed delete still removes. The journal records the file with
// its parent folders resolved, so the path is checked as the backup names
// it and with its parent's symlinks resolved; distinct hard links stay
// distinct entries.
func RefusePendingRemoval(ctx context.Context, q *sqlc.Queries, path string) error {
	paths := []string{path}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		if resolved := filepath.Join(dir, filepath.Base(path)); resolved != path {
			paths = append(paths, resolved)
		}
	}
	for _, p := range paths {
		n, err := q.CountCommittedRemovalsOfPath(ctx, p)
		if err != nil {
			return fmt.Errorf("check pending removals of %q: %w", p, err)
		}
		if n > 0 {
			return fmt.Errorf("%w: %q; migrate again once Telecine has finished it", ErrRemovalPending, path)
		}
		n, err = q.CountUndoableOpsCoveringPath(ctx, p)
		if err != nil {
			return fmt.Errorf("check unfinished file operations at %q: %w", p, err)
		}
		if n > 0 {
			return fmt.Errorf("%w: %q is the destination of an unfinished file operation; migrate again once Telecine has finished it", ErrRemovalPending, path)
		}
	}
	return nil
}
