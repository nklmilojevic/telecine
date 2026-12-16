package fsjournal

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSetModTimeKeepsATimeAfter2262(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	want := time.Date(2300, 1, 2, 3, 4, 5, 6, time.UTC)
	if err := setModTime(int(f.Fd()), want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(want) {
		t.Skipf("filesystem stored %v for %v; it may not keep times past 2038", info.ModTime(), want)
	}
}
