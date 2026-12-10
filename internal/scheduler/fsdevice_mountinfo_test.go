package scheduler

import "testing"

func TestSameLinuxFilesystemMetaDistinguishesBindMounts(t *testing.T) {
	// Equal device numbers on separate Linux bind mounts (distinct mount IDs) must return false.
	same, err := sameLinuxFilesystemMeta(42, 42, 101, 202, true, true)
	if err != nil {
		t.Fatalf("sameLinuxFilesystemMeta distinct mounts: %v", err)
	}
	if same {
		t.Fatalf("expected same=false for equal device (42) with distinct mount IDs (101 vs 202)")
	}

	// Equal device numbers AND equal mount IDs return true.
	same, err = sameLinuxFilesystemMeta(42, 42, 101, 101, true, true)
	if err != nil {
		t.Fatalf("sameLinuxFilesystemMeta same mount: %v", err)
	}
	if !same {
		t.Fatalf("expected same=true for equal device (42) and equal mount ID (101)")
	}

	// Different device numbers return false even if mount IDs somehow matched.
	same, err = sameLinuxFilesystemMeta(42, 99, 101, 101, true, true)
	if err != nil {
		t.Fatalf("sameLinuxFilesystemMeta distinct devs: %v", err)
	}
	if same {
		t.Fatalf("expected same=false for distinct devices (42 vs 99)")
	}

	// Unavailable mount ID must return an error so callers budget a copy.
	if _, err := sameLinuxFilesystemMeta(42, 42, 0, 101, false, true); err == nil {
		t.Fatalf("expected error when src mount ID unavailable")
	}
	if _, err := sameLinuxFilesystemMeta(42, 42, 101, 0, true, false); err == nil {
		t.Fatalf("expected error when dst mount ID unavailable")
	}
}

func TestParseMountInfoForPathHandlesBindMountsSpacesAndOvermounts(t *testing.T) {
	mountInfo := []byte(
		"29 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" +
			"101 29 8:1 /data/downloads /downloads rw,relatime shared:2 - ext4 /dev/sda1 rw\n" +
			"202 29 8:1 /data/tv /mnt/My\\040TV\\040Library rw,relatime shared:3 - ext4 /dev/sda1 rw\n" +
			"250 202 8:1 /data/tv_s2 /mnt/My\\040TV\\040Library/Show/Season\\04002 rw,relatime shared:4 - ext4 /dev/sda1 rw\n" +
			"305 29 8:2 / /mnt/overmount rw,relatime - ext4 /dev/sdb1 rw\n" +
			"306 305 8:3 / /mnt/overmount rw,relatime - ext4 /dev/sdc1 rw\n",
	)

	dlMnt, ok := parseMountInfoForPath(mountInfo, "/downloads/Show.S01E01.mkv")
	if !ok || dlMnt != 101 {
		t.Fatalf("downloads mount = (%d, %v), want (101, true)", dlMnt, ok)
	}
	tvMnt, ok := parseMountInfoForPath(mountInfo, "/mnt/My TV Library/Show/Season 01/ep.mkv")
	if !ok || tvMnt != 202 {
		t.Fatalf("tv mount = (%d, %v), want (202, true)", tvMnt, ok)
	}
	s2Mnt, ok := parseMountInfoForPath(mountInfo, "/mnt/My TV Library/Show/Season 02/ep.mkv")
	if !ok || s2Mnt != 250 {
		t.Fatalf("season 02 mount = (%d, %v), want (250, true)", s2Mnt, ok)
	}
	overMnt, ok := parseMountInfoForPath(mountInfo, "/mnt/overmount/file.mkv")
	if !ok || overMnt != 306 {
		t.Fatalf("overmount = (%d, %v), want (306, true)", overMnt, ok)
	}
	// Separate bind mounts of the same underlying 8:1 device produce distinct mount IDs.
	same, err := sameLinuxFilesystemMeta(0x0801, 0x0801, dlMnt, tvMnt, true, true)
	if err != nil || same {
		t.Fatalf("sameLinuxFilesystemMeta(downloads, tv) = (%v, %v), want (false, nil)", same, err)
	}
	if _, ok := parseMountInfoForPath(mountInfo, "relative/path"); ok {
		t.Fatalf("expected relative path not to match mountinfo")
	}
}

func TestSameLinuxSharedCapacityAggregatesBindMountsOnSameDevice(t *testing.T) {
	if !sameLinuxSharedCapacity(42, 42) {
		t.Fatalf("expected sameLinuxSharedCapacity(42, 42) = true for bind mounts sharing backing device")
	}
	if sameLinuxSharedCapacity(42, 99) {
		t.Fatalf("expected sameLinuxSharedCapacity(42, 99) = false for distinct backing devices")
	}
}

func TestParseMountInfoForPathPreservesLiteralSpacesAndBackslashes(t *testing.T) {
	mountInfo := []byte(
		"29 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n" +
			"401 29 8:2 / /mnt/dir\\134name\\040 rw,relatime - ext4 /dev/sdb1 rw\n" +
			"402 29 8:3 / /mnt/tab\\011dir rw,relatime - ext4 /dev/sdc1 rw\n",
	)

	// Path with literal backslash and trailing space must match mount 401 verbatim.
	mnt, ok := parseMountInfoForPath(mountInfo, "/mnt/dir\\name /ep.mkv")
	if !ok || mnt != 401 {
		t.Fatalf("backslash+space mount = (%d, %v), want (401, true)", mnt, ok)
	}
	// Exact mount point with trailing space (not trimmed!) must still match 401.
	mnt, ok = parseMountInfoForPath(mountInfo, "/mnt/dir\\name ")
	if !ok || mnt != 401 {
		t.Fatalf("exact trailing-space mount = (%d, %v), want (401, true)", mnt, ok)
	}
	// Mount point with literal tab must match 402.
	mnt, ok = parseMountInfoForPath(mountInfo, "/mnt/tab\tdir/file.mkv")
	if !ok || mnt != 402 {
		t.Fatalf("tab mount = (%d, %v), want (402, true)", mnt, ok)
	}
	// Path without trailing space must NOT match 401; it resolves to root 29.
	mnt, ok = parseMountInfoForPath(mountInfo, "/mnt/dir\\name/ep.mkv")
	if !ok || mnt != 29 {
		t.Fatalf("non-trailing-space path = (%d, %v), want (29, true)", mnt, ok)
	}
}

func TestParseMountInfoForPathIgnoresHiddenSubmountsUnderOvermount(t *testing.T) {
	// Mount 500 is /mnt/a; mount 501 is a submount /mnt/a/sub whose parent is 500;
	// mount 502 overmounts /mnt/a (parent 500), hiding 501 completely!
	// Mount 503 is a visible submount /mnt/a/visible whose parent is 502.
	mountInfo := []byte(
		"29 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n" +
			"500 29 8:2 / /mnt/a rw,relatime - ext4 /dev/sdb1 rw\n" +
			"501 500 8:3 / /mnt/a/sub rw,relatime - ext4 /dev/sdc1 rw\n" +
			"502 500 8:4 / /mnt/a rw,relatime - ext4 /dev/sdd1 rw\n" +
			"503 502 8:5 / /mnt/a/visible rw,relatime - ext4 /dev/sde1 rw\n",
	)

	// /mnt/a/sub/file.mkv must resolve to overmount 502, NOT hidden submount 501!
	mnt, ok := parseMountInfoForPath(mountInfo, "/mnt/a/sub/file.mkv")
	if !ok || mnt != 502 {
		t.Fatalf("hidden submount path = (%d, %v), want (502, true)", mnt, ok)
	}
	// /mnt/a/visible/file.mkv IS mounted on top of 502, so it resolves to 503.
	mnt, ok = parseMountInfoForPath(mountInfo, "/mnt/a/visible/file.mkv")
	if !ok || mnt != 503 {
		t.Fatalf("visible submount path = (%d, %v), want (503, true)", mnt, ok)
	}
}

func TestNormalizeWindowsVolumeGUIDMatchesFinalPathIdentity(t *testing.T) {
	const wantGUID = `\\?\volume{12345678-1234-1234-1234-123456789abc}`

	fromMountPoint := normalizeWindowsVolumeGUID(`\\?\Volume{12345678-1234-1234-1234-123456789ABC}\`)
	fromFinalPath := extractWindowsVolumeIdentity(`\\?\Volume{12345678-1234-1234-1234-123456789abc}\foo\bar.mkv`)
	if fromMountPoint != wantGUID {
		t.Fatalf("normalizeWindowsVolumeGUID mount point = %q, want %q", fromMountPoint, wantGUID)
	}
	if fromFinalPath != wantGUID {
		t.Fatalf("extractWindowsVolumeIdentity final path = %q, want %q", fromFinalPath, wantGUID)
	}
	if fromMountPoint != fromFinalPath {
		t.Fatalf("mount point GUID %q != final path GUID %q", fromMountPoint, fromFinalPath)
	}

	// Whitespace-padded GUID also normalizes identically without trailing backslash.
	if got := normalizeWindowsVolumeGUID("  " + `\\?\Volume{12345678-1234-1234-1234-123456789ABC}\` + "  "); got != wantGUID {
		t.Fatalf("normalizeWindowsVolumeGUID padded = %q, want %q", got, wantGUID)
	}

	// UNC paths normalize identically across mount point and final-path forms.
	if got, want := normalizeWindowsVolumeGUID(`\\?\UNC\MediaSrv\Share\`), "unc:mediasrv/share"; got != want {
		t.Fatalf("normalizeWindowsVolumeGUID UNC = %q, want %q", got, want)
	}
	if got, want := extractWindowsVolumeIdentity(`\\?\UNC\MediaSrv\Share\movies\file.mkv`), "unc:mediasrv/share"; got != want {
		t.Fatalf("extractWindowsVolumeIdentity UNC = %q, want %q", got, want)
	}

	// Fallback for non-GUID strings lowercases and trims trailing backslashes.
	if got, want := normalizeWindowsVolumeGUID(`  C:\  `), "c:"; got != want {
		t.Fatalf("normalizeWindowsVolumeGUID drive fallback = %q, want %q", got, want)
	}
	if got, want := normalizeWindowsVolumeGUID(`\\?\CustomVol\\`), `\\?\customvol`; got != want {
		t.Fatalf("normalizeWindowsVolumeGUID custom fallback = %q, want %q", got, want)
	}
}
