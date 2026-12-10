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
