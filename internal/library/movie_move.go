package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/mounts"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrMovieMoveFailed wraps a failure to move a movie's folder on disk. The
// folder and the catalog are left as they were, unless the error also
// reports a rollback that did not finish, which recovery completes.
var ErrMovieMoveFailed = errors.New("move movie directory")

// errRollbackUnresolved marks a failed group whose rollback did not finish:
// its files are as recovery will find them, not as they were.
var errRollbackUnresolved = errors.New("rolling back the file operations did not finish")

// catalogError is the error a group's commit callback returned; the group
// rolled its files back.
type catalogError struct{ err error }

func (e catalogError) Error() string { return e.err.Error() }
func (e catalogError) Unwrap() error { return e.err }

// moveMovie moves the movie folder at oldPath to newPath as one journal
// group and runs commit in its commit transaction, so the folder and the
// catalog change together. A move within one filesystem renames the folder.
// Across filesystems it copies every file, keeping modes and modification
// times, and removes the source only after the commit. It reports false when
// there is nothing on disk to move, leaving the commit to the caller. An
// error from commit is returned as it is once the files are back; a move
// whose commit landed is reported as done even if removing its source has
// to wait for recovery.
func (s *Service) moveMovie(ctx context.Context, lock *fsjournal.MediaLock, movieID int64, oldPath, newPath string, commit func(q *sqlc.Queries) error) (bool, error) {
	if strings.TrimSpace(oldPath) == "" || strings.TrimSpace(newPath) == "" || filepath.Clean(oldPath) == filepath.Clean(newPath) {
		return false, nil
	}
	// A folder recovery could not verify is not the movie's to move.
	if err := RefuseUnverifiedMovieFolder(ctx, s.store.ReadQueries(), movieID, oldPath, newPath); err != nil {
		return false, err
	}
	from, to, err := s.ValidateStoredMovieMove(ctx, movieID, oldPath, newPath)
	if err != nil {
		return false, err
	}
	found, sameDir, err := checkMovieFolders(from, to)
	if err != nil || !found {
		return false, err
	}
	if sameDir {
		// Both paths name the folder already; only the catalog changes.
		return true, s.store.WithDurableTx(ctx, commit)
	}

	j, err := s.movieJournal(ctx)
	if err != nil {
		return false, err
	}
	committed, err := runGroup(ctx, j, lock, commit, func(g *fsjournal.Group) (func() error, error) {
		g.MoveDir(from, to)
		return nil, nil
	})
	if !committed && errors.Is(err, syscall.EXDEV) && !errors.Is(err, errRollbackUnresolved) {
		committed, err = runGroup(ctx, j, lock, commit, func(g *fsjournal.Group) (func() error, error) {
			return planTreeCopy(ctx, g, from, to)
		})
	}
	var catalogErr catalogError
	switch {
	case committed:
		if err != nil {
			slog.WarnContext(ctx, "moved the movie folder; removing what is left of the old one waits for the movie's next change or startup",
				slog.Int64("movie_id", movieID), slog.String("from", from), slog.String("to", to), slog.Any("error", err))
		}
		return true, nil
	case errors.As(err, &catalogErr) && !errors.Is(err, errRollbackUnresolved):
		return false, catalogErr.err
	default:
		return false, fmt.Errorf("%w: %w", ErrMovieMoveFailed, err)
	}
}

// checkMovieFolders checks, changing nothing, the folders a move of a
// movie folder from from to to uses: found is false when from is not
// there, which leaves nothing to move, and sameDir is true when both
// paths name the folder already, so only the catalog changes. A source
// that is not a directory, or another directory at to, is refused.
func checkMovieFolders(from, to string) (found, sameDir bool, err error) {
	fromInfo, err := os.Lstat(from)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("%w: %w", ErrMovieMoveFailed, err)
	}
	if !fromInfo.IsDir() {
		return false, false, fmt.Errorf("%w: source %q is not a directory", ErrMovieMoveFailed, from)
	}
	sameDir = from == to
	if toInfo, err := os.Lstat(to); err == nil {
		if !os.SameFile(fromInfo, toInfo) {
			return false, false, fmt.Errorf("%w: destination directory %q already exists", ErrMovieMoveFailed, to)
		}
		caseOnly := from != to && filepath.Dir(from) == filepath.Dir(to) && strings.EqualFold(filepath.Base(from), filepath.Base(to))
		sameDir = !caseOnly
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, false, fmt.Errorf("%w: %w", ErrMovieMoveFailed, err)
	}
	return true, sameDir, nil
}

// movieJournal returns the journal movie changes run on, over the root
// folders.
func (s *Service) movieJournal(ctx context.Context) (*fsjournal.Journal, error) {
	roots, err := configuredRootFolders(ctx, s.store)
	if err != nil {
		return nil, err
	}
	return s.journal(roots...), nil
}

// journal returns a journal that may change files under roots.
func (s *Service) journal(roots ...string) *fsjournal.Journal {
	return fsjournal.New(s.store, s.fs, fsjournal.WithRoots(roots...), fsjournal.WithClock(s.nowFn))
}

// SettleMovie finishes or undoes the open journal groups of the movie lock
// holds, such as a move whose source removal was interrupted, so nothing
// half done is read as the movie's state. It fails when the journal kept a
// file it could not finish or undo, such as a moved folder whose old place
// another directory took: the catalog may then name the wrong files.
func (s *Service) SettleMovie(ctx context.Context, lock *fsjournal.MediaLock) error {
	j, err := s.movieJournal(ctx)
	if err != nil {
		return err
	}
	report, err := j.Settle(ctx, lock)
	if err = errors.Join(err, problemsError(report.Problems)); err != nil {
		return fmt.Errorf("finish earlier file operations of %s: %w", lock.Media(), err)
	}
	return nil
}

// runGroup builds one group with plan, applies it, runs the check plan
// returns before the commit, commits it and finishes it. A failure before
// the commit rolls the group back; an error from commit comes back as a
// catalogError, and one the rollback met is joined as
// errRollbackUnresolved. Once the commit lands it reports committed, with
// any error finishing met, which recovery takes up, or errKept for a
// refusal, which nothing takes up.
func runGroup(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, commit func(q *sqlc.Queries) error, plan func(*fsjournal.Group) (func() error, error)) (committed bool, err error) {
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return false, err
	}
	defer func() {
		if committed {
			return
		}
		report, cerr := g.Close(context.WithoutCancel(ctx))
		if rerr := errors.Join(cerr, problemsError(report.Problems)); rerr != nil {
			err = errors.Join(err, fmt.Errorf("%w: %w", errRollbackUnresolved, rerr))
		}
	}()
	check, err := plan(g)
	if err != nil {
		return false, err
	}
	if err := g.Intend(ctx); err != nil {
		return false, err
	}
	if err := g.Apply(ctx); err != nil {
		return false, err
	}
	if check != nil {
		if err := check(); err != nil {
			return false, err
		}
	}
	var commitErr error
	if err := g.Commit(ctx, func(q *sqlc.Queries) error {
		commitErr = commit(q)
		return commitErr
	}); err != nil {
		if commitErr != nil {
			return false, catalogError{err}
		}
		return false, err
	}
	report, err := g.Finish(context.WithoutCancel(ctx))
	perr := problemsError(report.Problems)
	if slices.ContainsFunc(report.Problems, func(p fsjournal.Problem) bool { return !p.Retry }) {
		perr = fmt.Errorf("%w: %w", errKept, perr)
	}
	return true, errors.Join(err, perr)
}

// errKept marks a committed group the journal refused to finish: it closed
// the refused ops and kept their files, so nothing retries them.
var errKept = errors.New("kept files the journal refused to change")

// problemsError joins the problems a group reported, nil for none.
func problemsError(problems []fsjournal.Problem) error {
	var errs []error
	for _, p := range problems {
		errs = append(errs, errors.New(p.String()))
	}
	return errors.Join(errs...)
}

// planTreeCopy adds the ops that copy the tree at from to to and remove the
// source after the commit: a directory for each directory, with its mode, a
// copy for each file, with its mode and modification time, then the source
// files and directories, deepest last. The returned check refuses copies
// that lost an ACL, extended attributes or ownership.
func planTreeCopy(ctx context.Context, g *fsjournal.Group, from, to string) (func() error, error) {
	parent := filepath.Dir(from)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return nil, err
	}
	// The folder itself must be on its parent's mount too: a mount point
	// cannot be removed once its files are.
	checker, err := mounts.NewChecker(parent, parentInfo)
	if err != nil {
		return nil, fmt.Errorf("verify mount boundary for %q: %w", parent, err)
	}
	if err := removableFrom(parent, parentInfo, from); err != nil {
		return nil, err
	}
	if err := validateCrossDeviceSource(ctx, from, checker.SameMount); err != nil {
		return nil, err
	}
	var dirs []string
	var pairs [][2]string
	err = filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		pairs = append(pairs, [2]string{path, dst})
		if d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			g.MakeDir(dst, fsjournal.DirMode(info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)))
			dirs = append(dirs, path)
			return nil
		}
		g.Place(path, dst, fsjournal.PlaceCopy|fsjournal.PreserveMeta)
		g.RemoveSource(path, dst)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		g.RemoveDir(dirs[i])
	}
	return func() error {
		for _, p := range pairs {
			if err := verifyCopyAccess(p[0], p[1]); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// removableFrom refuses a source folder the service could not remove from
// parent once its files were copied: a parent it cannot write and search,
// or a sticky parent where it owns neither the parent nor the folder.
func removableFrom(parent string, parentInfo fs.FileInfo, folder string) error {
	if unix.Access(parent, unix.W_OK|unix.X_OK) != nil {
		return fmt.Errorf("refusing to copy %q: its parent %q does not let the service remove it", folder, parent)
	}
	euid := os.Geteuid()
	if parentInfo.Mode()&fs.ModeSticky == 0 || euid == 0 {
		return nil
	}
	info, err := os.Lstat(folder)
	if err != nil {
		return err
	}
	owner := func(fi fs.FileInfo) int {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return int(st.Uid)
		}
		return -1
	}
	if owner(parentInfo) != euid && owner(info) != euid {
		return fmt.Errorf("refusing to copy %q: the sticky directory %q only lets its owner or the folder's remove it", folder, parent)
	}
	return nil
}

// validateCrossDeviceSource refuses a tree a copy cannot reproduce: a
// symlink, a special file, a mount, or a directory its owner cannot
// read, write and search, which the copy could not fill and the source
// removal could not empty.
func validateCrossDeviceSource(ctx context.Context, root string, sameMount func(string, fs.FileInfo) (bool, error)) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		same, err := sameMount(path, info)
		if err != nil {
			return fmt.Errorf("verify mount boundary for %q: %w", rel, err)
		}
		if !same {
			return fmt.Errorf("refusing to copy %q: it is a mount point or below one", path)
		}
		mode := info.Mode()
		switch {
		case mode&fs.ModeSymlink != 0:
			return fmt.Errorf("refusing to copy symlink %q", rel)
		case mode.IsDir():
			if mode.Perm()&0o700 != 0o700 {
				return fmt.Errorf("refusing to copy directory %q with mode %s: its owner must read, write and search it", rel, mode.Perm())
			}
			return nil
		case mode.IsRegular():
			return nil
		default:
			return fmt.Errorf("refusing to copy unsupported non-regular file %q (%s)", rel, mode.Type())
		}
	})
}

func verifyCopyAccess(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Open(dst)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	if err := fsjournal.VerifyCopyAccess(in, out); err != nil {
		return fmt.Errorf("cannot copy %q without preserving filesystem metadata; use a same-filesystem move: %w", src, err)
	}
	return nil
}
