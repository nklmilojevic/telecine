package importer

import (
	"errors"

	"golang.org/x/sys/unix"
)

func renameSidecarNoReplace(from, dest string) error {
	err := unix.RenameatxNp(unix.AT_FDCWD, from, unix.AT_FDCWD, dest, unix.RENAME_EXCL)
	if err == unix.ENOSYS || err == unix.ENOTSUP || err == unix.EOPNOTSUPP || err == unix.EINVAL {
		return errors.ErrUnsupported
	}
	return err
}
