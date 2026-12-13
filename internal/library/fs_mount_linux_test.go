package library

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMountCheckerTellsASameDeviceMountFromItsParent(t *testing.T) {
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
	original := linuxLiveMountIDFn
	t.Cleanup(func() { linuxLiveMountIDFn = original })
	const parentID = 42
	childID := uint64(parentID)
	linuxLiveMountIDFn = func(path string, _ linuxMountIDSpace) (uint64, linuxMountIDSpace, error) {
		if path == child {
			return childID, linuxMountIDLegacy, nil
		}
		return parentID, linuxMountIDLegacy, nil
	}

	checker, err := newMountBoundaryChecker(root, rootInfo)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := checker.sameMount(child, childInfo); !same || err != nil {
		t.Fatalf("child on parent mount: same=%v err=%v", same, err)
	}
	childID = 99
	if same, err := checker.sameMount(child, childInfo); same || err != nil {
		t.Fatalf("same-device child on a different mount: same=%v err=%v", same, err)
	}
}
