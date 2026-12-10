//go:build !unix

package scheduler

import (
	"errors"
	"path/filepath"
	"strings"
)

func defaultSameFilesystem(srcPath, dstPath string) (bool, error) {
	srcTrimmed := strings.TrimSpace(srcPath)
	dstTrimmed := strings.TrimSpace(dstPath)
	if srcTrimmed == "" || dstTrimmed == "" {
		return false, errors.New("empty path for filesystem device check")
	}
	srcAbs, err := filepath.Abs(srcTrimmed)
	if err != nil {
		return false, err
	}
	dstAbs, err := filepath.Abs(dstTrimmed)
	if err != nil {
		return false, err
	}
	srcVol := filepath.VolumeName(srcAbs)
	dstVol := filepath.VolumeName(dstAbs)
	if srcVol == "" || dstVol == "" {
		return false, errors.New("volume metadata unavailable")
	}
	return strings.EqualFold(srcVol, dstVol), nil
}
