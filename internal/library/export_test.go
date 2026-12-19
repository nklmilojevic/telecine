package library

import (
	"context"
	"io/fs"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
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

// FakeDirAlias makes deletes see the folder at alias as the folder at
// real, as a bind mount of real at alias is.
func FakeDirAlias(t *testing.T, alias, real string) {
	t.Helper()
	old := statDir
	statDir = func(path string) (fs.FileInfo, error) {
		if path == alias {
			path = real
		}
		return old(path)
	}
	t.Cleanup(func() { statDir = old })
}

// CountDirStats counts the folders deletes look up on disk.
func CountDirStats(t *testing.T) *int {
	t.Helper()
	n := new(int)
	old := statDir
	statDir = func(path string) (fs.FileInfo, error) {
		*n++
		return old(path)
	}
	t.Cleanup(func() { statDir = old })
	return n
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

// OpenOpsUnder returns the media other than self with open journal ops
// that change files at or below path.
func OpenOpsUnder(ctx context.Context, st *store.Store, path string, self fsjournal.Media) ([]fsjournal.Media, error) {
	return openOpsUnder(ctx, st, path, self)
}

// HideOwnRules makes every destination folder state none of its spelling
// rules, as a filesystem that keeps no casefold flag does, so only probing
// can tell them.
func HideOwnRules(t *testing.T) {
	t.Helper()
	old := ownRulesOf
	ownRulesOf = func(string) (spellingRules, bool, bool) { return spellingRules{}, false, false }
	t.Cleanup(func() { ownRulesOf = old })
}
