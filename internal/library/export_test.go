package library

import (
	"io/fs"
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

// FakeMounts makes deletes see whether an entry is on the mount of a
// directory as same says, whatever the devices are.
func FakeMounts(t *testing.T, same func(dir, path string) bool) {
	t.Helper()
	old := sameMountAs
	sameMountAs = func(dir string, _ fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error) {
		return func(path string, _ fs.FileInfo) (bool, error) { return same(dir, path), nil }, nil
	}
	t.Cleanup(func() { sameMountAs = old })
}
