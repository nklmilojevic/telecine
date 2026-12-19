package fsjournal

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// metaFile is an open file whose descriptor the metadata of a copy is read
// and written through.
type metaFile interface {
	Fd() uintptr
	Name() string
	Stat() (fs.FileInfo, error)
}

// VerifyCopyAccess refuses dst as a copy of src unless it has src's owner
// and group and each of src's extended attributes with the same value, and
// neither carries an ACL, which no copy preserves.
func VerifyCopyAccess(src, dst *os.File) error { return verifyCopyAccess(src, dst) }

func verifyCopyAccess(src, dst metaFile) error {
	owners := [2]*syscall.Stat_t{}
	for i, file := range []metaFile{src, dst} {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("filesystem did not report ownership")
		}
		owners[i] = owner
		if err := checkCopyACL(file); err != nil {
			return fmt.Errorf("%q: %w", file.Name(), err)
		}
	}
	if owners[0].Uid != owners[1].Uid || owners[0].Gid != owners[1].Gid {
		return errors.New("destination would change file ownership")
	}
	names, err := listXattrs(src)
	if err != nil {
		return fmt.Errorf("list source extended attributes: %w", err)
	}
	for _, name := range names {
		want, err := getXattr(src, name)
		if err != nil {
			return fmt.Errorf("read source extended attribute %s: %w", name, err)
		}
		if got, err := getXattr(dst, name); err != nil || !bytes.Equal(got, want) {
			return errors.New("source extended attributes cannot be preserved by the copy")
		}
	}
	return nil
}

// takeGroup gives f the group of src, as an owner may give its file any
// group it is in, and reports whether f has it.
func takeGroup(f File, src fs.FileInfo) bool {
	d, ok := f.(metaFile)
	st, sok := src.Sys().(*syscall.Stat_t)
	if !ok || !sok || st == nil {
		return false
	}
	if err := unix.Fchown(int(d.Fd()), -1, int(st.Gid)); err != nil {
		return false
	}
	info, err := d.Stat()
	return err == nil && sameGroup(src, info)
}

// carryMeta gives dst, a copy of src, src's owner and group and extended
// attributes where the service may set them; verifyCopyAccess tells
// whether it could.
func carryMeta(src, dst metaFile) {
	if info, err := src.Stat(); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			_ = unix.Fchown(int(dst.Fd()), int(st.Uid), int(st.Gid))
		}
	}
	names, err := listXattrs(src)
	if err != nil {
		return
	}
	for _, name := range names {
		if value, err := getXattr(src, name); err == nil {
			_ = unix.Fsetxattr(int(dst.Fd()), name, value, 0)
		}
	}
}

// listXattrs returns the names of f's extended attributes, leaving out the
// ones that hold ACLs, which checkCopyACL refuses.
func listXattrs(f metaFile) ([]string, error) {
	for {
		size, err := unix.Flistxattr(int(f.Fd()), nil)
		if err != nil || size == 0 {
			return nil, err
		}
		buf := make([]byte, max(size, 1))
		n, err := unix.Flistxattr(int(f.Fd()), buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var names []string
		for name := range strings.SplitSeq(string(buf[:n]), "\x00") {
			if name != "" && !aclXattr(name) {
				names = append(names, name)
			}
		}
		return names, nil
	}
}

func getXattr(f metaFile, name string) ([]byte, error) {
	return readXattr(func(buf []byte) (int, error) { return unix.Fgetxattr(int(f.Fd()), name, buf) })
}

// readXattr reads a value with get, which follows getxattr: an empty
// buffer asks for the value's size, and a buffer too small for the value
// fails with ERANGE.
func readXattr(get func(buf []byte) (int, error)) ([]byte, error) {
	for {
		size, err := get(nil)
		if err != nil {
			return nil, err
		}
		// An empty buffer would make the read a size probe too, which
		// returns the size of a value grown since without ERANGE.
		buf := make([]byte, max(size, 1))
		n, err := get(buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
}
