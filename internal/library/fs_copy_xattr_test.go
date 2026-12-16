package library_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/library"
)

// A copy carries a file's extended attributes; a folder's are not carried,
// so a move that would drop them is refused.
func TestCrossDeviceMoveKeepsOrRefusesExtendedAttributes(t *testing.T) {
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
			hasAttr := func(path string) bool {
				buf := make([]byte, len(value))
				n, err := unix.Getxattr(path, attr, buf)
				return err == nil && n == len(value) && string(buf) == value
			}
			dest := filepath.Join(e.rootB, "Arrival (2016)")
			_, err := e.move(dest)
			if name == "file" {
				if err != nil {
					t.Fatalf("move with source file xattr: %v", err)
				}
				if moved := filepath.Join(dest, "Arrival (2016).mkv"); !hasAttr(moved) {
					t.Fatalf("%q lost its extended attribute", moved)
				}
				return
			}
			if !errors.Is(err, library.ErrMovieMoveFailed) || !strings.Contains(err.Error(), "extended attributes cannot be preserved") {
				t.Fatalf("move with source folder xattr = %v, want xattr refusal", err)
			}
			e.assertUnmoved(dest)
			if !hasAttr(attrPath) {
				t.Fatalf("%q lost its extended attribute", attrPath)
			}
		})
	}
}
