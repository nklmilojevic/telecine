package mounts

import "testing"

func TestParseFDInfoMountID(t *testing.T) {
	t.Parallel()
	if mntID, ok := parseFDInfoMountID([]byte("pos:\t0\nflags:\t010000000\nmnt_id:\t112\nino:\t12345\n")); !ok || mntID != 112 {
		t.Fatalf("parseFDInfoMountID valid = (%d, %v), want (112, true)", mntID, ok)
	}
	if _, ok := parseFDInfoMountID([]byte("pos:\t0\nflags:\t010000000\n")); ok {
		t.Fatalf("parseFDInfoMountID expected false when mnt_id is absent")
	}
}
