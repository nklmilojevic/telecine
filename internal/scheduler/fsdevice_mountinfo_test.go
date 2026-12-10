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

func TestParseLinuxMountIDFromFDInfo(t *testing.T) {
	for _, tc := range []struct {
		fdinfo string
		want   uint64
	}{
		{fdinfo: "pos:\t0\nflags:\t012000000\nmnt_id:\t306\nino:\t128\n", want: 306},
		{fdinfo: "pos:\t0\nino:\t128\n"},
		{fdinfo: "mnt_id:\tnot-an-id\n"},
	} {
		if got, ok := parseLinuxMountID([]byte(tc.fdinfo)); got != tc.want || ok != (tc.want != 0) {
			t.Errorf("parseLinuxMountID(%q) = (%d, %v); want ID %d", tc.fdinfo, got, ok, tc.want)
		}
	}
}

func TestExtractWindowsVolumeIdentityRequiresVolumeGUID(t *testing.T) {
	const want = `\\?\volume{12345678-1234-1234-1234-123456789abc}`
	for _, path := range []string{
		`\\?\Volume{12345678-1234-1234-1234-123456789ABC}\`,
		`\\?\Volume{12345678-1234-1234-1234-123456789abc}\foo\bar.mkv`,
	} {
		if got := extractWindowsVolumeIdentity(path); got != want {
			t.Errorf("extractWindowsVolumeIdentity(%q) = %q, want %q", path, got, want)
		}
	}
	for _, path := range []string{`\\?\UNC\MediaSrv\Share\movies\file.mkv`, `\\MediaSrv\Share\`, `C:\`} {
		if got := extractWindowsVolumeIdentity(path); got != "" {
			t.Errorf("extractWindowsVolumeIdentity(%q) = %q, want no identity", path, got)
		}
	}
}
