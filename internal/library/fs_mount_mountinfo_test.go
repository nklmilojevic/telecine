package library

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMountInfoSameDeviceBindMountAndFailClosed(t *testing.T) {
	t.Parallel()

	// Both /movies and /movies/Film/bind mount share major:minor 259:2 (same st_dev)
	// but carry distinct mount IDs (42 vs 99). Also include an over-mount (105) on the same path
	// and a mount path containing Unicode U+00A0 (non-breaking space), which is NOT a mountinfo delimiter.
	mountInfo := strings.Join([]string{
		`20 1 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw`,
		`42 20 259:2 / /movies rw,relatime - ext4 /dev/nvme0n1p2 rw`,
		`99 42 259:2 /shared /movies/Film/bind\040mount rw,relatime - ext4 /dev/nvme0n1p2 rw`,
		`105 99 259:2 /shared2 /movies/Film/bind\040mount rw,relatime - ext4 /dev/nvme0n1p2 rw`,
		"112 42 259:2 /shared3 /movies/Film/bind\u00a0nbsp rw,relatime - ext4 /dev/nvme0n1p2 rw",
	}, "\n")

	table, err := parseMountInfoTable([]byte(mountInfo))
	if err != nil {
		t.Fatalf("parseMountInfoTable: %v", err)
	}

	rootID, err := table.lookup("/movies/Film")
	if err != nil {
		t.Fatalf("table.lookup root: %v", err)
	}
	if rootID != 42 {
		t.Fatalf("root mount ID = %d, want 42", rootID)
	}

	childID, err := table.lookup("/movies/Film/regular.mkv")
	if err != nil {
		t.Fatalf("table.lookup regular child: %v", err)
	}
	if childID != rootID {
		t.Fatalf("regular child mount ID = %d, want %d", childID, rootID)
	}

	bindID, err := table.lookup("/movies/Film/bind mount")
	if err != nil {
		t.Fatalf("table.lookup bind mount: %v", err)
	}
	if bindID == rootID || bindID != 105 {
		t.Fatalf("same-device bind mount ID = %d, want over-mount ID 105 (distinct from %d)", bindID, rootID)
	}

	nestedBindID, err := table.lookup("/movies/Film/bind mount/nested/video.mkv")
	if err != nil {
		t.Fatalf("table.lookup nested bind mount child: %v", err)
	}
	if nestedBindID != 105 {
		t.Fatalf("nested bind mount child ID = %d, want 105", nestedBindID)
	}

	nbspID, err := table.lookup("/movies/Film/bind\u00a0nbsp")
	if err != nil {
		t.Fatalf("table.lookup nbsp bind mount: %v", err)
	}
	if nbspID != 112 {
		t.Fatalf("U+00A0 bind mount ID = %d, want 112", nbspID)
	}

	// Sibling prefix "/movies/Film/bind mount-extra" must NOT match "/movies/Film/bind mount".
	siblingID, err := table.lookup("/movies/Film/bind mount-extra")
	if err != nil {
		t.Fatalf("table.lookup sibling: %v", err)
	}
	if siblingID != 42 {
		t.Fatalf("sibling prefix mount ID = %d, want 42", siblingID)
	}

	// Verify mountIDFromMountInfoData wrapper agrees with cached table lookups.
	if wrapperID, err := mountIDFromMountInfoData([]byte(mountInfo), "/movies/Film/bind mount"); err != nil || wrapperID != 105 {
		t.Fatalf("mountIDFromMountInfoData = (%d, %v), want (105, nil)", wrapperID, err)
	}

	// Verify /proc/self/fdinfo/<fd> mnt_id parsing.
	if mntID, ok := parseFDInfoMountID([]byte("pos:\t0\nflags:\t010000000\nmnt_id:\t112\nino:\t12345\n")); !ok || mntID != 112 {
		t.Fatalf("parseFDInfoMountID valid = (%d, %v), want (112, true)", mntID, ok)
	}
	if _, ok := parseFDInfoMountID([]byte("pos:\t0\nflags:\t010000000\n")); ok {
		t.Fatalf("parseFDInfoMountID expected false when mnt_id is absent")
	}

	// Fail closed when mountinfo has no matching entry or target is relative.
	if _, err := mountIDFromMountInfoData([]byte("42 20 259:2 / /movies rw - ext4 /dev/sda1 rw\n"), "/other/path"); err == nil {
		t.Fatalf("expected fail-closed error when no mountinfo entry matches")
	}
	if _, err := mountIDFromMountInfoData([]byte(mountInfo), "relative/path"); err == nil {
		t.Fatalf("expected error for relative path")
	}

	// Verify resolvePathWithoutFinalSymlink resolves parent symlinks without following the final symlink.
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real")
	aliasDir := filepath.Join(tmp, "alias")
	targetFile := filepath.Join(realDir, "target.mkv")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatalf("mkdir realDir: %v", err)
	}
	if err := os.WriteFile(targetFile, []byte("x"), 0o640); err != nil {
		t.Fatalf("write targetFile: %v", err)
	}
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatalf("symlink aliasDir: %v", err)
	}
	linkName := filepath.Join(aliasDir, "link.mkv")
	if err := os.Symlink(targetFile, linkName); err != nil {
		t.Fatalf("symlink link.mkv: %v", err)
	}
	resolvedRealDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatalf("EvalSymlinks realDir: %v", err)
	}
	gotResolved, err := resolvePathWithoutFinalSymlink(linkName)
	if err != nil {
		t.Fatalf("resolvePathWithoutFinalSymlink: %v", err)
	}
	wantResolved := filepath.Join(resolvedRealDir, "link.mkv")
	if gotResolved != wantResolved {
		t.Fatalf("resolvePathWithoutFinalSymlink = %q, want %q", gotResolved, wantResolved)
	}
}
