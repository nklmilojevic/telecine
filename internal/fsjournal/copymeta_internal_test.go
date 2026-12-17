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

func TestReadXattrRetriesAValueThatGrewAfterAnEmptyProbe(t *testing.T) {
	value := []byte{}
	probes := 0
	get := func(buf []byte) (int, error) {
		if len(buf) == 0 {
			probes++
			n := len(value)
			// The value grows right after the first probe saw it empty.
			value = []byte("grown")
			return n, nil
		}
		if len(buf) < len(value) {
			return 0, unix.ERANGE
		}
		return copy(buf, value), nil
	}
	got, err := readXattr(get)
	if err != nil || string(got) != "grown" || probes != 2 {
		t.Fatalf("readXattr = %q, %v after %d probes; want \"grown\" after a retry", got, err, probes)
	}
}
