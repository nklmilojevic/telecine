package download

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// statxWithout makes statx denied (EPERM, as a seccomp filter answers),
// or, with errno 0, give no mount ID, for the test.
func statxWithout(t *testing.T, errno unix.Errno) {
	t.Helper()
	original := statxAt
	t.Cleanup(func() { statxAt = original })
	statxAt = func(dirfd int, path string, flags, mask int, stx *unix.Statx_t) error {
		if errno != 0 {
			return errno
		}
		err := unix.Statx(dirfd, path, flags, mask, stx)
		stx.Mask &^= unix.STATX_MNT_ID
		stx.Attributes_mask &^= unix.STATX_ATTR_MOUNT_ROOT
		return err
	}
}

// boundary is systemMountBoundary for the entry name of the folder dir.
func boundary(t *testing.T, dir, name string) (bool, error) {
	t.Helper()
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	return systemMountBoundary(fd, name, st.Dev)
}

// Where a sandbox denies statx, or statx gives no mount ID, whether a
// folder of the item is a mount is read from the mount IDs of the open
// descriptors: an ordinary folder is not one, a mount point is, a bind
// mount of the same filesystem too, and the removal of an ordinary item
// goes ahead.
func TestAMountIsToldWithoutStatxMountIDs(t *testing.T) {
	for name, errno := range map[string]unix.Errno{"statx denied": unix.EPERM, "statx missing": unix.ENOSYS, "no mount ID": 0} {
		t.Run(name, func(t *testing.T) {
			statxWithout(t, errno)
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "plain"), 0o755); err != nil {
				t.Fatal(err)
			}
			if mount, err := boundary(t, dir, "plain"); err != nil || mount {
				t.Errorf("ordinary folder: mount %v, %v; want none", mount, err)
			}
			if mount, err := boundary(t, "/", "proc"); err != nil || !mount {
				t.Errorf("/proc: mount %v, %v; want a mount", mount, err)
			}
			bound := filepath.Join(dir, "bound")
			if err := os.Mkdir(bound, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mount(filepath.Join(dir, "plain"), bound, "", unix.MS_BIND, ""); err == nil {
				t.Cleanup(func() { _ = unix.Unmount(bound, unix.MNT_DETACH) })
				if mount, err := boundary(t, dir, "bound"); err != nil || !mount {
					t.Errorf("bind mount of the same filesystem: mount %v, %v; want a mount", mount, err)
				}
			} else {
				t.Logf("no bind mount (%v): the same-device case is not checked", err)
			}

			w := newPinnedWorld(t)
			resetRemovalSeams(t)
			if err := os.MkdirAll(w.item("Subs"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, w.item("Subs", "en.srt"), "subs")
			if err := w.remove(); err != nil {
				t.Fatalf("removal: %v", err)
			}
			if _, err := os.Lstat(w.item()); !os.IsNotExist(err) {
				t.Errorf("item: %v, want it removed", err)
			}
		})
	}
}

// Without mount privileges a same-device mount boundary is still told
// from the descriptors' mount IDs alone: a folder whose descriptor is on
// another mount ID than its parent's is a mount, though both are on one
// device; one on the same mount ID is not.
func TestASameDeviceMountIsToldFromFdinfoMountIDs(t *testing.T) {
	statxWithout(t, unix.EPERM)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	parent, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(parent) }()
	var st unix.Stat_t
	if err := unix.Fstat(parent, &st); err != nil {
		t.Fatal(err)
	}
	original := fdMountID
	t.Cleanup(func() { fdMountID = original })
	for _, tc := range []struct {
		childID uint64
		want    bool
	}{{childID: 41, want: true}, {childID: 40, want: false}} {
		fdMountID = func(fd int) (uint64, error) {
			if fd == parent {
				return 40, nil
			}
			return tc.childID, nil
		}
		if mount, err := systemMountBoundary(parent, "child", st.Dev); err != nil || mount != tc.want {
			t.Errorf("child on mount ID %d beside its parent's 40: mount %v, %v; want %v", tc.childID, mount, err, tc.want)
		}
	}
}
