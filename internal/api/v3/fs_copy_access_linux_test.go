package v3

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCrossDeviceCopyRefusesToDropAccessACL(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	video := filepath.Join(src, "movie.mkv")
	if err := os.WriteFile(video, []byte("movie"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Linux POSIX ACL xattr: owner read/write, named user read, mask read,
	// and no access for the owning group or others.
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range []struct {
		tag, permissions uint16
		id               uint32
	}{
		{1, 6, ^uint32(0)},              // ACL_USER_OBJ
		{2, 4, uint32(os.Getuid()) ^ 1}, // ACL_USER
		{4, 0, ^uint32(0)},              // ACL_GROUP_OBJ
		{16, 4, ^uint32(0)},             // ACL_MASK
		{32, 0, ^uint32(0)},             // ACL_OTHER
	} {
		acl = binary.LittleEndian.AppendUint16(acl, e.tag)
		acl = binary.LittleEndian.AppendUint16(acl, e.permissions)
		acl = binary.LittleEndian.AppendUint32(acl, e.id)
	}
	if err := unix.Setxattr(video, "system.posix_acl_access", acl, 0); errors.Is(err, unix.ENOTSUP) {
		t.Skip("test filesystem does not support POSIX ACLs")
	} else if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "movie")
	if err := copyDirPreservingModes(context.Background(), src, dst); err == nil || !strings.Contains(err.Error(), "ACLs cannot be preserved") {
		t.Fatalf("copy with source ACL = %v, want ACL refusal", err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination after copy refusal: %v, want absent", err)
	}
	if data, err := os.ReadFile(video); err != nil || string(data) != "movie" {
		t.Fatalf("source was not retained: %v", err)
	}
}
