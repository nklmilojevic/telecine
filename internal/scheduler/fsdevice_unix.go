//go:build unix && !linux

package scheduler

import (
	"errors"
	"syscall"
)

func defaultSameFilesystem(srcPath, dstPath string) (bool, error) {
	_, srcInfo, err := resolveExistingPath(srcPath)
	if err != nil {
		return false, err
	}
	_, dstInfo, err := resolveExistingPath(dstPath)
	if err != nil {
		return false, err
	}
	srcStat, ok1 := srcInfo.Sys().(*syscall.Stat_t)
	dstStat, ok2 := dstInfo.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 || srcStat == nil || dstStat == nil {
		return false, errors.New("filesystem device metadata unavailable")
	}
	return srcStat.Dev == dstStat.Dev, nil
}

func defaultSameStorageDevice(srcPath, dstPath string) (bool, error) {
	return defaultSameFilesystem(srcPath, dstPath)
}
