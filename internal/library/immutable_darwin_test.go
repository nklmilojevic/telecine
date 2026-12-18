package library_test

import (
	"testing"

	"golang.org/x/sys/unix"
)

// setImmutable sets the user immutable flag, which a file's owner may set.
func setImmutable(t *testing.T, path string) {
	t.Helper()
	if err := unix.Chflags(path, unix.UF_IMMUTABLE); err != nil {
		t.Skipf("set the immutable flag: %v", err)
	}
	t.Cleanup(func() { _ = unix.Chflags(path, 0) })
}
