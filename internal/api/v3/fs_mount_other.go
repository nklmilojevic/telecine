//go:build !unix

package v3

import (
	"io/fs"
	"path/filepath"
)

type mountBoundaryChecker struct {
	rootVolume string
}

func newMountBoundaryChecker(rootPath string, _ fs.FileInfo) (*mountBoundaryChecker, error) {
	return &mountBoundaryChecker{rootVolume: filepath.VolumeName(rootPath)}, nil
}

func (c *mountBoundaryChecker) sameMount(entryPath string, _ fs.FileInfo) (bool, error) {
	return c.rootVolume == filepath.VolumeName(entryPath), nil
}

func sameMountBoundary(rootPath string, rootInfo fs.FileInfo, entryPath string, entryInfo fs.FileInfo) (bool, error) {
	c, err := newMountBoundaryChecker(rootPath, rootInfo)
	if err != nil {
		return false, err
	}
	return c.sameMount(entryPath, entryInfo)
}
