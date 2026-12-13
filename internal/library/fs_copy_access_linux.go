package library

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func checkMovieCopyACL(file *os.File) error {
	for _, name := range []string{"system.posix_acl_access", "system.posix_acl_default", "system.nfs4_acl", "system.cifs_acl"} {
		_, err := unix.Fgetxattr(int(file.Fd()), name, nil)
		if err == nil {
			return errors.New("ACLs cannot be preserved by the copy")
		}
		if !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.ENOTSUP) {
			return fmt.Errorf("inspect %s: %w", name, err)
		}
	}
	return nil
}
