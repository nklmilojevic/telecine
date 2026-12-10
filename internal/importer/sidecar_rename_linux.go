package importer

import (
	"errors"

	"golang.org/x/sys/unix"
)

func renameSidecarNoReplace(from, dest string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, dest, unix.RENAME_NOREPLACE)
	if err == unix.ENOSYS || err == unix.EOPNOTSUPP || err == unix.EINVAL {
		return errors.ErrUnsupported
	}
	return err
}
