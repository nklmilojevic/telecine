//go:build linux || darwin

package v3

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func verifyMovieCopyAccess(src, dst *os.File) error {
	owners := [2]*syscall.Stat_t{}
	for i, file := range []*os.File{src, dst} {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("filesystem did not report ownership")
		}
		owners[i] = owner
		if err := checkMovieCopyACL(file); err != nil {
			return fmt.Errorf("%q: %w", file.Name(), err)
		}
	}
	if owners[0].Uid != owners[1].Uid || owners[0].Gid != owners[1].Gid {
		return errors.New("destination would change file ownership")
	}
	return nil
}
