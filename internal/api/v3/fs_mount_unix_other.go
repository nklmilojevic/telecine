//go:build unix && !linux && !darwin && !freebsd && !dragonfly

package v3

import (
	"errors"
	"fmt"
	"io/fs"
)

type mountBoundaryChecker struct{}

func newMountBoundaryChecker(rootPath string, _ fs.FileInfo, _ bool) (*mountBoundaryChecker, error) {
	return nil, fmt.Errorf("mount boundary verification for %q requires platform mount identity support: %w", rootPath, errors.ErrUnsupported)
}

func (c *mountBoundaryChecker) sameMount(entryPath string, _ fs.FileInfo) (bool, error) {
	return false, fmt.Errorf("mount boundary verification for %q requires platform mount identity support: %w", entryPath, errors.ErrUnsupported)
}

func sameMountBoundary(rootPath string, rootInfo fs.FileInfo, _ string, _ fs.FileInfo) (bool, error) {
	_, err := newMountBoundaryChecker(rootPath, rootInfo, false)
	return false, err
}
