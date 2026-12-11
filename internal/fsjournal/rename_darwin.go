package fsjournal

import (
	"errors"

	"golang.org/x/sys/unix"
)

func renameatNoReplace(fromfd int, from string, tofd int, to string) error {
	err := unix.RenameatxNp(fromfd, from, tofd, to, unix.RENAME_EXCL)
	if err == unix.ENOSYS || err == unix.ENOTSUP || err == unix.EOPNOTSUPP || err == unix.EINVAL {
		return errors.ErrUnsupported
	}
	return err
}
