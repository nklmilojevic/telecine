package v3

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCleanupMountCheckerRequiresLiveMountIdentity(t *testing.T) {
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
	var liveErr error
	linuxLiveMountIDFn = func(path string, _ linuxMountIDSpace) (uint64, linuxMountIDSpace, error) {
		if path == child {
			return childID, linuxMountIDLegacy, liveErr
		}
		return parentID, linuxMountIDLegacy, liveErr
	}

	checker, err := newMountBoundaryChecker(root, rootInfo, true)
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

	checker.mountInfoRead = true
	checker.mountInfoTable = &mountInfoTable{mounts: map[string]uint64{"/": parentID}}
	liveErr = errors.New("live mount identity unavailable")
	if same, err := checker.sameMount(child, childInfo); same || !errors.Is(err, liveErr) {
		t.Fatalf("unverified child must not fall back to cached mountinfo: same=%v err=%v", same, err)
	}
	if err := cleanupTestMovieMoveDir(t, child); !errors.Is(err, liveErr) {
		t.Fatalf("cleanup without live mount identity: %v", err)
	}
	if _, err := os.Lstat(child); err != nil {
		t.Fatalf("cleanup removed an unverified directory: %v", err)
	}
}
