//go:build !unix && !windows

package scheduler

import "errors"

func defaultSameFilesystem(_, _ string) (bool, error) {
	return false, errors.New("filesystem device comparison unsupported on this platform")
}

func defaultSameStorageDevice(_, _ string) (bool, error) {
	return false, errors.New("filesystem device comparison unsupported on this platform")
}
