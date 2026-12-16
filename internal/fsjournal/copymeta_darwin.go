package fsjournal

import (
	"encoding/binary"
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// aclXattr reports whether name holds an ACL; macOS keeps ACLs apart from
// extended attributes.
func aclXattr(string) bool { return false }

func checkCopyACL(file metaFile) error {
	attr := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_EXTENDED_SECURITY,
	}
	// Read the returned attribute bitmap without fetching the variable-length ACL.
	var buf [4 + 5*4 + 8]byte // length, attribute_set_t, attrreference_t
	//nolint:staticcheck // x/sys/unix has no fgetattrlist wrapper.
	_, _, err := syscall.Syscall6(unix.SYS_FGETATTRLIST, file.Fd(), uintptr(unsafe.Pointer(&attr)), uintptr(unsafe.Pointer(&buf)), uintptr(len(buf)), unix.FSOPT_REPORT_FULLSIZE, 0)
	if err != 0 {
		return err
	}
	if binary.NativeEndian.Uint32(buf[:4]) < 4+5*4 {
		return errors.New("filesystem did not report extended security attributes")
	}
	if binary.NativeEndian.Uint32(buf[4:8])&unix.ATTR_CMN_EXTENDED_SECURITY != 0 {
		return errors.New("ACLs cannot be preserved by the copy")
	}
	// Apple filesystems omit this attribute for files without an ACL. On other
	// filesystems an omitted attribute does not establish that there is no ACL.
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &fs); err != nil {
		return err
	}
	switch unix.ByteSliceToString(fs.Fstypename[:]) {
	case "apfs", "hfs":
		return nil
	default:
		return errors.New("cannot verify ACL absence on this filesystem")
	}
}
