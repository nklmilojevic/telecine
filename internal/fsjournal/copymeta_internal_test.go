package fsjournal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestGetXattrReadsAnEmptyValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := unix.Fsetxattr(int(f.Fd()), "user.telecine.empty", nil, 0); errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
		t.Skipf("filesystem does not take user extended attributes: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	got, err := getXattr(f, "user.telecine.empty")
	if err != nil || len(got) != 0 {
		t.Fatalf("getXattr = %q, %v; want an empty value", got, err)
	}
}
