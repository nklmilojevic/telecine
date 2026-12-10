//go:build linux || android || darwin || ios || freebsd || dragonfly || openbsd

package scheduler

import (
	"fmt"
	"math"
)

func computeAvailableDiskBytes(bavail, bsize uint64, target string) (int64, error) {
	if bsize == 0 {
		return 0, fmt.Errorf("invalid filesystem block size %d for %q", bsize, target)
	}
	if bavail > math.MaxInt64/bsize {
		return math.MaxInt64, nil
	}
	return int64(bavail * bsize), nil
}
