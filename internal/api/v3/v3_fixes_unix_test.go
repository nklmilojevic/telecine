package v3

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

func canTraverseZeroPermDir(t *testing.T) bool {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "zero-probe")
	if err := os.Mkdir(probe, 0o700); err != nil {
		t.Fatalf("mkdir probe: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probe, 0o700) })
	if err := os.Chmod(probe, 0o000); err != nil {
		return false
	}
	_, err := os.ReadDir(probe)
	return err == nil
}

func TestCrossDeviceCopyPreservesExactPermissionsUnderRestrictiveUmask(t *testing.T) {
	// Not parallel: modifies process umask temporarily.
	oldUmask := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(oldUmask) })

	tmp := t.TempDir()
	requireMovieMoveMountChecker(t, tmp)
	src := filepath.Join(tmp, "src-perms")
	dst := filepath.Join(tmp, "dst-perms")
	subDir := filepath.Join(src, "ro-sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatalf("mkdir subDir: %v", err)
	}
	groupFile := filepath.Join(subDir, "group.mkv")
	roFile := filepath.Join(subDir, "readonly.srt")
	if err := os.WriteFile(groupFile, []byte("group-data"), 0o600); err != nil {
		t.Fatalf("write groupFile: %v", err)
	}
	if err := os.WriteFile(roFile, []byte("ro-data"), 0o600); err != nil {
		t.Fatalf("write roFile: %v", err)
	}
	// Apply explicit modes bypassing umask.
	if err := os.Chmod(groupFile, 0o640); err != nil {
		t.Fatalf("chmod groupFile: %v", err)
	}
	if err := os.Chmod(roFile, 0o440); err != nil {
		t.Fatalf("chmod roFile: %v", err)
	}
	if err := os.Chmod(subDir, 0o500); err != nil {
		t.Fatalf("chmod subDir: %v", err)
	}
	if err := os.Chmod(src, 0o750); err != nil {
		t.Fatalf("chmod src: %v", err)
	}
	t.Cleanup(func() {
		makeTreeWritable(src)
		makeTreeWritable(dst)
	})

	if err := copyDirPreservingModes(context.Background(), src, dst); err != nil {
		t.Fatalf("copyDirPreservingModes: %v", err)
	}

	checks := []struct {
		path string
		want fs.FileMode
	}{
		{path: dst, want: 0o750},
		{path: filepath.Join(dst, "ro-sub"), want: 0o500},
		{path: filepath.Join(dst, "ro-sub", "group.mkv"), want: 0o640},
		{path: filepath.Join(dst, "ro-sub", "readonly.srt"), want: 0o440},
	}
	for _, tc := range checks {
		info, err := os.Lstat(tc.path)
		if err != nil {
			t.Fatalf("lstat %q: %v", tc.path, err)
		}
		if got := info.Mode().Perm(); got != tc.want {
			t.Fatalf("mode(%q) = %04o, want %04o", tc.path, got, tc.want)
		}
	}
}

func TestCrossDeviceCopyPreservesSharedDirectoryModeBits(t *testing.T) {
	// Not parallel: modifies process umask temporarily.
	oldUmask := syscall.Umask(0o027)
	t.Cleanup(func() { syscall.Umask(oldUmask) })

	tmp := t.TempDir()
	requireMovieMoveMountChecker(t, tmp)
	src := filepath.Join(tmp, "src-shared")
	dst := filepath.Join(tmp, "dst-shared")
	stickySub := filepath.Join(src, "sticky-sub")
	if err := os.MkdirAll(stickySub, 0o700); err != nil {
		t.Fatalf("mkdir stickySub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stickySub, "movie.mkv"), []byte("shared"), 0o640); err != nil {
		t.Fatalf("write movie.mkv: %v", err)
	}
	t.Cleanup(func() {
		makeTreeWritable(src)
		makeTreeWritable(dst)
	})

	wantRootMode := fs.FileMode(0o775) | fs.ModeSetgid
	wantSubMode := fs.FileMode(0o755) | fs.ModeSetgid | fs.ModeSticky
	if err := os.Chmod(src, wantRootMode); err != nil {
		t.Fatalf("chmod src setgid: %v", err)
	}
	if err := os.Chmod(stickySub, wantSubMode); err != nil {
		t.Fatalf("chmod stickySub setgid+sticky: %v", err)
	}

	// Read back the modes actually accepted by the host filesystem so the assertion
	// matches kernel semantics (e.g. if the temp mount clears setgid/sticky).
	srcRootInfo, err := os.Lstat(src)
	if err != nil {
		t.Fatalf("lstat src: %v", err)
	}
	srcSubInfo, err := os.Lstat(stickySub)
	if err != nil {
		t.Fatalf("lstat stickySub: %v", err)
	}
	const wantMask = fs.ModePerm | fs.ModeSetgid | fs.ModeSticky
	actualRootMode := srcRootInfo.Mode() & wantMask
	actualSubMode := srcSubInfo.Mode() & wantMask
	if actualRootMode&(fs.ModeSetgid|fs.ModeSticky) == 0 && actualSubMode&(fs.ModeSetgid|fs.ModeSticky) == 0 {
		t.Skip("host temp filesystem does not retain setgid/sticky bits on directories")
	}

	if err := copyDirPreservingModes(context.Background(), src, dst); err != nil {
		t.Fatalf("copyDirPreservingModes: %v", err)
	}

	dstRootInfo, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("lstat dst: %v", err)
	}
	if got := dstRootInfo.Mode() & wantMask; got != actualRootMode {
		t.Fatalf("dst root mode = %v, want %v", got, actualRootMode)
	}
	dstSubInfo, err := os.Lstat(filepath.Join(dst, "sticky-sub"))
	if err != nil {
		t.Fatalf("lstat dst/sticky-sub: %v", err)
	}
	if got := dstSubInfo.Mode() & wantMask; got != actualSubMode {
		t.Fatalf("dst/sticky-sub mode = %v, want %v", got, actualSubMode)
	}
}

func TestCrossDeviceCopyPreservesZeroDirectoryPermissions(t *testing.T) {
	// Not parallel: may override dirModePermFn when the process lacks DAC bypass.
	tmp := t.TempDir()
	requireMovieMoveMountChecker(t, tmp)
	src := filepath.Join(tmp, "src-zero")
	dst := filepath.Join(tmp, "dst-zero")
	subDir := filepath.Join(src, "zero-sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatalf("mkdir subDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "item.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatalf("write item.txt: %v", err)
	}
	t.Cleanup(func() {
		makeTreeWritable(src)
		makeTreeWritable(dst)
	})

	if canTraverseZeroPermDir(t) {
		if err := os.Chmod(subDir, 0o000); err != nil {
			t.Fatalf("chmod subDir 0000: %v", err)
		}
		if err := os.Chmod(src, 0o000); err != nil {
			t.Fatalf("chmod src 0000: %v", err)
		}
	} else {
		origModeFn := dirModePermFn
		t.Cleanup(func() { dirModePermFn = origModeFn })
		dirModePermFn = func(info fs.FileInfo) fs.FileMode {
			if info.IsDir() {
				return 0o000
			}
			return info.Mode() & dirModeMask
		}
	}

	if err := copyDirPreservingModes(context.Background(), src, dst); err != nil {
		t.Fatalf("copyDirPreservingModes: %v", err)
	}

	dstInfo, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("lstat dst: %v", err)
	}
	if got := dstInfo.Mode().Perm(); got != 0o000 {
		t.Fatalf("dst mode = %04o, want 0000", got)
	}
	// Temporarily allow traversal on dst to inspect zero-sub's preserved mode.
	if err := os.Chmod(dst, 0o700); err != nil {
		t.Fatalf("chmod dst 0700: %v", err)
	}
	subInfo, err := os.Lstat(filepath.Join(dst, "zero-sub"))
	if err != nil {
		t.Fatalf("lstat zero-sub: %v", err)
	}
	if got := subInfo.Mode().Perm(); got != 0o000 {
		t.Fatalf("zero-sub mode = %04o, want 0000", got)
	}
	// Restore dst to 0000 and verify movie move cleanup can still remove the tree.
	if err := os.Chmod(dst, 0o000); err != nil {
		t.Fatalf("chmod dst 0000: %v", err)
	}
	if err := cleanupTestMovieMoveDir(t, dst); err != nil {
		t.Fatalf("movie move cleanup on 0000 tree: %v", err)
	}
}

func TestNestedMountPointBlockedDuringCopyAndCleanup(t *testing.T) {
	// Not parallel: overrides package-level sameMountBoundaryFn and renameMovieDirFn hooks.
	origSameMount := sameMountBoundaryFn
	origRename := renameMovieDirFn
	t.Cleanup(func() {
		sameMountBoundaryFn = origSameMount
		renameMovieDirFn = origRename
	})

	tmp := t.TempDir()
	requireMovieMoveMountChecker(t, tmp)
	srcRoot := filepath.Join(tmp, "src-root")
	dstRoot := filepath.Join(tmp, "dst-root")
	src := filepath.Join(srcRoot, "movie-src")
	dst := filepath.Join(dstRoot, "movie-dst")
	nestedMount := filepath.Join(src, "nested-mount")
	nestedFile := filepath.Join(nestedMount, "mounted-important.mkv")
	if err := os.MkdirAll(nestedMount, 0o750); err != nil {
		t.Fatalf("mkdir nestedMount: %v", err)
	}
	if err := os.MkdirAll(dstRoot, 0o750); err != nil {
		t.Fatalf("mkdir dstRoot: %v", err)
	}
	firstFile := filepath.Join(src, "first.mkv")
	if err := os.WriteFile(firstFile, []byte("movie"), 0o640); err != nil {
		t.Fatalf("write first.mkv: %v", err)
	}
	if err := os.WriteFile(nestedFile, []byte("precious-mounted-data"), 0o640); err != nil {
		t.Fatalf("write nestedFile: %v", err)
	}
	// Make nestedMount read-only so an accidental chmod is detectable.
	if err := os.Chmod(nestedMount, 0o555); err != nil {
		t.Fatalf("chmod nestedMount 0555: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(nestedMount, 0o750)
	})

	// Sanity check: both src and nestedMount live in the same temp dir (identical st_dev).
	srcInfo, err := os.Lstat(src)
	if err != nil {
		t.Fatalf("lstat src: %v", err)
	}
	nestedInfo, err := os.Lstat(nestedMount)
	if err != nil {
		t.Fatalf("lstat nestedMount: %v", err)
	}
	if srcStat, ok1 := srcInfo.Sys().(*syscall.Stat_t); ok1 {
		if nestedStat, ok2 := nestedInfo.Sys().(*syscall.Stat_t); ok2 && srcStat.Dev != nestedStat.Dev {
			t.Fatalf("expected identical st_dev for same-device bind-mount simulation")
		}
	}

	assertNestedIntact := func(stage string) {
		t.Helper()
		if got, rerr := os.ReadFile(nestedFile); rerr != nil || string(got) != "precious-mounted-data" {
			t.Fatalf("%s: nested mount contents altered: data=%q err=%v", stage, string(got), rerr)
		}
		fi, serr := os.Lstat(nestedMount)
		if serr != nil {
			t.Fatalf("%s: lstat nestedMount: %v", stage, serr)
		}
		if fi.Mode().Perm() != 0o555 {
			t.Fatalf("%s: nested mount permissions mutated: got %04o, want 0555", stage, fi.Mode().Perm())
		}
	}

	for _, tc := range []struct {
		name string
		hook func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error)
	}{
		{
			name: "same-device bind mount distinct mount ID",
			hook: func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
				if entryInfo != nil && entryInfo.Name() == "nested-mount" {
					return false, nil
				}
				return sameMountBoundary(rootPath, rootInfo, entryPath, entryInfo)
			},
		},
		{
			name: "fail-closed when mount identity cannot be established",
			hook: func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
				if entryInfo != nil && entryInfo.Name() == "nested-mount" {
					return false, errors.New("statx unavailable")
				}
				return sameMountBoundary(rootPath, rootInfo, entryPath, entryInfo)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sawNested bool
			sameMountBoundaryFn = func(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
				if entryPath == nestedMount {
					sawNested = true
				}
				return tc.hook(rootPath, rootInfo, entryPath, entryInfo)
			}

			var stageAttempted atomic.Bool
			renameMovieDirFn = func(oldPath, newPath string) error {
				if filepath.Dir(oldPath) != filepath.Dir(newPath) {
					return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EXDEV}
				}
				stageAttempted.Store(true)
				return origRename(oldPath, newPath)
			}

			// An EXDEV move must reject the nested mount before staging.
			if _, err := moveDirOnDisk(context.Background(), src, dst); err == nil {
				t.Fatalf("expected moveDirOnDisk to reject nested mount")
			}
			if stageAttempted.Load() {
				t.Fatalf("moveDirOnDisk staged source directory before rejecting nested mount")
			}
			if _, err := os.Stat(dst); !os.IsNotExist(err) {
				t.Fatalf("expected no dst directory after pre-staging rejection, stat err=%v", err)
			}
			assertNestedIntact("moveDirOnDisk")

			t.Run("copy", func(t *testing.T) {
				requireMovieMoveMountChecker(t, src)
				sawNested = false
				if err := copyDirPreservingModes(context.Background(), src, dst); err == nil || !sawNested {
					t.Fatalf("copy must reach and reject nested mount, reached=%v err=%v", sawNested, err)
				}
				if _, err := os.Stat(dst); !os.IsNotExist(err) {
					t.Fatalf("expected partial dst cleaned up after nested mount rejection, stat err=%v", err)
				}
				assertNestedIntact("copyDirPreservingModes")
			})

			// A blocked mount must leave earlier files intact as well as the mounted directory.
			if err := cleanupTestMovieMoveDir(t, src); err == nil {
				t.Fatal("expected movie move cleanup to refuse the nested mount")
			}
			assertNestedIntact("movie move cleanup")
			if got, err := os.ReadFile(firstFile); err != nil || string(got) != "movie" {
				t.Fatalf("movie move cleanup altered the earlier file: data=%q err=%v", got, err)
			}
		})
	}
}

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

func makeTreeWritable(root string) {
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() {
		return
	}
	checkMount, err := newWalkMountChecker(root, rootInfo, false)
	if err != nil {
		return
	}
	makeTreeWritableSameMount(root, checkMount, true)
}

func makeTreeWritableSameMount(path string, checkMount func(string, fs.FileInfo) (bool, error), isRoot bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return
	}
	if !isRoot {
		sameMount, err := checkMount(path, info)
		if err != nil || !sameMount {
			return
		}
	}
	_ = os.Chmod(path, info.Mode().Perm()|0o700)
	entries, err := os.ReadDir(path)
	if err != nil {
		return
	}
	for _, entry := range entries {
		makeTreeWritableSameMount(filepath.Join(path, entry.Name()), checkMount, false)
	}
}
