//go:build windows

package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsExtendedPath(t *testing.T) {
	for path, want := range map[string]string{
		`C:\media\release`:           `\\?\C:\media\release`,
		`\\host\share\release`:       `\\?\UNC\host\share\release`,
		`\\?\UNC\host\share\release`: `\\?\UNC\host\share\release`,
	} {
		if got := windowsExtendedPath(path); got != want {
			t.Errorf("windowsExtendedPath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestScanTargetFileIdentityWindowsLongPath(t *testing.T) {
	path := t.TempDir()
	for len(path) < 280 {
		path = filepath.Join(path, strings.Repeat("directory", 8))
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := scanTargetFileIdentity(path); got == "" || got != scanTargetFileIdentity(windowsExtendedPath(path)) {
		t.Fatalf("long path identity is missing or inconsistent: %q", got)
	}
}
