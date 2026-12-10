//go:build unix

package scheduler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func defaultSameFilesystem(srcPath, dstPath string) (bool, error) {
	srcExisting, err := resolveExistingPathForDevice(srcPath)
	if err != nil {
		return false, err
	}
	dstExisting, err := resolveExistingPathForDevice(dstPath)
	if err != nil {
		return false, err
	}
	srcInfo, err := os.Stat(srcExisting)
	if err != nil {
		return false, fmt.Errorf("stat %q: %w", srcExisting, err)
	}
	dstInfo, err := os.Stat(dstExisting)
	if err != nil {
		return false, fmt.Errorf("stat %q: %w", dstExisting, err)
	}
	srcStat, ok1 := srcInfo.Sys().(*syscall.Stat_t)
	dstStat, ok2 := dstInfo.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 || srcStat == nil || dstStat == nil {
		return false, errors.New("filesystem device metadata unavailable")
	}
	return srcStat.Dev == dstStat.Dev, nil
}

func resolveExistingPathForDevice(targetPath string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(targetPath))
	if cleaned == "" || cleaned == "." {
		return "", errors.New("empty path for filesystem device check")
	}
	cur := cleaned
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat %q: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %q", cleaned)
		}
		cur = parent
	}
}
