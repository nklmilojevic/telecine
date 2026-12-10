package v3

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

type movieMoveMountCheck func(string, fs.FileInfo) (bool, error)

type movieMoveCleanupTarget struct {
	path     string
	dev, ino uint64
	known    bool
}

// cleanupMovieMoveDirs checks every recorded target and mount before deleting any files.
// Callers must sync removal in the parent before clearing the journal.
func cleanupMovieMoveDirs(removeTree func(string, movieMoveMountCheck) error, targets ...movieMoveCleanupTarget) error {
	checks := make([]movieMoveMountCheck, len(targets))
	for i, target := range targets {
		checkMount, err := target.preflight()
		if err != nil {
			return err
		}
		checks[i] = checkMount
	}
	for i, target := range targets {
		if checks[i] == nil {
			continue
		}
		if err := requireDirIdentity(target.path, target.dev, target.ino, target.known); err != nil {
			return err
		}
		if err := removeTree(target.path, checks[i]); err != nil {
			return fmt.Errorf("remove movie move directory %q: %w", target.path, err)
		}
	}
	return nil
}

func (target movieMoveCleanupTarget) preflight() (movieMoveMountCheck, error) {
	path := target.path
	if exists, err := pathExistsLstat(path); err != nil || !exists {
		return nil, err
	}
	if err := requireDirIdentity(path, target.dev, target.ino, target.known); err != nil {
		return nil, err
	}
	parent := filepath.Dir(path)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return nil, fmt.Errorf("stat cleanup parent %q: %w", parent, err)
	}
	if !parentInfo.IsDir() {
		return nil, fmt.Errorf("cleanup parent %q is not a directory", parent)
	}
	// Start at the parent so the check rejects a mount at the cleanup root too.
	checkMount, err := newWalkMountChecker(parent, parentInfo, true)
	if err != nil {
		return nil, fmt.Errorf("verify mount boundary for cleanup parent %q: %w", parent, err)
	}
	if err := walkMovieMoveCleanupTree(path, checkMount, false); err != nil {
		return nil, err
	}
	return checkMount, nil
}

func removeMovieMoveCopy(path string, dev, ino uint64) error {
	if err := cleanupMovieMoveDirs(removeCopiedDestFn, movieMoveCleanupTarget{path: path, dev: dev, ino: ino, known: true}); err != nil {
		return err
	}
	if err := syncDirFn(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync removal of copied directory %q: %w", path, err)
	}
	return nil
}

func removeMovieMoveTree(path string, checkMount movieMoveMountCheck) error {
	return walkMovieMoveCleanupTree(path, checkMount, true)
}

func walkMovieMoveCleanupTree(path string, checkMount movieMoveMountCheck, remove bool) (err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := requireMovieMoveCleanupMount(path, info, checkMount); err != nil {
		return err
	}
	if info.IsDir() {
		needed := fs.FileMode(0o500)
		if remove {
			needed |= 0o200
		}
		mode := info.Mode() & dirModeMask
		if mode&needed != needed {
			if err := os.Chmod(path, mode|needed); err != nil {
				return fmt.Errorf("chmod cleanup directory %q: %w", path, err)
			}
			if !remove {
				defer func() { err = errors.Join(err, restoreMovieMoveCleanupMode(path, info, mode, checkMount)) }()
			}
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := walkMovieMoveCleanupTree(filepath.Join(path, entry.Name()), checkMount, remove); err != nil {
				return err
			}
		}
	}
	if remove {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func requireMovieMoveCleanupMount(path string, info fs.FileInfo, checkMount movieMoveMountCheck) error {
	same, err := checkMount(path, info)
	if err != nil {
		return fmt.Errorf("verify cleanup mount boundary for %q: %w", path, err)
	}
	if !same {
		return fmt.Errorf("refusing to traverse mount point %q during movie move cleanup", path)
	}
	return nil
}

func restoreMovieMoveCleanupMode(path string, original fs.FileInfo, mode fs.FileMode, checkMount movieMoveMountCheck) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("stat cleanup directory %q before restoring mode: %w", path, err)
	}
	if !os.SameFile(info, original) {
		return fmt.Errorf("cleanup directory %q changed before restoring mode", path)
	}
	if err := requireMovieMoveCleanupMount(path, info, checkMount); err != nil {
		return err
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("restore cleanup directory mode for %q: %w", path, err)
	}
	return nil
}
