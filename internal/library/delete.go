package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// deletion is a catalog change and the file, or the folder when folder is
// set, it deletes from disk: target, below one of roots, moved into bin
// when one is set.
type deletion struct {
	st     *store.Store
	fs     fsjournal.FS
	clock  func() time.Time
	lock   *fsjournal.MediaLock
	roots  []string
	bin    string
	target string
	folder bool
	commit func(q *sqlc.Queries) error
}

// run commits the catalog change first, in a journal group, and deletes
// target once that commit lands, so a crash never leaves a catalogued file
// missing; recovery finishes a delete the commit started. A folder goes
// file by file, then its directories, deepest first. A target already gone
// is only committed. Before the commit it refuses a target outside roots,
// whatever the bin holds, and one the service could not remove. Once
// committed, the delete has happened: a cleanup that could not finish is
// logged and left to recovery, and a file the journal refused to move is
// reported.
func (d deletion) run(ctx context.Context) error {
	info, err := os.Lstat(d.target)
	if errors.Is(err, fs.ErrNotExist) {
		return d.st.WithDurableTx(ctx, d.commit)
	} else if err != nil {
		return fmt.Errorf("delete %q: %w", d.target, err)
	}
	switch {
	case d.folder && !info.IsDir():
		return fmt.Errorf("refusing to delete %q: it is not a folder", d.target)
	case !d.folder && !info.Mode().IsRegular():
		return fmt.Errorf("refusing to delete %q: it is not a regular file", d.target)
	}
	if _, _, err := importer.EnsureContainedInAny(d.roots, d.target); err != nil {
		return fmt.Errorf("delete %q: %w", d.target, err)
	}
	if reason, err := fsjournal.Unremovable(d.target, fsjournal.SameMount); err != nil {
		return fmt.Errorf("delete %q: %w", d.target, err)
	} else if reason != "" {
		return fmt.Errorf("refusing to delete %q: %s", d.target, reason)
	}
	roots := d.roots
	var opts []fsjournal.OpOption
	if d.bin != "" {
		// The journal never creates a root; make the bin durable first.
		if err := importer.MkdirAllSynced(d.fs, d.bin); err != nil {
			return fmt.Errorf("create recycle bin: %w", err)
		}
		opts = append(opts, fsjournal.RecycleTo(d.bin))
		roots = append(roots[:len(roots):len(roots)], d.bin)
	}
	j := fsjournal.New(d.st, d.fs, fsjournal.WithRoots(roots...), fsjournal.WithClock(d.clock))
	committed, err := runGroup(ctx, j, d.lock, d.commit, func(g *fsjournal.Group) (func() error, error) {
		if !d.folder {
			g.Remove(d.target, opts...)
			return nil, nil
		}
		return nil, planTreeRemoval(g, d.target, opts)
	})
	var catalogErr catalogError
	switch {
	case committed && errors.Is(err, errKept):
		return fmt.Errorf("deleted from the catalog but kept %q: %w", d.target, err)
	case committed:
		if err != nil {
			slog.WarnContext(ctx, "deleted from the catalog; removing its files from disk waits for recovery",
				slog.String("path", d.target), slog.Any("error", err))
		}
		return nil
	case errors.As(err, &catalogErr) && !errors.Is(err, errRollbackUnresolved):
		return catalogErr.err
	default:
		return err
	}
}

// planTreeRemoval adds the removal of every file below root to g, then of
// each directory, root last. It refuses a tree holding anything but
// regular files and directories, which the journal cannot verify.
func planTreeRemoval(g *fsjournal.Group, root string, opts []fsjournal.OpOption) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			dirs = append(dirs, path)
		case d.Type().IsRegular():
			g.Remove(path, opts...)
		default:
			return fmt.Errorf("refusing to delete %q: %q is not a regular file", root, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		g.RemoveDir(dirs[i])
	}
	return nil
}

// recycleBin resolves a configured recycle bin, "" when none is set. A
// relative bin is below the working directory, as imports have always
// taken it; it is joined without cleaning, so a parent step in it is still
// refused rather than resolved lexically.
func recycleBin(bin string, err error) (string, error) {
	if err != nil || bin == "" || filepath.IsAbs(bin) {
		return bin, err
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve recycle bin %q: %w", bin, err)
	}
	return wd + string(filepath.Separator) + bin, nil
}
