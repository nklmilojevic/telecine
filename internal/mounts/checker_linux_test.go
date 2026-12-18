package mounts

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// stubMountIDs makes lookups return ids[path], or parentID, checking the
// mount ID space each lookup asks for.
func stubMountIDs(t *testing.T, root string, space linuxMountIDSpace, parentID uint64, ids map[string]uint64, errs map[string]error) {
	t.Helper()
	original := linuxLiveMountIDFn
	t.Cleanup(func() { linuxLiveMountIDFn = original })
	linuxLiveMountIDFn = func(path string, want linuxMountIDSpace) (uint64, linuxMountIDSpace, error) {
		if path == root && want != 0 {
			t.Errorf("root lookup asked for space %d, want automatic detection", want)
		}
		if path != root && want != space {
			t.Errorf("lookup of %q asked for space %d, want the root's %d", path, want, space)
		}
		if err := errs[path]; err != nil {
			return 0, 0, err
		}
		if id, ok := ids[path]; ok {
			return id, space, nil
		}
		return parentID, space, nil
	}
}

func TestMountCheckerTellsASameDeviceMountFromItsParent(t *testing.T) {
	for _, space := range []linuxMountIDSpace{linuxMountIDLegacy, linuxMountIDUnique} {
		root := t.TempDir()
		child := filepath.Join(root, "child")
		if err := os.Mkdir(child, 0o750); err != nil {
			t.Fatal(err)
		}
		rootInfo, err := os.Lstat(root)
		if err != nil {
			t.Fatal(err)
		}
		childInfo, err := os.Lstat(child)
		if err != nil {
			t.Fatal(err)
		}
		ids := map[string]uint64{child: 42}
		stubMountIDs(t, root, space, 42, ids, nil)
		checker, err := NewChecker(root, rootInfo)
		if err != nil {
			t.Fatal(err)
		}
		if same, err := checker.SameMount(child, childInfo); !same || err != nil {
			t.Fatalf("space %d: child on parent mount: same=%v err=%v", space, same, err)
		}
		ids[child] = 99
		if same, err := checker.SameMount(child, childInfo); same || err != nil {
			t.Fatalf("space %d: same-device child on a different mount: same=%v err=%v", space, same, err)
		}
	}
}

func TestMountCheckerFailsWhenAChildsMountCannotBeTold(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0o750); err != nil {
		t.Fatal(err)
	}
	rootInfo, _ := os.Lstat(root)
	childInfo, _ := os.Lstat(child)
	sentinel := errors.New("no live mount identity")
	stubMountIDs(t, root, linuxMountIDLegacy, 42, nil, map[string]error{child: sentinel})
	checker, err := NewChecker(root, rootInfo)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := checker.SameMount(child, childInfo); same || !errors.Is(err, sentinel) {
		t.Fatalf("SameMount = %v, %v; want the lookup error", same, err)
	}
}

// otherDevice describes info as if it were on another device.
type otherDevice struct{ fs.FileInfo }

func (o otherDevice) Sys() any {
	sys, ok := o.FileInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	st := *sys
	st.Dev++
	return &st
}

func TestMountCheckerTrustsTheMountIDOverADifferentDevice(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	rootInfo, _ := os.Lstat(root)
	fileInfo, _ := os.Lstat(file)
	ids := map[string]uint64{}
	stubMountIDs(t, root, linuxMountIDLegacy, 42, ids, nil)
	checker, err := NewChecker(root, rootInfo)
	if err != nil {
		t.Fatal(err)
	}
	// An overlay's files report another device than its directories.
	if same, err := checker.SameMount(file, otherDevice{fileInfo}); !same || err != nil {
		t.Fatalf("same mount ID on another device: same=%v err=%v", same, err)
	}
	ids[file] = 7
	if same, err := checker.SameMount(file, otherDevice{fileInfo}); same || err != nil {
		t.Fatalf("different mount ID: same=%v err=%v", same, err)
	}
}

func TestLiveMountIDsNeverTriggerAnAutomount(t *testing.T) {
	original := statxFn
	t.Cleanup(func() { statxFn = original })
	statxFn = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		if flags&unix.AT_NO_AUTOMOUNT == 0 || flags&unix.AT_SYMLINK_NOFOLLOW == 0 {
			t.Errorf("statx of %q with flags %#x, want AT_NO_AUTOMOUNT and AT_SYMLINK_NOFOLLOW", path, flags)
		}
		stx.Mask = uint32(mask)
		stx.Mnt_id = 42
		stx.Attributes_mask = unix.STATX_ATTR_AUTOMOUNT
		if path == "/automount" {
			stx.Attributes = unix.STATX_ATTR_AUTOMOUNT
		}
		return nil
	}
	if id, _, err := linuxLiveMountID("/plain", 0); err != nil || id != 42 {
		t.Fatalf("plain entry = %d, %v", id, err)
	}
	for _, space := range []linuxMountIDSpace{0, linuxMountIDUnique, linuxMountIDLegacy} {
		if _, _, err := linuxLiveMountID("/automount", space); !errors.Is(err, ErrAutomount) {
			t.Fatalf("space %d: automount point = %v, want ErrAutomount", space, err)
		}
	}
}

func TestMountCheckerRefusesADirectoryOnAnotherDeviceOfTheSameMount(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "subvolume")
	if err := os.Mkdir(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	rootInfo, _ := os.Lstat(root)
	subInfo, _ := os.Lstat(sub)
	stubMountIDs(t, root, linuxMountIDLegacy, 42, nil, nil)
	checker, err := NewChecker(root, rootInfo)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := checker.SameMount(sub, subInfo); !same || err != nil {
		t.Fatalf("directory on the root's device: same=%v err=%v", same, err)
	}
	// A Btrfs subvolume shares its parent's mount ID but not its device.
	if same, err := checker.SameMount(sub, otherDevice{subInfo}); same || err != nil {
		t.Fatalf("same mount ID, another device: same=%v err=%v; want refused", same, err)
	}
}
