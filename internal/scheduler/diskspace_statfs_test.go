//go:build linux || android || darwin || ios || freebsd || dragonfly || openbsd

package scheduler

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestComputeAvailableDiskBytesAndResolveExistingPath(t *testing.T) {
	tmp := t.TempDir()
	nested := filepath.Join(tmp, "nonexistent-series", "Season 01")
	resolved, info, err := resolveExistingPath(nested)
	if err != nil {
		t.Fatalf("resolveExistingPath(%q): %v", nested, err)
	}
	if resolved != filepath.Clean(tmp) || info == nil || !info.IsDir() {
		t.Fatalf("resolveExistingPath = (%q, %v), want (%q, dir)", resolved, info, filepath.Clean(tmp))
	}
	if _, _, err := resolveExistingPath("   "); err == nil {
		t.Fatalf("expected error for blank path")
	}

	// Valid existing directory resolves to itself.
	existing := filepath.Join(tmp, "exists")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedExisting, existingInfo, err := resolveExistingPath(existing)
	if err != nil || resolvedExisting != filepath.Clean(existing) || existingInfo == nil || !existingInfo.IsDir() {
		t.Fatalf("resolveExistingPath(%q) = (%q, %v, %v), want (%q, dir, nil)", existing, resolvedExisting, existingInfo, err, filepath.Clean(existing))
	}

	if got, err := computeAvailableDiskBytes(1024, 4096, tmp); err != nil || got != 1024*4096 {
		t.Fatalf("computeAvailableDiskBytes(1024, 4096) = (%d, %v), want (%d, nil)", got, err, 1024*4096)
	}
	if got, err := computeAvailableDiskBytes(0, 4096, tmp); err != nil || got != 0 {
		t.Fatalf("computeAvailableDiskBytes(0, 4096) = (%d, %v), want (0, nil)", got, err)
	}
	if _, err := computeAvailableDiskBytes(10, 0, tmp); err == nil {
		t.Fatalf("expected error for zero block size")
	}
	if got, err := computeAvailableDiskBytes(math.MaxUint64, 4096, tmp); err != nil || got != math.MaxInt64 {
		t.Fatalf("computeAvailableDiskBytes(MaxUint64, 4096) = (%d, %v), want (MaxInt64, nil)", got, err)
	}
	avail, err := defaultAvailableDiskSpace(nested)
	if err != nil {
		t.Fatalf("defaultAvailableDiskSpace(%q): %v", nested, err)
	}
	if avail < 0 {
		t.Fatalf("defaultAvailableDiskSpace(%q) = %d, want >= 0", nested, avail)
	}
}
