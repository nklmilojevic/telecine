package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func lockServingDatabase(dbPath string) (*os.File, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
		return nil, err
	}
	path, err := servingLockPath(absPath)
	if err != nil {
		return nil, err
	}
	// Never unlink this file. Every serving process must lock the same inode.
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock database for serving (another server may be running): %w", err)
	}
	return lock, nil
}

// servingLockPath returns the serving lock file of the database at dbPath:
// beside the file a symlinked database names, so every spelling of it
// locks the same inode. It creates nothing.
func servingLockPath(dbPath string) (string, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return "", err
	}
	path, err := filepath.EvalSymlinks(absPath)
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(absPath); statErr == nil {
			return "", fmt.Errorf("resolve database path %q: %w", absPath, err)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", statErr
		}
		var parent string
		parent, err = filepath.EvalSymlinks(filepath.Dir(absPath))
		path = filepath.Join(parent, filepath.Base(absPath))
	}
	if err != nil {
		return "", err
	}
	return path + ".serve.lock", nil
}
