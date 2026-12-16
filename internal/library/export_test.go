package library

import (
	"testing"
)

// FakeVolumes makes deletes see the filesystem of each path as fake says:
// its device, free bytes, inodes and free inodes.
func FakeVolumes(t *testing.T, fake func(path string) (dev, avail, files, freeFiles uint64)) {
	t.Helper()
	old := volumeOf
	volumeOf = func(path string) (volume, error) {
		dev, avail, files, free := fake(path)
		return volume{dev: dev, avail: avail, files: files, freeFiles: free}, nil
	}
	t.Cleanup(func() { volumeOf = old })
}
