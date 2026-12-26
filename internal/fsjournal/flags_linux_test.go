package fsjournal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func statxFails(t *testing.T, errno unix.Errno) {
	t.Helper()
	prev := statxFn
	statxFn = func(int, string, int, int, *unix.Statx_t) error { return errno }
	t.Cleanup(func() { statxFn = prev })
}

// statxReports has statx report only the attributes in mask, set as attrs.
func statxReports(t *testing.T, mask, attrs uint64) {
	t.Helper()
	prev := statxFn
	statxFn = func(_ int, _ string, _, _ int, stx *unix.Statx_t) error {
		stx.Attributes_mask, stx.Attributes = mask, attrs
		return nil
	}
	t.Cleanup(func() { statxFn = prev })
}

// A sandbox that denies statx still lets the flags of an ordinary file be
// read another way, so the file is not refused.
func TestPinnedByFlagsReadsAFileWhereStatxIsDenied(t *testing.T) {
	statxFails(t, unix.EPERM)
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("video"), 0o640); err != nil {
		t.Fatal(err)
	}
	if pinned, err := pinnedByFlags(path); err != nil || pinned {
		t.Fatalf("pinnedByFlags = %v, %v; want false, nil", pinned, err)
	}
}

// Where statx is unavailable, an entry that cannot be inspected is an
// error, not an entry without flags.
func TestPinnedByFlagsReportsAnEntryItCannotInspectWhereStatxIsUnavailable(t *testing.T) {
	statxFails(t, unix.ENOSYS)
	if _, err := pinnedByFlags(filepath.Join(t.TempDir(), "missing.mkv")); err == nil {
		t.Fatal("pinnedByFlags of a missing entry = nil error; want one")
	}
}

// Where statx is unavailable, a symlink, which carries no flags, is not
// followed to its target.
func TestPinnedByFlagsDoesNotFollowASymlinkWhereStatxIsUnavailable(t *testing.T) {
	statxFails(t, unix.ENOSYS)
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
		t.Fatal(err)
	}
	if pinned, err := pinnedByFlags(link); err != nil || pinned {
		t.Fatalf("pinnedByFlags = %v, %v; want false, nil", pinned, err)
	}
}

// A filesystem whose statx leaves the immutable and append-only attributes
// out of its mask, as JFS does, has them read through FS_IOC_GETFLAGS:
// statx saying nothing of them is not the entry having none.
func TestPinnedByFlagsReadsTheInodeFlagsWhereStatxDoesNotReportThem(t *testing.T) {
	prev := statxFn
	statxFn = func(int, string, int, int, *unix.Statx_t) error { return nil }
	t.Cleanup(func() { statxFn = prev })
	if _, err := pinnedByFlags(filepath.Join(t.TempDir(), "missing.mkv")); err == nil {
		t.Fatal("pinnedByFlags of a missing entry = nil error; want the inode flags read, which fails")
	}
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("video"), 0o640); err != nil {
		t.Fatal(err)
	}
	if pinned, err := pinnedByFlags(path); err != nil || pinned {
		t.Fatalf("pinnedByFlags = %v, %v; want false, nil", pinned, err)
	}
}

// A file the service may write but not read, in a folder it may write, is
// one a permanent delete can remove; where its flags must be read through
// FS_IOC_GETFLAGS, that is not refused for want of read access.
func TestPinnedByFlagsReadsAWriteOnlyFileWhereStatxIsDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without read permission")
	}
	statxFails(t, unix.EPERM)
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("video"), 0o200); err != nil {
		t.Fatal(err)
	}
	if pinned, err := pinnedByFlags(path); err != nil || pinned {
		t.Fatalf("pinnedByFlags = %v, %v; want false, nil", pinned, err)
	}
	if b, err := os.Stat(path); err != nil || b.Size() != 5 {
		t.Fatalf("file after the check: %v, %v; want it unchanged", b, err)
	}
}

// A file the service may neither read nor write is one it can remove from
// a folder it may write. Where statx does not report the flags, it is
// refused only on a filesystem that has them, since they stay unknown; NFS
// has none.
func TestUnremovableOfAnUnopenableFileWhereStatxDoesNotReportFlags(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a file without permissions")
	}
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("video"), 0o000); err != nil {
		t.Fatal(err)
	}
	statxReports(t, 0, 0)
	prev := getFlagsFn
	t.Cleanup(func() { getFlagsFn = prev })

	getFlagsFn = func(int) (int, error) { return 0, unix.ENOTTY }
	if reason, err := Unremovable(path, SameMount); err != nil || reason != "" {
		t.Errorf("Unremovable without inode flags = %q, %v; want removable", reason, err)
	}
	getFlagsFn = func(int) (int, error) { return 0, nil }
	if _, err := Unremovable(path, SameMount); !errors.Is(err, unix.EACCES) {
		t.Errorf("Unremovable with unknown inode flags = %v; want EACCES", err)
	}
}

// The kernel refuses to open an immutable file for writing with EPERM,
// whatever its permissions, so one the service cannot read is still known.
func TestPinnedByFlagsTakesEPERMFromTheAppendOpenAsImmutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("video"), 0o000); err != nil {
		t.Fatal(err)
	}
	statxReports(t, 0, 0)
	prev := openFn
	openFn = func(_ string, mode int, _ uint32) (int, error) {
		if mode&unix.O_ACCMODE == unix.O_RDONLY {
			return -1, unix.EACCES
		}
		return -1, unix.EPERM
	}
	t.Cleanup(func() { openFn = prev })
	if pinned, err := pinnedByFlags(path); err != nil || !pinned {
		t.Fatalf("pinnedByFlags = %v, %v; want true, nil", pinned, err)
	}
}

// Flags statx does report refuse a file the service cannot open.
func TestPinnedByFlagsReportsTheFlagsOfAnUnopenableFile(t *testing.T) {
	const both = unix.STATX_ATTR_IMMUTABLE | unix.STATX_ATTR_APPEND
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("video"), 0o000); err != nil {
		t.Fatal(err)
	}
	for name, flag := range map[string]uint64{"immutable": unix.STATX_ATTR_IMMUTABLE, "append-only": unix.STATX_ATTR_APPEND} {
		t.Run(name, func(t *testing.T) {
			statxReports(t, both, flag)
			if pinned, err := pinnedByFlags(path); err != nil || !pinned {
				t.Fatalf("pinnedByFlags = %v, %v; want true, nil", pinned, err)
			}
		})
	}
}

// The inode flags of a real file refuse it where statx does not report
// them. Setting them takes CAP_LINUX_IMMUTABLE and a filesystem with them.
func TestPinnedByFlagsReadsSetInodeFlagsWhereStatxDoesNotReportThem(t *testing.T) {
	for name, flag := range map[string]int{"immutable": unix.STATX_ATTR_IMMUTABLE, "append-only": unix.STATX_ATTR_APPEND} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "movie.mkv")
			if err := os.WriteFile(path, []byte("video"), 0o640); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			fd := int(f.Fd()) //nolint:gosec // a descriptor fits an int
			before, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS)
			if err == nil {
				err = unix.IoctlSetPointerInt(fd, unix.FS_IOC_SETFLAGS, before|flag)
			}
			if errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EOPNOTSUPP) {
				t.Skipf("cannot set inode flags here: %v", err)
			} else if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := unix.IoctlSetPointerInt(fd, unix.FS_IOC_SETFLAGS, before); err != nil {
					t.Error(err)
				}
			})
			statxReports(t, 0, 0)
			if pinned, err := pinnedByFlags(path); err != nil || !pinned {
				t.Fatalf("pinnedByFlags = %v, %v; want true, nil", pinned, err)
			}
		})
	}
}
