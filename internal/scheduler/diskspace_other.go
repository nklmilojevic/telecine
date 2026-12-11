//go:build !(linux || android || darwin || ios || freebsd || dragonfly || openbsd || windows)

package scheduler

import "errors"

func defaultAvailableDiskSpace(_ string) (int64, error) {
	return 0, errors.New("disk space query unsupported on this platform")
}
