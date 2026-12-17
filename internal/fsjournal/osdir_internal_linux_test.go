package fsjournal

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSetModTimeKeepsATimeAfter2262(t *testing.T) {
	dir := t.TempDir()
	want := time.Date(2300, 1, 2, 3, 4, 5, 6, time.UTC)
	// Establish with explicit seconds and nanoseconds, not through the
	// code under test, that the filesystem keeps such a time at all.
	probe := filepath.Join(dir, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ts := unix.Timespec{Sec: want.Unix(), Nsec: int64(want.Nanosecond())}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, probe, []unix.Timespec{ts, ts}, 0); err != nil {
		t.Skipf("filesystem refuses a time past 2262: %v", err)
	}
	probed, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	if !probed.ModTime().Equal(want) {
		t.Skipf("filesystem stored %v for %v; it does not keep times past 2262", probed.ModTime(), want)
	}

	path := filepath.Join(dir, "f")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := setModTime(int(f.Fd()), want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(want) {
		t.Fatalf("setModTime stored %v, want %v", info.ModTime(), want)
	}
}
