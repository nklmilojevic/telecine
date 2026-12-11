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

func TestWindowsSidecarSourceIdentityIsStableAcrossRename(t *testing.T) {
	dir := t.TempDir()
	path, renamed := filepath.Join(dir, "source.srt"), filepath.Join(dir, "renamed.srt")
	if err := os.WriteFile(path, []byte("subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	before := sidecarSourceSysID(path, info)
	if before == "" {
		t.Fatal("regular sidecar did not have a Windows file identity")
	}
	if err := os.Rename(path, renamed); err != nil {
		t.Fatal(err)
	}
	if got := sidecarSourceSysID(renamed, info); got != before {
		t.Fatalf("rename changed the sidecar file identity: got %q, want %q", got, before)
	}
}
