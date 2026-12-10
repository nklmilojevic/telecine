package v3

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCrossDeviceMoveRollsBackWhenSourceHasExtendedAttributes(t *testing.T) {
	origRename := renameMovieDirFn
	t.Cleanup(func() { renameMovieDirFn = origRename })
	renameMovieDirFn = func(src, dst string) error {
		if filepath.Dir(src) != filepath.Dir(dst) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		}
		return origRename(src, dst)
	}

	for _, name := range []string{"directory", "file"} {
		t.Run(name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "movie")
			dst := filepath.Join(t.TempDir(), "movie")
			if err := os.Mkdir(src, 0o750); err != nil {
				t.Fatal(err)
			}
			video := filepath.Join(src, "movie.mkv")
			if err := os.WriteFile(video, []byte("movie"), 0o640); err != nil {
				t.Fatal(err)
			}
			attrPath := src
			if name == "file" {
				attrPath = video
			}
			const attr, value = "user.telecine-test", "movie label"
			if err := unix.Setxattr(attrPath, attr, []byte(value), 0); errors.Is(err, errors.ErrUnsupported) {
				t.Skipf("test filesystem does not support extended attributes: %v", err)
			} else if err != nil {
				t.Fatal(err)
			}
			if _, err := moveDirOnDisk(t.Context(), src, dst); err == nil || !strings.Contains(err.Error(), "extended attributes cannot be preserved") {
				t.Fatalf("move with source xattr = %v, want xattr refusal", err)
			}
			if entries, err := os.ReadDir(filepath.Dir(dst)); err != nil || len(entries) != 0 {
				t.Fatalf("destination parent should be empty after refusal: entries=%v err=%v", entries, err)
			}
			if data, err := os.ReadFile(video); err != nil || string(data) != "movie" {
				t.Fatalf("movie was not restored intact: data=%q err=%v", data, err)
			}
			buf := make([]byte, len(value))
			if n, err := unix.Getxattr(attrPath, attr, buf); err != nil || n != len(value) || string(buf) != value {
				t.Fatalf("restored xattr: value=%q length=%d err=%v", buf, n, err)
			}
		})
	}
}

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
