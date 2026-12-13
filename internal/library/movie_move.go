package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/mounts"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrMovieMoveFailed wraps a failure to move a movie's folder on disk. The
// folder and the catalog are left as they were.
var ErrMovieMoveFailed = errors.New("move movie directory")

// moveMovie moves the movie folder at oldPath to newPath as one journal
// group and runs commit in its commit transaction, so the folder and the
// catalog change together. A move within one filesystem renames the folder.
// Across filesystems it copies every file, keeping modes and modification
// times, and removes the source only after the commit. It reports false when
// there is nothing on disk to move, leaving the commit to the caller.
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
	fromInfo, err := os.Lstat(from)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrMovieMoveFailed, err)
	}
	if !fromInfo.IsDir() {
		return false, fmt.Errorf("%w: source %q is not a directory", ErrMovieMoveFailed, from)
	}
	sameDir := from == to
	if toInfo, err := os.Lstat(to); err == nil {
		if !os.SameFile(fromInfo, toInfo) {
			return false, fmt.Errorf("%w: destination directory %q already exists", ErrMovieMoveFailed, to)
		}
		caseOnly := from != to && filepath.Dir(from) == filepath.Dir(to) && strings.EqualFold(filepath.Base(from), filepath.Base(to))
		sameDir = !caseOnly
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("%w: %w", ErrMovieMoveFailed, err)
	}
	if sameDir {
		// Both paths name the folder already; only the catalog changes.
		return true, s.store.WithDurableTx(ctx, commit)
	}

	roots, err := configuredRootFolders(ctx, s.store)
	if err != nil {
		return false, err
	}
	j := fsjournal.New(s.store, s.fs, fsjournal.WithRoots(roots...), fsjournal.WithClock(s.nowFn))
	err = runMoveGroup(ctx, j, lock, commit, func(g *fsjournal.Group) (func() error, error) {
		g.MoveDir(from, to)
		return nil, nil
	})
	if errors.Is(err, syscall.EXDEV) {
		err = runMoveGroup(ctx, j, lock, commit, func(g *fsjournal.Group) (func() error, error) {
			return planTreeCopy(ctx, g, from, to)
		})
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrMovieMoveFailed, err)
	}
	return true, nil
}

// runMoveGroup builds one group with plan, applies it, runs the check plan
// returns before the commit, and finishes it. A failure before the commit
// rolls the group back.
func runMoveGroup(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, commit func(q *sqlc.Queries) error, plan func(*fsjournal.Group) (func() error, error)) error {
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return err
	}
	defer func() { _, _ = g.Close(context.WithoutCancel(ctx)) }()
	check, err := plan(g)
	if err != nil {
		return err
	}
	if err := g.Intend(ctx); err != nil {
		return err
	}
	if err := g.Apply(ctx); err != nil {
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	if err := g.Commit(ctx, commit); err != nil {
		return err
	}
	_, err = g.Finish(ctx)
	return err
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
	if err := verifyMovieCopyAccess(in, out); err != nil {
		return fmt.Errorf("cannot copy %q without preserving filesystem metadata; use a same-filesystem move: %w", src, err)
	}
	return nil
}
