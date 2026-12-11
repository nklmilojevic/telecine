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
	parent := filepath.Dir(absPath)
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return nil, err
	}
	path, err := filepath.EvalSymlinks(absPath)
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(absPath); statErr == nil {
			return nil, fmt.Errorf("resolve database path %q: %w", absPath, err)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, statErr
		}
		parent, err = filepath.EvalSymlinks(parent)
		path = filepath.Join(parent, filepath.Base(absPath))
	}
	if err != nil {
		return nil, err
	}
	// Never unlink this file. Every serving process must lock the same inode.
	lock, err := os.OpenFile(path+".serve.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock database for serving (another server may be running): %w", err)
	}
	return lock, nil
}
