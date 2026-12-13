package library_test

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/library"
)

func TestCrossDeviceMoveRefusesSourcesWithExtendedAttributes(t *testing.T) {
	for _, name := range []string{"directory", "file"} {
		t.Run(name, func(t *testing.T) {
			e := newMoveEnv(t, crossDevice)
			attrPath := e.src
			if name == "file" {
				attrPath = filepath.Join(e.src, "Arrival (2016).mkv")
			}
			const attr, value = "user.telecine-test", "movie label"
			if err := unix.Setxattr(attrPath, attr, []byte(value), 0); errors.Is(err, errors.ErrUnsupported) || errors.Is(err, unix.ENOTSUP) {
				t.Skipf("test filesystem does not support extended attributes: %v", err)
			} else if err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(e.rootB, "Arrival (2016)")
			if _, err := e.move(dest); !errors.Is(err, library.ErrMovieMoveFailed) || !strings.Contains(err.Error(), "extended attributes cannot be preserved") {
				t.Fatalf("move with source xattr = %v, want xattr refusal", err)
			}
			e.assertUnmoved(dest)
			buf := make([]byte, len(value))
			if n, err := unix.Getxattr(attrPath, attr, buf); err != nil || n != len(value) || string(buf) != value {
				t.Fatalf("source xattr: value=%q length=%d err=%v", buf, n, err)
			}
		})
	}
}

func TestCrossDeviceMoveRefusesToDropAccessACL(t *testing.T) {
	e := newMoveEnv(t, crossDevice)
	video := filepath.Join(e.src, "Arrival (2016).mkv")
	// Linux POSIX ACL xattr: owner read/write, named user read, mask read,
	// and no access for the owning group or others.
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, entry := range []struct {
		tag, permissions uint16
		id               uint32
	}{
		{1, 6, ^uint32(0)},              // ACL_USER_OBJ
		{2, 4, uint32(os.Getuid()) ^ 1}, // ACL_USER
		{4, 0, ^uint32(0)},              // ACL_GROUP_OBJ
		{16, 4, ^uint32(0)},             // ACL_MASK
		{32, 0, ^uint32(0)},             // ACL_OTHER
	} {
		acl = binary.LittleEndian.AppendUint16(acl, entry.tag)
		acl = binary.LittleEndian.AppendUint16(acl, entry.permissions)
		acl = binary.LittleEndian.AppendUint32(acl, entry.id)
	}
	if err := unix.Setxattr(video, "system.posix_acl_access", acl, 0); errors.Is(err, unix.ENOTSUP) {
		t.Skip("test filesystem does not support POSIX ACLs")
	} else if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	if _, err := e.move(dest); !errors.Is(err, library.ErrMovieMoveFailed) || !strings.Contains(err.Error(), "ACLs cannot be preserved") {
		t.Fatalf("move with source ACL = %v, want ACL refusal", err)
	}
	e.assertUnmoved(dest)
}
