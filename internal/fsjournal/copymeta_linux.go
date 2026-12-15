package fsjournal

import (
	"errors"
	"fmt"
	"slices"

	"golang.org/x/sys/unix"
)

// aclXattrs are the extended attributes Linux keeps ACLs in.
var aclXattrs = []string{"system.posix_acl_access", "system.posix_acl_default", "system.nfs4_acl", "system.cifs_acl"}

func aclXattr(name string) bool { return slices.Contains(aclXattrs, name) }

func checkCopyACL(file metaFile) error {
	for _, name := range aclXattrs {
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
