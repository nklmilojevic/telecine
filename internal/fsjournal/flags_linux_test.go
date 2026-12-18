package fsjournal

import (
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
