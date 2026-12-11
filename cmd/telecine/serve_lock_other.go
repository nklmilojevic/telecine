//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package main

import (
	"errors"
	"os"
)

func tryServeLock(*os.File) error {
	return errors.ErrUnsupported
}
